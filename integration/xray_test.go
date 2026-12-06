// Package integration exercises reconciliation against an external Xray process.
// From the repository root: XRAY_BIN="$(realpath ../xray)" go test -count=1 -v ./integration
package integration

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"sync"
	"syscall"
	"testing"
	"time"

	"marzgo/internal/discovery"
	"marzgo/internal/reconcile"
	"marzgo/internal/xray"
)

// Independent vectors from Python's xxhash.xxh128(key.encode()).digest()
// for keys ending in 000000000001 and 000000001388 respectively.
const (
	controlCredential = "44a38f95fce7c761333dcae11b1c7529"
	limitedCredential = "328eb2e7efa0cf72a4fd145f6b1bc8c6"
)

type measuredBackend struct {
	*xray.Client
	mu            sync.Mutex
	adds, removes int
	dropNextAdd   bool
}

func (b *measuredBackend) Add(ctx context.Context, u reconcile.Target, tag string) error {
	err := b.Client.Add(ctx, u, tag)
	b.mu.Lock()
	defer b.mu.Unlock()
	b.adds++
	if err == nil && b.dropNextAdd {
		b.dropNextAdd = false
		return fmt.Errorf("%w: dropped acknowledgement after Xray applied add", reconcile.ErrUncertain)
	}
	return err
}

func (b *measuredBackend) Remove(ctx context.Context, u reconcile.Target, tag string) error {
	b.mu.Lock()
	b.removes++
	b.mu.Unlock()
	return b.Client.Remove(ctx, u, tag)
}

func TestLiveXray(t *testing.T) {
	bin := os.Getenv("XRAY_BIN")
	if bin == "" {
		t.Skip("set XRAY_BIN to the Xray executable to run the live integration")
	}
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, "marzgo "+r.URL.Path)
	}))
	defer origin.Close()
	target := origin.Listener.Addr().(*net.TCPAddr)
	api, inbound := startXray(t, bin, target.Port, "vless")
	client, err := xray.New(api, "xxh128", map[string]discovery.AccountProfile{"vpn0": {Protocol: "vless"}})
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	backend := &measuredBackend{Client: client}
	r := reconcile.New(backend, map[string]struct{}{"vpn0": {}})
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()

	const n = 5000
	users := make([]reconcile.Target, n)
	for i := range users {
		id := uint32(i + 1)
		users[i] = reconcile.Target{
			ID:       id,
			Username: fmt.Sprintf("user%d", i),
			Key:      fmt.Sprintf("00000000-0000-0000-0000-%012x", id),
			Tags:     []string{"vpn0"},
		}
	}
	measure := func(name string, adds, removes int, wantErr error, apply func() error) {
		t.Helper()
		a, d := backend.adds, backend.removes
		start := time.Now()
		err := apply()
		elapsed := time.Since(start)
		a, d = backend.adds-a, backend.removes-d
		t.Logf("%s elapsed=%s add_calls=%d remove_calls=%d", name, elapsed, a, d)
		if !errors.Is(err, wantErr) || a != adds || d != removes {
			t.Fatalf("%s: got %d adds, %d removes, error %v; want %d, %d, %v", name, a, d, err, adds, removes, wantErr)
		}
	}
	checkCount := func(want int) {
		t.Helper()
		if got := xrayUserCount(t, ctx, bin, api, "vpn0"); got != want {
			t.Fatalf("Xray user count: got %d; want %d", got, want)
		}
	}
	// Hex bytes from Python's xxhash.xxh128(key.encode()).digest(), independent of the adapter.
	const rotated = "71c0a803f388ea91c6d902ebfd7d2f3e"
	probe := func(credential string, allowed bool) {
		t.Helper()
		checkVLESS(t, inbound, target.Port, credential, allowed)
	}

	measure("cold", n, 0, nil, func() error { return r.ApplySnapshot(ctx, users) })
	checkCount(n)
	probe(controlCredential, true)
	probe(limitedCredential, true)
	measure("unchanged", 0, 0, nil, func() error { return r.ApplySnapshot(ctx, users) })

	account := users[n-1]
	account.Key = "00000000-0000-0000-0000-000000001389"
	measure("rotate", 1, 1, nil, func() error { return r.Update(ctx, account) })
	probe(limitedCredential, false)
	probe(rotated, true)

	disabled := account
	disabled.Tags = nil
	measure("revoke", 0, 1, nil, func() error { return r.Update(ctx, disabled) })
	probe(rotated, false)
	probe(controlCredential, true)
	checkCount(n - 1)
	measure("reenable", 1, 0, nil, func() error { return r.Update(ctx, account) })
	probe(rotated, true)
	checkCount(n)

	backend.dropNextAdd = true
	measure("lost-add-reply", 1, 1, reconcile.ErrUncertain, func() error { return r.Update(ctx, users[n-1]) })
	probe(rotated, false)
	probe(limitedCredential, true)
	measure("retry", 1, 1, nil, func() error { return r.Retry(ctx) })
	measure("recovered-replay", 0, 0, nil, func() error { return r.ApplySnapshot(ctx, users) })
	checkCount(n)
	probe(limitedCredential, true)
}

