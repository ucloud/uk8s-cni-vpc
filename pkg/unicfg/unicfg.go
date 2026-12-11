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

// Package unicfg 集中定义独占 UNI（以及其上的 EIP）相关的 Pod 注解与解析逻辑。
// ipamd 与 vpc-controller 都需要这些定义，放在独立包里避免 vpc-controller
// 反向依赖包含 netlink/boltdb 的 pkg/ipamd。
package unicfg

import (
	"strconv"
	"strings"

	"github.com/ucloud/uk8s-cni-vpc/pkg/deviceplugin"
	v1 "k8s.io/api/core/v1"
)

const (
	// 需要独占 UNI（以及绑定在该 UNI 上的 EIP）的 Pod，通过以下注解进行配置：
	//
	//   network.kubernetes.io/eip: "true"       # 申请独占 UNI，并在其上绑定一个 EIP
	//   network.kubernetes.io/uni-id: uni-xxx   # 可选，复用已存在的 UNI。UNI 不是 ipamd 为此 Pod 创建的时候，
	//                                           # 忽略以下 EIP 注解，UNI 上已有的 EIP 保持不变
	//   network.kubernetes.io/eip-id: eip-xxx   # 可选，绑定已存在的 EIP
	//   network.kubernetes.io/eip-addr: 1.2.3.4 # 可选，按地址绑定已存在的 EIP。如果不存在则去创建
	//   network.kubernetes.io/eip-paymode: traffic # 可选，创建 EIP 计费模式，traffic 或 bandwidth
	//   network.kubernetes.io/eip-bandwidth: 2    # 可选，创建 EIP 带宽，单位 Mbps
	//   network.kubernetes.io/eip-chargetype: month # 可选，创建 EIP 计费类型，month 或 dynamic
	//   network.kubernetes.io/eip-quantity: 1      # 可选，创建 EIP 的购买时长（月/年），仅 month、year 生效，默认 1
	//   network.kubernetes.io/firewall-id: firewall-xxx # 可选，新建 UNI 时绑定的防火墙 ID
	//   network.kubernetes.io/sharebandwidth-id: sbw-xxx # 可选，UNI 所属共享带宽 ID
	AnnotationPodNeedEIP       = "network.kubernetes.io/eip"
	AnnotationEIPID            = "network.kubernetes.io/eip-id"
	AnnotationEIPAddr          = "network.kubernetes.io/eip-addr"
	AnnotationUNIID            = "network.kubernetes.io/uni-id"
	AnnotationEIPPayMode       = "network.kubernetes.io/eip-paymode"
	AnnotationEIPBandwidth     = "network.kubernetes.io/eip-bandwidth"
	AnnotationEIPChargeType    = "network.kubernetes.io/eip-chargetype"
	AnnotationEIPQuantity      = "network.kubernetes.io/eip-quantity"
	AnnotationFirewallId       = "network.kubernetes.io/firewall-id"
	AnnotationShareBandwidthId = "network.kubernetes.io/sharebandwidth-id"

	// AnnotationUNIClaim 由 ipamd 在复用/创建 UniClaim 之后写回 Pod，
	// 用于区分「ipamd 写回的 uni-id」与「用户显式指定」两种情况。
	AnnotationUNIClaim = "network.kubernetes.io/uni-claim"

	// AnnotationCalicoPolicyPodIP 解决 calico policy 在使用了 postStart 情况下规则无法及时下发的问题。
	AnnotationCalicoPolicyPodIP = "cni.projectcalico.org/podIP"
)

// EIPCfg 是独占 UNI 及其上 EIP 的配置。
type EIPCfg struct {
	// UNIId 是 Pod 指定的 UNI，为空表示由 ipamd 新建一块。
	UNIId string
	// EIPId 是 Pod 指定的 EIP，优先级高于 EIPAddr。
	EIPId string
	// EIPAddr 是 Pod 指定的 EIP 地址。
	EIPAddr string
	// EnableEIP 表示 Pod 是否需要在其 UNI 上绑定 EIP。
	// 当 UNI 是指定时，该字段以及 EIPId、EIPAddr 都会被忽略
	EnableEIP bool

	Bandwidth int
	// BandwidthSet 表示 Bandwidth 来自注解，而不是默认值。
	BandwidthSet bool
	// Quantity 是 EIP 的购买时长（月/年），仅包月、包年有效，默认 1。
	Quantity         int
	PayMode          string
	ChargeType       string
	FirewallId       string
	ShareBandwidthId string

	// RemarkID 是写入 UNI/EIP Remark 的身份标识，也是判断资源是否由 ipamd
	// 创建的依据。为空表示使用 Pod UID（兼容旧行为）；当 UNI 归属于某个
	// UniClaim 时，这里填 claim 的 UID，使资源归属跟随 claim 而不是 Pod 实例。
	RemarkID string
	// ClaimName 非空表示该 UNI 由同名 UniClaim 托管。
	ClaimName string
}

