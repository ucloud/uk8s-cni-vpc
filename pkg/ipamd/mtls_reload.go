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
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/ucloud/uk8s-cni-vpc/pkg/ulog"
)

const (
	// IPAMDTLSSecretDirEnv points to the directory containing the CA
	// certificate and this node's certificate/private key. The DaemonSet mounts
	// the individual Secret keys at fixed paths via subPathExpr: ipamd-ca.crt,
	// ipamd.crt (from <nodeName>.crt) and ipamd.key (from <nodeName>.key).
	IPAMDTLSSecretDirEnv = "IPAMD_TLS_SECRET_DIR"

	ipamdtlsCACertFileName = "ipamd-ca.crt"
	ipamdtlsCertFileName   = "ipamd.crt"
	ipamdtlsKeyFileName    = "ipamd.key"

	DefaultIPAMDTLSSecretDir = "/etc/cni-vpc/tls"
)

type mtlsOptions struct {
	CAFile   string
	CertFile string
	KeyFile  string
}

func mtlsOptionsFromEnv(nodeName string) (mtlsOptions, error) {
	if err := validateNodeNameForSecretPath(nodeName); err != nil {
		return mtlsOptions{}, fmt.Errorf("invalid node name for %s: %w", IPAMDTLSSecretDirEnv, err)
	}
	secretDir := strings.TrimSpace(os.Getenv(IPAMDTLSSecretDirEnv))
	if secretDir == "" {
		secretDir = DefaultIPAMDTLSSecretDir
	}
	return mtlsOptions{
		CAFile:   filepath.Join(secretDir, ipamdtlsCACertFileName),
		CertFile: filepath.Join(secretDir, ipamdtlsCertFileName),
		KeyFile:  filepath.Join(secretDir, ipamdtlsKeyFileName),
	}, nil
}

// resolveMTLSFiles keeps compatibility with DaemonSets that still mount the
// whole Secret directory, where the node files are named <nodeName>.crt/.key
// instead of the fixed subPathExpr mount paths.
func resolveMTLSFiles(options mtlsOptions, nodeName string) mtlsOptions {
	if _, err := os.Stat(options.CertFile); err == nil {
		return options
	}
	legacy := options
	dir := filepath.Dir(options.CertFile)
	legacy.CertFile = filepath.Join(dir, nodeName+".crt")
	legacy.KeyFile = filepath.Join(dir, nodeName+".key")
	if _, err := os.Stat(legacy.CertFile); err == nil {
		return legacy
	}
	return options
}

