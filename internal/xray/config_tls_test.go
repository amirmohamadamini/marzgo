package xray

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func serverPair(t *testing.T, serial int64) ([]byte, []byte) {
	t.Helper()
	pub, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{
		SerialNumber: big.NewInt(serial), DNSNames: []string{"node.test"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
	}
	certDER, err := x509.CreateCertificate(rand.Reader, template, template, pub, key)
	if err != nil {
		t.Fatal(err)
	}
	keyDER, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: certDER}),
		pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER})
}

func TestTLSPreflight(t *testing.T) {
	cert, key := serverPair(t, 1)
	_, other := serverPair(t, 2)
	for _, tc := range []struct {
		name string
		pair map[string]any
		ok   bool
	}{
		{"valid verification authority", map[string]any{"certificate": []string{string(cert)}, "usage": "verify"}, true},
		{"invalid verification authority", map[string]any{"certificate": []string{"invalid"}, "usage": "verify"}, false},
		{"valid inline", map[string]any{"certificate": []string{string(cert)}, "key": strings.Split(string(key), "\n")}, true},
		{"mismatched inline", map[string]any{"certificate": []string{string(cert)}, "key": []string{string(other)}}, false},
		{"malformed inline", map[string]any{"certificate": []string{string(cert)}, "key": []string{"secret sentinel"}}, false},
		{"missing file", map[string]any{"certificateFile": filepath.Join(t.TempDir(), "secret sentinel"), "keyFile": "/missing-key"}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pair, err := json.Marshal(tc.pair)
			if err != nil {
				t.Fatal(err)
			}
			source := fmt.Sprintf(`{"inbounds":[{"streamSettings":{"security":"tls","tlsSettings":{"certificates":[%s]}}}]}`, pair)
			cfg, err := runtimeConfig([]byte(source), "/tmp/test/api.sock")
			if err != nil {
				t.Fatal(err)
			}
			err = snapshotTLS(cfg, nil, make(map[string]os.FileInfo))
			if (err == nil) != tc.ok || err != nil && (strings.Contains(err.Error(), "secret sentinel") || strings.Contains(err.Error(), "PRIVATE KEY")) {
				t.Fatal("incorrect TLS preflight result or sensitive diagnostic")
			}
		})
	}
}

func TestManagedTLSRotation(t *testing.T) {
	bin := os.Getenv("XRAY_BIN")
	if bin == "" {
		t.Skip("set XRAY_BIN for certificate rotation tests")
	}
	dir := t.TempDir()
	t.Chdir(dir)
	certPath, keyPath := filepath.Join(dir, "cert.pem"), filepath.Join(dir, "key.pem")
	firstCert, firstKey := serverPair(t, 1)
	nextCert, nextKey := serverPair(t, 2)
	write := func(path string, data []byte) {
		t.Helper()
		if err := os.WriteFile(path, data, 0600); err != nil {
			t.Fatal(err)
		}
	}
	write(certPath, firstCert)
	write(keyPath, firstKey)
	listeners := make([]net.Listener, 2)
	for i := range listeners {
		l, err := net.Listen("tcp4", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		listeners[i] = l
		defer l.Close()
	}
	api, address := filepath.Join(dir, "api.sock"), listeners[1].Addr().String()
	source := fmt.Sprintf(`{"inbounds":[{"tag":"vpn","protocol":"vless","listen":"127.0.0.1","port":%d,"settings":{"decryption":"none"},"streamSettings":{"security":"tls","tlsSettings":{"certificates":[{"certificateFile":%q,"keyFile":%q}]}}}]}`, listeners[1].Addr().(*net.TCPAddr).Port, filepath.Base(certPath), filepath.Base(keyPath))
	path := filepath.Join(dir, "core.json")
	write(path, []byte(source))
	for _, l := range listeners {
		l.Close()
	}
	m, err := StartManaged(t.Context(), bin, path, api, "plain", "")
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	roots := x509.NewCertPool()
	roots.AppendCertsFromPEM(firstCert)
	roots.AppendCertsFromPEM(nextCert)
	check := func(want []byte) {
		t.Helper()
		conn, err := tls.DialWithDialer(&net.Dialer{Timeout: 2 * time.Second}, "tcp", address, &tls.Config{RootCAs: roots, ServerName: "node.test"})
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
		block, _ := pem.Decode(want)
		if !bytes.Equal(conn.ConnectionState().PeerCertificates[0].Raw, block.Bytes) {
			t.Fatal("Xray served the wrong certificate generation")
		}
	}
	check(firstCert)
	if m.CertificatesChanged() {
		t.Fatal("unchanged startup pair reported as rotated")
	}
	write(certPath, nextCert)
	if !m.CertificatesChanged() {
		t.Fatal("certificate rotation missed")
	}
	oldProcess := m.process
	if err := m.Restart(t.Context(), "", func([]string) error { t.Fatal("replayed with a mismatched pair"); return nil }); err == nil || oldProcess != m.process {
		t.Fatal("mismatched rotation replaced the active generation")
	}
	check(firstCert)
	write(keyPath, nextKey)
	// The candidate serves the new certificate, then a replay fault must
	// restore the old one even though its files have already been replaced.
	failReplay := errors.New("injected replay failure")
	firstReplay := true
	err = m.Restart(t.Context(), "", func([]string) error {
		if firstReplay {
			firstReplay = false
			check(nextCert)
			return failReplay
		}
		return nil
	})
	if !errors.Is(err, failReplay) {
		t.Fatalf("replay failure: %v", err)
	}
	check(firstCert)
	if err := m.Restart(t.Context(), "", func([]string) error { return nil }); err != nil {
		t.Fatal(err)
	}
	check(nextCert)
	if m.CertificatesChanged() {
		t.Fatal("committed rotation still pending")
	}
	if m.Config() != source {
		t.Fatal("rotation replaced source file paths with runtime key material")
	}
}

func TestWebSocketTLSALPN(t *testing.T) {
	for _, tc := range []struct {
		alpn any
		ok   bool
	}{
		{nil, true}, {[]any{}, true}, {[]any{"http/1.1", "h2"}, true}, {"http/1.1", true},
		{[]any{"h2", "http/1.1"}, false}, {[]any{"h3"}, false}, {[]any{false}, false},
	} {
		cfg := map[string]any{"alpn": tc.alpn}
		err := websocketTLS(map[string]any{"network": "tcp", "method": "websocket"}, cfg)
		if (err == nil) != tc.ok {
			t.Errorf("alpn %v: %v", tc.alpn, err)
		}
		if tc.alpn == nil && !slices.Equal(cfg["alpn"].([]string), []string{"http/1.1"}) {
			t.Fatal(cfg)
		}
	}
}
