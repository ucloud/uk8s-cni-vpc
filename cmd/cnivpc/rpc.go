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
	"cmp"
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/cockroachdb/errors"
	"github.com/ucloud/ucloud-sdk-go/services/vpc"
	"github.com/ucloud/ucloud-sdk-go/ucloud"
	"github.com/ucloud/ucloud-sdk-go/ucloud/request"
	podnetworkingv1beta1 "github.com/ucloud/uk8s-cni-vpc/kubernetes/apis/podnetworking/v1beta1"
	"github.com/ucloud/uk8s-cni-vpc/pkg/database"
	"github.com/ucloud/uk8s-cni-vpc/pkg/ipamd"
	"github.com/ucloud/uk8s-cni-vpc/pkg/iputils"
	"github.com/ucloud/uk8s-cni-vpc/pkg/kubeclient"
	"github.com/ucloud/uk8s-cni-vpc/pkg/uapi"
	"github.com/ucloud/uk8s-cni-vpc/pkg/ulog"
	"github.com/ucloud/uk8s-cni-vpc/rpc"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	v1 "k8s.io/api/core/v1"
	k8serr "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

const (
	IpamdServiceSocket = "unix:" + ipamd.IpamdServiceSocket
	CNIVpcDbName       = "cni-vpc-network"
	storageFile        = "/opt/cni/networkbolt.db"

	UAPIErrorIPNotExst       = 58221
	DefaultPodNetworkingName = ipamd.DefaultPodNetworkingName
)

type subnetAvailableIP struct {
	id           string
	availableIPs int
}

// Get local bolt db storage for cni-vpc-network
func accessToPodNetworkDB(dbName, storageFile string) (database.Database[rpc.PodNetwork], error) {
	db, err := database.BoltHandler(storageFile)
	if err != nil {
		ulog.Errorf("Create boltdb file handler error: %v", err)
		return nil, err
	}
	return database.NewBolt[rpc.PodNetwork](dbName, db)
}

func getPodNetworkingConfig(pod *v1.Pod) (*podnetworkingv1beta1.PodNetworking, string, error) {
	ability, err := uapi.GetAbility()
	if err != nil {
		return nil, "", fmt.Errorf("failed to get instance ability: %v", err)
	}
	if !ability.SupportUNI {
		ulog.Infof("Current uhost does not support UNI, ignore podnetworking config")
		return nil, "", nil
	}

	podName, podNS := pod.Name, pod.Namespace
	nodeName := pod.Spec.NodeName
	disable := pod.Annotations[ipamd.AnnotationPodNetworkingDisable]
	if disable == "true" {
		// User disable podnetworking manually
		ulog.Infof("pod %s/%s disabled podnetworking", podNS, podName)
		return nil, nodeName, nil
	}

	pnName := pod.Annotations[ipamd.AnnotationPodNetworkingName]
	if pnName == "" {
		pnName = DefaultPodNetworkingName
	}

	crdClient, err := kubeclient.GetNodeCRDClient()
	if err != nil {
		return nil, "", fmt.Errorf("failed to get crd kube client: %v", err)
	}
	podnet, err := crdClient.VpcV1beta1().PodNetworkings().Get(context.TODO(), pnName, metav1.GetOptions{})
	if err != nil {
		// 当指定了自定义的 podnetworking 且无法查到时，也要阻塞 pod 创建
		if k8serr.IsNotFound(err) && pnName == DefaultPodNetworkingName {
			return nil, nodeName, nil
		}
		return nil, "", fmt.Errorf("failed to get podnetworking with name %s: %v", pnName, err)
	}
	if len(podnet.Spec.SubnetIds) == 0 {
		return nil, "", fmt.Errorf("podnetworking %s has no subnet", pnName)
	}

	if len(podnet.Spec.SecurityGroupIds) == 0 && ability.SecGroup {
		return nil, "", errors.New("inconsistency error: node has secgroup but podnetworking config has not")
	}

	if len(podnet.Spec.SecurityGroupIds) > 0 && !ability.SecGroup {
		// Ignore podnetworking security group config when uhost does not support
		ulog.Warnf("Current uhost does not enable security group, ignore podnetworking security group config")
		podnet.Spec.SecurityGroupIds = nil
	}

	return podnet, nodeName, nil
}

type podIPAssignment struct {
	network              *rpc.PodNetwork
	fromIPAMD            bool
	natGWOutgoingEnabled bool
}

