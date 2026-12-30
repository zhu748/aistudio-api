package history

import (
	"encoding/json"
	"strconv"
	"testing"
	"time"
)

func TestDashboardAndSummaryAgreeOnLargeTokenCounts(t *testing.T) {
	if strconv.IntSize < 64 {
		t.Skip("counter exceeds platform int")
	}
	s := newTestHistory(t, 7, 100)
	const prompt int64 = 1<<53 + 1
	now := float64(time.Now().Unix()) - 1
	s.Finish(Record{RequestID: "large-meter", StartedAt: now, Result: "success",
		Usage: map[string]any{"prompt_tokens": prompt, "completion_tokens": 2, "details": map[string]any{"nested": prompt}}})
	report, err := s.DashboardMetricsContext(t.Context(), now-60, now+1, 1, "", "")
	if err != nil {
		t.Fatal(err)
	}
	if int64(report.Totals.TotalTokens) != prompt+2 || int64(report.Totals.PromptTokens) != prompt {
		t.Fatalf("dashboard counters = %+v, want exact %d + 2", report.Totals, prompt)
	}
	entries, _, err := s.QuerySummaryPage(t.Context(), 1, 10, QueryFilters{})
	if err != nil || len(entries) != 1 || entries[0].TotalTokens != report.Totals.TotalTokens {
		t.Fatalf("summary = %+v, %v; dashboard total = %d", entries, err, report.Totals.TotalTokens)
	}
	record, ok, err := s.GetContext(t.Context(), "large-meter")
	if !ok || err != nil {
		t.Fatalf("get record: %v %v", ok, err)
	}
	rows, n, err := s.QueryPage(t.Context(), 1, 1, QueryFilters{})
	if n != 1 || err != nil || len(rows) != 1 {
		t.Fatalf("query page: %d %v", n, err)
	}
	for _, r := range []Record{record, rows[0]} {
		if r.Usage["prompt_tokens"] != prompt || r.Usage["details"].(map[string]any)["nested"] != json.Number("9007199254740993") {
			t.Fatalf("lost token precision: %#v", r.Usage)
		}
	}
}
