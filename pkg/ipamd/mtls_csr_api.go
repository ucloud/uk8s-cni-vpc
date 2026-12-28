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

func useV1beta1CSR(client kubernetes.Interface) (bool, error) {
	info, err := client.Discovery().ServerVersion()
	if err != nil {
		return false, fmt.Errorf("detect Kubernetes CSR API version: %w", err)
	}
	major, err := strconv.Atoi(info.Major)
	if err != nil {
		return false, fmt.Errorf("parse Kubernetes major version %q: %w", info.Major, err)
	}
	minor, err := strconv.Atoi(strings.TrimRight(info.Minor, "+"))
	if err != nil {
		return false, fmt.Errorf("parse Kubernetes minor version %q: %w", info.Minor, err)
	}
	return major == 1 && minor < 19, nil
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
