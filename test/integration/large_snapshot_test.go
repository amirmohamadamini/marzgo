package integration

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"marzgo/internal/adapter/xray"
	"marzgo/internal/domain"
	"marzgo/internal/service/reconcile"
)

func TestLargeLiveSnapshot(t *testing.T) {
	bin := os.Getenv("XRAY_BIN")
	if bin == "" {
		t.Skip("set XRAY_BIN to run the live snapshot measurement")
	}
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	dir := t.TempDir()
	ports, release := reservePorts(t, 3)
	var inbounds []json.RawMessage
	var tags []string
	known := map[string]struct{}{}
	for i, port := range ports {
		tag := fmt.Sprintf("vpn%d", i)
		tags = append(tags, tag)
		known[tag] = struct{}{}
		inbounds = append(inbounds, json.RawMessage(fmt.Sprintf(`{"listen":"127.0.0.1","port":%d,"tag":%q,"protocol":"vless","settings":{"clients":[],"decryption":"none"}}`, port, tag)))
	}
	config, err := json.Marshal(map[string]any{"inbounds": inbounds, "outbounds": []json.RawMessage{json.RawMessage(`{"protocol":"freedom"}`)}})
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "xray.json")
	if err := os.WriteFile(path, config, 0600); err != nil {
		t.Fatal(err)
	}
	release()
	api := filepath.Join(dir, "api.sock")
	core, err := xray.StartManaged(ctx, bin, path, api, "plain", "")
	if err != nil {
		t.Fatal(err)
	}
	defer core.Close()
	r := reconcile.New(core, known)
	users := make([]domain.User, 10000)
	for i := range users {
		id := i + 1
		users[i] = domain.User{ID: uint32(id), Username: fmt.Sprintf("user%d", id), Key: fmt.Sprintf("00000000-0000-0000-0000-%012x", id), Tags: tags}
	}
	start := time.Now()
	if err := r.ApplySnapshot(ctx, users); err != nil {
		t.Fatal(err)
	}
	t.Logf("ApplySnapshot: %d users x %d VLESS inbounds, %v", len(users), len(tags), time.Since(start))
	for _, tag := range tags {
		if count := xrayUserCount(t, ctx, bin, "unix://"+api, tag); count != len(users) {
			t.Fatalf("%s holds %d accounts, want %d", tag, count, len(users))
		}
	}
}
