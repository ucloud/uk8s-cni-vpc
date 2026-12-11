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
	"fmt"
	"time"

	"github.com/ucloud/uk8s-cni-vpc/pkg/database"
	"github.com/ucloud/uk8s-cni-vpc/pkg/ulog"
	"github.com/ucloud/uk8s-cni-vpc/rpc"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	v1 "k8s.io/api/core/v1"
)

func (s *ipamServer) Ping(ctx context.Context, req *rpc.PingRequest) (*rpc.PingResponse, error) {
	return &rpc.PingResponse{}, nil
}

// addDedicatedUNIPodNetwork 为 Pod 分配一块独占 UNI，并在需要时绑定一个 EIP。
func (s *ipamServer) addDedicatedUNIPodNetwork(p *v1.Pod, req *rpc.AddPodNetworkRequest, cfg *EIPCfg) (*rpc.AddPodNetworkResponse, error) {
	podName := req.GetPodName()
	podNS := req.GetPodNamespace()
	netNS := req.GetNetns()
	sandboxID := req.GetSandboxID()

	if !s.supportUNI {
		return &rpc.AddPodNetworkResponse{
			Code: rpc.CNIErrorCode_CNIAllocateUNIFailure,
		}, status.Error(codes.FailedPrecondition, fmt.Sprintf(
			"pod %s/%s requests a dedicated UNI, but instance %s does not support UNI", podNS, podName, s.hostId))
	}

	// 由 UniClaim 托管的 STS Pod 会在 Pod 重建后复用同一块 UNI 与 EIP。
	// claim 是资源的权威来源：当它记录的 UNI 与本地 bolt 记录不一致时，以 claim 为准。
	claim, err := s.uniClaimForPod(p, cfg)
	if err != nil {
		ulog.Errorf("Get UniClaim for pod %s/%s error: %v", podNS, podName, err)
		return &rpc.AddPodNetworkResponse{
			Code: rpc.CNIErrorCode_CNIAllocateUNIFailure,
		}, status.Error(codes.Unavailable, err.Error())
	}
	claimInterfaceID := ""
	if claim != nil {
		// claim 记录的是 ipamd 分配过的 UNI；用户通过 uni-id 自备的 UNI 不会建 claim。
		claimInterfaceID = claim.Status.InterfaceId
		cfg.UNIId = claimInterfaceID
		if claim.Status.EIPID != "" {
			cfg.EIPId = claim.Status.EIPID
			cfg.EnableEIP = true
		}
	}

	// kubelet 可能会重试 ADD，这里复用上次已经分配好的网络，而不是每次重试都新建 UNI/EIP。
	if pn, err := s.networkDB.Get(database.PodKey(podName, podNS, sandboxID)); err == nil && pn != nil && pn.DedicatedUNI {
		stale := claim != nil && claimInterfaceID != "" && pn.InterfaceID != claimInterfaceID
		uni, dErr := s.uapiDescribeUNI(pn.InterfaceID)
		switch {
		case stale:
			ulog.Infof("Recorded UNI %s of pod %s/%s does not match UniClaim UNI %s, use the claim one",
				pn.InterfaceID, podNS, podName, claimInterfaceID)
			_ = s.networkDB.Delete(database.PodKey(podName, podNS, sandboxID))
		case dErr != nil:
			// UNI 已不存在（被之前的回滚或人工释放了），删除这条过期记录并重新分配。
			ulog.Warnf("Recorded UNI %s of pod %s/%s no longer exists, assign a new one", pn.InterfaceID, podNS, podName)
			_ = s.networkDB.Delete(database.PodKey(podName, podNS, sandboxID))
		case linkInNetNSPath(netNS, uni.MacAddress):
			// UNI 仍然存在，并且它的网卡已经在 Pod 的网络命名空间里了，直接复用。
			ulog.Infof("Pod %s/%s already has dedicated UNI %s, reuse it", podNS, podName, pn.InterfaceID)
			return &rpc.AddPodNetworkResponse{
				Code:       rpc.CNIErrorCode_CNISuccess,
				PodNetwork: pn,
			}, nil
		default:
			// UNI 仍然存在，但它的网卡已经不在 Pod 的网络命名空间里了，用同一块 UNI 重新配置一遍。
			ulog.Infof("Recorded UNI %s of pod %s/%s is not in its network namespace, set it up again",
				pn.InterfaceID, podNS, podName)
			cfg = &EIPCfg{
				UNIId:     pn.InterfaceID,
				EIPId:     pn.EIPID,
				EnableEIP: pn.EIPID != "",
			}
			if claim != nil {
				cfg.UNIId = claimInterfaceID
				if claim.Status.EIPID != "" {
					cfg.EIPId = claim.Status.EIPID
					cfg.EnableEIP = true
				}
			}
		}
	}

	uni, eipID, err := s.setupDedicatedUNIForPod(p, netNS, cfg, claim)
	if err != nil {
		ulog.Errorf("Setup dedicated UNI for pod %s/%s error: %v", podName, podNS, err)
		if claim != nil {
			s.markUniClaimError(claim, err)
		}
		code := codes.Internal
		if errors.Is(err, errUniClaimBusy) {
			// UNI 仍被另一个 Pod 实例占用，返回可重试错误，绝不能改分配一块新的 UNI。
			code = codes.Unavailable
		}
		return &rpc.AddPodNetworkResponse{
			Code: rpc.CNIErrorCode_CNIAllocateUNIFailure,
		}, status.Error(code, err.Error())
	}
	if len(uni.PrivateIpSet) == 0 {
		ulog.Errorf("UNI %s of pod %s/%s has no private ip", uni.InterfaceId, podName, podNS)
		s.rollBackUNI(cfg.RemarkIDForPod(p), uni.InterfaceId)
		return &rpc.AddPodNetworkResponse{
			Code: rpc.CNIErrorCode_CNIAllocateUNIFailure,
		}, status.Error(codes.Internal, "UNI has no private ip")
	}

	pn := &rpc.PodNetwork{
		PodName:      podName,
		PodNS:        podNS,
		PodUID:       string(p.UID),
		SandboxID:    sandboxID,
		NetNS:        netNS,
		VPCIP:        uni.PrivateIpSet[0],
		VPCID:        uni.VPCId,
		SubnetID:     uni.SubnetId,
		Gateway:      uni.Gateway,
		Mask:         uni.Netmask,
		MacAddress:   uni.MacAddress,
		DedicatedUNI: true,
		InterfaceID:  uni.InterfaceId,
		CreateTime:   time.Now().Unix(),
	}
	if len(uni.EIPIdSet) > 0 {
		pn.EIPID = uni.EIPIdSet[0]
	} else if eipID != "" {
		pn.EIPID = eipID
	}

	// 在返回之前先落库，这样即使本次 ADD 在之后失败，重试的 ADD 也能复用
	// 同一块 UNI/EIP。
	if err := s.networkDB.Put(database.PodKey(podName, podNS, sandboxID), pn); err != nil {
		ulog.Errorf("Record pod network for %s/%s error: %v", podNS, podName, err)
	}

	return &rpc.AddPodNetworkResponse{
		Code:       rpc.CNIErrorCode_CNISuccess,
		PodNetwork: pn,
	}, nil
}

