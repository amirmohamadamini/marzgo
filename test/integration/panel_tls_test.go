package integration

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha1"
	"crypto/tls"
	"crypto/x509"
	"encoding/asn1"
	"encoding/pem"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/status"

	"marzgo/internal/gen/panelpb"
	"marzgo/internal/transport/panel"
)

// The public template was issued by app.utils.crypto.generate_certificate
// at panel revision d3b25e23. Preserve its extensions and their criticality
// while giving each test its own identities and validity window.
func generatePanelCertificates(t *testing.T, dir string) {
	t.Helper()
	data, err := os.ReadFile("testdata/panel-cert.crt")
	if err != nil {
		t.Fatal(err)
	}
	block, _ := pem.Decode(data)
	if block == nil {
		t.Fatal("missing panel certificate")
	}
	profile, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		t.Fatal(err)
	}
	for _, ext := range profile.Extensions {
		if !ext.Id.Equal(asn1.ObjectIdentifier{2, 5, 29, 14}) { // Subject key ID is derived from each fresh key.
			profile.ExtraExtensions = append(profile.ExtraExtensions, ext)
		}
	}
	for _, prefix := range []string{"", "server-"} {
		key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		pub, err := key.PublicKey.Bytes()
		if err != nil {
			t.Fatal(err)
		}
		id := sha1.Sum(pub) // RFC 5280 subject key identifier, matching the panel.
		profile.SubjectKeyId = id[:]
		profile.PublicKey = &key.PublicKey
		profile.SerialNumber = nil // x509 generates a fresh random serial.
		profile.NotBefore = time.Now().Add(-time.Minute)
		profile.NotAfter = profile.NotBefore.Add(3650 * 24 * time.Hour)
		der, err := x509.CreateCertificate(rand.Reader, profile, profile, &key.PublicKey, key)
		if err != nil {
			t.Fatal(err)
		}
		private, err := x509.MarshalECPrivateKey(key)
		if err != nil {
			t.Fatal(err)
		}
		certName := "cert.pem"
		if prefix != "" {
			certName = "server.pem"
		}
		if err := os.WriteFile(filepath.Join(dir, certName), pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, prefix+"key.pem"), pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: private}), 0600); err != nil {
			t.Fatal(err)
		}
	}
}

func panelTLS(t *testing.T, dir string) grpc.ServerOption {
	t.Helper()
	generatePanelCertificates(t, dir)
	pair, err := tls.LoadX509KeyPair(filepath.Join(dir, "server.pem"), filepath.Join(dir, "server-key.pem"))
	if err != nil {
		t.Fatal(err)
	}
	pem, err := os.ReadFile(filepath.Join(dir, "cert.pem"))
	if err != nil {
		t.Fatal(err)
	}
	creds, err := panel.NewTLSCredentials(pair, pem)
	if err != nil {
		t.Fatal(err)
	}
	return grpc.Creds(creds)
}

// The panel generates certificates without a DNS/IP SAN. Pin the test
// server's exact certificate when exercising regular h2 gRPC clients.
func checkTLSClients(t *testing.T, address, dir string) {
	t.Helper()
	load := func(cert, key string) tls.Certificate {
		t.Helper()
		pair, err := tls.LoadX509KeyPair(filepath.Join(dir, cert), filepath.Join(dir, key))
		if err != nil {
			t.Fatal(err)
		}
		return pair
	}
	client := load("cert.pem", "key.pem")
	server := load("server.pem", "server-key.pem")
	for _, tc := range []struct {
		name     string
		identity *tls.Certificate
		want     codes.Code
	}{
		{"trusted", &client, codes.OK},
		{"untrusted", &server, codes.Unavailable},
		{"missing", &tls.Certificate{}, codes.Unavailable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := &tls.Config{
				MinVersion:         tls.VersionTLS12,
				InsecureSkipVerify: true, // VerifyConnection pins the ephemeral leaf below.
				VerifyConnection: func(cs tls.ConnectionState) error {
					if cs.NegotiatedProtocol != "h2" || !bytes.Equal(cs.PeerCertificates[0].Raw, server.Certificate[0]) {
						return errors.New("wrong server certificate or ALPN")
					}
					return nil
				},
				GetClientCertificate: func(*tls.CertificateRequestInfo) (*tls.Certificate, error) {
					return tc.identity, nil
				},
			}
			conn, err := grpc.NewClient(address, grpc.WithTransportCredentials(credentials.NewTLS(cfg)))
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close()
			ctx, cancel := context.WithTimeout(t.Context(), 4*time.Second)
			defer cancel()
			resp, err := panelpb.NewMarzServiceClient(conn).FetchBackends(ctx, &panelpb.Empty{})
			if status.Code(err) != tc.want {
				t.Fatalf("FetchBackends: got %v, want %s", err, tc.want)
			}
			if tc.want == codes.OK && len(resp.GetBackends()) != 1 {
				t.Fatal("missing Xray inventory")
			}
		})
	}
}
