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

package main

import (
	"fmt"
	"net"
	"os"
	"runtime"
	"strings"
	"time"

	"github.com/cockroachdb/errors"
	"github.com/ucloud/uk8s-cni-vpc/config"
	"github.com/ucloud/uk8s-cni-vpc/pkg/arping"
	"github.com/ucloud/uk8s-cni-vpc/pkg/iputils"
	"github.com/ucloud/uk8s-cni-vpc/pkg/lockfile"
	"github.com/ucloud/uk8s-cni-vpc/pkg/portmap"
	"github.com/ucloud/uk8s-cni-vpc/pkg/ulog"
	vs "github.com/ucloud/uk8s-cni-vpc/pkg/version"

	"github.com/containernetworking/cni/pkg/skel"
	"github.com/containernetworking/cni/pkg/types"
	"github.com/containernetworking/cni/pkg/types/current"
	"github.com/containernetworking/cni/pkg/version"
	"github.com/containernetworking/plugins/pkg/ip"
	"github.com/containernetworking/plugins/pkg/ns"
	"github.com/joho/godotenv"
	"github.com/vishvananda/netlink"
)

func init() {
	// this ensures that main runs only on main thread (thread group leader).
	// since namespace ops (unshare, setns) are done for a single thread, we
	// must ensure that the goroutine does not jump from OS thread to thread
	runtime.LockOSThread()
}

// loadSandboxArgs parses args from a string in the form "K=V;K2=V2;..."
// This are CNI_ARGS for sandbox containers passed by kubelet
func loadSandboxArgs(args string) map[string]string {
	ret := make(map[string]string, 0)
	pairs := strings.Split(args, ";")
	for _, pair := range pairs {
		kv := strings.Split(pair, "=")
		if len(kv) != 2 {
			continue
		}
		keyString := kv[0]
		valueString := kv[1]
		ret[keyString] = valueString
	}
	return ret
}

func cmdVersion(args *skel.CmdArgs) error {
	return nil
}

func cmdArgsString(args *skel.CmdArgs) string {
	stdin := string(args.StdinData)
	stdin = strings.ReplaceAll(stdin, "\n", "")
	return fmt.Sprintf("container: %s, netns: %s, ifname: %s, args: %s, path: %s, stdin: %s",
		args.ContainerID, args.Netns, args.IfName, args.Args, args.Path, stdin)
}

