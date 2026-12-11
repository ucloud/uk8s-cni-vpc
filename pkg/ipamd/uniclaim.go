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
	"errors"

	v1 "k8s.io/api/core/v1"
	k8serr "k8s.io/apimachinery/pkg/api/errors"
	k8smeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/util/retry"

	"github.com/ucloud/ucloud-sdk-go/services/vpc"

	v1beta1 "github.com/ucloud/uk8s-cni-vpc/kubernetes/apis/vipcontroller/v1beta1"
	crdclientset "github.com/ucloud/uk8s-cni-vpc/kubernetes/generated/clientset/versioned"
	"github.com/ucloud/uk8s-cni-vpc/pkg/ulog"
	"github.com/ucloud/uk8s-cni-vpc/rpc"
)

// errUniClaimBusy 表示同名 UniClaim 仍被另一个 Pod 实例占用，调用方应返回可重试错误，
// 绝不能为此 Pod 重新分配一块新的 UNI。
var errUniClaimBusy = errors.New("uniclaim is currently used by another pod instance")

// ProbeUniClaimAPI 探测集群中是否已安装 UniClaim CRD。旧集群没有该 CRD，ipamd
// 需要保持原有的独占 UNI 行为（Pod 删除即释放）。
func ProbeUniClaimAPI(ctx context.Context, c crdclientset.Interface) bool {
	if c == nil {
		return false
	}
	_, err := c.VipcontrollerV1beta1().UniClaims(v1.NamespaceAll).List(ctx, metav1.ListOptions{Limit: 1})
	if err == nil {
		return true
	}
	if k8serr.IsNotFound(err) || k8serr.IsMethodNotSupported(err) || k8smeta.IsNoMatchError(err) || k8serr.IsForbidden(err) {
		ulog.Warnf("UniClaim API is unavailable, dedicated UNIs will not be preserved across pod recreation: %v", err)
		return false
	}
	ulog.Warnf("Probe UniClaim API failed, dedicated UNIs will not be preserved: %v", err)
	return false
}

// getUniClaim 读取指定命名空间下的 UniClaim。
func (s *ipamServer) getUniClaim(ns, name string) (*v1beta1.UniClaim, error) {
	return s.crdClient.VipcontrollerV1beta1().UniClaims(ns).Get(context.TODO(), name, metav1.GetOptions{})
}

// uniClaimForPod 返回该 Pod 对应的 UniClaim。以下情况返回 (nil, nil)，表示不启用
// claim 托管，调用方按原有行为处理：
//   - 集群未安装 UniClaim CRD；
//   - 用户在 Pod 上通过注解自行指定了 uni-id（该 UNI 由用户管理）。
//
// claim 以 Pod 名为 key，因此既适用于 StatefulSet（名字稳定），也适用于
// Deployment / 裸 Pod：只要 Pod 对象本身还在（例如节点重启后由 kubelet 重新拉起），
// 同名 Pod 就能拿回原来的 UNI/EIP。Pod 真正消失后由 vpc-controller 回收。
//
// 注意：ipamd 在分配成功后会把自己的 uni-id 写回 Pod 注解，因此不能仅凭
// cfg.UNIId 是否为空判断「用户指定」。结合 claim 是否存在、以及 uni-claim 注解
// 来区分：存在 claim 时，该 uni-id 只可能是 ipamd 自己写入的。
func (s *ipamServer) uniClaimForPod(pod *v1.Pod, cfg *EIPCfg) (*v1beta1.UniClaim, error) {
	if !s.uniClaimSupported.Load() {
		return nil, nil
	}
	ownerSts := getOwnerStatefulSetName(pod)

	claim, err := s.getUniClaim(pod.Namespace, pod.Name)
	if err == nil {
		// claim 记录的 StatefulSet 与当前 Pod 的归属不一致时，说明同名 Pod 被别的
		// StatefulSet 接管了，不能把别人正在用的资源分给它。claim 未记录 StatefulSet
		// 时（非 StatefulSet 的 Pod）不做限制。
		claimSts := claim.Spec.OwnerStatefulSet
		if claimSts == "" {
			claimSts = claim.Labels[v1beta1.UniClaimLabelOwnerStatefulSet]
		}
		if claimSts != "" && claimSts != ownerSts {
			ulog.Warnf("UniClaim %s/%s belongs to statefulset %q, but pod is owned by %q, ignore it",
				claim.Namespace, claim.Name, claimSts, ownerSts)
			return nil, nil
		}
		return claim, nil
	}
	if !k8serr.IsNotFound(err) {
		return nil, err
	}

	// 尚未创建 claim。此时若 Pod 上已有 uni-id 或 uni-claim 注解，说明要么用户
	// 自备了 UNI，要么此前已有过一次不经过 claim 的分配，都不再新建 claim。
	if cfg != nil && cfg.UNIId != "" {
		return nil, nil
	}
	if pod.Annotations[AnnotationUNIClaim] != "" {
		return nil, nil
	}

	return s.createUniClaim(pod, ownerSts)
}

