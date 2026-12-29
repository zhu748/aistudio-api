package rotator

import (
	"path/filepath"
	"testing"
	"testing/synctest"
	"time"

	"aistudioapi/internal/accounts"
	"aistudioapi/internal/config"
)

func TestNextAvailableWithReasonCoversAllReasons(t *testing.T) {
	defaultsPath := filepath.Join("..", "..", "defaults", "config.yaml")
	t.Setenv("AISTUDIO_CONFIG_FILE", defaultsPath)
	config.Invalidate()
	t.Cleanup(config.Invalidate)

	store, err := accounts.NewStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	add := func(id, tier string, enabled bool) {
		t.Helper()
		email := id + "@example.com"
		if err := store.Create(accounts.Meta{ID: id, Name: id, Email: &email, AuthUser: "0", Tier: tier, Enabled: enabled}, map[string]string{"SID": "x"}); err != nil {
			t.Fatal(err)
		}
	}
	add("acc_a", "Free", true)
	add("acc_b", "Free", true)

	r := New(store, "", false)
	model := "gemini-helium"

	// first_select
	if next, dec := r.NextAvailableWithReason(model, "", nil, nil); next == nil || dec.SwitchReason != "first_select" {
		t.Fatalf("expected first_select, got next=%v dec=%+v", next, dec)
	}

	// sticky_kept
	if next, dec := r.NextAvailableWithReason(model, "acc_a", nil, nil); next == nil || next.ID != "acc_a" || dec.SwitchReason != "sticky_kept" {
		t.Fatalf("expected sticky_kept on acc_a, got next=%v dec=%+v", next, dec)
	}

	// exhausted_threshold (Free helium daily_limit=50, 80%=40)
	dA := r.daily("acc_a", model)
	dA.Requests = 40
	if next, dec := r.NextAvailableWithReason(model, "acc_a", nil, nil); next == nil || next.ID != "acc_b" || dec.SwitchReason != "exhausted_threshold" {
		t.Fatalf("expected exhausted_threshold switch to acc_b, got next=%v dec=%+v", next, dec)
	}
	dA.Requests = 0

	// drip_mode
	dA.DripMode = true
	if next, dec := r.NextAvailableWithReason(model, "acc_a", nil, nil); next == nil || next.ID != "acc_b" || dec.SwitchReason != "drip_mode" {
		t.Fatalf("expected drip_mode switch to acc_b, got next=%v dec=%+v", next, dec)
	}
	dA.DripMode = false

	// auth_error
	sA := r.ensure("acc_a")
	sA.AuthErrors = 1
	if next, dec := r.NextAvailableWithReason(model, "acc_a", nil, nil); next == nil || next.ID != "acc_b" || dec.SwitchReason != "auth_error" {
		t.Fatalf("expected auth_error switch to acc_b, got next=%v dec=%+v", next, dec)
	}
	sA.AuthErrors = 0

	// network_avoid
	sA.NetworkAvoidUntil = float64(time.Now().Add(30 * time.Second).Unix())
	if next, dec := r.NextAvailableWithReason(model, "acc_a", nil, nil); next == nil || next.ID != "acc_b" || dec.SwitchReason != "network_avoid" {
		t.Fatalf("expected network_avoid switch to acc_b, got next=%v dec=%+v", next, dec)
	}
	sA.NetworkAvoidUntil = 0

	// current_unavailable (cooldown)
	dA.CooldownUntil = float64(time.Now().Add(60 * time.Second).Unix())
	if next, dec := r.NextAvailableWithReason(model, "acc_a", nil, nil); next == nil || next.ID != "acc_b" || dec.SwitchReason != "current_unavailable" {
		t.Fatalf("expected current_unavailable switch to acc_b, got next=%v dec=%+v", next, dec)
	}
	dA.CooldownUntil = 0

	// trial_paid_model
	add("acc_trial", "Pro_Trial", true)
	add("acc_pro", "Pro", true)
	r.SetPaidModelProvider(func(m string) bool { return m == "gemini-4-argon" })
	if next, dec := r.NextAvailableWithReason("gemini-4-argon", "acc_trial", []string{"Pro_Trial", "Pro"}, nil); next == nil || next.ID != "acc_pro" || dec.SwitchReason != "trial_paid_model" {
		t.Fatalf("expected trial_paid_model switch to acc_pro, got next=%v dec=%+v", next, dec)
	}

	// round_robin
	cfgPath := filepath.Join(t.TempDir(), "config.yaml")
	t.Setenv("AISTUDIO_CONFIG_FILE", cfgPath)
	config.Invalidate()
	if err := config.WriteYAML("rotator:\n  strategy: round_robin\n"); err != nil {
		t.Fatal(err)
	}
	if next, dec := r.NextAvailableWithReason(model, "acc_a", nil, nil); next == nil || next.ID != "acc_b" || dec.SwitchReason != "round_robin" {
		t.Fatalf("expected round_robin switch to acc_b, got next=%v dec=%+v", next, dec)
	}

	// score_beat_sticky when stickiness_bonus is very small
	if err := config.WriteYAML("rotator:\n  strategy: sticky\n  stickiness_bonus: 1\n  stickiness_threshold: 0.8\n"); err != nil {
		t.Fatal(err)
	}
	r.daily("acc_a", model).Requests = 5
	if next, dec := r.NextAvailableWithReason(model, "acc_a", nil, nil); next == nil || next.ID != "acc_b" || dec.SwitchReason != "score_beat_sticky" {
		t.Fatalf("expected score_beat_sticky switch to acc_b, got next=%v dec=%+v", next, dec)
	}
}

