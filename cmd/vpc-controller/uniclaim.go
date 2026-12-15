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
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	v1 "k8s.io/api/core/v1"
	k8serr "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	"k8s.io/apimachinery/pkg/util/wait"
	clientset "k8s.io/client-go/kubernetes"
	appslisters "k8s.io/client-go/listers/apps/v1"
	"k8s.io/client-go/tools/cache"
	"k8s.io/client-go/util/retry"
	"k8s.io/client-go/util/workqueue"

	v1beta1 "github.com/ucloud/uk8s-cni-vpc/kubernetes/apis/vipcontroller/v1beta1"
	crdclientset "github.com/ucloud/uk8s-cni-vpc/kubernetes/generated/clientset/versioned"
	crdinformers "github.com/ucloud/uk8s-cni-vpc/kubernetes/generated/informers/externalversions/vipcontroller/v1beta1"
	"github.com/ucloud/uk8s-cni-vpc/pkg/ulog"
	"github.com/ucloud/uk8s-cni-vpc/pkg/unicfg"
	"github.com/ucloud/uk8s-cni-vpc/pkg/vpcres"
)

const (
	// pendingLeaseTimeout 是 ipamd 接管 UNI 的最长时间。超过该时间仍处于 Pending，
	// 说明接管过程已中断，controller 可以清理租约。
	pendingLeaseTimeout = 10 * time.Minute

	uniClaimResyncPeriod = 10 * time.Minute

	// orphanClaimGracePeriod 是“同名 Pod 已消失”到“回收 VPC 资源”之间的等待时间。
	// 覆盖 Pod 被删除重建、节点重启（kubelet 重新上报 Pod）等瞬时状态，
	// 避免在这段窗口内误删正在等待复用的 UNI/EIP。
	orphanClaimGracePeriod = 1 * time.Minute
)

// UniClaimController 负责 UniClaim 的生命周期：保证滚动更新期间 UNI/EIP 不被回收，
// 并在 StatefulSet 缩容/删除时释放对应的 VPC 资源。
type UniClaimController struct {
	client      clientset.Interface
	vipClient   crdclientset.Interface
	claimSynced cache.InformerSynced
	stsLister   appslisters.StatefulSetLister
	queue       workqueue.RateLimitingInterface
	vpc         *vpcres.Client
}

// NewUniClaimController 创建一个 UniClaim controller。
func NewUniClaimController(
	claimInformer crdinformers.UniClaimInformer,
	stsLister appslisters.StatefulSetLister,
	vipClient crdclientset.Interface,
	kubeClient clientset.Interface,
	vpc *vpcres.Client,
) *UniClaimController {
	c := &UniClaimController{
		client:    kubeClient,
		vipClient: vipClient,
		stsLister: stsLister,
		queue:     workqueue.NewNamedRateLimitingQueue(workqueue.DefaultControllerRateLimiter(), "uniclaims"),
		vpc:       vpc,
	}

	claimInformer.Informer().AddEventHandler(cache.ResourceEventHandlerFuncs{
		AddFunc: func(obj interface{}) {
			if key, err := cache.MetaNamespaceKeyFunc(obj); err == nil {
				c.queue.Add(key)
			}
		},
		UpdateFunc: func(_, obj interface{}) {
			if key, err := cache.MetaNamespaceKeyFunc(obj); err == nil {
				c.queue.Add(key)
			}
		},
		DeleteFunc: func(obj interface{}) {
			if key, err := cache.DeletionHandlingMetaNamespaceKeyFunc(obj); err == nil {
				c.queue.Add(key)
			}
		},
	})

	c.claimSynced = claimInformer.Informer().HasSynced
	return c
}

// Run 启动 controller 的 worker。
func (c *UniClaimController) Run(workers int, stopCh <-chan struct{}) {
	defer utilruntime.HandleCrash()
	defer c.queue.ShutDown()

	ulog.Infof("Starting uniclaim controller")
	defer ulog.Infof("Shutting down uniclaim controller")

	if !cache.WaitForNamedCacheSync("uniclaims", stopCh, c.claimSynced) {
		ulog.Errorf("Cannot finish WaitForNamedCacheSync for uniclaims")
		return
	}

	for i := 0; i < workers; i++ {
		go wait.Until(c.worker, 200*time.Millisecond, stopCh)
	}
	<-stopCh
}

