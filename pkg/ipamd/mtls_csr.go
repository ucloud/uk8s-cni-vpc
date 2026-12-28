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
	"bytes"
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"fmt"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"time"

	"k8s.io/client-go/kubernetes"
)

const (
	ipamdSignerName          = "vpc.uk8s.ucloud.cn/ipamd"
	ipamdCSRAppLabel         = "vpc.uk8s.ucloud.cn/app"
	ipamdCSRAppName          = "cni-vpc-ipamd"
	ipamdNodeCertValidity    = 20 * 365 * 24 * time.Hour
	ipamdCSRWaitTimeout      = 5 * time.Minute
	ipamdCSRRetryInterval    = 2 * time.Second
	ipamdIdentityKeyFileMode = 0600
)

// requestMTLSMaterial obtains a node certificate for the locally generated
// private key. The private key never leaves the node; only the CSR is sent to
// the control plane and the signed public certificate is written back locally.
func requestMTLSMaterial(ctx context.Context, options mtlsOptions, nodeName string, nodeIP net.IP, client kubernetes.Interface) (*certReloader, error) {
	if client == nil {
		return nil, fmt.Errorf("kube client is required for ipamd CSR")
	}
	if material, err := newCertReloader(options, nodeName, nodeIP); err == nil {
		return material, nil
	}
	var lastErr error
	// The first attempt reuses a valid local key/CSR. If the matching CSR was
	// already signed with an unusable certificate (for example after CA
	// rotation), rotate the local key and submit a fresh CSR once.
	for attempt := 0; attempt < 2; attempt++ {
		csrPEM, err := ensureLocalCSR(options, nodeName, nodeIP, attempt > 0)
		if err != nil {
			return nil, err
		}
		certPEM, err := waitIPAMDCSRCertificate(ctx, client, csrPEM)
		if err != nil {
			return nil, err
		}
		if err := writeNodeFile(options.CertFile, certPEM, ipamdIdentityKeyFileMode); err != nil {
			return nil, err
		}
		material, err := newCertReloader(options, nodeName, nodeIP)
		if err == nil {
			return material, nil
		}
		lastErr = err
		if removeErr := os.Remove(options.CertFile); removeErr != nil && !os.IsNotExist(removeErr) {
			return nil, fmt.Errorf("remove rejected ipamd certificate: %w", removeErr)
		}
	}
	return nil, fmt.Errorf("validate signed ipamd certificate: %w", lastErr)
}

func ensureLocalCSR(options mtlsOptions, nodeName string, nodeIP net.IP, rotate bool) ([]byte, error) {
	if !rotate {
		keyPEM, keyErr := os.ReadFile(options.KeyFile)
		csrPEM, csrErr := os.ReadFile(options.CSRFile)
		if keyErr == nil && csrErr == nil && localCSRMatchesNode(keyPEM, csrPEM, nodeName, nodeIP) {
			return csrPEM, nil
		}
	}
	if nodeIP == nil {
		return nil, fmt.Errorf("node IP is required for ipamd CSR")
	}
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		return nil, fmt.Errorf("generate node private key: %w", err)
	}
	dnsNames := []string(nil)
	if net.ParseIP(nodeName) == nil {
		dnsNames = []string{nodeName}
	}
	ip := nodeIP
	if v4 := nodeIP.To4(); v4 != nil {
		ip = v4
	}
	request := &x509.CertificateRequest{
		Subject: pkix.Name{
			CommonName:   ipamdNodeCNPrefix + nodeName,
			Organization: []string{"k8s"},
		},
		DNSNames:    dnsNames,
		IPAddresses: []net.IP{ip},
		URIs: []*url.URL{{
			Scheme: "spiffe",
			Host:   "uk8s.ucloud.cn",
			Path:   "/cni-vpc/ipamd/node/" + nodeName,
		}},
	}
	der, err := x509.CreateCertificateRequest(rand.Reader, request, key)
	if err != nil {
		return nil, fmt.Errorf("create node CSR: %w", err)
	}
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)})
	csrPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE REQUEST", Bytes: der})
	if err := writeNodeFile(options.KeyFile, keyPEM, ipamdIdentityKeyFileMode); err != nil {
		return nil, err
	}
	if err := writeNodeFile(options.CSRFile, csrPEM, ipamdIdentityKeyFileMode); err != nil {
		return nil, err
	}
	return csrPEM, nil
}

func localCSRMatchesNode(keyPEM, csrPEM []byte, nodeName string, nodeIP net.IP) bool {
	keyBlock, _ := pem.Decode(keyPEM)
	csrBlock, _ := pem.Decode(csrPEM)
	if keyBlock == nil || csrBlock == nil || csrBlock.Type != "CERTIFICATE REQUEST" || nodeIP == nil {
		return false
	}
	signer, err := parsePrivateKey(keyBlock.Bytes)
	if err != nil {
		return false
	}
	request, err := x509.ParseCertificateRequest(csrBlock.Bytes)
	if err != nil || request.CheckSignature() != nil {
		return false
	}
	csrPub, err := x509.MarshalPKIXPublicKey(request.PublicKey)
	if err != nil {
		return false
	}
	keyPub, err := x509.MarshalPKIXPublicKey(signer.Public())
	if err != nil || !bytes.Equal(csrPub, keyPub) {
		return false
	}
	if request.Subject.CommonName != ipamdNodeCNPrefix+nodeName {
		return false
	}
	if len(request.IPAddresses) != 1 || !request.IPAddresses[0].Equal(nodeIP) {
		return false
	}
	if net.ParseIP(nodeName) != nil {
		if len(request.DNSNames) != 0 && !(len(request.DNSNames) == 1 && request.DNSNames[0] == nodeName) {
			return false
		}
	} else if len(request.DNSNames) != 1 || request.DNSNames[0] != nodeName {
		return false
	}
	if len(request.URIs) != 1 {
		return false
	}
	uri := request.URIs[0]
	return uri.Scheme == "spiffe" && uri.Host == "uk8s.ucloud.cn" && uri.Path == "/cni-vpc/ipamd/node/"+nodeName
}

func parsePrivateKey(der []byte) (crypto.Signer, error) {
	if key, err := x509.ParsePKCS1PrivateKey(der); err == nil {
		return key, nil
	}
	if key, err := x509.ParsePKCS8PrivateKey(der); err == nil {
		if signer, ok := key.(crypto.Signer); ok {
			return signer, nil
		}
		return nil, fmt.Errorf("PKCS#8 key does not implement crypto.Signer")
	}
	if key, err := x509.ParseECPrivateKey(der); err == nil {
		return key, nil
	}
	return nil, fmt.Errorf("unsupported private key format")
}

func writeNodeFile(path string, data []byte, mode os.FileMode) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0700); err != nil {
		return fmt.Errorf("create node TLS directory: %w", err)
	}
	if err := os.Chmod(dir, 0700); err != nil {
		return fmt.Errorf("secure node TLS directory: %w", err)
	}
	tmp, err := os.CreateTemp(dir, ".ipamd-tls-*")
	if err != nil {
		return fmt.Errorf("create temporary TLS file: %w", err)
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName)
	if err := tmp.Chmod(mode); err == nil {
		_, err = tmp.Write(data)
	}
	if err == nil {
		err = tmp.Sync()
	}
	if closeErr := tmp.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return fmt.Errorf("write node TLS file %s: %w", path, err)
	}
	if err := os.Rename(tmpName, path); err != nil {
		return fmt.Errorf("replace node TLS file %s: %w", path, err)
	}
	return nil
}
