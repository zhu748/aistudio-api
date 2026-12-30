package application

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

func TestPythonStatsRestoreKeepsValidRows(t *testing.T) {
	p := filepath.Join(t.TempDir(), "stats.json")
	const saved = `{
		"first":{"last_used":"2026-12-10 01:02:03","requests":4,"finish_reasons":{"STOP":4}},
		"broken":{"requests":{}},"partial":{"requests":7,"finish_reasons":{"STOP":[]}}, "nil":null,
		"missing":{"requests":1}, "last":{"requests":2,"finish_reasons":null}
	}`
	if err := os.WriteFile(p, []byte(saved), 0600); err != nil {
		t.Fatal(err)
	}
	active := NewStats(p, true, "UTC")
	active.Load()
	snap := active.Snapshot()
	if len(snap) != 3 || snap["first"].Requests != 4 || snap["last"].Requests != 2 ||
		snap["first"].LastUsed == nil || *snap["first"].LastUsed != "2026-12-10 01:02:03" ||
		snap["missing"].FinishReasons == nil || snap["last"].FinishReasons == nil || snap["last"].LastUsed != nil {
		t.Errorf("valid Python records not independently restored: %#v", snap)
	}
	if err := os.WriteFile(p, []byte(`{"first":{"requests":99},"broken":`), 0600); err != nil {
		t.Fatal(err)
	}
	active.Load()
	if got := active.Snapshot()["first"].Requests; got != 4 {
		t.Fatalf("truncated file replaced previous snapshot: %d", got)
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
	if got := stats.Snapshot()["m"].ReasoningTokens; got != 7+0+2 {
		t.Fatalf("reasoning tokens: got %d, want 9", got)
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

func TestStatsSaveRetriesWithIsolatedSnapshot(t *testing.T) {
	// The temporary file can be written, but it cannot replace a directory.
	path := filepath.Join(t.TempDir(), "stats.json")
	if err := os.Mkdir(path, 0700); err != nil {
		t.Fatal(err)
	}
	s := NewStats(path, true, "UTC")
	s.Record("models/model", "success", map[string]any{"prompt_tokens": 10, "completion_tokens": 5, "total_tokens": 17}, "stop")
	item := s.Snapshot()["model"]
	lastUsed := *item.LastUsed
	*item.LastUsed = "mutated timestamp"
	item.FinishReasons["STOP"] = 999
	if s.Save() == nil {
		t.Fatal("replacement unexpectedly succeeded")
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := s.Save(); err != nil {
		t.Fatal(err)
	}
	restarted := NewStats(path, true, "UTC")
	restarted.Load()
	if got := restarted.Snapshot()["model"]; got.Requests != 1 || got.TotalTokens != 17 ||
		got.FinishReasons["STOP"] != 1 || got.LastUsed == nil || *got.LastUsed != lastUsed {
		t.Fatalf("retry lost counters: %+v", got)
	}
}

func TestStatsRestoreCapAndRejectCorruptTail(t *testing.T) {
	path := filepath.Join(t.TempDir(), "stats.json")
	st := NewStats(path, true, "UTC")
	st.Record("previous", "success", nil, "")
	var b strings.Builder
	b.WriteByte('{')
	for i := range maxTrackedModels + 2 {
		if i > 0 {
			b.WriteByte(',')
		}
		fmt.Fprintf(&b, `"m%04d":{"requests":%d}`, i, i+1)
	}
	b.WriteString(`,"m0000":{"requests":42}`) // A replacement doesn't consume another model slot.
	for _, suffix := range []string{"", `,"extra":`, `} false`, "}"} {
		if err := os.WriteFile(path, []byte(b.String()+suffix), 0600); err != nil {
			t.Fatal(err)
		}
		st.Load()
		snap := st.Snapshot()
		if suffix != "}" {
			if len(snap) != 1 || snap["previous"].Requests != 1 {
				t.Fatalf("invalid suffix %q replaced live counters: %d", suffix, len(snap))
			}
			continue
		}
		if len(snap) != maxTrackedModels || snap["m0000"].Requests != 42 || snap["m0999"].Requests != 1000 {
			t.Fatalf("loaded %d rows; first=%v last=%v", len(snap), snap["m0000"].Requests, snap["m0999"].Requests)
		}
	}
	st.Record("m0000", "success", nil, "")
	st.Record("new", "success", nil, "")
	if snap := st.Snapshot(); len(snap) != maxTrackedModels || snap["m0000"].Requests != 43 || snap["new"].Requests != 0 {
		t.Fatal("cap should admit updates to existing rows only")
	}
}

func TestStatsLastUsedTracksWallClockSeconds(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := NewStats("", false, "America/Los_Angeles")
		s.Record("first", "success", nil, "")
		s.Record("second", "success", nil, "")
		time.Sleep(time.Second)
		s.Record("second", "success", nil, "")
		rows := s.Snapshot()
		if first, second := *rows["first"].LastUsed, *rows["second"].LastUsed; first != "1999-12-31 16:00:00" || second != "1999-12-31 16:00:01" {
			t.Fatalf("last_used across a second boundary: %q, %q", first, second)
		}
	})
}
