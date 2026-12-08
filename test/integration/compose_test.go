package integration

import (
	"context"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"

	"marzgo/internal/gen/panelpb"
)

// TestComposeImage exercises the running CI image over management mTLS and
// opens a fresh HTTP connection through its VLESS WebSocket + TLS inbound.
func TestComposeImage(t *testing.T) {
	project := os.Getenv("MARZGO_COMPOSE_SMOKE_PROJECT")
	if project == "" {
		t.Skip("set MARZGO_COMPOSE_SMOKE_PROJECT to test the running Compose image")
	}
	data := os.Getenv("MARZGO_DATA_DIR")
	pair, err := tls.LoadX509KeyPair(filepath.Join(data, "client.pem"), filepath.Join(os.Getenv("RUNNER_TEMP"), "panel.key"))
	if err != nil {
		t.Fatal(err)
	}
	ca, err := os.ReadFile(filepath.Join(data, "server.cert"))
	if err != nil {
		t.Fatal(err)
	}
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(ca) {
		t.Fatal("invalid management CA certificate")
	}
	tlsConfig := &tls.Config{MinVersion: tls.VersionTLS12, RootCAs: roots, Certificates: []tls.Certificate{pair}}
	conn, err := grpc.NewClient(net.JoinHostPort("127.0.0.1", os.Getenv("SERVICE_PORT")), grpc.WithTransportCredentials(credentials.NewTLS(tlsConfig)))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	api := panelpb.NewMarzServiceClient(conn)
	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Second)
	defer cancel()
	inventory, err := api.FetchBackends(ctx, &panelpb.Empty{}, grpc.WaitForReady(true))
	if err != nil {
		t.Fatal(err)
	}
	backends := inventory.GetBackends()
	if len(backends) != 1 || backends[0].GetName() != "xray" {
		t.Fatalf("unexpected backend inventory: %v", inventory)
	}
	inbounds := backends[0].GetInbounds()
	if len(inbounds) != 2 || inbounds[0].GetTag() != "vmess HTTP" || inbounds[1].GetTag() != "ws" {
		t.Fatalf("unexpected inbound inventory: %v", inbounds)
	}
	const key = "176a71a3-2207-4e50-8bda-04b4cee56a6a"
	// Derived independently with Python's xxhash.xxh128.
	const credential = "1d768628-4f5e-156a-f04b-41038572bfa4"
	_, err = api.RepopulateUsers(ctx, &panelpb.UsersData{UsersData: []*panelpb.UserData{
		{User: &panelpb.User{Id: 17, Username: "image-smoke", Key: key}, Inbounds: []*panelpb.Inbound{{Tag: "ws"}}},
	}})
	if err != nil {
		t.Fatal(err)
	}
	checkComposeProxy(t, project, data, credential)
}

func checkComposeProxy(t *testing.T, project, data, credential string) {
	t.Helper()
	const originAddress = "127.0.0.1:25983"
	listener, err := net.Listen("tcp4", originAddress)
	if err != nil {
		t.Fatal(err)
	}
	origin := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, r.URL.Path)
	})}
	go origin.Serve(listener)
	defer origin.Close()

	// XRAY_CLIENT_BIN runs the test client on the host instead of the image's
	// Xray, so a client-side Xray defect cannot fail the image's server check.
	client := os.Getenv("XRAY_CLIENT_BIN")
	certificate := "/var/lib/marznode/proxy.pem"
	if client != "" {
		certificate = filepath.Join(data, "proxy.pem")
	}
	ports, release := reservePorts(t, 1)
	proxyAddress := fmt.Sprintf("127.0.0.1:%d", ports[0])
	config := fmt.Sprintf(`{
		"inbounds": [{"listen": "127.0.0.1", "port": %d, "protocol": "http"}],
		"outbounds": [{
			"protocol": "vless",
			"settings": {"vnext": [{
				"address": "127.0.0.1", "port": 25981,
				"users": [{"id": %q, "encryption": "none"}]
			}]},
			"streamSettings": {
				"network": "ws", "wsSettings": {"path": "/vpn"}, "security": "tls",
				"tlsSettings": {
					"serverName": "localhost", "alpn": ["http/1.1"], "disableSystemRoot": true,
					"certificates": [{"usage": "verify", "certificateFile": %q}]
				}
			}
		}]
	}`, ports[0], credential, certificate)
	release()
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	cmd := exec.CommandContext(ctx, "docker", "compose", "-p", project, "exec", "-T", "marznode",
		"/usr/local/bin/xray", "run", "-c", "stdin:")
	cmd.Dir = "../.."
	if client != "" {
		cmd = exec.CommandContext(ctx, client, "run", "-c", "stdin:")
	}
	cmd.Stdin = strings.NewReader(config)
	cmd.Stdout, cmd.Stderr = os.Stderr, os.Stderr
	if err := cmd.Start(); err != nil {
		cancel()
		t.Fatal(err)
	}
	done := make(chan struct{})
	var clientErr error
	go func() {
		clientErr = cmd.Wait()
		close(done)
	}()
	defer func() {
		cancel()
		<-done
	}()
	dialer := net.Dialer{Timeout: time.Second}
	for {
		proxy, err := dialer.DialContext(ctx, "tcp", proxyAddress)
		if err == nil {
			proxy.Close()
			break
		}
		select {
		case <-done:
			t.Fatalf("Xray client exited before opening %s: %v", proxyAddress, clientErr)
		case <-ctx.Done():
			t.Fatalf("Xray client listener %s: %v", proxyAddress, err)
		case <-time.After(50 * time.Millisecond):
		}
	}

	transport := &http.Transport{Proxy: http.ProxyURL(&url.URL{Scheme: "http", Host: proxyAddress})}
	defer transport.CloseIdleConnections()
	path := "/" + rand.Text()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+originAddress+path, nil)
	if err != nil {
		t.Fatal(err)
	}
	response, err := (&http.Client{Transport: transport}).Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	body, err := io.ReadAll(response.Body)
	if err != nil || response.StatusCode != http.StatusOK || string(body) != path {
		t.Fatalf("proxy response: status=%s body=%q read error=%v", response.Status, body, err)
	}
}
