package history

import (
	"path/filepath"
	"strconv"
	"testing"
	"time"
)

func TestMetricWindowKeepsExactPercentilesAcrossBlocks(t *testing.T) {
	s := New(filepath.Join(t.TempDir(), "history.sqlite3"), true, 7, 5000)
	t.Cleanup(s.Close)
	if s.db == nil {
		t.Fatal("history unavailable")
	}
	now := time.Now().Unix()
	// Seed the compact projection used for a scan, independently of write cost.
	// Two interleaved accounts; only one has first-byte samples. Both
	// cross the block boundary, and their union needs a larger workspace.
	_, err := s.db.Exec(`WITH RECURSIVE ids(i) AS (SELECT 0 UNION ALL SELECT i+1 FROM ids WHERE i < 4096)
		INSERT INTO finished_requests SELECT i, ?, 'model', 'acc' || (i%2), 'key', 'success', 200,
		json_object('elapsed_ms', i, 'first_byte_ms', CASE WHEN i%2=0 THEN i/4.0 END) FROM ids`, now)
	if err != nil {
		t.Fatal(err)
	}
	report, err := s.Metrics(float64(now), float64(now), "", "")
	if err != nil {
		t.Fatal(err)
	}
	check := func(label string, raw any, n int, p95 float64, first, first95 any) {
		t.Helper()
		m := raw.(map[string]any)
		if m["requests"] != n || m["latency_p50_ms"] != 2048.0 || m["latency_p95_ms"] != p95 ||
			m["first_byte_p50_ms"] != first || m["first_byte_p95_ms"] != first95 {
			t.Errorf("%s: wrong sample distribution: %v", label, m)
		}
	}
	check("total", report["totals"], 4097, 3891.2, 512.0, 972.8)
	check("model", report["models"].(map[string]any)["model"], 4097, 3891.2, 512.0, 972.8)
	check("key", report["keys"].(map[string]any)["key"], 4097, 3891.2, 512.0, 972.8)
	check("bucket", report["series"].([]any)[0], 4097, 3891.2, 512.0, 972.8)
	accounts := report["accounts"].(map[string]any)
	check("even", accounts["acc0"], 2049, 3891.2, 512.0, 972.8)
	check("odd", accounts["acc1"], 2048, 3890.3, nil, nil)
}

func BenchmarkHistoryMetricWindow(b *testing.B) {
	for _, n := range []int{10, 32768} {
		b.Run(strconv.Itoa(n), func(b *testing.B) {
			s := New(filepath.Join(b.TempDir(), "history.sqlite3"), true, 14, n)
			b.Cleanup(s.Close)
			if s.db == nil {
				b.Fatal("history unavailable")
			}
			now := time.Now().Unix() / 3600 * 3600
			_, err := s.db.Exec(`WITH RECURSIVE ids(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM ids WHERE i < ?)
				INSERT INTO finished_requests SELECT i, ?-i, 'model-' || (i%8), 'a' || ((i/8)%4), 'k' || (i%3), 'success', 200,
				json_object('elapsed_ms', (i*527)%11701, 'first_byte_ms', (i*419)%631, 'attempt_count', 0) FROM ids`, n, now)
			if err != nil {
				b.Fatal(err)
			}
			b.ReportAllocs()
			for b.Loop() {
				m, err := s.Metrics(float64(now)-float64(n), float64(now), "", "")
				if err != nil || m["totals"].(map[string]any)["requests"] != n {
					b.Fatalf("report: %v", err)
				}
			}
		})
	}
}

func TestWholeWindowGroupsKeepIndependentFields(t *testing.T) {
	s := New(filepath.Join(t.TempDir(), "history.sqlite3"), true, 7, 1000)
	t.Cleanup(s.Close)
	now := float64(time.Now().Unix() / 3600 * 3600)
	if s.db == nil {
		t.Fatal("history unavailable")
	}
	s.Finish(Record{
		RequestID: "done", StartedAt: now, Model: "model", AccountID: "a", KeyID: "k",
		Result: "success", ElapsedMs: new(12.0), FinishReason: "stop",
	})
	m, err := s.Metrics(now-1, now, "", "")
	if err != nil {
		t.Fatal(err)
	}
	model := m["models"].(map[string]any)["model"].(map[string]any)
	series := m["series"].([]any)
	groups := []any{
		m["totals"], model, model["accounts"].([]any)[0],
		m["accounts"].(map[string]any)["a"], m["keys"].(map[string]any)["k"], series[1],
	}
	for i, group := range groups {
		g := group.(map[string]any)
		results := g["results"].(map[string]int)
		reasons := g["finish_reasons"].(map[string]int)
		if g["requests"] != 1 || g["latency_p95_ms"] != 12.0 || g["first_byte_p95_ms"] != nil ||
			results["success"] != 1 || reasons["stop"] != 1 {
			t.Fatalf("group %d lost or shared fields: %v", i, g)
		}
		g["requests"] = 0
		clear(results)
		clear(reasons)
	}
	if empty := series[0].(map[string]any); empty["requests"] != 0 || empty["latency_p95_ms"] != nil {
		t.Fatalf("empty bucket inherited data: %v", empty)
	}
}

func BenchmarkMetricsSingleCohort(b *testing.B) {
	const n = 2400
	s := New(filepath.Join(b.TempDir(), "history.sqlite3"), true, 14, n)
	b.Cleanup(s.Close)
	if s.db == nil {
		b.Fatal("history unavailable")
	}
	now := time.Now().Unix() / 3600 * 3600
	_, err := s.db.Exec(`WITH RECURSIVE ids(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM ids WHERE i < ?)
		INSERT INTO finished_requests SELECT i, ?+i, 'model', 'account', 'key', 'success', 200,
		json_object('elapsed_ms', (i*527)%11701, 'first_byte_ms', (i*419)%631, 'attempt_count', 0) FROM ids`, n, now)
	if err != nil {
		b.Fatal(err)
	}
	b.ReportAllocs()
	for b.Loop() {
		m, err := s.Metrics(float64(now), float64(now)+n, "", "")
		if err != nil || m["totals"].(map[string]any)["requests"] != n {
			b.Fatalf("report: %v", err)
		}
	}
}

// Both old samples are finite even though the span between them overflows.
func TestMetricInterpolationKeepsFiniteExtremesEncodable(t *testing.T) {
	samples := []float64{-1e308, 1e308}
	if p50 := sortedPercentile(samples, 0.5); p50 != 0.0 {
		t.Errorf("p50 = %v, want 0", p50)
	}
	p95 := sortedPercentile(samples, 0.95).(float64)
	if !(p95 > 8.999e307 && p95 < 9.001e307) {
		t.Errorf("p95 = %v, want about 9e307", p95)
	}
}
