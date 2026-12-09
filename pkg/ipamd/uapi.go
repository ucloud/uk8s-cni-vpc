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
	"errors"
	"fmt"
	"net"
	"os"
	"strings"
	"time"

	"github.com/ucloud/ucloud-sdk-go/services/uk8s"
	"github.com/ucloud/ucloud-sdk-go/services/unet"
	"github.com/ucloud/ucloud-sdk-go/services/vpc"
	"github.com/ucloud/ucloud-sdk-go/ucloud"
	"github.com/ucloud/ucloud-sdk-go/ucloud/request"
	"github.com/ucloud/uk8s-cni-vpc/pkg/arping"
	"github.com/ucloud/uk8s-cni-vpc/pkg/iputils"
	"github.com/ucloud/uk8s-cni-vpc/pkg/uapi"
	"github.com/ucloud/uk8s-cni-vpc/pkg/ulog"
	"github.com/ucloud/uk8s-cni-vpc/rpc"
	v1 "k8s.io/api/core/v1"
)

const (
	UAPIErrorIPNotExst       = 58221
	UAPIErrorSubnetNotEnough = 57000

	// UAPIErrorUNIAlreadyAttached 58205表示该 UNI 已经挂载到目标实例上，可视为挂载成功。
	UAPIErrorUNIAlreadyAttached = 58205

	// ResourceTypeUNI 是将 EIP 绑定到 UNI 时使用的资源类型。
	ResourceTypeUNI = "uni"
)

var ErrOutOfIP = errors.New("vpc out of ip")

// payModeMap 是注解里计费模式取值到 UCloud API 取值的映射，key 为小写。
var payModeMap map[string]string = map[string]string{
	"traffic":        "Traffic",
	"bandwidth":      "Bandwidth",
	"sharebandwidth": "ShareBandwidth",
}

// getPayMode 将注解里的计费模式（如 traffic）转换为 UCloud API 使用的值
// （如 Traffic）。未设置时回退为 API 的默认值 Bandwidth（带宽计费），
// 与 cloudprovider-ucloud 保持一致。
func getPayMode(paymode string) string {
	if val, found := payModeMap[strings.ToLower(paymode)]; found {
		return val
	}
	return "Bandwidth"
}

// chargeTypeMap 是注解里付费方式取值到 UCloud API 取值的映射，key 为小写。
var chargeTypeMap map[string]string = map[string]string{
	"year":    "Year",
	"month":   "Month",
	"dynamic": "Dynamic",
	"trial":   "Trial",
}

// getChargeType 将注解里的付费方式（如 month）转换为 UCloud API 使用的值
// （如 Month）。无法识别时回退为按月付费（Month），与 cloudprovider-ucloud 保持一致。
func getChargeType(chargeType string) string {
	if val, found := chargeTypeMap[strings.ToLower(chargeType)]; found {
		return val
	}
	return "Month"
}

// chargeTypeNeedsDuration 判断该付费方式是否需要指定购买时长（Quantity）。
// 只有包月（Month）和包年（Year）按时长售卖，按时付费（Dynamic）不需要。
func chargeTypeNeedsDuration(chargeType string) bool {
	return chargeType == "Month" || chargeType == "Year"
}

// ispMap 是地域到 EIP 线路（OperatorName）的映射，未命中的地域由 getRegionISP 兜底。
var ispMap map[string]string = map[string]string{
	// 国际线路
	"hk":           "International",
	"us-ca":        "International",
	"us-ws":        "International",
	"tw-tp":        "International",
	"tw-tp2":       "International",
	"tw-kh":        "International",
	"kr-seoul":     "International",
	"th-bkk":       "International",
	"vn-sng":       "International",
	"sg":           "International",
	"rus-mosc":     "International",
	"jpn-tky":      "International",
	"uae-dubai":    "International",
	"idn-jakarta":  "International",
	"ind-mumbai":   "International",
	"ge-fra":       "International",
	"uk-london":    "International",
	"bra-saopaulo": "International",
	"afr-nigeria":  "International",
	"ph-mnl":       "International",
	// 国内线路
	"cn-inspur":  "Bgp",
	"cn-qz":      "Bgp",
	"cn-inspur2": "Bgp",
	"cn-xj":      "Bgp",
	"cn-zj":      "Bgp",
	"cn-sh":      "Bgp",
	"cn-sh1":     "Bgp",
	"cn-sh2":     "Bgp",
	"cn-sh3":     "Bgp",
	"cn-bj1":     "Bgp",
	"cn-bj2":     "Bgp",
	"cn-gd":      "Bgp",
	"cn-gd2":     "Bgp",
	"cn-hz":      "Bgp",
	"cn-cmccit1": "Bgp",
	"cn-cmccit2": "Bgp",
}

