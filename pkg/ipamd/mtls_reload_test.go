package ipamd

import (
	"os"
	"path/filepath"
	"testing"
)

func TestMTLSOptionsFromEnvUsesSubPathLayout(t *testing.T) {
	dir := t.TempDir()
	t.Setenv(IPAMDTLSSecretDirEnv, dir)

	opts, err := mtlsOptionsFromEnv("node-a")
	if err != nil {
		t.Fatalf("mtlsOptionsFromEnv: %v", err)
	}
	if opts.CAFile != filepath.Join(dir, "ipamd-ca.crt") ||
		opts.CertFile != filepath.Join(dir, "ipamd.crt") ||
		opts.KeyFile != filepath.Join(dir, "ipamd.key") {
		t.Fatalf("unexpected mtls options: %+v", opts)
	}
}

func TestResolveMTLSFilesLegacyLayout(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "node-a.crt"), []byte("x"), 0400); err != nil {
		t.Fatal(err)
	}
	opts := mtlsOptions{
		CAFile:   filepath.Join(dir, "ipamd-ca.crt"),
		CertFile: filepath.Join(dir, "ipamd.crt"),
		KeyFile:  filepath.Join(dir, "ipamd.key"),
	}

	resolved := resolveMTLSFiles(opts, "node-a")
	if resolved.CertFile != filepath.Join(dir, "node-a.crt") ||
		resolved.KeyFile != filepath.Join(dir, "node-a.key") {
		t.Fatalf("unexpected resolved mtls options: %+v", resolved)
	}
}

func TestResolveMTLSFilesSubPathLayout(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "ipamd.crt"), []byte("x"), 0400); err != nil {
		t.Fatal(err)
	}
	opts := mtlsOptions{
		CAFile:   filepath.Join(dir, "ipamd-ca.crt"),
		CertFile: filepath.Join(dir, "ipamd.crt"),
		KeyFile:  filepath.Join(dir, "ipamd.key"),
	}

	resolved := resolveMTLSFiles(opts, "node-a")
	if resolved != opts {
		t.Fatalf("unexpected resolved mtls options: %+v", resolved)
	}
}

func TestMTLSOptionsFromEnvRejectsInvalidNodeName(t *testing.T) {
	t.Setenv(IPAMDTLSSecretDirEnv, t.TempDir())
	if _, err := mtlsOptionsFromEnv("../node-a"); err == nil {
		t.Fatal("expected invalid node name error")
	}
}
