package rotator

import (
	"path/filepath"
	"testing"
	"testing/synctest"
	"time"

	"aistudioapi/internal/accounts"
	"aistudioapi/internal/config"
	"aistudioapi/internal/domain"
)

func TestSessionExpiredExponentialBackoffAndDedup(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := New(nil, "", false)
		meta := accounts.Meta{ID: "acc_exp", Enabled: true}
		wantTTLs := []time.Duration{30 * time.Minute, 1 * time.Hour, 2 * time.Hour, 4 * time.Hour, 6 * time.Hour, 6 * time.Hour}
		for i, want := range wantTTLs {
			before := time.Now()
			r.RecordSessionExpired(meta.ID, true)
			// Concurrent 401 while active must not escalate count or TTL.
			r.RecordSessionExpired(meta.ID, true)
			st := r.ensure(meta.ID)
			if st.SessionExpiredCount != i+1 {
				t.Fatalf("wave %d: count = %d, want %d", i+1, st.SessionExpiredCount, i+1)
			}
			gotTTL := time.Duration(st.SessionExpiredUntil-float64(before.Unix())) * time.Second
			if gotTTL != want {
				t.Fatalf("wave %d: TTL = %v, want %v", i+1, gotTTL, want)
			}
			if !r.ReportAccounts([]accounts.Meta{meta}).Accounts[meta.ID].SessionExpired {
				t.Fatalf("wave %d: expected active expired status", i+1)
			}
			time.Sleep(want + time.Second)
			if r.ReportAccounts([]accounts.Meta{meta}).Accounts[meta.ID].SessionExpired {
				t.Fatalf("wave %d: expected expiry to lapse after %v", i+1, want)
			}
		}
	})
}

func TestSessionExpiredLegacyCompatTTL(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := New(nil, "", false)
		old := time.Now().UTC().Format("2006-01-02 15:04:05")
		s := r.ensure("legacy")
		s.SessionExpired = true
		s.LastSessionExpired = &old
		s.SessionExpiredUntil = 0
		if !s.isSessionExpiredActive(time.Now()) {
			t.Fatal("expected legacy expired entry to be active within 30m")
		}
		time.Sleep(31 * time.Minute)
		if s.isSessionExpiredActive(time.Now()) {
			t.Fatal("expected legacy expired entry to expire after 30m")
		}
	})
}

func TestClearSessionExpiredAndPreserveDripKeepRateLimitLocks(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := New(nil, "", false)
		model := "gemini-2.5-pro"
		retry := 900.0
		info := &domain.QuotaErrorInfo{
			Metric:            "tokens_per_day",
			Unit:              "day",
			Dimension:         "token",
			IsDaily:           true,
			RetryAfterSeconds: &retry,
			Description:       "Daily token quota hit",
		}
		r.RecordRateLimitedWithInfo("acc1", model, info)
		r.RecordSessionExpired("acc1", true)
		r.RecordAuthError("acc1", model)

		dBefore := r.daily("acc1", model)
		if dBefore.LimitBadge != "TPD" || !dBefore.DripMode || dBefore.CooldownUntil <= float64(time.Now().Unix()) {
			t.Fatalf("unexpected initial rate limit state: %+v", dBefore)
		}

		if !r.ClearSessionExpired("acc1") {
			t.Fatal("expected ClearSessionExpired to report change")
		}
		s := r.ensure("acc1")
		if s.SessionExpired || s.AuthErrors != 0 {
			t.Fatalf("expected session/auth cleared, got %+v", s)
		}
		dAfter := r.daily("acc1", model)
		if !dAfter.DripMode || dAfter.CooldownUntil != dBefore.CooldownUntil || dAfter.RateLimited != 1 {
			t.Fatalf("429 lock/drip must be preserved across ClearSessionExpired: %+v", dAfter)
		}

		// ClearCooldownPreserveDrip must also preserve active 429 cooldown & drip.
		r.RecordSessionExpired("acc1", true)
		r.ClearCooldownPreserveDrip("acc1", "")
		dPreserve := r.daily("acc1", model)
		if r.ensure("acc1").SessionExpired {
			t.Fatal("expected session_expired cleared by ClearCooldownPreserveDrip")
		}
		if !dPreserve.DripMode || dPreserve.CooldownUntil != dBefore.CooldownUntil {
			t.Fatalf("expected 429 cooldown & drip preserved, got %+v", dPreserve)
		}
	})
}