// getRegionISP 根据当前地域决定新建 EIP 使用的线路：表内命中的地域按表取值，
// 其余 cn- 开头的地域视为 BGP 线路，其它地域视为国际线路。
func getRegionISP() string {
	region := uapi.LocalRegion()
	if val, found := ispMap[region]; found {
		return val
	} else {
		if strings.HasPrefix(region, "cn-") {
			return "Bgp"
		}
	}
	return "International"
}

func (s *ipamServer) uapiAllocateSecondaryIP(pnReq *rpc.AddPodNetworkRequest) (*vpc.IpInfo, error) {
	cli, err := s.uapi.VPCClient()
	if err != nil {
		return nil, err
	}

	err = s.uapiCheckSubnetRemainsIP(pnReq.SubnetID)
	if err != nil {
		return nil, err
	}

	req := cli.NewAllocateSecondaryIpRequest()
	req.Mac = ucloud.String(pnReq.MacAddress)
	objectID := pnReq.InterfaceID
	if objectID == "" {
		objectID, err = uapi.GetObjectIDForSecondaryIP()
		if err != nil {
			objectID = s.hostId
		}
	}
	req.ObjectId = ucloud.String(objectID)
	req.Zone = ucloud.String(s.zoneId)
	req.VPCId = ucloud.String(s.uapi.VPCID())
	req.SubnetId = ucloud.String(pnReq.SubnetID)

	resp, err := cli.AllocateSecondaryIp(req)
	if err != nil {
		if resp != nil && resp.GetRetCode() == UAPIErrorSubnetNotEnough {
			return nil, ErrOutOfIP
		}
		ulog.Errorf("Invoke API AllocateSecondaryIp, response id %v, error: %v", resp.GetRequestUUID(), err)
		return nil, err
	}

	ulog.Infof("Allocated Ip %v from unetwork api service", resp.IpInfo.Ip)
	return &resp.IpInfo, nil
}

// Describe Subnet, check if it still has remain IP(s) to allocate
// If there is no remain IP, returns `ErrOutOfIP`
func (s *ipamServer) uapiCheckSubnetRemainsIP(subnetId string) error {
	cli, err := s.uapi.VPCClient()
	if err != nil {
		return err
	}

	req := cli.NewDescribeSubnetRequest()
	req.ShowAvailableIPs = ucloud.Bool(true)
	req.SubnetId = ucloud.String(subnetId)
	req.VPCId = ucloud.String(s.uapi.VPCID())

	resp, err := cli.DescribeSubnet(req)
	if err != nil {
		return err
	}

	if len(resp.DataSet) == 0 {
		return fmt.Errorf("subnet %s not found", subnetId)
	}

	subnet := resp.DataSet[0]
	ulog.Infof("Subnet remains %d ip to allocate", subnet.AvailableIPs)
	if subnet.AvailableIPs <= 0 {
		ulog.Warnf("No enough ip in subnet %s to allocate", subnetId)
		return ErrOutOfIP
	}

	return nil
}

