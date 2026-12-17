package api

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"testing/synctest"
	"time"

	"aistudioapi/internal/accounts"
	"aistudioapi/internal/application"
	"aistudioapi/internal/config"
	"aistudioapi/internal/logging"
	"aistudioapi/internal/rotator"
	"aistudioapi/internal/waa"
)

// Keep the account object byte-compatible across all three report shapes.
// The virtual clock fixes the displayed cooldown and distinguishes the two timestamps.
func TestRotationAccountJSON(t *testing.T) {
	srv, _ := newTestServer(t, "dashboard")
	if err := config.WriteYAML("tier_quotas: {overrides: {m: 7}}\nrotator: {cooldowns: {rate_limited_short: 41}}\n"); err != nil {
		t.Fatal(err)
	}
	email := "fixture@example.invalid"
	for _, m := range []accounts.Meta{
		{ID: "idle", VerificationRequired: true},
		{ID: "active", Enabled: true, Email: &email, AuthUser: "2", Tier: "Pro", Group: "g",
			Name: "甲 <&>", Notes: "\n\\\"\u2028", CookieID: &email},
	} {
		if err := srv.Store.Create(m, nil); err != nil {
			t.Fatal(err)
		}
	}
	h := srv.Handler()
	synctest.Test(t, func(t *testing.T) {
		used := time.Now().UTC()
		srv.Rotator.RecordOutcome("active", "m", true, map[string]any{"total_tokens": 37, "reasoning_tokens": 11})
		srv.Rotator.RecordAuthError("active", "m")
		time.Sleep(time.Second)
		srv.Rotator.RecordRateLimited("active", "m")
		limited := time.Now().UTC()
		rows := map[string]any{
			"active": map[string]any{
				"name": "甲 <&>", "notes": "\n\\\"\u2028", "email": email, "auth_user": "2", "group": "g", "tier": "Pro",
				"enabled": true, "verification_required": false, "session_expired": false, "auth_errors": 1,
				"requests": 2, "success": 1, "errors": 1, "rate_limited": 1,
				"last_used": used.Format(time.DateTime), "last_rate_limited": limited.Format(time.DateTime),
				"availability": "partial", "is_available": true, "cooldown_remaining": 41,
				"model_cooldowns": map[string]int{"m": 41}, "model_drip_mode": map[string]bool{},
				"model_requests": map[string]int{"m": 2}, "model_rate_limited": map[string]int{"m": 1},
				"today_total_requests": 2, "today_total_success": 1, "today_total_rate_limited": 1,
				"today_total_tokens": 37, "today_total_reasoning_tokens": 11,
				"today_models": map[string]rotator.ModelReport{
					"m": {Requests: 2, Success: 1, RateLimited: 1, Errors: 1, ReasoningTokens: 11, TotalTokens: 37,
						Quota: 7, UsedPercent: 28.6, Cooldown: 41, CooldownUntil: float64(limited.Unix() + 41)},
				},
			},
			"idle": map[string]any{
				"name": "", "notes": "", "email": nil, "auth_user": "0", "group": "default", "tier": "Free",
				"enabled": false, "verification_required": true, "session_expired": false, "auth_errors": 0,
				"requests": 0, "success": 0, "errors": 0, "rate_limited": 0, "last_used": nil, "last_rate_limited": nil,
				"availability": "disabled", "is_available": false, "cooldown_remaining": 0,
				"model_cooldowns": map[string]int{}, "model_drip_mode": map[string]bool{},
				"model_requests": map[string]int{}, "model_rate_limited": map[string]int{},
				"today_total_requests": 0, "today_total_success": 0, "today_total_rate_limited": 0,
				"today_total_tokens": 0, "today_total_reasoning_tokens": 0, "today_models": map[string]any{},
			},
		}
		var want bytes.Buffer
		enc := json.NewEncoder(&want)
		enc.SetEscapeHTML(false)
		if err := enc.Encode(rows); err != nil {
			t.Fatal(err)
		}
		for path, field := range map[string]string{"/rotation/accounts": "", "/rotation": "accounts", "/stats": "rotation"} {
			rec := historyV2Request(h, path, "dashboard")
			got := bytes.TrimSpace(rec.Body.Bytes())
			if field != "" {
				var body map[string]json.RawMessage
				if err := json.Unmarshal(got, &body); err != nil {
					t.Fatal(err)
				}
				got = body[field]
			}
			if rec.Code != http.StatusOK || !bytes.Equal(got, bytes.TrimSpace(want.Bytes())) {
				t.Fatalf("%s: %d\ngot %s\nwant %s", path, rec.Code, got, want.Bytes())
			}
		}
	})
}

