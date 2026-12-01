package discovery

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"reflect"
	"strings"
	"testing"

	"marzgo/internal/panel/wire"
)

func describeSource(source []byte, version string) (*wire.Backend, map[string]AccountProfile, error) {
	cfg, err := DecodeSource(source)
	if err != nil {
		return nil, nil, err
	}
	return Xray(cfg, version)
}

const profile = `{"inbounds":[
	{"tag":"VLESS ①","protocol":"vless","port":41000,"settings":{"decryption":"none","clients":[]}},
	{"tag":"raw-alias","listen":"::1","port":41001,"protocol":"vless","settings":{"decryption":"none"},
	 "streamSettings":{"security":"none","network":"raw","rawSettings":{"header":{"type":"none"}}}},
	{"tag":"TCP","listen":"127.0.0.1","port":41002,"protocol":"vless","settings":{"decryption":"none","users":[]},
	 "streamSettings":{"tcpSettings":{}}}
]}`

func TestXray(t *testing.T) {
	b, flows, err := describeSource([]byte(profile), "1.2.3")
	if err != nil {
		t.Fatal(err)
	}
	tags := []string{"VLESS ①", "raw-alias", "TCP"}
	if b.GetName() != "xray" || b.GetType() != "xray" || b.GetVersion() != "1.2.3" || len(b.Inbounds) != len(tags) || len(flows) != len(tags) {
		t.Fatalf("unexpected backend %v or flows %v", b, flows)
	}
	for i, tag := range tags {
		flow, exists := flows[tag]
		if b.Inbounds[i].Tag != tag || !exists || flow != (AccountProfile{Protocol: "vless"}) {
			t.Fatalf("missing tag or incorrect flow %q", tag)
		}
		var header any
		if tag == "raw-alias" {
			header = "none"
		}
		want := map[string]any{
			"tag": tag, "protocol": "vless", "port": float64(41000 + i), "network": "tcp",
			"tls": "none", "sni": []any{}, "host": []any{}, "path": nil,
			"header_type": header, "flow": nil, "is_fallback": false,
		}
		var got map[string]any
		if err := json.Unmarshal([]byte(b.Inbounds[i].GetConfig()), &got); err != nil || !reflect.DeepEqual(got, want) {
			t.Fatalf("tag %q: got %v, want %v (error %v)", tag, got, want, err)
		}
	}
}

const fileTLS = `"security":"tls","tlsSettings":{"serverName":"edge.example","certificates":[{"certificateFile":"/certs/server.crt","keyFile":"/certs/server.key"}]}`

var wsTLS = strings.Replace(fileTLS, `"serverName":`, `"alpn":["http/1.1"],"serverName":`, 1)

const inlineTLS = `"security":"tls","tlsSettings":{"certificates":[{"certificate":["TEST CERTIFICATE"],"key":["TEST PRIVATE KEY"]}]}`

var transportCases = []struct {
	stream, network, security string
	host, path, header        any
}{
	{`{"network":"tcp",` + fileTLS + `}`, "tcp", "tls", []any{}, nil, nil},
	{`{"network":"raw","rawSettings":{"header":{"type":"none"}},` + inlineTLS + `}`, "tcp", "tls", []any{}, nil, "none"},
	{`{"network":"ws","wsSettings":{"path":"/dial/ws"}}`, "ws", "none", nil, "/dial/ws", nil},
	{`{"network":"ws","wsSettings":{"path":"/","host":""},` + wsTLS + `}`, "ws", "tls", "", "/", nil},
	{`{"network":"ws"}`, "ws", "none", nil, nil, nil},
}

func transportProfile() string {
	var inbounds []string
	for i, tc := range transportCases {
		inbounds = append(inbounds, fmt.Sprintf(`{"protocol":"vless","tag":"t%d","port":%d,"settings":{"decryption":"none"},"streamSettings":%s}`, i, 42000+i, tc.stream))
	}
	return `{"inbounds":[` + strings.Join(inbounds, ",") + `]}`
}