func (s *ipamServer) checkIPConflict(ip string) error {
	s.conflictLock.Lock()
	defer s.conflictLock.Unlock()
	ulog.Infof("Begin to detect ip conflict for %s", ip)
	start := time.Now()
	conflict, err := arping.DetectIpConflictWithGratuitousArp(net.ParseIP(ip), iputils.GetMasterInterface())
	if err != nil {
		return fmt.Errorf("failed to detect conflict for ip %s: %v", ip, err)
	}
	if conflict {
		return fmt.Errorf("ip %s is still in conflict after retrying", ip)
	}
	ulog.Infof("Detect ip conflict for %s done, took %v", ip, time.Since(start))
	return nil
}

func (s *ipamServer) uapiAllocateSpecifiedSecondaryIp(ip string, pnReq *rpc.AddPodNetworkRequest) (ipInfo *vpc.IpInfo, err error) {
	cli, err := s.uapi.VPCClient()
	if err != nil {
		return nil, err
	}

	objectID := pnReq.InterfaceID
	if objectID == "" {
		objectID, err = uapi.GetObjectIDForSecondaryIP()
		if err != nil {
			objectID = s.hostId
		}
	}

	req := cli.NewAllocateSecondaryIpRequest()
	req.Mac = ucloud.String(pnReq.MacAddress)
	req.Ip = ucloud.String(ip)
	req.ObjectId = ucloud.String(objectID)
	req.Zone = ucloud.String(s.zoneId)
	req.VPCId = ucloud.String(s.uapi.VPCID())
	req.SubnetId = ucloud.String(pnReq.SubnetID)

	resp, err := cli.AllocateSecondaryIp(req)
	if err != nil {
		ulog.Errorf("Invoke API AllocateSecondaryIp, response id %v, error: %v", resp.GetRequestUUID(), err)
	}
	ulog.Infof("Allocated Ip %v from unetwork api service", resp.IpInfo.Ip)
	return &resp.IpInfo, nil
}

func (s *ipamServer) uapiDescribeSecondaryIp(ip, subnetId string) (*vpc.IpInfo, error) {
	cli, err := s.uapi.VPCClient()
	if err != nil {
		return nil, err
	}

	req := cli.NewDescribeSecondaryIpRequest()

	req.Ip = ucloud.String(ip)
	req.SubnetId = ucloud.String(subnetId)
	req.VPCId = ucloud.String(s.uapi.VPCID())
	resp, err := cli.DescribeSecondaryIp(req)
	if err != nil {
		ulog.Errorf("Describe secondaryIp %s error: %v, request id %s", ip, err, resp.GetRequestUUID())
		return nil, err
	}

	if len(resp.DataSet) == 0 {
		return nil, nil
	}
	return &(resp.DataSet[0]), nil
}

func (s *ipamServer) uapiMoveSecondaryIPMac(pn *rpc.PodNetwork, targetMacAddress string) error {
	cli, err := s.uapi.VPCClient()
	if err != nil {
		return err
	}

	req := cli.NewMoveSecondaryIPMacRequest()
	req.Ip = ucloud.String(pn.VPCIP)
	req.NewMac = ucloud.String(targetMacAddress)
	req.OldMac = ucloud.String(pn.MacAddress)
	req.SubnetId = ucloud.String(pn.SubnetID)
	_, err = cli.MoveSecondaryIPMac(req)

	return err
}

func (s *ipamServer) checkSecondaryIpExist(pn *rpc.PodNetwork) (bool, error) {
	cli, err := s.uapi.VPCClient()
	if err != nil {
		return false, err
	}

	req := cli.NewDescribeSecondaryIpRequest()
	req.Ip = ucloud.String(pn.VPCIP)
	req.Mac = ucloud.String(pn.MacAddress)
	req.Zone = ucloud.String(s.uapi.AvailabilityZone())
	req.VPCId = ucloud.String(s.uapi.VPCID())
	req.SubnetId = ucloud.String(pn.SubnetID)
	resp, err := cli.DescribeSecondaryIp(req)
	if err != nil {
		ulog.Errorf("DescribeSecondaryIp %s error: %v, request id %s", pn.VPCIP, err, resp.GetRequestUUID())
		return false, err
	}
	for _, data := range resp.DataSet {
		if data.Ip == pn.VPCIP {
			return true, nil
		}
	}
	return false, nil
}

