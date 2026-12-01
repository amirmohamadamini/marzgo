package xray

import (
	"errors"
	"fmt"
	"net/netip"
	"path/filepath"
	"slices"
	"strings"

	"marzgo/internal/discovery"
)

// runtimeConfig adds the private management listener and traffic counters to
// the process config. The panel continues to read and edit the original bytes.
func runtimeConfig(source []byte, address string) (map[string]any, error) {
	if !filepath.IsAbs(address) || strings.ContainsAny(address, ",\x00") {
		return nil, errors.New("Xray management requires an absolute Unix socket path")
	}
	cfg, err := discovery.DecodeSource(source)
	if err != nil {
		return nil, err
	}
	// Xray binds JSON fields case-insensitively. Avoid applying overrides or
	// validating inventory against a different field than the daemon uses.
	if err := requireSpelling(cfg, "inbounds"); err != nil {
		return nil, err
	}
	api, err := configObject(cfg, "api")
	if err != nil {
		return nil, err
	}
	if err := requireSpelling(api, "listen", "tag", "services"); err != nil {
		return nil, err
	}
	// Accept legacy loopback settings in the saved source during migration.
	// The supervised process always receives our private socket instead.
	if listen, exists := api["listen"]; exists {
		value, ok := listen.(string)
		endpoint, err := netip.ParseAddrPort(value)
		if !ok || err != nil || !endpoint.Addr().IsLoopback() || endpoint.Port() == 0 {
			return nil, errors.New("unsupported Xray api.listen; remove it from the source")
		}
	}
	api["listen"] = address
	if _, exists := api["tag"]; !exists {
		api["tag"] = "API"
	}
	services, ok := api["services"].([]any)
	if api["services"] != nil && !ok {
		return nil, errors.New("Xray api.services must be an array")
	}
	for _, service := range services {
		if _, ok := service.(string); !ok {
			return nil, errors.New("Xray api.services must contain strings")
		}
	}
	for _, required := range []string{"HandlerService", "StatsService", "LoggerService"} {
		if !slices.Contains(services, any(required)) {
			services = append(services, required)
		}
	}
	api["services"] = services
	if _, err := configObject(cfg, "stats"); err != nil {
		return nil, err
	}
	level := cfg
	for _, name := range []string{"policy", "levels", "0"} {
		level, err = configObject(level, name)
		if err != nil {
			return nil, err
		}
	}
	if err := requireSpelling(level, "statsUserUplink", "statsUserDownlink"); err != nil {
		return nil, err
	}
	level["statsUserUplink"] = true
	level["statsUserDownlink"] = true
	system, err := configObject(cfg["policy"].(map[string]any), "system")
	if err != nil {
		return nil, err
	}
	for _, key := range []string{"statsInboundDownlink", "statsInboundUplink", "statsOutboundDownlink", "statsOutboundUplink"} {
		if err := requireSpelling(system, key); err != nil {
			return nil, err
		}
		system[key] = strings.HasPrefix(key, "statsOutbound")
	}
	return cfg, nil
}

func configObject(parent map[string]any, key string) (map[string]any, error) {
	if err := requireSpelling(parent, key); err != nil {
		return nil, err
	}
	if value, exists := parent[key]; exists {
		if object, ok := value.(map[string]any); ok {
			return object, nil
		}
		return nil, fmt.Errorf("Xray %s must be a JSON object", key)
	}
	object := make(map[string]any)
	parent[key] = object
	return object, nil
}

func requireSpelling(object map[string]any, names ...string) error {
	for key := range object {
		for _, name := range names {
			if key != name && strings.EqualFold(key, name) {
				return fmt.Errorf("use canonical spelling %q in the Xray config", name)
			}
		}
	}
	return nil
}