func (c *UniClaimController) worker() {
	for c.processNext() {
	}
}

func (c *UniClaimController) processNext() bool {
	item, quit := c.queue.Get()
	if quit {
		return false
	}
	defer c.queue.Done(item)

	key := item.(string)
	if err := c.reconcileClaim(key); err != nil {
		ulog.Errorf("Reconcile uniclaim %q error: %v", key, err)
		c.queue.AddRateLimited(item)
		return true
	}
	c.queue.Forget(item)
	return true
}

// reconcileClaim 是单个 UniClaim 的对账入口。
func (c *UniClaimController) reconcileClaim(key string) error {
	ns, name, err := cache.SplitMetaNamespaceKey(key)
	if err != nil {
		return nil
	}
	claim, err := c.vipClient.VipcontrollerV1beta1().UniClaims(ns).Get(context.TODO(), name, metav1.GetOptions{})
	if k8serr.IsNotFound(err) {
		return nil
	}
	if err != nil {
		return err
	}

	if claim.DeletionTimestamp.IsZero() {
		return c.reconcileLiveClaim(claim)
	}
	return c.releaseClaim(claim)
}

// reconcileLiveClaim 维护仍然存活的 claim：修正漂移的状态，但不释放任何 VPC 资源。
func (c *UniClaimController) reconcileLiveClaim(claim *v1beta1.UniClaim) error {
	pod, podErr := c.client.CoreV1().Pods(claim.Namespace).Get(context.TODO(), claim.Name, metav1.GetOptions{})
	podMissing := k8serr.IsNotFound(podErr)
	if podErr != nil && !podMissing {
		return podErr
	}
	// 只有确认没有任何同名 Pod（或 Pod 已结束但 UID 尚未更新到 claim）时，才清理
	// 残留租约。正在被新 Pod 接管的 claim 由 ipamd 自行更新。
	podAbsent := podMissing || isPodTerminal(pod)
	if podAbsent && !podMissing {
		if err := deleteFailedPod(c.client, pod); err != nil {
			// 删除失败不影响 claim 的回收，下一轮 resync 会重试。
			ulog.Warnf("Delete failed pod %s/%s error: %v", pod.Namespace, pod.Name, err)
		}
	}

	// 没有存活的 Pod 时，以所属 StatefulSet 的期望状态决定是否继续保留 claim：
	//   - StatefulSet 已删除；
	//   - ordinal 已超出期望副本数（缩容）；
	//   - 模板不再请求独占 UNI。
	// 这样即使 STS 更新事件丢失、或缩容时 Pod 仍处于 Pending，resync 也能自愈。
	if podAbsent {
		stsName := claim.Spec.OwnerStatefulSet
		if stsName == "" {
			stsName = claim.Labels[v1beta1.UniClaimLabelOwnerStatefulSet]
		}
		if stsName == "" {
			// 非 StatefulSet 的 Pod（如 Deployment、裸 Pod）：Pod 名在重建后通常会变化，
			// 无法按名字复用。但节点重启期间 Pod 对象仍然存在，因此这里只在确认
			// 同名 Pod 已真正消失、且超过宽限期后才回收，避免把等待复用的资源提前删掉。
			return c.releaseOrphanClaim(claim)
		}
		sts, sErr := c.stsLister.StatefulSets(claim.Namespace).Get(stsName)
		if k8serr.IsNotFound(sErr) {
			ulog.Infof("Owner statefulset %s/%s is gone, release uniclaim %s/%s",
				claim.Namespace, stsName, claim.Namespace, claim.Name)
			return c.deleteClaim(claim)
		}
		if sErr != nil {
			return sErr
		}
		replicas := 1
		if sts.Spec.Replicas != nil {
			replicas = int(*sts.Spec.Replicas)
		}
		if idx, ok := uniClaimOrdinal(claim.Name); !ok || idx >= replicas {
			ulog.Infof("Uniclaim %s/%s is beyond replicas %d, release it", claim.Namespace, claim.Name, replicas)
			return c.deleteClaim(claim)
		}
		if !unicfg.PodTemplateRequestsUNI(&sts.Spec.Template) {
			ulog.Infof("Statefulset %s/%s no longer requests a dedicated UNI, release uniclaim %s/%s",
				claim.Namespace, stsName, claim.Namespace, claim.Name)
			return c.deleteClaim(claim)
		}
	}

	if claim.Status.InterfaceId == "" {
		return nil
	}

	uni, err := c.vpc.DescribeUNI(claim.Status.InterfaceId)
	if errors.Is(err, vpcres.ErrResourceNotFound) {
		// UNI 已在 VPC 侧被删除，清空身份信息，让下一次 ADD 重新分配。
		ulog.Warnf("UNI %s recorded by uniclaim %s/%s no longer exists, clear it for reallocation",
			claim.Status.InterfaceId, claim.Namespace, claim.Name)
		return c.patchStatus(claim, func(s *v1beta1.UniClaimStatus) {
			s.InterfaceId, s.Mac, s.PrivateIp, s.SubnetId, s.VpcId = "", "", "", "", ""
			s.Gateway, s.Mask = "", ""
			s.EIPID, s.EIPAddr, s.Owned = "", "", false
			s.AttachedPodUID, s.Phase = "", ""
			s.LastError = "UNI no longer exists in VPC, cleared for reallocation"
		})
	}
	if err != nil {
		return err
	}

	switch claim.Status.Phase {
	case v1beta1.UniClaimPhasePending:
		if claim.Status.AttachedAt != nil && time.Since(claim.Status.AttachedAt.Time) > pendingLeaseTimeout && podAbsent {
			return c.patchStatus(claim, func(s *v1beta1.UniClaimStatus) {
				s.Phase = v1beta1.UniClaimPhaseDetached
				s.AttachedPodUID = ""
				now := metav1.Now()
				s.DetachedAt = &now
			})
		}
	case v1beta1.UniClaimPhaseAttached:
		if podAbsent {
			return c.patchStatus(claim, func(s *v1beta1.UniClaimStatus) {
				s.Phase = v1beta1.UniClaimPhaseDetached
				s.AttachedPodUID = ""
				now := metav1.Now()
				s.DetachedAt = &now
			})
		}
	}

	// status 中的位置信息与实际挂载情况不一致时，以 DescribeUNI 的结果为准。
	if uni.AttachInstanceId != "" && claim.Status.UhostId != "" && uni.AttachInstanceId != claim.Status.UhostId {
		return c.patchStatus(claim, func(s *v1beta1.UniClaimStatus) {
			s.UhostId = uni.AttachInstanceId
		})
	}
	return nil
}