func (s *ipamServer) uapiDeleteSecondaryIp(pn *rpc.PodNetwork) error {
	exist, err := s.checkSecondaryIpExist(pn)
	if err != nil {
		return fmt.Errorf("cannot find secondary ip %s, %v", pn.VPCIP, err)
	}
	if !exist {
		ulog.Infof("Secondary Ip %s has already been deleted in previous cni command DEL", pn.VPCIP)
		return nil
	}

	cli, err := s.uapi.VPCClient()
	if err != nil {
		return err
	}

	objectID := pn.InterfaceID
	if objectID == "" {
		objectID = s.hostId
	}

	req := cli.NewDeleteSecondaryIpRequest()
	req.Zone = ucloud.String(s.zoneId)
	req.Mac = ucloud.String(pn.MacAddress)
	req.Ip = ucloud.String(pn.VPCIP)
	req.ObjectId = ucloud.String(objectID)
	req.VPCId = ucloud.String(s.uapi.VPCID())
	req.SubnetId = ucloud.String(pn.SubnetID)

	resp, err := cli.DeleteSecondaryIp(req)
	if err == nil {
		ulog.Infof("Secondary Ip %v deleted by unetwork api service", pn.VPCIP)
	}
	if resp.RetCode == UAPIErrorIPNotExst {
		ulog.Warnf("Secondary ip %s has been deleted before", pn.VPCIP)
		return nil
	}
	return err
}

// uapiDescribeFirewall 按防火墙 ID 查询防火墙信息，主要用于取出它的 GroupId。
func (s *ipamServer) uapiDescribeFirewall(firewallId string) (*unet.FirewallDataSet, error) {
	cli, err := s.uapi.UNetClient()
	if err != nil {
		return nil, err
	}

	req := cli.NewDescribeFirewallRequest()
	req.FWId = ucloud.String(firewallId)

	resp, err := cli.DescribeFirewall(req)
	if err != nil {
		return nil, err
	}
	if len(resp.DataSet) == 0 {
		return nil, fmt.Errorf("firewall %s not found", firewallId)
	}
	return &(resp.DataSet[0]), nil
}

// uapiCreateUNI 在节点的 VPC 子网中为 Pod 新建一块 UNI，并返回其 ID。
func (s *ipamServer) uapiCreateUNI(pod *v1.Pod, cfg *EIPCfg) (string, error) {
	uniLimit := GetNodeUNILimits()
	// 重新拉取元数据以获取实例上最新的 UNI 列表，确保数量限制是按已经挂载的 UNI 来计算。
	if meta, err := uapi.ReloadMeta(); err == nil && len(meta.UHost.NetworkInterfaces) >= uniLimit {
		return "", fmt.Errorf("cannot attach more than %d UNI to %s", uniLimit, meta.InstanceId)
	} else if err != nil {
		ulog.Warnf("Reload instance metadata error: %v, skip UNI limit check", err)
	}

	cli, err := s.uapi.VPCClient()
	if err != nil {
		return "", err
	}

	req := cli.NewCreateNetworkInterfaceRequest()
	req.VPCId = ucloud.String(s.uapi.VPCID())
	req.Name = ucloud.String(getUNIorEIPName(pod))
	req.SubnetId = ucloud.String(s.uapi.SubnetID())
	req.Remark = ucloud.String(getUNetRemark(string(pod.UID)))
	// 目前 UNI 只支持绑定防火墙，暂不支持安全组。
	if len(cfg.FirewallId) > 0 {
		firewall, err := s.uapiDescribeFirewall(cfg.FirewallId)
		if err != nil {
			return "", fmt.Errorf("cannot get firewall %s, %v", cfg.FirewallId, err)
		}
		// SecurityMode 为 0 表示绑定防火墙，SecurityGroupId 取防火墙的 GroupId。
		req.SecurityGroupId = ucloud.String(firewall.GroupId)
	}
	req.SetEncoder(request.NewJSONEncoder(cli.GetConfig(), cli.GetCredential()))
	resp, err := cli.CreateNetworkInterface(req)
	if err != nil {
		return "", err
	}
	if resp.RetCode != 0 {
		return "", fmt.Errorf("CreateNetworkInterface error %d: %s", resp.RetCode, resp.Message)
	}
	if resp.NetworkInterface.InterfaceId == "" {
		return "", fmt.Errorf("CreateNetworkInterface returns empty interface id")
	}

	return resp.NetworkInterface.InterfaceId, nil
}