// If there is ipamd daemon service, use ipamd to allocate Pod Ip;
// if not, do this on myself.
func assignPodIp(podName, podNS, netNS, sandboxId string) (*podIPAssignment, error) {
	kubeClient, err := kubeclient.GetNodeClient()
	if err != nil {
		return nil, fmt.Errorf("failed to get node kube client: %v", err)
	}

	// 申请了 UNI 设备的 Pod 会获得一块独占 UNI，该 UNI 会被移入它的网络命名空间，UNI 的主 IP 即作为 Pod IP。这条路径只能由 ipamd 完成，
	// 因为 UNI/EIP 的生命周期由 ipamd 管理。
	pod, err := kubeClient.CoreV1().Pods(podNS).Get(context.TODO(), podName, metav1.GetOptions{})
	if err != nil {
		return nil, fmt.Errorf("failed to get pod %s/%s: %v", podNS, podName, err)
	}

	pnConfig, nodeName, err := getPodNetworkingConfig(pod)
	if err != nil {
		return nil, err
	}

	// PodNetworking 的优先级高于独占 UNI：集群配置了独立子网（PodNetworking CR）时，
	// 该 Pod 走 PodNetworking 的子网路径，忽略 UNI/EIP 注解。
	needDedicatedUNI, _ := ipamd.PodNeedDedicatedUNI(pod)
	if needDedicatedUNI && pnConfig != nil {
		ulog.Warnf("Pod %s/%s requests a dedicated UNI, but it uses podnetworking, ignore the UNI/EIP annotations", podNS, podName)
	}
	if needDedicatedUNI && pnConfig == nil {
		conn, err := grpc.Dial(IpamdServiceSocket,
			grpc.WithTransportCredentials(insecure.NewCredentials()))
		if err != nil {
			return nil, fmt.Errorf("pod %s/%s requests a dedicated UNI, but ipamd is not available: %v", podNS, podName, err)
		}
		defer conn.Close()
		c := rpc.NewCNIIpamClient(conn)
		if !enabledIpamd(c) || !ipamdSupportMultiSubnet(c) {
			return nil, fmt.Errorf("pod %s/%s requests a dedicated UNI, but ipamd is not ready", podNS, podName)
		}
		ip, err := allocateSecondaryIPFromIpamd(c, nil, podName, podNS, netNS, sandboxId)
		if err != nil {
			return nil, fmt.Errorf("failed to call ipamd: %v", err)
		}
		if !ip.DedicatedUNI {
			// Pod 申请了独占 UNI，但当前运行的 ipamd 不支持（例如部署的是旧版本）。
			// 此时直接报错，而不是悄悄给该 Pod 分配一个共享 IP。
			return nil, fmt.Errorf("pod %s/%s requests a dedicated UNI, but ipamd does not support it, please upgrade ipamd", podNS, podName)
		}
		return &podIPAssignment{
			network:   ip,
			fromIPAMD: true,
		}, nil
	}

	var natGWOutgoingEnabled bool
	var uni *vpc.NetworkInterface
	if pnConfig != nil {
		natGWOutgoingEnabled = pnConfig.Spec.NATGWOutgoingEnabled
		uni, err = initPodNetworking(pnConfig, nodeName)
		if err != nil {
			return nil, err
		}
	}

	conn, err := grpc.Dial(IpamdServiceSocket,
		grpc.WithTransportCredentials(insecure.NewCredentials()))
	// request ipamd only if pod is not bound to podnetworking resource
	if err == nil {
		// There are two prerequisites for using ipamd:
		// 1. The connection is successfully established, that is, Dial ok.
		// 2. Check ipamd with ping request, it is in a healthy state.
		defer conn.Close()
		c := rpc.NewCNIIpamClient(conn)
		if enabledIpamd(c) && ipamdSupportMultiSubnet(c) {
			ip, err := allocateSecondaryIPFromIpamd(c, uni, podName, podNS, netNS, sandboxId)
			if err != nil {
				return nil, fmt.Errorf("failed to call ipamd: %v", err)
			}
			return &podIPAssignment{
				network:              ip,
				fromIPAMD:            true,
				natGWOutgoingEnabled: natGWOutgoingEnabled,
			}, nil
		}
	}

	enableStaticIP, _, err := ipamd.IsPodEnableStaticIP(kubeClient, podName, podNS)
	if err != nil {
		return nil, fmt.Errorf("failed to check pod static ip enable: %v", err)
	}
	if enableStaticIP {
		// If pod enable static ip, we donot allow it to allocate ip without ipamd
		return nil, fmt.Errorf("pod %s/%s enable static ip, but ipamd is not enabled", podNS, podName)
	}

	// ipamd not available, directly call vpc to allocate IP
	ip, err := allocateSecondaryIP(uni, podName, podNS, sandboxId)
	if err != nil {
		return nil, fmt.Errorf("failed to setup secondary ip: %v", err)
	}
	return &podIPAssignment{
		network:              ip,
		natGWOutgoingEnabled: natGWOutgoingEnabled,
	}, nil
}