// deleteFailedPod 删除已经进入 Failed 的 Pod 对象，让它的 owner 重新创建。
func deleteFailedPod(client clientset.Interface, pod *v1.Pod) error {
	if pod == nil || pod.DeletionTimestamp != nil || pod.Status.Phase != v1.PodFailed {
		return nil
	}
	if metav1.GetControllerOf(pod) == nil {
		ulog.Infof("Pod %s/%s is failed but has no controller owner, keep it for debugging",
			pod.Namespace, pod.Name)
		return nil
	}
	ulog.Infof("Delete failed pod %s/%s (reason %q, message %q) so that its owner can recreate it",
		pod.Namespace, pod.Name, pod.Status.Reason, pod.Status.Message)
	uid := pod.UID
	err := client.CoreV1().Pods(pod.Namespace).Delete(context.TODO(), pod.Name, metav1.DeleteOptions{
		Preconditions: &metav1.Preconditions{UID: &uid},
	})
	if k8serr.IsNotFound(err) || k8serr.IsConflict(err) {
		return nil
	}
	return err
}

// releaseOrphanClaim 处理非 StatefulSet Pod 对应的 claim：先标记为 Detached，
// 超过宽限期仍没有同名 Pod 接管时才发起删除。这样节点重启等场景下，
// Pod 对象短暂缺失也不会导致 UNI/EIP 被提前回收。
func (c *UniClaimController) releaseOrphanClaim(claim *v1beta1.UniClaim) error {
	if claim.Status.Phase != v1beta1.UniClaimPhaseDetached {
		ulog.Infof("Uniclaim %s/%s has no live pod, mark it detached", claim.Namespace, claim.Name)
		return c.patchStatus(claim, func(s *v1beta1.UniClaimStatus) {
			s.Phase = v1beta1.UniClaimPhaseDetached
			s.AttachedPodUID = ""
			now := metav1.Now()
			s.DetachedAt = &now
		})
	}

	if claim.Status.DetachedAt == nil {
		// 缺失时间戳时补写一次，让宽限期从现在开始计算。
		return c.patchStatus(claim, func(s *v1beta1.UniClaimStatus) {
			now := metav1.Now()
			s.DetachedAt = &now
		})
	}
	if time.Since(claim.Status.DetachedAt.Time) < orphanClaimGracePeriod {
		ulog.Infof("Uniclaim %s/%s has no live pod, waiting for it to be recreated (%s grace period)",
			claim.Namespace, claim.Name, orphanClaimGracePeriod)
		// requeue 到宽限期结束，避免依赖 10 分钟的 resync 才回收。
		remaining := orphanClaimGracePeriod - time.Since(claim.Status.DetachedAt.Time)
		c.queue.AddAfter(claim.Namespace+"/"+claim.Name, remaining)
		return nil
	}

	ulog.Infof("Uniclaim %s/%s has no live pod after %s, release it",
		claim.Namespace, claim.Name, orphanClaimGracePeriod)
	return c.deleteClaim(claim)
}