// uapiDescribeUNI 按 ID 查询 UNI 的详细信息，包括它的主 IP、子网、网关、MAC 地址、挂载的实例以及已绑定的 EIP 列表
func (s *ipamServer) uapiDescribeUNI(uniId string) (*vpc.NetworkInterface, error) {
	cli, err := s.uapi.VPCClient()
	if err != nil {
		return nil, err
	}

	req := cli.NewDescribeNetworkInterfaceRequest()
	req.InterfaceId = []string{uniId}
	resp, err := cli.DescribeNetworkInterface(req)
	if err != nil {
		ulog.Errorf("DescribeNetworkInterface %s error: %v, request id %s", uniId, err, resp.GetRequestUUID())
		return nil, err
	}
	if len(resp.NetworkInterfaceSet) == 0 {
		return nil, fmt.Errorf("UNI %s not found", uniId)
	}
	return &(resp.NetworkInterfaceSet[0]), nil
}

// uapiAttachUNI 将 UNI 挂载到指定实例（UHost）上，挂载后网卡会以异步方式出现在宿主机网络命名空间中。
func (s *ipamServer) uapiAttachUNI(uhostId, uniId string) error {
	cli, err := s.uapi.VPCClient()
	if err != nil {
		return err
	}

	req := cli.NewAttachNetworkInterfaceRequest()
	req.InterfaceId = ucloud.String(uniId)
	req.InstanceId = ucloud.String(uhostId)
	resp, err := cli.AttachNetworkInterface(req)

	if resp.RetCode == UAPIErrorUNIAlreadyAttached {
		if uni, dErr := s.uapiDescribeUNI(uniId); dErr == nil && uni.AttachInstanceId == uhostId {
			return nil
		}
	}
	if err != nil {
		return err
	}
	if resp.RetCode != 0 {
		return fmt.Errorf("AttachNetworkInterface error %d: %s", resp.RetCode, resp.Message)
	}
	return nil
}

// uapiDetachUNI 将 UNI 从指定实例上卸载，Pod 删除时释放 UNI。
func (s *ipamServer) uapiDetachUNI(uhostId, uniId string) error {
	cli, err := s.uapi.VPCClient()
	if err != nil {
		return err
	}

	req := cli.NewDetachNetworkInterfaceRequest()
	req.InstanceId = ucloud.String(uhostId)
	req.InterfaceId = ucloud.String(uniId)
	_, err = cli.DetachNetworkInterface(req)

	return err
}

// uapiDeleteUNI 彻底删除一块 UNI 资源。只有由 ipamd 为该 Pod 创建的 UNI 才会走到这里，用户自备的 UNI 在 Pod 删除时只会被卸载而不会删除。
func (s *ipamServer) uapiDeleteUNI(uniId string) error {
	cli, err := s.uapi.VPCClient()
	if err != nil {
		return err
	}

	req := cli.NewDeleteNetworkInterfaceRequest()
	req.InterfaceId = ucloud.String(uniId)
	_, err = cli.DeleteNetworkInterface(req)
	return err
}

// getUNetRemark 生成写入 UNI/EIP 备注（Remark）的标识。
func getUNetRemark(uid string) string {
	if len(os.Getenv("UCLOUD_UK8S_CLUSTER_ID")) > 0 {
		return os.Getenv("UCLOUD_UK8S_CLUSTER_ID") + "-" + uid
	} else {
		return uid
	}
}

