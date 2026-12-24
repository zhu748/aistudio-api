package rotator

import (
	"path/filepath"
	"testing"
	"testing/synctest"
	"time"

	"aistudioapi/internal/accounts"
)

func TestRotatorFallbackRespectsTierAndSessionExpired(t *testing.T) {
	dir := t.TempDir()
	store, err := accounts.NewStore(filepath.Join(dir, "accounts"))
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	_ = store.Create(accounts.Meta{ID: "free_1", Name: "Free", Tier: "Free", Group: "default", Enabled: true}, map[string]string{"SAPISID": "1"})
	_ = store.Create(accounts.Meta{ID: "pro_1", Name: "Pro", Tier: "Pro", Group: "vip", Enabled: true}, map[string]string{"SAPISID": "2"})

	rot := New(store, filepath.Join(dir, "rotator.json"), false)

	// Mark pro_1 rate limited so normal candidate list is empty for Pro-required model.
	rot.RecordRateLimited("pro_1", "gemini-4-argon")

	// Fallback must still select pro_1 (cooling down) and NEVER free_1!
	next := rot.GetNextAccount("gemini-4-argon", "", "", []string{"Pro", "Ultra"}, nil, false)
	if next == nil || next.ID != "pro_1" {
		t.Fatalf("expected pro_1 fallback, got %+v", next)
	}

	// Now mark pro_1 session expired: fallback must return nil (never expired or wrong tier).
	rot.RecordSessionExpired("pro_1", true)
	if next := rot.GetNextAccount("gemini-4-argon", "", "", []string{"Pro", "Ultra"}, nil, false); next != nil {
		t.Fatalf("expected nil when only matching tier account is expired, got %+v", next)
	}

	// Verify TotalRateLimited incremented and ClearCooldown deduplicates IDs.
	all := rot.AllStats()
	if all["pro_1"].RateLimited != 1 {
		t.Fatalf("expected rate_limited=1, got %v", all["pro_1"].RateLimited)
	}
	rot.RecordRateLimited("free_1", "model-a")
	rot.RecordRateLimited("free_1", "model-b")
	touched := rot.ClearCooldown("free_1", "")
	if len(touched) != 1 || touched[0] != "free_1" {
		t.Fatalf("expected deduplicated touched [free_1], got %v", touched)
	}
}

func TestRotatorStaleDayResetsInAllStats(t *testing.T) {
	dir := t.TempDir()
	store, _ := accounts.NewStore(filepath.Join(dir, "accounts"))
	_ = store.Create(accounts.Meta{ID: "a1", Name: "A1", Tier: "Free", Enabled: true}, map[string]string{"SAPISID": "1"})
	rot := New(store, filepath.Join(dir, "rotator.json"), false)
	rot.RecordOutcome("a1", "gemini-3.7-flash", true, nil)

	// Force stale date.
	rot.mu.Lock()
	rot.stats["a1"].DailyDateLA = "2020-01-01"
	rot.mu.Unlock()

	all := rot.AllStats()
	dm := all["a1"].TodayModels
	if dm == nil || len(dm) != 0 {
		t.Fatalf("expected stale today_models to reset, got %v", dm)
	}
}

// A caller owns its report. Editing one model cannot change another account,
// another model, a previously returned report, or the scheduler's counters.
func TestAccountReportOwnsModelRows(t *testing.T) {
	r := New(nil, "", false)
	all := []accounts.Meta{{ID: "one"}, {ID: "two"}}
	synctest.Test(t, func(t *testing.T) {
		for _, m := range all {
			for _, model := range []string{"a", "b"} {
				r.RecordOutcome(m.ID, model, true, nil)
			}
		}
		first, second := r.ReportAccounts(all), r.ReportAccounts(all)
		changed := first.Accounts["one"].TodayModels["a"]
		if changed == nil {
			t.Fatal("missing model a")
		}
		changed.Requests = 99
		for _, report := range []*AccountReport{first, second, r.ReportAccounts(all)} {
			for _, m := range all {
				for _, model := range []string{"a", "b"} {
					want := 1
					if report == first && m.ID == "one" && model == "a" {
						want = 99
					}
					if got := report.DailyUsage(&m, model).Requests; got != want {
						t.Fatalf("%s/%s requests = %d, want %d", m.ID, model, got, want)
					}
				}
			}
		}
	})
}

func TestConcurrentOutcomesCountEachAttemptOnce(t *testing.T) {
	r := New(nil, "", false)
	account := accounts.Meta{ID: "fixture", Enabled: true}
	usage := map[string]any{"prompt_tokens": 3, "completion_tokens": 4, "cached_tokens": 2, "reasoning_tokens": 1}
	synctest.Test(t, func(t *testing.T) {
		// Even if a failed attempt included usage, only successful attempts add tokens.
		for i := range 24 {
			go r.RecordOutcome(account.ID, "model", i%3 != 0, usage)
		}
		synctest.Wait()
		report := r.ReportAccounts([]accounts.Meta{account})
		row := report.Accounts[account.ID]
		if row.Requests != 24 || row.Success != 16 || row.Errors != 8 ||
			row.TodayTotalRequests != 24 || row.TodayTotalSuccess != 16 || row.TodayTotalTokens != 112 {
			t.Fatalf("account: %+v", row)
		}
		m := row.TodayModels["model"]
		if m == nil || m.Requests != 24 || m.Success != 16 || m.Errors != 8 || m.PromptTokens != 48 ||
			m.CompletionTokens != 64 || m.ReasoningTokens != 16 || m.CachedTokens != 32 || m.TotalTokens != 112 {
			t.Fatalf("model: %+v", m)
		}
	})
}

func TestSuccessRespectsModelSpecificRateLimitTimes(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := New(nil, "", false)
		account := accounts.Meta{ID: "fixture", Enabled: true}
		for i := range 3 {
			if i > 0 {
				time.Sleep(61 * time.Second)
			}
			r.RecordRateLimited(account.ID, "older")
		}
		started := time.Now()
		time.Sleep(time.Millisecond)
		r.RecordRateLimited(account.ID, "newer")

		// Both requests started together. Only the older cooldown may clear.
		for _, model := range []string{"newer", "older"} {
			r.RecordAttemptOutcome(account.ID, model, started, true, map[string]any{"total_tokens": 7})
		}
		status := r.ReportAccounts([]accounts.Meta{account}).Accounts[account.ID]
		older, newer := status.TodayModels["older"], status.TodayModels["newer"]
		if older == nil || !older.Available || older.Cooldown != 0 || !older.DripMode || older.RateLimited != 3 {
			t.Fatalf("older: %+v", older)
		}
		if newer == nil || newer.Available || newer.Cooldown <= 0 || newer.DripMode || newer.RateLimited != 1 {
			t.Fatalf("newer: %+v", newer)
		}
		if status.Requests != 2 || status.Success != 2 || status.TodayTotalTokens != 14 || status.RateLimited != 4 {
			t.Fatalf("account: %+v", status)
		}
	})
}
