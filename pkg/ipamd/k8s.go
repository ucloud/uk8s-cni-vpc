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
	"encoding/json"
	"fmt"
	"os"
	"strings"

	"github.com/cockroachdb/errors"
	"github.com/ucloud/uk8s-cni-vpc/pkg/unicfg"
	"github.com/ucloud/uk8s-cni-vpc/rpc"

	v1 "k8s.io/api/core/v1"
	k8serr "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	"github.com/ucloud/uk8s-cni-vpc/pkg/ulog"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/util/retry"
)

const (
	KubeNodeLabelUhostID    = "UhostID"
	KubeNodeZoneKey         = "failure-domain.beta.kubernetes.io/zone"
	KubeNodeZoneTopologyKey = "topology.kubernetes.io/zone"

	AnnotationPodNetworkingName    = "network.kubernetes.io/ucloud-pod-networking-name"
	AnnotationPodNetworkingDisable = "network.kubernetes.io/ucloud-pod-networking-disable"

	// DefaultPodNetworkingName 是 Pod 未通过注解指定时使用的默认 PodNetworking 名称。
	DefaultPodNetworkingName = "default"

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

	AnnotationPodNeedEIP       = unicfg.AnnotationPodNeedEIP
	AnnotationEIPID            = unicfg.AnnotationEIPID
	AnnotationEIPAddr          = unicfg.AnnotationEIPAddr
	AnnotationUNIID            = unicfg.AnnotationUNIID
	AnnotationEIPPayMode       = unicfg.AnnotationEIPPayMode
	AnnotationEIPBandwidth     = unicfg.AnnotationEIPBandwidth
	AnnotationEIPChargeType    = unicfg.AnnotationEIPChargeType
	AnnotationEIPQuantity      = unicfg.AnnotationEIPQuantity
	AnnotationFirewallId       = unicfg.AnnotationFirewallId
	AnnotationShareBandwidthId = unicfg.AnnotationShareBandwidthId
	AnnotationUNIClaim         = unicfg.AnnotationUNIClaim

	//解决calico policy 在使用了postStart情况下规则无法及时下发的问题 https://github.com/projectcalico/calico/issues/3499
	//annotaion 见calico项目 https://github.com/projectcalico/calico/blob/79b442a53adb7d7f1fd62927d9322daf87dce9de/libcalico-go/lib/backend/k8s/conversion/constants.go
	//用户想使用该特性，必须要在启动参数设置calicoPolicyFlag=true
	AnnotationCalicoPolicyPodIP = unicfg.AnnotationCalicoPolicyPodIP
)

// EIPCfg 是独占 UNI 及其上 EIP 的配置，定义在 pkg/unicfg。
type EIPCfg = unicfg.EIPCfg

// EIP 计费模式的取值（与 UCloud AllocateEIP 的 PayMode 参数一致）。
const (
	EIPPayModeTraffic        = "Traffic"
	EIPPayModeBandwidth      = "Bandwidth"
	EIPPayModeShareBandwidth = "ShareBandwidth"
)

// 常见 EIP 带宽取值范围，单位为 Mbps。取自 UCloud AllocateEIP 文档：
// 流量计费 [1-300]，带宽计费 [1-10000]。
const (
	EIPMaxBandwidthByTraffic   = 300
	EIPMaxBandwidthByBandwidth = 10000
)

