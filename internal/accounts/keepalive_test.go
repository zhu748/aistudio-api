package accounts

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"aistudioapi/internal/config"
)

func setupKeepaliveTestEnv(t *testing.T, yamlCfg string) *Store {
	t.Helper()
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.yaml")
	if yamlCfg == "" {
		yamlCfg = "cookie_keepalive:\n  enabled: true\n  interval_minutes: 15\n  allow_direct_rotate: true\n"
	}
	if err := os.WriteFile(cfgPath, []byte(yamlCfg), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}
	t.Setenv("AISTUDIO_CONFIG_FILE", cfgPath)
	t.Setenv("AISTUDIO_COOKIE_KEEPALIVE_ENABLED", "")
	t.Setenv("AISTUDIO_COOKIE_KEEPALIVE_INTERVAL_MINUTES", "")
	t.Setenv("AISTUDIO_COOKIE_KEEPALIVE_ALLOW_DIRECT_ROTATE", "")
	config.Invalidate()
	t.Cleanup(config.Invalidate)
	store, err := NewStore(filepath.Join(dir, "accounts"))
	if err != nil {
		t.Fatalf("new store: %v", err)
	}
	return store
}

func TestRotateCookiesSeedAndMinimalFilter(t *testing.T) {
	_, err := RotateCookies(context.Background(), map[string]string{"SID": "sid-only"}, "")
	if !errors.Is(err, ErrMissingRotationSeed) {
		t.Fatalf("expected ErrMissingRotationSeed, got %v", err)
	}

	var gotCookie, gotCT string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotCookie = r.Header.Get("Cookie")
		gotCT = r.Header.Get("Content-Type")
		w.Header().Add("Set-Cookie", "__Secure-1PSIDTS=new-ts; Path=/; Secure")
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	old := RotateCookiesURL
	RotateCookiesURL = srv.URL
	t.Cleanup(func() { RotateCookiesURL = old })

	updated, err := RotateCookies(context.Background(), map[string]string{
		"SID":              "sid-val",
		"__Secure-1PSID":   "1p-sid",
		"__Secure-1PSIDTS": "old-ts",
		"UNRELATED":        "drop-me",
	}, "")
	if err != nil {
		t.Fatalf("RotateCookies failed: %v", err)
	}
	if gotCT != "application/json" {
		t.Fatalf("Content-Type = %q, want application/json", gotCT)
	}
	if strings.Contains(gotCookie, "UNRELATED") {
		t.Fatalf("expected minimal cookie filter to drop UNRELATED, got %q", gotCookie)
	}
	if updated["__Secure-1PSIDTS"] != "new-ts" {
		t.Fatalf("expected rotated __Secure-1PSIDTS=new-ts, got %+v", updated)
	}
}

func TestWarmupSessionCapturesCookiesAndDetectsRedirect(t *testing.T) {
	mode := atomic.Int32{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch mode.Load() {
		case 0:
			w.Header().Add("Set-Cookie", "SIDCC=warm-sidcc; Path=/")
			w.WriteHeader(http.StatusOK)
		case 1:
			w.Header().Set("Location", "https://accounts.google.com/ServiceLogin?continue=https://aistudio.google.com")
			w.WriteHeader(http.StatusFound)
		default:
			w.Header().Set("Location", "https://aistudio.google.com/welcome")
			w.WriteHeader(http.StatusFound)
		}
	}))
	defer srv.Close()

	old := WarmupSessionURL
	WarmupSessionURL = srv.URL
	t.Cleanup(func() { WarmupSessionURL = old })

	res, err := WarmupSession(context.Background(), map[string]string{"SID": "sid-1"}, "")
	if err != nil || !res.Alive || res.Updated["SIDCC"] != "warm-sidcc" {
		t.Fatalf("unexpected alive warmup result: %+v err=%v", res, err)
	}

	mode.Store(1)
	res, err = WarmupSession(context.Background(), map[string]string{"SID": "sid-1"}, "")
	if err != nil || res.Alive {
		t.Fatalf("expected ServiceLogin redirect to set Alive=false, got %+v err=%v", res, err)
	}

	mode.Store(2)
	res, err = WarmupSession(context.Background(), map[string]string{"SID": "sid-1"}, "")
	if err != nil || res.Alive {
		t.Fatalf("expected /welcome redirect to set Alive=false, got %+v err=%v", res, err)
	}
}