func (s *ipamServer) AddPodNetwork(ctx context.Context, req *rpc.AddPodNetworkRequest) (*rpc.AddPodNetworkResponse, error) {
	podName := req.GetPodName()
	podNS := req.GetPodNamespace()
	netNS := req.GetNetns()
	sandboxID := req.GetSandboxID()
	ulog.Infof("Begin to assign IP for pod %s/%s", podNS, podName)
	p, err := s.getPod(podName, podNS)
	if err != nil {
		ulog.Errorf("Get pod %s/%s error: %v", podName, podNS, err)
		return &rpc.AddPodNetworkResponse{
			Code: rpc.CNIErrorCode_CNIK8SAPIError,
		}, status.Error(codes.Internal, err.Error())
	}

	// Pod 申请了独占 UNI（并可选地绑定一个 EIP）
	// PodNetworking独立子网 的优先级高于独占 UNI
	if need, cfg := PodNeedDedicatedUNI(p); need {
		if s.podUsesPodNetworking(p) {
			ulog.Infof("Pod %s/%s requests a dedicated UNI, but it uses podnetworking, ignore the UNI/EIP annotations", podNS, podName)
		} else {
			return s.addDedicatedUNIPodNetwork(p, req, cfg)
		}
	}

	// Send InnerAddPodNetworkRequest to ipPoolWatermarkManager by golang channel
	recv := make(chan *InnerAddPodNetworkResponse)
	chanAddPodIP <- &InnerAddPodNetworkRequest{
		Req:      req,
		Receiver: recv,
	}
	resp := <-recv
	if resp.Err != nil {
		ulog.Errorf("Allocate pod ip for %s, %s, %s error: %v",
			req.GetPodName(), req.GetPodNamespace(), req.GetSandboxID(), resp.Err)
		return &rpc.AddPodNetworkResponse{
			Code: rpc.CNIErrorCode_CNIAllocateSecondaryIPFailure,
		}, status.Error(codes.Internal, resp.Err.Error())
	}
	//获取到该信息之后同时把ip信息写入到annotation
	err = s.setAnnotationForCalicoPolicy(p, resp.PodNetwork)
	if err != nil {
		// 写入annotation失败要回收IP，不然会导致IP泄漏
		s.backupReleaseSecondaryIP(resp.PodNetwork)
		ulog.Errorf("SetAnnotationForCalicoPolicy %s, %s, %s error: %v",
			req.GetPodName(), req.GetPodNamespace(), req.GetSandboxID(), resp.Err)
		return &rpc.AddPodNetworkResponse{
			Code: rpc.CNIErrorCode_CNIAllocateSecondaryIPFailure,
		}, status.Error(codes.Internal, err.Error())
	}

	pn := resp.PodNetwork
	pn.PodName = podName
	pn.PodNS = podNS
	pn.SandboxID = sandboxID
	pn.PodUID = string(p.UID)
	pn.NetNS = netNS
	return &rpc.AddPodNetworkResponse{
		Code:       rpc.CNIErrorCode_CNISuccess,
		PodNetwork: pn,
	}, nil
}

