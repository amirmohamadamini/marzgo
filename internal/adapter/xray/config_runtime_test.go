package xray

import (
	"bytes"
	"encoding/json"
	"slices"
	"testing"

	"marzgo/internal/service/discovery"
)

func runtimeConfig(source []byte, address string) (map[string]any, error) {
	fields, err := discovery.DecodeSource(source)
	if err != nil {
		return nil, err
	}
	return fields, configureRuntime(fields, address)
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