// If there is ipamd daemon service, use ipamd to release Pod Ip;
// if not, do this on myself.
func releasePodIp(podName, podNS, sandboxId string, pn *rpc.PodNetwork) error {
	conn, err := grpc.Dial(IpamdServiceSocket,
		grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		// 无法连接 ipamd 的 gRPC unix domain socket。
		// 如果该 Pod 独占 UNI，则把清理工作留给 ipamd 重装后处理，否则 UNI/EIP 可能
		// 会泄漏，或者在 Pod 网络命名空间仍在使用它的时候被删除。
		if pn.DedicatedUNI {
			ulog.Warnf("ipamd is unavailable, leave the dedicated UNI %s of pod %s/%s to ipamd", pn.InterfaceID, podNS, podName)
			return nil
		}
		return deallocateSecondaryIP(pn)
	}
	defer conn.Close()
	c := rpc.NewCNIIpamClient(conn)
	if enabledIpamd(c) && ipamdSupportMultiSubnet(c) {
		return deallocateSecondaryIPFromIpamd(c, podName, podNS, sandboxId, pn)
	} else {
		if pn.DedicatedUNI {
			ulog.Warnf("ipamd is not ready, leave the dedicated UNI %s of pod %s/%s to ipamd", pn.InterfaceID, podNS, podName)
			return nil
		}
		return deallocateSecondaryIP(pn)
	}
}

func allocateSecondaryIP(uni *vpc.NetworkInterface, podName, podNS, sandboxID string) (*rpc.PodNetwork, error) {
	client, err := uapi.NewClient()
	if err != nil {
		return nil, fmt.Errorf("failed to init uapi client: %v", err)
	}
	vpccli, err := client.VPCClient()
	if err != nil {
		return nil, fmt.Errorf("failed to init vpc client: %v", err)
	}
	var subnetId, objectId, macAddr string
	if uni != nil {
		subnetId, objectId, macAddr = uni.SubnetId, uni.InterfaceId, uni.MacAddress
	} else {
		subnetId = client.SubnetID()
		macAddr, err = iputils.GetNodeMacAddress("")
		if err != nil {
			return nil, fmt.Errorf("failed to get addr: %v", err)
		}
		objectId, err = uapi.GetObjectIDForSecondaryIP()
		if err != nil {
			objectId = client.InstanceID()
		}
	}

	req := vpccli.NewAllocateSecondaryIpRequest()
	req.Zone = ucloud.String(client.AvailabilityZone())
	req.VPCId = ucloud.String(client.VPCID())
	req.SubnetId = ucloud.String(subnetId)
	req.Mac = ucloud.String(macAddr)
	req.ObjectId = ucloud.String(objectId)
	resp, err := vpccli.AllocateSecondaryIp(req)
	if err != nil {
		ulog.Errorf("AllocateSecondaryIp for unetwork api service error: %v", err)
		return nil, fmt.Errorf("failed to call api: %v", err)
	}

	ulog.Infof("AllocateSecondaryIp %s to %s success", resp.IpInfo.Ip, objectId)
	// Record PodNetwork Information in local storage
	pn := rpc.PodNetwork{
		PodName:      podName,
		PodNS:        podNS,
		SandboxID:    sandboxID,
		DedicatedUNI: false,
		VPCIP:        resp.IpInfo.Ip,
		VPCID:        resp.IpInfo.VPCId,
		SubnetID:     resp.IpInfo.SubnetId,
		Gateway:      resp.IpInfo.Gateway,
		Mask:         resp.IpInfo.Mask,
		MacAddress:   resp.IpInfo.Mac,
		CreateTime:   time.Now().Unix(),
	}
	if strings.HasPrefix(objectId, "uni-") {
		pn.InterfaceID = objectId
	}
	return &pn, nil
}

func initPodNetworking(pnConfig *podnetworkingv1beta1.PodNetworking, nodeName string) (*vpc.NetworkInterface, error) {
	client, err := uapi.NewClient()
	if err != nil {
		return nil, fmt.Errorf("failed to init uapi client: %v", err)
	}
	vpccli, err := client.VPCClient()
	if err != nil {
		return nil, fmt.Errorf("failed to init vpc client: %v", err)
	}

	uni, err := ensureSubnetUNI(vpccli, client.VPCID(), client.InstanceID(), pnConfig.Spec.SubnetIds, pnConfig.Spec.SecurityGroupIds, pnConfig.Spec.Strategy)
	if err != nil {
		ulog.Errorf("Failed to create or attach UNI to %s: %v", client.InstanceID(), err)
		return nil, fmt.Errorf("failed to ensure UNI attached: %v", err)
	}
	if err = ensureUNIPrimaryIPRoute(uni.PrivateIpSet[0], uni.MacAddress, uni.Gateway, uni.Netmask); err != nil {
		return nil, err
	}

	primaryIP, _, err := iputils.GetNodeAddress("")
	if err != nil {
		return nil, fmt.Errorf("failed to get master interface addr: %v", err)
	}

	masterIface := iputils.GetMasterInterface()
	err = ensureMasterInterfaceRpFilter(masterIface)
	if err != nil {
		return nil, fmt.Errorf("failed to ensure master interface rp_filter: %v", err)
	}

	iptablesRulesManager, err := newIptablesRulesManager(primaryIP, masterIface)
	if err != nil {
		return nil, err
	}

	err = iptablesRulesManager.updateRules(nodeName, pnConfig.Spec.NATGWOutgoingEnabled)
	if err != nil {
		return nil, err
	}

	err = ensureConnmarkRule()
	if err != nil {
		return nil, fmt.Errorf("failed to ensure connmark rule: %v", err)
	}

	return uni, nil
}

