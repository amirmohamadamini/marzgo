// Package discovery builds the metadata the panel stores for subscriptions.
package discovery

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net/netip"
	"net/url"
	"path/filepath"
	"slices"
	"strings"

	"marzgo/internal/panel/wire"
)

// Xray describes the complete VLESS inventory supported by the Go
// node. Returning a partial inventory could delete the omitted tags' hosts.
func Xray(source []byte, version string) (*wire.Backend, map[string]string, error) {
	var config map[string]json.RawMessage
	if err := json.Unmarshal(source, &config); err != nil {
		return nil, nil, fmt.Errorf("Xray source: %w", err)
	}
	for key := range config {
		if key != "inbounds" && strings.EqualFold(key, "inbounds") {
			return nil, nil, errors.New("use canonical Xray key inbounds")
		}
	}
	var inbounds []map[string]any
	decoder := json.NewDecoder(bytes.NewReader(config["inbounds"]))
	decoder.UseNumber()
	if err := decoder.Decode(&inbounds); err != nil || len(inbounds) == 0 {
		return nil, nil, errors.New("expected a nonempty Xray inbounds array")
	}
	kind := "xray"
	backend := &wire.Backend{Name: kind, Type: &kind}
	if version != "" {
		backend.Version = &version
	}
	flows := make(map[string]string, len(inbounds))
	for index, in := range inbounds {
		entry, err := vless(in)
		if err != nil {
			return nil, nil, fmt.Errorf("Xray inbounds[%d]: %w", index, err)
		}
		if _, duplicate := flows[entry.Tag]; duplicate {
			return nil, nil, fmt.Errorf("duplicate Xray inbound tag %q", entry.Tag)
		}
		backend.Inbounds = append(backend.Inbounds, entry)
		flows[entry.Tag] = ""
	}
	return backend, flows, nil
}

func vless(in map[string]any) (*wire.Inbound, error) {
	if err := only(in, "tag", "protocol", "port", "listen", "settings", "streamSettings", "sniffing"); err != nil {
		return nil, err
	}
	tag, _ := in["tag"].(string)
	if tag == "" || in["protocol"] != "vless" {
		return nil, errors.New("expected a tagged VLESS inbound")
	}
	number, _ := in["port"].(json.Number)
	port, err := number.Int64()
	if err != nil || port < 1 || port > 65535 {
		return nil, errors.New("expected a single numeric TCP port between 1 and 65535")
	}
	if listen, exists := in["listen"]; exists {
		address, _ := listen.(string)
		if _, err := netip.ParseAddr(address); err != nil {
			return nil, errors.New("listen must be an IP address")
		}
	}
	settings, err := object(in, "settings", "clients", "users", "decryption")
	if err != nil {
		return nil, err
	}
	if settings["decryption"] != "none" {
		return nil, errors.New("expected VLESS decryption none")
	}
	for _, key := range []string{"clients", "users"} {
		if value, exists := settings[key]; exists {
			if accounts, ok := value.([]any); !ok || len(accounts) != 0 {
				return nil, fmt.Errorf("VLESS settings.%s must be an empty array", key)
			}
		}
	}
	// The Python resolver publishes explicit nulls and empty arrays. Only
	// subscription fields belong in the panel inventory.
	fields := map[string]any{
		"tag": tag, "protocol": "vless", "port": port, "network": "tcp",
		"tls": "none", "sni": []string{}, "host": []string{}, "path": nil,
		"header_type": nil, "flow": nil, "is_fallback": false,
	}
	if err := streamFields(in, fields); err != nil {
		return nil, err
	}
	config, err := json.Marshal(fields)
	if err != nil {
		return nil, err
	}
	data := string(config)
	return &wire.Inbound{Tag: tag, Config: &data}, nil
}