// validateEIPBilling 校验 EIP 计费相关的注解组合，返回规范化后的计费模式、
// 付费方式和带宽。校验只针对「需要新建 EIP」的场景做明显错误的拦截，
// 例如共享带宽模式缺少共享带宽 ID、带宽与计费模式不匹配等。
func validateEIPBilling(cfg *EIPCfg) (payMode, chargeType string, bandwidth int, err error) {
	if cfg.PayMode != "" {
		if _, ok := payModeMap[strings.ToLower(cfg.PayMode)]; !ok {
			return "", "", 0, fmt.Errorf("unsupported %s %q, valid values: traffic, bandwidth, sharebandwidth",
				AnnotationEIPPayMode, cfg.PayMode)
		}
	}
	if cfg.ChargeType != "" {
		if _, ok := chargeTypeMap[strings.ToLower(cfg.ChargeType)]; !ok {
			return "", "", 0, fmt.Errorf("unsupported %s %q, valid values: year, month, dynamic",
				AnnotationEIPChargeType, cfg.ChargeType)
		}
	}

	payMode = getPayMode(cfg.PayMode)
	chargeType = getChargeType(cfg.ChargeType)
	bandwidth = cfg.Bandwidth

	if cfg.ShareBandwidthId != "" && payMode != EIPPayModeShareBandwidth {
		return "", "", 0, fmt.Errorf("annotation %s is only valid when %s is %q, got %q",
			AnnotationShareBandwidthId, AnnotationEIPPayMode, strings.ToLower(EIPPayModeShareBandwidth), strings.ToLower(cfg.PayMode))
	}

	switch payMode {
	case EIPPayModeShareBandwidth:
		// 共享带宽模式下，带宽由共享带宽包决定，EIP 自身的带宽必须为 0。
		if cfg.ShareBandwidthId == "" {
			return "", "", 0, fmt.Errorf("annotation %s is required when %s is %q",
				AnnotationShareBandwidthId, AnnotationEIPPayMode, strings.ToLower(EIPPayModeShareBandwidth))
		}
		// 用户显式指定了非 0 带宽属于配置矛盾，直接报错而不是静默忽略。
		if cfg.BandwidthSet && bandwidth > 0 {
			return "", "", 0, fmt.Errorf("%s must not be set when %s is %q, bandwidth is decided by %s",
				AnnotationEIPBandwidth, AnnotationEIPPayMode, strings.ToLower(EIPPayModeShareBandwidth), cfg.ShareBandwidthId)
		}
		bandwidth = 0

	case EIPPayModeTraffic:
		if bandwidth <= 0 {
			return "", "", 0, fmt.Errorf("%s must be greater than 0 in traffic billing mode", AnnotationEIPBandwidth)
		}
		if bandwidth > EIPMaxBandwidthByTraffic {
			return "", "", 0, fmt.Errorf("%s %d exceeds the maximum %d Mbps of traffic billing",
				AnnotationEIPBandwidth, bandwidth, EIPMaxBandwidthByTraffic)
		}
		// 按流量计费只支持后付费。
		chargeType = "Dynamic"

	case EIPPayModeBandwidth:
		if bandwidth <= 0 {
			return "", "", 0, fmt.Errorf("%s must be greater than 0 in bandwidth billing mode", AnnotationEIPBandwidth)
		}
		if bandwidth > EIPMaxBandwidthByBandwidth {
			return "", "", 0, fmt.Errorf("%s %d exceeds the maximum %d Mbps of bandwidth billing",
				AnnotationEIPBandwidth, bandwidth, EIPMaxBandwidthByBandwidth)
		}
	}

	return payMode, chargeType, bandwidth, nil
}

func (s *ipamServer) setPodAnnotation(pod *v1.Pod, pairs map[string]string) error {
	err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
		patch := map[string]any{
			"metadata": map[string]any{
				"annotations": pairs,
			},
		}

		patchBytes, localErr := json.Marshal(patch)
		if localErr != nil {
			return fmt.Errorf("failed to marshal patch: %v", localErr)
		}

		_, localErr = s.kubeClient.CoreV1().Pods(pod.Namespace).Patch(
			context.Background(),
			pod.Name,
			types.MergePatchType,
			patchBytes,
			metav1.PatchOptions{})
		return localErr
	})
	if err != nil {
		ulog.Errorf("Set annotation pair %v for pod %s/%s error: %v", pairs, pod.Name, pod.Namespace, err)
	}

	return err
}

func (s *ipamServer) getLocalPods() (*v1.PodList, error) {
	options := metav1.ListOptions{
		FieldSelector:   fields.OneTermEqualSelector("spec.nodeName", os.Getenv("KUBE_NODE_NAME")).String(),
		ResourceVersion: "0",
	}
	list, err := s.kubeClient.CoreV1().Pods(v1.NamespaceAll).List(context.TODO(), options)
	if err != nil {
		return nil, fmt.Errorf("failed to list pods on %s from apiserver", s.nodeName)
	}
	return list, nil
}

func (s *ipamServer) getKubeNodeLabel(nodeName, key string) (string, error) {
	node, err := s.getKubeNode(nodeName)
	if err != nil {
		ulog.Errorf("Get kube node %v error: %v", nodeName, err)
		return "", err
	}

	if val, found := node.Labels[key]; found {
		ulog.Infof("Get key %v from node labels for node %v, value: %v", key, nodeName, val)
		return val, nil
	}

	ulog.Warnf("Label %v for node %s not found", key, nodeName)
	return "", fmt.Errorf("cannot find label %v for node %s", key, nodeName)
}

func (s *ipamServer) getKubeNode(nodeName string) (*v1.Node, error) {
	node, err := s.kubeClient.CoreV1().Nodes().Get(context.TODO(), nodeName, metav1.GetOptions{})
	if err != nil {
		return nil, err
	}
	return node, nil
}

