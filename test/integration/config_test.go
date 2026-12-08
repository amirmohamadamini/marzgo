package integration

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"marzgo/internal/transport/panel"

	"marzgo/internal/adapter/xray"
)

// TestPanelConfigEdit drives the panel's actual five-second PUT handler,
// including database-backed discovery and full snapshot after each save.
func TestPanelConfigEdit(t *testing.T) {
	root, python, bin, script := panelPaths(t, "config_client.py")
	for _, transport := range []string{"grpcio", "grpclib"} {
		t.Run(transport, func(t *testing.T) {
			dir := t.TempDir()
			ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
			defer cancel()
			origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, r.URL.Path) }))
			defer origin.Close()

			ports, release := reservePorts(t, 3)
			api := filepath.Join(dir, "api.sock")

			var inbounds []json.RawMessage
			for i, port := range ports {
				tag := fmt.Sprintf("vpn%d", i)
				config := fmt.Sprintf(`{"listen":"127.0.0.1","port":%d,"tag":%q,"protocol":"vless","settings":{"clients":[],"decryption":"none"}}`, port, tag)
				inbounds = append(inbounds, json.RawMessage(config))
			}
			raw, err := json.Marshal(inbounds)
			if err != nil {
				t.Fatal(err)
			}
			source := fmt.Sprintf(`{"inbounds":%s,"outbounds":[{"protocol":"freedom","settings":{"finalRules":[{"action":"allow","port":"%d"}]}}]}`, raw, origin.Listener.Addr().(*net.TCPAddr).Port)
			path := filepath.Join(dir, "xray.json")
			if err := os.WriteFile(path, []byte(source), 0600); err != nil {
				t.Fatal(err)
			}
			release()
			managed, err := xray.StartManaged(ctx, bin, path, api, "plain", "")
			if err != nil {
				t.Fatal(err)
			}
			defer managed.Close()
			srv, err := panel.New(managed)
			if err != nil {
				t.Fatal(err)
			}
			defer srv.Close()
			addr, stop := startPanelRPC(t, srv, transport, dir)
			defer stop()
			cmd := exec.CommandContext(ctx, python, script, root, transport, strconv.Itoa(addr.Port), origin.Listener.Addr().String(), "unix://"+api, bin)
			cmd.Dir = dir
			var diagnostics bytes.Buffer
			cmd.Stderr = &diagnostics
			out, err := cmd.Output()
			if err != nil {
				t.Fatalf("panel config fixture: %v\n%s%s", err, out, diagnostics.String())
			}
			t.Logf("panel config fixture:\n%s", out)
		})
	}
}
