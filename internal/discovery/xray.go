// Package discovery builds the metadata the panel stores for subscriptions.
package discovery

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net/netip"
	"slices"
	"strings"

	"marzgo/internal/panel/wire"
)

// Xray describes the complete plain TCP VLESS profile supported by the Go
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
	header, err := tcpHeader(in)
	if err != nil {
		return nil, err
	}
	// The legacy XrayConfig._resolve_inbounds publishes explicit nulls and
	// empty arrays. The source settings, including client data, are private.
	config, err := json.Marshal(map[string]any{
		"tag": tag, "protocol": "vless", "port": port, "network": "tcp",
		"tls": "none", "sni": []string{}, "host": []string{}, "path": nil,
		"header_type": header, "flow": nil, "is_fallback": false,
	})
	if err != nil {
		return nil, err
	}
	data := string(config)
	return &wire.Inbound{Tag: tag, Config: &data}, nil
}

func tcpHeader(in map[string]any) (any, error) {
	stream, err := object(in, "streamSettings", "network", "security", "tcpSettings", "rawSettings")
	if err != nil {
		return nil, err
	}
	network := "tcp"
	if value, exists := stream["network"]; exists {
		network, _ = value.(string)
	}
	if network != "tcp" && network != "raw" {
		return nil, errors.New("only TCP/raw transport is supported")
	}
	if security, exists := stream["security"]; exists && security != "none" {
		return nil, errors.New("only stream security none is supported")
	}
	for _, key := range []string{"tcpSettings", "rawSettings"} {
		if _, exists := stream[key]; exists && key != network+"Settings" {
			return nil, fmt.Errorf("unexpected %s for network %s", key, network)
		}
	}
	tcp, err := object(stream, network+"Settings", "header")
	if err != nil {
		return nil, err
	}
	header, err := object(tcp, "header", "type")
	if err != nil {
		return nil, err
	}
	if value, exists := header["type"]; exists && value != "none" {
		return nil, errors.New("only TCP header type none is supported")
	}
	return header["type"], nil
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