func TestStatsWithoutSchedulerKeepsIdleRows(t *testing.T) {
	srv, _ := newTestServer(t, "dashboard")
	if err := srv.Store.Create(accounts.Meta{ID: "one", Enabled: true}, nil); err != nil {
		t.Fatal(err)
	}
	srv.Rotator = nil
	srv.Stats.Record("m", "success", nil, "STOP")
	rec := historyV2Request(srv.Handler(), "/stats", "dashboard")
	var got struct {
		Rotation json.RawMessage
		Accounts []statsRow
		Models   map[string]struct {
			Rows []statsRow `json:"account_breakdown"`
		}
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil || rec.Code != 200 || string(got.Rotation) != "{}" {
		t.Fatalf("stats-only response: %v %d %s", err, rec.Code, rec.Body)
	}
	for _, rows := range [][]statsRow{got.Accounts, got.Models["m"].Rows} {
		if len(rows) != 1 || rows[0].AccountID != "one" || !rows[0].Available || rows[0].Quota != 20 || rows[0].Requests != 0 {
			t.Fatalf("stats-only account row: %+v", rows)
		}
	}
}

func TestStatsDashboardSeparatesModelAndAccountTotals(t *testing.T) {
	srv, _ := newTestServer(t, "dashboard")
	for _, id := range []string{"one", "two"} {
		if err := srv.Store.Create(accounts.Meta{ID: id, Name: id, Enabled: id == "one"}, nil); err != nil {
			t.Fatal(err)
		}
	}
	for _, model := range []string{"fixture-a", "fixture-b"} {
		srv.Stats.Record(model, "success", nil, "STOP")
		srv.Rotator.RecordOutcome("one", model, true, map[string]any{"total_tokens": 10})
	}
	check := func(expected int) {
		t.Helper()
		r := httptest.NewRequest(http.MethodGet, "/stats", nil)
		r.Header.Set("Authorization", "Bearer dashboard")
		w := httptest.NewRecorder()
		srv.Handler().ServeHTTP(w, r)
		var data struct {
			Accounts []map[string]any
			Models   map[string]struct {
				Rows []map[string]any `json:"account_breakdown"`
			}
		}
		if err := json.Unmarshal(w.Body.Bytes(), &data); err != nil || w.Code != 200 {
			t.Fatalf("dashboard: %d %v", w.Code, err)
		}
		for name, rows := range map[string][]map[string]any{
			"all":       data.Accounts,
			"fixture-a": data.Models["fixture-a"].Rows,
			"fixture-b": data.Models["fixture-b"].Rows,
		} {
			count, quota := 1.0, 20.0
			if name == "all" {
				count = 2
			}
			if name == "fixture-a" {
				quota = float64(expected)
			}
			if len(rows) != 2 || len(rows[0]) != 17 || rows[0]["account_id"] != "one" ||
				rows[0]["today_requests"] != count || rows[0]["today_success"] != count || rows[0]["today_tokens"] != 10*count ||
				rows[0]["is_available"] != true || rows[0]["configured_quota"] != quota || rows[0]["quota_used_percent"] != 100*count/quota {
				t.Fatalf("bad %s stats: %#v", name, rows)
			}
			if rows[1]["account_id"] != "two" || rows[1]["today_requests"] != 0.0 || rows[1]["is_available"] != false || rows[1]["configured_quota"] != quota {
				t.Fatalf("bad idle row: %#v", rows[1])
			}
		}
	}
	for _, q := range []int{5, 10} {
		if err := config.WriteYAML(fmt.Sprintf("tier_quotas: {overrides: {fixture-a: %d}}\n", q)); err != nil {
			t.Fatal(err)
		}
		check(q)
	}
}

func TestStatsModelTotals(t *testing.T) {
	srv := &Server{}
	check := func(want map[string]int, names ...string) {
		t.Helper()
		w := httptest.NewRecorder()
		srv.handleStats(w, httptest.NewRequest(http.MethodGet, "/stats", nil))
		var got struct {
			Models map[string]application.ModelStatsItem
			Totals map[string]int
		}
		if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil || w.Code != http.StatusOK ||
			!reflect.DeepEqual(got.Totals, want) || got.Models == nil || len(got.Models) != len(names) {
			t.Fatalf("stats: %d %v %s", w.Code, err, w.Body)
		}
		for _, name := range names {
			if got.Models[name].Requests == 0 {
				t.Errorf("missing model %q", name)
			}
		}
	}
	check(map[string]int{})
	srv.Stats = application.NewStats("", false, "UTC")
	check(map[string]int{"cached_tokens": 0, "completion_tokens": 0, "errors": 0,
		"prompt_tokens": 0, "rate_limited": 0, "reasoning_tokens": 0, "requests": 0,
		"success": 0, "total_tokens": 0})
	srv.Stats.Record("models/Foo", "success", map[string]any{"prompt_tokens": 11, "completion_tokens": 6, "cached_tokens": 4, "total_tokens": 23}, "STOP")
	srv.Stats.Record("Bar", "rate_limited", nil, "")
	srv.Stats.Record("foo", "error", nil, "")
	srv.Stats.Record("bar", "success", map[string]any{"completion_tokens": 3, "reasoning_tokens": 2}, "STOP")
	check(map[string]int{"cached_tokens": 4, "completion_tokens": 9, "errors": 1,
		"prompt_tokens": 11, "rate_limited": 1, "reasoning_tokens": 2, "requests": 4,
		"success": 2, "total_tokens": 26}, "foo", "bar")
}

// Persisted stats keep their original model keys. Match them against
// normalized daily counters, even after a quota edit puts usage above 100%.
func TestStatsRestoredModelAndDailyUsageAgree(t *testing.T) {
	srv, dir := newTestServer(t, "dashboard")
	if err := srv.Store.Create(accounts.Meta{ID: "one", Tier: "Free", Enabled: true}, nil); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "stats.json")
	const saved = `{"models/Fixture":{"requests":3,"success":3,"prompt_tokens":25,"completion_tokens":8,"total_tokens":37,"finish_reasons":{"STOP":3}}}`
	if err := os.WriteFile(path, []byte(saved), 0600); err != nil {
		t.Fatal(err)
	}
	srv.Stats = application.NewStats(path, true, "UTC")
	srv.Stats.Load()
	for _, usage := range []map[string]any{
		{"prompt_tokens": 17}, {"completion_tokens": 5},
		{"prompt_tokens": 8, "completion_tokens": 3, "total_tokens": 15},
	} {
		srv.Rotator.RecordOutcome("one", "fixture", true, usage)
	}
	if err := config.WriteYAML("tier_quotas: {overrides: {fixture: 2}}\n"); err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodGet, "/stats", nil)
	req.Header.Set("Authorization", "Bearer dashboard")
	w := httptest.NewRecorder()
	srv.Handler().ServeHTTP(w, req)
	var got struct {
		Models map[string]struct {
			application.ModelStatsItem
			Rows []statsRow `json:"account_breakdown"`
		}
		Totals   map[string]int
		Accounts []statsRow
		Rotation map[string]struct {
			Today map[string]rotator.ModelReport `json:"today_models"`
		}
	}
	if err := json.Unmarshal(w.Body.Bytes(), &got); w.Code != http.StatusOK || err != nil {
		t.Fatalf("dashboard: %d %v", w.Code, err)
	}
	model := got.Models["models/Fixture"]
	day := got.Rotation["one"].Today["fixture"]
	if model.FinishReasons["STOP"] != 3 || model.TotalTokens != 37 || got.Totals["total_tokens"] != 37 ||
		len(got.Accounts) != 1 || got.Accounts[0].Tokens != 37 || len(model.Rows) != 1 {
		t.Fatalf("model and totals disagree: %+v", got)
	}
	row := model.Rows[0]
	if row.Requests != 3 || row.Tokens != 37 || row.Quota != 2 || row.UsedPercent != 150 ||
		row.UsedPercent != day.UsedPercent || row.Tokens != day.TotalTokens {
		t.Fatalf("breakdown %+v disagrees with daily usage %+v", row, day)
	}
}

