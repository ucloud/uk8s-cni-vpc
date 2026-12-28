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
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"time"

	"github.com/ucloud/uk8s-cni-vpc/pkg/ulog"
	certv1 "k8s.io/api/certificates/v1"
	corev1 "k8s.io/api/core/v1"
	kerrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
)

func waitIPAMDCSRCertificate(ctx context.Context, client kubernetes.Interface, csrPEM []byte) ([]byte, error) {
	beta := useV1beta1CSR(client)
	digest := sha256.Sum256(csrPEM)
	name := "cni-vpc-ipamd-" + hex.EncodeToString(digest[:])[:40]

	csr, err := getIPAMDCSR(ctx, client, name, beta)
	if err != nil {
		if !kerrors.IsNotFound(err) {
			return nil, fmt.Errorf("get ipamd CSR %q: %w", name, err)
		}
		request := buildIPAMDCSR(name, csrPEM, beta)
		if err := submitIPAMDCSRVersion(ctx, client, request, beta); err != nil && !kerrors.IsAlreadyExists(err) {
			return nil, fmt.Errorf("create ipamd CSR %q: %w", name, err)
		}
		ulog.Infof("Submitted ipamd node CSR %q, waiting for control plane signature", name)
	} else if err := validateExistingIPAMDCSR(csr, csrPEM); err != nil {
		return nil, err
	}

	waitCtx, cancel := context.WithTimeout(ctx, ipamdCSRWaitTimeout)
	defer cancel()
	ticker := time.NewTicker(ipamdCSRRetryInterval)
	defer ticker.Stop()
	for {
		csr, err := getIPAMDCSR(waitCtx, client, name, beta)
		if err != nil {
			return nil, fmt.Errorf("get ipamd CSR %q: %w", name, err)
		}
		if len(csr.Status.Certificate) > 0 {
			return csr.Status.Certificate, nil
		}
		if csrDeniedOrFailed(csr) {
			return nil, fmt.Errorf("ipamd CSR %q was denied or failed", name)
		}
		select {
		case <-waitCtx.Done():
			return nil, fmt.Errorf("wait for ipamd CSR %q signature: %w", name, waitCtx.Err())
		case <-ticker.C:
		}
	}
}

func buildIPAMDCSR(name string, csrPEM []byte, beta bool) *certv1.CertificateSigningRequest {
	request := &certv1.CertificateSigningRequest{
		ObjectMeta: metav1.ObjectMeta{
			Name:   name,
			Labels: map[string]string{ipamdCSRAppLabel: ipamdCSRAppName},
		},
		Spec: certv1.CertificateSigningRequestSpec{
			Request:    csrPEM,
			SignerName: ipamdSignerName,
			Usages: []certv1.KeyUsage{
				certv1.UsageServerAuth,
				certv1.UsageClientAuth,
			},
		},
	}
	if !beta {
		expirationSeconds := int32(ipamdNodeCertValidity / time.Second)
		request.Spec.ExpirationSeconds = &expirationSeconds
	}
	return request
}

func validateExistingIPAMDCSR(csr *certv1.CertificateSigningRequest, csrPEM []byte) error {
	if csr == nil {
		return fmt.Errorf("empty ipamd CSR")
	}
	if csr.Spec.SignerName != ipamdSignerName {
		return fmt.Errorf("existing CSR %q has signer %q, want %q", csr.Name, csr.Spec.SignerName, ipamdSignerName)
	}
	if string(csr.Spec.Request) != string(csrPEM) {
		return fmt.Errorf("existing CSR %q does not match local request", csr.Name)
	}
	if csrDeniedOrFailed(csr) {
		return fmt.Errorf("ipamd CSR %q was denied or failed", csr.Name)
	}
	return nil
}

func csrDeniedOrFailed(csr *certv1.CertificateSigningRequest) bool {
	if csr == nil {
		return false
	}
	for _, condition := range csr.Status.Conditions {
		if condition.Status != corev1.ConditionTrue {
			continue
		}
		if condition.Type == certv1.CertificateDenied || condition.Type == certv1.CertificateFailed {
			return true
		}
	}
	return false
}
