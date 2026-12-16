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
	"fmt"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/ucloud/uk8s-cni-vpc/pkg/database"
	"github.com/ucloud/uk8s-cni-vpc/pkg/deviceplugin"
	"github.com/ucloud/uk8s-cni-vpc/pkg/ulog"
	"github.com/ucloud/uk8s-cni-vpc/rpc"

	"github.com/ucloud/ucloud-sdk-go/ucloud/metadata"
)

// uniLimitCacheTTL 是缓存 vCPU 转换结果的时长。主机改配（热升级）后元数据里的
// CPU 核数会变化，缓存只用于避免设备插件每 5s 汇报一次时都去请求元数据。
const uniLimitCacheTTL = 30 * time.Second

var (
	uniLimitMu          sync.Mutex
	uniLimitCachedValue int
	uniLimitExpireAt    time.Time
)

// GetNodeUNILimits 返回单节点可挂载的虚拟网卡总数（含主机默认网卡），
// 结果按 vCPU 核数映射，并带短时缓存以便主机改配后自动刷新。
func GetNodeUNILimits() int {
	uniLimitMu.Lock()
	defer uniLimitMu.Unlock()

	now := time.Now()
	if uniLimitCachedValue > 0 && now.Before(uniLimitExpireAt) {
		return uniLimitCachedValue
	}
	uniLimitCachedValue = fetchNodeUNILimits()
	uniLimitExpireAt = now.Add(uniLimitCacheTTL)
	return uniLimitCachedValue
}

// fetchNodeUNILimits 从元数据服务读取最新的 vCPU 核数并转换成虚拟网卡上限。
func fetchNodeUNILimits() int {
	//	http://100.80.80.80/meta-data/v1/uhost/cpu
	mdcli := metadata.NewClient()
	cpu, err := mdcli.GetMetadata("/uhost/cpu")
	if err != nil {
		return vcpuToUNILimits(runtime.NumCPU())
	}
	cpuNo, convErr := strconv.Atoi(strings.TrimSpace(cpu))
	if convErr != nil || cpuNo <= 0 {
		cpuNo = runtime.NumCPU()
	}
	return vcpuToUNILimits(cpuNo)
}

// vcpuToUNILimits 将 vCPU 核数映射为单节点虚拟网卡总数，规则见
// https://docs.ucloud.cn/vpc/guide/uni
func vcpuToUNILimits(cpuNo int) int {
	switch {
	case cpuNo > 64:
		return 15
	case cpuNo > 32:
		return 12
	case cpuNo > 8:
		return 8
	case cpuNo > 4:
		return 4
	case cpuNo > 2:
		return 3
	default:
		return 2
	}
}

// GetNodeUNICapacity 返回 device plugin 应申报给 kubelet 的 UNI 数量。
// 主机默认网卡不能分配给 Pod，因此可独占的 UNI 数量为「虚拟网卡总数 - 1」。
func GetNodeUNICapacity() int {
	capacity := GetNodeUNILimits() - 1
	if capacity < 0 {
		return 0
	}
	return capacity
}

func startDevicePlugin() error {
	// 容量由 GetNodeUNICapacity 在每次 ListAndWatch时重新计算，主机改配后无需重启 ipamd。
	s := deviceplugin.NewUNIDevicePlugin(GetNodeUNICapacity)
	err := s.Serve(deviceplugin.ResourceName)
	if err != nil {
		return fmt.Errorf("failed to set deviceplugin on node, %v", err)
	}
	return nil
}

// Check any remaining resources(UNI, EIP) that shouldn't exist any more, delete or release them in case of any leakage.
func (s *ipamServer) reconcile() {
	ulog.Infof("Start reconcile loop")
	tk := time.NewTicker(3 * time.Minute)
	for range tk.C {
		s.doReconcile()
	}
}

func (s *ipamServer) doReconcile() {
	// Get local pods
	folks, err := s.getLocalPods()
	if err != nil {
		ulog.Errorf("Get local pods list error: %v", err)
		return
	}

	kvs, err := s.networkDB.List()
	if err != nil {
		ulog.Errorf("List all local pod network information error: %v", err)
		return
	}

	orphans := make([]*database.KeyValue[rpc.PodNetwork], 0)
	for _, kv := range kvs {
		pn := kv.Value
		for idx, p := range folks.Items {
			if p.Name == pn.PodName && p.Namespace == pn.PodNS {
				if string(p.UID) == pn.PodUID {
					break
				}
				if len(pn.PodUID) == 0 {
					ulog.Infof("Complete PodUID field for record %+v", pn)
					pn.PodUID = string(p.UID)
					s.networkDB.Put(kv.Key, pn)
					break
				}
			}
			if idx == len(folks.Items)-1 {
				orphans = append(orphans, kv)
			}
		}
	}

	// Do garbage clean
	for _, kv := range orphans {
		pn := kv.Value
		if pn.DedicatedUNI && len(pn.InterfaceID) > 0 {
			// 由 UniClaim 托管的 UNI 需要保留给同名 Pod 重建时复用，不在这里释放。
			backed, cErr := s.uniClaimBacksInterface(pn.PodNS, pn.PodName, pn.InterfaceID)
			if cErr != nil {
				// 无法确认时保守跳过，既不做销毁也不删除本地记录，等待下一轮重试。
				ulog.Errorf("Cannot verify UniClaim for orphan pod %s/%s UNI %s: %v", pn.PodName, pn.PodNS, pn.InterfaceID, cErr)
				continue
			}
			if backed {
				ulog.Infof("Preserve UNI %s of orphan pod %s/%s for its UniClaim", pn.InterfaceID, pn.PodName, pn.PodNS)
				if _, dErr := s.markUniClaimDetached(pn); dErr != nil {
					ulog.Warnf("Mark UniClaim of %s/%s detached error: %v", pn.PodName, pn.PodNS, dErr)
				}
			} else {
				ulog.Infof("Start garbage clean for %s/%s, UID: %s, UNI: %s", pn.PodName, pn.PodNS, pn.PodUID, pn.InterfaceID)
				if err = s.releaseUNI(pn.PodUID, pn.InterfaceID); err != nil {
					ulog.Errorf("Do garbage clean for %s/%s error: %v", pn.PodName, pn.PodNS, err)
				}
			}
		}
		ulog.Infof("Delete local storage for orphan pod: %+v", pn)
		err = s.networkDB.Delete(kv.Key)
		if err != nil {
			ulog.Errorf("Delete local network storage for %s/%s error: %v", pn.PodName, pn.PodNS, err)
		}
	}
}
