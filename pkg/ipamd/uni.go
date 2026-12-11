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
	"errors"
	"fmt"
	"net"
	"strings"
	"time"

	"github.com/containernetworking/plugins/pkg/ns"
	"github.com/ucloud/ucloud-sdk-go/services/vpc"
	v1beta1 "github.com/ucloud/uk8s-cni-vpc/kubernetes/apis/vipcontroller/v1beta1"
	"github.com/ucloud/uk8s-cni-vpc/pkg/iputils"
	"github.com/ucloud/uk8s-cni-vpc/pkg/ulog"
	"github.com/ucloud/uk8s-cni-vpc/pkg/vpcres"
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
// claim 非空表示该 UNI 由同名 UniClaim 托管：UNI/EIP 需要跨 Pod 重建复用，且由vpc-controller 负责最终回收。
func (s *ipamServer) setupDedicatedUNIForPod(pod *v1.Pod, netNS string, cfg *EIPCfg, claim *v1beta1.UniClaim) (*vpc.NetworkInterface, string, error) {
	ulog.Infof("Set up dedicated UNI for pod %s/%s, network namespace %s", pod.Namespace, pod.Name, netNS)

	// 串行化整个配置过程：判断注解指定的 UNI 是否可用、以及把它移入 Pod 命名空间，
	// 这两步不能与另一个 Pod 的同类检查交错执行。
	s.uniAssignLock.Lock()
	defer s.uniAssignLock.Unlock()

	if claim != nil {
		latest, err := s.tryAcquireUniClaim(claim, pod)
		if err != nil {
			if errors.Is(err, errUniClaimBusy) {
				return nil, "", fmt.Errorf("uniclaim %s/%s is still used by another pod instance: %w", claim.Namespace, claim.Name, err)
			}
			return nil, "", err
		}
		claim = latest
		// 资源归属跟着 claim 走，而不是 Pod 实例。
		cfg.RemarkID = string(claim.UID)
		cfg.ClaimName = claim.Name
	}
	// detachOwnedUNI 判断是否可以将一块挂在别的实例上的 UNI 解绑。
	detachOwnedUNI := func(uni *vpc.NetworkInterface) bool {
		return claim != nil && uni.Remark == getUNetRemark(cfg.RemarkIDForPod(pod))
	}

	created := false
	detachFrom := ""
	uniID := cfg.UNIId
	if uniID != "" {
		// Pod（或该 Pod 之前的某次 ADD）指定了一块特定的 UNI。
		uni, err := s.uapiDescribeUNI(uniID)
		switch {
		case err != nil:
			ulog.Warnf("UNI %s requested by pod %s/%s is not found (%v), create a new one", uniID, pod.Namespace, pod.Name, err)
			uniID = ""
		case uni.AttachInstanceId != "" && uni.AttachInstanceId != s.hostId:
			if detachOwnedUNI(uni) {
				// 允许跨节点迁移：先解绑旧实例，再由 setupUNI 挂载到本节点。
				ulog.Infof("UNI %s of pod %s/%s is attached to %s, migrate it to %s",
					uniID, pod.Namespace, pod.Name, uni.AttachInstanceId, s.hostId)
				detachFrom = uni.AttachInstanceId
			} else if claim != nil {
				// claim 记录了一块并非由 ipamd 创建、且仍挂在其他实例上的 UNI，不做自动迁移，重试等待人工处理。
				return nil, "", fmt.Errorf("UNI %s of pod %s/%s is attached to %s and is not managed by ipamd, cannot migrate it",
					uniID, pod.Namespace, pod.Name, uni.AttachInstanceId)
			} else {
				ulog.Warnf("UNI %s requested by pod %s/%s is attached to %s, create a new one", uniID, pod.Namespace, pod.Name, uni.AttachInstanceId)
				uniID = ""
			}
		case uni.AttachInstanceId == s.hostId && !interfaceInHostNamespace(uni):
			// UNI 挂载在本节点上，但它的网卡不在宿主机的网络命名空间里。
			if linkInNetNSPath(netNS, uni.MacAddress) {
				ulog.Infof("UNI %s requested by pod %s/%s is already in its network namespace, reuse it", uniID, pod.Namespace, pod.Name)
			} else if claim != nil && claim.Status.AttachedPodUID != string(pod.UID) && detachOwnedUNI(uni) {
				// 网卡还残留在上一个 Pod 实例（已不存在）的网络命名空间里，解绑后重新挂载即可恢复正常。
				ulog.Infof("UNI %s of pod %s/%s is stuck in a stale network namespace, detach and re-attach it",
					uniID, pod.Namespace, pod.Name)
				detachFrom = s.hostId
			} else if claim != nil {
				// 本 Pod 的上一次 ADD 尚未完成，等待其网络命名空间就绪。
				return nil, "", fmt.Errorf("UNI %s of pod %s/%s is not available in host namespace yet, retry later",
					uniID, pod.Namespace, pod.Name)
			} else {
				ulog.Warnf("UNI %s requested by pod %s/%s is not available in host namespace, create a new one", uniID, pod.Namespace, pod.Name)
				uniID = ""
			}
		}
	}

	if detachFrom != "" {
		if err := s.uapiDetachUNI(detachFrom, uniID); err != nil {
			return nil, "", fmt.Errorf("cannot detach UNI %s from %s while migrating it: %v", uniID, detachFrom, err)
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
			s.rollBackUNI(cfg.RemarkIDForPod(pod), uniID)
		}
		return nil, "", err
	}

	// 只有 ipamd 为这个 Pod 创建的 UNI 才由 ipamd 负责其 EIP。
	// 用户通过 uni-id 自备的 UNI，此时忽略 eip / eip-id / eip-addr 注解，既不申请也不绑定 EIP。
	ownedByIpamd := created || uni.Remark == getUNetRemark(cfg.RemarkIDForPod(pod))
	eipCfg := cfg
	if !ownedByIpamd {
		if cfg.EnableEIP || cfg.EIPId != "" || cfg.EIPAddr != "" {
			ulog.Infof("UNI %s of pod %s/%s is not created by ipamd, ignore its EIP annotations and use the UNI as-is",
				uni.InterfaceId, pod.Namespace, pod.Name)
		}
		ignored := *cfg
		ignored.EnableEIP = false
		ignored.EIPId = ""
		ignored.EIPAddr = ""
		eipCfg = &ignored
	} else if claim != nil && claim.Status.EIPID != "" {
		// claim 记录的 EIP 优先，确保 Pod 重建后公网地址不变。
		preserved := *cfg
		preserved.RemarkID = cfg.RemarkID
		preserved.ClaimName = cfg.ClaimName
		preserved.EnableEIP = true
		preserved.EIPId = claim.Status.EIPID
		preserved.EIPAddr = ""
		eipCfg = &preserved
	}

	eipID, err := s.ensureEIPForUNI(pod, eipCfg, uni.InterfaceId)
	if err != nil {
		ulog.Errorf("Ensure EIP for pod %s/%s in UNI %v error: %v", pod.Namespace, pod.Name, uni.InterfaceId, err)
		if created {
			s.rollBackUNI(cfg.RemarkIDForPod(pod), uniID)
		}
		return nil, "", err
	}

	uni, err = s.uapiDescribeUNI(uni.InterfaceId)
	if err != nil {
		return nil, "", fmt.Errorf("cannot describe UNI %s after setting it up: %v", uniID, err)
	}

	annotations := map[string]string{AnnotationUNIID: uni.InterfaceId}
	if claim != nil {
		annotations[AnnotationUNIClaim] = claim.Name
	}
	if eipID != "" {
		annotations[AnnotationEIPID] = eipID
		if eipSet, err := s.uapiDescribeEIP(eipID); err == nil && len(eipSet.EIPAddr) > 0 {
			annotations[AnnotationEIPAddr] = eipSet.EIPAddr[0].IP
		}
	} else if !ownedByIpamd && len(uni.EIPIdSet) > 0 {
		// Pod 自备的 UNI：EIP 由用户管理，这里只把 UNI 上已有的 EIP 记录下来供排查，不会对 EIP 做任何申请、绑定或解绑操作。
		ulog.Infof("UNI %s of pod %s/%s already has EIP %v, keep it as-is",
			uni.InterfaceId, pod.Namespace, pod.Name, uni.EIPIdSet)
	}
	if err := s.setPodAnnotation(pod, annotations); err != nil {
		ulog.Warnf("Update annotation for pod %s/%s error: %v", pod.Namespace, pod.Name, err)
	}

	if claim != nil {
		if err := s.markUniClaimAttached(claim, pod, uni, eipID, ownedByIpamd); err != nil {
			// 状态写入失败不应让 CNI ADD 失败：资源已就绪，下一次 ADD 会重新写入。
			ulog.Warnf("Update UniClaim %s/%s status error: %v", claim.Namespace, claim.Name, err)
		}
	}

	ulog.Infof("Pod %s/%s, network namespace %s now has dedicated UNI %s, EIP %q",
		pod.Namespace, pod.Name, netNS, uni.InterfaceId, eipID)
	return uni, eipID, nil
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

// rollBackUNI 在配置失败时异步回收刚创建的资源。remarkID 是写入 UNI/EIP 的
// 归属标识，用于判断资源是否由 ipamd 创建。
func (s *ipamServer) rollBackUNI(remarkID string, interfaceId string) {
	go func() {
		if err := s.releaseUNI(remarkID, interfaceId); err != nil {
			ulog.Errorf("Release UNI %s error: %v", interfaceId, err)
		}
	}()
}

func (s *ipamServer) tearDownDedicatedUNIForPod(pn *rpc.PodNetwork) error {
	ulog.Infof("Tear down UNI for pod %s/%s", pn.PodNS, pn.PodName)
	if pn.InterfaceID == "" {
		return nil
	}

	// 由 UniClaim 托管的 UNI 需要保留给同名 Pod 重建时复用：只更新 claim 状态，
	// 不解绑 EIP、不 detach、不删除。真正的回收由 vpc-controller 在 claim 删除时完成。
	backed, err := s.markUniClaimDetached(pn)
	if err != nil {
		// 状态写入失败时不做任何销毁动作，让 CNI DEL 重试。
		return fmt.Errorf("update uniclaim for %s/%s: %v", pn.PodNS, pn.PodName, err)
	}
	if backed {
		ulog.Infof("Keep UNI %s of pod %s/%s attached for its UniClaim", pn.InterfaceID, pn.PodNS, pn.PodName)
		return nil
	}

	if err := s.releaseUNI(pn.PodUID, pn.InterfaceID); err != nil {
		return fmt.Errorf("fail to release uni %s, %v", pn.InterfaceID, err)
	}
	return nil
}

// releaseUNI 将 UNI 从实例上摘除。当该 UNI 是 ipamd 为此 Pod 创建的时候，
// 绑定在其上的 EIP 也会被解绑，其中由 ipamd 创建的 EIP 会被释放，最后删除 UNI。
func (s *ipamServer) releaseUNI(owner, uniId string) error {
	uni, err := s.uapiDescribeUNI(uniId)
	if err != nil {
		if errors.Is(err, vpcres.ErrResourceNotFound) {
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

	expectedRemark := getUNetRemark(owner)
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
			ulog.Infof("EIP %s was not created for %s, keep it", eip, owner)
		}
	}

	if uni.AttachInstanceId == s.hostId {
		if err = s.uapiDetachUNI(uni.AttachInstanceId, uni.InterfaceId); err != nil {
			ulog.Errorf("Detach UNI %s from %s error: %v", uni.InterfaceId, uni.AttachInstanceId, err)
			return err
		}
	}

	if !createdByIpamd {
		ulog.Infof("UNI %s was not created for %s, keep it", uniId, owner)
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

	return nil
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
