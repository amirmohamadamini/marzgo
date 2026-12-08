package discovery

import (
	"crypto/ecdh"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"marzgo/internal/domain"
	"marzgo/internal/gen/panelpb"
)

// Xray describes every tagged inbound the Python node manages, in source
// order. Return no inventory if a managed entry cannot be described safely.
func Xray(cfg map[string]any, version, flow string) (*panelpb.Backend, map[string]domain.AccountProfile, error) {
	if err := CanonicalKeys(cfg, "inbounds"); err != nil {
		return nil, nil, err
	}
	inbounds, ok := cfg["inbounds"].([]any)
	if !ok {
		return nil, nil, errors.New("expected an Xray inbounds array")
	}
	kind := "xray"
	backend := &panelpb.Backend{Name: kind, Type: &kind}
	if version != "" {
		backend.Version = &version
	}
	profiles := make(map[string]domain.AccountProfile)
	tags := make(map[string]bool)
	for i, value := range inbounds {
		in, ok := value.(map[string]any)
		if !ok {
			return nil, nil, fmt.Errorf("Xray inbounds[%d] must be an object", i)
		}
		entry, profile, err := describe(in, tags, flow)
		if err != nil {
			return nil, nil, fmt.Errorf("Xray inbounds[%d]: %w", i, err)
		}
		if entry != nil {
			backend.Inbounds = append(backend.Inbounds, entry)
			profiles[entry.Tag] = profile
		}
	}
	return backend, profiles, nil
}

// CanonicalKeys rejects alternative capitalizations that Xray would treat as equivalent.
func CanonicalKeys(obj map[string]any, names ...string) error {
	for key := range obj {
		for _, name := range names {
			if key != name && strings.EqualFold(key, name) {
				return fmt.Errorf("use canonical Xray key %s", name)
			}
		}
	}
	return nil
}

func describe(in map[string]any, tags map[string]bool, flow string) (*panelpb.Inbound, domain.AccountProfile, error) {
	var profile domain.AccountProfile
	if err := CanonicalKeys(in, "tag", "protocol", "port", "settings", "streamSettings"); err != nil {
		return nil, profile, err
	}
	if _, tagged := in["tag"]; !tagged {
		return nil, profile, nil
	}
	tag, ok := in["tag"].(string)
	if !ok || tag == "" || tags[tag] {
		return nil, profile, errors.New("empty, invalid or duplicate Xray inbound tag")
	}
	tags[tag] = true
	protocol, _ := in["protocol"].(string)
	protocol = strings.ToLower(protocol)
	switch protocol {
	case "vmess", "vless", "trojan", "shadowsocks":
		profile.Protocol = protocol
	default:
		// Xray owns utility inbounds (e.g. SOCKS, HTTP, dokodemo-door).
		// They are preserved in the process config and have no panel users.
		return nil, profile, nil
	}

	// The panel emits VLESS encryption "none" and classic Shadowsocks
	// credentials. These server modes require a different subscription.
	settings, _ := in["settings"].(map[string]any)
	if err := CanonicalKeys(settings, "method", "decryption"); err != nil {
		return nil, profile, err
	}
	if protocol == "shadowsocks" {
		if err := checkStaticShadowsocks(settings); err != nil {
			return nil, profile, err
		}
		method, _ := settings["method"].(string)
		if strings.HasPrefix(strings.ToLower(method), "2022-") {
			return nil, profile, errors.New("the panel cannot provision Shadowsocks 2022 credentials")
		}
	}
	if mode, exists := settings["decryption"]; exists && protocol == "vless" && mode != "none" {
		return nil, profile, errors.New("the panel requires VLESS decryption none")
	}

	fields := map[string]any{
		"tag": tag, "protocol": profile.Protocol, "port": in["port"], "network": "tcp",
		"tls": "none", "sni": []string{}, "host": []string{}, "path": nil,
		"header_type": nil, "flow": nil, "is_fallback": false,
	}
	switch port := in["port"].(type) {
	case json.Number:
		n, err := port.Int64()
		if err != nil || n < 1 || n > 65535 {
			return nil, profile, errors.New("invalid numeric inbound port")
		}
	case string, nil: // Xray also accepts port ranges and Unix-domain listeners.
	default:
		return nil, profile, errors.New("invalid inbound port")
	}
	if err := streamFields(in["streamSettings"], fields, &profile, flow); err != nil {
		return nil, profile, err
	}
	if profile.Protocol == "shadowsocks" {
		fields["network"] = nil
	}
	raw, err := json.Marshal(fields)
	if err != nil {
		return nil, profile, err
	}
	data := string(raw)
	return &panelpb.Inbound{Tag: tag, Config: &data}, profile, nil
}