func streamFields(in, fields map[string]any) error {
	stream, err := object(in, "streamSettings", "network", "security", "tcpSettings", "rawSettings", "wsSettings", "tlsSettings")
	if err != nil {
		return err
	}
	network := "tcp"
	if value, exists := stream["network"]; exists {
		network, _ = value.(string)
	}
	if network != "tcp" && network != "raw" && network != "ws" {
		return errors.New("expected TCP/raw or WebSocket transport")
	}
	security, specified := stream["security"]
	switch {
	case security == "tls":
		if err := serverTLS(stream, network); err != nil {
			return err
		}
		fields["tls"] = "tls"
	case !specified || security == "none":
		if _, exists := stream["tlsSettings"]; exists {
			return errors.New("tlsSettings requires stream security tls")
		}
	default:
		return errors.New("expected stream security none or tls")
	}
	for _, key := range []string{"tcpSettings", "rawSettings", "wsSettings"} {
		if _, exists := stream[key]; exists && key != network+"Settings" {
			return fmt.Errorf("unexpected %s for network %s", key, network)
		}
	}
	if network == "ws" {
		ws, err := object(stream, "wsSettings", "path", "host")
		if err != nil {
			return err
		}
		// Python reports a string, but the panel chooses a random element
		// of host. A nonempty string generates a single-character Host.
		if value, exists := ws["host"]; exists && value != "" {
			return errors.New("custom WebSocket host is unsupported")
		}
		if value, exists := ws["path"]; exists {
			path, ok := value.(string)
			if !ok || path != "" && (!strings.HasPrefix(path, "/") || (&url.URL{Path: path}).EscapedPath() != path) {
				return errors.New("expected a plain WebSocket path")
			}
		}
		fields["network"], fields["host"], fields["path"] = "ws", ws["host"], ws["path"]
		return nil
	}
	tcp, err := object(stream, network+"Settings", "header")
	if err != nil {
		return err
	}
	header, err := object(tcp, "header", "type")
	if err != nil {
		return err
	}
	if value, exists := header["type"]; exists && value != "none" {
		return errors.New("only TCP header type none is supported")
	}
	fields["header_type"] = header["type"]
	return nil
}

// Discovery checks the shape without reading or reporting key material.
// Managed preflight checks the actual certificate and key before launch.
func serverTLS(stream map[string]any, network string) error {
	allowed := []string{"certificates", "serverName"}
	if network == "ws" {
		allowed = append(allowed, "alpn")
	}
	settings, err := object(stream, "tlsSettings", allowed...)
	if err != nil {
		return err
	}
	if network == "ws" {
		// The default panel subscription offers h2 first. A WebSocket
		// upgrade needs HTTP/1.1 on the negotiated connection.
		alpn, _ := settings["alpn"].([]any)
		if len(alpn) != 1 || alpn[0] != "http/1.1" {
			return errors.New(`WebSocket TLS requires tlsSettings.alpn ["http/1.1"]`)
		}
	}
	if value, exists := settings["serverName"]; exists {
		if _, ok := value.(string); !ok {
			return errors.New("tlsSettings.serverName must be a string")
		}
	}
	certs, ok := settings["certificates"].([]any)
	if !ok || len(certs) == 0 {
		return errors.New("server TLS requires certificates")
	}
	for _, value := range certs {
		cert, ok := value.(map[string]any)
		if !ok {
			return errors.New("expected a TLS certificate object")
		}
		if err := only(cert, "certificateFile", "keyFile", "certificate", "key"); err != nil {
			return err
		}
		if len(cert) != 2 {
			return errors.New("expected a TLS certificate and key pair")
		}
		if path, exists := cert["certificateFile"]; exists {
			certPath, _ := path.(string)
			keyPath, _ := cert["keyFile"].(string)
			if !filepath.IsAbs(certPath) || !filepath.IsAbs(keyPath) {
				return errors.New("TLS certificateFile and keyFile must be absolute paths")
			}
			continue
		}
		for _, key := range []string{"certificate", "key"} {
			lines, ok := cert[key].([]any)
			if !ok || len(lines) == 0 {
				return errors.New("expected a TLS file pair or inline PEM pair")
			}
			for _, line := range lines {
				if _, ok := line.(string); !ok {
					return errors.New("inline PEM lines must be strings")
				}
			}
		}
	}
	return nil
}

func object(parent map[string]any, key string, fields ...string) (map[string]any, error) {
	value, exists := parent[key]
	if !exists {
		return nil, nil
	}
	obj, ok := value.(map[string]any)
	if !ok {
		return nil, fmt.Errorf("%s must be an object", key)
	}
	if err := only(obj, fields...); err != nil {
		return nil, fmt.Errorf("%s: %w", key, err)
	}
	return obj, nil
}

func only(obj map[string]any, fields ...string) error {
	for field := range obj {
		if !slices.Contains(fields, field) {
			return fmt.Errorf("unsupported field %q", field)
		}
	}
	return nil
}
