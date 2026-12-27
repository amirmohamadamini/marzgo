package app

import (
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"io/fs"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

var (
	hostName = regexp.MustCompile(`^[a-zA-Z0-9_]([a-zA-Z0-9_-]{0,61}[a-zA-Z0-9_])?(\.[a-zA-Z0-9_]([a-zA-Z0-9_-]{0,61}[a-zA-Z0-9_])?)*$`)
	// A name that ends in a number is a mistyped IPv4 address.
	numericEnd = regexp.MustCompile(`(^|\.)[0-9]+$`)
)

// certificateHosts splits the DNS names and IP addresses of SSL_CERT_HOSTS.
func certificateHosts(value string) ([]string, error) {
	if strings.TrimSpace(value) == "" {
		return nil, nil
	}
	hosts := strings.Split(value, ",")
	for i, host := range hosts {
		host = strings.TrimSpace(host)
		if net.ParseIP(host) == nil && (len(host) > 253 || !hostName.MatchString(host) || numericEnd.MatchString(host)) {
			return nil, fmt.Errorf("SSL_CERT_HOSTS has an invalid entry %q: use comma-separated DNS names and IP addresses, without ports or wildcards", host)
		}
		hosts[i] = host
	}
	return hosts, nil
}

// missingHosts returns the hosts that a panel with NODE_TLS_CA_FILE would not
// accept for this certificate.
func missingHosts(cert *x509.Certificate, hosts []string) []string {
	var missing []string
	for _, host := range hosts {
		if cert.VerifyHostname(host) != nil {
			missing = append(missing, host)
		}
	}
	return missing
}

// explainUnreadable adds the cause and the fix when the node's user may not
// read a management TLS file. Other errors stay as they are.
func explainUnreadable(err error) error {
	var file *fs.PathError
	if !errors.Is(err, fs.ErrPermission) || !errors.As(err, &file) {
		return err
	}
	uid := os.Getuid()
	switch _, statErr := os.Stat(file.Path); {
	case statErr == nil:
		return fmt.Errorf("%w: the node runs as UID %d and cannot read this file. Run as root: chown %d:%d %s (in Docker, use the path on the host)", err, uid, uid, os.Getgid(), file.Path)
	case errors.Is(statErr, fs.ErrPermission):
		// Changing the owner of the file alone would not help.
		return fmt.Errorf("%w: the node runs as UID %d and cannot enter the directory of this file. Give that user access to the directory", err, uid)
	default:
		return err
	}
}

// Reuse a surviving private key. When only the certificate survives, publish
// its replacement after staging both files. Preflight stays read-only.
func generateKeyPair(certPath, keyPath string, hosts []string, check bool) (tls.Certificate, error) {
	if filepath.Clean(certPath) == filepath.Clean(keyPath) {
		return tls.Certificate{}, errors.New("SSL_CERT_FILE and SSL_KEY_FILE need distinct paths")
	}
	keyPEM, err := os.ReadFile(keyPath)
	newKey := errors.Is(err, os.ErrNotExist)
	var key crypto.Signer
	switch {
	case newKey:
		rsaKey, err := rsa.GenerateKey(rand.Reader, 4096)
		if err != nil {
			return tls.Certificate{}, err
		}
		key = rsaKey
		keyPEM = pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(rsaKey)})
	case err != nil:
		return tls.Certificate{}, err
	default:
		key, err = parseSigner(keyPEM)
		if err != nil {
			return tls.Certificate{}, err
		}
	}
	serial, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 128))
	if err != nil {
		return tls.Certificate{}, err
	}
	now := time.Now()
	template := &x509.Certificate{
		SerialNumber: serial, NotBefore: now, NotAfter: now.AddDate(10, 0, 0),
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	for _, host := range hosts {
		if ip := net.ParseIP(host); ip != nil {
			template.IPAddresses = append(template.IPAddresses, ip)
		} else {
			template.DNSNames = append(template.DNSNames, host)
		}
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, key.Public(), key)
	if err != nil {
		return tls.Certificate{}, err
	}
	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	pair, err := tls.X509KeyPair(certPEM, keyPEM)
	if err != nil || check {
		return pair, err
	}
	certTemp, err := stagePEM(certPath, certPEM)
	if err != nil {
		return tls.Certificate{}, err
	}
	defer os.Remove(certTemp)
	if newKey {
		keyTemp, err := stagePEM(keyPath, keyPEM)
		if err != nil {
			return tls.Certificate{}, err
		}
		defer os.Remove(keyTemp)
		// Do not clobber a key installed since the initial read.
		if err := os.Link(keyTemp, keyPath); err != nil {
			return tls.Certificate{}, err
		}
	}
	if err := os.Rename(certTemp, certPath); err != nil {
		if newKey {
			_ = os.Remove(keyPath)
		}
		return tls.Certificate{}, err
	}
	return pair, nil
}

func parseSigner(data []byte) (crypto.Signer, error) {
	block, _ := pem.Decode(data)
	if block != nil {
		if key, err := x509.ParsePKCS1PrivateKey(block.Bytes); err == nil {
			return key, nil
		}
		if key, err := x509.ParseECPrivateKey(block.Bytes); err == nil {
			return key, nil
		}
		key, _ := x509.ParsePKCS8PrivateKey(block.Bytes)
		if signer, ok := key.(crypto.Signer); ok {
			return signer, nil
		}
	}
	return nil, errors.New("invalid existing server private key")
}

func stagePEM(path string, data []byte) (string, error) {
	f, err := os.CreateTemp(filepath.Dir(path), ".marzgo-pem-*")
	if err != nil {
		return "", err
	}
	_, err = f.Write(data)
	if err = errors.Join(err, f.Close()); err != nil {
		os.Remove(f.Name())
		return "", err
	}
	return f.Name(), nil
}
