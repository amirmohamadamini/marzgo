//go:build unix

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
	"strings"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"

	"marzgo/internal/gen/panelpb"
)

// Drive a standalone node through an inventory edit and a failed user replay.
// After disconnecting the only panel client, kill Xray and verify fresh access.
func TestStandaloneInventoryAndRecovery(t *testing.T) {
	bin := os.Getenv("XRAY_BIN")
	if bin == "" {
		t.Skip("set XRAY_BIN to exercise process recovery")
	}
	dir := t.TempDir()
	node := filepath.Join(dir, "marzgo")
	if out, err := exec.CommandContext(t.Context(), "go", "build", "-o", node, "../../cmd/marzgo").CombinedOutput(); err != nil {
		t.Fatalf("build node: %v\n%s", err, out)
	}
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, "marzgo "+r.URL.Path)
	}))
	defer origin.Close()
	originPort := origin.Listener.Addr().(*net.TCPAddr).Port
	ports, release := reservePorts(t, 4)
	panelPort, keepPort, oldPort, replacementPort := ports[0], ports[1], ports[2], ports[3]
	address := func(port int) string { return net.JoinHostPort("127.0.0.1", strconv.Itoa(port)) }
	source := func(tags []string, inboundPorts []int, static string) string {
		var inbounds []string
		for i, tag := range tags {
			clients := ""
			if i == 0 {
				clients = static
			}
			inbounds = append(inbounds, fmt.Sprintf(`{"tag":%q,"protocol":"vless","listen":"127.0.0.1","port":%d,"settings":{"decryption":"none","clients":[%s]}}`, tag, inboundPorts[i], clients))
		}
		return fmt.Sprintf("{ // panel-editable source\n"+`"inbounds":[%s],"outbounds":[{"protocol":"freedom","settings":{"finalRules":[{"action":"allow","port":"%d"}]}}],}`, strings.Join(inbounds, ","), originPort)
	}
	original := source([]string{"keep", "old"}, []int{keepPort, oldPort}, "")
	saveFile := func(name, content string, mode os.FileMode) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), mode); err != nil {
			t.Fatal(err)
		}
	}
	saveFile("config.json", original, 0600)
	saveFile("xray", "#!/bin/sh\nif [ \"$1 $2\" = 'run -config' ]; then echo $$ > \"$CHILD_PID_FILE\"; fi\nexec \"$XRAY_BIN\" \"$@\"\n", 0700)
	saveFile(".env", "XRAY_RESTART_ON_FAILURE=true\nXRAY_RESTART_ON_FAILURE_INTERVAL=1\n", 0600)
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, node)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(),
		"SERVICE_ADDRESS=127.0.0.1", "SERVICE_PORT="+strconv.Itoa(panelPort), "INSECURE=true",
		"XRAY_VLESS_REALITY_FLOW=xtls-rprx-vision", "AUTH_GENERATION_ALGORITHM=plain", "XRAY_EXECUTABLE_PATH="+filepath.Join(dir, "xray"),
		"XRAY_CONFIG_PATH="+filepath.Join(dir, "config.json"), "TMPDIR="+dir, "XRAY_API_ADDRESS=",
		"CHILD_PID_FILE="+filepath.Join(dir, "child.pid"))
	var logs bytes.Buffer
	cmd.Stdout, cmd.Stderr = &logs, &logs
	release()
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		_ = cmd.Process.Signal(os.Interrupt)
		err := cmd.Wait()
		if t.Failed() || err != nil {
			t.Logf("node exit %v\n%s", err, logs.String())
		}
	}()
	conn, err := grpc.NewClient(address(panelPort), grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	client := panelpb.NewMarzServiceClient(conn)
	fetch := func() []*panelpb.Inbound {
		t.Helper()
		b, err := client.FetchBackends(ctx, &panelpb.Empty{}, grpc.WaitForReady(true))
		if err != nil || len(b.GetBackends()) != 1 {
			t.Fatalf("fetch backend: %v %v", b, err)
		}
		return b.Backends[0].Inbounds
	}
	fetch()
	const id = "12345678-1234-1234-1234-123456789abc"
	u := &panelpb.UserData{User: &panelpb.User{Id: 7, Username: "alice", Key: id}}
	syncUsers := func(tags ...string) error {
		u.Inbounds = nil
		for _, tag := range tags {
			u.Inbounds = append(u.Inbounds, &panelpb.Inbound{Tag: tag})
		}
		_, err := client.RepopulateUsers(ctx, &panelpb.UsersData{UsersData: []*panelpb.UserData{u}})
		return err
	}
	edit := func(cfg string) error {
		_, err := client.RestartBackend(ctx, &panelpb.RestartBackendRequest{BackendName: "xray", Config: &panelpb.BackendConfig{Configuration: cfg}})
		return err
	}
	// A static account occupies the panel email only on "keep". The same
	// user's confirmed access on "old" must survive a save and keep its usage.
	conflict := source([]string{"keep", "old"}, []int{keepPort, oldPort}, `{"id":"abcdef00-0000-0000-0000-000000000000","email":"7.alice"}`)
	if err := edit(conflict); err != nil {
		t.Fatal(err)
	}
	if err := syncUsers("old"); err != nil {
		t.Fatal(err)
	}
	if err := syncUsers("keep", "old"); status.Code(err) != codes.Unknown {
		t.Fatalf("expected duplicate rejection: %v", err)
	}
	credential := strings.ReplaceAll(id, "-", "")
	before := checkVLESS(t, address(oldPort), originPort, credential, true)
	if err := edit(conflict); err != nil {
		t.Fatalf("rejected tag blocked save: %v", err)
	}
	checkVLESS(t, address(keepPort), originPort, credential, false)
	after := checkVLESS(t, address(oldPort), originPort, credential, true)
	total := uint64(0)
	for deadline := time.Now().Add(3 * time.Second); total < uint64(before+after) && time.Now().Before(deadline); {
		stats, err := client.FetchUsersStats(ctx, &panelpb.Empty{})
		if err != nil {
			t.Fatal(err)
		}
		for _, row := range stats.UsersStats {
			if row.Uid == 7 {
				total += row.Usage
			}
		}
		if total < uint64(before+after) {
			time.Sleep(10 * time.Millisecond)
		}
	}
	if total != uint64(before+after) {
		t.Fatalf("usage across save = %d, want %d", total, before+after)
	}
	if err := edit(original); err != nil {
		t.Fatal(err)
	}
	if err := syncUsers("keep", "old"); err != nil {
		t.Fatal(err)
	}
	probe := func(port int, allowed bool) {
		checkVLESS(t, address(port), originPort, strings.ReplaceAll(id, "-", ""), allowed)
	}
	probe(keepPort, true)
	probe(oldPort, true)
	tags := []string{"keep", "new"}
	newPorts := []int{replacementPort, oldPort}
	if err := edit(source(tags, newPorts, `{"id":"abcdef00-0000-0000-0000-000000000000","email":"7.alice"}`)); status.Code(err) != codes.Unknown {
		t.Fatalf("candidate replay should fail on occupied identity: %v", err)
	}
	if got := fetch(); len(got) != 2 || got[1].Tag != "old" {
		t.Fatalf("rollback inventory: %v", got)
	}
	if saved, err := os.ReadFile(filepath.Join(dir, "config.json")); err != nil || string(saved) != original {
		t.Fatalf("rollback changed source: %v", err)
	}
	probe(keepPort, true)
	probe(oldPort, true)
	if err := edit(source(tags, newPorts, "")); err != nil {
		t.Fatal(err)
	}
	in := fetch()
	var fields struct{ Port int }
	if len(in) != 2 || in[0].Tag != "keep" || in[1].Tag != "new" || json.Unmarshal([]byte(in[0].GetConfig()), &fields) != nil || fields.Port != replacementPort {
		t.Fatalf("new inventory: %v", in)
	}
	probe(replacementPort, true)
	probe(oldPort, false)
	if err := syncUsers("old"); status.Code(err) != codes.InvalidArgument {
		t.Fatalf("accepted retired tag: %v", err)
	}
	if err := syncUsers("keep", "new"); err != nil {
		t.Fatal(err)
	}
	probe(oldPort, true)
	// Switch a live tag to REALITY and check Xray's actual account. Returning
	// it to plaintext must replay the same credential with its empty flow.
	edited := source(tags, newPorts, "")
	reality := `"streamSettings":{"network":"raw","security":"reality","realitySettings":{
		"target":"127.0.0.1:443","serverNames":["example.test"],"shortIds":["001122"],
		"privateKey":"dwdtCnMYpX08FsFyUbJmRd9ML4frwJkqsXf7pR25LCo"}}`
	if err := edit(strings.Replace(edited, `"tag":"keep"`, `"tag":"keep",`+reality, 1)); err != nil {
		t.Fatal(err)
	}
	sockets, err := filepath.Glob(filepath.Join(dir, "marzgo-*", "api.sock"))
	if err != nil || len(sockets) != 1 {
		t.Fatalf("managed sockets: %v, %v", sockets, err)
	}
	info, err := os.Stat(filepath.Dir(sockets[0]))
	if err != nil || info.Mode().Perm() != 0700 {
		t.Fatal("Xray API directory must be private")
	}
	endpoint := "unix://" + sockets[0]
	account, err := exec.CommandContext(ctx, bin, "api", "inbounduser", "--server="+endpoint, "-tag=keep", "-email=7.alice").Output()
	if err != nil || !bytes.Contains(account, []byte("xtls-rprx-vision")) || !strings.Contains(fetch()[0].GetConfig(), "xtls-rprx-vision") {
		t.Fatalf("REALITY flow was not published and installed: %s, %v", account, err)
	}
	if err := edit(edited); err != nil {
		t.Fatal(err)
	}
	probe(replacementPort, true)
	if err := conn.Close(); err != nil {
		t.Fatal(err)
	}
	readPID := func() int {
		data, _ := os.ReadFile(filepath.Join(dir, "child.pid"))
		pid, _ := strconv.Atoi(strings.TrimSpace(string(data)))
		return pid
	}
	oldPID := readPID()
	if oldPID < 1 {
		t.Fatal("missing live Xray PID")
	}
	child, err := os.FindProcess(oldPID)
	if err != nil {
		t.Fatal(err)
	}
	if err := child.Kill(); err != nil {
		t.Fatal(err)
	}
	for {
		if pid := readPID(); pid > 0 && pid != oldPID {
			out, err := exec.CommandContext(ctx, bin, "api", "inboundusercount", "--server="+endpoint, "-tag=new").Output()
			var count struct{ Count int }
			if err == nil && json.Unmarshal(out, &count) == nil && count.Count == 1 {
				break
			}
		}
		select {
		case <-time.After(25 * time.Millisecond):
		case <-ctx.Done():
			t.Fatal("Xray failed to recover without a panel connection")
		}
	}
	probe(replacementPort, true)
	probe(oldPort, true)
}
