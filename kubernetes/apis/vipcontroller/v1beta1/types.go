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

package v1beta1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// +genclient
// +k8s:deepcopy-gen:interfaces=k8s.io/apimachinery/pkg/runtime.Object

// Vpcip is a specification for a Vpcip resource
type VpcIpClaim struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   VpcIpClaimSpec   `json:"spec"`
	Status VpcIpClaimStatus `json:"status"`
}

// VpcipSpec is the spec for a VpcIpClaim resource
type VpcIpClaimSpec struct {
	Ip       string `json:"ip"`
	Mask     string `json:"mask"`
	Gateway  string `json:"gateway"`
	SubnetId string `json:"subnetId"`
	VpcId    string `json:"vpcId"`
}

// VpcIpClaimStatus is the status for VpcIpClaim resource
type VpcIpClaimStatus struct {
	Attached       bool   `json:"attached"`
	Zone           string `json:"zone"`
	LastDetachTime string `json:"lastDetachtime"`
	Mac            string `json:"mac"`
	ReleaseTime    string `json:"releaseTime"`
	SandboxId      string `json:"sandboxId"`
}

// +k8s:deepcopy-gen:interfaces=k8s.io/apimachinery/pkg/runtime.Object
// VpcIpClaimList is a list of VpcIpClaim resources
type VpcIpClaimList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata"`

	Items []VpcIpClaim `json:"items"`
}

const (
	// UniClaimFinalizer 由 ipamd 在创建 UniClaim 时添加，只有 vip-controller 在
	// 释放完 UNI/EIP 之后才会移除它。
	UniClaimFinalizer = "uniclaims.vpc.uk8s.ucloud.cn"

	// UniClaimLabelOwnerStatefulSet 与 VpcIpClaim 使用相同的标签键，值为 StatefulSet 名称。
	// 仅 StatefulSet 拥有的 claim 会带上该标签，用于缩容/删除时的批量选择。
	UniClaimLabelOwnerStatefulSet = "owner-statefulset"
)

// UniClaimPhase 是 UniClaim 的当前状态。
type UniClaimPhase string

const (
	// UniClaimPhasePending 表示某个节点的 ipamd 正在接管这块 UNI。
	UniClaimPhasePending UniClaimPhase = "Pending"
	// UniClaimPhaseAttached 表示 UNI 已被移入 Pod 的网络命名空间。
	UniClaimPhaseAttached UniClaimPhase = "Attached"
	// UniClaimPhaseDetached 表示当前没有 Pod 使用该 UNI，但 UNI 仍保留在 VPC 中。
	UniClaimPhaseDetached UniClaimPhase = "Detached"
)

// UniClaim 以 Pod 名称为 key，记录归属于该 Pod 的独占 UNI以及绑定在其上的 EIP。
type UniClaim struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   UniClaimSpec   `json:"spec,omitempty"`
	Status UniClaimStatus `json:"status,omitempty"`
}

// UniClaimSpec 是 UniClaim 的期望状态。
type UniClaimSpec struct {
	// OwnerStatefulSet 是创建该 Pod 的 StatefulSet 名称，创建后不再变化。
	// 用于拒绝被同名的、非该 StatefulSet 的 Pod 复用。
	OwnerStatefulSet string `json:"ownerStatefulSet,omitempty"`
}

// UniClaimStatus 是 UniClaim 的实际状态。
type UniClaimStatus struct {
	// 以下字段记录 VPC 侧资源的身份，Pod 重建时据此复用。
	InterfaceId string `json:"interfaceId,omitempty"`
	Mac         string `json:"mac,omitempty"`
	PrivateIp   string `json:"privateIp,omitempty"`
	SubnetId    string `json:"subnetId,omitempty"`
	VpcId       string `json:"vpcId,omitempty"`
	Gateway     string `json:"gateway,omitempty"`
	Mask        string `json:"mask,omitempty"`
	EIPID       string `json:"eipId,omitempty"`
	EIPAddr     string `json:"eipAddr,omitempty"`

	// Owned 表示 UNI 由 ipamd 创建（Remark 为 clusterID + claim UID）
	Owned bool `json:"owned,omitempty"`

	// 资源当前所在的位置。
	NodeName string `json:"nodeName,omitempty"`
	UhostId  string `json:"uhostId,omitempty"`

	// AttachedPodUID 是当前占用该 UNI 的 Pod UID，用作跨节点的租约。
	AttachedPodUID string        `json:"attachedPodUID,omitempty"`
	Phase          UniClaimPhase `json:"phase,omitempty"`
	AttachedAt     *metav1.Time  `json:"attachedAt,omitempty"`
	DetachedAt     *metav1.Time  `json:"detachedAt,omitempty"`
	LastError      string        `json:"lastError,omitempty"`
}

// UniClaimList is a list of UniClaim resources
type UniClaimList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata"`

	Items []UniClaim `json:"items"`
}