func ensureSubnetUNI(vpccli *vpc.VPCClient, vpcId, instanceId string, subnetIds, secGroupIds []string, strategy podnetworkingv1beta1.SubnetAllocationStrategy) (uni *vpc.NetworkInterface, err error) {

	meta, err := uapi.GetMeta()
	if err != nil {
		return nil, fmt.Errorf("get metadata error: %v", err)
	}

	var interfaceId string
	defer func() {
		if interfaceId != "" {
			uni, err = describeNetworkInterface(vpccli, interfaceId)
		}
	}()

	ulog.Infof("Scheduling subnet allocation with strategy %q, candidate subnets: %v", strategy, subnetIds)
	availableSubnets := make([]subnetAvailableIP, 0, len(subnetIds))
	for _, candidateSubnetId := range subnetIds {
		availableIPs, err := getSubnetAvailableIPs(vpccli, vpcId, candidateSubnetId)
		if err != nil {
			ulog.Warnf("Check subnet %s remains ip error: %v, skip", candidateSubnetId, err)
			continue
		}
		if availableIPs <= 0 {
			ulog.Warnf("Subnet %s has no available ip, skip", candidateSubnetId)
			continue
		}
		availableSubnets = append(availableSubnets, subnetAvailableIP{
			id:           candidateSubnetId,
			availableIPs: availableIPs,
		})
	}

	ulog.Infof("Subnet allocation strategy %q checked %d/%d subnets, available ip snapshot: %s",
		strategy, len(availableSubnets), len(subnetIds), formatSubnetAvailableIPs(availableSubnets))

	selectedSubnet, ok, err := selectSubnetByAllocationStrategy(strategy, availableSubnets)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, fmt.Errorf("no available subnet in %v", subnetIds)
	}
	subnetId := selectedSubnet.id
	ulog.Infof("Subnet allocation strategy %q selected subnet %s with %d available ips",
		strategy, subnetId, selectedSubnet.availableIPs)

	for _, netIf := range meta.UHost.NetworkInterfaces {
		if netIf.SubnetId == subnetId && !netIf.Default {
			interfaceId = netIf.Id
			return
		}
	}
	uniLimit := ipamd.GetNodeUNILimits()
	if len(meta.UHost.NetworkInterfaces) >= uniLimit {
		return nil, fmt.Errorf("cannot attach more than %d UNI to %v", uniLimit, instanceId)
	}

	// No available uni for subnet, need to allocate new one
	newUni, err := createNetworkInterface(vpccli, vpcId, subnetId, secGroupIds)
	if err != nil {
		return nil, err
	}
	if len(newUni.PrivateIpSet) == 0 {
		ulog.Warnf("UNI %s has no ip, trying to delete", newUni.InterfaceId)
		deleteNetworkInterface(vpccli, newUni.InterfaceId)
		return nil, errors.New("created new UNI with no ip")
	}

	if err = attachNetworkInterface(vpccli, newUni.InterfaceId, instanceId); err != nil {
		ulog.Warnf("Attach UNI %s to %s failed, trying to delete new UNI", newUni.InterfaceId, instanceId)
		deleteNetworkInterface(vpccli, newUni.InterfaceId)
		return nil, err
	}

	ticker := time.NewTicker(3 * time.Second)
	defer ticker.Stop()
	timeout := time.After(90 * time.Second)
EXIT:
	for {
		select {
		case <-ticker.C:
			meta, err := uapi.ReloadMeta()
			if err != nil {
				continue
			}
			for _, netIf := range meta.UHost.NetworkInterfaces {
				if netIf.SubnetId == subnetId && !netIf.Default {
					interfaceId = netIf.Id
					ulog.Infof("Refresh UNI %s info from metadata server success", interfaceId)
					break EXIT
				}
			}
		case <-timeout:
			ulog.Warnf("Cannot load UNI %s info from metadata server, trying to delete", newUni.InterfaceId)
			deleteNetworkInterface(vpccli, newUni.InterfaceId)
			return nil, fmt.Errorf("timeout waiting for UNI %s to attach to instance %s",newUni.InterfaceId,instanceId)
		}
	}

	return
}