func TestStructuredRateLimitDedupAndMidnightRolloverPreservesExplicitLock(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := New(nil, "", false)
		model := "gemini-2.5-flash"
		shortRetry := 30.0
		longerRetry := 90.0

		r.RecordRateLimitedWithInfo("acc_dedup", model, &domain.QuotaErrorInfo{
			Unit: "minute", Dimension: "request", RetryAfterSeconds: &shortRetry,
		})
		d1 := r.daily("acc_dedup", model)
		firstUntil := d1.CooldownUntil
		// Concurrent 429 with longer explicit retry extends window without stacking count.
		r.RecordRateLimitedWithInfo("acc_dedup", model, &domain.QuotaErrorInfo{
			Unit: "minute", Dimension: "request", RetryAfterSeconds: &longerRetry,
		})
		d2 := r.daily("acc_dedup", model)
		if d2.RateLimited != 1 {
			t.Fatalf("concurrent 429 must not increment count: got %d", d2.RateLimited)
		}
		if d2.CooldownUntil <= firstUntil {
			t.Fatalf("expected longer explicit retry to extend cooldown: %v -> %v", firstUntil, d2.CooldownUntil)
		}

		// Unknown unit escalates cleanly on distinct waves: 60s -> 300s -> 900s (drip).
		r.RecordRateLimitedWithInfo("acc_unk", model, &domain.QuotaErrorInfo{Unit: "unknown"})
		u1 := r.daily("acc_unk", model).CooldownUntil - float64(time.Now().Unix())
		time.Sleep(65 * time.Second)
		r.RecordRateLimitedWithInfo("acc_unk", model, &domain.QuotaErrorInfo{Unit: "unknown"})
		u2 := r.daily("acc_unk", model).CooldownUntil - float64(time.Now().Unix())
		time.Sleep(305 * time.Second)
		r.RecordRateLimitedWithInfo("acc_unk", model, &domain.QuotaErrorInfo{Unit: "unknown"})
		u3 := r.daily("acc_unk", model).CooldownUntil - float64(time.Now().Unix())
		if u1 < 55 || u2 < 295 || u3 < 895 || !r.daily("acc_unk", model).DripMode {
			t.Fatalf("unexpected unknown escalation: u1=%v u2=%v u3=%v drip=%v", u1, u2, u3, r.daily("acc_unk", model).DripMode)
		}

		// Pacific midnight rollover clears counters but preserves active explicit RetryAfter lock.
		s := r.ensure("acc_lock")
		s.DailyDateLA = "1999-12-30"
		expRetry := 3600.0
		s.DailyModels[model] = &ModelDailyStats{
			Requests:            12,
			Errors:              2,
			RateLimited:         3,
			CooldownUntil:       float64(time.Now().Add(45 * time.Minute).Unix()),
			DripMode:            true,
			LastLimitRetryAfter: &expRetry,
			LimitBadge:          "RPD",
		}
		resetIfStaleDay(s, pacificDateKey(time.Now()))
		dm := s.DailyModels[model]
		if dm == nil || dm.Requests != 0 || dm.Errors != 0 {
			t.Fatalf("expected daily counters cleared on rollover, got %+v", dm)
		}
		if dm.CooldownUntil <= float64(time.Now().Unix()) || !dm.DripMode || dm.LimitBadge != "RPD" {
			t.Fatalf("expected explicit RetryAfter lock preserved across rollover, got %+v", dm)
		}
	})
}

