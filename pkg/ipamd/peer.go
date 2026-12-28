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
	"crypto/x509"
	"fmt"
	"net"

	ipamdv1beta1 "github.com/ucloud/uk8s-cni-vpc/kubernetes/apis/ipamd/v1beta1"
	"github.com/ucloud/uk8s-cni-vpc/pkg/ulog"
	"github.com/ucloud/uk8s-cni-vpc/rpc"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/peer"
	"google.golang.org/grpc/status"
	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

type peerNodeContextKey struct{}

func peerNodeNameFromContext(ctx context.Context) (string, bool) {
	nodeName, ok := ctx.Value(peerNodeContextKey{}).(string)
	return nodeName, ok && nodeName != ""
}

// newLocalGRPCServer serves the full CNIIpam API over the local root-only
// Unix socket.
func newLocalGRPCServer(s *ipamServer) *grpc.Server {
	server := grpc.NewServer()
	rpc.RegisterCNIIpamServer(server, s)
	return server
}

func newPeerGRPCServer(s *ipamServer, material *certReloader) (*grpc.Server, error) {
	if material == nil {
		return nil, fmt.Errorf("peer TLS material is required")
	}
	server := grpc.NewServer(
		grpc.Creds(credentials.NewTLS(material.ServerTLSConfig())),
		grpc.UnaryInterceptor(newPeerAuthInterceptor()),
	)
	rpc.RegisterCNIIpamServer(server, &peerCNIIpamServer{s: s})
	return server, nil
}

func newPeerAuthInterceptor() grpc.UnaryServerInterceptor {
	return func(ctx context.Context, req interface{}, info *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (interface{}, error) {
		tlsInfo, ok := peerTLSInfoFromContext(ctx)
		if !ok {
			ulog.Warnf("Reject ipamd peer request %s: peer is not using TLS", info.FullMethod)
			return nil, status.Error(codes.Unauthenticated, "peer is not using TLS")
		}
		if len(tlsInfo.State.VerifiedChains) == 0 || len(tlsInfo.State.VerifiedChains[0]) == 0 {
			ulog.Warnf("Reject ipamd peer request %s: client certificate is not verified", info.FullMethod)
			return nil, status.Error(codes.Unauthenticated, "client certificate is not verified")
		}
		leaf := tlsInfo.State.VerifiedChains[0][0]
		if !hasExtKeyUsage(leaf, x509.ExtKeyUsageClientAuth) {
			ulog.Warnf("Reject ipamd peer request %s: client certificate lacks clientAuth EKU", info.FullMethod)
			return nil, status.Error(codes.PermissionDenied, "invalid client certificate")
		}
		nodeName, err := ipamdNodeIdentityFromCert(leaf)
		if err != nil {
			ulog.Warnf("Reject ipamd peer request %s: %v", info.FullMethod, err)
			return nil, status.Error(codes.PermissionDenied, "invalid client certificate identity")
		}
		ctx = context.WithValue(ctx, peerNodeContextKey{}, nodeName)
		return handler(ctx, req)
	}
}

func peerTLSInfoFromContext(ctx context.Context) (credentials.TLSInfo, bool) {
	p, ok := peer.FromContext(ctx)
	if !ok || p.AuthInfo == nil {
		return credentials.TLSInfo{}, false
	}
	switch info := p.AuthInfo.(type) {
	case credentials.TLSInfo:
		return info, true
	case *credentials.TLSInfo:
		if info != nil {
			return *info, true
		}
	}
	return credentials.TLSInfo{}, false
}

// peerCNIIpamServer exposes only BorrowIP on the TCP listener. All other RPCs
// remain reachable exclusively through the local Unix socket.
type peerCNIIpamServer struct {
	rpc.UnimplementedCNIIpamServer
	s *ipamServer
}

func (p *peerCNIIpamServer) BorrowIP(ctx context.Context, req *rpc.BorrowIPRequest) (*rpc.BorrowIPResponse, error) {
	if p.s == nil {
		return nil, status.Error(codes.Internal, "ipamd server is not initialized")
	}
	if req.GetMacAddress() == "" {
		return &rpc.BorrowIPResponse{
			Code: rpc.CNIErrorCode_CNIMissingParameters,
		}, status.Error(codes.InvalidArgument, "missing MacAddr")
	}
	if req.GetSubnetID() == "" {
		return &rpc.BorrowIPResponse{
			Code: rpc.CNIErrorCode_CNIMissingParameters,
		}, status.Error(codes.InvalidArgument, "missing SubnetID")
	}

	nodeName, ok := peerNodeNameFromContext(ctx)
	if !ok {
		return nil, status.Error(codes.Unauthenticated, "missing authenticated peer identity")
	}
	if err := p.s.authorizePeerBorrowIP(ctx, nodeName, req); err != nil {
		ulog.Warnf("Reject BorrowIP from node %q: %v", nodeName, err)
		return &rpc.BorrowIPResponse{
			Code: rpc.CNIErrorCode_CNIBorrowIPFailure,
		}, status.Error(codes.PermissionDenied, "peer is not authorized to borrow ip")
	}
	ulog.Infof("Peer node %q requests BorrowIP for subnet %q mac %q", nodeName, req.GetSubnetID(), req.GetMacAddress())
	return p.s.BorrowIP(ctx, req)
}

func (s *ipamServer) authorizePeerBorrowIP(ctx context.Context, nodeName string, req *rpc.BorrowIPRequest) error {
	if s.kubeClient == nil || s.crdClient == nil {
		return fmt.Errorf("kubernetes clients are not initialized")
	}
	peerIP, err := peerRemoteIP(ctx)
	if err != nil {
		return err
	}
	node, err := s.kubeClient.CoreV1().Nodes().Get(ctx, nodeName, metav1.GetOptions{})
	if err != nil {
		return fmt.Errorf("get client node %q: %w", nodeName, err)
	}
	if !nodeHasInternalIP(node, peerIP) {
		return fmt.Errorf("peer address %s does not match node %q InternalIP", peerIP.String(), nodeName)
	}
	ipamds, err := s.crdClient.IpamdV1beta1().Ipamds("kube-system").List(ctx, metav1.ListOptions{})
	if err != nil {
		return fmt.Errorf("list ipamd resources: %w", err)
	}
	if !ipamdHasPoolForNodeSubnet(ipamds.Items, nodeName, req.GetSubnetID()) {
		return fmt.Errorf("node %q has no ipamd pool for subnet %q", nodeName, req.GetSubnetID())
	}
	return nil
}

func ipamdHasPoolForNodeSubnet(ipamds []ipamdv1beta1.Ipamd, nodeName, subnetID string) bool {
	for i := range ipamds {
		if ipamds[i].Spec.Node == nodeName && ipamds[i].Spec.Subnet == subnetID {
			return true
		}
	}
	return false
}

func peerRemoteIP(ctx context.Context) (net.IP, error) {
	p, ok := peer.FromContext(ctx)
	if !ok || p.Addr == nil {
		return nil, fmt.Errorf("missing peer address")
	}
	address := p.Addr.String()
	host := address
	if parsedHost, _, err := net.SplitHostPort(address); err == nil {
		host = parsedHost
	}
	ip := net.ParseIP(host)
	if ip == nil {
		return nil, fmt.Errorf("invalid peer address %q", address)
	}
	return ip, nil
}

func nodeHasInternalIP(node *v1.Node, wantIP net.IP) bool {
	for _, address := range node.Status.Addresses {
		if address.Type != v1.NodeInternalIP {
			continue
		}
		ip := net.ParseIP(address.Address)
		if ip != nil && ip.Equal(wantIP) {
			return true
		}
	}
	return false
}
