package app

import (
	"bytes"
	"crypto/tls"
	"fmt"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"slices"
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
	if err := Run(t.Context(), true, "test"); err == nil || !strings.Contains(err.Error(), "SSL_CLIENT_CERT_FILE") {
		t.Fatalf("missing trust: %v", err)
	}
	t.Setenv("INSECURE", "yes")
	if err := Run(t.Context(), true, "test"); err != nil {
		t.Fatal(err)
	}
	for name, invalid := range map[string]string{"HYSTERIA_ENABLED": "yes", "XRAY_ENABLED": "false", "SING_BOX_ENABLED": "true", "INSECURE": "invalid", "XRAY_RESTART_ON_FAILURE_INTERVAL": "-5"} {
		t.Run(name, func(t *testing.T) {
			t.Setenv(name, invalid)
			if err := Run(t.Context(), true, "test"); err == nil || !strings.Contains(err.Error(), name) {
				t.Fatalf("preflight accepted %s=%q or returned the wrong error: %v", name, invalid, err)
			}
		})
	}
	if saved, err := os.ReadFile(path); err != nil || string(saved) != source {
		t.Fatalf("preflight changed the source: %v", err)
	}
}

// Proxy users share the node's network, so only an authenticated panel port
// may stay reachable through Xray.
func TestPanelPortBlockedInPlaintextMode(t *testing.T) {
	dir := t.TempDir()
	path, binary, runtime := filepath.Join(dir, "xray.json"), filepath.Join(dir, "xray"), filepath.Join(dir, "runtime.json")
	if err := os.WriteFile(path, []byte(`{"inbounds":[],"outbounds":[{"protocol":"freedom"}]}`), 0600); err != nil {
		t.Fatal(err)
	}
	stub := `#!/bin/sh
if [ "$1" = version ]; then echo 'Xray 1.2.3'; else cat > "$RUNTIME_CONFIG"; fi
`
	if err := os.WriteFile(binary, []byte(stub), 0700); err != nil {
		t.Fatal(err)
	}
	trusted := filepath.Join(dir, "client.pem")
	if _, err := generateKeyPair(trusted, filepath.Join(dir, "client.key"), nil, false); err != nil {
		t.Fatal(err)
	}
	for k, v := range map[string]string{
		"XRAY_ENABLED": "yes", "HYSTERIA_ENABLED": "no", "SING_BOX_ENABLED": "no", "SERVICE_PORT": "5566",
		"XRAY_CONFIG_PATH": path, "XRAY_EXECUTABLE_PATH": binary, "XRAY_ASSETS_PATH": dir, "XRAY_LOCATION_ASSET": "",
		"AUTH_GENERATION_ALGORITHM": "xxh128", "SSL_CLIENT_CERT_FILE": trusted, "RUNTIME_CONFIG": runtime,
		"SSL_CERT_FILE": filepath.Join(dir, "server.cert"), "SSL_KEY_FILE": filepath.Join(dir, "server.key"),
	} {
		t.Setenv(k, v)
	}
	for _, test := range []struct {
		insecure, address string
		blocked           bool
	}{{"true", "0.0.0.0", true}, {"true", "127.0.0.1", true}, {"false", "0.0.0.0", false}} {
		t.Setenv("INSECURE", test.insecure)
		t.Setenv("SERVICE_ADDRESS", test.address)
		if err := Run(t.Context(), true, "test"); err != nil {
			t.Fatal(err)
		}
		config, err := os.ReadFile(runtime)
		if err != nil {
			t.Fatal(err)
		}
		if blocked := bytes.Contains(config, []byte(`"port":"5566"`)); blocked != test.blocked {
			t.Errorf("INSECURE=%s on %s: blocked=%t in %s", test.insecure, test.address, blocked, config)
		}
	}
}