// releaseClaim 在 claim 正在删除时释放其占用的 VPC 资源，最后移除 finalizer。
func (c *UniClaimController) releaseClaim(claim *v1beta1.UniClaim) error {
	// 安全阀：只要还有同名 Pod 在运行，就绝不释放它正在使用的 UNI。
	pod, err := c.client.CoreV1().Pods(claim.Namespace).Get(context.TODO(), claim.Name, metav1.GetOptions{})
	switch {
	case err == nil && !isPodTerminal(pod):
		return fmt.Errorf("pod %s/%s is still running, cannot release UNI %s",
			claim.Namespace, claim.Name, claim.Status.InterfaceId)
	case err != nil && !k8serr.IsNotFound(err):
		return err
	}

	// ipamd 可能正在接管这块 UNI，等待 Pending 租约过期后再释放。
	if claim.Status.Phase == v1beta1.UniClaimPhasePending && claim.Status.AttachedAt != nil &&
		time.Since(claim.Status.AttachedAt.Time) < pendingLeaseTimeout {
		return fmt.Errorf("uniclaim %s/%s is pending attachment", claim.Namespace, claim.Name)
	}

	if claim.Status.InterfaceId == "" {
		return c.removeUniClaimFinalizer(claim)
	}

	uni, err := c.vpc.DescribeUNI(claim.Status.InterfaceId)
	if errors.Is(err, vpcres.ErrResourceNotFound) {
		return c.removeUniClaimFinalizer(claim)
	}
	if err != nil {
		return err
	}

	ownRemark := c.vpc.Remark(string(claim.UID))
	// 只删除 ipamd 创建的 UNI；用户自备的 UNI 仅解除挂载。
	uniOwnedByIpamd := claim.Status.Owned || uni.Remark == ownRemark
	for _, eipID := range uni.EIPIdSet {
		eip, dErr := c.vpc.DescribeEIP(eipID)
		if errors.Is(dErr, vpcres.ErrResourceNotFound) {
			continue
		}
		if dErr != nil {
			return dErr
		}
		unbind, release := classifyClaimEIP(eip.Remark, ownRemark, uniOwnedByIpamd)
		if !unbind {
			// 用户自备 UNI 上的 EIP 完全由用户管理，保持绑定关系。
			continue
		}
		// UNI 即将被删除，其上绑定的 EIP 必须先解绑，否则会滞留在已删除的 UNI 上。
		if err := c.vpc.UnbindEIP(eipID, uni.InterfaceId, vpcres.ResourceTypeUNI); err != nil {
			return err
		}
		if !release {
			ulog.Infof("EIP %s of uniclaim %s/%s was not created by ipamd, unbind and keep it",
				eipID, claim.Namespace, claim.Name)
			continue
		}
		if err := c.vpc.ReleaseEIP(eipID); err != nil {
			return err
		}
	}

	if uni.AttachInstanceId != "" {
		if err := c.vpc.DetachUNI(uni.AttachInstanceId, uni.InterfaceId); err != nil {
			return err
		}
	}

	if uniOwnedByIpamd {
		if err := c.vpc.DeleteUNI(uni.InterfaceId); err != nil {
			return err
		}
	}

	return c.removeUniClaimFinalizer(claim)
}

