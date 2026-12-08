package xray

import (
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"

	"marzgo/internal/domain"
	"marzgo/internal/service/discovery"
)

// Freeze valid PEM pairs for this Xray generation. File rotation between
// preflight and launch cannot change the tested bytes or break rollback.
func snapshotTLS(fields map[string]any, profiles map[string]domain.AccountProfile, files map[string]tlsFileState) error {
	contents := make(map[string][]byte)
	inbounds, _ := fields["inbounds"].([]any)
	for i, value := range inbounds {
		in, _ := value.(map[string]any)
		stream, _ := in["streamSettings"].(map[string]any)
		if stream["security"] != "tls" {
			continue
		}
		settings, _ := stream["tlsSettings"].(map[string]any)
		certs, _ := settings["certificates"].([]any)
		if len(certs) == 0 {
			return fmt.Errorf("Xray inbounds[%d]: server TLS requires certificates", i)
		}
		tag, _ := in["tag"].(string)
		if _, managed := profiles[tag]; managed {
			if err := websocketTLS(stream, settings); err != nil {
				return fmt.Errorf("Xray inbounds[%d]: %w", i, err)
			}
		}
		for j, value := range certs {
			cert, _ := value.(map[string]any)
			certPEM, err := readPEM(cert, "certificate", files, contents)
			if err != nil {
				return fmt.Errorf("Xray inbounds[%d] certificate[%d]: %w", i, j, err)
			}
			delete(cert, "certificateFile")
			cert["certificate"] = strings.Split(string(certPEM), "\n")
			usage, _ := cert["usage"].(string)
			if strings.EqualFold(usage, "verify") && cert["key"] == nil && cert["keyFile"] == nil {
				if !x509.NewCertPool().AppendCertsFromPEM(certPEM) {
					return fmt.Errorf("Xray inbounds[%d] certificate[%d]: invalid verification certificate", i, j)
				}
				continue
			}
			keyPEM, err := readPEM(cert, "key", files, contents)
			if err != nil {
				return fmt.Errorf("Xray inbounds[%d] certificate[%d]: %w", i, j, err)
			}
			if _, err := tls.X509KeyPair(certPEM, keyPEM); err != nil {
				return fmt.Errorf("Xray inbounds[%d] certificate[%d]: invalid TLS certificate and key pair", i, j)
			}
			delete(cert, "keyFile")
			cert["key"] = strings.Split(string(keyPEM), "\n")
		}
	}
	return nil
}

// The unchanged panel offers h2 first. A WebSocket upgrade requires HTTP/1.1.
func websocketTLS(stream, settings map[string]any) error {
	network, _ := stream["method"].(string)
	if network == "" {
		network, _ = stream["network"].(string)
	}
	if !strings.EqualFold(network, "ws") && !strings.EqualFold(network, "websocket") {
		return nil
	}
	if err := discovery.CanonicalKeys(settings, "alpn"); err != nil {
		return err
	}
	var protocols []string
	switch value := settings["alpn"].(type) {
	case nil:
	case string:
		protocols = strings.Split(value, ",")
	case []any:
		for _, token := range value {
			name, ok := token.(string)
			if !ok {
				return errors.New("invalid WebSocket TLS ALPN")
			}
			protocols = append(protocols, name)
		}
	default:
		return errors.New("invalid WebSocket TLS ALPN")
	}
	if len(protocols) == 0 {
		settings["alpn"] = []string{"http/1.1"}
		return nil
	}
	for _, protocol := range protocols {
		switch protocol {
		case "http/1.1":
			return nil
		case "h2":
			return errors.New("WebSocket TLS requires http/1.1 before h2 in alpn")
		}
	}
	return errors.New("WebSocket TLS requires http/1.1 in alpn")
}

func readPEM(cert map[string]any, field string, files map[string]tlsFileState, contents map[string][]byte) ([]byte, error) {
	if path, exists := cert[field+"File"]; exists {
		name, _ := path.(string)
		if name == "" {
			return nil, fmt.Errorf("TLS %sFile must be a path", field)
		}
		if data, ok := contents[name]; ok {
			return data, nil
		}
		data, state, err := readTLSFile(name)
		if err != nil {
			return nil, fmt.Errorf("TLS %sFile: %w", field, err)
		}
		files[name], contents[name] = state, data
		return data, nil
	}
	lines, ok := cert[field].([]any)
	if !ok || len(lines) == 0 {
		return nil, errors.New("missing TLS PEM data")
	}
	var pem strings.Builder
	for _, value := range lines {
		line, ok := value.(string)
		if !ok {
			return nil, errors.New("invalid TLS PEM line")
		}
		pem.WriteString(line)
		pem.WriteByte('\n')
	}
	return []byte(pem.String()), nil
}

type tlsFileState struct {
	info   os.FileInfo
	digest [sha256.Size]byte
}

func readTLSFile(path string) ([]byte, tlsFileState, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, tlsFileState{}, errors.New("cannot open file")
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return nil, tlsFileState{}, errors.New("cannot stat file")
	}
	data, err := io.ReadAll(f)
	if err != nil {
		return nil, tlsFileState{}, errors.New("cannot read file")
	}
	return data, tlsFileState{info: info, digest: sha256.Sum256(data)}, nil
}

func (m *Managed) CertificatesChanged() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	for path, old := range m.generation.certFiles {
		info, err := os.Stat(path)
		if err != nil {
			return true
		}
		if info.Size() == old.info.Size() && info.ModTime().Equal(old.info.ModTime()) && os.SameFile(info, old.info) {
			continue
		}
		_, current, err := readTLSFile(path)
		if err != nil || current.digest != old.digest {
			return true
		}
		m.generation.certFiles[path] = current
	}
	return false
}
