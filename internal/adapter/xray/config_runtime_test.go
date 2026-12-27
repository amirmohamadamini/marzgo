package xray

import (
	"bytes"
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"marzgo/internal/service/discovery"
)

func runtimeConfig(source []byte, address string) (map[string]any, error) {
	fields, err := discovery.DecodeSource(source)
	if err != nil {
		return nil, err
	}
	return fields, configureRuntime(fields, address, 0)
}

func TestRuntimeConfigKeepsPanelSettings(t *testing.T) {
	const address = "/tmp/test/api.sock"
	source := []byte(`{"policy":{"levels":{"0":{"handshake":9,"statsUserUplink":false},"7":{"connIdle":500}}},"api":{"listen":"127.0.0.1:49001","tag":"panel","services":["LoggerService","HandlerService"]},"routing":{"large":9007199254740993}}`)
	fields, err := runtimeConfig(source, address)
	if err != nil {
		t.Fatal(err)
	}
	got, err := json.Marshal(fields)
	if err != nil {
		t.Fatal(err)
	}
	var actual struct {
		API struct {
			Listen, Tag string
			Services    []string
		}
		Stats  map[string]any
		Policy struct{ Levels map[string]map[string]any }
	}
	if err := json.Unmarshal(got, &actual); err != nil {
		t.Fatal(err)
	}
	level := actual.Policy.Levels["0"]
	if actual.API.Listen != address || actual.API.Tag != "panel" ||
		!slices.Equal(actual.API.Services, []string{"LoggerService", "HandlerService", "StatsService"}) ||
		actual.Stats == nil || level["handshake"] != float64(9) || level["statsUserUplink"] != true ||
		level["statsUserDownlink"] != true || actual.Policy.Levels["7"]["connIdle"] != float64(500) ||
		!bytes.Contains(got, []byte("9007199254740993")) {
		t.Fatalf("unexpected runtime settings: %s", got)
	}
}

func TestRuntimeConfigRejectsIncompatibleInputs(t *testing.T) {
	for _, source := range []string{`{}{}`, `null`, `[]`, `{"Api":{}}`, `{"api":{"Listen":"0.0.0.0:99"}}`, `{"api":{"listen":"0.0.0.0:99"}}`, `{"api":{"services":[{}]}}`, `{"policy":{"levels":[]}}`} {
		if _, err := runtimeConfig([]byte(source), "/tmp/test/api.sock"); err == nil {
			t.Fatalf("accepted %s", source)
		}
	}
	for _, address := range []string{"0.0.0.0:9999", "127.0.0.1:8080", "@abstract", "[::]:9999", "127.0.0.1:0"} {
		if _, err := runtimeConfig([]byte("{}"), address); err == nil {
			t.Fatalf("accepted API address %q", address)
		}
	}
}

