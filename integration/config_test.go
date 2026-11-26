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

	"google.golang.org/grpc"
	"google.golang.org/protobuf/proto"

	"marzgo/internal/panel"
	"marzgo/internal/panel/wire"
	"marzgo/internal/xray"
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

			// Reserve all addresses together so they are distinct.
			var ports []net.Listener
			for range 4 {
				l, err := net.Listen("tcp4", "127.0.0.1:0")
				if err != nil {
					t.Fatal(err)
				}
				defer l.Close()
				ports = append(ports, l)
			}
			api := ports[0].Addr().String()
			backend := &wire.Backend{Name: "xray", Type: proto.String("xray")}
			flows := map[string]string{}
			var inbounds []json.RawMessage
			for i, l := range ports[1:] {
				tag := fmt.Sprintf("vpn%d", i)
				config := fmt.Sprintf(`{"listen":"127.0.0.1","port":%d,"tag":%q,"protocol":"vless","settings":{"clients":[],"decryption":"none"}}`, l.Addr().(*net.TCPAddr).Port, tag)
				backend.Inbounds = append(backend.Inbounds, &wire.Inbound{Tag: tag, Config: &config})
				inbounds = append(inbounds, json.RawMessage(config))
				flows[tag] = ""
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
			for _, l := range ports {
				l.Close()
			}
			managed, err := xray.StartManaged(ctx, bin, path, api, "plain", flows)
			if err != nil {
				t.Fatal(err)
			}
			defer managed.Close()
			srv, err := panel.New(managed, []*wire.Backend{backend})
			if err != nil {
				t.Fatal(err)
			}
			defer srv.Close()
			var opts []grpc.ServerOption
			if transport == "grpclib" {
				opts = append(opts, panelTLS(t, python, root, dir))
			}
			rpc := srv.GRPCServer(opts...)
			listener, err := net.Listen("tcp4", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			defer listener.Close()
			go rpc.Serve(listener)
			defer rpc.Stop()
			cmd := exec.CommandContext(ctx, python, script, root, transport, strconv.Itoa(listener.Addr().(*net.TCPAddr).Port), origin.Listener.Addr().String(), api, bin)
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
