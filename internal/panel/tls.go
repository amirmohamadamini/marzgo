package panel

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"net"
	"slices"

	"google.golang.org/grpc/credentials"
)

type panelTLS struct {
	config *tls.Config
}

// NewTLSCredentials creates server credentials for the panel's TLS transport.
// Its grpclib client sends HTTP/2 directly without advertising ALPN.
func NewTLSCredentials(server tls.Certificate, trusted []byte) (credentials.TransportCredentials, error) {
	if len(server.Certificate) == 0 || server.PrivateKey == nil {
		return nil, errors.New("missing panel server certificate or key")
	}
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(trusted) {
		return nil, errors.New("missing trusted panel certificate")
	}
	return &panelTLS{config: &tls.Config{
		Certificates: []tls.Certificate{server},
		ClientAuth:   tls.RequireAndVerifyClientCert,
		ClientCAs:    roots,
		MinVersion:   tls.VersionTLS12,
		CipherSuites: []uint16{
			tls.TLS_ECDHE_ECDSA_WITH_AES_128_GCM_SHA256,
			tls.TLS_ECDHE_RSA_WITH_AES_128_GCM_SHA256,
			tls.TLS_ECDHE_ECDSA_WITH_AES_256_GCM_SHA384,
			tls.TLS_ECDHE_RSA_WITH_AES_256_GCM_SHA384,
			tls.TLS_ECDHE_ECDSA_WITH_CHACHA20_POLY1305_SHA256,
			tls.TLS_ECDHE_RSA_WITH_CHACHA20_POLY1305_SHA256,
		},
		NextProtos: []string{"h2"},
		GetConfigForClient: func(hello *tls.ClientHelloInfo) (*tls.Config, error) {
			if len(hello.SupportedProtos) != 0 && !slices.Contains(hello.SupportedProtos, "h2") {
				return nil, errors.New("panel requires HTTP/2")
			}
			return nil, nil
		},
	}}, nil
}

func (p *panelTLS) ServerHandshake(raw net.Conn) (net.Conn, credentials.AuthInfo, error) {
	conn := tls.Server(raw, p.config)
	if err := conn.Handshake(); err != nil {
		conn.Close()
		return nil, nil, err
	}
	return conn, credentials.TLSInfo{
		State:          conn.ConnectionState(),
		CommonAuthInfo: credentials.CommonAuthInfo{SecurityLevel: credentials.PrivacyAndIntegrity},
	}, nil
}

func (*panelTLS) Info() credentials.ProtocolInfo {
	return credentials.ProtocolInfo{SecurityProtocol: "tls", SecurityVersion: "1.2"}
}

func (p *panelTLS) Clone() credentials.TransportCredentials {
	return &panelTLS{config: p.config.Clone()}
}

func (*panelTLS) ClientHandshake(context.Context, string, net.Conn) (net.Conn, credentials.AuthInfo, error) {
	return nil, nil, errors.New("panel server credentials cannot initiate connections")
}

func (*panelTLS) OverrideServerName(string) error {
	return errors.New("panel server credentials cannot override the client server name")
}
