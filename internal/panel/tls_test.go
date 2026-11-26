package panel

import (
	"crypto/ed25519"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"math/big"
	"net"
	"testing"
	"time"

	"google.golang.org/grpc/credentials"
)

// Match the panel's directly trusted self-signed credential.
func panelTestCert(t *testing.T) (tls.Certificate, []byte) {
	t.Helper()
	pub, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{
		SerialNumber: big.NewInt(1), DNSNames: []string{"panel.test"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
	}
	raw, err := x509.CreateCertificate(rand.Reader, template, template, pub, key)
	if err != nil {
		t.Fatal(err)
	}
	return tls.Certificate{Certificate: [][]byte{raw}, PrivateKey: key}, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: raw})
}

func TestPanelTLS(t *testing.T) {
	server, serverPEM := panelTestCert(t)
	trusted, trustedPEM := panelTestCert(t)
	untrusted, _ := panelTestCert(t)
	c, err := NewTLSCredentials(server, trustedPEM)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := NewTLSCredentials(server, nil); err == nil {
		t.Fatal("accepted missing client trust")
	}
	for _, tc := range []struct {
		name string
		cert *tls.Certificate
		alpn []string
		ok   bool
	}{
		{"legacy", &trusted, nil, true},
		{"h2", &trusted, []string{"h2"}, true},
		{"http1", &trusted, []string{"http/1.1"}, false},
		{"missing", nil, nil, false},
		{"untrusted", &untrusted, nil, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			serverConn, clientConn := net.Pipe()
			defer clientConn.Close()
			deadline := time.Now().Add(3 * time.Second)
			serverConn.SetDeadline(deadline)
			clientConn.SetDeadline(deadline)
			result := make(chan error, 1)
			go func() {
				conn, info, err := c.Clone().ServerHandshake(serverConn)
				if err == nil {
					state, ok := info.(credentials.TLSInfo)
					if !ok || len(state.State.VerifiedChains) == 0 || state.SecurityLevel != credentials.PrivacyAndIntegrity {
						t.Errorf("unexpected TLS auth info %v", info)
					}
					conn.Write([]byte{1})
				}
				serverConn.Close()
				result <- err
			}()
			roots := x509.NewCertPool()
			roots.AppendCertsFromPEM(serverPEM)
			cfg := &tls.Config{RootCAs: roots, ServerName: "panel.test", NextProtos: tc.alpn}
			if tc.cert != nil {
				cfg.Certificates = []tls.Certificate{*tc.cert}
			}
			conn := tls.Client(clientConn, cfg)
			var one [1]byte
			_, clientErr := conn.Read(one[:])
			serverErr := <-result
			if (serverErr == nil) != tc.ok || (clientErr == nil) != tc.ok {
				t.Fatalf("server error %v, client error %v, want success %t", serverErr, clientErr, tc.ok)
			}
			if tc.ok && ((len(tc.alpn) == 0 && conn.ConnectionState().NegotiatedProtocol != "") || (len(tc.alpn) > 0 && conn.ConnectionState().NegotiatedProtocol != "h2")) {
				t.Fatal("unexpected negotiated ALPN", conn.ConnectionState().NegotiatedProtocol)
			}
		})
	}
}