func TestRecordNetworkFaultSoftAvoidanceAndClearOnSuccess(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := New(nil, "", false)
		meta := accounts.Meta{ID: "net_acc", Enabled: true}
		r.RecordNetworkFault(meta.ID, "m")
		if r.ensure(meta.ID).NetworkAvoidUntil > 0 {
			t.Fatal("single network fault should not trigger avoidance yet")
		}
		r.RecordNetworkFault(meta.ID, "m")
		st := r.ensure(meta.ID)
		if st.NetworkAvoidUntil <= float64(time.Now().Unix()) {
			t.Fatalf("second fault should enable 20s soft avoidance, got %+v", st)
		}
		if d := r.daily(meta.ID, "m"); d.Requests != 0 || d.Errors != 0 {
			t.Fatalf("network fault must not pollute quota/error counters: %+v", d)
		}
		r.RecordAttemptOutcome(meta.ID, "m", time.Now(), true, nil)
		st = r.ensure(meta.ID)
		if st.NetworkFaults != 0 || st.NetworkAvoidUntil != 0 {
			t.Fatalf("success must clear network fault state: %+v", st)
		}

		// Fractional explicit RetryAfter rounds up (42.5s -> 43s) and fresh success clears LimitBadge.
		frac := 42.5
		beforeFrac := time.Now()
		r.RecordRateLimitedWithInfo(meta.ID, "m", &domain.QuotaErrorInfo{
			Unit: "minute", Dimension: "token", RetryAfterSeconds: &frac, Description: "TPM hit",
		})
		dm := r.daily(meta.ID, "m")
		if got := dm.CooldownUntil - float64(beforeFrac.Unix()); got != 43 {
			t.Fatalf("expected fractional 42.5s rounded up to 43s, got %v", got)
		}
		if dm.LimitBadge != "TPM" || dm.LastLimitReason != "TPM hit" {
			t.Fatalf("expected TPM metadata set, got %+v", dm)
		}
		r.RecordAttemptOutcome(meta.ID, "m", time.Now().Add(time.Second), true, nil)
		dm = r.daily(meta.ID, "m")
		if dm.LimitBadge != "" || dm.LastLimitReason != "" || dm.CooldownUntil != 0 {
			t.Fatalf("expected limit metadata cleared on fresh success, got %+v", dm)
		}
	})
}

func TestErrorCapTrialPenaltyAndModelUnsupported(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := New(nil, "", false)
		r.SetPaidModelProvider(func(model string) bool { return model == "gemini-4-neon" })

		// Daily error penalty caps at 200.
		d := r.daily("err_acc", "gemini-3.8-flash")
		d.Errors = 50
		score50 := r.score(accounts.Meta{ID: "err_acc", Tier: "Free"}, "gemini-3.8-flash", "")
		d.Errors = 10
		score10 := r.score(accounts.Meta{ID: "err_acc", Tier: "Free"}, "gemini-3.8-flash", "")
		if score50 != score10 {
			t.Fatalf("daily error penalty not capped at 200: errors=50 -> %v, errors=10 -> %v", score50, score10)
		}

		// Pro_Trial receives +600 soft penalty on paid model vs normal Pro.
		trial := accounts.Meta{ID: "trial_acc", Tier: "Pro_Trial", Enabled: true}
		paid := accounts.Meta{ID: "paid_acc", Tier: "Pro", Enabled: true}
		trialScore := r.score(trial, "gemini-4-neon", "")
		paidScore := r.score(paid, "gemini-4-neon", "")
		if trialScore <= paidScore+500 {
			t.Fatalf("expected Pro_Trial deprioritized on paid model: trial=%v paid=%v", trialScore, paidScore)
		}
		// On free model, no +600 trial penalty.
		trialFree := r.score(trial, "gemini-3.8-flash", "")
		paidFree := r.score(paid, "gemini-3.8-flash", "")
		if trialFree >= paidFree {
			t.Fatalf("unexpected trial penalty on free model: trial=%v paid=%v", trialFree, paidFree)
		}

		// Per-account per-model isolation blocks only that model.
		r.RecordModelUnsupported("trial_acc", "gemini-4-neon", "limit=0", 2*time.Hour)
		if !r.IsModelUnsupported("trial_acc", "gemini-4-neon") {
			t.Fatal("expected trial_acc/gemini-4-neon marked unsupported")
		}
		if r.isAvailable("trial_acc", "gemini-4-neon") {
			t.Fatal("isolated (account, model) must be unavailable")
		}
		if !r.isAvailable("trial_acc", "gemini-3.8-flash") {
			t.Fatal("other models on same account must remain available")
		}
		// PreserveDrip keeps unsupported_models; explicit ClearCooldown removes it.
		r.ClearCooldownPreserveDrip("trial_acc", "")
		if !r.IsModelUnsupported("trial_acc", "gemini-4-neon") {
			t.Fatal("ClearCooldownPreserveDrip must preserve unsupported_models")
		}
		if !r.ClearModelUnsupported("trial_acc", "gemini-4-neon") || r.IsModelUnsupported("trial_acc", "gemini-4-neon") {
			t.Fatal("ClearModelUnsupported failed to clear entry")
		}
		// Auto-expiry after TTL.
		r.RecordModelUnsupported("trial_acc", "gemini-4-neon", "temp", time.Minute)
		time.Sleep(2 * time.Minute)
		if r.IsModelUnsupported("trial_acc", "gemini-4-neon") {
			t.Fatal("expected unsupported_models entry to expire after TTL")
		}
	})
}

