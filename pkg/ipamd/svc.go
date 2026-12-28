// Copyright UCloud. All Rights Reserved.
//
// Licensed under the Apache License, Version 2.0 (the "License"). You may
// not use this file except in compliance with the License. A copy of the
// License is located at
//
// https://www.apache.org/licenses/LICENSE-2.0
//
// or in the "license" file accompanying this file. This file is distributed
// on an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either
// express or implied. See the License for the specific language governing
// permissions and limitations under the License.

package ipamd

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/signal"
	"sync"
	"syscall"
	"time"

	"github.com/cockroachdb/errors"
	crdclientset "github.com/ucloud/uk8s-cni-vpc/kubernetes/generated/clientset/versioned"
	"github.com/ucloud/uk8s-cni-vpc/pkg/database"
	"github.com/ucloud/uk8s-cni-vpc/pkg/iputils"
	"github.com/ucloud/uk8s-cni-vpc/pkg/kubeclient"
	"github.com/ucloud/uk8s-cni-vpc/pkg/uapi"
	"github.com/ucloud/uk8s-cni-vpc/pkg/ulog"
	"github.com/ucloud/uk8s-cni-vpc/rpc"

	"github.com/boltdb/bolt"
	"github.com/vishvananda/netlink"
	"google.golang.org/grpc"
	"k8s.io/client-go/kubernetes"
)

const (
	IpamdServiceSocket   = "/run/cni-vpc-ipamd.sock"
	NetworkDBName        = "cni-vpc-network"
	PoolDBName           = "cni-vpc-ip-pool"
	CooldownDBName       = "cni-vpc-ip-cooldown"
	DefaultListenTCPPort = 7312

	storageFile = "/opt/cni/networkbolt.db"
)

type ipamServer struct {
	kubeClient *kubernetes.Clientset
	crdClient  *crdclientset.Clientset

	// bolt db file handler
	dbHandler *bolt.DB

	networkDB  database.Database[rpc.PodNetwork]
	poolLock   sync.Mutex
	poolDB     map[string]database.Database[rpc.PodNetwork]
	cooldownDB database.Database[CooldownItem]

	nodeName string

	conflictLock sync.Mutex

	unschedulable bool

	// UHostId, UPHostId ...
	hostId     string
	zoneId     string
	k8sVersion string
	svcCIDR    *net.IPNet
	nodeIpAddr *netlink.Addr

	masterMacAddress string

	assignLock sync.RWMutex

	// The tcp address to listen
	tcpAddr string

	// TLS material for the inter-node TCP gRPC server.
	tlsMaterial *certReloader

	uapi *uapi.ApiClient
}

