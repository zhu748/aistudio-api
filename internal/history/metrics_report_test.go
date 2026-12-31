package history

import (
	"bytes"
	"encoding/json"
	"io"
	"strconv"
	"testing"
	"time"
)

func TestMetricsEpochAndUnnamedGroups(t *testing.T) {
	s := newTestHistory(t, 7, 1000)
	for _, model := range []string{"", "models/"} {
		s.Finish(Record{RequestID: "unnamed" + model, Model: model, Result: "error"})
	}
	// The dashboard links its unnamed group to this exact history filter.
	if rows, total, err := s.QuerySummaryPage(t.Context(), 1, 10, QueryFilters{Model: "__unknown__"}); err != nil || total != 2 || len(rows) != 2 {
		t.Errorf("unnamed history: %d rows, total=%d, err=%v", len(rows), total, err)
	}
	checkReport := func(parts ...string) []byte {
		t.Helper()
		m, err := s.scanMetrics(t.Context(), 0, 0, "", "")
		if err != nil {
			t.Fatal(err)
		}
		out, err := json.Marshal(m)
		if err != nil {
			t.Fatal(err)
		}
		for _, part := range parts {
			if !bytes.Contains(out, []byte(part)) {
				t.Errorf("missing %s in %s", part, out)
			}
		}
		return out
	}
	got := checkReport(`"accounts":{"未调度":{`, `"keys":{"匿名":{`, `"models":{"未识别模型":{"accounts":[{"account_id":"未调度"`, `"timestamp":0,`, `"last_used":null`)
	if bytes.Count(got, []byte(`"name":"未调度"`)) != 2 || bytes.Count(got, []byte(`"account_id":`)) != 1 || bytes.Count(got, []byte(`"timestamp":`)) != 1 {
		t.Fatalf("wrong dimensions: %s", got)
	}
	s.Close()
	checkReport(`"accounts":{}`, `"keys":{}`, `"models":{}`, `"series":[]`, `"success_rate":null`)
}

func BenchmarkDashboardEncode(b *testing.B) {
	for _, n := range []int{12, 2048} {
		b.Run(strconv.Itoa(n), func(b *testing.B) {
			s := newTestHistory(b, 7, n)
			_, err := s.db.Exec(`WITH RECURSIVE ids(i) AS (SELECT 0 UNION ALL SELECT i+1 FROM ids WHERE i+1<?)
				INSERT INTO finished_requests SELECT i,i,'m'||(i%16),'a'||(i/16),'k'||(i%128),'success',200,
				json_object('elapsed_ms',i,'first_byte_ms',i/2.0,'finish_reason','stop') FROM ids`, n)
			if err != nil {
				b.Fatal(err)
			}
			m, err := s.scanMetrics(b.Context(), 0, 86400, "", "")
			if err != nil {
				b.Fatal(err)
			}
			enc := json.NewEncoder(io.Discard)
			enc.SetEscapeHTML(false)
			b.ReportAllocs()
			for b.Loop() {
				if err := enc.Encode(m); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

func TestMetricsAccountPairOutcomes(t *testing.T) {
	s := newTestHistory(t, 7, 1000)
	now := float64(time.Now().Unix())
	for i, r := range []struct{ model, account, result string }{
		{"x", "a", "success"}, {"x", "b", "Success"}, {"models/x", "a", "rate_limited"},
		{"x", "b", "other"}, {"x", "a", ""}, {"y", "a", "success"},
	} {
		s.Finish(Record{RequestID: strconv.Itoa(i), StartedAt: now, Model: r.model, AccountID: r.account, Result: r.result})
	}
	m, err := s.scanMetrics(t.Context(), now, now, "", "")
	if err != nil {
		t.Fatal(err)
	}
	x := m.Models["x"]
	if x == nil || x.Success != 1 || x.RateLimited != 1 || x.Errors != 3 || x.SuccessRate != 20.0 || len(x.Accounts) != 2 {
		t.Fatalf("model: %+v", x)
	}
	pairs := map[string]MetricRow{}
	for _, p := range x.Accounts {
		pairs[p.AccountID] = p
	}
	if a, b := pairs["a"], pairs["b"]; a.Success != 1 || a.RateLimited != 1 || a.Errors != 1 || a.Results["error"] != 1 ||
		b.Success != 0 || b.RateLimited != 0 || b.Errors != 2 || b.Results["Success"] != 1 || len(b.Results) != 2 {
		t.Fatalf("pairs: %+v", pairs)
	}
}

func TestMetricsBucketSpan(t *testing.T) {
	s := newTestHistory(t, 14, 1000)
	const day = 86400
	s.Finish(Record{RequestID: "one", Result: "success", StartedAt: 1})
	m, err := s.scanMetrics(t.Context(), -1, 4999*day, "", "")
	if err != nil || len(m.Series) != 5001 {
		t.Fatalf("inclusive window: %v", err)
	}
	for i, row := range m.Series {
		want := 0
		if i == 1 {
			want = 1
		}
		if row.Timestamp == nil || *row.Timestamp != int64(i-1)*day || row.Requests != want {
			t.Fatalf("bucket %d: %+v", i, row)
		}
	}
	first, last := m.Series[0], m.Series[5000]
	first.Results["other"], first.FinishReasons["stop"] = 1, 1
	if last.Results == nil || last.FinishReasons == nil || len(last.Results)+len(last.FinishReasons) != 0 || last.SuccessRate != nil || last.RetryRate != nil {
		t.Fatalf("idle buckets must have independent, empty counters: %+v", last)
	}
	m, err = s.scanMetrics(t.Context(), -1, 5000*day, "", "")
	if err != nil || len(m.Series) != 1 || m.Series[0].Timestamp == nil || *m.Series[0].Timestamp != 0 || m.Series[0].Requests != 1 {
		t.Fatalf("only populated buckets beyond the limit: %v", err)
	}
}
