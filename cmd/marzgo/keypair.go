package main

import (
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"math/big"
	"os"
	"path/filepath"
	"time"
)

// Reuse a surviving private key. When only the certificate survives, publish
// its replacement after staging both files. Preflight stays read-only.
func generateKeyPair(certPath, keyPath string, check bool) (tls.Certificate, error) {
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
