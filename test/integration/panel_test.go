package integration

import (
	"bytes"
	"context"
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

	"marzgo/internal/transport/panel"

	"marzgo/internal/adapter/xray"
)

func panelPaths(t *testing.T, scriptName string) (root, python, bin, script string) {
	t.Helper()
	if os.Getenv("PANEL_ROOT") == "" {
		t.Skip("set PANEL_ROOT, PANEL_PYTHON, PANEL_FIXTURES_DIR and XRAY_BIN to run the upstream panel integration")
	}
	fixtures := os.Getenv("PANEL_FIXTURES_DIR")
	if fixtures == "" {
		t.Fatal("set PANEL_FIXTURES_DIR to the integration directory of the pinned legacy checkout")
	}
	absolute := func(path string) string {
		t.Helper()
		p, err := filepath.Abs(path)
		if err != nil {
			t.Fatal(err)
		}
		return p
	}
	resolve := func(key string) string {
		t.Helper()
		path, err := exec.LookPath(os.Getenv(key))
		if err != nil {
			t.Fatalf("%s: %v", key, err)
		}
		return absolute(path)
	}
	script = absolute(filepath.Join(fixtures, scriptName))
	if _, err := os.Stat(script); err != nil {
		t.Fatalf("panel fixture %s: %v", script, err)
	}
	return absolute(os.Getenv("PANEL_ROOT")), resolve("PANEL_PYTHON"), resolve("XRAY_BIN"), script
}

func startPanelRPC(t *testing.T, srv *panel.Server, transport, dir string) (*net.TCPAddr, func()) {
	t.Helper()
	var opts []grpc.ServerOption
	if transport == "grpclib" {
		opts = append(opts, panelTLS(t, dir))
	}
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	rpc := srv.GRPCServer(opts...)
	go rpc.Serve(srv.Listener(listener))
	return listener.Addr().(*net.TCPAddr), rpc.Stop
}

func TestPanelMembership(t *testing.T) {
	root, python, bin, script := panelPaths(t, "panel_client.py")

	for _, transport := range []string{"grpcio", "grpclib"} {
		t.Run(transport, func(t *testing.T) {
			origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				fmt.Fprint(w, "marzgo "+r.URL.Path)
			}))
			defer origin.Close()
			port := origin.Listener.Addr().(*net.TCPAddr).Port
			dir := t.TempDir()
			ports, release := reservePorts(t, 1)
			inboundPort := ports[0]
			inbound := net.JoinHostPort("127.0.0.1", strconv.Itoa(inboundPort))
			path := filepath.Join(dir, "xray.json")
			source := fmt.Sprintf(`{"inbounds":[{"listen":"127.0.0.1","port":%d,"tag":"vpn0","protocol":"vless","settings":{"clients":[],"decryption":"none"}}],"outbounds":[{"protocol":"freedom","settings":{"finalRules":[{"action":"allow","port":"%d"}]}}]}`, inboundPort, port)
			if err := os.WriteFile(path, []byte(source), 0600); err != nil {
				t.Fatal(err)
			}
			socket := filepath.Join(dir, "api.sock")
			release()
			managed, err := xray.StartManaged(t.Context(), bin, path, socket, "xxh128", "fixture")
			if err != nil {
				t.Fatal(err)
			}
			defer managed.Close()
			api := "unix://" + socket
			srv, err := panel.New(managed)
			if err != nil {
				t.Fatal(err)
			}
			defer srv.Close()

			addr, stop := startPanelRPC(t, srv, transport, dir)
			defer stop()
			if transport == "grpclib" {
				checkTLSClients(t, addr.String(), dir)
			}

			ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
			defer cancel()
			cmd := exec.CommandContext(ctx, python, script, root, transport, strconv.Itoa(addr.Port))
			cmd.Dir = dir
			var output bytes.Buffer
			cmd.Stdout, cmd.Stderr = &output, &output
			commands, err := cmd.StdinPipe()
			if err != nil {
				t.Fatal(err)
			}
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			done := make(chan struct{})
			var panelErr error
			go func() {
				panelErr = cmd.Wait()
				close(done)
			}()
			defer func() {
				commands.Close()
				cancel()
				<-done
				if t.Failed() {
					t.Log(output.String())
				}
			}()

			step := func(name string, limited, control int) {
				t.Helper()
				if _, err := fmt.Fprintln(commands, name, limited, control); err != nil {
					t.Fatal(err)
				}
				t.Logf("%s traffic: limited=%d control=%d bytes", name, limited, control)
			}
			// Both panel transports enqueue stream writes asynchronously. Observe
			// the Xray membership count before testing the actual credentials.
			waitCount := func(want int) {
				t.Helper()
				for deadline := time.Now().Add(20 * time.Second); ; {
					select {
					case <-done:
						t.Fatalf("panel exited before Xray reached %d users: %v", want, panelErr)
					default:
					}
					if xrayUserCount(t, ctx, bin, api, "vpn0") == want {
						break
					}
					if time.Now().After(deadline) {
						t.Fatalf("Xray did not reach %d users", want)
					}
					time.Sleep(50 * time.Millisecond)
				}
			}
			probe := func(credential string, allowed bool) int {
				t.Helper()
				return checkVLESS(t, inbound, port, credential, allowed)
			}
			waitCount(2)
			limited := probe(limitedCredential, true) + probe(limitedCredential, true)
			step("review", limited, probe(controlCredential, true))
			waitCount(1)
			step("reset", probe(limitedCredential, false), probe(controlCredential, true))
			waitCount(2)
			step("finish", probe(limitedCredential, true), probe(controlCredential, true))
			<-done
			if panelErr != nil {
				t.Fatal(panelErr)
			}
		})
	}
}