// Shadowsocks accepts duplicate AddUser calls for the same account and only
// removes one copy per RemoveUser. A retry must still allow full revocation.
func TestShadowsocksLostAddReply(t *testing.T) {
	bin := os.Getenv("XRAY_BIN")
	if bin == "" {
		t.Skip("set XRAY_BIN for real Shadowsocks membership")
	}
	api, _ := startXray(t, bin, 80, "shadowsocks")
	client, err := xray.New(api, "plain", map[string]discovery.AccountProfile{"vpn0": {Protocol: "shadowsocks"}})
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	r := reconcile.New(&measuredBackend{Client: client, dropNextAdd: true}, map[string]struct{}{"vpn0": {}})
	user := reconcile.Target{ID: 17, Username: "test", Key: "standalone-password", Tags: []string{"vpn0"}}
	if err := r.Update(t.Context(), user); !errors.Is(err, reconcile.ErrUncertain) {
		t.Fatalf("expected lost reply, got %v", err)
	}
	if err := r.Retry(t.Context()); err != nil {
		t.Fatal(err)
	}
	if n := xrayUserCount(t, t.Context(), bin, api, "vpn0"); n != 1 {
		t.Fatalf("after retry Xray holds %d accounts, want one", n)
	}
	if err := r.ApplySnapshot(t.Context(), nil); err != nil {
		t.Fatal(err)
	}
	if n := xrayUserCount(t, t.Context(), bin, api, "vpn0"); n != 0 {
		t.Fatalf("after revocation Xray still holds %d accounts", n)
	}
}

func xrayUserCount(t *testing.T, ctx context.Context, bin, api, tag string) int {
	t.Helper()
	out, err := exec.CommandContext(ctx, bin, "api", "inboundusercount", "--server="+api, "-tag="+tag).Output()
	if err != nil {
		if e, ok := err.(*exec.ExitError); ok {
			t.Fatalf("Xray user count: %v, %s", err, e.Stderr)
		}
		t.Fatal(err)
	}
	var result struct{ Count int }
	if err := json.Unmarshal(out, &result); err != nil {
		t.Fatalf("invalid Xray user count: %q (%v)", out, err)
	}
	return result.Count
}

// Keep listeners open until the caller is ready to hand the ports to its child.
func reservePorts(t *testing.T, count int) ([]int, func()) {
	t.Helper()
	var listeners []net.Listener
	var ports []int
	release := func() {
		for _, listener := range listeners {
			listener.Close()
		}
		listeners = nil
	}
	t.Cleanup(release)
	for range count {
		listener, err := net.Listen("tcp4", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		listeners = append(listeners, listener)
		ports = append(ports, listener.Addr().(*net.TCPAddr).Port)
	}
	return ports, release
}

func startXray(t *testing.T, bin string, targetPort int, protocol string) (api, inbound string) {
	t.Helper()
	ports, release := reservePorts(t, 2)
	api = net.JoinHostPort("127.0.0.1", strconv.Itoa(ports[0]))
	inbound = net.JoinHostPort("127.0.0.1", strconv.Itoa(ports[1]))
	settings := `{"clients":[]}`
	if protocol == "vless" {
		settings = `{"clients":[],"decryption":"none"}`
	}
	inboundConfig := fmt.Sprintf(`{"listen":"127.0.0.1","port":%d,"tag":"vpn0","protocol":%q,"settings":%s}`, ports[1], protocol, settings)
	config := fmt.Sprintf(`{
		"log":{"loglevel":"warning"},
		"api":{"tag":"api","listen":%q,"services":["HandlerService","StatsService"]},
		"stats":{},
		"policy":{"levels":{"0":{"statsUserUplink":true,"statsUserDownlink":true}}},
		"inbounds":[%s],
		"outbounds":[{"protocol":"freedom","settings":{"finalRules":[{"action":"allow","port":"%d"}]}}]
	}`, api, inboundConfig, targetPort)
	release()
	path := filepath.Join(t.TempDir(), "server.json")
	if err := os.WriteFile(path, []byte(config), 0600); err != nil {
		t.Fatal(err)
	}
	var log bytes.Buffer
	cmd := exec.Command(bin, "run", "-c", path)
	cmd.Stdout, cmd.Stderr = &log, &log
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		if t.Failed() {
			t.Log(log.String())
		}
	})
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); {
		c, err := net.DialTimeout("tcp", api, 100*time.Millisecond)
		if err == nil {
			c.Close()
			return api, inbound
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("Xray API did not start")
	return "", ""
}

// Each probe opens a fresh VLESS TCP connection and requests a unique path from the local HTTP origin.
func checkVLESS(t *testing.T, inbound string, port int, credential string, allowed bool) int {
	t.Helper()
	id, err := hex.DecodeString(credential)
	if err != nil || len(id) != 16 {
		t.Fatalf("bad test UUID %q: %v", credential, err)
	}
	conn, err := net.DialTimeout("tcp4", inbound, 3*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if err := conn.SetDeadline(time.Now().Add(3 * time.Second)); err != nil {
		t.Fatal(err)
	}
	header := append([]byte{0}, id...) // VLESS version and UUID
	header = append(header, 0, 1)      // empty addons, TCP command
	header = binary.BigEndian.AppendUint16(header, uint16(port))
	header = append(header, 1, 127, 0, 0, 1) // IPv4 origin
	path := "/" + strconv.FormatInt(time.Now().UnixNano(), 10)
	request := "GET " + path + " HTTP/1.0\r\nHost: localhost\r\nConnection: close\r\n\r\n"
	if _, err := conn.Write(append(header, request...)); err != nil {
		t.Fatal(err)
	}
	data, err := io.ReadAll(conn)
	if !allowed {
		if len(data) != 0 || (err != nil && !errors.Is(err, syscall.ECONNRESET)) {
			t.Fatalf("revoked credential: expected EOF/reset without a VLESS response, received %d bytes, error %v", len(data), err)
		}
		return 0
	}
	if err != nil || !bytes.HasPrefix(data, []byte("\x00\x00HTTP/1.")) || !bytes.HasSuffix(data, []byte("marzgo "+path)) {
		t.Fatalf("expected authenticated response from local origin, received %q, error %v", data, err)
	}
	// Xray counts the proxied HTTP bytes, excluding VLESS framing.
	return len(request) + len(data) - 2
}