func TestKeepaliveManagerRefreshFallbackStaleAndAnchorDedup(t *testing.T) {
	store := setupKeepaliveTestEnv(t, "")
	if err := store.Create(Meta{ID: "acc_a", Enabled: true, AuthUser: "0"}, map[string]string{
		"SID":              "shared-anchor-1",
		"__Secure-1PSID":   "1psid-1",
		"__Secure-1PSIDTS": "ts-old",
	}); err != nil {
		t.Fatalf("create acc_a: %v", err)
	}
	if err := store.Create(Meta{ID: "acc_b", Enabled: true, AuthUser: "1"}, map[string]string{
		"SID":              "shared-anchor-1",
		"__Secure-1PSID":   "1psid-1",
		"__Secure-1PSIDTS": "ts-old",
	}); err != nil {
		t.Fatalf("create acc_b: %v", err)
	}
	if err := store.Create(Meta{ID: "acc_noseed", Enabled: true, AuthUser: "0"}, map[string]string{
		"SID": "noseed-anchor",
	}); err != nil {
		t.Fatalf("create acc_noseed: %v", err)
	}

	var rotateCalls, warmCalls atomic.Int32
	var warmRedirect atomic.Bool
	rotSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rotateCalls.Add(1)
		w.Header().Add("Set-Cookie", "__Secure-1PSIDTS=ts-new; Path=/; Secure")
		w.WriteHeader(http.StatusOK)
	}))
	defer rotSrv.Close()
	warmSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		warmCalls.Add(1)
		if warmRedirect.Load() {
			w.Header().Set("Location", "https://accounts.google.com/ServiceLogin")
			w.WriteHeader(http.StatusFound)
			return
		}
		w.Header().Add("Set-Cookie", "SIDCC=warm-new; Path=/")
		w.WriteHeader(http.StatusOK)
	}))
	defer warmSrv.Close()

	oldRot, oldWarm := RotateCookiesURL, WarmupSessionURL
	RotateCookiesURL, WarmupSessionURL = rotSrv.URL, warmSrv.URL
	t.Cleanup(func() { RotateCookiesURL, WarmupSessionURL = oldRot, oldWarm })

	var recovered []string
	var expired []string
	mgr := NewKeepaliveManager(
		store,
		store.CommitCookieRotation,
		func() string { return "" },
		func(id string) { recovered = append(recovered, id) },
		func(id string, isExp bool) {
			if isExp {
				expired = append(expired, id)
			}
		},
	)

	// Anchor dedup: acc_a and acc_b share SID; only one should be refreshed.
	batch := mgr.RefreshAll(context.Background(), "manual", nil, false)
	if !batch.OK || batch.OkCount != 2 || batch.SkippedCount != 1 || batch.FailedCount != 0 {
		t.Fatalf("unexpected batch result: %+v", batch)
	}
	if rotateCalls.Load() != 1 {
		t.Fatalf("expected exactly 1 RotateCookies call (dedup + noseed skipped), got %d", rotateCalls.Load())
	}
	if warmCalls.Load() != 2 {
		t.Fatalf("expected 2 WarmupSession calls (acc_a + acc_noseed fallback), got %d", warmCalls.Load())
	}
	if len(recovered) != 2 || len(expired) != 0 {
		t.Fatalf("unexpected callbacks: recovered=%v expired=%v", recovered, expired)
	}
	cookiesA, err := store.LoadCookies("acc_a")
	if err != nil || cookiesA["__Secure-1PSIDTS"] != "ts-new" || cookiesA["SIDCC"] != "warm-new" {
		t.Fatalf("expected acc_a updated with rotate+warmup cookies, got %+v err=%v", cookiesA, err)
	}
	snap := mgr.Snapshot()
	if snap.OK != 2 || snap.Skipped != 1 || snap.Failed != 0 || len(snap.Rows) != 3 {
		t.Fatalf("unexpected snapshot: %+v", snap)
	}

	// Generation mismatch: simulate fresher import before commit.
	staleMgr := NewKeepaliveManager(
		store,
		func(id string, before, updated map[string]string) ([]string, error) {
			return nil, ErrCookiesChanged
		},
		nil,
		nil,
		func(id string, isExp bool) {
			if isExp {
				t.Fatalf("ErrCookiesChanged must not mark account expired")
			}
		},
	)
	staleRes := staleMgr.RefreshAccount(context.Background(), "acc_a", "manual", true)
	if !staleRes.OK || !staleRes.Stale {
		t.Fatalf("expected stale ok result on ErrCookiesChanged, got %+v", staleRes)
	}

	// Confirmed login redirect marks session expired.
	warmRedirect.Store(true)
	redRes := mgr.RefreshAccount(context.Background(), "acc_noseed", "manual", true)
	if redRes.OK || len(expired) != 1 || expired[0] != "acc_noseed" {
		t.Fatalf("expected login redirect to mark acc_noseed expired, res=%+v expired=%v", redRes, expired)
	}

	// Scheduled no-op tick while accounts are fresh must not clobber previous run summary.
	beforeTick := mgr.Snapshot()
	noop := mgr.RefreshAll(context.Background(), "keepalive", nil, false)
	if !noop.OK || noop.SkippedCount != 3 {
		t.Fatalf("expected scheduled fresh tick to skip all 3 accounts, got %+v", noop)
	}
	afterTick := mgr.Snapshot()
	if afterTick.OK != beforeTick.OK || afterTick.Skipped != beforeTick.Skipped || afterTick.Failed != beforeTick.Failed || afterTick.LastRunText != beforeTick.LastRunText {
		t.Fatalf("scheduled no-op tick clobbered snapshot: before=%+v after=%+v", beforeTick, afterTick)
	}

	// Network error must NOT mark session expired.
	WarmupSessionURL = "http://127.0.0.1:1"
	netRes := mgr.RefreshAccount(context.Background(), "acc_noseed", "manual", true)
	if netRes.OK || len(expired) != 1 {
		t.Fatalf("network error must NOT mark expired: res=%+v expired=%v", netRes, expired)
	}
}
