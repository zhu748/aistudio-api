package history

import (
	"bytes"
	"encoding/json"
	"io"
	"path/filepath"
	"strconv"
	"testing"
)

func TestMetricsEpochAndUnnamedGroups(t *testing.T) {
	s := New(filepath.Join(t.TempDir(), "history.sqlite3"), true, 7, 1000)
	t.Cleanup(s.Close)
	s.Finish(Record{RequestID: "unnamed", Result: "error"})
	m, err := s.Metrics(0, 0, "", "")
	if err != nil {
		t.Fatal(err)
	}
	got, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	for _, part := range []string{`"accounts":{"未调度":{`, `"keys":{"匿名":{`, `"models":{"未识别模型":{"accounts":[{"account_id":"未调度"`, `"timestamp":0,`, `"last_used":null`} {
		if !bytes.Contains(got, []byte(part)) {
			t.Errorf("missing %s in %s", part, got)
		}
	}
	if bytes.Count(got, []byte(`"name":"未调度"`)) != 2 || bytes.Count(got, []byte(`"account_id":`)) != 1 || bytes.Count(got, []byte(`"timestamp":`)) != 1 {
		t.Fatalf("wrong dimensions: %s", got)
	}
	s.Close()
	empty, err := s.Metrics(0, 0, "", "")
	if err != nil {
		t.Fatal(err)
	}
	got, err = json.Marshal(empty)
	if err != nil {
		t.Fatal(err)
	}
	for _, part := range []string{`"accounts":{}`, `"keys":{}`, `"models":{}`, `"series":[]`, `"success_rate":null`} {
		if !bytes.Contains(got, []byte(part)) {
			t.Errorf("missing %s in %s", part, got)
		}
	}
}

func BenchmarkDashboardEncode(b *testing.B) {
	for _, n := range []int{12, 2048} {
		b.Run(strconv.Itoa(n), func(b *testing.B) {
			s := New(filepath.Join(b.TempDir(), "history.sqlite3"), true, 7, n)
			b.Cleanup(s.Close)
			if s.db == nil {
				b.Fatal("history unavailable")
			}
			_, err := s.db.Exec(`WITH RECURSIVE ids(i) AS (SELECT 0 UNION ALL SELECT i+1 FROM ids WHERE i+1<?)
				INSERT INTO finished_requests SELECT i,i,'m'||(i%16),'a'||(i/16),'k'||(i%128),'success',200,
				json_object('elapsed_ms',i,'first_byte_ms',i/2.0,'finish_reason','stop') FROM ids`, n)
			if err != nil {
				b.Fatal(err)
			}
			m, err := s.Metrics(0, 86400, "", "")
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
