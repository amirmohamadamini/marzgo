//go:build unix

package integration

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"syscall"
	"testing"
	"time"
)

// TestPanelCertificateCheck connects a panel that remembers node certificates
// or verifies their names to the real program and the certificates it generates.
func TestPanelCertificateCheck(t *testing.T) {
	root, python, bin, _ := panelPaths(t, "panel_client.py")
	source, err := os.ReadFile(filepath.Join(root, "app/marznode/grpclib.py"))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(source, []byte("check_certificate")) {
		t.Skip("this panel does not check node certificates")
	}
	fixtures, err := filepath.Abs(os.Getenv("PANEL_FIXTURES_DIR"))
	if err != nil {
		t.Fatal(err)
	}
	script, err := filepath.Abs("testdata/certificate_client.py")
	if err != nil {
		t.Fatal(err)
	}
	node := filepath.Join(t.TempDir(), "marzgo")
	if out, err := exec.CommandContext(t.Context(), "go", "build", "-o", node, "../../cmd/marzgo").CombinedOutput(); err != nil {
		t.Fatalf("build node: %v\n%s", err, out)
	}

	dir := t.TempDir()
	generatePanelCertificates(t, dir) // Only the panel's own pair is used.
	config := filepath.Join(dir, "xray.json")
	if err := os.WriteFile(config, []byte(`{"inbounds":[],"outbounds":[{"protocol":"freedom"}]}`), 0600); err != nil {
		t.Fatal(err)
	}
	ports, release := reservePorts(t, 1)
	port := strconv.Itoa(ports[0])
	release()

	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, python, script, root, "grpclib", port, node)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "PANEL_FIXTURES_DIR="+fixtures, "INSECURE=false",
		"XRAY_ENABLED=true", "HYSTERIA_ENABLED=false", "SING_BOX_ENABLED=false", "XRAY_API_ADDRESS=",
		"XRAY_EXECUTABLE_PATH="+bin, "XRAY_ASSETS_PATH="+dir, "XRAY_CONFIG_PATH="+config,
		"SERVICE_ADDRESS=0.0.0.0", "SERVICE_PORT="+port, "SSL_CLIENT_CERT_FILE="+filepath.Join(dir, "cert.pem"),
		"SSL_CERT_FILE="+filepath.Join(dir, "node.cert"), "SSL_KEY_FILE="+filepath.Join(dir, "node.key"), "SSL_CERT_HOSTS=")
	// Include the node and its Xray child if the fixture times out.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	var diagnostics bytes.Buffer
	cmd.Stderr = &diagnostics
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("certificate fixture: %v\n%s%s", err, out, diagnostics.String())
	}
	t.Logf("%s", out)
}
