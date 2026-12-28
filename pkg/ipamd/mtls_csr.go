// Copyright UCloud. All Rights Reserved.
//
// Licensed under the Apache License, Version 2.0 (the "License"). You may
// not use this file except in compliance with the License. A copy of the
// License is located at https://www.apache.org/licenses/LICENSE-2.0

package ipamd

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"encoding/pem"
	"fmt"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"time"

	certv1 "k8s.io/api/certificates/v1"
	kerrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
)

const (
	ipamdSignerName       = "vpc.uk8s.ucloud.cn/ipamd"
	ipamdCSRAppLabel      = "vpc.uk8s.ucloud.cn/app"
	ipamdCSRAppName       = "cni-vpc-ipamd"
	ipamdNodeCertValidity = 20 * 365 * 24 * time.Hour
	ipamdCSRWaitTimeout   = 5 * time.Minute
)

func requestMTLSMaterial(ctx context.Context, options mtlsOptions, nodeName string, nodeIP net.IP, client kubernetes.Interface) (*certReloader, error) {
	if client == nil {
		return nil, fmt.Errorf("kubelet client is required for ipamd CSR")
	}
	_, certErr := os.Stat(options.CertFile)
	rotateIdentity := certErr == nil
	csrPEM, err := ensureLocalCSR(options, nodeName, nodeIP, rotateIdentity)
	if err != nil {
		return nil, err
	}
	csrName, beta, err := submitIPAMDCSR(ctx, client, csrPEM)
	if err != nil {
		return nil, err
	}
	waitCtx, cancel := context.WithTimeout(ctx, ipamdCSRWaitTimeout)
	defer cancel()
	ticker := time.NewTicker(2 * time.Second)
	defer ticker.Stop()
	for {
		csr, getErr := getIPAMDCSR(waitCtx, client, csrName, beta)
		if getErr != nil {
			return nil, fmt.Errorf("get ipamd CSR %q: %w", csrName, getErr)
		}
		if len(csr.Status.Certificate) > 0 {
			if err := writeNodeFile(options.CertFile, csr.Status.Certificate, 0600); err != nil {
				return nil, err
			}
			material, err := newCertReloader(options, nodeName, nodeIP)
			if err != nil {
				removeLocalIdentity(options)
				return nil, fmt.Errorf("validate signed ipamd certificate: %w", err)
			}
			return material, nil
		}
		if csrDenied(csr) {
			return nil, fmt.Errorf("ipamd CSR %q was denied", csrName)
		}
		select {
		case <-waitCtx.Done():
			return nil, fmt.Errorf("wait for ipamd CSR %q signature: %w", csrName, waitCtx.Err())
		case <-ticker.C:
		}
	}
}

func csrDenied(csr *certv1.CertificateSigningRequest) bool {
	for _, condition := range csr.Status.Conditions {
		if condition.Type == certv1.CertificateDenied && condition.Status == "True" {
			return true
		}
	}
	return false
}

func ensureLocalCSR(options mtlsOptions, nodeName string, nodeIP net.IP, rotate bool) ([]byte, error) {
	if !rotate {
		keyPEM, keyErr := os.ReadFile(options.KeyFile)
		csrPEM, csrErr := os.ReadFile(options.CSRFile)
		if keyErr == nil && csrErr == nil && localCSRMatchesNode(keyPEM, csrPEM, nodeName, nodeIP) {
			return csrPEM, nil
		}
	}
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		return nil, fmt.Errorf("generate node private key: %w", err)
	}
	if nodeIP == nil {
		return nil, fmt.Errorf("node IP is required for ipamd CSR")
	}
	request := &x509.CertificateRequest{
		Subject: pkix.Name{
			CommonName:   ipamdNodeCNPrefix + nodeName,
			Organization: []string{"system:nodes"},
		},
		IPAddresses: []net.IP{nodeIP},
		URIs: []*url.URL{{
			Scheme: "spiffe",
			Host:   "uk8s.ucloud.cn",
			Path:   "/cni-vpc/ipamd/node/" + nodeName,
		}},
	}
	if net.ParseIP(nodeName) == nil {
		request.DNSNames = []string{nodeName}
	}
	der, err := x509.CreateCertificateRequest(rand.Reader, request, key)
	if err != nil {
		return nil, fmt.Errorf("create node CSR: %w", err)
	}
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)})
	csrPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE REQUEST", Bytes: der})
	if err := writeNodeFile(options.KeyFile, keyPEM, 0600); err != nil {
		return nil, err
	}
	if err := writeNodeFile(options.CSRFile, csrPEM, 0600); err != nil {
		return nil, err
	}
	return csrPEM, nil
}