// createUniClaim 按 Pod 名创建 UniClaim。StatefulSet 的 Pod 会额外带上
// owner-statefulset 标签与 spec 字段，供 vpc-controller 在缩容/删除时批量回收；
// 其他 Pod（如 Deployment、裸 Pod）只靠 Pod 名关联。
func (s *ipamServer) createUniClaim(pod *v1.Pod, ownerSts string) (*v1beta1.UniClaim, error) {
	labels := map[string]string{}
	if ownerSts != "" {
		labels[v1beta1.UniClaimLabelOwnerStatefulSet] = ownerSts
	}
	claim := &v1beta1.UniClaim{
		ObjectMeta: metav1.ObjectMeta{
			Name:       pod.Name,
			Namespace:  pod.Namespace,
			Labels:     labels,
			Finalizers: []string{v1beta1.UniClaimFinalizer},
		},
		Spec: v1beta1.UniClaimSpec{
			OwnerStatefulSet: ownerSts,
		},
	}
	created, err := s.crdClient.VipcontrollerV1beta1().UniClaims(pod.Namespace).Create(context.TODO(), claim, metav1.CreateOptions{})
	if err == nil {
		ulog.Infof("Create UniClaim %s/%s for pod (ownerStatefulSet=%q)", claim.Namespace, claim.Name, ownerSts)
		return created, nil
	}
	if k8serr.IsAlreadyExists(err) {
		return s.getUniClaim(pod.Namespace, pod.Name)
	}
	if k8serr.IsNotFound(err) || k8serr.IsMethodNotSupported(err) || k8smeta.IsNoMatchError(err) || k8serr.IsForbidden(err) {
		// CRD 或 RBAC 缺失，降级为不托管。
		ulog.Warnf("Cannot create UniClaim %s/%s, disable UNI preservation for this pod: %v", claim.Namespace, claim.Name, err)
		s.uniClaimSupported.Store(false)
		return nil, nil
	}
	return nil, err
}

// tryAcquireUniClaim 以乐观并发的方式把 claim 的租约交给当前 Pod。
// 如果同名 claim 仍被另一个仍在运行的 Pod 实例占用，返回 errUniClaimBusy。
func (s *ipamServer) tryAcquireUniClaim(claim *v1beta1.UniClaim, pod *v1.Pod) (*v1beta1.UniClaim, error) {
	var result *v1beta1.UniClaim
	err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
		latest, err := s.getUniClaim(claim.Namespace, claim.Name)
		if err != nil {
			return err
		}
		if latest.Status.AttachedPodUID != "" && latest.Status.AttachedPodUID != string(pod.UID) {
			busy, err := s.uniClaimOwnerAlive(latest)
			if err != nil {
				return err
			}
			if busy {
				return errUniClaimBusy
			}
		}
		now := metav1.Now()
		latest.Status.AttachedPodUID = string(pod.UID)
		latest.Status.Phase = v1beta1.UniClaimPhasePending
		latest.Status.NodeName = pod.Spec.NodeName
		latest.Status.UhostId = s.hostId
		latest.Status.AttachedAt = &now
		updated, err := s.crdClient.VipcontrollerV1beta1().UniClaims(latest.Namespace).UpdateStatus(context.TODO(), latest, metav1.UpdateOptions{})
		if err != nil {
			return err
		}
		result = updated
		return nil
	})
	return result, err
}

// uniClaimOwnerAlive 判断 claim 租约指向的 Pod 是否仍在运行。
// 只有 Pod 对象存在、UID 匹配且尚未终止，才算占用中。
func (s *ipamServer) uniClaimOwnerAlive(claim *v1beta1.UniClaim) (bool, error) {
	if claim.Status.AttachedPodUID == "" {
		return false, nil
	}
	pod, err := s.getPod(claim.Name, claim.Namespace)
	if err != nil {
		if k8serr.IsNotFound(err) {
			return false, nil
		}
		return false, err
	}
	return string(pod.UID) == claim.Status.AttachedPodUID && pod.DeletionTimestamp == nil && pod.Status.Phase == v1.PodRunning, nil
}

