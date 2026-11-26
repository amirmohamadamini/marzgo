package xray

import (
	"crypto/tls"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// Freeze valid PEM pairs for this Xray generation. File rotation between
// preflight and launch cannot change the tested bytes or break rollback.
func snapshotTLS(fields map[string]any) error {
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
		for j, value := range certs {
			cert, _ := value.(map[string]any)
			certPEM, err := readPEM(cert, "certificate")
			if err != nil {
				return fmt.Errorf("Xray inbounds[%d] certificate[%d]: %w", i, j, err)
			}
			keyPEM, err := readPEM(cert, "key")
			if err != nil {
				return fmt.Errorf("Xray inbounds[%d] certificate[%d]: %w", i, j, err)
			}
			if _, err := tls.X509KeyPair(certPEM, keyPEM); err != nil {
				return fmt.Errorf("Xray inbounds[%d] certificate[%d]: invalid TLS certificate and key pair", i, j)
			}
			delete(cert, "certificateFile")
			delete(cert, "keyFile")
			cert["certificate"] = strings.Split(string(certPEM), "\n")
			cert["key"] = strings.Split(string(keyPEM), "\n")
		}
	}
	return nil
}

func readPEM(cert map[string]any, field string) ([]byte, error) {
	if path, exists := cert[field+"File"]; exists {
		name, _ := path.(string)
		if !filepath.IsAbs(name) {
			return nil, fmt.Errorf("TLS %sFile must be an absolute path", field)
		}
		data, err := os.ReadFile(name)
		if err != nil {
			return nil, fmt.Errorf("cannot read TLS %sFile", field)
		}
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