// classifyClaimEIP 决定 claim 回收时对一块绑定在 UNI 上的 EIP 该做什么。
func classifyClaimEIP(eipRemark, ownRemark string, uniOwnedByIpamd bool) (unbind, release bool) {
	if eipRemark == ownRemark {
		return true, true
	}
	// 用户自备的 EIP：只有当它所在的 UNI 会被删除时才需要解绑，
	// 否则整个资源保持着用户期望的绑定关系。
	if uniOwnedByIpamd {
		return true, false
	}
	return false, false
}

// patchStatus 在冲突重试中修改 claim 的 status。
func (c *UniClaimController) patchStatus(claim *v1beta1.UniClaim, mutate func(*v1beta1.UniClaimStatus)) error {
	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		latest, err := c.vipClient.VipcontrollerV1beta1().UniClaims(claim.Namespace).Get(context.TODO(), claim.Name, metav1.GetOptions{})
		if k8serr.IsNotFound(err) {
			return nil
		}
		if err != nil {
			return err
		}
		mutate(&latest.Status)
		_, err = c.vipClient.VipcontrollerV1beta1().UniClaims(latest.Namespace).UpdateStatus(context.TODO(), latest, metav1.UpdateOptions{})
		return err
	})
}

// deleteClaim 发起 claim 删除；真正的 VPC 资源释放由 finalizer 路径完成。
func (c *UniClaimController) deleteClaim(claim *v1beta1.UniClaim) error {
	if !claim.DeletionTimestamp.IsZero() {
		return nil
	}
	err := c.vipClient.VipcontrollerV1beta1().UniClaims(claim.Namespace).Delete(context.TODO(), claim.Name, metav1.DeleteOptions{})
	if k8serr.IsNotFound(err) {
		return nil
	}
	return err
}

func (c *UniClaimController) removeUniClaimFinalizer(claim *v1beta1.UniClaim) error {
	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		latest, err := c.vipClient.VipcontrollerV1beta1().UniClaims(claim.Namespace).Get(context.TODO(), claim.Name, metav1.GetOptions{})
		if k8serr.IsNotFound(err) {
			return nil
		}
		if err != nil {
			return err
		}
		latest.Finalizers = removeString(latest.Finalizers, v1beta1.UniClaimFinalizer)
		_, err = c.vipClient.VipcontrollerV1beta1().UniClaims(latest.Namespace).Update(context.TODO(), latest, metav1.UpdateOptions{})
		return err
	})
}

// isPodTerminal 判断 Pod 是否已经结束或正在删除。
func isPodTerminal(pod *v1.Pod) bool {
	if pod == nil {
		return true
	}
	if pod.DeletionTimestamp != nil {
		return true
	}
	switch pod.Status.Phase {
	case v1.PodSucceeded, v1.PodFailed:
		return true
	}
	return false
}

func removeString(items []string, target string) []string {
	result := make([]string, 0, len(items))
	for _, item := range items {
		if item != target {
			result = append(result, item)
		}
	}
	return result
}

// uniClaimOrdinal 解析 StatefulSet Pod 名中的序号，例如 web-0 -> 0。
func uniClaimOrdinal(name string) (int, bool) {
	idx := strings.LastIndex(name, "-")
	if idx < 0 || idx == len(name)-1 {
		return 0, false
	}
	ordinal, err := strconv.Atoi(name[idx+1:])
	if err != nil || ordinal < 0 {
		return 0, false
	}
	return ordinal, true
}

// uniClaimAPIAvailable 判断集群中是否安装了 UniClaim CRD。
func uniClaimAPIAvailable(ctx context.Context, c crdclientset.Interface) bool {
	_, err := c.VipcontrollerV1beta1().UniClaims(v1.NamespaceAll).List(ctx, metav1.ListOptions{Limit: 1})
	if err == nil {
		return true
	}
	ulog.Warnf("UniClaim CRD is unavailable, UNI preservation controller is disabled: %v", err)
	return false
}