// A config edit during rotation reporting must not change the limit shown by
// the account breakdown of the same response.
func TestStatsDashboardUsesOneQuotaGeneration(t *testing.T) {
	srv, _ := newTestServer(t, "dashboard")
	if err := srv.Store.Create(accounts.Meta{ID: "one", Tier: "Free", Enabled: true}, nil); err != nil {
		t.Fatal(err)
	}
	srv.Stats.Record("fixture", "success", nil, "")
	srv.Rotator.RecordOutcome("one", "fixture", true, nil)
	writeQuota := func(limit int) {
		t.Helper()
		if err := config.WriteYAML(fmt.Sprintf("tier_quotas: {overrides: {fixture: %d}}\n", limit)); err != nil {
			t.Fatal(err)
		}
	}
	writeQuota(5)
	srv.Rotator.SetQuotaSiblingsProvider(func(string) []string {
		writeQuota(10)
		return nil
	})
	for _, want := range []int{5, 10, 0} {
		if want == 0 {
			writeQuota(0)
		}
		req := httptest.NewRequest(http.MethodGet, "/stats", nil)
		req.Header.Set("Authorization", "Bearer dashboard")
		w := httptest.NewRecorder()
		srv.Handler().ServeHTTP(w, req)
		srv.Rotator.SetQuotaSiblingsProvider(nil)
		type quota struct {
			Limit int     `json:"configured_quota"`
			Used  float64 `json:"quota_used_percent"`
		}
		var got struct {
			Models map[string]struct {
				Rows []quota `json:"account_breakdown"`
			}
			Rotation map[string]struct {
				Rows map[string]quota `json:"today_models"`
			}
		}
		if err := json.Unmarshal(w.Body.Bytes(), &got); w.Code != http.StatusOK || err != nil {
			t.Fatalf("dashboard: %d %v", w.Code, err)
		}
		rows := got.Models["fixture"].Rows
		rotation := got.Rotation["one"].Rows["fixture"]
		wantUsed := 0.0
		if want > 0 {
			wantUsed = 100 / float64(want)
		}
		if len(rows) != 1 || rows[0] != (quota{want, wantUsed}) || rotation != (quota{want, wantUsed}) {
			t.Errorf("want quota %d and usage %.1f%%; account breakdown %#v and rotation %#v", want, wantUsed, rows, rotation)
		}
	}
}