func TestTransportDiscovery(t *testing.T) {
	b, flows, err := describeSource([]byte(transportProfile()), "")
	if err != nil {
		t.Fatal(err)
	}
	if len(b.Inbounds) != len(transportCases) || len(flows) != len(transportCases) {
		t.Fatalf("incomplete inventory: %v", flows)
	}
	for i, tc := range transportCases {
		tag := fmt.Sprintf("t%d", i)
		want := map[string]any{
			"tag": tag, "protocol": "vless", "port": float64(42000 + i), "network": tc.network,
			"tls": tc.security, "sni": []any{}, "host": tc.host, "path": tc.path,
			"header_type": tc.header, "flow": nil, "is_fallback": false,
		}
		var got map[string]any
		if err := json.Unmarshal([]byte(b.Inbounds[i].GetConfig()), &got); err != nil || !reflect.DeepEqual(got, want) {
			t.Errorf("%s subscription fields differ: %v, want %v (error %v)", tag, got, want, err)
		}
		if flow, exists := flows[tag]; !exists || flow != (AccountProfile{Protocol: "vless"}) {
			t.Errorf("unexpected flow for %s", tag)
		}
	}
}

// Supply a Python interpreter with the inherited node dependencies installed.
// Run the actual resolver from this checkout and compare every reported field.
func TestPythonDiscoveryParity(t *testing.T) {
	python := os.Getenv("MARZNODE_PYTHON")
	if python == "" {
		t.Skip("set MARZNODE_PYTHON to the absolute node virtualenv interpreter")
	}
	shipped, err := os.ReadFile("../../xray_config.json")
	if err != nil {
		t.Fatal(err)
	}
	for _, source := range []string{profile, transportProfile(), widerProfile, string(shipped)} {
		checkPythonDiscovery(t, python, source)
	}
	t.Run("REALITY", func(t *testing.T) {
		if bin := os.Getenv("XRAY_BIN"); bin != "" {
			t.Setenv("XRAY_EXECUTABLE_PATH", bin)
		} else if os.Getenv("XRAY_EXECUTABLE_PATH") == "" {
			t.Skip("set XRAY_BIN or XRAY_EXECUTABLE_PATH to compare public key derivation with Xray")
		}
		checkPythonDiscovery(t, python, realitySource)
	})
}

func checkPythonDiscovery(t *testing.T, python, source string) {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), python, "-c", `
import json, sys
from marznode.backends.xray._config import XrayConfig
print(json.dumps([i.config for i in XrayConfig(sys.stdin.read()).list_inbounds()]))
`)
	cmd.Dir = "../.."
	cmd.Stdin = strings.NewReader(source)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	output, err := cmd.Output()
	if err != nil {
		t.Fatalf("Python discovery failed: %v\n%s", err, &stderr)
	}
	var reference []map[string]any
	if err := json.Unmarshal(output, &reference); err != nil {
		t.Fatal(err)
	}
	b, _, err := describeSource([]byte(source), "")
	if err != nil {
		t.Fatal(err)
	}
	var actual []map[string]any
	for _, in := range b.Inbounds {
		var fields map[string]any
		if err := json.Unmarshal([]byte(in.GetConfig()), &fields); err != nil {
			t.Fatal(err)
		}
		actual = append(actual, fields)
	}
	if !reflect.DeepEqual(actual, reference) {
		t.Fatalf("Go %v\nPython %v", actual, reference)
	}
}

func TestRejectWholeInventory(t *testing.T) {
	// A partial inventory can delete hosts and associations for other tags.
	for _, tc := range []struct{ from, to string }{
		{`"raw-alias"`, `"VLESS ①"`},
		{`"raw-alias"`, `""`},
		{`"port":41001`, `"port":65536`},
		{`"port":41001`, `"port":1.000000000000000001`},
		{`"security":"none"`, `"security":"reality","realitySettings":{"privateKey":"TEST PRIVATE KEY"}`},
		{`"security":"none"`, `"Security":"tls"`},
		{`"network":"raw"`, `"network":"unsupported"`},
		{`"inbounds":`, `"Inbounds":[],"inbounds":`},
		{`"decryption":"none"`, `"decryption":"mlkem768x25519plus.fixture"`},
		{`"protocol":"vless","settings":{"decryption":"none"`, `"protocol":"shadowsocks","settings":{"method":"2022-blake3-aes-128-gcm"`},
		{`"protocol":"vless"`, `"Protocol":"vless"`},
	} {
		changed := strings.Replace(profile, tc.from, tc.to, 1)
		b, profiles, err := describeSource([]byte(changed), "")
		if err == nil || b != nil || profiles != nil || strings.Contains(err.Error(), "TEST PRIVATE KEY") {
			t.Errorf("expected complete rejection without disclosing credentials for %v", tc.from)
		}
	}
}