func TestDripModeExitsAfterThreeConsecutiveCleanSuccesses(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := New(nil, "", false)
		model := "gemini-helium"
		for i := range 3 {
			if i > 0 {
				time.Sleep(61 * time.Second)
			}
			r.RecordRateLimited("acc1", model)
		}
		d := r.daily("acc1", model)
		if !d.DripMode {
			t.Fatal("expected DripMode after 3 rate limits")
		}

		// Pre-429 in-flight success must not count.
		staleStart := time.Now().Add(-time.Second)
		r.RecordAttemptOutcome("acc1", model, staleStart, true, nil)
		if !d.DripMode || d.ConsecutiveCleanSuccess != 0 {
			t.Fatalf("stale success altered drip state: %+v", d)
		}

		// 1st and 2nd clean successes keep DripMode active.
		t1 := time.Now().Add(time.Millisecond)
		r.RecordAttemptOutcome("acc1", model, t1, true, nil)
		if !d.DripMode || d.ConsecutiveCleanSuccess != 1 {
			t.Fatalf("after 1 success expected drip=true count=1, got %+v", d)
		}
		r.RecordAttemptOutcome("acc1", model, t1, true, nil)
		if !d.DripMode || d.ConsecutiveCleanSuccess != 2 {
			t.Fatalf("after 2 successes expected drip=true count=2, got %+v", d)
		}

		// An error resets the consecutive clean counter.
		r.RecordAttemptOutcome("acc1", model, t1, false, nil)
		if !d.DripMode || d.ConsecutiveCleanSuccess != 0 {
			t.Fatalf("error should reset clean counter, got %+v", d)
		}

		// 3 consecutive clean successes exit DripMode and clear RateLimited.
		for i := range DripExitSuccesses {
			r.RecordAttemptOutcome("acc1", model, t1, true, nil)
			if i < DripExitSuccesses-1 && !d.DripMode {
				t.Fatalf("exited drip early at step %d: %+v", i+1, d)
			}
		}
		if d.DripMode || d.RateLimited != 0 || d.ConsecutiveCleanSuccess != 0 {
			t.Fatalf("expected drip exited cleanly after 3 successes, got %+v", d)
		}
	})
}

func TestResetHelpersReturnUpcomingPacificMidnight(t *testing.T) {
	now := time.Date(2026, 12, 29, 3, 30, 0, 0, time.UTC)
	secs := SecondsUntilReset(now)
	if secs <= 0 || secs > 24*3600+2 {
		t.Fatalf("unexpected SecondsUntilReset: %d", secs)
	}
	nextISO := NextResetISO(now)
	parsed, err := time.Parse(time.RFC3339, nextISO)
	if err != nil {
		t.Fatalf("invalid NextResetISO %q: %v", nextISO, err)
	}
	if !parsed.After(now) {
		t.Fatalf("NextResetISO %s must be after %s", nextISO, now)
	}
	la := parsed.In(pacificLocation())
	if la.Hour() != 0 || la.Minute() != 0 || la.Second() != 0 {
		t.Fatalf("expected Pacific midnight, got %s", la)
	}
}