// Simulate a slow discovery lookup while the account page is loading.
// The response keeps its original counters; new records must not wait.
func TestRotationReportDoesNotBlockUpdates(t *testing.T) {
	srv, _ := newTestServer(t, "dashboard")
	if err := srv.Store.Create(accounts.Meta{ID: "one", Enabled: true}, nil); err != nil {
		t.Fatal(err)
	}
	srv.Rotator.RecordOutcome("one", "fixture", true, nil)
	started, release := make(chan struct{}), make(chan struct{})
	srv.Rotator.SetQuotaSiblingsProvider(func(string) []string {
		close(started)
		<-release
		return nil
	})
	req := httptest.NewRequest(http.MethodGet, "/rotation", nil)
	req.Header.Set("Authorization", "Bearer dashboard")
	w := httptest.NewRecorder()
	done := make(chan struct{})
	go func() { defer close(done); srv.Handler().ServeHTTP(w, req) }()
	select {
	case <-started:
	case <-done:
		t.Fatalf("lookup not called: %d", w.Code)
	}
	updated := make(chan struct{})
	go func() { srv.Rotator.RecordOutcome("one", "fixture", true, nil); close(updated) }()
	select {
	case <-updated:
	case <-time.After(time.Second):
		t.Error("recording blocked by account report")
	}
	close(release)
	<-done
	<-updated
	srv.Rotator.SetQuotaSiblingsProvider(nil)
	var body struct {
		Accounts map[string]struct {
			Requests int
			Today    map[string]rotator.ModelReport `json:"today_models"`
		}
	}
	latest := srv.Rotator.AllStats()["one"]
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil || w.Code != 200 ||
		body.Accounts["one"].Requests != 1 || body.Accounts["one"].Today["fixture"].Requests != 1 ||
		latest.Requests != 2 {
		t.Fatalf("expected a stable report and an independent update: %d %+v %v", w.Code, body, err)
	}
}