const widerProfile = `{
	// Only four tagged protocols have panel users.
	"inbounds": [
		{"tag":"local control","protocol":"dokodemo-door","port":13000},
		{"protocol":"trojan","port":13001,"settings":{"clients":[]}},
		{"tag":"vmess","protocol":"vmess","port":13002,"settings":{"clients":[{"email":"static@example","id":"fixture-id"}]},
		  "streamSettings":{"network":"tcp","tcpSettings":{"header":{"type":"http","request":{"path":["/one","/two"],"headers":{"Host":["host.one","host.two"]}}}}}},
		{"tag":"trojan","protocol":"trojan","port":13003,"settings":{"fallbacks":[{"dest":13002}]},"streamSettings":{"network":"grpc","grpcSettings":{"serviceName":"service"}}},
		{"tag":"ss","protocol":"shadowsocks","port":13004,"settings":{"network":"tcp,udp"}},
		{"tag":"local-vless","protocol":"vless","listen":"/tmp/reference.sock","settings":{"decryption":"none"}},
		{"tag":"legacy","protocol":"vmess","port":"30000-30100","streamSettings":{"network":"mkcp","mkcpSettings":{"seed":"fixture","header":{"type":"wechat-video"}}}},
		{"tag":"kcp","protocol":"vmess","port":13006,"streamSettings":{"network":"kcp","kcpSettings":{"seed":"seed","header":{"type":"dtls"}}}},
		{"tag":"ws","protocol":"vless","port":13007,"streamSettings":{"network":"websocket","websocketSettings":{"path":"/#///","host":""}}},
		{"tag":"split","protocol":"vless","port":13008,"streamSettings":{"network":"splithttp","splithttpSettings":{"path":"/split"}}},
		{"tag":"xhttp","protocol":"vless","port":13009,"streamSettings":{"network":"xhttp","xhttpSettings":{"path":"/up"}}},
		{"tag":"upgrade","protocol":"vless","port":13010,"streamSettings":{"network":"httpupgrade","httpupgradeSettings":{"path":"/ws?ed=2048","acceptProxyProtocol":true}}},
		{"tag":"http","protocol":"vmess","port":13011,"streamSettings":{"network":"http","httpSettings":{"path":"/h","host":["edge"]}}},
		{"tag":"h2","protocol":"vmess","port":13012,"streamSettings":{"network":"h2","httpSettings":{"path":"/h","host":["example"]}}},
		{"tag":"h3","protocol":"vmess","port":13013,"streamSettings":{"network":"h3"}},
		{"tag":"quic","protocol":"vmess","port":13014,"streamSettings":{"network":"quic","quicSettings":{"key":"fixture","header":{"type":"srtp"}}}},
	], # trailing commas and commentjson line comments
}`

func TestWiderProfiles(t *testing.T) {
	b, profiles, err := describeSource([]byte(widerProfile), "")
	if err != nil || len(b.GetInbounds()) != 14 || len(profiles) != 14 {
		t.Fatalf("inventory: %v, %v", b, err)
	}
	for tag, protocol := range map[string]string{"vmess": "vmess", "trojan": "trojan", "ss": "shadowsocks", "local-vless": "vless"} {
		if profiles[tag] != (AccountProfile{Protocol: protocol}) {
			t.Fatalf("%s: unexpected account profile %+v", tag, profiles[tag])
		}
	}
	for _, in := range b.Inbounds {
		for _, secret := range []string{"static@example", "fixture-id", "/tmp/reference.sock"} {
			if strings.Contains(in.GetConfig(), secret) {
				t.Fatalf("%s leaked source data into discovery", in.Tag)
			}
		}
	}
	for _, source := range []string{`{"inbounds":[]}`, `{"inbounds":[{"tag":"utility","protocol":"socks","port":11000}]}`} {
		if b, p, err := describeSource([]byte(source), ""); err != nil || len(b.GetInbounds()) != 0 || len(p) != 0 {
			t.Fatalf("empty inventory: %v %v %v", b, p, err)
		}
	}
}

const realitySource = `{"inbounds":[
	{"tag":"vision","protocol":"vless","port":13101,"settings":{"decryption":"none"},
	 "streamSettings":{"network":"raw","security":"reality","realitySettings":{
	 "serverNames":["one.example","two.example"],"shortIds":["001122","003344"],"privateKey":"dwdtCnMYpX08FsFyUbJmRd9ML4frwJkqsXf7pR25LCo","target":"127.0.0.1:443"}}},
	{"tag":"grpc","protocol":"vless","port":13102,"streamSettings":{"network":"grpc","security":"reality",
	 "grpcSettings":{"serviceName":"test"},"realitySettings":{"privateKey":"dwdtCnMYpX08FsFyUbJmRd9ML4frwJkqsXf7pR25LCo"}}}
]}`