func createNetworkInterface(vpccli *vpc.VPCClient, vpcId, subnet string, secGroupIds []string) (*vpc.NetworkInterfaceInfo, error) {
	req := vpccli.NewCreateNetworkInterfaceRequest()
	req.VPCId = ucloud.String(vpcId)
	req.SubnetId = ucloud.String(subnet)
	var prioritySecGroup []vpc.CreateNetworkInterfaceParamPrioritySecGroup
	if len(secGroupIds) > 0 {
		// Set security group for this UNI
		idx := 1
		for _, secGroup := range secGroupIds {
			if !strings.HasPrefix(secGroup, "secgroup-") {
				continue
			}
			prioritySecGroup = append(prioritySecGroup, vpc.CreateNetworkInterfaceParamPrioritySecGroup{
				Priority:   ucloud.Int(idx),
				SecGroupId: ucloud.String(secGroup),
			})
			idx++
		}
	}
	if len(prioritySecGroup) > 0 {
		req.PrioritySecGroup = prioritySecGroup
		req.SecurityMode = ucloud.Int(1)
	}

	req.SetEncoder(request.NewJSONEncoder(vpccli.GetConfig(), vpccli.GetCredential()))

	resp, err := vpccli.CreateNetworkInterface(req)
	if err != nil {
		return nil, fmt.Errorf("CreateNetworkInterface from unetwork api service error: %v", err)
	}
	if resp.RetCode != 0 {
		return nil, fmt.Errorf("CreateNetworkInterface from unetwork api error %d: %s, %s", resp.RetCode, resp.Message, resp.GetRequestUUID())
	}
	ulog.Infof("Create UNI %s from subnet %s success, %s", resp.NetworkInterface.InterfaceId, subnet, resp.GetRequestUUID())
	return &resp.NetworkInterface, nil
}

func deleteNetworkInterface(vpccli *vpc.VPCClient, interfaceId string) {
	req := vpccli.NewDeleteNetworkInterfaceRequest()
	req.InterfaceId = ucloud.String(interfaceId)
	resp, err := vpccli.DeleteNetworkInterface(req)
	if err != nil {
		ulog.Errorf("DeleteNetworkInterface from unetwork api service error: %v, UNI might leak", err)
	}
	if resp.RetCode != 0 {
		ulog.Errorf("DeleteNetworkInterface from unetwork api error %d: %s, UNI might leak", resp.RetCode, resp.Message)
	}
	ulog.Infof("Delete UNI %s success, %s", interfaceId, resp.GetRequestUUID())
}

func attachNetworkInterface(vpccli *vpc.VPCClient, interfaceId, instanceId string) error {
	req := vpccli.NewAttachNetworkInterfaceRequest()
	req.InterfaceId = ucloud.String(interfaceId)
	req.InstanceId = ucloud.String(instanceId)
	resp, err := vpccli.AttachNetworkInterface(req)
	if err != nil {
		return fmt.Errorf("AttachNetworkInterface from unetwork api service error: %v", err)
	}
	if resp.RetCode == 58205 {
		if uni, err := describeNetworkInterface(vpccli, interfaceId); err == nil {
			if uni.AttachInstanceId == instanceId {
				return nil
			}
		}
	}
	if resp.RetCode != 0 {
		return fmt.Errorf("AttachNetworkInterface from unetwork api error %d: %s", resp.RetCode, resp.Message)
	}
	ulog.Infof("Attach UNI %s to %s success", interfaceId, instanceId)
	return nil
}

func describeNetworkInterface(vpccli *vpc.VPCClient, interfaceId string) (*vpc.NetworkInterface, error) {
	req := vpccli.NewDescribeNetworkInterfaceRequest()
	req.InterfaceId = []string{interfaceId}
	resp, err := vpccli.DescribeNetworkInterface(req)
	if err != nil {
		return nil, fmt.Errorf("DescribeNetworkInterface from unetwork api service error: %v", err)
	}
	if resp.RetCode != 0 {
		return nil, fmt.Errorf("DescribeNetworkInterface from unetwork api error %d: %s", resp.RetCode, resp.Message)
	}
	if len(resp.NetworkInterfaceSet) == 0 {
		return nil, fmt.Errorf("DescribeNetworkInterface %s returned empty NetworkInterfaceSet", interfaceId)
	}
	return &resp.NetworkInterfaceSet[0], nil
}

func getSubnetAvailableIPs(vpccli *vpc.VPCClient, vpc, subnet string) (int, error) {
	req := vpccli.NewDescribeSubnetRequest()
	req.ShowAvailableIPs = ucloud.Bool(true)
	req.SubnetId = ucloud.String(subnet)
	req.VPCId = ucloud.String(vpc)

	resp, err := vpccli.DescribeSubnet(req)
	if err != nil {
		return 0, fmt.Errorf("DescribeSubnet from unetwork api service error: %v", err)
	}

	if len(resp.DataSet) == 0 {
		return 0, fmt.Errorf("DescribeSubnet %s returned empty DataSet", subnet)
	}

	subnetInfo := resp.DataSet[0]
	return subnetInfo.AvailableIPs, nil
}