// Classic Shadowsocks permits two users with the same email, then deletes the
// first one on revoke. Reserve the panel's ID.username namespace so revoking a
// panel user cannot remove a static credential while leaving the panel user live.
func checkStaticShadowsocks(settings map[string]any) error {
	if err := CanonicalKeys(settings, "clients", "users", "email"); err != nil {
		return err
	}
	users, _ := settings["clients"].([]any)
	if users == nil {
		users, _ = settings["users"].([]any)
	}
	if users == nil {
		users = []any{settings} // Single-account Shadowsocks syntax.
	}
	for _, item := range users {
		user, _ := item.(map[string]any)
		if err := CanonicalKeys(user, "email"); err != nil {
			return err
		}
		email, _ := user["email"].(string)
		prefix, _, numbered := strings.Cut(email, ".")
		if numbered {
			id, err := strconv.ParseUint(prefix, 10, 32)
			if err == nil && strconv.FormatUint(id, 10) == prefix {
				return errors.New("static Shadowsocks email uses the panel's reserved numeric ID prefix")
			}
		}
	}
	return nil
}

// Only the following subscription fields can leave discovery. Source settings
// such as static users, fallback routing and TLS key material stay in Xray.
type transportSettings struct {
	Path        *string        `json:"path"`
	Headers     map[string]any `json:"headers"`
	Host        any            `json:"host"`
	ServiceName *string        `json:"serviceName"`
	Seed        *string        `json:"seed"`
	Security    *string        `json:"security"`
	Key         *string        `json:"key"`
	Header      struct {
		Type    *string `json:"type"`
		Request struct {
			Path    stringList            `json:"path"`
			Headers map[string]stringList `json:"headers"`
		} `json:"request"`
	} `json:"header"`
}

// Xray's HTTP camouflage accepts arrays or a comma-separated StringList.
type stringList []string

func (list *stringList) UnmarshalJSON(data []byte) error {
	var values []string
	if err := json.Unmarshal(data, &values); err != nil {
		var value string
		if err := json.Unmarshal(data, &value); err != nil {
			return errors.New("invalid Xray string list")
		}
		values = strings.Split(value, ",")
	}
	*list = values
	return nil
}

var networks = map[string]string{
	"tcp": "tcp", "raw": "tcp", "splithttp": "splithttp", "xhttp": "splithttp",
	"grpc": "grpc", "kcp": "kcp", "mkcp": "kcp", "h2": "http", "h3": "http",
	"http": "http", "ws": "ws", "websocket": "ws", "httpupgrade": "httpupgrade", "quic": "quic",
}