func TestReality(t *testing.T) {
	for _, flow := range []string{"xtls-rprx-vision", ""} {
		t.Setenv("XRAY_VLESS_REALITY_FLOW", flow)
		b, profiles, err := describeSource([]byte(realitySource), "")
		if err != nil || profiles["vision"] != (AccountProfile{Protocol: "vless", Flow: flow}) || profiles["grpc"].Flow != "" {
			t.Fatalf("%v %v", profiles, err)
		}
		for i, inbound := range b.Inbounds {
			var fields map[string]any
			if err := json.Unmarshal([]byte(inbound.GetConfig()), &fields); err != nil {
				t.Fatal(err)
			}
			// RFC 7748 section 6.1 Alice keypair.
			if fields["pbk"] != "hSDwCYkwp1R0i33ctD73Wg2_Og0mOBr066SpjqqbTmo" || fields["tls"] != "reality" || fields["fp"] != "chrome" ||
				strings.Contains(inbound.GetConfig(), "privateKey") || i == 0 && (fields["sid"] != "001122" || fields["flow"] != flow) ||
				i == 1 && (fields["flow"] != nil || fields["path"] != "test" || fields["sid"] != "") {
				t.Fatalf("%s: invalid REALITY metadata %v", inbound.Tag, fields)
			}
		}
	}
}

func TestDecodeSource(t *testing.T) {
	source := []byte(`{"value": 9223372036854775809, "literal":"// and # and \" and ,}", // comment
	"other":[1,2, # a trailing comma
	],}`)
	cfg, err := DecodeSource(source)
	if err != nil || cfg["value"] != json.Number("9223372036854775809") || cfg["literal"] != `// and # and " and ,}` {
		t.Fatalf("%v %v", cfg, err)
	}
	for _, invalid := range []string{`{} {}`, `{}trailing`, `null`, `[]`, `{"a":1,,}`, `{"a":"x}`, `{"a":1/* block */}`} {
		if _, err := DecodeSource([]byte(invalid)); err == nil {
			t.Errorf("accepted input %q", invalid)
		}
	}
}

func TestEffectiveTransportAliases(t *testing.T) {
	for _, tc := range []struct {
		stream, network, path string
	}{
		{`{"network":"websocket","wsSettings":{"path":"/sock","headers":{"Host":"edge.test"}}}`, "ws", "/sock"},
		{`{"method":"grpc","network":"tcp","grpcSettings":{"serviceName":"rpc"}}`, "grpc", "rpc"},
		{`{"network":"splithttp","xhttpSettings":{"path":"/split"}}`, "splithttp", "/split"},
		{`{"network":"raw","tcpSettings":{"header":{"type":"http","request":{"path":["/raw"]}}}}`, "tcp", "/raw"},
		{`{"network":"tcp","rawSettings":{"header":{"type":"http","request":{"path":"/first,/second","headers":{"User-Agent":"test"}}}}}`, "tcp", "/first"},
		{`{"network":"mkcp","kcpSettings":{"seed":"seed"}}`, "kcp", "seed"},
	} {
		source := fmt.Sprintf(`{"inbounds":[{"tag":"alias","port":4321,"protocol":"vmess","streamSettings":%s}]}`, tc.stream)
		b, _, err := describeSource([]byte(source), "")
		if err != nil {
			t.Fatal(err)
		}
		var config map[string]any
		if err := json.Unmarshal([]byte(b.Inbounds[0].GetConfig()), &config); err != nil {
			t.Fatal(err)
		}
		if config["network"] != tc.network || config["path"] != tc.path || tc.network == "ws" && !reflect.DeepEqual(config["host"], []any{"edge.test"}) {
			t.Errorf("%s produced %v", tc.stream, config)
		}
	}
}

func TestStaticShadowsocksNamespace(t *testing.T) {
	for _, tc := range []struct {
		settings string
		valid    bool
	}{
		{`{"clients":[{"email":"7.alice"}]}`, false},
		{`{"users":[{"email":"4294967295.user"}]}`, false},
		{`{"email":"0.user"}`, false},
		{`{"clients":[{"email":"static@example.test"}]}`, true},
		{`{"email":"4294967296.user"}`, true},
		{`{"email":"7.alice","clients":[]}`, true},
	} {
		cfg := fmt.Sprintf(`{"inbounds":[{"tag":"ss","port":1111,"protocol":"shadowsocks","settings":%s}]}`, tc.settings)
		_, _, err := describeSource([]byte(cfg), "")
		if (err == nil) != tc.valid {
			t.Errorf("%s: %v", tc.settings, err)
		}
	}
}
