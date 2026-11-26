package integration

import (
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/status"

	"marzgo/internal/panel"
	"marzgo/internal/panel/wire"
)

// PANEL_ROOT must contain the upstream Marzneshin app; PANEL_PYTHON must have
// its Python dependencies. Generate credentials with the panel's own code.
func generatePanelCertificates(t *testing.T, python, root, dir string) {
	t.Helper()
	generate := exec.CommandContext(t.Context(), python, "-c", `
from app.utils.crypto import generate_certificate
from pathlib import Path
import sys
out = Path(sys.argv[1])
for key, cert in [("key.pem", "cert.pem"), ("server-key.pem", "server.pem")]:
    pair = generate_certificate()
    (out / key).write_text(pair["key"])
    (out / cert).write_text(pair["cert"])
`, dir)
	generate.Dir = root
	if out, err := generate.CombinedOutput(); err != nil {
		t.Fatalf("generating test certificates: %v\n%s", err, out)
	}
}

func panelTLS(t *testing.T, python, root, dir string) grpc.ServerOption {
	t.Helper()
	generatePanelCertificates(t, python, root, dir)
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
			resp, err := wire.NewMarzServiceClient(conn).FetchBackends(ctx, &wire.Empty{})
			if status.Code(err) != tc.want {
				t.Fatalf("FetchBackends: got %v, want %s", err, tc.want)
			}
			if tc.want == codes.OK && len(resp.GetBackends()) != 1 {
				t.Fatal("missing Xray inventory")
			}
		})
	}
}