func localCSRMatchesNode(keyPEM, csrPEM []byte, nodeName string, nodeIP net.IP) bool {
	keyBlock, _ := pem.Decode(keyPEM)
	csrBlock, _ := pem.Decode(csrPEM)
	if keyBlock == nil || csrBlock == nil {
		return false
	}
	key, err := x509.ParsePKCS1PrivateKey(keyBlock.Bytes)
	if err != nil {
		return false
	}
	request, err := x509.ParseCertificateRequest(csrBlock.Bytes)
	if err != nil || request.CheckSignature() != nil {
		return false
	}
	if !key.PublicKey.Equal(request.PublicKey) || request.Subject.CommonName != ipamdNodeCNPrefix+nodeName {
		return false
	}
	if len(request.IPAddresses) != 1 || !request.IPAddresses[0].Equal(nodeIP) || len(request.URIs) != 1 {
		return false
	}
	if ip := net.ParseIP(nodeName); ip != nil {
		if !ip.Equal(nodeIP) || len(request.DNSNames) != 0 {
			return false
		}
	} else if len(request.DNSNames) != 1 || request.DNSNames[0] != nodeName {
		return false
	}
	uri := request.URIs[0]
	return uri.Scheme == "spiffe" && uri.Host == "uk8s.ucloud.cn" && uri.Path == "/cni-vpc/ipamd/node/"+nodeName
}

func submitIPAMDCSR(ctx context.Context, client kubernetes.Interface, csrPEM []byte) (string, bool, error) {
	beta, err := useV1beta1CSR(client)
	if err != nil {
		return "", false, err
	}
	digest := sha256.Sum256(csrPEM)
	name := "cni-vpc-ipamd-" + hex.EncodeToString(digest[:])[:40]
	existing, err := getIPAMDCSR(ctx, client, name, beta)
	if err == nil {
		if existing.Spec.SignerName != ipamdSignerName || string(existing.Spec.Request) != string(csrPEM) {
			return "", false, fmt.Errorf("existing ipamd CSR %q does not match local request", name)
		}
		return name, beta, nil
	}
	if !kerrors.IsNotFound(err) {
		return "", false, fmt.Errorf("get ipamd CSR %q: %w", name, err)
	}
	expirationSeconds := int32(ipamdNodeCertValidity / time.Second)
	request := &certv1.CertificateSigningRequest{
		ObjectMeta: metav1.ObjectMeta{
			Name:   name,
			Labels: map[string]string{ipamdCSRAppLabel: ipamdCSRAppName},
		},
		Spec: certv1.CertificateSigningRequestSpec{
			Request:           csrPEM,
			SignerName:        ipamdSignerName,
			ExpirationSeconds: &expirationSeconds,
			Usages: []certv1.KeyUsage{
				certv1.UsageServerAuth,
				certv1.UsageClientAuth,
			},
		},
	}
	if err := submitIPAMDCSRVersion(ctx, client, request, beta); err != nil && !kerrors.IsAlreadyExists(err) {
		return "", false, fmt.Errorf("create ipamd CSR %q: %w", name, err)
	}
	return name, beta, nil
}

func writeNodeFile(path string, data []byte, mode os.FileMode) error {
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return fmt.Errorf("create node TLS directory: %w", err)
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".ipamd-tls-*")
	if err != nil {
		return fmt.Errorf("create temporary TLS file: %w", err)
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName)
	if err := tmp.Chmod(mode); err == nil {
		_, err = tmp.Write(data)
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

func removeLocalIdentity(options mtlsOptions) {
	for _, path := range []string{options.CertFile, options.CSRFile, options.KeyFile} {
		if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
			// Keep the original validation error as the primary failure.
			return
		}
	}
}