func TestServerKeyGeneration(t *testing.T) {
	dir := t.TempDir()
	certPath, keyPath := filepath.Join(dir, "server.cert"), filepath.Join(dir, "server.key")
	if _, err := generateKeyPair(certPath, keyPath, nil, false); err != nil {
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
	if _, err := generateKeyPair(certPath, keyPath, nil, true); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(certPath); !os.IsNotExist(err) {
		t.Fatalf("preflight wrote server credentials: %v", err)
	}
	if _, err := generateKeyPair(certPath, keyPath, nil, false); err != nil {
		t.Fatal(err)
	}
	if restored, err := os.ReadFile(keyPath); err != nil || !bytes.Equal(original, restored) {
		t.Fatal("lost existing server private key")
	}
	if _, err := tls.LoadX509KeyPair(certPath, keyPath); err != nil {
		t.Fatal(err)
	}
}

func TestCertificateHosts(t *testing.T) {
	for value, want := range map[string][]string{
		"":                                      nil,
		" ":                                     nil,
		"node.example.com":                      {"node.example.com"},
		"Node-1.example, 192.0.2.1,2001:db8::1": {"Node-1.example", "192.0.2.1", "2001:db8::1"},
	} {
		if got, err := certificateHosts(value); err != nil || !slices.Equal(got, want) {
			t.Errorf("%q: got %q, %v", value, got, err)
		}
	}
	for _, invalid := range []string{
		"node.example.com:5566", "https://node.example.com", "192.0.2.1:5566", "[2001:db8::1]", "fe80::1%eth0",
		"192.0.2.256", "192.0.2", "192.0.2.0/24", "*.example.com", "-node.example", "node..example", "node.example.",
		"two names", "", "nöde.example", strings.Repeat("a", 64), strings.Repeat("a.", 127) + "a",
	} {
		_, err := certificateHosts("good.example," + invalid)
		if err == nil || !strings.Contains(err.Error(), "SSL_CERT_HOSTS") || !strings.Contains(err.Error(), fmt.Sprintf("%q", invalid)) {
			t.Errorf("%q: wrong or missing error: %v", invalid, err)
		}
	}
}

func TestServerCertificateHosts(t *testing.T) {
	dir := t.TempDir()
	certPath, keyPath, trusted := filepath.Join(dir, "server.cert"), filepath.Join(dir, "server.key"), filepath.Join(dir, "client.pem")
	if _, err := generateKeyPair(trusted, filepath.Join(dir, "client.key"), nil, false); err != nil {
		t.Fatal(err)
	}
	for k, v := range map[string]string{
		"INSECURE": "false", "SSL_CLIENT_CERT_FILE": trusted, "SSL_CERT_FILE": certPath, "SSL_KEY_FILE": keyPath,
	} {
		t.Setenv(k, v)
	}
	var logs bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	defer slog.SetDefault(previous)
	load := func(hosts string) (cert, key []byte, warning string) {
		t.Helper()
		logs.Reset()
		t.Setenv("SSL_CERT_HOSTS", hosts)
		if _, err := transport(false); err != nil {
			t.Fatal(err)
		}
		cert, err := os.ReadFile(certPath)
		if err != nil {
			t.Fatal(err)
		}
		key, err = os.ReadFile(keyPath)
		if err != nil {
			t.Fatal(err)
		}
		return cert, key, logs.String()
	}

	oldCert, oldKey, warning := load("")
	pair, err := tls.X509KeyPair(oldCert, oldKey)
	if err != nil || len(pair.Leaf.DNSNames)+len(pair.Leaf.IPAddresses) != 0 || warning != "" {
		t.Fatalf("certificate without the setting: names %v %v, log %q, error %v", pair.Leaf.DNSNames, pair.Leaf.IPAddresses, warning, err)
	}

	const hosts = "node.example.com,192.0.2.1,2001:db8::1"
	cert, key, warning := load(hosts)
	if !bytes.Equal(cert, oldCert) || !bytes.Equal(key, oldKey) {
		t.Fatal("the setting replaced an existing certificate or key")
	}
	if !strings.Contains(warning, "missing="+hosts) || !strings.Contains(warning, certPath) || !strings.Contains(warning, "move the file away") {
		t.Fatalf("unhelpful warning: %q", warning)
	}

	// The documented way to replace it keeps the key.
	if err := os.Remove(certPath); err != nil {
		t.Fatal(err)
	}
	cert, key, warning = load(hosts)
	if !bytes.Equal(key, oldKey) || warning != "" {
		t.Fatalf("new certificate: key kept=%t, log %q", bytes.Equal(key, oldKey), warning)
	}
	pair, err = tls.X509KeyPair(cert, key)
	if err != nil {
		t.Fatal(err)
	}
	if len(pair.Leaf.DNSNames) != 1 || len(pair.Leaf.IPAddresses) != 2 || len(missingHosts(pair.Leaf, strings.Split(hosts, ","))) != 0 {
		t.Fatalf("names in the new certificate: %v %v", pair.Leaf.DNSNames, pair.Leaf.IPAddresses)
	}
	if again, _, warning := load("node.example.com,other.example"); !bytes.Equal(again, cert) || !strings.Contains(warning, "missing=other.example") {
		t.Fatalf("partly matching certificate: kept=%t, log %q", bytes.Equal(again, cert), warning)
	}
}

func TestUnreadableTLSFiles(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root can read every file")
	}
	dir := t.TempDir()
	private := filepath.Join(dir, "private")
	if err := os.Mkdir(private, 0700); err != nil {
		t.Fatal(err)
	}
	certPath, keyPath, trusted := filepath.Join(dir, "server.cert"), filepath.Join(dir, "server.key"), filepath.Join(private, "client.pem")
	if _, err := generateKeyPair(certPath, keyPath, nil, false); err != nil {
		t.Fatal(err)
	}
	cert, err := os.ReadFile(certPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(trusted, cert, 0600); err != nil {
		t.Fatal(err)
	}
	for k, v := range map[string]string{
		"INSECURE": "false", "SSL_CERT_HOSTS": "", "SSL_CLIENT_CERT_FILE": trusted, "SSL_CERT_FILE": certPath, "SSL_KEY_FILE": keyPath,
	} {
		t.Setenv(k, v)
	}
	for _, test := range []struct {
		setting, locked, want string
		mode                  os.FileMode
	}{
		{"SSL_CLIENT_CERT_FILE", trusted, fmt.Sprintf("chown %d:%d %s ", os.Getuid(), os.Getgid(), trusted), 0600},
		{"SSL_KEY_FILE", keyPath, fmt.Sprintf("chown %d:%d %s ", os.Getuid(), os.Getgid(), keyPath), 0600},
		{"SSL_CLIENT_CERT_FILE", private, "cannot enter the directory", 0700},
	} {
		if err := os.Chmod(test.locked, 0); err != nil {
			t.Fatal(err)
		}
		_, err := transport(false)
		if chmodErr := os.Chmod(test.locked, test.mode); chmodErr != nil {
			t.Fatal(chmodErr)
		}
		if err == nil {
			t.Fatalf("read the locked %s", test.locked)
		}
		for _, want := range []string{test.setting, "permission denied", fmt.Sprintf("UID %d ", os.Getuid()), test.want} {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("%s locked: %q is not in the error: %v", test.locked, want, err)
			}
		}
	}
	if _, err := transport(false); err != nil {
		t.Fatal(err)
	}
}
