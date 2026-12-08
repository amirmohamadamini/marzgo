//go:build unix

package integration

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestStandaloneNode(t *testing.T) {
	runStandalone(t, "standalone_client.py", 1)
}

func TestStandaloneTransports(t *testing.T) {
	runStandalone(t, "transport_client.py", 9) // Eight managed inbounds and a client proxy.
}

func runStandalone(t *testing.T, scriptName string, extraPorts int) {
	t.Helper()
	root, python, xray, script := panelPaths(t, scriptName)
	node := filepath.Join(t.TempDir(), "marzgo")
	if out, err := exec.CommandContext(t.Context(), "go", "build", "-o", node, "../../cmd/marzgo").CombinedOutput(); err != nil {
		t.Fatalf("build standalone node: %v\n%s", err, out)
	}

	// The fixture starts its proxy client from XRAY_EXECUTABLE_PATH, and the
	// node inherits the fixture's environment. With XRAY_CLIENT_BIN set, the
	// fixture sees the client binary and a wrapper gives the node XRAY_BIN, so
	// a client-side Xray defect cannot fail the node's server check.
	clientXray := xray
	if client := os.Getenv("XRAY_CLIENT_BIN"); client != "" {
		path, err := exec.LookPath(client)
		if err != nil {
			t.Fatalf("XRAY_CLIENT_BIN: %v", err)
		}
		if clientXray, err = filepath.Abs(path); err != nil {
			t.Fatal(err)
		}
		wrapper := filepath.Join(t.TempDir(), "marzgo-wrapper")
		script := fmt.Sprintf("#!/bin/sh\nXRAY_EXECUTABLE_PATH=%s exec %s \"$@\"\n", shellQuote(xray), shellQuote(node))
		if err := os.WriteFile(wrapper, []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
		node = wrapper
	}

	for _, transport := range []string{"grpcio", "grpclib"} {
		t.Run(transport, func(t *testing.T) {
			dir := t.TempDir()
			if transport == "grpclib" {
				generatePanelCertificates(t, dir)
			}
			origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				fmt.Fprint(w, r.URL.Path)
			}))
			defer origin.Close()
			reserved, release := reservePorts(t, 1+extraPorts)
			var ports []string
			for _, port := range reserved {
				ports = append(ports, strconv.Itoa(port))
			}
			release()

			ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
			defer cancel()
			args := []string{script, root, transport, ports[0], node, origin.Listener.Addr().String()}
			cmd := exec.CommandContext(ctx, python, append(args, ports[1:]...)...)
			cmd.Dir = dir
			algorithm := "plain"
			if scriptName == "transport_client.py" && transport == "grpclib" {
				algorithm = "xxh128"
			}
			cmd.Env = append(os.Environ(), "XRAY_EXECUTABLE_PATH="+clientXray, "XRAY_ASSETS_PATH="+dir,
				"XRAY_ENABLED=true", "HYSTERIA_ENABLED=false", "SING_BOX_ENABLED=false", "XRAY_API_ADDRESS=",
				"XRAY_CONFIG_PATH="+filepath.Join(dir, "xray.json"), "TASKS_RECORD_USER_USAGES_INTERVAL=30",
				"SERVICE_ADDRESS=127.0.0.1", "SERVICE_PORT="+ports[0], "INSECURE="+strconv.FormatBool(transport == "grpcio"),
				"AUTH_GENERATION_ALGORITHM="+algorithm, "SSL_KEY_FILE=server-key.pem", "SSL_CERT_FILE=server.pem", "SSL_CLIENT_CERT_FILE=cert.pem")
			// Include the node and its Xray child if the panel fixture times out.
			cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
			cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
			var diagnostics bytes.Buffer
			cmd.Stderr = &diagnostics
			out, err := cmd.Output()
			if err != nil {
				t.Fatalf("standalone node: %v\n%s%s", err, out, diagnostics.String())
			}
			t.Logf("%s", out)
		})
	}
}

func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}
