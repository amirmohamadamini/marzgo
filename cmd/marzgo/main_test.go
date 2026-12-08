package main

import (
	"bytes"
	"crypto/tls"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestPreflight(t *testing.T) {
	dir := t.TempDir()
	// Keep the panel, inbound and management addresses occupied, as they
	// would be during an operator's preflight alongside the existing node.
	active, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer active.Close()
	host, port, err := net.SplitHostPort(active.Addr().String())
	if err != nil {
		t.Fatal(err)
	}

	source := `{"inbounds":[{"tag":"vpn","protocol":"vless","port":` + port + `,"settings":{"decryption":"none"}}]}`
	path := filepath.Join(dir, "xray.json")
	if err := os.WriteFile(path, []byte(source), 0600); err != nil {
		t.Fatal(err)
	}
	binary := filepath.Join(dir, "xray")
	stub := `#!/bin/sh
set -eu
case "$*" in
    version) echo 'Xray 1.2.3' ;;
    'run -test -config stdin:') test "$XRAY_LOCATION_ASSET" = "$XRAY_ASSETS_PATH"; grep -q '"StatsService"' ;;
    *) exit 1 ;;
esac
`
	if err := os.WriteFile(binary, []byte(stub), 0700); err != nil {
		t.Fatal(err)
	}
	for k, v := range map[string]string{
		"INSECURE": "no", "XRAY_ENABLED": "yes", "HYSTERIA_ENABLED": "0", "SING_BOX_ENABLED": "false",
		"SERVICE_ADDRESS": host, "SERVICE_PORT": port, "XRAY_API_ADDRESS": active.Addr().String(),
		"XRAY_CONFIG_PATH": path, "XRAY_EXECUTABLE_PATH": binary, "XRAY_ASSETS_PATH": dir,
		"XRAY_LOCATION_ASSET": "", "AUTH_GENERATION_ALGORITHM": "xxh128", "SSL_CLIENT_CERT_FILE": "",
	} {
		t.Setenv(k, v)
	}
	if err := run(t.Context(), true); err == nil || !strings.Contains(err.Error(), "SSL_CLIENT_CERT_FILE") {
		t.Fatalf("missing trust: %v", err)
	}
	t.Setenv("INSECURE", "yes")
	if err := run(t.Context(), true); err != nil {
		t.Fatal(err)
	}
	for name, invalid := range map[string]string{"HYSTERIA_ENABLED": "yes", "XRAY_ENABLED": "false", "SING_BOX_ENABLED": "true", "INSECURE": "invalid", "XRAY_RESTART_ON_FAILURE_INTERVAL": "-5"} {
		t.Run(name, func(t *testing.T) {
			t.Setenv(name, invalid)
			if err := run(t.Context(), true); err == nil || !strings.Contains(err.Error(), name) {
				t.Fatalf("preflight accepted %s=%q or returned the wrong error: %v", name, invalid, err)
			}
		})
	}
	if saved, err := os.ReadFile(path); err != nil || string(saved) != source {
		t.Fatalf("preflight changed the source: %v", err)
	}
}

func TestServerKeyGeneration(t *testing.T) {
	dir := t.TempDir()
	certPath, keyPath := filepath.Join(dir, "server.cert"), filepath.Join(dir, "server.key")
	if _, err := generateKeyPair(certPath, keyPath, false); err != nil {
		t.Fatal(err)
	}
	original, err := os.ReadFile(keyPath)
	if err != nil {
		t.Fatal(err)
	}
	if info, err := os.Stat(keyPath); err != nil || info.Mode().Perm()&0077 != 0 {
		t.Fatalf("private key mode: %v %v", info, err)
	}
	if err := os.Remove(certPath); err != nil {
		t.Fatal(err)
	}
	if _, err := generateKeyPair(certPath, keyPath, true); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(certPath); !os.IsNotExist(err) {
		t.Fatalf("preflight wrote server credentials: %v", err)
	}
	if _, err := generateKeyPair(certPath, keyPath, false); err != nil {
		t.Fatal(err)
	}
	if restored, err := os.ReadFile(keyPath); err != nil || !bytes.Equal(original, restored) {
		t.Fatal("lost existing server private key")
	}
	if _, err := tls.LoadX509KeyPair(certPath, keyPath); err != nil {
		t.Fatal(err)
	}
}

func TestBuildVersionPrefersLinkerValue(t *testing.T) {
	old := version
	t.Cleanup(func() { version = old })
	version = "0.1.0"
	if got := buildVersion(); got != "0.1.0" {
		t.Fatalf("buildVersion() = %q, want 0.1.0", got)
	}
	version = ""
	if got := buildVersion(); got == "" {
		t.Fatal("buildVersion() is empty without a linker value")
	}
}