func validateSubnetAllocationStrategy(strategy podnetworkingv1beta1.SubnetAllocationStrategy) error {
	switch strategy {
	case "",
		podnetworkingv1beta1.SubnetAllocationStrategySequential,
		podnetworkingv1beta1.SubnetAllocationStrategyBalanced:
		return nil
	default:
		return fmt.Errorf("invalid podnetworking subnet allocation strategy %q", strategy)
	}
}

// the subnets are already filtered by availableIPs > 0
func selectSubnetByAllocationStrategy(strategy podnetworkingv1beta1.SubnetAllocationStrategy, subnets []subnetAvailableIP) (subnetAvailableIP, bool, error) {
	if err := validateSubnetAllocationStrategy(strategy); err != nil {
		return subnetAvailableIP{}, false, err
	}

	if len(subnets) == 0 {
		return subnetAvailableIP{}, false, nil
	}

	switch strategy {
	case "", podnetworkingv1beta1.SubnetAllocationStrategySequential:
		return subnets[0], true, nil
	case podnetworkingv1beta1.SubnetAllocationStrategyBalanced:
		selected := slices.MaxFunc(subnets, func(a, b subnetAvailableIP) int {
			return cmp.Compare(a.availableIPs, b.availableIPs)
		})
		return selected, true, nil
	default:
		return subnets[0], true, nil
	}
}

func formatSubnetAvailableIPs(subnets []subnetAvailableIP) string {
	if len(subnets) == 0 {
		return "none"
	}

	snapshot := make([]string, 0, len(subnets))
	for _, subnet := range subnets {
		snapshot = append(snapshot, fmt.Sprintf("%s=%d", subnet.id, subnet.availableIPs))
	}
	return strings.Join(snapshot, ", ")
}

func checkSecondaryIPExist(ip, mac, subnet string) (bool, error) {
	uapi, err := uapi.NewClient()
	if err != nil {
		return false, err
	}
	cli, err := uapi.VPCClient()
	if err != nil {
		return false, err
	}

	req := cli.NewDescribeSecondaryIpRequest()
	req.Ip = ucloud.String(ip)
	req.Mac = ucloud.String(mac)
	req.SubnetId = ucloud.String(subnet)
	req.Zone = ucloud.String(uapi.AvailabilityZone())
	req.VPCId = ucloud.String(uapi.VPCID())
	resp, err := cli.DescribeSecondaryIp(req)
	if err != nil {
		ulog.Errorf("DescribeSecondaryIp %s error: %v", ip, err)
		return false, err
	}
	if len(resp.DataSet) > 0 {
		return true, nil
	}
	return false, nil
}

func deallocateSecondaryIP(pn *rpc.PodNetwork) error {
	if pn.MacAddress == "" {
		macAddr, err := iputils.GetNodeMacAddress("")
		if err == nil {
			pn.MacAddress = macAddr
		} else {
			return fmt.Errorf("cannot get default mac address %v", err)
		}
	}
	exist, err := checkSecondaryIPExist(pn.VPCIP, pn.MacAddress, pn.SubnetID)
	if err != nil {
		return fmt.Errorf("cannot find secondary ip %s, %v", pn.VPCIP, err)
	}
	if !exist {
		ulog.Infof("Secondary Ip %s has already been deleted in previous cni command DEL", pn.VPCIP)
		return nil
	}

	// Create UCloud api client config
	client, err := uapi.NewClient()
	if err != nil {
		return err
	}
	cli, err := client.VPCClient()
	if err != nil {
		return err
	}

	objectId := pn.InterfaceID
	if len(objectId) == 0 {
		objectId, err = uapi.GetObjectIDForSecondaryIP()
		if err != nil {
			objectId = client.InstanceID()
		}
	}

	req := cli.NewDeleteSecondaryIpRequest()
	req.Zone = ucloud.String(client.AvailabilityZone())
	req.Mac = ucloud.String(pn.MacAddress)
	req.Ip = ucloud.String(pn.VPCIP)
	req.ObjectId = ucloud.String(objectId)
	req.VPCId = ucloud.String(pn.VPCID)
	req.SubnetId = ucloud.String(pn.SubnetID)

	resp, err := cli.DeleteSecondaryIp(req)
	if err != nil {
		if resp.RetCode == UAPIErrorIPNotExst {
			ulog.Warnf("Secondary ip %s has been deleted before", pn.VPCIP)
			return nil
		}
		ulog.Errorf("Delete secondary ip error: %v, request is %+v", err, req)
	} else {
		ulog.Infof("Delete secondary ip %s success.", pn.VPCIP)
	}
	return err
}

