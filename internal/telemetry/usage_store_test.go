package telemetry

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"opencode2api/internal/protocol"
)

func recordOne(m *Metrics) {
	m.Record("/v1/chat/completions", 200, 5*time.Millisecond, &RequestMeta{
		Model: "test-free", Tier: "zen", ServerKeyID: "key-a", Session: "ses_1", Request: "req_1",
		Channel: "key", Usage: protocol.Usage{Input: 10, Output: 20, Total: 30}, UsageReported: true,
	})
}

func TestUsageSnapshotRoundTrip(t *testing.T) {
	path := filepath.Join(t.TempDir(), "usage.json")
	m := Monitor()
	recordOne(m)
	if err := m.SaveUsage(path); err != nil {
		t.Fatalf("save: %v", err)
	}

	restored := Monitor()
	if err := restored.LoadUsage(path); err != nil {
		t.Fatalf("load: %v", err)
	}
	snap := restored.Snapshot()
	if snap.Lifetime.Total != 1 || snap.Lifetime.Success != 1 {
		t.Fatalf("lifetime = %+v, want one success", snap.Lifetime)
	}
	if snap.Usage.Lifetime.Requests != 1 {
		t.Fatalf("usage requests = %d, want 1", snap.Usage.Lifetime.Requests)
	}
	if got := snap.Usage.Lifetime.Tokens.Input; got != 10 {
		t.Fatalf("input tokens = %d, want 10", got)
	}
	if usage, ok := snap.Usage.Lifetime.ServerKeys["key-a"]; !ok || usage.Requests != 1 {
		t.Fatalf("server key usage = %+v, want key-a/1", usage)
	}
	history := restored.UsageHistory()
	if history.RetentionDays != 60 || len(history.Hourly) != 1 {
		t.Fatalf("history = %+v, want one hour over 60 days", history)
	}
	bucket := history.Hourly[0]
	if bucket.Requests != 1 || bucket.Success != 1 || bucket.UsageReported != 1 || bucket.Total != 30 {
		t.Fatalf("history bucket = %+v, want one reported request with 30 tokens", bucket)
	}
	if bucket.UsageRequests != 1 || bucket.Models["test-free"].Total != 30 || bucket.Tiers["zen"].Total != 30 {
		t.Fatalf("history breakdown = %+v, want one routed request across test-free/zen", bucket)
	}
}

func TestUsageSnapshotOldVersionHasNoHistory(t *testing.T) {
	path := filepath.Join(t.TempDir(), "usage.json")
	data, err := json.Marshal(map[string]any{"version": 1, "total": 5})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0o644); err != nil {
		t.Fatal(err)
	}
	m := Monitor()
	if err := m.LoadUsage(path); err != nil {
		t.Fatalf("load v1: %v", err)
	}
	if got := m.Snapshot().Lifetime.Total; got != 5 {
		t.Fatalf("lifetime total = %d, want 5", got)
	}
	if got := m.UsageHistory().Hourly; len(got) != 0 {
		t.Fatalf("history = %+v, want empty", got)
	}
}

func TestUsageHistoryDropsExpiredHours(t *testing.T) {
	path := filepath.Join(t.TempDir(), "usage.json")
	state := persistedUsage{Version: usageSnapshotVersion, History: []UsageHistoryBucket{
		{Hour: time.Now().UTC().Add(-61 * 24 * time.Hour), Requests: 7},
		{Hour: time.Now().UTC().Truncate(time.Hour), Requests: 3},
	}}
	data, err := json.Marshal(state)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0o644); err != nil {
		t.Fatal(err)
	}
	m := Monitor()
	if err := m.LoadUsage(path); err != nil {
		t.Fatalf("load: %v", err)
	}
	hourly := m.UsageHistory().Hourly
	if len(hourly) != 1 || hourly[0].Requests != 3 {
		t.Fatalf("history = %+v, want only the recent hour with 3 requests", hourly)
	}
}

func TestUsageSnapshotCorruptFileIsRejected(t *testing.T) {
	path := filepath.Join(t.TempDir(), "usage.json")
	if err := os.WriteFile(path, []byte("{not json"), 0o644); err != nil {
		t.Fatal(err)
	}
	m := Monitor()
	if err := m.LoadUsage(path); err == nil {
		t.Fatal("expected an error for a corrupt snapshot")
	}
	if snap := m.Snapshot(); snap.Lifetime.Total != 0 {
		t.Fatalf("corrupt snapshot changed counters: %+v", snap.Lifetime)
	}
}

func TestUsageSnapshotMissingFileIsNotAnError(t *testing.T) {
	m := Monitor()
	if err := m.LoadUsage(filepath.Join(t.TempDir(), "absent.json")); err != nil {
		t.Fatalf("missing file should be ignored, got %v", err)
	}
}
