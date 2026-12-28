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
	"encoding/json"
	"fmt"
	"strconv"
	"strings"

	certv1 "k8s.io/api/certificates/v1"
	certv1beta1 "k8s.io/api/certificates/v1beta1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
)

// useV1beta1CSR reports whether the cluster only serves the legacy
// certificates.k8s.io/v1beta1 CSR API (Kubernetes < 1.19). Discovery failures
// default to v1 so a temporarily degraded discovery call does not break CSR
// submission on supported clusters.
func useV1beta1CSR(client kubernetes.Interface) bool {
	info, err := client.Discovery().ServerVersion()
	if err != nil {
		return false
	}
	major, err := strconv.Atoi(info.Major)
	if err != nil {
		return false
	}
	minor, err := strconv.Atoi(strings.TrimRight(info.Minor, "+"))
	if err != nil {
		return false
	}
	return major == 1 && minor < 19
}

func getIPAMDCSR(ctx context.Context, client kubernetes.Interface, name string, beta bool) (*certv1.CertificateSigningRequest, error) {
	if !beta {
		return client.CertificatesV1().CertificateSigningRequests().Get(ctx, name, metav1.GetOptions{})
	}
	csr, err := client.CertificatesV1beta1().CertificateSigningRequests().Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		return nil, err
	}
	return ipamdCSRBetaToV1(csr)
}

func submitIPAMDCSRVersion(ctx context.Context, client kubernetes.Interface, request *certv1.CertificateSigningRequest, beta bool) error {
	if !beta {
		_, err := client.CertificatesV1().CertificateSigningRequests().Create(ctx, request, metav1.CreateOptions{})
		return err
	}
	converted, err := ipamdCSRV1ToBeta(request)
	if err != nil {
		return err
	}
	_, err = client.CertificatesV1beta1().CertificateSigningRequests().Create(ctx, converted, metav1.CreateOptions{})
	return err
}

func ipamdCSRBetaToV1(in *certv1beta1.CertificateSigningRequest) (*certv1.CertificateSigningRequest, error) {
	if in == nil {
		return nil, fmt.Errorf("empty v1beta1 CSR")
	}
	data, err := json.Marshal(in)
	if err != nil {
		return nil, err
	}
	out := &certv1.CertificateSigningRequest{}
	if err := json.Unmarshal(data, out); err != nil {
		return nil, fmt.Errorf("convert v1beta1 CSR: %w", err)
	}
	out.APIVersion = "certificates.k8s.io/v1"
	return out, nil
}

func ipamdCSRV1ToBeta(in *certv1.CertificateSigningRequest) (*certv1beta1.CertificateSigningRequest, error) {
	if in == nil {
		return nil, fmt.Errorf("empty v1 CSR")
	}
	data, err := json.Marshal(in)
	if err != nil {
		return nil, err
	}
	out := &certv1beta1.CertificateSigningRequest{}
	if err := json.Unmarshal(data, out); err != nil {
		return nil, fmt.Errorf("convert CSR to v1beta1: %w", err)
	}
	out.APIVersion = "certificates.k8s.io/v1beta1"
	return out, nil
}
