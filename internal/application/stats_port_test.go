package application

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestPythonStatsRestoreKeepsValidRows(t *testing.T) {
	p := filepath.Join(t.TempDir(), "stats.json")
	const saved = `{
		"first":{"requests":4,"finish_reasons":{"STOP":4}},
		"broken":{"requests":{}}, "nil":null,
		"missing":{"requests":1}, "last":{"requests":2,"finish_reasons":null}
	}`
	if err := os.WriteFile(p, []byte(saved), 0600); err != nil {
		t.Fatal(err)
	}
	active := NewStats(p, true, "UTC")
	active.Load()
	snap := active.Snapshot()
	if len(snap) != 3 || snap["first"].Requests != 4 || snap["last"].Requests != 2 ||
		snap["missing"].FinishReasons == nil || snap["last"].FinishReasons == nil {
		t.Errorf("valid Python records not independently restored: %#v", snap)
	}
	active.Record("models/last", "success", map[string]any{"prompt_tokens": 9, "completion_tokens": 4}, " stop ")
	if got := active.Snapshot()["last"]; got.Requests != 3 || got.TotalTokens != 13 || got.FinishReasons["STOP"] != 1 {
		t.Errorf("wrong counters: %#v", got)
	}
}

func TestStatsReasoningPrefersPresentDetails(t *testing.T) {
	stats := NewStats("", false, "UTC")
	for _, details := range []any{nil, map[string]any{}, map[string]any{"reasoning_tokens": 2}} {
		stats.Record("m", "success", map[string]any{"reasoning_tokens": 7, "completion_tokens_details": details}, "")
	}
	if got := stats.Report().Totals["reasoning_tokens"]; got != 7+0+2 {
		t.Fatalf("reasoning tokens: got %d, want 9", got)
	}
}

func TestPythonStatsRestoreUsesSameBoundAsRecord(t *testing.T) {
	p := filepath.Join(t.TempDir(), "stats.json")
	var s strings.Builder
	s.WriteByte('{')
	for i := 0; i < 1002; i++ {
		if i != 0 {
			s.WriteByte(',')
		}
		fmt.Fprintf(&s, `"m%04d":{"requests":%d}`, i, i+1)
	}
	s.WriteByte('}')
	if !json.Valid([]byte(s.String())) {
		t.Fatal("invalid fixture")
	}
	if err := os.WriteFile(p, []byte(s.String()), 0600); err != nil {
		t.Fatal(err)
	}
	st := NewStats(p, true, "UTC")
	st.Load()
	snap := st.Snapshot()
	if len(snap) != 1000 || snap["m0000"].Requests != 1 || snap["m0999"].Requests != 1000 {
		t.Fatalf("restored %d rows; first=%v, last=%v", len(snap), snap["m0000"].Requests, snap["m0999"].Requests)
	}
}

func TestPythonStatsOptOutDoesNotReadOldSnapshot(t *testing.T) {
	p := filepath.Join(t.TempDir(), "stats.json")
	if err := os.WriteFile(p, []byte(`{"before":{"requests":4}}`), 0600); err != nil {
		t.Fatal(err)
	}
	disabled := NewStats(p, false, "UTC")
	disabled.Load()
	if n := len(disabled.Snapshot()); n != 0 {
		t.Errorf("disabled persistence restored %d models", n)
	}
}