// Check if there is ipamd service available by a gRPC Ping probe.
func enabledIpamd(c rpc.CNIIpamClient) bool {
	_, err := c.Ping(context.Background(), &rpc.PingRequest{})
	return err == nil
}

func ipamdSupportMultiSubnet(c rpc.CNIIpamClient) bool {
	resp, err := c.SupportMultiSubnet(context.Background(), &rpc.SupportMultiSubnetRequest{})
	if err != nil {
		ulog.Warnf("Failed to check multi subnet for ipamd: %v, you might need to update ipamd version", err)
		return false
	}
	if !resp.Support {
		ulog.Warnf("ipamd does not support multi subnet")
		return false
	}

	return true
}

func allocateSecondaryIPFromIpamd(c rpc.CNIIpamClient, uni *vpc.NetworkInterface, podName, podNS, netNS, sandboxID string) (*rpc.PodNetwork, error) {
	req := &rpc.AddPodNetworkRequest{
		PodName:      podName,
		PodNamespace: podNS,
		SandboxID:    sandboxID,
		Netns:        netNS,
	}
	if uni != nil {
		req.SubnetID = uni.SubnetId
		req.InterfaceID = uni.InterfaceId
		req.MacAddress = uni.MacAddress
	}

	r, err := c.AddPodNetwork(context.Background(), req)
	if err != nil {
		ulog.Errorf("Error received from AddPodNetwork gRPC call for pod %s namespace %s container %s: %v", podName, podNS, sandboxID, err)
		return nil, err
	}

	if r.Code != rpc.CNIErrorCode_CNISuccess {
		ulog.Errorf("gRPC AddPodNetwork failed, code %v", r.Code)
		return nil, fmt.Errorf("gRPC AddPodNetwork failed, code %v", r.Code)
	}

	return r.GetPodNetwork(), nil
}

func deallocateSecondaryIPFromIpamd(c rpc.CNIIpamClient, podName, podNS, podInfraContainerID string, pn *rpc.PodNetwork) error {
	delRPC := &rpc.DelPodNetworkRequest{
		PodNetwork: pn,
	}
	r, err := c.DelPodNetwork(context.Background(), delRPC)
	if err != nil {
		ulog.Errorf("Error received from DelPodNetwork gRPC call for pod %s namespace %s container %s: %v", podName, podNS, podInfraContainerID, err)
		return err
	}

	if r.Code != rpc.CNIErrorCode_CNISuccess {
		ulog.Errorf("Error code received from DelPodNetwork gRPC call for pod %s namespace %s container %s: %v",
			podName, podNS, podInfraContainerID, r.Code)
		return fmt.Errorf("DelPodNetwork Code %v", r.Code)
	}

	return nil
}

// If there is ipamd daemon service, use ipamd to add PodNetworkRecord;
// if not, do this on myself.
func addPodNetworkRecord(podName, podNS, sandBoxID string, pn *rpc.PodNetwork) error {
	conn, err := grpc.Dial(IpamdServiceSocket,
		grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		return addPodNetworkRecordLocal(podName, podNS, sandBoxID, pn)
	}
	defer conn.Close()
	c := rpc.NewCNIIpamClient(conn)
	if enabledIpamd(c) {
		return addPodNetworkRecordFromIpamd(c, podName, podNS, sandBoxID, pn)
	} else {
		return addPodNetworkRecordLocal(podName, podNS, sandBoxID, pn)
	}
}

func addPodNetworkRecordLocal(podName, podNS, sandBoxID string, pn *rpc.PodNetwork) error {
	db, err := accessToPodNetworkDB(CNIVpcDbName, storageFile)
	if err != nil {
		releasePodIp(podName, podNS, sandBoxID, pn)
		return err
	}
	defer db.Close()
	return db.Put(database.PodKey(podName, podNS, sandBoxID), pn)
}

func addPodNetworkRecordFromIpamd(c rpc.CNIIpamClient, podName, podNS, sandBoxID string, pn *rpc.PodNetwork) error {
	r, err := c.AddPodNetworkRecord(context.Background(),
		&rpc.AddPodNetworkRecordRequest{
			PodNetwork: pn,
		})
	if err != nil {
		ulog.Errorf("Error received from AddPodNetworkRecord gRPC call for pod %s namespace %s container %s: %v",
			podName, podNS, sandBoxID, err)
		return err
	}

	if r.Code != rpc.CNIErrorCode_CNISuccess {
		ulog.Errorf("gRPC AddPodNetworkRecord failed, code %v", r.Code)
		return fmt.Errorf("gRPC AddPodNetworkRecord failed, code %v", r.Code)
	}
	return nil
}

