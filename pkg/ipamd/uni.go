// Copyright UCloud. All Rights Reserved.
//
// Licensed under the Apache License, Version 2.0 (the "License"). You may
// not use this file except in compliance with the License. A copy of the
// License is located at
//
// https://www.apache.org/licenses/LICENSE-2.0
//
// or in the "license" file accompanying this file. This file is distributed
// on an "AS IS" basis, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either
// express or implied. See the License for the specific language governing
// permissions and limitations under the License.

package ipamd

import (
	"fmt"
	"net"
	"strings"
	"time"

	"github.com/containernetworking/plugins/pkg/ns"
	"github.com/ucloud/ucloud-sdk-go/services/vpc"
	uniarping "github.com/ucloud/uk8s-cni-vpc/pkg/arping"
	"github.com/ucloud/uk8s-cni-vpc/pkg/iputils"
	"github.com/ucloud/uk8s-cni-vpc/pkg/ulog"
	"github.com/ucloud/uk8s-cni-vpc/rpc"
	"github.com/vishvananda/netlink"
	v1 "k8s.io/api/core/v1"
)

const (
	defaultMtu = 1452

	// podInterfaceName 是 UNI 在 Pod 网络命名空间内的网卡名。
	podInterfaceName = "eth0"

	// uniAttachTimeout 是 UNI 挂载到实例后，等待其网卡出现在节点网络命名空间中
	// 的最长时间。
	uniAttachTimeout  = 60 * time.Second
	uniAttachInterval = time.Second
)

// setupDedicatedUNIForPod 为 Pod 创建 UNI，将其移入 Pod 的网络命名空间，并在需要时为其绑定 EIP。
func (s *ipamServer) setupDedicatedUNIForPod(pod *v1.Pod, netNS string, cfg *EIPCfg) (*vpc.NetworkInterface, string, error) {
	ulog.Infof("Set up dedicated UNI for pod %s/%s, network namespace %s", pod.Namespace, pod.Name, netNS)

	// 串行化整个配置过程：判断注解指定的 UNI 是否可用、以及把它移入 Pod 命名空间，
	// 这两步不能与另一个 Pod 的同类检查交错执行。
	s.uniAssignLock.Lock()
	defer s.uniAssignLock.Unlock()

	created := false
	uniID := cfg.UNIId
	if uniID != "" {
		// Pod（或该 Pod 之前的某次 ADD）指定了一块特定的 UNI。
		// 该注解可能指向一块已经不可用的 UNI，如果是 则把 uniID 置空，后续新建一块 UNI。
		if uni, err := s.uapiDescribeUNI(uniID); err != nil {
			ulog.Warnf("UNI %s requested by pod %s/%s is not found (%v), create a new one", uniID, pod.Namespace, pod.Name, err)
			uniID = ""
		} else if uni.AttachInstanceId != "" && uni.AttachInstanceId != s.hostId {
			ulog.Warnf("UNI %s requested by pod %s/%s is attached to %s, create a new one", uniID, pod.Namespace, pod.Name, uni.AttachInstanceId)
			uniID = ""
		} else if uni.AttachInstanceId == s.hostId && !interfaceInHostNamespace(uni) {
			// UNI 挂载在本节点上，但它的网卡不在宿主机的网络命名空间里。
			if linkInNetNSPath(netNS, uni.MacAddress) {
				ulog.Infof("UNI %s requested by pod %s/%s is already in its network namespace, reuse it", uniID, pod.Namespace, pod.Name)
			} else {
				ulog.Warnf("UNI %s requested by pod %s/%s is not available in host namespace, create a new one", uniID, pod.Namespace, pod.Name)
				uniID = ""
			}
		}
	}
	if uniID == "" {
		var err error
		uniID, err = s.uapiCreateUNI(pod, cfg)
		if err != nil {
			ulog.Errorf("Allocate UNI from unetwork service error: %v", err)
			return nil, "", err
		}
		created = true
		// 把 UNI 写回注解
		if err := s.setPodAnnotation(pod, map[string]string{AnnotationUNIID: uniID}); err != nil {
			ulog.Warnf("Set UNI annotation for pod %s/%s error: %v", pod.Namespace, pod.Name, err)
		}
	}

	uni, err := s.setupUNI(uniID, netNS)
	if err != nil {
		ulog.Errorf("Set up UNI %v for pod %s/%s error: %v", uniID, pod.Namespace, pod.Name, err)
		if created {
			s.rollBackUNI(string(pod.UID), uniID)
		}
		return nil, "", err
	}

	// 用户在注解中指定了已有的 UNI 时，该 UNI 上与 EIP 相关的一切都保持原样
	userSpecifiedUNI := reusedUserSpecifiedUNI(pod, uni, created)

	// 用户指定的 UNI 只保证 uni-id 注解存在，不改动其 EIP 相关的注解。
	annotations := map[string]string{AnnotationUNIID: uni.InterfaceId}
	var eipID string
	if userSpecifiedUNI {
		ulog.Infof("UNI %s of pod %s/%s is specified by user, skip all EIP operations", uni.InterfaceId, pod.Namespace, pod.Name)
		if cfg.EnableEIP || cfg.EIPId != "" || cfg.EIPAddr != "" {
			ulog.Warnf("Pod %s/%s specifies both uni-id and EIP annotations, ignore the EIP annotations and keep EIPs of UNI %s as they are",
				pod.Namespace, pod.Name, uni.InterfaceId)
		}
	} else {
		eipID, err = s.ensureEIPForUNI(pod, cfg, uni.InterfaceId)
		if err != nil {
			ulog.Errorf("Ensure EIP for pod %s/%s in UNI %v error: %v", pod.Namespace, pod.Name, uni.InterfaceId, err)
			if created {
				s.rollBackUNI(string(pod.UID), uniID)
			}
			return nil, "", err
		}
		if eipID != "" {
			annotations[AnnotationEIPID] = eipID
			if eipSet, err := s.uapiDescribeEIP(eipID); err == nil && len(eipSet.EIPAddr) > 0 {
				annotations[AnnotationEIPAddr] = eipSet.EIPAddr[0].IP
			}
		}
	}

	uni, err = s.uapiDescribeUNI(uni.InterfaceId)
	if err != nil {
		return nil, "", fmt.Errorf("cannot describe UNI %s after setting it up: %v", uniID, err)
	}
	// 用户指定的 UNI 上如果绑定了 EIP，将它记录起来
	if userSpecifiedUNI {
		eipID = ""
		if len(uni.EIPIdSet) > 0 {
			eipID = uni.EIPIdSet[0]
		}
	}
	if err := s.setPodAnnotation(pod, annotations); err != nil {
		ulog.Warnf("Update annotation for pod %s/%s error: %v", pod.Namespace, pod.Name, err)
	}

	ulog.Infof("Pod %s/%s, network namespace %s now has dedicated UNI %s, EIP %q",
		pod.Namespace, pod.Name, netNS, uni.InterfaceId, eipID)
	return uni, eipID, nil
}