func TestHealthGatedStickyScheduling(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		store, err := accounts.NewStore(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		for _, m := range []accounts.Meta{
			{ID: "a", Name: "A", Tier: "Pro", Enabled: true},
			{ID: "b", Name: "B", Tier: "Pro", Enabled: true},
		} {
			if err := store.Create(m, map[string]string{"SID": m.ID}); err != nil {
				t.Fatal(err)
			}
		}
		r := New(store, "", false)
		r.cfg.tierQuotas = map[string]any{
			"Pro": map[string]any{"default_limit": 50},
		}
		r.SetPaidModelProvider(func(model string) bool { return model == "gemini-4-neon" })

		// 1. Healthy active account stays sticky past 17/50 (34%), even with idle -100 alt.
		r.daily("a", "gemini-4-neon").Requests = 25 // 50% exhaustion
		old := time.Now().UTC().Add(-4 * time.Hour).Format("2006-01-02 15:04:05")
		r.ensure("b").LastUsed = &old
		if next := r.GetNextAccount("gemini-4-neon", "a", "", nil, nil, false); next == nil || next.ID != "a" {
			t.Fatalf("expected healthy account a to stay sticky at 50%%, got %+v", next)
		}

		// 2. Reaching 80% rotates cleanly to healthy under-threshold alt b.
		r.daily("a", "gemini-4-neon").Requests = 40 // 80%
		if next := r.GetNextAccount("gemini-4-neon", "a", "", nil, nil, false); next == nil || next.ID != "b" {
			t.Fatalf("expected rotation to b at 80%% threshold, got %+v", next)
		}

		// 3. When all healthy alternatives are >= 80%, active account keeps sticky (no ping-pong).
		r.daily("a", "gemini-4-neon").Requests = 45
		r.daily("b", "gemini-4-neon").Requests = 41
		if next := r.GetNextAccount("gemini-4-neon", "a", "", nil, nil, false); next == nil || next.ID != "a" {
			t.Fatalf("expected anti-ping-pong stickiness when all healthy alts >= 80%%, got %+v", next)
		}

		// Reset usage; verify faults immediately drop stickiness despite StickinessBonus=2000.
		r.daily("a", "gemini-4-neon").Requests = 5
		r.daily("b", "gemini-4-neon").Requests = 5
		r.ensure("b").LastUsed = nil

		// 4. DripMode yields immediately.
		r.daily("a", "gemini-4-neon").DripMode = true
		if next := r.GetNextAccount("gemini-4-neon", "a", "", nil, nil, false); next == nil || next.ID != "b" {
			t.Fatalf("expected drip account a to yield despite bonus=2000, got %+v", next)
		}
		r.daily("a", "gemini-4-neon").DripMode = false

		// 5. AuthErrors > 0 yields immediately.
		r.ensure("a").AuthErrors = 1
		if next := r.GetNextAccount("gemini-4-neon", "a", "", nil, nil, false); next == nil || next.ID != "b" {
			t.Fatalf("expected auth-error account a to yield despite bonus=2000, got %+v", next)
		}
		r.ensure("a").AuthErrors = 0

		// 6. Active NetworkAvoidUntil yields immediately.
		r.ensure("a").NetworkAvoidUntil = float64(time.Now().Add(20 * time.Second).Unix())
		if next := r.GetNextAccount("gemini-4-neon", "a", "", nil, nil, false); next == nil || next.ID != "b" {
			t.Fatalf("expected network-avoided account a to yield despite bonus=2000, got %+v", next)
		}
		r.ensure("a").NetworkAvoidUntil = 0

		// 7. Pro_Trial calling a paid model yields to formal paid Pro, but stays sticky on free model.
		if err := store.Create(accounts.Meta{ID: "trial", Name: "T", Tier: "Pro_Trial", Enabled: true}, map[string]string{"SID": "t"}); err != nil {
			t.Fatal(err)
		}
		if next := r.GetNextAccount("gemini-4-neon", "trial", "", nil, nil, false); next == nil || next.ID == "trial" {
			t.Fatalf("expected Pro_Trial to yield on paid model when formal Pro exists, got %+v", next)
		}
		if next := r.GetNextAccount("gemini-3.8-flash", "trial", "", nil, nil, false); next == nil || next.ID != "trial" {
			t.Fatalf("expected Pro_Trial to stay sticky on non-paid model, got %+v", next)
		}
	})
}