// cmdAdd is called for ADD requests
func cmdAdd(args *skel.CmdArgs) (retErr error) {
	releaseLock := lockfile.MustAcquire()
	defer releaseLock()

	ulog.Infof("CmdAdd, %s", cmdArgsString(args))
	conf, err := config.ParsePlugin(args.StdinData)
	if err != nil {
		ulog.Errorf("Parse cmdAdd config error: %v", err)
		return fmt.Errorf("failed to parse cmdadd config: %v", err)
	}

	if err := ensurePodMetadataBlocked(); err != nil {
		return err
	}

	podArgs := loadSandboxArgs(args.Args)
	podName := podArgs["K8S_POD_NAME"]
	podNS := podArgs["K8S_POD_NAMESPACE"]
	sandBoxId := podArgs["K8S_POD_INFRA_CONTAINER_ID"]
	netNS := os.Getenv("CNI_NETNS")

	// To assign a VPC IP for pod
	assignment, err := assignPodIp(podName, podNS, netNS, sandBoxId)
	if err != nil {
		ulog.Errorf("Assign a vpc ip for pod %s/%s error: %v", podName, podNS, err)
		return fmt.Errorf("failed to assign ip: %v", err)
	}
	pn := assignment.network
	fromIpam := assignment.fromIPAMD

	var natGWOutgoingIPAdded bool
	rollbackNATGWOutgoingIP := func() error {
		if !natGWOutgoingIPAdded {
			return nil
		}
		if cleanupErr := deleteNATGWOutgoingIP(pn.VPCIP); cleanupErr != nil {
			return cleanupErr
		}
		natGWOutgoingIPAdded = false
		return nil
	}
	defer func() {
		if retErr != nil {
			retErr = errors.CombineErrors(retErr, rollbackNATGWOutgoingIP())
		}
	}()

	rollbackReleaseIP := func() {
		if cleanupErr := rollbackNATGWOutgoingIP(); cleanupErr != nil {
			ulog.Warnf("Rollback NAT gateway outgoing state for IP %s error: %+v", pn.VPCIP, cleanupErr)
		}
		err = releasePodIp(podName, podNS, sandBoxId, pn)
		if err != nil {
			ulog.Errorf("Release ip %s after failure error: %v, ip might leak", pn.VPCIP, err)
		}
	}

	var masterInterface string
	if !pn.DedicatedUNI && strings.HasPrefix(pn.InterfaceID, "uni-") {
		link, err := iputils.GetLinkByMac(pn.MacAddress)
		if err == nil {
			masterInterface = link.Attrs().Name
		}
	}
	if masterInterface == "" {
		masterInterface = iputils.GetMasterInterface()
	}
	ulog.Infof("pod %s/%s master interface: %s", podNS, podName, masterInterface)
	mface, err := net.InterfaceByName(masterInterface)
	if err != nil {
		ulog.Errorf("Get MTU for %s error: %v", masterInterface, err)
		rollbackReleaseIP()
		return fmt.Errorf("failed to get interface MTU: %v", err)
	}
	mtu := mface.MTU
	ulog.Infof("pod %s/%s mtu: %d", podNS, podName, mtu)
	if !fromIpam {
		err = ensureProxyArp(masterInterface)
		if err != nil {
			ulog.Errorf("Enable %s proxy arp error: %v", masterInterface, err)
			rollbackReleaseIP()
			return fmt.Errorf("failed to enable proxy arp: %v", err)
		}
		conflict, err := arping.DetectIpConflictWithGratuitousArp(net.ParseIP(pn.VPCIP), masterInterface)
		if err != nil {
			ulog.Errorf("Detect conflict for ip %v of pod %v error: %v", pn.VPCIP, podName, err)
			rollbackReleaseIP()
			return fmt.Errorf("failed to detect conflict: %v", err)
		}
		if conflict {
			ulog.Errorf("IP %v is still in conflict after retrying for pod %v", pn.VPCIP, podName)
			rollbackReleaseIP()
			return ErrIPConflict
		}
	}

	// 决定该 Pod 是否走 NAT 网关出口：
	natGWOutgoingEnabled := assignment.natGWOutgoingEnabled
	if pn.DedicatedUNI && pn.EIPID == "" {
		natGWOutgoingEnabled = true
	}
	if natGWOutgoingEnabled {
		var natErr error
		natGWOutgoingIPAdded, natErr = syncNATGWOutgoingIP(pn.VPCIP, natGWOutgoingEnabled)
		if natErr != nil {
			natGWOutgoingIPAdded = false
			ulog.Warnf(
				"Sync NAT gateway outgoing state for IP %s failed: %+v",
				pn.VPCIP,
				natErr,
			)
		}
	}

	// 该 Pod 使用了专有 UNI，UNI 已经由 ipamd 移入 Pod 的网络命名空间，因此无需创建 veth pair。
	if !pn.DedicatedUNI {
		// We need to setup vethpair to pod's network namespace
		err = setupPodVethNetwork(podName, podNS, netNS, sandBoxId, masterInterface, pn, mtu)
		if err != nil {
			ulog.Errorf("Setup pod veth network error: %v", err)
			rollbackReleaseIP()
			return fmt.Errorf("failed to setup veth network: %v", err)
		}
	} else {
		// 独占 UNI 的 Pod 会直接访问元数据地址，节点级的 ucni+ 规则匹配不到，
		// 因此需要在该 Pod 的命名空间内单独屏蔽。
		if err = ensureDedicatedUNIMetadataBlocked(netNS); err != nil {
			ulog.Errorf("Block metadata access inside pod netns error: %v", err)
			rollbackReleaseIP()
			return fmt.Errorf("failed to block metadata access: %v", err)
		}
	}

	// ip_local_port_range
	err = setNodePortRange(podName, podNS, netNS, sandBoxId, pn)
	if err != nil {
		ulog.Errorf("Set node port range network error: %v", err)
		rollbackReleaseIP()
		return fmt.Errorf("failed to set node port: %v", err)
	}

	result := &current.Result{}
	// Fill result DNS
	result.DNS = parseDNSConfig()
	// Fill result ipconfig
	ipconfig := &current.IPConfig{
		// TODO: support v6
		Version: "4",
		Address: net.IPNet{
			IP:   net.ParseIP(pn.VPCIP),
			Mask: net.IPMask(net.ParseIP(pn.Mask)),
		},
		Gateway:   net.ParseIP(pn.Gateway),
		Interface: current.Int(0),
	}
	result.IPs = append(result.IPs, ipconfig)
	// Fill result interface
	itface := &current.Interface{
		// We need to use eth0 to virualize slave interfaces during next phase: ipvlan
		Name:    "eth0",
		Mac:     pn.MacAddress,
		Sandbox: netNS,
	}
	result.Interfaces = append(result.Interfaces, itface)
	routes, err := getRoutes()
	if err != nil {
		result.Routes = routes
	}

	err = addPodNetworkRecord(podName, podNS, sandBoxId, pn)
	if err != nil {
		ulog.Errorf("Record pod network info for %s/%s, sandbox: %s, ip: %s, error: %v", podName, podNS, sandBoxId, pn.VPCIP, err)
		return fmt.Errorf("failed to add pod network record: %v", err)
	}
	// Fill result routes
	ulog.Infof("[Result]: %+v", result)
	conf.PrevResult = result
	err = portmap.CmdAdd(args, conf)
	if err != nil {
		return fmt.Errorf("portmap add error: %v", err)
	}
	return nil
}