// reusedUserSpecifiedUNI 判断本次 ADD 复用的 UNI 是否是用户在注解中指定的已有 UNI。
func reusedUserSpecifiedUNI(pod *v1.Pod, uni *vpc.NetworkInterface, created bool) bool {
	if created || uni == nil {
		return false
	}
	return uni.Remark != getUNetRemark(string(pod.UID))
}

// ensureEIPForUNI 确保有一块 EIP 绑定在 UNI 上。当 Pod 不需要 EIP 时返回空字符串。
func (s *ipamServer) ensureEIPForUNI(pod *v1.Pod, cfg *EIPCfg, uniID string) (string, error) {
	if !cfg.EnableEIP {
		return "", nil
	}

	eipID := ""
	if cfg.EIPId != "" {
		if _, err := s.uapiDescribeEIP(cfg.EIPId); err == nil {
			eipID = cfg.EIPId
		} else {
			ulog.Warnf("EIP %s requested by pod %s/%s is not usable (%v)", cfg.EIPId, pod.Namespace, pod.Name, err)
		}
	}
	if eipID == "" && cfg.EIPAddr != "" {
		if eipSet, err := s.uapiDescribeEIPByAddr(cfg.EIPAddr); err == nil {
			eipID = eipSet.EIPId
		} else {
			ulog.Warnf("EIP with address %s requested by pod %s/%s is not found (%v)", cfg.EIPAddr, pod.Namespace, pod.Name, err)
		}
	}

	allocated := false
	if eipID == "" {
		ulog.Infof("Allocate a new EIP for pod %s/%s", pod.Namespace, pod.Name)
		eip, err := s.uapiAllocateEIP(pod, cfg)
		if err != nil {
			return "", fmt.Errorf("allocate EIP error: %v", err)
		}
		eipID = eip.EIPId
		allocated = true
	}

	if err := s.uapiBindEIPForUNI(eipID, uniID); err != nil {
		if allocated {
			// 该 EIP 没有绑定到任何资源，释放掉，避免 Pod 配置失败后泄漏。
			if rErr := s.uapiReleaseEIP(eipID); rErr != nil {
				ulog.Errorf("Release EIP %s after failed bind error: %v", eipID, rErr)
			}
		}
		return "", fmt.Errorf("bind EIP %s to UNI %s error: %v", eipID, uniID, err)
	}
	return eipID, nil
}

