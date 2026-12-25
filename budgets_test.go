package main

import (
	"net/http"
	"testing"
	"time"
)

func TestBudgetEnforcementAndACLs(t *testing.T) {
	cfg, err := parseConfig([]byte(`
tokens:
  - name: team-a
    key: vk-team-a-secret
    total_budget_usd: 1.00
    daily_budget_usd: 0.50
    max_concurrency: 1
    rpm: 2
    allowed_models: ["claude-*"]
    denied_models: ["claude-legacy"]
pricing:
  claude-sonnet-4-5:
    input_per_1m: 100.0
    output_per_1m: 200.0
    cache_read_per_1m: 10.0
`))
	if err != nil {
		t.Fatalf("parseConfig failed: %v", err)
	}
	m := newBudgetManager(cfg)
	now := time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)
	m.nowFunc = func() time.Time { return now }

	// Denied model rejected.
	ok, status, _, _ := m.authorize("vk-team-a-secret", "claude-legacy", "")
	if ok || status != http.StatusForbidden {
		t.Fatalf("expected 403 for denied model, got ok=%v status=%d", ok, status)
	}

	// Non-allowed model rejected.
	ok, status, _, _ = m.authorize("vk-team-a-secret", "gpt-5", "")
	if ok || status != http.StatusForbidden {
		t.Fatalf("expected 403 for non-allowed model, got ok=%v status=%d", ok, status)
	}

	// Allowed request succeeds and holds concurrency slot.
	ok, _, _, name := m.authorize("vk-team-a-secret", "claude-sonnet-4-5", "")
	if !ok || name != "team-a" {
		t.Fatalf("expected auth ok for team-a")
	}
	// Second concurrent request rejected.
	ok, status, _, _ = m.authorize("vk-team-a-secret", "claude-sonnet-4-5", "")
	if ok || status != http.StatusTooManyRequests {
		t.Fatalf("expected 429 for concurrency limit, got ok=%v status=%d", ok, status)
	}
	m.release("vk-team-a-secret")

	// Charge $0.60 -> exceeds daily $0.50 cap.
	cost := m.recordCost("vk-team-a-secret", "claude-sonnet-4-5", 2000, 2000, 0, 0)
	if cost < 0.59 || cost > 0.61 {
		t.Fatalf("unexpected cost=%v", cost)
	}
	ok, status, _, _ = m.authorize("vk-team-a-secret", "claude-sonnet-4-5", "")
	if ok || status != http.StatusTooManyRequests {
		t.Fatalf("expected 429 for daily budget exceeded, got ok=%v status=%d", ok, status)
	}

	// Advance to next day: daily budget resets, total $0.60 < $1.00 still allows.
	now = now.Add(24 * time.Hour)
	ok, _, _, _ = m.authorize("vk-team-a-secret", "claude-sonnet-4-5", "")
	if !ok {
		t.Fatal("expected daily reset to re-enable token")
	}
}
