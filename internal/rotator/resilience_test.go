package rotator

import (
	"testing"
	"testing/synctest"
	"time"

	"aistudioapi/internal/accounts"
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
