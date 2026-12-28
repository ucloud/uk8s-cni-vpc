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

var defaultNodeIdentityKubeconfigPaths = []string{
	"/etc/kubernetes/kubelet-mini.kubeconfig",
	"/etc/kubernetes/kubelet.kubeconfig",
	"/var/lib/kubelet/kubeconfig",
}

// GetNodeIdentityClient returns a Kubernetes client authenticated as the
// kubelet identity (system:node:<nodeName>) of this node. The shared
// cnivpc.kubeconfig and the legacy admin kubelet.kubeconfig are rejected:
// the CSR signer relies on the authenticated username to prove which node
// submitted the request.
func GetNodeIdentityClient(nodeName string) (*kubernetes.Clientset, error) {
	if nodeName == "" {
		return nil, fmt.Errorf("node name is empty")
	}
	paths := defaultNodeIdentityKubeconfigPaths
	if override := strings.TrimSpace(os.Getenv(IPAMDTLSNodeKubeconfigEnv)); override != "" {
		paths = []string{override}
	}

	var failures []string
	for _, path := range paths {
		if _, err := os.Stat(path); err != nil {
			if os.IsNotExist(err) {
				continue
			}
			failures = append(failures, fmt.Sprintf("%s: %v", path, err))
			continue
		}
		if err := verifyNodeKubeconfigIdentity(path, nodeName); err != nil {
			failures = append(failures, fmt.Sprintf("%s: %v", path, err))
			continue
		}
		cfg, err := clientcmd.BuildConfigFromFlags("", path)
		if err != nil {
			failures = append(failures, fmt.Sprintf("%s: %v", path, err))
			continue
		}
		client, err := kubernetes.NewForConfig(cfg)
		if err != nil {
			failures = append(failures, fmt.Sprintf("%s: %v", path, err))
			continue
		}
		ulog.Infof("Using node identity kubeconfig %s for node %q", path, nodeName)
		return client, nil
	}
	if len(failures) == 0 {
		return nil, fmt.Errorf("no node identity kubeconfig found for node %q", nodeName)
	}
	return nil, fmt.Errorf("no usable node identity kubeconfig for node %q: %s", nodeName, strings.Join(failures, "; "))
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