func (s *ipamServer) rollBackUNI(podUID string, interfaceId string) {
	go func() {
		if err := s.releaseUNI(podUID, interfaceId); err != nil {
			ulog.Errorf("Release UNI %s error: %v", interfaceId, err)
		}
	}()
}

func (s *ipamServer) tearDownDedicatedUNIForPod(pn *rpc.PodNetwork) error {
	ulog.Infof("Tear down UNI for pod %s/%s", pn.PodNS, pn.PodName)
	if pn.InterfaceID == "" {
		return nil
	}
	if err := s.releaseUNI(pn.PodUID, pn.InterfaceID); err != nil {
		return fmt.Errorf("fail to release uni %s, %v", pn.InterfaceID, err)
	}
	return nil
}

// releaseUNI 将 UNI 从实例上摘除。当该 UNI 是 ipamd 为此 Pod 创建的时候，
// 绑定在其上的 EIP 也会被解绑，其中由 ipamd 创建的 EIP 会被释放，最后删除 UNI。
func (s *ipamServer) releaseUNI(podUID, uniId string) error {
	uni, err := s.uapiDescribeUNI(uniId)
	if err != nil {
		if strings.Contains(err.Error(), "not found") {
			ulog.Infof("UNI %s has already been deleted in previous CNI command DEL", uniId)
			return nil
		}
		return err
	}

	// 如果 UNI 挂载在别的实例上，这里无需处理，该 UNI 不属于当前节点。
	if uni.AttachInstanceId != "" && uni.AttachInstanceId != s.hostId {
		ulog.Warnf("UNI %s is attached to %s instead of %s, skip releasing it", uniId, uni.AttachInstanceId, s.hostId)
		return nil
	}

	expectedRemark := getUNetRemark(podUID)
	createdByIpamd := uni.Remark == expectedRemark

	// ipamd 为此 Pod 创建的 EIP 总是需要解绑并释放。
	// 当 UNI 本身也是 ipamd 创建的时候，它即将被删除，因此其上其余的 EIP
	// （例如用户自备的 EIP）也要一并解绑，否则会滞留在这块 UNI 上。
	for _, eip := range uni.EIPIdSet {
		eipSet, err := s.uapiDescribeEIP(eip)
		if err != nil {
			ulog.Warnf("Describe eip %s error: %v", eip, err)
			continue
		}
		ownEIP := eipSet.Remark == expectedRemark
		if !ownEIP && !createdByIpamd {
			continue
		}
		if err = s.uapiUnbindEIP(eip, uni.InterfaceId, ResourceTypeUNI); err != nil {
			return fmt.Errorf("unbind EIP %s from UNI %s error: %v", eip, uni.InterfaceId, err)
		}
		if ownEIP {
			ulog.Infof("Release EIP %s for %s", eip, expectedRemark)
			if err = s.uapiReleaseEIP(eip); err != nil {
				return fmt.Errorf("release EIP %s error: %v", eip, err)
			}
		} else {
			ulog.Infof("EIP %s was not created for pod %s, keep it", eip, podUID)
		}
	}

	if uni.AttachInstanceId == s.hostId {
		if err = s.uapiDetachUNI(uni.AttachInstanceId, uni.InterfaceId); err != nil {
			ulog.Errorf("Detach UNI %s from %s error: %v", uni.InterfaceId, uni.AttachInstanceId, err)
			return err
		}
	}

	if !createdByIpamd {
		ulog.Infof("UNI %s was not created for pod %s, keep it", uniId, podUID)
		return nil
	}

	return s.uapiDeleteUNI(uni.InterfaceId)
}