func streamFields(value any, fields map[string]any, profile *domain.AccountProfile, flow string) error {
	if value == nil {
		return nil
	}
	stream, ok := value.(map[string]any)
	if !ok {
		return errors.New("streamSettings must be an object")
	}
	if err := CanonicalKeys(stream, "security", "method", "network", "realitySettings"); err != nil {
		return err
	}
	net := "tcp"
	netValue := stream["method"]
	if netValue == nil {
		netValue = stream["network"]
	}
	if netValue != nil {
		net, ok = netValue.(string)
		if !ok {
			return errors.New("invalid Xray network")
		}
	}
	net = strings.ToLower(net)
	network, known := networks[net]
	if !known {
		return fmt.Errorf("unsupported Xray network %q", net)
	}
	fields["network"] = network
	switch stream["security"] {
	case nil, "", "none":
	case "tls":
		fields["tls"] = "tls"
	case "reality":
		if err := realityFields(stream["realitySettings"], fields, profile, flow); err != nil {
			return err
		}
	default:
		return errors.New("unsupported Xray stream security")
	}

	var settings transportSettings
	// Xray chooses the settings block independently of the network spelling.
	// Prefer the daemon's effective block; older Python profiles also used
	// <literal network>Settings to describe an external subscription endpoint.
	block := stream[net+"Settings"]
	keys := []string{network + "Settings"}
	switch network {
	case "tcp":
		keys = []string{"rawSettings", "tcpSettings"}
	case "splithttp":
		keys = []string{"xhttpSettings", "splithttpSettings"}
	case "http":
		// Match the legacy resolver for the retired h2/h3 transports.
		keys = []string{net + "Settings"}
	}
	if err := CanonicalKeys(stream, keys...); err != nil {
		return err
	}
	for _, key := range keys {
		if stream[key] != nil {
			block = stream[key]
			break
		}
	}
	raw, err := json.Marshal(block)
	if err != nil || json.Unmarshal(raw, &settings) != nil {
		return errors.New("invalid Xray transport subscription settings")
	}
	switch net {
	case "tcp", "raw":
		fields["header_type"] = settings.Header.Type
		request := settings.Header.Request
		if len(request.Path) > 0 {
			fields["path"] = request.Path[0]
		}
		if hosts := request.Headers["Host"]; len(hosts) > 0 {
			fields["host"] = hosts
		}
	case "ws", "websocket", "httpupgrade", "splithttp", "xhttp", "http":
		fields["path"] = settings.Path
		// The panel picks random.choice(host). A non-empty scalar produces
		// one character; wrap it as one option when no panel override exists.
		host := settings.Host
		if network == "ws" && (host == nil || host == "") {
			for key, header := range settings.Headers {
				if strings.EqualFold(key, "Host") {
					host = header
					break
				}
			}
		}
		switch h := host.(type) {
		case string:
			if h != "" {
				host = []string{h}
			}
		case []any:
			for _, value := range h {
				if _, ok := value.(string); !ok {
					return errors.New("invalid transport host entry")
				}
			}
		case nil:
		default:
			return errors.New("invalid transport host")
		}
		fields["host"] = host
	case "grpc":
		fields["path"] = settings.ServiceName
	case "kcp", "mkcp":
		fields["path"], fields["header_type"] = settings.Seed, settings.Header.Type
	case "quic":
		fields["host"], fields["path"], fields["header_type"] = settings.Security, settings.Key, settings.Header.Type
		if settings.Security != nil && *settings.Security != "" {
			fields["host"] = []string{*settings.Security}
		}
	}
	return nil
}

func realityFields(value any, fields map[string]any, profile *domain.AccountProfile, flow string) error {
	var settings struct {
		PrivateKey  string   `json:"privateKey"`
		ServerNames []string `json:"serverNames"`
		ShortIDs    []string `json:"shortIds"`
	}
	raw, err := json.Marshal(value)
	if err != nil || json.Unmarshal(raw, &settings) != nil {
		return errors.New("invalid REALITY settings")
	}
	secret, err := base64.RawURLEncoding.DecodeString(settings.PrivateKey)
	if err != nil {
		return errors.New("invalid REALITY privateKey")
	}
	key, err := ecdh.X25519().NewPrivateKey(secret)
	if err != nil {
		return errors.New("invalid REALITY privateKey")
	}
	fields["fp"], fields["tls"] = "chrome", "reality"
	fields["pbk"] = base64.RawURLEncoding.EncodeToString(key.PublicKey().Bytes())
	if settings.ServerNames != nil {
		fields["sni"] = settings.ServerNames
	}
	fields["sid"] = ""
	if len(settings.ShortIDs) > 0 {
		fields["sid"] = settings.ShortIDs[0]
	}
	if profile.Protocol == "vless" && fields["network"] == "tcp" {
		fields["flow"], profile.Flow = flow, flow
	}
	return nil
}
