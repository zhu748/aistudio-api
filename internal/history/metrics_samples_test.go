package history

import (
	"strconv"
	"testing"
	"time"
)

func TestMetricWindowKeepsExactPercentilesAcrossBlocks(t *testing.T) {
	s := newTestHistory(t, 7, 5000)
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
	report, err := s.scanMetrics(t.Context(), float64(now), float64(now), "", "")
	if err != nil {
		t.Fatal(err)
	}
	check := func(label string, m MetricRow, n int, p95 float64, first, first95 any) {
		t.Helper()
		if m.Requests != n || m.LatencyP50 != 2048.0 || m.LatencyP95 != p95 ||
			m.FirstByteP50 != first || m.FirstByteP95 != first95 {
			t.Errorf("%s: wrong sample distribution: %v", label, m)
		}
	}
	check("total", report.Totals, 4097, 3891.2, 512.0, 972.8)
	check("model", *report.Models["model"], 4097, 3891.2, 512.0, 972.8)
	check("key", *report.Keys["key"], 4097, 3891.2, 512.0, 972.8)
	check("bucket", report.Series[0], 4097, 3891.2, 512.0, 972.8)
	accounts := report.Accounts
	check("even", *accounts["acc0"], 2049, 3891.2, 512.0, 972.8)
	check("odd", *accounts["acc1"], 2048, 3890.3, nil, nil)
}

func BenchmarkHistoryMetricWindow(b *testing.B) {
	for _, n := range []int{10, 32768} {
		b.Run(strconv.Itoa(n), func(b *testing.B) {
			s := newTestHistory(b, 14, n)
			now := time.Now().Unix() / 3600 * 3600
			_, err := s.db.Exec(`WITH RECURSIVE ids(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM ids WHERE i < ?)
				INSERT INTO finished_requests SELECT i, ?-i, 'model-' || (i%8), 'a' || ((i/8)%4), 'k' || (i%3), 'success', 200,
				json_object('elapsed_ms', (i*527)%11701, 'first_byte_ms', (i*419)%631, 'attempt_count', 0) FROM ids`, n, now)
			if err != nil {
				b.Fatal(err)
			}
			b.ReportAllocs()
			for b.Loop() {
				m, err := s.scanMetrics(b.Context(), float64(now)-float64(n), float64(now), "", "")
				if err != nil || m.Totals.Requests != n {
					b.Fatalf("report: %v", err)
				}
			}
		})
	}
}

func TestWholeWindowGroupsKeepIndependentFields(t *testing.T) {
	s := newTestHistory(t, 7, 1000)
	now := float64(time.Now().Unix() / 3600 * 3600)
	if s.db == nil {
		t.Fatal("history unavailable")
	}
	s.Finish(Record{
		RequestID: "done", StartedAt: now, Model: "model", AccountID: "a", KeyID: "k",
		Result: "success", ElapsedMs: new(12.0), FinishReason: "stop",
	})
	m, err := s.scanMetrics(t.Context(), now-1, now, "", "")
	if err != nil {
		t.Fatal(err)
	}
	model := m.Models["model"]
	series := m.Series
	groups := []*MetricRow{
		&m.Totals, model, &model.Accounts[0],
		m.Accounts["a"], m.Keys["k"], &series[1],
	}
	for i, g := range groups {
		results := g.Results
		reasons := g.FinishReasons
		if g.Requests != 1 || g.LatencyP95 != 12.0 || g.FirstByteP95 != nil ||
			results["success"] != 1 || reasons["stop"] != 1 {
			t.Fatalf("group %d lost or shared fields: %v", i, g)
		}
		g.Requests = 0
		clear(results)
		clear(reasons)
	}
	if empty := series[0]; empty.Requests != 0 || empty.LatencyP95 != nil {
		t.Fatalf("empty bucket inherited data: %v", empty)
	}
}

func BenchmarkMetricsSingleCohort(b *testing.B) {
	const n = 2400
	s := newTestHistory(b, 14, n)
	now := time.Now().Unix() / 3600 * 3600
	_, err := s.db.Exec(`WITH RECURSIVE ids(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM ids WHERE i < ?)
		INSERT INTO finished_requests SELECT i, ?+i, 'model', 'account', 'key', 'success', 200,
		json_object('elapsed_ms', (i*527)%11701, 'first_byte_ms', (i*419)%631, 'attempt_count', 0) FROM ids`, n, now)
	if err != nil {
		b.Fatal(err)
	}
	b.ReportAllocs()
	for b.Loop() {
		m, err := s.scanMetrics(b.Context(), float64(now), float64(now)+n, "", "")
		if err != nil || m.Totals.Requests != n {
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

func TestDashboardBucketWidthOnEmptyReports(t *testing.T) {
	s := New("", false, 7, 100)
	defer s.Close()
	for _, ageDays := range []int{0, 8} {
		end := float64(time.Now().AddDate(0, 0, -ageDays).Unix())
		for _, tc := range []struct{ span, interval int64 }{{2 * 86400, 3600}, {2*86400 + 1, 86400}} {
			m, err := s.DashboardMetricsContext(t.Context(), end-float64(tc.span), end, 0, "", "")
			if err != nil {
				t.Fatal(err)
			}
			if m.IntervalSeconds != tc.interval || len(m.Series) != 0 {
				t.Errorf("age=%d days, span=%d: interval=%d, buckets=%d", ageDays, tc.span, m.IntervalSeconds, len(m.Series))
			}
		}
	}
}
