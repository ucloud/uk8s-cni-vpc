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
	"crypto/x509"
	"fmt"
	"net"
	"strings"
	"time"
)

const (
	ipamdNodeCNPrefix  = "system:cni-vpc-ipamd:node:"
	ipamdNodeURIPrefix = "spiffe://uk8s.ucloud.cn/cni-vpc/ipamd/node/"
)

// ipamdNodeIdentityFromCert returns the node name encoded in an ipamd node
// certificate. Both the SPIFFE-like URI SAN and the subject CN must carry the
// same node identity.
func ipamdNodeIdentityFromCert(cert *x509.Certificate) (string, error) {
	if cert == nil {
		return "", fmt.Errorf("empty certificate")
	}

	var nodeNames []string
	for _, uri := range cert.URIs {
		if uri.Scheme != "spiffe" || uri.Host != "uk8s.ucloud.cn" {
			continue
		}
		const uriPathPrefix = "/cni-vpc/ipamd/node/"
		if len(uri.Path) <= len(uriPathPrefix) || uri.Path[:len(uriPathPrefix)] != uriPathPrefix {
			continue
		}
		nodeName := uri.Path[len(uriPathPrefix):]
		if nodeName == "" || strings.Contains(nodeName, "/") {
			continue
		}
		nodeNames = append(nodeNames, nodeName)
	}
	if len(nodeNames) != 1 {
		return "", fmt.Errorf("expected exactly one ipamd node URI SAN, got %d", len(nodeNames))
	}

	nodeName := nodeNames[0]
	expectedCN := ipamdNodeCNPrefix + nodeName
	if cert.Subject.CommonName != expectedCN {
		return "", fmt.Errorf("certificate CN %q does not match node identity %q", cert.Subject.CommonName, nodeName)
	}
	return nodeName, nil
}

func hasExtKeyUsage(cert *x509.Certificate, want x509.ExtKeyUsage) bool {
	for _, usage := range cert.ExtKeyUsage {
		if usage == want {
			return true
		}
	}
	return false
}

func certCoversNodeName(cert *x509.Certificate, nodeName string) bool {
	if nodeIP := net.ParseIP(nodeName); nodeIP != nil {
		return containsIPAddress(cert.IPAddresses, nodeIP)
	}
	for _, dnsName := range cert.DNSNames {
		if dnsName == nodeName {
			return true
		}
	}
	return false
}

func containsIPAddress(addresses []net.IP, want net.IP) bool {
	for _, address := range addresses {
		if address.Equal(want) {
			return true
		}
	}
	return false
}

func validateNodeCertificate(cert, caCert *x509.Certificate, nodeName string, nodeIP net.IP, now time.Time) error {
	if cert == nil {
		return fmt.Errorf("empty certificate")
	}
	if caCert == nil || !caCert.IsCA {
		return fmt.Errorf("invalid CA certificate")
	}
	if nodeName == "" {
		return fmt.Errorf("empty node name")
	}
	if cert.IsCA {
		return fmt.Errorf("node certificate must not be a CA")
	}
	if now.Before(cert.NotBefore) {
		return fmt.Errorf("certificate is not valid before %s", cert.NotBefore.Format(time.RFC3339))
	}
	if now.After(cert.NotAfter) {
		return fmt.Errorf("certificate expired at %s", cert.NotAfter.Format(time.RFC3339))
	}
	if now.After(caCert.NotAfter) {
		return fmt.Errorf("CA certificate expired at %s", caCert.NotAfter.Format(time.RFC3339))
	}
	if err := cert.CheckSignatureFrom(caCert); err != nil {
		return fmt.Errorf("certificate is not signed by the ipamd CA: %w", err)
	}
	if !hasExtKeyUsage(cert, x509.ExtKeyUsageServerAuth) {
		return fmt.Errorf("certificate is missing serverAuth extended key usage")
	}
	if !hasExtKeyUsage(cert, x509.ExtKeyUsageClientAuth) {
		return fmt.Errorf("certificate is missing clientAuth extended key usage")
	}

	identity, err := ipamdNodeIdentityFromCert(cert)
	if err != nil {
		return err
	}
	if identity != nodeName {
		return fmt.Errorf("certificate identity %q does not match node %q", identity, nodeName)
	}
	if !certCoversNodeName(cert, nodeName) {
		return fmt.Errorf("certificate SAN does not cover node name %q", nodeName)
	}
	if nodeIP != nil && !containsIPAddress(cert.IPAddresses, nodeIP) {
		return fmt.Errorf("certificate SAN does not cover node IP %s", nodeIP.String())
	}
	return nil
}