// uapiDescribeEIP 按 EIP ID 查询 EIP 详情（地址、状态、已绑定的资源、备注等）。
func (s *ipamServer) uapiDescribeEIP(eipId string) (*unet.UnetEIPSet, error) {
	cli, err := s.uapi.UNetClient()
	if err != nil {
		return nil, err
	}

	req := cli.NewDescribeEIPRequest()
	req.EIPIds = []string{eipId}
	req.Limit = ucloud.Int(1)
	req.Offset = ucloud.Int(0)
	resp, err := cli.DescribeEIP(req)
	if err != nil {
		return nil, err
	}
	if len(resp.EIPSet) == 0 {
		return nil, fmt.Errorf("EIP for %s not found", eipId)
	}
	return &(resp.EIPSet[0]), nil
}

// uapiDescribeEIPByAddr 按公网地址查询 EIP。当地址不属于任何 EIP 时返回错误。
func (s *ipamServer) uapiDescribeEIPByAddr(eipAddr string) (*unet.UnetEIPSet, error) {
	cli, err := s.uapi.UNetClient()
	if err != nil {
		return nil, err
	}

	req := cli.NewDescribeEIPRequest()
	req.IPs = []string{eipAddr}
	req.Limit = ucloud.Int(1)
	req.Offset = ucloud.Int(0)
	resp, err := cli.DescribeEIP(req)
	if err != nil {
		return nil, err
	}
	if len(resp.EIPSet) == 0 {
		return nil, fmt.Errorf("EIP with address %s not found", eipAddr)
	}
	return &(resp.EIPSet[0]), nil
}

// getUNIorEIPName 生成新建 UNI/EIP 时使用的名称，格式为
// 「Pod 名.命名空间.集群 ID」，并按 UCloud 的长度限制截断到 63 个字符。
func getUNIorEIPName(pod *v1.Pod) (name string) {
	if len(os.Getenv("UCLOUD_UK8S_CLUSTER_ID")) > 0 {
		name = pod.Name + "." + pod.Namespace + "." + os.Getenv("UCLOUD_UK8S_CLUSTER_ID")
	} else {
		name = pod.Name + "." + pod.Namespace
	}
	// UCloud 侧对 UNI/EIP 名称的上限是 63 个字符
	if len(name) > 63 {
		name = name[0:63]
	}
	return
}

// uapiAllocateEIP 为 Pod 新申请一块 EIP，并返回申请结果。
func (s *ipamServer) uapiAllocateEIP(pod *v1.Pod, cfg *EIPCfg) (*unet.UnetAllocateEIPSet, error) {
	payMode, chargeType, bandwidth, err := validateEIPBilling(cfg)
	if err != nil {
		return nil, err
	}

	cli, err := s.uapi.UNetClient()
	if err != nil {
		return nil, err
	}

	req := cli.NewAllocateEIPRequest()
	// 共享带宽模式下带宽必须为 0，由 validateEIPBilling 统一规范化。
	req.Bandwidth = ucloud.Int(bandwidth)
	req.Name = ucloud.String(getUNIorEIPName(pod))
	req.OperatorName = ucloud.String(getRegionISP())
	req.PayMode = ucloud.String(payMode)
	req.ChargeType = ucloud.String(chargeType)
	// Count 是申请的 EIP 数量，Quantity 是购买时长（仅包月/包年有效，默认 1）。
	// 一个 Pod 只绑定一块 EIP，数量固定为 1，避免多申请的 EIP 无法绑定而泄漏。
	req.Count = ucloud.Int(1)
	if chargeTypeNeedsDuration(chargeType) {
		quantity := cfg.Quantity
		if quantity <= 0 {
			quantity = 1
		}
		req.Quantity = ucloud.Int(quantity)
	}
	if payMode == EIPPayModeShareBandwidth {
		req.ShareBandwidthId = ucloud.String(cfg.ShareBandwidthId)
	}

	req.Remark = ucloud.String(getUNetRemark(string(pod.UID)))

	resp, err := cli.AllocateEIP(req)
	if err != nil {
		return nil, err
	}

	if len(resp.EIPSet) == 0 {
		return nil, errors.New("EIP is nil")
	}

	return &(resp.EIPSet[0]), nil
}