func TestStatsUnseenModelInSharedCooldown(t *testing.T) {
	srv, _ := newTestServer(t, "dashboard")
	if err := srv.Store.Create(accounts.Meta{ID: "one", Enabled: true}, nil); err != nil {
		t.Fatal(err)
	}
	srv.Rotator.SetQuotaSiblingsProvider(func(model string) []string {
		if model == "a" || model == "b" {
			return []string{"a", "b"}
		}
		return nil
	})
	srv.Rotator.RecordRateLimited("one", "a")
	for _, model := range []string{"b", "c"} {
		srv.Stats.Record(model, "success", nil, "STOP")
	}
	req := httptest.NewRequest(http.MethodGet, "/stats", nil)
	req.Header.Set("Authorization", "Bearer dashboard")
	w := httptest.NewRecorder()
	srv.Handler().ServeHTTP(w, req)
	var got struct {
		Models map[string]struct {
			Rows []statsRow `json:"account_breakdown"`
		}
		Rotation map[string]struct {
			Today map[string]any `json:"today_models"`
		}
	}
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil || w.Code != 200 || len(got.Rotation["one"].Today) != 1 {
		t.Fatalf("original daily records missing or inflated: %d %+v %v", w.Code, got, err)
	}
	for _, model := range []string{"b", "c"} {
		rows := got.Models[model].Rows
		available := srv.Rotator.IsAccountAvailable("one", model)
		if len(rows) != 1 || rows[0].Available != available || (rows[0].Cooldown == 0) != available ||
			rows[0].Requests != 0 || rows[0].RateLimited != 0 {
			t.Errorf("model %s: expected availability=%v, got %+v", model, available, rows)
		}
	}
}