// setupUNI 将 UNI 挂载到实例上，并在 Pod 的网络命名空间内完成配置。
func (s *ipamServer) setupUNI(id string, netNS string) (*vpc.NetworkInterface, error) {
	nsHandler, err := ns.GetNS(netNS)
	if err != nil {
		return nil, err
	}
	defer nsHandler.Close()

	// 将 UNI 挂载到 UHost 上
	if err = s.uapiAttachUNI(s.hostId, id); err != nil {
		ulog.Errorf("Attach UNI %v to %v error: %v", id, s.hostId, err)
		return nil, err
	}
	uni, err := s.uapiDescribeUNI(id)
	if err != nil {
		return nil, err
	}

	// 配置过程只完成了一部分又重试 ADD 时，网卡可能已经位于 Pod 的网络命名空间中。
	if link, ok := findLinkInNetNS(nsHandler, uni.MacAddress); ok {
		ulog.Infof("UNI %s is already in the pod network namespace, reconfigure it", id)
		return uni, nsHandler.Do(func(_ ns.NetNS) error {
			return configureUNIInPodNamespace(uni, link, s.svcCIDR, s.nodeIpAddr)
		})
	}

	link, err := s.waitInterfaceOfUNI(uni)
	if err != nil {
		return nil, err
	}

	// 修改 MTU
	mtu := defaultMtu
	if masterIface, mErr := net.InterfaceByName(iputils.GetMasterInterface()); mErr == nil && masterIface.MTU > 0 {
		mtu = masterIface.MTU
	}
	if err = netlink.LinkSetMTU(link, mtu); err != nil {
		ulog.Errorf("Modify mtu for link %v error: %v", link.Attrs().Name, err)
		return nil, err
	}

	// 将网卡移入 Pod 的命名空间
	if err = netlink.LinkSetNsFd(link, int(nsHandler.Fd())); err != nil {
		return nil, fmt.Errorf("cannot move link %s to network namespace of netns %v(%d), %v",
			link.Attrs().Name, netNS, int(nsHandler.Fd()), err)
	}

	linkName := link.Attrs().Name
	err = nsHandler.Do(func(_ ns.NetNS) error {
		link, err := netlink.LinkByName(linkName)
		if err != nil {
			return fmt.Errorf("cannot find link %s inside pod network namespace: %v", linkName, err)
		}
		return configureUNIInPodNamespace(uni, link, s.svcCIDR, s.nodeIpAddr)
	})
	if err != nil {
		return nil, err
	}

	return uni, nil
}

// configureUNIInPodNamespace 将 UNI 重命名为 eth0，并为其配置 Pod 的 IP 和路由。
func configureUNIInPodNamespace(uni *vpc.NetworkInterface, link netlink.Link, svcCIDR *net.IPNet, nodeIpAddr *netlink.Addr) error {
	if link.Attrs().Name != podInterfaceName {
		if err := netlink.LinkSetName(link, podInterfaceName); err != nil {
			return fmt.Errorf("cannot change link name to %s inside pod network namespace, %v", podInterfaceName, err)
		}
	}
	link, err := netlink.LinkByName(podInterfaceName)
	if err != nil {
		return err
	}

	// 为主网卡配置主 IP
	if len(uni.PrivateIpSet) == 0 {
		return fmt.Errorf("no primary ip to be assigned to uni %v", uni.InterfaceId)
	}
	h, _ := net.IPMask(net.ParseIP(uni.Netmask).To4()).Size()
	addr, err := netlink.ParseAddr(uni.PrivateIpSet[0] + "/" + fmt.Sprintf("%d", h))
	if err != nil {
		return fmt.Errorf("parse addr %s of uni %v failed, %v", uni.PrivateIpSet[0], uni.InterfaceId, err)
	}
	// 使用 AddrReplace，这样重试的 ADD 不会因为地址已存在而失败。
	if err = netlink.AddrReplace(link, addr); err != nil {
		return fmt.Errorf("cannot add ip %s to uni %v, %v", uni.PrivateIpSet[0], uni.InterfaceId, err)
	}

	// 启用网卡
	if err = netlink.LinkSetUp(link); err != nil {
		return fmt.Errorf("cannot set link up inside pod network namespace, %v", err)
	}

	// 配置默认路由，等价于：
	// ip r replace default via 10.10.0.1 dev eth0
	if err = netlink.RouteReplace(&netlink.Route{
		LinkIndex: link.Attrs().Index,
		Scope:     netlink.SCOPE_UNIVERSE,
		Dst:       nil,
		Gw:        net.ParseIP(uni.Gateway),
	}); err != nil {
		return fmt.Errorf("unable to add default route rule to gateway %s, %v", uni.Gateway, err)
	}

	// 将 Service CIDR 的流量路由回根网络命名空间
	if svcCIDR != nil && nodeIpAddr != nil {
		if err = netlink.RouteReplace(&netlink.Route{
			LinkIndex: link.Attrs().Index,
			Scope:     netlink.SCOPE_UNIVERSE,
			Dst:       svcCIDR,
			Gw:        nodeIpAddr.IP,
		}); err != nil {
			return fmt.Errorf("failed to route service cidr %v to root network namespace(next hop %s), %v", svcCIDR, nodeIpAddr.IP, err)
		}
	}

	// 使用 UNI 的硬件地址发送地址通告（免费 ARP 请求 + 应答）。
	// UNI 的内网 IP 可能曾是其他节点上一块旧 UNI 的地址，其他云主机的 ARP 缓存
	// 还指向旧 MAC；只发免费 ARP 请求时，部分主机不会更新缓存，因此额外发送应答。
	announceUNIAddress(link.Attrs().Name, uni)
	return nil
}

