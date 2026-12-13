package api

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"aistudioapi/internal/accounts"
	"aistudioapi/internal/application"
	"aistudioapi/internal/config"
)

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
