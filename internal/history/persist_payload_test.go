package history

import (
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestPersistPayloadKeepsTextAndInvalidCaptureFallback(t *testing.T) {
	s := New(filepath.Join(t.TempDir(), "history.sqlite3"), true, 7, 100)
	t.Cleanup(s.Close)
	now := float64(time.Now().Unix())
	want := "中文<&>\x00tail"
	good, err := json.Marshal(map[string]string{"text": want})
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		id      string
		capture json.RawMessage
	}{
		{"valid", good},
		{"invalid", json.RawMessage(`{"text":"unfinished"`)},
	} {
		s.Finish(Record{
			RequestID: tc.id, StartedAt: now, Result: "success", StatusCode: 200,
			Model: "gemini", Payload: tc.capture, Usage: map[string]any{"total_tokens": 13},
			ClientHeaders: [][2]string{{"Authorization", "Bearer fixture-secret"}},
		})
		rec, found, err := s.GetContext(t.Context(), tc.id)
		if err != nil || !found || rec.Model != "gemini" || rec.Result != "success" || rec.StatusCode != 200 {
			t.Fatalf("persisted metadata: %#v, %v, %v", rec, found, err)
		}
		var storage, raw string
		if err := s.db.QueryRow("SELECT typeof(payload), payload FROM requests WHERE request_id = ?", tc.id).Scan(&storage, &raw); err != nil {
			t.Fatal(err)
		}
		if storage != "text" || strings.Contains(raw, "fixture-secret") || strings.HasSuffix(raw, "\n") {
			t.Fatalf("stored record type %q or header not redacted", storage)
		}
		if tc.id == "valid" {
			var decoded map[string]string
			if err := json.Unmarshal(rec.Payload, &decoded); err != nil || decoded["text"] != want {
				t.Fatalf("valid capture changed: %#v, %v", decoded, err)
			}
		} else if len(rec.Payload) != 0 {
			t.Fatalf("invalid capture persisted: %s", rec.Payload)
		}
	}
}

func TestActiveRecordWithoutOpenDatabase(t *testing.T) {
	dir := t.TempDir()
	closed := New(filepath.Join(dir, "requests.db"), true, 7, 100)
	closed.Close()
	for _, s := range []*Store{New(dir, false, 7, 100), New(dir, true, 7, 100), closed} {
		t.Cleanup(s.Close)
		opts, err := s.ModelKeyOptionsContext(t.Context())
		if err != nil || opts["enabled"] != (s == closed) {
			t.Fatalf("enabled=%v after close=%v err=%v", opts["enabled"], s == closed, err)
		}
		rec := Record{RequestID: "live", Result: "running"}
		s.Begin(rec)
		got, ok, err := s.GetContext(t.Context(), rec.RequestID)
		if err != nil || !ok || got.Attempts == nil || got.Usage == nil {
			t.Fatalf("active record: %+v, found=%v, err=%v", got, ok, err)
		}
		rec.Result = "success"
		s.Finish(rec)
		if _, ok, err := s.GetContext(t.Context(), rec.RequestID); ok || err != nil {
			t.Fatalf("finished without persistence: found=%v, err=%v", ok, err)
		}
	}
}