func Start() error {
	kubeConfig, err := kubeclient.GetConfig()
	if err != nil {
		return err
	}
	kubeClient, err := kubernetes.NewForConfig(kubeConfig)
	if err != nil {
		return err
	}

	crdClient, err := kubeclient.GetCRD()
	if err != nil {
		return err
	}

	uapiClient, err := uapi.NewClient()
	if err != nil {
		return fmt.Errorf("failed to init uapi client: %v", err)
	}

	ipd := &ipamServer{
		kubeClient: kubeClient,
		crdClient:  crdClient,

		uapi: uapiClient,

		nodeName: os.Getenv("KUBE_NODE_NAME"),
	}
	ipd.initServer()

	// Remove a stale socket before certificate loading. Otherwise a missing or
	// invalid certificate can leave the CNI pointing at a dead local server.
	if pathExist(IpamdServiceSocket) {
		if err := os.Remove(IpamdServiceSocket); err != nil {
			return fmt.Errorf("remove stale ipamd socket: %v", err)
		}
	}

	tlsOptions, err := mtlsOptionsFromEnv(ipd.nodeName)
	if err != nil {
		return fmt.Errorf("parse ipamd TLS options: %v", err)
	}
	tlsMaterial, err := newCertReloader(tlsOptions, ipd.nodeName, ipd.nodeIpAddr.IP)
	if err != nil {
		ulog.Warnf("Load local ipamd certificate failed, requesting a CSR: %v", err)
		var kubeletClient *kubernetes.Clientset
		kubeletClient, err = kubeclient.GetKubeletClient()
		if err != nil {
			return fmt.Errorf("initialize ipamd CSR client: %v", err)
		}
		tlsMaterial, err = requestMTLSMaterial(context.Background(), tlsOptions, ipd.nodeName, ipd.nodeIpAddr.IP, kubeletClient)
		if err != nil {
			return fmt.Errorf("request ipamd TLS material: %v", err)
		}
	}
	ipd.tlsMaterial = tlsMaterial
	tcpServer, err := newPeerGRPCServer(ipd, tlsMaterial)
	if err != nil {
		return fmt.Errorf("create peer gRPC server: %v", err)
	}
	localServer := newLocalGRPCServer(ipd)
	versionCtx, cancelVersionLoad := context.WithTimeout(context.Background(), versionLoadTimeout)
	cniVersion, versionErr := loadCNIVersion(versionCtx, cniBinaryPath)
	cancelVersionLoad()
	if versionErr != nil {
		ulog.Errorf("Load CNI version error; local version endpoint will return 503: %+v", versionErr)
	}
	versionServer := newVersionHTTPServer(cniVersion, versionErr)
	err = ipd.migrateV1BoltDB()
	if err != nil {
		return fmt.Errorf("failed to migrate v1 bolt db: %v", err)
	}
	ulog.Infof("Start ipamd on node %v %v, kubernetes version: %v", os.Getenv("KUBE_NODE_NAME"), ipd.hostId, ipd.k8sVersion)

	go ipd.ipPoolWatermarkManager()
	go ipd.reconcile()

	ability, err := uapi.GetAbility()
	if err != nil {
		ulog.Fatalf("Get instance ability error: %v", err)
	}
	if ability.SupportUNI {
		go func() {
			err = startDevicePlugin()
			if err != nil {
				ulog.Fatalf("Start device plugin for UNI error: %v", err)
			}
		}()
	}

	socketListenr, err := net.Listen("unix", IpamdServiceSocket)
	ulog.Flush()
	if err != nil {
		ulog.Fatalf("listen socket: %v", err)
	}
	if err := os.Chmod(IpamdServiceSocket, 0600); err != nil {
		socketListenr.Close()
		ulog.Fatalf("chmod socket %s: %v", IpamdServiceSocket, err)
	}
	ulog.Infof("Unix socket %s permissions set to 0600", IpamdServiceSocket)

	tcpListener, err := net.Listen("tcp", ipd.tcpAddr)
	if err != nil {
		ulog.Fatalf("listen tcp: %v", err)
	}
	versionListener, err := net.Listen("tcp4", versionServer.Addr)
	if err != nil {
		ulog.Errorf("Listen IPAMD HTTP server error; version and log endpoints are disabled: %+v", err)
	}

	go cleanUpOnTermination(localServer, tcpServer, versionServer, ipd)

	errChan := make(chan error, 2)
	go func() {
		ulog.Infof("Start to serve socket: %s", IpamdServiceSocket)
		errChan <- errors.Wrap(localServer.Serve(socketListenr), "ipamd.Start serve socket")
	}()
	go func() {
		ulog.Infof("Start to serve tcp with mTLS: %s", ipd.tcpAddr)
		errChan <- errors.Wrap(tcpServer.Serve(tcpListener), "ipamd.Start serve tcp")
	}()
	if versionListener != nil {
		go func() {
			ulog.Infof(
				"Start IPAMD HTTP endpoints: http://%s%s, http://%s%s",
				versionServer.Addr,
				versionEndpointPath,
				versionServer.Addr,
				logTailEndpointPath,
			)
			if err := versionServer.Serve(versionListener); err != nil && !errors.Is(err, http.ErrServerClosed) {
				ulog.Errorf("Serve IPAMD HTTP error; core services remain available: %+v", err)
			}
		}()
	}

	err = <-errChan
	return errors.Wrap(err, "ipamd.Start server stopped")
}

