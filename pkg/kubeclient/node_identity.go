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

package kubeclient

import (
	"crypto/x509"
	"encoding/pem"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/ucloud/uk8s-cni-vpc/pkg/ulog"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/clientcmd"
)

const (
	// IPAMDTLSNodeKubeconfigEnv optionally overrides the kubeconfig path used
	// to authenticate node-local ipamd CSR requests.
	IPAMDTLSNodeKubeconfigEnv = "IPAMD_TLS_NODE_KUBECONFIG"
)

const defaultNodeIdentityKubeconfigPath = "/etc/kubernetes/kubelet-mini.kubeconfig"

// GetNodeIdentityClient returns a Kubernetes client authenticated as the
// kubelet identity (system:node:<nodeName>) of this node. The CSR signer
// relies on the authenticated username to prove which node submitted the
// request, so shared/admin kubeconfigs are rejected.
func GetNodeIdentityClient(nodeName string) (*kubernetes.Clientset, error) {
	if nodeName == "" {
		return nil, fmt.Errorf("node name is empty")
	}
	path := defaultNodeIdentityKubeconfigPath
	if override := strings.TrimSpace(os.Getenv(IPAMDTLSNodeKubeconfigEnv)); override != "" {
		path = override
	}
	if _, err := os.Stat(path); err != nil {
		return nil, fmt.Errorf("stat node identity kubeconfig %s: %w", path, err)
	}
	if err := verifyNodeKubeconfigIdentity(path, nodeName); err != nil {
		return nil, fmt.Errorf("verify node identity kubeconfig %s: %w", path, err)
	}
	cfg, err := clientcmd.BuildConfigFromFlags("", path)
	if err != nil {
		return nil, fmt.Errorf("load node identity kubeconfig %s: %w", path, err)
	}
	client, err := kubernetes.NewForConfig(cfg)
	if err != nil {
		return nil, fmt.Errorf("create node identity client: %w", err)
	}
	ulog.Infof("Using node identity kubeconfig %s for node %q", path, nodeName)
	return client, nil
}

func verifyNodeKubeconfigIdentity(path, nodeName string) error {
	cfg, err := clientcmd.LoadFromFile(path)
	if err != nil {
		return fmt.Errorf("load kubeconfig: %w", err)
	}
	ctx := cfg.Contexts[cfg.CurrentContext]
	if ctx == nil {
		return fmt.Errorf("kubeconfig has no current context %q", cfg.CurrentContext)
	}
	auth := cfg.AuthInfos[ctx.AuthInfo]
	if auth == nil {
		return fmt.Errorf("kubeconfig context %q has no auth info %q", cfg.CurrentContext, ctx.AuthInfo)
	}

	certPEM := auth.ClientCertificateData
	if len(certPEM) == 0 && auth.ClientCertificate != "" {
		certPath := auth.ClientCertificate
		if !filepath.IsAbs(certPath) {
			certPath = filepath.Join(filepath.Dir(path), certPath)
		}
		certPEM, err = os.ReadFile(certPath)
		if err != nil {
			return fmt.Errorf("read client certificate: %w", err)
		}
	}
	if len(certPEM) == 0 {
		return fmt.Errorf("kubeconfig does not contain a client certificate")
	}
	block, _ := pem.Decode(certPEM)
	if block == nil || block.Type != "CERTIFICATE" {
		return fmt.Errorf("invalid client certificate PEM")
	}
	leaf, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		return fmt.Errorf("parse client certificate: %w", err)
	}
	expectedCN := "system:node:" + nodeName
	if leaf.Subject.CommonName != expectedCN {
		return fmt.Errorf("client certificate CN %q does not match expected node identity %q", leaf.Subject.CommonName, expectedCN)
	}
	now := time.Now()
	if now.Before(leaf.NotBefore) || now.After(leaf.NotAfter) {
		return fmt.Errorf("client certificate is not valid at %s", now.Format(time.RFC3339))
	}
	return nil
}