// cmdDel is called for DELETE requests
func cmdDel(args *skel.CmdArgs) error {
	releaseLock := lockfile.MustAcquire()
	defer releaseLock()

	ulog.Infof("CmdDel, %s", cmdArgsString(args))
	conf, err := config.ParsePlugin(args.StdinData)
	if err != nil {
		ulog.Errorf("Parse cmdDel config error: %v", err)
		return err
	}
	podArgs := loadSandboxArgs(args.Args)
	podName := podArgs["K8S_POD_NAME"]
	podNS := podArgs["K8S_POD_NAMESPACE"]
	netNS := os.Getenv("CNI_NETNS")
	sandBoxId := podArgs["K8S_POD_INFRA_CONTAINER_ID"]
	_ = conf
	pn, err := getPodNetworkRecord(podName, podNS, sandBoxId)
	if err != nil {
		// podIP may be deleted in previous CNI DEL action
		ulog.Warnf("Get pod IP from local storage for pods %s, sandbox %v error: %v", podName, sandBoxId, err)
		return nil
	}
	// podIP may be deleted in previous CNI DEL action
	if pn != nil && len(pn.VPCIP) > 0 {
		ulog.Infof("Pod network info %+v", pn)
		if err = deleteNATGWOutgoingIP(pn.VPCIP); err != nil {
			ulog.Warnf("Delete NAT gateway outgoing IP %s error: %v", pn.VPCIP, err)
		}
		// ip rule 只会为共享 UNI 上的辅助 IP 添加，独占 UNI 的路由由 ipamd 自行配置。
		if !pn.DedicatedUNI {
			if err = cleanUpIPRoutePolicy(pn.VPCIP); err != nil {
				return fmt.Errorf("fail to clean up ip rules: %v", err)
			}
		}
		if err = releasePodIp(podName, podNS, sandBoxId, pn); err != nil {
			return fmt.Errorf("failed to release pod ip %v, %v", pn.VPCIP, err)
		}
		if err = delPodNetworkRecord(podName, podNS, sandBoxId); err != nil {
			ulog.Warnf("Delete pod network record of %s/%s error: %v", podName, podNS, err)
		}
	}

	err = portmap.CmdDel(args, conf)
	if err != nil {
		return err
	}

	ifname := os.Getenv("CNI_IFNAME")
	// 对于独占 UNI 的 Pod，命名空间内的网卡就是 UNI 本身。它的生命周期（在 VPC 中
	// detach + delete）由 ipamd 负责，因此这里不能删除该链路，否则 UNI 会在 ipamd
	// 释放它之前就被销毁。
	if pn == nil || !pn.DedicatedUNI {
		if netNS != "" && ifname != "" {
			// The container manager can delete the interface for us, but this is unreliable that
			// sometimes the container manager will fail to delete the interface for various reasons.
			// So we need to manually perform a cleanup here to avoid interface leaks.
			err = ns.WithNetNSPath(netNS, func(_ ns.NetNS) error {
				iface, err := netlink.LinkByName(ifname)
				if err != nil {
					// The interface might be deleted by container manager, we can skip
					// deleting safely.
					if _, ok := err.(netlink.LinkNotFoundError); ok {
						return nil
					}
					return fmt.Errorf("failed to get netlink %s: %v", ifname, err)
				}
				err = netlink.LinkDel(iface)
				if err != nil && err == ip.ErrLinkNotFound {
					return nil
				}
				return err
			})
			if err != nil {
				return fmt.Errorf("failed to delete interface %s in %s: %v", ifname, netNS, err)
			}
		}
	}
	return err
}