func validateNodeNameForSecretPath(nodeName string) error {
	if nodeName == "" || nodeName == "." || nodeName == ".." || strings.ContainsAny(nodeName, `/\`) {
		return fmt.Errorf("invalid node name %q", nodeName)
	}
	return nil
}

type mtlsMaterial struct {
	caPool *x509.CertPool
	cert   tls.Certificate
	leaf   *x509.Certificate
}

type fileStamp struct {
	modTime time.Time
	size    int64
	mode    os.FileMode
}

// certReloader keeps the latest valid TLS material and reloads it when the
// backing files change. Invalid updates never replace the last valid material.
type certReloader struct {
	mu       sync.Mutex
	options  mtlsOptions
	nodeName string
	nodeIP   net.IP
	stamp    [3]fileStamp
	material *mtlsMaterial
	now      func() time.Time
}

func newCertReloader(options mtlsOptions, nodeName string, nodeIP net.IP) (*certReloader, error) {
	options = resolveMTLSFiles(options, nodeName)
	now := time.Now
	material, stamp, err := loadMTLSMaterial(options, nodeName, nodeIP, now())
	if err != nil {
		return nil, err
	}
	ulog.Infof(
		"Loaded ipamd TLS certificate: subject=%q node=%q notAfter=%s",
		material.leaf.Subject.CommonName,
		nodeName,
		material.leaf.NotAfter.Format(time.RFC3339),
	)
	return &certReloader{
		options:  options,
		nodeName: nodeName,
		nodeIP:   nodeIP,
		stamp:    stamp,
		material: material,
		now:      now,
	}, nil
}

func (r *certReloader) Current() *mtlsMaterial {
	r.mu.Lock()
	defer r.mu.Unlock()

	stamp, err := stampTLSFiles(r.options)
	if err != nil {
		ulog.Errorf("Stat ipamd TLS files error, keep current certificate: %v", err)
		return r.material
	}
	if stamp == r.stamp {
		return r.material
	}

	// Record the attempted stamp even on failure so a broken update does not
	// trigger a reload/log storm on every handshake. A later file update
	// changes the stamp and is retried.
	material, loadedStamp, err := loadMTLSMaterial(r.options, r.nodeName, r.nodeIP, r.now())
	if err != nil {
		r.stamp = stamp
		ulog.Errorf("Reload ipamd TLS material error, keep previous certificate: %v", err)
		return r.material
	}
	r.material = material
	r.stamp = loadedStamp
	ulog.Infof(
		"Reloaded ipamd TLS certificate: subject=%q node=%q notAfter=%s",
		material.leaf.Subject.CommonName,
		r.nodeName,
		material.leaf.NotAfter.Format(time.RFC3339),
	)
	return r.material
}

func loadMTLSMaterial(options mtlsOptions, nodeName string, nodeIP net.IP, now time.Time) (*mtlsMaterial, [3]fileStamp, error) {
	stamp, err := stampTLSFiles(options)
	if err != nil {
		return nil, [3]fileStamp{}, err
	}

	caPEM, err := os.ReadFile(options.CAFile)
	if err != nil {
		return nil, [3]fileStamp{}, fmt.Errorf("read CA file %s: %w", options.CAFile, err)
	}
	caPool := x509.NewCertPool()
	if !caPool.AppendCertsFromPEM(caPEM) {
		return nil, [3]fileStamp{}, fmt.Errorf("parse CA file %s: no valid PEM certificate found", options.CAFile)
	}

	certPEM, err := os.ReadFile(options.CertFile)
	if err != nil {
		return nil, [3]fileStamp{}, fmt.Errorf("read certificate file %s: %w", options.CertFile, err)
	}
	keyPEM, err := os.ReadFile(options.KeyFile)
	if err != nil {
		return nil, [3]fileStamp{}, fmt.Errorf("read key file %s: %w", options.KeyFile, err)
	}
	cert, err := tls.X509KeyPair(certPEM, keyPEM)
	if err != nil {
		return nil, [3]fileStamp{}, fmt.Errorf("load certificate key pair: %w", err)
	}
	if len(cert.Certificate) == 0 {
		return nil, [3]fileStamp{}, fmt.Errorf("certificate file %s contains no certificate", options.CertFile)
	}
	leaf, err := x509.ParseCertificate(cert.Certificate[0])
	if err != nil {
		return nil, [3]fileStamp{}, fmt.Errorf("parse leaf certificate: %w", err)
	}
	cert.Leaf = leaf
	if err := validateNodeCertificate(leaf, nodeName, nodeIP, now); err != nil {
		return nil, [3]fileStamp{}, fmt.Errorf("validate node certificate: %w", err)
	}

	return &mtlsMaterial{
		caPool: caPool,
		cert:   cert,
		leaf:   leaf,
	}, stamp, nil
}

func stampTLSFiles(options mtlsOptions) ([3]fileStamp, error) {
	paths := [3]string{options.CAFile, options.CertFile, options.KeyFile}
	var stamps [3]fileStamp
	for i, path := range paths {
		info, err := os.Stat(path)
		if err != nil {
			return stamps, fmt.Errorf("stat %s: %w", path, err)
		}
		stamps[i] = fileStamp{
			modTime: info.ModTime(),
			size:    info.Size(),
			mode:    info.Mode(),
		}
	}
	return stamps, nil
}

// ServerTLSConfig builds a server TLS config that requires and verifies a
// client certificate signed by the dedicated ipamd CA.
func (r *certReloader) ServerTLSConfig() *tls.Config {
	return &tls.Config{
		MinVersion: tls.VersionTLS12,
		GetConfigForClient: func(*tls.ClientHelloInfo) (*tls.Config, error) {
			material := r.Current()
			return &tls.Config{
				MinVersion:   tls.VersionTLS12,
				NextProtos:   []string{"h2"},
				Certificates: []tls.Certificate{material.cert},
				ClientAuth:   tls.RequireAndVerifyClientCert,
				ClientCAs:    material.caPool,
			}, nil
		},
	}
}

// ClientTLSConfig builds a client TLS config that verifies the remote ipamd
// certificate and its node identity against serverName.
func (r *certReloader) ClientTLSConfig(serverName string) (*tls.Config, error) {
	if serverName == "" {
		return nil, fmt.Errorf("empty server name")
	}
	material := r.Current()
	return &tls.Config{
		MinVersion:   tls.VersionTLS12,
		RootCAs:      material.caPool,
		Certificates: []tls.Certificate{material.cert},
		ServerName:   serverName,
		VerifyConnection: func(state tls.ConnectionState) error {
			if len(state.PeerCertificates) == 0 {
				return fmt.Errorf("server presented no certificate")
			}
			identity, err := ipamdNodeIdentityFromCert(state.PeerCertificates[0])
			if err != nil {
				return err
			}
			if identity != serverName {
				return fmt.Errorf("server certificate identity %q does not match expected node %q", identity, serverName)
			}
			return nil
		},
	}, nil
}