func (s *ipamServer) DelPodNetwork(ctx context.Context, req *rpc.DelPodNetworkRequest) (*rpc.DelPodNetworkResponse, error) {
	ulog.Infof("grpc: begin to recycle ip %s", req.GetPodNetwork().GetVPCIP())
	pn := req.GetPodNetwork()
	if pn == nil {
		return &rpc.DelPodNetworkResponse{
			Code: rpc.CNIErrorCode_CNISuccess,
		}, nil
	}

	// Pod 独占一块 UNI，这里释放该 UNI（以及绑定在其上的 EIP），
	// 而不是把 IP 归还到 IP 池。
	if pn.DedicatedUNI {
		err := s.tearDownDedicatedUNIForPod(pn)
		if err != nil {
			return &rpc.DelPodNetworkResponse{
				Code: rpc.CNIErrorCode_CNIReleaseUNIFailure,
			}, status.Error(codes.InvalidArgument, fmt.Sprintf("Cannot release UNI: %v", err))
		}
		if err = s.networkDB.Delete(database.PodKey(pn.PodName, pn.PodNS, pn.SandboxID)); err != nil {
			ulog.Warnf("Delete pod network record of %s/%s error: %v", pn.PodNS, pn.PodName, err)
		}
		return &rpc.DelPodNetworkResponse{
			Code: rpc.CNIErrorCode_CNISuccess,
		}, nil
	}

	// Send InnerDelPodNetworkRequest to ipPoolWatermarkManager by golang channel
	recv := make(chan error)
	chanDelPodIP <- &InnerDelPodNetworkRequest{
		Req:      req,
		Receiver: recv,
	}
	err := <-recv
	if err == nil {
		return &rpc.DelPodNetworkResponse{
			Code: rpc.CNIErrorCode_CNISuccess,
		}, nil
	} else {
		ulog.Errorf("Release pod ip for %s/%s, %s error: %v",
			pn.PodNS, pn.PodName, pn.SandboxID, err)
		return &rpc.DelPodNetworkResponse{
			Code: rpc.CNIErrorCode_CNIReleaseSecondaryIPFailure,
		}, status.Error(codes.Internal, fmt.Sprintf("failed to delete secondary ip, %v", err))
	}
}

