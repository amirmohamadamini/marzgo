package xray

import (
	"errors"
	"fmt"
	"net/netip"
	"path/filepath"
	"slices"
	"strings"

	"marzgo/internal/service/discovery"
)

// configureRuntime adds the private management listener and traffic counters to
// the process config. The panel continues to read and edit the original bytes.
func configureRuntime(cfg map[string]any, address string) error {
	if !filepath.IsAbs(address) || strings.ContainsAny(address, ",\x00") {
		return errors.New("Xray management requires an absolute Unix socket path")
	}
	// Xray binds JSON fields case-insensitively. Avoid applying overrides or
	// validating inventory against a different field than the daemon uses.
	if err := discovery.CanonicalKeys(cfg, "inbounds"); err != nil {
		return err
	}
	api, err := configObject(cfg, "api")
	if err != nil {
		return err
	}
	if err := discovery.CanonicalKeys(api, "listen", "tag", "services"); err != nil {
		return err
	}
	// Accept legacy loopback settings in the saved source during migration.
	// The supervised process always receives our private socket instead.
	if listen, exists := api["listen"]; exists {
		value, ok := listen.(string)
		endpoint, err := netip.ParseAddrPort(value)
		if !ok || err != nil || !endpoint.Addr().IsLoopback() || endpoint.Port() == 0 {
			return errors.New("unsupported Xray api.listen; remove it from the source")
		}
	}
	api["listen"] = address
	if _, exists := api["tag"]; !exists {
		api["tag"] = "API"
	}
	services, ok := api["services"].([]any)
	if api["services"] != nil && !ok {
		return errors.New("Xray api.services must be an array")
	}
	for _, service := range services {
		if _, ok := service.(string); !ok {
			return errors.New("Xray api.services must contain strings")
		}
	}
	for _, required := range []string{"HandlerService", "StatsService", "LoggerService"} {
		if !slices.Contains(services, any(required)) {
			services = append(services, required)
		}
	}
	api["services"] = services
	if _, err := configObject(cfg, "stats"); err != nil {
		return err
	}
	level := cfg
	for _, name := range []string{"policy", "levels", "0"} {
		level, err = configObject(level, name)
		if err != nil {
			return err
		}
	}
	if err := discovery.CanonicalKeys(level, "statsUserUplink", "statsUserDownlink"); err != nil {
		return err
	}
	level["statsUserUplink"] = true
	level["statsUserDownlink"] = true
	system, err := configObject(cfg["policy"].(map[string]any), "system")
	if err != nil {
		return err
	}
	for _, key := range []string{"statsInboundDownlink", "statsInboundUplink", "statsOutboundDownlink", "statsOutboundUplink"} {
		if err := discovery.CanonicalKeys(system, key); err != nil {
			return err
		}
		system[key] = strings.HasPrefix(key, "statsOutbound")
	}
	return nil
}

func configObject(parent map[string]any, key string) (map[string]any, error) {
	if err := discovery.CanonicalKeys(parent, key); err != nil {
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