func TestDashboardHealthAndReadiness(t *testing.T) {
	const token = "dashboard"
	srv, _ := newTestServer(t, token)
	signer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer signer.Close()
	srv.Signer = waa.NewSigner(signer.URL, "")
	h := srv.Handler()

	checkSummary := func(want map[string]map[string]any) {
		t.Helper()
		w := historyV2Request(h, "/rotation/summary", token)
		var body struct{ Accounts map[string]map[string]any }
		if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil || w.Code != http.StatusOK || !reflect.DeepEqual(body.Accounts, want) {
			t.Fatalf("summary: %d %v %s", w.Code, err, w.Body)
		}
	}
	checkSummary(map[string]map[string]any{})

	want := map[string]map[string]any{}
	for _, tc := range []struct {
		id, state                           string
		enabled, verify, expired, available bool
	}{
		{"disabled", "disabled", false, false, true, false},
		{"pending", "disabled", true, true, true, false},
		{"expired", "expired", true, false, true, false},
		{"cooling", "partial", true, false, false, true},
		{"missing", "ready", true, false, false, true},
	} {
		m := accounts.Meta{ID: tc.id, Enabled: tc.enabled, VerificationRequired: tc.verify, Notes: "not in a summary"}
		var cookies map[string]string
		if tc.id == "cooling" {
			cookies = map[string]string{"SID": "fixture"}
		}
		if err := srv.Store.Create(m, cookies); err != nil {
			t.Fatal(err)
		}
		if tc.expired {
			srv.Rotator.RecordSessionExpired(m.ID, true)
		}
		if tc.id == "cooling" || tc.id == "expired" {
			srv.Rotator.RecordRateLimited(m.ID, "fixture")
		}
		want[tc.id] = map[string]any{
			"id": tc.id, "enabled": tc.enabled, "verification_required": tc.verify,
			"availability": tc.state, "is_available": tc.available, "session_expired": tc.expired,
		}
	}
	checkSummary(want)

	// A partial model cooldown doesn't block the whole account. Expired
	// sessions still count as enabled, but don't count as credential errors.
	checkReady := func(wantStatus, wantAvailable, wantErrors int) {
		t.Helper()
		w := historyV2Request(h, "/api/ready", token)
		var got struct {
			Enabled   int `json:"enabled_accounts"`
			Available int `json:"available_accounts"`
			Errors    int `json:"credential_errors"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil || w.Code != wantStatus || got.Enabled != 3 || got.Available != wantAvailable || got.Errors != wantErrors {
			t.Fatalf("readiness: %d %v %s", w.Code, err, w.Body)
		}
	}
	checkReady(http.StatusOK, 1, 1)
	srv.Rotator.RecordSessionExpired("cooling", true)
	checkReady(http.StatusServiceUnavailable, 0, 1)
	srv.Rotator = nil
	checkReady(http.StatusOK, 1, 2)
}

// Exercise authenticated account report entry points; response bytes stay
// in memory so network speed doesn't obscure backend CPU or allocations.
func BenchmarkPopulatedAccountReports(b *testing.B) {
	previousLevel := logging.Level()
	logging.SetLevel("WARNING")
	b.Cleanup(func() { logging.SetLevel(previousLevel) })
	for _, size := range []struct{ accounts, models int }{{1, 1}, {1, 200}, {40, 20}} {
		b.Run(fmt.Sprintf("%dx%d", size.accounts, size.models), func(b *testing.B) {
			b.Setenv("AISTUDIO_CONFIG_FILE", "../config/defaults.yaml")
			b.Cleanup(config.Invalidate)
			store, err := accounts.NewStore(b.TempDir())
			if err != nil {
				b.Fatal(err)
			}
			stats := application.NewStats("", false, "UTC")
			rot := rotator.New(store, "", false)
			for i := range size.accounts {
				m := accounts.Meta{ID: fmt.Sprintf("account-%02d", i), Tier: []string{"Free", "Pro"}[i%2], Enabled: true}
				if err := store.Create(m, nil); err != nil {
					b.Fatal(err)
				}
				for j := range size.models {
					model := fmt.Sprintf("fixture-flash-image-%02d", j)
					if i == 0 {
						stats.Record(model, "success", nil, "STOP")
					}
					rot.RecordOutcome(m.ID, model, true, nil)
				}
			}
			groups := make(map[string][]string)
			for j := 0; j+1 < size.models; j += 2 {
				a, c := fmt.Sprintf("fixture-flash-image-%02d", j), fmt.Sprintf("fixture-flash-image-%02d", j+1)
				groups[a], groups[c] = []string{a, c}, []string{a, c}
			}
			rot.SetQuotaSiblingsProvider(func(model string) []string { return groups[model] })
			srv := NewServer(&config.Settings{WebPassword: "dashboard"}, store, rot, nil, nil, nil, nil, nil, stats, nil)
			handler := srv.Handler()
			for _, path := range []string{"/rotation", "/rotation/summary", "/stats"} {
				b.Run(path[1:], func(b *testing.B) {
					b.ReportAllocs()
					for b.Loop() {
						req := httptest.NewRequest(http.MethodGet, path, nil)
						req.Header.Set("Authorization", "Bearer dashboard")
						w := httptest.NewRecorder()
						handler.ServeHTTP(w, req)
						if w.Code != 200 || w.Body.Len() == 0 {
							b.Fatalf("missing stats: %d", w.Code)
						}
					}
				})
			}
		})
	}
}

// Exercise response construction and JSON encoding, without network I/O.
func BenchmarkStatsDashboard(b *testing.B) {
	b.Setenv("AISTUDIO_CONFIG_FILE", "../config/defaults.yaml")
	b.Cleanup(config.Invalidate)
	store, err := accounts.NewStore(b.TempDir())
	if err != nil {
		b.Fatal(err)
	}
	for i := range 20 {
		m := accounts.Meta{ID: fmt.Sprintf("fixture-%02d", i), Tier: []string{"Free", "Pro"}[i%2], Enabled: true}
		if err := store.Create(m, nil); err != nil {
			b.Fatal(err)
		}
	}
	stats := application.NewStats("", false, "UTC")
	for i := range 10 {
		stats.Record(fmt.Sprintf("fixture-%d", i), "success", nil, "STOP")
	}
	srv := &Server{Store: store, Stats: stats}
	r := httptest.NewRequest(http.MethodGet, "/stats", nil)
	b.ReportAllocs()
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			w := httptest.NewRecorder()
			srv.handleStats(w, r)
			if w.Code != 200 || w.Body.Len() == 0 {
				b.Error("missing stats")
			}
		}
	})
}