// announceUNIAddress 在 linkName 这张 UNI 网卡上通告其主 IP，促使同二层网络中
// 其他主机更新该 IP 的 ARP 缓存。通告失败不影响 Pod 网络配置，只记录日志。
func announceUNIAddress(linkName string, uni *vpc.NetworkInterface) {
	if uni == nil || len(uni.PrivateIpSet) == 0 {
		return
	}
	if err := uniarping.AnnounceAddress(net.ParseIP(uni.PrivateIpSet[0]), linkName); err != nil {
		ulog.Warnf("Announce address %s of UNI %s on %s error: %v",
			uni.PrivateIpSet[0], uni.InterfaceId, linkName, err)
		return
	}
	ulog.Infof("Announced address %s of UNI %s on %s with mac %s",
		uni.PrivateIpSet[0], uni.InterfaceId, linkName, uni.MacAddress)
}

// findLinkInNetNS 在指定网络命名空间中按 MAC 地址查找网卡。
func findLinkInNetNS(netNS ns.NetNS, mac string) (netlink.Link, bool) {
	var found netlink.Link
	err := netNS.Do(func(_ ns.NetNS) error {
		links, err := netlink.LinkList()
		if err != nil {
			return err
		}
		for _, link := range links {
			if strings.EqualFold(link.Attrs().HardwareAddr.String(), mac) {
				found = link
				return nil
			}
		}
		return nil
	})
	if err != nil || found == nil {
		return nil, false
	}
	return found, true
}

// linkInNetNSPath 判断 path 对应的网络命名空间中是否存在指定 MAC 地址的网卡。
func linkInNetNSPath(path, mac string) bool {
	netNS, err := ns.GetNS(path)
	if err != nil {
		return false
	}
	defer netNS.Close()
	_, ok := findLinkInNetNS(netNS, mac)
	return ok
}

// waitInterfaceOfUNI 轮询当前网络命名空间，直到 UNI 的网卡出现。该网卡由 VPC 在UNI 挂载到实例后异步创建。
func (s *ipamServer) waitInterfaceOfUNI(uni *vpc.NetworkInterface) (netlink.Link, error) {
	timeout := time.After(uniAttachTimeout)
	ticker := time.NewTicker(uniAttachInterval)
	defer ticker.Stop()
	for {
		link, err := findInterfaceOfUNI(uni)
		if err == nil {
			return link, nil
		}
		select {
		case <-timeout:
			return nil, err
		case <-ticker.C:
		}
	}
}

// findInterfaceOfUNI 在当前网络命名空间中查找 UNI 对应的网卡。
func findInterfaceOfUNI(uni *vpc.NetworkInterface) (netlink.Link, error) {
	links, err := netlink.LinkList()
	if err != nil {
		ulog.Errorf("List all interfaces error: %v", err)
		return nil, err
	}

	for _, link := range links {
		if strings.EqualFold(link.Attrs().HardwareAddr.String(), uni.MacAddress) {
			ulog.Infof("Link %s (type %s) is the interface of UNI %s, MacAddr %v", link.Attrs().Name, link.Type(), uni.InterfaceId, uni.MacAddress)
			return link, nil
		}
	}

	return nil, fmt.Errorf("cannot find interface of attached UNI %v", uni.InterfaceId)
}

// interfaceInHostNamespace 判断 UNI 的网卡是否位于宿主机的网络命名空间中，
// 这是将其移入 Pod 的前提条件。
func interfaceInHostNamespace(uni *vpc.NetworkInterface) bool {
	_, err := findInterfaceOfUNI(uni)
	return err == nil
}