// If there is ipamd daemon service, use ipamd to delete NetworkRecord;
// if not, do this on myself.
func delPodNetworkRecord(podName, podNS, sandBoxID string) error {
	conn, err := grpc.Dial(IpamdServiceSocket,
		grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		return delPodNetworkRecordLocal(podName, podNS, sandBoxID)
	}
	defer conn.Close()
	c := rpc.NewCNIIpamClient(conn)
	if enabledIpamd(c) {
		return delPodNetworkRecordFromIpamd(c, podName, podNS, sandBoxID)
	} else {
		return delPodNetworkRecordLocal(podName, podNS, sandBoxID)
	}
}

func delPodNetworkRecordLocal(podName, podNS, sandBoxID string) error {
	db, err := accessToPodNetworkDB(CNIVpcDbName, storageFile)
	if err != nil {
		return err
	}
	defer db.Close()
	return db.Delete(database.PodKey(podName, podNS, sandBoxID))
}

func delPodNetworkRecordFromIpamd(c rpc.CNIIpamClient, podName, podNS, sandBoxID string) error {
	r, err := c.DelPodNetworkRecord(context.Background(),
		&rpc.DelPodNetworkRecordRequest{
			PodName:   podName,
			PodNS:     podNS,
			SandboxID: sandBoxID,
		})
	if err != nil {
		ulog.Errorf("Error received from DelPodNetworkRecord gRPC call for pod %s namespace %s container %s: %v",
			podName, podNS, sandBoxID, err)
		return err
	}

	if r.Code != rpc.CNIErrorCode_CNISuccess {
		ulog.Errorf("gRPC DelPodNetworkRecord failed, code %v", r.Code)
		return fmt.Errorf("gRPC DelPodNetworkRecord failed, code %v", r.Code)
	}
	return nil
}

func listPodNetworkRecords() ([]*rpc.PodNetwork, error) {
	conn, err := grpc.Dial(IpamdServiceSocket,
		grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err == nil {
		defer conn.Close()
		client := rpc.NewCNIIpamClient(conn)
		if enabledIpamd(client) {
			response, err := client.ListPodNetworkRecord(
				context.Background(),
				&rpc.ListPodNetworkRecordRequest{},
			)
			if err != nil {
				return nil, errors.Wrap(err, "main.listPodNetworkRecords list from ipamd")
			}
			if response.Code != rpc.CNIErrorCode_CNISuccess {
				return nil, errors.Errorf(
					"main.listPodNetworkRecords ipamd returned code %d",
					errors.Safe(response.Code),
				)
			}
			return response.Networks, nil
		}
	}

	db, err := accessToPodNetworkDB(CNIVpcDbName, storageFile)
	if err != nil {
		return nil, err
	}
	defer db.Close()
	records, err := db.List()
	if err != nil {
		return nil, errors.Wrap(err, "main.listPodNetworkRecords list local database")
	}
	return database.Values(records), nil
}

// If there is ipamd daemon service, use ipamd to get PodNetworkRecord;
// if not, do this on myself.
func getPodNetworkRecord(podName, podNS, sandBoxID string) (*rpc.PodNetwork, error) {
	conn, err := grpc.Dial(IpamdServiceSocket,
		grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		return getPodNetworkRecordLocal(podName, podNS, sandBoxID)
	}
	defer conn.Close()
	c := rpc.NewCNIIpamClient(conn)
	if enabledIpamd(c) {
		return getPodNetworkRecordFromIpamd(c, podName, podNS, sandBoxID)
	} else {
		return getPodNetworkRecordLocal(podName, podNS, sandBoxID)
	}
}

func getPodNetworkRecordLocal(podName, podNS, sandBoxID string) (*rpc.PodNetwork, error) {
	db, err := accessToPodNetworkDB(CNIVpcDbName, storageFile)
	if err != nil {
		return nil, err
	}
	defer db.Close()
	p, err := db.Get(database.PodKey(podName, podNS, sandBoxID))
	if err != nil {
		return nil, err
	}
	return p, nil
}

func getPodNetworkRecordFromIpamd(c rpc.CNIIpamClient, podName, podNS, sandBoxID string) (*rpc.PodNetwork, error) {
	r, err := c.GetPodNetworkRecord(context.Background(),
		&rpc.GetPodNetworkRecordRequest{
			PodName:   podName,
			PodNS:     podNS,
			SandboxID: sandBoxID,
		})
	if err != nil {
		ulog.Errorf("Error received from GetPodNetworkRecord gRPC call for pod %s namespace %s container %s: %v",
			podName, podNS, sandBoxID, err)
		return nil, err
	}

	if r.Code != rpc.CNIErrorCode_CNISuccess {
		ulog.Errorf("gRPC GetPodNetworkRecord error, code %v", r.Code)
		return nil, fmt.Errorf("gRPC GetPodNetworkRecord failed, code %v", r.Code)
	}
	return r.GetPodNetwork(), nil
}