func parseDNSConfig() types.DNS {
	dns := dnsReadConfig("/etc/resolve.conf")
	result := types.DNS{}
	result.Nameservers = dns.Servers
	result.Search = dns.Search
	return result
}

func getRoutes() (routes []*types.Route, err error) {
	links, err := netlink.LinkList()
	if err != nil {
		return
	}
	for _, link := range links {
		rs, e := netlink.RouteList(link, netlink.FAMILY_V4)
		if e != nil {
			err = e
			return
		}

		for _, r := range rs {
			if r.Dst != nil {
				routes = append(routes, &types.Route{Dst: *r.Dst, GW: r.Gw})
			} else {
				dst := net.IPNet{IP: nil, Mask: nil}
				routes = append(routes, &types.Route{Dst: dst, GW: r.Gw})
			}
		}
	}
	return
}

// Process exit itself in case of hang for a long time
func tickSuicide(done chan bool) {
	tick := time.NewTimer(180 * time.Second)
	select {
	case <-tick.C:
		{
			stackRecord := make([]byte, 8192)
			stackLen := runtime.Stack(stackRecord, true)
			ulog.Fatalf("cnivpc process(%d) has been running over a long time, will exit myself\n%s",
				os.Getpid(), stackRecord[:stackLen-1])
		}
	case <-done:
		return
	}
}

const envFilePath = "/etc/kubernetes/ucloud"

func main() {
	// Print version
	if len(os.Args) == 2 && os.Args[1] == "version" {
		vs.Show()
		os.Exit(0)
	}

	ulog.BinaryMode("/var/log/cnivpc.log")

	_, err := os.Stat(envFilePath)
	if err != nil {
		if os.IsNotExist(err) {
			ulog.Warnf("Env file %s not found", envFilePath)
		} else {
			ulog.Errorf("Check env file %s error: %v", envFilePath, err)
		}
	} else {
		err = godotenv.Load(envFilePath)
		if err != nil {
			ulog.Errorf("Load env file %s error: %v", envFilePath, err)
		}
	}

	about := fmt.Sprintf("ucloud-uk8s-cnivpc version %s", vs.CNIVersion)

	done := make(chan bool, 1)
	go tickSuicide(done)
	skel.PluginMain(cmdAdd, cmdVersion, cmdDel, version.All, about)
	done <- true
}