func TestPortedTierQuotasAndTokenExhaustion(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		t.Setenv("AISTUDIO_CONFIG_FILE", filepath.Join("..", "..", "defaults", "config.yaml"))
		config.Invalidate()
		t.Cleanup(config.Invalidate)

		// Verify ported defaults rules and longest-match priority.
		cases := []struct {
			tier, model string
			wantReq     int
			wantTok     int
		}{
			{"Free", "gemini-3.5-flash-lite", 100, 11000000},
			{"Free", "gemini-2.5-flash-lite", 100, 5000000},
			{"Free", "gemini-2.5-flash", 50, 5000000},
			{"Free", "gemini-hydrogen-preview", 50, 10000000},
			{"Plus", "gemini-2.5-flash", 100, 10000000},
			{"Pro_Trial", "gemini-4-hydrogen", 100, 25000000},
			{"Pro_Trial", "gemini-helium", 100, 0},
			{"Pro_Trial", "gemini-2.5-flash", 100, 25000000},
			{"Pro_Trial", "gemini-3.1-pro-preview", 50, 13000000},
			{"Pro", "gemini-4-argon", 50, 15000000},
			{"Pro", "gemini-4-neon", 50, 15000000},
			{"Pro", "gemini-nano-banana-3", 50, 0},
			{"Pro", "gemini-3.1-flash-lite", 100, 11000000},
			{"Pro", "gemini-3-flash", 100, 11000000},
			{"Pro", "gemini-2.5-flash", 100, 25000000},
			{"Pro", "gemini-3.1-pro-preview", 50, 13000000},
			{"Pro", "lyria-2", 10, 0},
			{"Ultra", "gemini-4-carbon", 150, 20000000},
			{"Ultra_20X", "gemini-4-neon", 150, 20000000},
			{"Ultra_20X", "veo-3", 50, 0},
		}
		for _, tc := range cases {
			got := ResolveTierQuotaLimits(tc.tier, tc.model)
			if got.DailyLimit != tc.wantReq || got.DailyTokenLimit != tc.wantTok {
				t.Fatalf("ResolveTierQuotaLimits(%s, %s) = %+v, want {DailyLimit:%d DailyTokenLimit:%d}",
					tc.tier, tc.model, got, tc.wantReq, tc.wantTok)
			}
		}

		// Token exhaustion drives sticky rotation even when request count is far below 80%.
		store, err := accounts.NewStore(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		for _, m := range []accounts.Meta{
			{ID: "a", Name: "A", Tier: "Pro", Enabled: true},
			{ID: "b", Name: "B", Tier: "Pro", Enabled: true},
		} {
			if err := store.Create(m, map[string]string{"SID": m.ID}); err != nil {
				t.Fatal(err)
			}
		}
		r := New(store, "", false)
		r.daily("a", "gemini-4-neon").Requests = 2
		r.daily("a", "gemini-4-neon").TotalTokens = 13000000 // 13M / 15M = 86.7% >= 80%
		if next := r.GetNextAccount("gemini-4-neon", "a", "", nil, nil, false); next == nil || next.ID != "b" {
			t.Fatalf("expected token exhaustion (86.7%%) to rotate from a to b, got %+v", next)
		}
		report := r.ReportAccounts(nil)
		row := report.Accounts["a"].TodayModels["gemini-4-neon"]
		if row == nil || row.DailyTokenLimit != 15000000 || row.UsedPercent != 86.7 {
			t.Fatalf("unexpected ModelReport for token exhaustion: %+v", row)
		}
	})
}