func (s *ipamServer) AddPodNetworkRecord(ctx context.Context, req *rpc.AddPodNetworkRecordRequest) (*rpc.AddPodNetworkRecordResponse, error) {
	pn := req.GetPodNetwork()
	err := s.networkDB.Put(database.PodKey(pn.PodName, pn.PodNS, pn.SandboxID), pn)
	if err == nil {
		return &rpc.AddPodNetworkRecordResponse{
			Code: rpc.CNIErrorCode_CNISuccess,
		}, nil
	} else {
		return &rpc.AddPodNetworkRecordResponse{
			Code: rpc.CNIErrorCode_CNIWriteDBError,
		}, status.Error(codes.Internal, fmt.Sprintf("failed to write pod network into db: %v", err))
	}
}

func (s *ipamServer) DelPodNetworkRecord(ctx context.Context, req *rpc.DelPodNetworkRecordRequest) (*rpc.DelPodNetworkRecordResponse, error) {
	err := s.networkDB.Delete(database.PodKey(req.GetPodName(), req.GetPodNS(), req.GetSandboxID()))
	if err == nil {
		return &rpc.DelPodNetworkRecordResponse{
			Code: rpc.CNIErrorCode_CNISuccess,
		}, nil
	} else {
		return &rpc.DelPodNetworkRecordResponse{
			Code: rpc.CNIErrorCode_CNIWriteDBError,
		}, status.Error(codes.Internal, fmt.Sprintf("failed to write pod network into db: %v", err))
	}
}

func (s *ipamServer) GetPodNetworkRecord(ctx context.Context, req *rpc.GetPodNetworkRecordRequest) (*rpc.GetPodNetworkRecordResponse, error) {
	p, err := s.networkDB.Get(database.PodKey(req.GetPodName(), req.GetPodNS(), req.GetSandboxID()))
	if database.IsNotFound(err) {
		return &rpc.GetPodNetworkRecordResponse{Code: rpc.CNIErrorCode_CNISuccess}, nil
	}
	if err == nil {
		return &rpc.GetPodNetworkRecordResponse{
			PodNetwork: p,
			Code:       rpc.CNIErrorCode_CNISuccess,
		}, nil
	} else {
		return &rpc.GetPodNetworkRecordResponse{
			Code: rpc.CNIErrorCode_CNIReadDBError,
		}, status.Error(codes.Internal, fmt.Sprintf("failed to read pod network from db: %v", err))
	}
}

func (s *ipamServer) ListPodNetworkRecord(ctx context.Context, req *rpc.ListPodNetworkRecordRequest) (*rpc.ListPodNetworkRecordResponse, error) {
	kvs, err := s.networkDB.List()
	if err != nil {
		return &rpc.ListPodNetworkRecordResponse{
			Code: rpc.CNIErrorCode_CNIReadDBError,
		}, status.Error(codes.Internal, fmt.Sprintf("failed to read pod network from db: %v", err))
	}

	resp := &rpc.ListPodNetworkRecordResponse{
		Code:     rpc.CNIErrorCode_CNISuccess,
		Networks: make([]*rpc.PodNetwork, len(kvs)),
	}
	for i, kv := range kvs {
		network := kv.Value
		resp.Networks[i] = network
	}

	return resp, nil
}

func (s *ipamServer) BorrowIP(ctx context.Context, req *rpc.BorrowIPRequest) (*rpc.BorrowIPResponse, error) {
	if req.MacAddress == "" {
		return &rpc.BorrowIPResponse{
			Code: rpc.CNIErrorCode_CNIMissingParameters,
		}, status.Error(codes.InvalidArgument, "missing MacAddr")
	}
	if req.SubnetID == "" {
		return &rpc.BorrowIPResponse{
			Code: rpc.CNIErrorCode_CNIMissingParameters,
		}, status.Error(codes.InvalidArgument, "missing SubnetID")
	}

	ip, err := s.lendIP(req)
	if err != nil {
		return &rpc.BorrowIPResponse{
			Code: rpc.CNIErrorCode_CNIBorrowIPFailure,
		}, status.Error(codes.Internal, fmt.Sprintf("failed to borrow ip: %v", err))
	}
	return &rpc.BorrowIPResponse{
		Code: rpc.CNIErrorCode_CNISuccess,
		IP:   ip,
	}, nil
}

func (s *ipamServer) SupportMultiSubnet(ctx context.Context, req *rpc.SupportMultiSubnetRequest) (*rpc.SupportMultiSubnetResponse, error) {
	return &rpc.SupportMultiSubnetResponse{
		Code:    rpc.CNIErrorCode_CNISuccess,
		Support: true,
	}, nil
}
