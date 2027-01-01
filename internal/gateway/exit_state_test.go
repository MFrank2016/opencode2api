package gateway

import (
	"encoding/json"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestExitStateKeyHashesWithoutCredentials(t *testing.T) {
	a := &proxyTransport{name: "http://alice:secret-one@proxy.example:8080"}
	b := &proxyTransport{name: "http://alice:secret-two@proxy.example:8080"}
	c := &proxyTransport{name: "http://bob:secret-one@proxy.example:8080"}
	d := &proxyTransport{name: "http://alice:secret-one@other.example:8080"}
	keyA := exitStateKey(a)
	if len(keyA) != 64 {
		t.Fatalf("key length = %d, want 64 hex chars", len(keyA))
	}
	for _, secret := range []string{"secret-one", "secret-two", "alice", "proxy.example"} {
		if strings.Contains(keyA, secret) {
			t.Fatalf("key %q leaks %q", keyA, secret)
		}
	}
	if keyA != exitStateKey(b) {
		t.Fatal("password rotation changed the exit key")
	}
	if keyA == exitStateKey(c) {
		t.Fatal("different usernames share an exit key")
	}
	if keyA == exitStateKey(d) {
		t.Fatal("different hosts share an exit key")
	}
	if got := exitStateKey(&proxyTransport{name: "direct6"}); got != "direct6" {
		t.Fatalf("direct key = %q, want direct6", got)
	}
}

func TestExitStateStorePersistsAndReloadsWithoutCredentials(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.json.exits.json")
	store := newExitStateStore(path, nil)
	proxy := &proxyTransport{name: "http://alice:secret-one@proxy.example:8080", exitState: store}
	until := time.Now().Add(30 * time.Minute).Truncate(time.Second)
	proxy.markFreeLimit(until)

	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, secret := range []string{"secret-one", "alice", "proxy.example", "http://"} {
		if strings.Contains(string(raw), secret) {
			t.Fatalf("state file leaks %q: %s", secret, raw)
		}
	}
	var file exitStateFile
	if err := json.Unmarshal(raw, &file); err != nil {
		t.Fatal(err)
	}
	if file.Version != exitStateVersion {
		t.Fatalf("version = %d, want %d", file.Version, exitStateVersion)
	}
	if len(file.Exits) != 1 {
		t.Fatalf("entries = %d, want 1", len(file.Exits))
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("permissions = %v, want 0600", info.Mode().Perm())
	}

	restarted := newExitStateStore(path, nil)
	fresh := &proxyTransport{name: "http://alice:secret-two@proxy.example:8080"}
	(&Gateway{transports: &proxyTransports{items: []*proxyTransport{fresh}}}).attachExitState(restarted)
	if !fresh.freeLimitBlocked(time.Now()) {
		t.Fatal("persisted free-limit cool-down did not survive restart")
	}
	if fresh.blocked(time.Now()) {
		t.Fatal("free-limit cool-down became an abuse block")
	}
	if got := time.Unix(0, fresh.freeLimitUntil.Load()); !got.Equal(until) {
		t.Fatalf("free-limit until = %v, want %v", got, until)
	}
}

func TestExitStateStoreCoalescesBurstWrites(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.json.exits.json")
	store := newExitStateStore(path, nil)
	store.mu.Lock()
	store.lastSave = time.Now()
	store.mu.Unlock()
	until := time.Now().Add(time.Hour)
	store.record("a", time.Time{}, until)
	store.record("b", time.Time{}, until)
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("file written before coalescing window: err=%v", err)
	}
	store.flush()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var file exitStateFile
	if err := json.Unmarshal(raw, &file); err != nil {
		t.Fatal(err)
	}
	if len(file.Exits) != 2 {
		t.Fatalf("entries = %d, want 2", len(file.Exits))
	}
}