// markUniClaimAttached 在 UNI 成功移入 Pod 网络命名空间后，把 VPC 资源的身份
// 与租约写入 claim status。
func (s *ipamServer) markUniClaimAttached(claim *v1beta1.UniClaim, pod *v1.Pod, uni *vpc.NetworkInterface, eipID string, owned bool) error {
	if claim == nil || uni == nil || uni.InterfaceId == "" {
		return nil
	}

	// 确保 finalizer 存在。不用先 Update 再 UpdateStatus，因为对象刚创建时
	// finalizer 已在 createUniClaim 中写入；这里只在缺失时补一次，避免多一次写。
	if !containsString(claim.Finalizers, v1beta1.UniClaimFinalizer) {
		err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
			latest, err := s.getUniClaim(claim.Namespace, claim.Name)
			if err != nil {
				return err
			}
			if containsString(latest.Finalizers, v1beta1.UniClaimFinalizer) {
				return nil
			}
			latest.Finalizers = append(latest.Finalizers, v1beta1.UniClaimFinalizer)
			_, err = s.crdClient.VipcontrollerV1beta1().UniClaims(latest.Namespace).Update(context.TODO(), latest, metav1.UpdateOptions{})
			return err
		})
		if err != nil {
			return err
		}
	}

	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		latest, err := s.getUniClaim(claim.Namespace, claim.Name)
		if err != nil {
			return err
		}
		now := metav1.Now()
		latest.Status.InterfaceId = uni.InterfaceId
		latest.Status.Mac = uni.MacAddress
		if len(uni.PrivateIpSet) > 0 {
			latest.Status.PrivateIp = uni.PrivateIpSet[0]
		}
		latest.Status.SubnetId = uni.SubnetId
		latest.Status.VpcId = uni.VPCId
		latest.Status.Gateway = uni.Gateway
		latest.Status.Mask = uni.Netmask
		latest.Status.EIPID = eipID
		latest.Status.NodeName = pod.Spec.NodeName
		latest.Status.UhostId = s.hostId
		latest.Status.AttachedPodUID = string(pod.UID)
		latest.Status.Phase = v1beta1.UniClaimPhaseAttached
		latest.Status.AttachedAt = &now
		latest.Status.LastError = ""
		latest.Status.Owned = owned
		if eipID != "" {
			if eip, dErr := s.uapiDescribeEIP(eipID); dErr == nil && len(eip.EIPAddr) > 0 {
				latest.Status.EIPAddr = eip.EIPAddr[0].IP
			}
		} else {
			latest.Status.EIPAddr = ""
		}
		_, err = s.crdClient.VipcontrollerV1beta1().UniClaims(latest.Namespace).UpdateStatus(context.TODO(), latest, metav1.UpdateOptions{})
		return err
	})
}

// markUniClaimDetached 在 Pod 删除时保留 UNI/EIP，仅把 claim 标记为已释放。
// 返回 backed 表示该 UNI 由 claim 托管，调用方不应再走 releaseUNI。
func (s *ipamServer) markUniClaimDetached(pn *rpc.PodNetwork) (bool, error) {
	if !s.uniClaimSupported.Load() || pn == nil || pn.InterfaceID == "" {
		return false, nil
	}
	claim, err := s.getUniClaim(pn.PodNS, pn.PodName)
	if err != nil {
		if k8serr.IsNotFound(err) {
			return false, nil
		}
		return false, err
	}
	if claim.Status.InterfaceId != pn.InterfaceID {
		return false, nil
	}

	return true, retry.RetryOnConflict(retry.DefaultRetry, func() error {
		latest, err := s.getUniClaim(pn.PodNS, pn.PodName)
		if err != nil {
			return err
		}
		// 只有当租约仍属于本 Pod 实例时才清空，避免旧 Pod 的 DEL 破坏新 Pod 的接管。
		// 标签不参与回收判定，这里只更新 status。
		if latest.Status.AttachedPodUID != pn.PodUID {
			return nil
		}
		now := metav1.Now()
		latest.Status.AttachedPodUID = ""
		latest.Status.Phase = v1beta1.UniClaimPhaseDetached
		latest.Status.DetachedAt = &now
		_, err = s.crdClient.VipcontrollerV1beta1().UniClaims(latest.Namespace).UpdateStatus(context.TODO(), latest, metav1.UpdateOptions{})
		return err
	})
}

// uniClaimBacksInterface 判断指定 Pod 名下的 UniClaim 是否仍持有这块 UNI。
func (s *ipamServer) uniClaimBacksInterface(ns, podName, interfaceID string) (bool, error) {
	if !s.uniClaimSupported.Load() || interfaceID == "" {
		return false, nil
	}
	claim, err := s.getUniClaim(ns, podName)
	if err != nil {
		if k8serr.IsNotFound(err) {
			return false, nil
		}
		return false, err
	}
	return claim.Status.InterfaceId == interfaceID, nil
}

// markUniClaimError 记录 claim 处理过程中的错误，便于排查。失败不影响主流程。
func (s *ipamServer) markUniClaimError(claim *v1beta1.UniClaim, cause error) {
	if claim == nil || cause == nil {
		return
	}
	_ = retry.RetryOnConflict(retry.DefaultRetry, func() error {
		latest, err := s.getUniClaim(claim.Namespace, claim.Name)
		if err != nil {
			return err
		}
		latest.Status.LastError = cause.Error()
		_, err = s.crdClient.VipcontrollerV1beta1().UniClaims(latest.Namespace).UpdateStatus(context.TODO(), latest, metav1.UpdateOptions{})
		return err
	})
}

func containsString(items []string, target string) bool {
	for _, item := range items {
		if item == target {
			return true
		}
	}
	return false
}