// uapiReleaseEIP 释放一块 EIP 资源（会停止计费）
func (s *ipamServer) uapiReleaseEIP(eipId string) error {
	cli, err := s.uapi.UNetClient()
	if err != nil {
		return err
	}

	req := cli.NewReleaseEIPRequest()
	req.EIPId = ucloud.String(eipId)
	_, err = cli.ReleaseEIP(req)
	return err
}

// uapiBindEIPForUNI 将 EIP 绑定到指定 UNI 上。
func (s *ipamServer) uapiBindEIPForUNI(eipId, resId string) error {
	// 确认 EIP 可用
	eipSet, err := s.uapiDescribeEIP(eipId)
	if err != nil {
		return fmt.Errorf("cannot describe eip %s before bind it to %s, %v", eipId, resId, err)
	}

	if eipSet.Status == "freeze" {
		return fmt.Errorf("eip %s is freeze, please contact UCloud support team", eipId)
	}
	if eipSet.Status == "used" {
		if eipSet.Resource.ResourceID == resId || eipSet.Resource.SubResourceId == resId {
			// EIP 已经绑定在该 UNI 上，无需处理。ADD 重试时会走到这里。
			ulog.Infof("EIP %s is already bound to %s", eipId, resId)
			return nil
		}
		ulog.Infof("EIP %s is bound to %s, unbind it now", eipId, eipSet.Resource.ResourceID)
		unbindId := eipSet.Resource.ResourceID
		unbindType := eipSet.Resource.ResourceType
		if len(eipSet.Resource.SubResourceId) > 0 {
			unbindId = eipSet.Resource.SubResourceId
		}
		if len(eipSet.Resource.SubResourceType) > 0 {
			unbindType = eipSet.Resource.SubResourceType
		}
		err = s.uapiUnbindEIP(eipId, unbindId, unbindType)
		if err != nil {
			return fmt.Errorf("cannot unbind eip %s from %s before rebind it to %s, %v", eipId, eipSet.Resource.ResourceID, resId, err)
		}
	}

	cli, err := s.uapi.UNetClient()
	if err != nil {
		return err
	}

	req := cli.NewBindEIPRequest()
	req.EIPId = ucloud.String(eipId)
	req.ResourceType = ucloud.String(ResourceTypeUNI)
	req.ResourceId = ucloud.String(resId)
	_, err = cli.BindEIP(req)
	return err
}

// uapiUnbindEIP 将 EIP 从资源上解绑，使其变为可用状态（仍保留，不释放）。
func (s *ipamServer) uapiUnbindEIP(eipId, resId, resType string) error {
	cli, err := s.uapi.UNetClient()
	if err != nil {
		return err
	}

	req := cli.NewUnBindEIPRequest()
	req.EIPId = ucloud.String(eipId)
	req.ResourceType = ucloud.String(resType)
	req.ResourceId = ucloud.String(resId)
	_, err = cli.UnBindEIP(req)
	return err
}

func (s *ipamServer) uapiListUK8SCluster() (*uk8s.ClusterSet, error) {
	cli, err := s.uapi.UK8SClient()
	if err != nil {
		return nil, err
	}

	clusterId := os.Getenv("UCLOUD_UK8S_CLUSTER_ID")
	if len(clusterId) == 0 {
		return nil, fmt.Errorf("cannot get cluster id by environment var UCLOUD_REGION_ID")
	}

	req := cli.NewListUK8SClusterV2Request()
	req.ClusterId = ucloud.String(clusterId)
	resp, err := cli.ListUK8SClusterV2(req)
	if err != nil {
		return nil, err
	}
	if len(resp.ClusterSet) == 0 {
		return nil, errors.New("UK8S ClusterSet is empty")
	}

	return &(resp.ClusterSet[0]), nil
}