func TestExitStateStoreCorruptFileIsIgnored(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.json.exits.json")
	if err := os.WriteFile(path, []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	store := newExitStateStore(path, nil)
	if len(store.exits) != 0 {
		t.Fatalf("entries = %d, want empty store", len(store.exits))
	}
	until := time.Now().Add(time.Hour)
	store.record("abc", time.Time{}, until)
	if got := store.entry("abc"); !got.FreeLimitUntil.Equal(until) {
		t.Fatalf("entry = %v, want free-limit %v", got, until)
	}
}

func TestExitStateStorePrunesExpiredAndTrimsEarliest(t *testing.T) {
	now := time.Now()
	store := newExitStateStore("", nil)
	store.exits["old"] = exitStateEntry{BlockedUntil: now.Add(-time.Minute), FreeLimitUntil: now.Add(-time.Hour)}
	store.exits["partial"] = exitStateEntry{BlockedUntil: now.Add(-time.Minute), FreeLimitUntil: now.Add(time.Hour)}
	store.pruneLocked(now)
	if _, ok := store.exits["old"]; ok {
		t.Fatal("fully expired entry was kept")
	}
	if entry := store.exits["partial"]; !entry.BlockedUntil.IsZero() || entry.FreeLimitUntil.IsZero() {
		t.Fatalf("partial entry = %+v, want only future free-limit", entry)
	}
	store.exits = make(map[string]exitStateEntry)
	for i := 0; i < maxExitStateEntries+2; i++ {
		store.exits[string(rune(i))] = exitStateEntry{FreeLimitUntil: now.Add(time.Duration(i+1) * time.Minute)}
	}
	store.trimLocked()
	if len(store.exits) != maxExitStateEntries {
		t.Fatalf("entries = %d, want %d", len(store.exits), maxExitStateEntries)
	}
	if _, ok := store.exits[string(rune(0))]; ok {
		t.Fatal("earliest-expiring entry was not trimmed")
	}
	if _, ok := store.exits[string(rune(maxExitStateEntries+1))]; !ok {
		t.Fatal("latest-expiring entry was trimmed")
	}
}

func TestRestoreProxyKeepsAbuseAndFreeLimitCooldowns(t *testing.T) {
	store := newExitStateStore(filepath.Join(t.TempDir(), "config.json.exits.json"), nil)
	proxy := &proxyTransport{index: 0, name: "http://alice:secret@proxy.example:8080", exitState: store}
	proxy.healthy.Store(true)
	transports := &proxyTransports{items: []*proxyTransport{proxy}}
	g := &Gateway{
		logger:     slog.New(slog.NewTextHandler(io.Discard, nil)),
		transports: transports,
		anonymous:  anonymousPool(true, transports, 15*time.Second, anonymousBackoff{}),
	}
	now := time.Now()
	freeUntil := now.Add(time.Hour)
	blockedUntil := now.Add(2 * time.Hour)
	proxy.markFreeLimit(freeUntil)
	proxy.markBlocked(blockedUntil)

	g.restoreProxy(proxy)

	if !proxy.freeLimitBlocked(now) || !proxy.blocked(now) {
		t.Fatal("restoreProxy cleared free-limit or abuse cool-downs")
	}
	entry := store.entry(exitStateKey(proxy))
	if !entry.FreeLimitUntil.Equal(freeUntil) || !entry.BlockedUntil.Equal(blockedUntil) {
		t.Fatalf("persisted state changed after restoreProxy: %+v", entry)
	}
}

func TestExitStateSharedStoreAppliesToRebuiltGateway(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.json.exits.json")
	store := newExitStateStore(path, nil)
	first := &proxyTransport{name: "http://alice:secret-one@proxy.example:8080", exitState: store}
	first.markBlocked(time.Now().Add(time.Hour))

	fresh := &proxyTransport{name: "http://alice:secret-two@proxy.example:8080"}
	(&Gateway{transports: &proxyTransports{items: []*proxyTransport{fresh}}}).attachExitState(store)
	if !fresh.blocked(time.Now()) {
		t.Fatal("shared store did not restore the cool-down on a rebuilt gateway")
	}

	store.record("expired", time.Time{}, time.Now().Add(-time.Minute))
	expired := &proxyTransport{name: "direct6"}
	(&Gateway{transports: &proxyTransports{items: []*proxyTransport{expired}}}).attachExitState(store)
	if expired.freeLimitBlocked(time.Now()) {
		t.Fatal("expired persisted record cooled a fresh transport")
	}
}

func TestExitStateStoreEmptyPathKeepsStateInMemory(t *testing.T) {
	store := newExitStateStore("", nil)
	until := time.Now().Add(10 * time.Minute)
	proxy := &proxyTransport{name: "http://alice:secret@proxy.example:8080", exitState: store}
	proxy.markBlocked(until)
	if !proxy.blocked(time.Now()) {
		t.Fatal("markBlocked did not update the transport")
	}
	if got := store.entry(exitStateKey(proxy)); !got.BlockedUntil.Equal(until) {
		t.Fatalf("stored entry = %+v, want blocked until %v", got, until)
	}
}