// RemarkIDForPod 返回应写入 UNI/EIP Remark 的标识。
func (cfg *EIPCfg) RemarkIDForPod(pod *v1.Pod) string {
	if cfg.RemarkID != "" {
		return cfg.RemarkID
	}
	return string(pod.UID)
}

// ParsePodConfig 判断该 Pod 是否应被分配一块独占 UNI，而不是在节点的主网卡上分配辅助 IP。
func ParsePodConfig(pod *v1.Pod) (bool, *EIPCfg) {
	needEIP := false
	if val, found := pod.Annotations[AnnotationPodNeedEIP]; found {
		needEIP = strings.EqualFold(val, "true")
	}

	uniID := strings.TrimSpace(pod.Annotations[AnnotationUNIID])
	eipID := strings.TrimSpace(pod.Annotations[AnnotationEIPID])
	eipAddr := strings.TrimSpace(pod.Annotations[AnnotationEIPAddr])

	// 注解中指定了已有的 UNI/EIP 时，即使 Pod 忘记申请 device plugin 资源，也认为它需要独占 UNI。
	annotationDriven := uniID != "" || eipID != "" || eipAddr != "" || needEIP
	if !annotationDriven && !PodRequestsUNI(pod) {
		return false, nil
	}
	if needEIP || eipID != "" || eipAddr != "" {
		needEIP = true
	}

	// 注意：即使 Pod 指定了 uni-id，这里也不清空 EIP 配置。
	cfg := &EIPCfg{
		UNIId:            uniID,
		EIPId:            eipID,
		EIPAddr:          eipAddr,
		EnableEIP:        needEIP,
		PayMode:          pod.Annotations[AnnotationEIPPayMode],
		ChargeType:       pod.Annotations[AnnotationEIPChargeType],
		ShareBandwidthId: pod.Annotations[AnnotationShareBandwidthId],
		FirewallId:       pod.Annotations[AnnotationFirewallId],
		Bandwidth:        2,
		Quantity:         1,
	}
	if len(pod.Annotations[AnnotationEIPBandwidth]) > 0 {
		if bandwidth, err := strconv.Atoi(pod.Annotations[AnnotationEIPBandwidth]); err == nil && bandwidth > 0 {
			cfg.Bandwidth = bandwidth
			cfg.BandwidthSet = true
		}
	}
	if len(pod.Annotations[AnnotationEIPQuantity]) > 0 {
		if quantity, err := strconv.Atoi(pod.Annotations[AnnotationEIPQuantity]); err == nil && quantity > 0 {
			cfg.Quantity = quantity
		}
	}

	return true, cfg
}

// PodRequestsUNI 检查 Pod 是否有容器申请了 UNI 的 device plugin 资源，即 `ucloud.cn/uni`。
func PodRequestsUNI(pod *v1.Pod) bool {
	containers := make([]v1.Container, 0, len(pod.Spec.Containers)+len(pod.Spec.InitContainers))
	containers = append(containers, pod.Spec.Containers...)
	containers = append(containers, pod.Spec.InitContainers...)
	for _, c := range containers {
		if _, ok := c.Resources.Limits[deviceplugin.ResourceName]; ok {
			return true
		}
		if _, ok := c.Resources.Requests[deviceplugin.ResourceName]; ok {
			return true
		}
	}
	return false
}

// PodTemplateRequestsUNI 判断 StatefulSet 模板中的 Pod 是否会申请独占 UNI。
// 用于判断模板变更后是否还需要保留已有的 UniClaim。
func PodTemplateRequestsUNI(template *v1.PodTemplateSpec) bool {
	if template == nil {
		return false
	}
	for _, key := range []string{AnnotationUNIID, AnnotationPodNeedEIP, AnnotationEIPID, AnnotationEIPAddr} {
		if _, found := template.Annotations[key]; found {
			return true
		}
	}
	containers := make([]v1.Container, 0, len(template.Spec.Containers)+len(template.Spec.InitContainers))
	containers = append(containers, template.Spec.Containers...)
	containers = append(containers, template.Spec.InitContainers...)
	for _, c := range containers {
		if _, ok := c.Resources.Limits[deviceplugin.ResourceName]; ok {
			return true
		}
		if _, ok := c.Resources.Requests[deviceplugin.ResourceName]; ok {
			return true
		}
	}
	return false
}
