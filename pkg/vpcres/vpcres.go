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

// Package vpcres 封装 UNI/EIP 这类 VPC 资源的生命周期操作。ipamd 与
// vpc-controller 都需要操作这些资源，把实现放在这里可以避免两份逻辑。
package vpcres

import (
	"errors"
	"fmt"
	"os"
	"strings"

	"github.com/ucloud/ucloud-sdk-go/services/unet"
	"github.com/ucloud/ucloud-sdk-go/services/vpc"
	"github.com/ucloud/ucloud-sdk-go/ucloud"
	"github.com/ucloud/uk8s-cni-vpc/pkg/uapi"
	"github.com/ucloud/uk8s-cni-vpc/pkg/ulog"
)

const (
	// ResourceTypeUNI 是将 EIP 绑定到 UNI 时使用的资源类型。
	ResourceTypeUNI = "uni"

	// UAPIErrorUNIAlreadyAttached 58205 表示该 UNI 已经挂载到目标实例上，可视为挂载成功。
	UAPIErrorUNIAlreadyAttached = 58205
)

// ErrResourceNotFound 表示 VPC 中已经不存在该资源，调用方可以按幂等成功处理。
var ErrResourceNotFound = errors.New("vpc resource not found")

// Client 是 UNI/EIP 操作的封装，底层复用一个 uapi 客户端。
type Client struct {
	api       *uapi.ApiClient
	clusterID string
}

// New 创建一个新的资源操作客户端。
func New(api *uapi.ApiClient) *Client {
	return &Client{
		api:       api,
		clusterID: os.Getenv("UCLOUD_UK8S_CLUSTER_ID"),
	}
}

// Remark 生成写入 UNI/EIP 备注的标识，格式为「集群 ID-uid」，集群 ID 为空时退化为 uid。
func (c *Client) Remark(uid string) string {
	return RemarkFor(c.clusterID, uid)
}

// RemarkFor 与 Remark 等价，但不依赖 Client，便于单测。
func RemarkFor(clusterID, uid string) string {
	if len(clusterID) > 0 {
		return clusterID + "-" + uid
	}
	return uid
}

// DescribeUNI 按 ID 查询 UNI。资源不存在时返回包裹了 ErrResourceNotFound 的错误。
func (c *Client) DescribeUNI(uniId string) (*vpc.NetworkInterface, error) {
	cli, err := c.api.VPCClient()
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
		return nil, fmt.Errorf("UNI %s not found: %w", uniId, ErrResourceNotFound)
	}
	return &(resp.NetworkInterfaceSet[0]), nil
}

// AttachUNI 将 UNI 挂载到指定实例上。若 UNI 已挂载在该实例上，视为成功。
func (c *Client) AttachUNI(uhostId, uniId string) error {
	cli, err := c.api.VPCClient()
	if err != nil {
		return err
	}

	req := cli.NewAttachNetworkInterfaceRequest()
	req.InterfaceId = ucloud.String(uniId)
	req.InstanceId = ucloud.String(uhostId)
	resp, err := cli.AttachNetworkInterface(req)

	if resp.RetCode == UAPIErrorUNIAlreadyAttached {
		if uni, dErr := c.DescribeUNI(uniId); dErr == nil && uni.AttachInstanceId == uhostId {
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

// DetachUNI 将 UNI 从指定实例上卸载。UNI 已不存在或已不在该实例上时视为成功。
func (c *Client) DetachUNI(uhostId, uniId string) error {
	cli, err := c.api.VPCClient()
	if err != nil {
		return err
	}

	req := cli.NewDetachNetworkInterfaceRequest()
	req.InstanceId = ucloud.String(uhostId)
	req.InterfaceId = ucloud.String(uniId)
	resp, err := cli.DetachNetworkInterface(req)
	if err != nil {
		// UNI 已不存在时无需再卸载，按幂等成功处理。
		if _, dErr := c.DescribeUNI(uniId); errors.Is(dErr, ErrResourceNotFound) {
			return nil
		}
		return err
	}
	if resp.RetCode != 0 {
		// UAPI 对「未挂载」这类状态可能返回非 0，确认 UNI 仍未挂载后按成功处理。
		uni, dErr := c.DescribeUNI(uniId)
		if errors.Is(dErr, ErrResourceNotFound) || (dErr == nil && uni.AttachInstanceId == "") {
			return nil
		}
		return fmt.Errorf("DetachNetworkInterface error %d: %s", resp.RetCode, resp.Message)
	}
	return nil
}

// DeleteUNI 彻底删除一块 UNI。UNI 已不存在时视为成功。
func (c *Client) DeleteUNI(uniId string) error {
	cli, err := c.api.VPCClient()
	if err != nil {
		return err
	}

	req := cli.NewDeleteNetworkInterfaceRequest()
	req.InterfaceId = ucloud.String(uniId)
	resp, err := cli.DeleteNetworkInterface(req)
	if err != nil {
		if _, dErr := c.DescribeUNI(uniId); errors.Is(dErr, ErrResourceNotFound) {
			return nil
		}
		return err
	}
	if resp.RetCode != 0 {
		if _, dErr := c.DescribeUNI(uniId); errors.Is(dErr, ErrResourceNotFound) {
			return nil
		}
		return fmt.Errorf("DeleteNetworkInterface error %d: %s", resp.RetCode, resp.Message)
	}
	return nil
}

// DescribeEIP 按 EIP ID 查询详情。
func (c *Client) DescribeEIP(eipId string) (*unet.UnetEIPSet, error) {
	cli, err := c.api.UNetClient()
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
		return nil, fmt.Errorf("EIP %s not found: %w", eipId, ErrResourceNotFound)
	}
	return &(resp.EIPSet[0]), nil
}

// UnbindEIP 将 EIP 从资源上解绑，仍保留该 EIP。EIP 已不存在时视为成功。
func (c *Client) UnbindEIP(eipId, resId, resType string) error {
	cli, err := c.api.UNetClient()
	if err != nil {
		return err
	}

	req := cli.NewUnBindEIPRequest()
	req.EIPId = ucloud.String(eipId)
	req.ResourceType = ucloud.String(resType)
	req.ResourceId = ucloud.String(resId)
	_, err = cli.UnBindEIP(req)
	if err != nil && isEIPGone(err) {
		return nil
	}
	return err
}

// ReleaseEIP 释放一块 EIP。EIP 已不存在时视为成功。
func (c *Client) ReleaseEIP(eipId string) error {
	cli, err := c.api.UNetClient()
	if err != nil {
		return err
	}

	req := cli.NewReleaseEIPRequest()
	req.EIPId = ucloud.String(eipId)
	_, err = cli.ReleaseEIP(req)
	if err != nil && isEIPGone(err) {
		return nil
	}
	return err
}

// isEIPGone 判断错误是否表示 EIP 已经不存在。UCloud SDK 在资源不存在时通常返回
// 一段包含 "not found" / "not exist" 的错误信息。
func isEIPGone(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "not found") || strings.Contains(msg, "not exist") ||
		strings.Contains(msg, "notexist")
}
