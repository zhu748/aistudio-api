package api

import (
	"bytes"
	"encoding/json"
	"fmt"
	"maps"
	"net/url"
	"testing"
	"time"

	"aistudioapi/internal/history"
)

// Compare the actual console response with the original map contract,
// including order, absent dimension fields, nullable values and escaping.
func TestDashboardReportWire(t *testing.T) {
	s, _ := newTestServer(t, "dashboard")
	h := s.Handler()
	const name = "名\n\"<&>🙂\u2028"
	const id = "a\\α"
	const reason = "stop\t<&>"
	const model = "m\u2029"
	const key = "密钥😀"
	hour := time.Now().UTC().Truncate(time.Hour).Add(-time.Hour)
	since, until := hour.Unix()-3600, hour.Unix()+60
	path := fmt.Sprintf("/api/requests/stats?since=%d&until=%d", since, until)
	s.History.Finish(history.Record{
		RequestID: "one", Result: "success", StartedAt: float64(hour.Unix()) + .125, Model: "models/" + model, AccountID: id, KeyID: key, AccountName: name,
		ElapsedMs: new(12.5), FirstByteMs: new(0.0), FinishReason: reason,
		Usage:    map[string]any{"prompt_tokens": 7, "completion_tokens": 5, "total_tokens": 12, "reasoning_tokens": 3, "cached_tokens": 2},
		Attempts: []history.Attempt{{StatusCode: 429}, {StatusCode: 200}},
	})
	row := map[string]any{
		"requests": 1, "success": 1, "rate_limited": 0, "errors": 0, "attempts": 2, "retried": 1, "success_rate": 100, "retry_rate": 100,
		"latency_p50_ms": 12.5, "latency_p95_ms": 12.5, "first_byte_p50_ms": 0, "first_byte_p95_ms": 0,
		"prompt_tokens": 7, "completion_tokens": 5, "total_tokens": 12, "reasoning_tokens": 3, "cached_tokens": 2,
		"results": map[string]int{"success": 1}, "finish_reasons": map[string]int{reason: 1}, "last_used": hour.Format("2006-01-02T15:04:05") + ".125000+00:00",
	}
	idle := map[string]any{
		"requests": 0, "success": 0, "rate_limited": 0, "errors": 0, "attempts": 0, "retried": 0, "success_rate": nil, "retry_rate": nil,
		"latency_p50_ms": nil, "latency_p95_ms": nil, "first_byte_p50_ms": nil, "first_byte_p95_ms": nil,
		"prompt_tokens": 0, "completion_tokens": 0, "total_tokens": 0, "reasoning_tokens": 0, "cached_tokens": 0,
		"results": map[string]int{}, "finish_reasons": map[string]int{}, "last_used": nil, "timestamp": since,
	}
	account := maps.Clone(row)
	account["name"] = name
	pair := maps.Clone(account)
	pair["account_id"] = id
	group := maps.Clone(row)
	group["accounts"] = []any{pair}
	bucket := maps.Clone(row)
	bucket["timestamp"] = hour.Unix()
	want := map[string]any{
		"accounts": map[string]any{id: account}, "models": map[string]any{model: group}, "keys": map[string]any{key: row},
		"series": []any{idle, bucket}, "totals": row, "active": 0, "history_days": 7, "history_enabled": true,
		"interval_seconds": 3600, "basis": "final_client_outcome", "since": since, "until": until,
	}
	check := func() {
		t.Helper()
		var expected bytes.Buffer
		enc := json.NewEncoder(&expected)
		enc.SetEscapeHTML(false)
		if err := enc.Encode(want); err != nil {
			t.Fatal(err)
		}
		got := historyV2Request(h, path, "dashboard")
		if got.Code != 200 || !bytes.Equal(got.Body.Bytes(), expected.Bytes()) {
			t.Fatalf("dashboard %d: %s\nwant: %s", got.Code, got.Body, &expected)
		}
	}
	check()
	s.History.Begin(history.Record{RequestID: "active", Result: "running", StartedAt: float64(hour.Unix())})
	want["active"] = 1
	check()
	// A fresh, filtered scan must also report the global active count,
	// even though the running request does not match this account.
	path += "&account_id=" + url.QueryEscape(id)
	check()
}
