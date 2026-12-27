package xray

import (
	"errors"
	"fmt"
	"net/netip"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"marzgo/internal/service/discovery"
)

// blockedTag names the outbound that drops proxy traffic to the panel port.
const blockedTag = "marzgo-panel-port-blocked"

// configureRuntime adds the private management listener and traffic counters to
// the process config. The panel continues to read and edit the original bytes.
// A nonzero blockedPort is also closed to proxy traffic.
func configureRuntime(cfg map[string]any, address string, blockedPort uint16) error {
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
	if blockedPort != 0 {
		return blockPort(cfg, blockedPort)
	}
	return nil
}

// blockPort drops proxy traffic to a port on every host. Xray runs next to the
// plaintext panel listener, so a proxy user could otherwise reach it through the
// node's own public address. Matching addresses would miss domain names and
// public addresses that NAT keeps off the node's interfaces.
func blockPort(cfg map[string]any, port uint16) error {
	if err := discovery.CanonicalKeys(cfg, "routing", "outbounds"); err != nil {
		return err
	}
	if cfg["routing"] == nil {
		delete(cfg, "routing")
	}
	routing, err := configObject(cfg, "routing")
	if err != nil {
		return err
	}
	if err := discovery.CanonicalKeys(routing, "rules", "balancers"); err != nil {
		return err
	}
	rules, ok := routing["rules"].([]any)
	if routing["rules"] != nil && !ok {
		return errors.New("Xray routing.rules must be an array")
	}
	outbounds, ok := cfg["outbounds"].([]any)
	if cfg["outbounds"] != nil && !ok {
		return errors.New("Xray outbounds must be an array")
	}
	for _, value := range outbounds {
		outbound, ok := value.(map[string]any)
		if !ok {
			return errors.New("Xray outbounds must contain JSON objects")
		}
		if err := discovery.CanonicalKeys(outbound, "tag"); err != nil {
			return err
		}
		if outbound["tag"] == blockedTag {
			return fmt.Errorf("Xray outbound tag %q is reserved; rename it in the source", blockedTag)
		}
		if err := checkPortStrategy(outbound); err != nil {
			return err
		}
	}
	// Balancers select outbounds by tag prefix. One that also selected the
	// blackhole would drop part of its traffic.
	balancers, _ := routing["balancers"].([]any)
	for _, value := range balancers {
		balancer, _ := value.(map[string]any)
		if err := discovery.CanonicalKeys(balancer, "selector"); err != nil {
			return err
		}
		prefixes, _ := balancer["selector"].([]any)
		if list, ok := balancer["selector"].(string); ok {
			for prefix := range strings.SplitSeq(list, ",") {
				prefixes = append(prefixes, prefix)
			}
		}
		for _, prefix := range prefixes {
			if prefix, ok := prefix.(string); ok && strings.HasPrefix(blockedTag, prefix) {
				return fmt.Errorf("Xray balancer selector %q also matches the reserved outbound tag %q; use a longer prefix", prefix, blockedTag)
			}
		}
	}
	// The first matching rule wins, and the first outbound is Xray's default.
	routing["rules"] = append([]any{map[string]any{
		"type": "field", "network": "tcp,udp", "port": strconv.Itoa(int(port)), "outboundTag": blockedTag,
	}}, rules...)
	cfg["outbounds"] = append(outbounds, map[string]any{"protocol": "blackhole", "tag": blockedTag})
	return nil
}

// checkPortStrategy rejects an outbound that takes the port from a DNS record.
// Xray reads the record after routing, so a proxy user's own domain could lead
// to the blocked port. Only strategies known to keep the port are allowed.
func checkPortStrategy(outbound map[string]any) error {
	object := outbound
	for _, key := range []string{"streamSettings", "sockopt"} {
		if err := discovery.CanonicalKeys(object, key); err != nil {
			return err
		}
		object, _ = object[key].(map[string]any) // Xray rejects other types.
	}
	const key = "addressPortStrategy"
	if err := discovery.CanonicalKeys(object, key); err != nil {
		return err
	}
	strategy, _ := object[key].(string)
	switch strings.ToLower(strategy) { // as Xray does
	case "", "none", "srvaddressonly", "txtaddressonly":
		return nil
	}
	return fmt.Errorf("Xray outbound streamSettings.sockopt.%s %q can change the port after routing, which INSECURE=true does not allow; use SrvAddressOnly, TxtAddressOnly or none", key, strategy)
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