func TestRuntimeConfigBlocksPanelPort(t *testing.T) {
	const (
		address = "/tmp/test/api.sock"
		rule    = `{"network":"tcp,udp","outboundTag":"marzgo-panel-port-blocked","port":"5566","type":"field"}`
		block   = `{"protocol":"blackhole","tag":"marzgo-panel-port-blocked"}`
	)
	configure := func(source string, port uint16) (map[string]any, error) {
		fields, err := discovery.DecodeSource([]byte(source))
		if err != nil {
			t.Fatal(err)
		}
		return fields, configureRuntime(fields, address, port)
	}
	compact := func(value any) string {
		got, err := json.Marshal(value)
		if err != nil {
			t.Fatal(err)
		}
		return string(got)
	}
	for name, test := range map[string]struct{ source, routing, outbounds string }{
		"existing entries": {
			`{"routing":{"domainStrategy":"AsIs","rules":[{"ip":["127.0.0.1"],"outboundTag":"direct"}]},"outbounds":[{"tag":"direct","protocol":"freedom"},{"protocol":"freedom"}]}`,
			`{"domainStrategy":"AsIs","rules":[` + rule + `,{"ip":["127.0.0.1"],"outboundTag":"direct"}]}`,
			`[{"protocol":"freedom","tag":"direct"},{"protocol":"freedom"},` + block + `]`,
		},
		"missing": {`{}`, `{"rules":[` + rule + `]}`, `[` + block + `]`},
		"missing rules": {
			`{"routing":{"domainStrategy":"AsIs"},"outbounds":[]}`,
			`{"domainStrategy":"AsIs","rules":[` + rule + `]}`, `[` + block + `]`,
		},
		"balancer": {
			`{"routing":{"balancers":[{"selector":["marz-"],"tag":"b"}]}}`,
			`{"balancers":[{"selector":["marz-"],"tag":"b"}],"rules":[` + rule + `]}`, `[` + block + `]`,
		},
		"null":       {`{"routing":null,"outbounds":null}`, `{"rules":[` + rule + `]}`, `[` + block + `]`},
		"null rules": {`{"routing":{"rules":null}}`, `{"rules":[` + rule + `]}`, `[` + block + `]`},
	} {
		t.Run(name, func(t *testing.T) {
			fields, err := configure(test.source, 5566)
			if err != nil {
				t.Fatal(err)
			}
			if got := compact(fields["routing"]); got != test.routing {
				t.Errorf("routing %s, want %s", got, test.routing)
			}
			if got := compact(fields["outbounds"]); got != test.outbounds {
				t.Errorf("outbounds %s, want %s", got, test.outbounds)
			}
			// TLS mode authenticates the panel, so routing stays as written.
			fields, err = configure(test.source, 0)
			if err != nil {
				t.Fatal(err)
			}
			source, err := discovery.DecodeSource([]byte(test.source))
			if err != nil {
				t.Fatal(err)
			}
			for _, key := range []string{"routing", "outbounds"} {
				if got, want := compact(fields[key]), compact(source[key]); got != want {
					t.Errorf("TLS mode changed %s to %s, want %s", key, got, want)
				}
			}
		})
	}
	for _, source := range []string{
		`{"outbounds":[{"tag":"marzgo-panel-port-blocked","protocol":"freedom"}]}`,
		`{"outbounds":[{"Tag":"marzgo-panel-port-blocked","protocol":"freedom"}]}`,
		`{"Outbounds":[{"protocol":"freedom"}]}`, `{"Routing":{}}`, `{"routing":{"Rules":[]}}`,
		// A balancer that selects the blackhole would drop part of the traffic.
		`{"routing":{"balancers":[{"tag":"b","selector":["direct","marz"]}]}}`,
		`{"routing":{"balancers":[{"tag":"b","selector":[""]}]}}`,
		`{"routing":{"balancers":[{"tag":"b","selector":"direct,marz"}]}}`,
		`{"routing":{"balancers":[{"tag":"b","Selector":["marz"]}]}}`, `{"routing":{"Balancers":[]}}`,
		`{"routing":[]}`, `{"routing":{"rules":{}}}`, `{"outbounds":{}}`, `{"outbounds":["freedom"]}`,
	} {
		if _, err := configure(source, 5566); err == nil {
			t.Errorf("accepted %s", source)
		}
	}
}

// Xray applies addressPortStrategy after routing, so a DNS record could lead
// around the rule for the panel port.
func TestRuntimeConfigRejectsPortFromDNS(t *testing.T) {
	configure := func(outbound string, port uint16) error {
		fields, err := discovery.DecodeSource([]byte(`{"outbounds":[{"protocol":"freedom"},` + outbound + `]}`))
		if err != nil {
			t.Fatal(err)
		}
		return configureRuntime(fields, "/tmp/test/api.sock", port)
	}
	withStrategy := func(strategy string) string {
		return `{"protocol":"freedom","streamSettings":{"sockopt":{"addressPortStrategy":` + strategy + `}}}`
	}
	// The names are those of Xray 26.6.27, which ignores their case.
	for _, strategy := range []string{"SrvPortOnly", "SrvPortAndAddress", "TxtPortOnly", "TxtPortAndAddress", "txtportandaddress", "SRVPORTONLY"} {
		outbound := withStrategy(`"` + strategy + `"`)
		if err := configure(outbound, 5566); err == nil || !strings.Contains(err.Error(), "streamSettings.sockopt.addressPortStrategy") {
			t.Errorf("%s: got %v", strategy, err)
		}
		if err := configure(outbound, 0); err != nil {
			t.Errorf("%s with TLS: %v", strategy, err)
		}
	}
	for _, outbound := range []string{
		withStrategy(`"none"`), withStrategy(`"None"`), withStrategy(`""`), withStrategy(`null`),
		withStrategy(`"SrvAddressOnly"`), withStrategy(`"TxtAddressOnly"`), withStrategy(`"txtaddressonly"`),
		`{"streamSettings":null}`, `{"streamSettings":{}}`, `{"streamSettings":{"sockopt":null}}`, `{"streamSettings":{"sockopt":{"mark":1}}}`,
	} {
		if err := configure(outbound, 5566); err != nil {
			t.Errorf("rejected %s: %v", outbound, err)
		}
	}
	for _, outbound := range []string{
		`{"StreamSettings":{"sockopt":{"addressPortStrategy":"TxtPortOnly"}}}`,
		`{"streamSettings":{"sockOpt":{"addressPortStrategy":"TxtPortOnly"}}}`,
		`{"streamSettings":{"sockopt":{"AddressPortStrategy":"TxtPortOnly"}}}`,
	} {
		if err := configure(outbound, 5566); err == nil {
			t.Errorf("accepted %s", outbound)
		}
	}
}
