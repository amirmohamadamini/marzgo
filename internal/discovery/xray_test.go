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
)

const profile = `{"inbounds":[
	{"tag":"VLESS ①","protocol":"vless","port":41000,"settings":{"decryption":"none","clients":[]}},
	{"tag":"raw-alias","listen":"::1","port":41001,"protocol":"vless","settings":{"decryption":"none"},
	 "streamSettings":{"security":"none","network":"raw","rawSettings":{"header":{"type":"none"}}}},
	{"tag":"TCP","listen":"127.0.0.1","port":41002,"protocol":"vless","settings":{"decryption":"none","users":[]},
	 "streamSettings":{"tcpSettings":{}}}
]}`

func TestXray(t *testing.T) {
	b, flows, err := Xray([]byte(profile), "1.2.3")
	if err != nil {
		t.Fatal(err)
	}
	tags := []string{"VLESS ①", "raw-alias", "TCP"}
	if b.GetName() != "xray" || b.GetType() != "xray" || b.GetVersion() != "1.2.3" || len(b.Inbounds) != len(tags) || len(flows) != len(tags) {
		t.Fatalf("unexpected backend %v or flows %v", b, flows)
	}
	for i, tag := range tags {
		flow, exists := flows[tag]
		if b.Inbounds[i].Tag != tag || !exists || flow != "" {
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
	b, flows, err := Xray([]byte(transportProfile()), "")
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
		if flow, exists := flows[tag]; !exists || flow != "" {
			t.Errorf("unexpected flow for %s", tag)
		}
	}
}

func TestRejectUnsupportedTransport(t *testing.T) {
	for _, stream := range []string{
		`{"network":"websocket"}`,
		`{"security":"tls","tlsSettings":{"certificates":[{"certificateFile":"cert.pem","keyFile":"/k"}]}}`,
		`{"network":"ws","wsSettings":{"host":"edge.example"}}`,
		`{"network":"ws",` + fileTLS + `}`,
		`{"network":"ws",` + strings.Replace(wsTLS, `"http/1.1"`, `"h2","http/1.1"`, 1) + `}`,
		`{"network":"ws","wsSettings":{"headers":{"Host":"edge.example"}}}`,
		`{"network":"ws","wsSettings":{"path":5}}`,
		`{"network":"ws","wsSettings":{"path":"/test?ed=1024"}}`,
		`{"network":"tcp","wsSettings":{}}`,
		`{"tlsSettings":{"certificates":[]}}`,
		`{"security":"tls","tlsSettings":{"certificates":[]}}`,
		`{"security":"tls","tlsSettings":{"serverName":null,"certificates":[{"certificateFile":"/c","keyFile":"/k"}]}}`,
		`{"security":"tls","tlsSettings":{"certificates":[{"certificateFile":"/c"}]}}`,
		`{"security":"tls","tlsSettings":{"certificates":[{"certificateFile":"/c","keyFile":""}]}}`,
		`{"security":"tls","tlsSettings":{"certificates":[{"certificateFile":"/c","keyFile":"/k","usage":"verify"}]}}`,
		`{"security":"tls","tlsSettings":{"certificates":[{"certificate":["TEST"],"key":[]}]}}`,
		`{"security":"tls","tlsSettings":{"certificates":[{"certificate":["TEST"],"key":[4]}]}}`,
		`{"security":"reality","realitySettings":{"privateKey":"TEST PRIVATE KEY"}}`,
	} {
		source := strings.Replace(transportProfile(), transportCases[1].stream, stream, 1)
		b, flows, err := Xray([]byte(source), "")
		if err == nil || b != nil || flows != nil || strings.Contains(err.Error(), "TEST PRIVATE KEY") {
			t.Errorf("expected complete rejection without disclosing credentials: %v", err)
		}
	}
}

func TestRejectWholeInventory(t *testing.T) {
	// In every case the first inbound is representable. A partial reply can
	// delete hosts and associations for the second tag in the panel database.
	for _, tc := range []struct{ from, to string }{
		{`"raw-alias"`, `"VLESS ①"`},
		{`"raw-alias"`, `""`},
		{`"port":41001`, `"port":"41001-41004"`},
		{`"port":41001`, `"port":65536`},
		{`"port":41001`, `"port":1.000000000000000001`},
		{`"port":41001`, `"outboundProxy":{},"port":41001`},
		{`"::1"`, `"/tmp/xray.sock"`},
		{`"security":"none"`, `"security":"reality"`},
		{`"security":"none"`, `"security":"tls"`},
		{`"security":"none"`, `"Security":"tls"`},
		{`"network":"raw"`, `"network":"ws"`},
		{`"rawSettings"`, `"tcpSettings"`},
		{`"type":"none"`, `"type":"http"`},
		{`"type":"none"`, `"type":"none","request":{}`},
		{`"decryption":"none"}`, `"decryption":"none","fallbacks":[{}]}`},
		{`"decryption":"none"}`, `"decryption":"none","users":[{}]}`},
		{`"decryption":"none"}`, `"decryption":"none","clients":[{}]}`},
		{`"decryption":"none"}`, `"decryption":"encrypted"}`},
		{`"protocol":"vless","settings"`, `"protocol":"vmess","settings"`},
		{`"inbounds":`, `"Inbounds":[],"inbounds":`},
	} {
		changed := strings.Replace(profile, tc.from, tc.to, 1)
		if changed == profile {
			t.Fatalf("invalid test case %v", tc)
		}
		b, flows, err := Xray([]byte(changed), "")
		if err == nil || b != nil || flows != nil {
			t.Errorf("accepted partial inventory for edit %v: %v", tc, b)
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
	for _, source := range []string{profile, transportProfile()} {
		checkPythonDiscovery(t, python, source)
	}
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
	b, _, err := Xray([]byte(source), "")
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