func (s *ipamServer) getPod(podName, podNS string) (*v1.Pod, error) {
	pod, err := s.kubeClient.CoreV1().Pods(podNS).Get(context.TODO(), podName, metav1.GetOptions{})
	if err != nil {
		ulog.Errorf("Get pod %s/%s error: %v", podName, podNS, err)
		return nil, err
	}
	return pod, nil
}

// podPodNetworkingName 返回该 Pod 实际生效的 PodNetworking 名称，
// 未通过注解指定时回退到默认名称。返回空字符串表示 Pod 关闭了 PodNetworking。
// 判定与 CNI 侧 getPodNetworkingConfig 保持一致。
func podPodNetworkingName(pod *v1.Pod) string {
	if pod.Annotations[AnnotationPodNetworkingDisable] == "true" {
		return ""
	}
	if name := strings.TrimSpace(pod.Annotations[AnnotationPodNetworkingName]); name != "" {
		return name
	}
	return DefaultPodNetworkingName
}

// podUsesPodNetworking 判断该 Pod 的网络是否由 PodNetworking 接管。
func (s *ipamServer) podUsesPodNetworking(pod *v1.Pod) bool {
	if !s.supportUNI {
		return false
	}
	name := podPodNetworkingName(pod)
	if name == "" {
		return false
	}
	if s.crdClient == nil {
		return false
	}

	_, err := s.crdClient.VpcV1beta1().PodNetworkings().Get(context.TODO(), name, metav1.GetOptions{})
	if err == nil {
		return true
	}
	if k8serr.IsNotFound(err) && name == DefaultPodNetworkingName {
		return false
	}
	// 无法确认时保持原有行为，仍按独占 UNI 处理。
	ulog.Warnf("Cannot confirm whether pod %s/%s uses podnetworking %q: %v", pod.Namespace, pod.Name, name, err)
	return false
}

// PodNeedDedicatedUNI 判断该 Pod 是否应被分配一块独占 UNI，而不是在节点的主网卡上分配辅助 IP。
func PodNeedDedicatedUNI(pod *v1.Pod) (bool, *EIPCfg) {
	// 注解解析与告警都在 pkg/unicfg 中完成，这里只做别名导出。
	return unicfg.ParsePodConfig(pod)
}

// 参数calicoPolicyFlag设置为true则在申请到ip以后更新到annotation
func (s *ipamServer) setAnnotationForCalicoPolicy(pod *v1.Pod, network *rpc.PodNetwork) error {
	if !CalicoPolicyFlag {
		return nil
	}
	anno := pod.Annotations
	if anno == nil {
		anno = make(map[string]string)
	}
	anno[AnnotationCalicoPolicyPodIP] = network.VPCIP
	err := s.setPodAnnotation(pod, anno)
	if err != nil {
		return err
	}
	return nil
}

func (s *ipamServer) podEnableStaticIP(podName, podNS string) (bool, *v1.Pod, error) {
	enabled, pod, err := IsPodEnableStaticIP(s.kubeClient, podName, podNS)
	if err != nil || !enabled {
		return enabled, pod, err
	}
	// Check the served API with existing list permissions, before taking an IP.
	// An unavailable static IP API must not silently enable dynamic allocation.
	_, err = s.crdClient.VipcontrollerV1beta1().VpcIpClaims(podNS).List(context.TODO(), metav1.ListOptions{
		FieldSelector: fields.OneTermEqualSelector("metadata.name", podName).String(),
		Limit:         1,
	})
	return true, pod, errors.Wrap(err, "ipamd.ipamServer.podEnableStaticIP static IP requires an available VpcIPClaim API")
}

func IsPodEnableStaticIP(client *kubernetes.Clientset, podName, podNS string) (bool, *v1.Pod, error) {
	statefulset := false
	pod, err := client.CoreV1().Pods(podNS).Get(context.Background(), podName, metav1.GetOptions{})
	if err != nil {
		ulog.Errorf("Get %s/%s pod error: %v", podNS, podName, err)
		return false, nil, err
	}

	for _, of := range pod.OwnerReferences {
		if of.Kind == "StatefulSet" {
			statefulset = true
			break
		}
	}

	if !statefulset {
		return false, pod, nil
	}

	if val, found := pod.Annotations[STS_ENABLE_STATIC_IP]; found {
		if strings.ToLower(val) == "true" {
			return true, pod, nil
		}
	}

	return false, pod, nil
}