func (s *ipamServer) initServer() {
	// About k8s version
	k8sVersion, err := s.kubeClient.ServerVersion()
	if err != nil {
		ulog.Fatalf("Cannot get k8s apiserver version, %v", err)
	}
	s.k8sVersion = k8sVersion.String()
	// About node itself
	hostId, err := s.getKubeNodeLabel(os.Getenv("KUBE_NODE_NAME"), KubeNodeLabelUhostID)
	if err != nil {
		ulog.Fatalf("Cannot get host id for node %v", os.Getenv("KUBE_NODE_NAME"))
	}
	s.hostId = hostId
	zoneId, err := s.getKubeNodeLabel(os.Getenv("KUBE_NODE_NAME"), KubeNodeZoneKey)
	if err != nil {
		zoneId, err = s.getKubeNodeLabel(os.Getenv("KUBE_NODE_NAME"), KubeNodeZoneTopologyKey)
		if err != nil {
			ulog.Fatalf("Cannot get zone id for node %v", os.Getenv("KUBE_NODE_NAME"))
		}
	}
	s.zoneId = zoneId

	// Fetch node's master network device ip address
	nodeIp, err := iputils.GetNodeIPAddress("")
	if err != nil {
		ulog.Fatalf("Cannot get node IP address, %v", err)
	} else {
		s.nodeIpAddr = nodeIp
	}

	masterMacAddress, err := iputils.GetNodeMacAddress("")
	if err != nil {
		ulog.Fatalf("Cannot get node MAC address, %v", err)
	}
	s.masterMacAddress = masterMacAddress

	ip := s.nodeIpAddr.IP.String()
	s.tcpAddr = os.Getenv("LISTEN_TCP_ADDR")
	if s.tcpAddr == "" {
		s.tcpAddr = fmt.Sprintf("%s:%d", ip, DefaultListenTCPPort)
	}

	s.dbHandler, err = database.BoltHandler(storageFile)
	if err != nil {
		ulog.Fatalf("Create boltdb file handler for %s error: %v", storageFile, err)
	}
	s.networkDB, err = database.NewBolt[rpc.PodNetwork](NetworkDBName, s.dbHandler)
	if err != nil {
		ulog.Fatalf("Init network database error: %v", err)
	}
	s.poolDB = make(map[string]database.Database[rpc.PodNetwork], 1)
	s.cooldownDB, err = database.NewBolt[CooldownItem](CooldownDBName, s.dbHandler)
	if err != nil {
		ulog.Fatalf("Init cooldown database error: %v", err)
	}

	clusterInfo, err := s.uapiListUK8SCluster()
	if err != nil {
		ulog.Errorf("List uk8s clusterInfo error: %v", err)
	} else {
		_, svcCIDR, err := net.ParseCIDR(clusterInfo.ServiceCIDR)
		if err != nil {
			ulog.Errorf("Parse svc cidr %s failed, %v", clusterInfo.ServiceCIDR, err)
			s.svcCIDR = nil
		} else {
			s.svcCIDR = svcCIDR
		}
	}
}

func (s *ipamServer) migrateV1BoltDB() error {
	oldPool, err := database.NewBolt[rpc.PodNetwork](PoolDBName, s.dbHandler)
	if err != nil {
		return fmt.Errorf("failed to open old pool database %s: %v", PoolDBName, err)
	}

	defaultSubnet := s.uapi.SubnetID()
	defaultMacAddr := s.masterMacAddress

	count, err := oldPool.Count()
	if err != nil {
		return err
	}
	if count == 0 {
		ulog.Infof("No ip in old v1 pool database %s, skip migration", PoolDBName)
		return nil
	}

	ulog.Infof("Found %d ip in old v1 pool database %s, start migration", count, PoolDBName)
	newPool, err := s.getPool("", true)
	if err != nil {
		return fmt.Errorf("failed to get new pool database: %v", err)
	}

	for {
		kv, err := oldPool.Pop()
		if err != nil {
			if database.IsEOF(err) {
				ulog.Infof("Migration from old v1 pool database %s finished", PoolDBName)
				break
			}
			return err
		}

		// Fill v2 info
		kv.Value.SubnetID = defaultSubnet
		kv.Value.MacAddress = defaultMacAddr

		ulog.Infof("Migrate v1 pod network %s: %+v", kv.Key, kv.Value)
		err = newPool.Put(kv.Key, kv.Value)
		if err != nil {
			return fmt.Errorf("failed to put migrated pod network %s: %v", kv.Key, err)
		}
	}

	return nil
}

// Remove socket file on my termination.
// Remove any pre-allocated secondary vpc ip.
func cleanUpOnTermination(localServer, tcpServer *grpc.Server, versionServer *http.Server, ipd *ipamServer) {
	quit := make(chan os.Signal, 1)
	signal.Notify(quit, os.Interrupt, syscall.SIGINT, syscall.SIGTERM)
	sig := <-quit
	ulog.Infof("Receive signal %+v, will stop myself gracefully", sig)
	chanStopLoop <- true

	shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	if err := versionServer.Shutdown(shutdownCtx); err != nil {
		ulog.Errorf("Stop IPAMD HTTP server error: %+v", err)
	}
	cancel()

	err := ipd.dbHandler.Close()
	if err != nil {
		ulog.Errorf("Close boltdb handler error: %v", err)
	}

	localServer.Stop()
	tcpServer.Stop()

	ulog.Infof("Good Bye!")
	ulog.Flush()
	os.Exit(0)
}
