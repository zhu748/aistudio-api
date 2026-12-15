package history

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"path/filepath"
	"slices"
	"testing"
	"time"
)

func TestFinishedPageIndexMigration(t *testing.T) {
	path := filepath.Join(t.TempDir(), "requests.sqlite3")
	open := func() *Store {
		t.Helper()
		s := New(path, true, 7, 1000)
		t.Cleanup(s.Close)
		if s.db == nil {
			t.Fatal("history unavailable")
		}
		return s
	}
	now := float64(time.Now().Unix())
	store := open()
	for _, r := range []Record{
		{RequestID: "tie-a", StartedAt: now, KeyID: "k", AccountID: "a"},
		{RequestID: "tie-z", StartedAt: now, KeyID: "k", AccountID: "a"},
		{RequestID: "before", StartedAt: now - 1, KeyID: "k", AccountID: "a"},
		{RequestID: "outside", StartedAt: now - 2, KeyID: "k", AccountID: "a"},
		{RequestID: "other", StartedAt: now, KeyID: "other", AccountID: "other"},
	} {
		r.Result = "success"
		store.Finish(r)
	}
	// Recreate the old single-column indexes. A name conflict makes
	// the second CREATE fail after the first has already succeeded.
	if _, err := store.db.Exec(`
		DROP INDEX finished_requests_key_time;
		DROP INDEX finished_requests_account_time;
		CREATE INDEX finished_requests_key ON finished_requests(key_id);
		CREATE INDEX finished_requests_account ON finished_requests(account_id);
		CREATE TABLE finished_requests_key_time (id TEXT);
	`); err != nil {
		t.Fatal(err)
	}
	store.Close()

	check := func(s *Store, wantNew int) int {
		t.Helper()
		var oldCount, newCount, version int
		err := s.db.QueryRow(`SELECT
			count(*) FILTER (WHERE name IN ('finished_requests_key', 'finished_requests_account')),
			count(*) FILTER (WHERE name IN ('finished_requests_key_time', 'finished_requests_account_time'))
			FROM sqlite_schema WHERE type='index' AND tbl_name='finished_requests'`).Scan(&oldCount, &newCount)
		if err != nil || oldCount != 2-wantNew || newCount != wantNew {
			t.Fatalf("want new=%d, indexes old=%d new=%d: %v", wantNew, oldCount, newCount, err)
		}
		for _, f := range []QueryFilters{{KeyID: "k"}, {AccountID: "a"}} {
			f.Since, f.Until = now-1, now
			for i, want := range []string{"tie-z", "tie-a", "before"} {
				rows, n, err := s.QuerySummaryPage(t.Context(), i+1, 1, f)
				if err != nil || n != 3 || len(rows) != 1 || rows[0].RequestID != want {
					t.Fatalf("page %d: total=%d rows=%v want %q: %v", i+1, n, rows, want, err)
				}
			}
		}
		f := QueryFilters{KeyID: "__anonymous__", AccountID: "__unassigned__", Model: "__unknown__", Result: "interrupted"}
		rows, n, err := s.QueryPage(t.Context(), 1, 10, f)
		if err != nil || n != 1 || len(rows) != 1 || rows[0].RequestID != "interrupted" {
			t.Fatalf("exact failure filter: total=%d rows=%v err=%v", n, rows, err)
		}
		if err := s.db.QueryRow("PRAGMA schema_version").Scan(&version); err != nil {
			t.Fatal(err)
		}
		return version
	}
	fallback := open()
	fallback.Finish(Record{RequestID: "interrupted", StartedAt: now, Result: "interrupted"})
	check(fallback, 0)
	if _, err := fallback.db.Exec("DROP TABLE finished_requests_key_time"); err != nil {
		t.Fatal(err)
	}
	fallback.Close()
	upgraded := open()
	version := check(upgraded, 2)
	upgraded.Close()
	if got := check(open(), 2); got != version {
		t.Fatalf("reopened journal rebuilt schema: version %d -> %d", version, got)
	}
}

func TestMinElapsedRequiresNumericSamplesBeforePagination(t *testing.T) {
	s := New(filepath.Join(t.TempDir(), "history.sqlite3"), true, 7, 1000)
	t.Cleanup(s.Close)
	now := time.Now().Unix()
	// Exercise the real compact projection, not just the raw JSON. Several
	// nonnumeric records sort ahead of genuine matches on the same page.
	samples := [][2]string{
		{"fastText", `"50"`}, {"slowText", `"40000"`}, {"unknown", `"unknown"`},
		{"object", "{}"}, {"array", "[40000]"}, {"null", "null"}, {"overflow", "1e999"},
		{"negative", "-1"}, {"zero", "0"}, {"half", "0.5"}, {"one", "1"}, {"real", "1.0"},
		{"below", "29999.999"}, {"exact", "3e4"}, {"above", "30000.25"},
	}
	for i, sample := range samples {
		id, raw := sample[0], sample[1]
		payload := fmt.Sprintf(`{"request_id":%q,"elapsed_ms":%s}`, id, raw)
		if _, err := s.db.Exec("INSERT INTO requests VALUES (?, ?, 'm', '', '', 'success', 200, ?)", id, now-int64(i), payload); err != nil {
			t.Fatal(err)
		}
	}
	if _, n, err := s.QuerySummaryPage(t.Context(), 1, 50, QueryFilters{}); err != nil || n != len(samples) {
		t.Fatalf("unfiltered count = %d, err=%v", n, err)
	}
	for _, tc := range []struct {
		min  float64
		want []string
	}{
		{0.5, []string{"half", "one", "real", "below", "exact", "above"}},
		{1, []string{"one", "real", "below", "exact", "above"}},
		{30000, []string{"exact", "above"}},
		{30000.25, []string{"above"}},
		{math.Nextafter(30000.25, math.Inf(1)), nil},
	} {
		f := QueryFilters{MinElapsed: tc.min}
		var summaries, details, exported []string
		for page := 1; page <= len(tc.want)/2+1; page++ {
			short, n, err := s.QuerySummaryPage(t.Context(), page, 2, f)
			if err != nil || n != len(tc.want) {
				t.Fatalf("min %g page %d summary count = %d, err=%v", tc.min, page, n, err)
			}
			for _, row := range short {
				summaries = append(summaries, row.RequestID)
			}
			full, n, err := s.QueryPage(t.Context(), page, 2, f)
			if err != nil || n != len(tc.want) {
				t.Fatalf("min %g page %d detail count = %d, err=%v", tc.min, page, n, err)
			}
			for _, row := range full {
				details = append(details, row.RequestID)
			}
		}
		var buf bytes.Buffer
		result, err := s.Export(t.Context(), &buf, f, true, 1<<20)
		if err != nil || result.Total != len(tc.want) || result.Count != result.Total || result.Truncated {
			t.Fatalf("min %g export = %+v, err=%v", tc.min, result, err)
		}
		var rows []Record
		if err := json.Unmarshal(buf.Bytes(), &rows); err != nil {
			t.Fatal(err)
		}
		for _, row := range rows {
			exported = append(exported, row.RequestID)
		}
		if !slices.Equal(summaries, tc.want) || !slices.Equal(details, tc.want) || !slices.Equal(exported, tc.want) {
			t.Fatalf("min %g: summaries=%v details=%v export=%v want %v", tc.min, summaries, details, exported, tc.want)
		}
	}
}

func BenchmarkFilteredHistoryPages(b *testing.B) {
	const n = 32768
	s := New(filepath.Join(b.TempDir(), "requests.sqlite3"), true, 14, n)
	b.Cleanup(s.Close)
	if s.db == nil {
		b.Fatal("history unavailable")
	}
	now := float64(time.Now().Unix())
	_, err := s.db.Exec(`WITH RECURSIVE ids(i) AS (SELECT 0 UNION ALL SELECT i+1 FROM ids WHERE i+1 < ?)
		INSERT INTO finished_requests SELECT i, ?-i/2, 'model', 'a' || (i%12), 'k' || (i%5),
		CASE WHEN i<100 THEN 'interrupted' ELSE 'success' END, 200,
		json_object('account_name','account','protocol','openai','elapsed_ms',i,'attempt_count',1) FROM ids`, n, now)
	if err != nil {
		b.Fatal(err)
	}
	for _, tc := range []struct {
		name    string
		filters QueryFilters
		total   int
	}{
		{"model", QueryFilters{Model: "model"}, n},
		{"success", QueryFilters{Result: "success"}, n - 100},
		{"modelProtocol", QueryFilters{Model: "model", Protocol: "openai"}, n},
		{"modelNarrow", QueryFilters{Model: "model", Protocol: "openai", Since: now - 31}, 64},
		{"modelMissing", QueryFilters{Model: "missing"}, 0},
		{"resultSlowOlder", QueryFilters{Result: "success", MinElapsed: 30000}, n - 30000},
		{"slow", QueryFilters{MinElapsed: 30000}, n - 30000},
		{"submillisecond", QueryFilters{MinElapsed: 0.5}, n - 1},
		{"key", QueryFilters{KeyID: "k0"}, (n + 4) / 5},
		{"account", QueryFilters{AccountID: "a0"}, (n + 11) / 12},
		{"keyRareResult", QueryFilters{KeyID: "k0", Result: "interrupted"}, 20},
	} {
		if tc.filters.Since == 0 {
			tc.filters.Since = now - n
		}
		tc.filters.Until = now
		b.Run(tc.name, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				rows, total, err := s.QuerySummaryPage(b.Context(), 1, 50, tc.filters)
				if err != nil || total != tc.total || len(rows) != min(50, tc.total) {
					b.Fatalf("rows=%d total=%d err=%v", len(rows), total, err)
				}
			}
		})
	}
}

// The smallest ID is off-page but comes first in the model/result indexes.
// Make touching its summary observable, as well as touching the newest row,
// which doesn't match any of these filters.
func TestFilteredSummaryReadsOnlyNeededRows(t *testing.T) {
	for _, enc := range []string{"UTF-8", "UTF-16le", "UTF-16be"} {
		t.Run(enc, func(t *testing.T) {
			s := newEncodedStore(t, enc)
			s.db.SetMaxOpenConns(1)
			_, err := s.db.Exec(`WITH RECURSIVE ids(i) AS (SELECT 0 UNION ALL SELECT i+1 FROM ids WHERE i < 1599)
				INSERT INTO finished_requests SELECT printf('%04d',i), 1000+i/8,
					CASE WHEN i=1599 THEN 'other' WHEN i%2=1 THEN 'models/a例' ELSE 'a例' END,
					'a','k',CASE WHEN i=1599 THEN 'error' ELSE 'success' END,200,
					json_object('account_name','账号','total_tokens',i) FROM ids;
				CREATE TEMP VIEW finished_requests AS
					SELECT request_id, started_at, model, account_id, key_id, result, status_code,
						CASE WHEN request_id IN ('0000','1599') THEN abs(-9223372036854775808) ELSE payload END AS payload
					FROM main.finished_requests`)
			if err != nil {
				t.Fatal(err)
			}
			for _, f := range []QueryFilters{
				{Model: "a例"}, {Result: "success"}, {Model: "models/a例", Result: "success"},
			} {
				rows, n, err := s.QuerySummaryPage(t.Context(), 2, 25, f)
				if err != nil || n != 1599 || len(rows) != 25 {
					t.Errorf("%+v: page = %d/%d, err=%v", f, len(rows), n, err)
				} else {
					for j, row := range rows {
						i := 1573 - j
						if row.RequestID != fmt.Sprint(i) || row.AccountName == nil || *row.AccountName != "账号" || fmt.Sprint(row.TotalTokens) != fmt.Sprint(i) {
							t.Errorf("%+v: row %d = %+v", f, j, row)
						}
					}
				}
				if _, _, err := s.QuerySummaryPage(t.Context(), 64, 25, f); err == nil {
					t.Errorf("%+v: missing last page error", f)
				}
			}
			if _, _, err := s.QuerySummaryPage(t.Context(), 1, 25, QueryFilters{}); err == nil {
				t.Error("missing first row error")
			}
		})
	}
}

// Newest matches can be sparse even when the overall count is high.
// A short prefix must not leak into the complete page or advance its offset.
func TestSummaryPrefixFallsBackWithinFilters(t *testing.T) {
	s := newEncodedStore(t, "UTF-8")
	_, err := s.db.Exec(`WITH RECURSIVE ids(i) AS (SELECT 0 UNION ALL SELECT i+1 FROM ids WHERE i < 2499)
		INSERT INTO finished_requests SELECT printf('%04d',i),1000+i/10,
			CASE WHEN i BETWEEN 1600 AND 2359 THEN 'other' WHEN i%2=1 THEN 'm' ELSE 'models/m' END,
			'a','k','success',200,'{}' FROM ids`)
	if err != nil {
		t.Fatal(err)
	}
	// In [1010,1239] exactly 40 recent matches, then a gap of 760.
	f := QueryFilters{Model: "m", Since: 1010, Until: 1239}
	for _, tc := range []struct{ page, first, last int }{
		{1, 2399, 2375}, {2, 2374, 1590}, {3, 1589, 1565}, {62, 114, 100},
	} {
		rows, n, err := s.QuerySummaryPage(t.Context(), tc.page, 25, f)
		if err != nil || n != 1540 || len(rows) != min(25, n-25*(tc.page-1)) {
			t.Fatalf("page %d = %d/%d, err=%v", tc.page, len(rows), n, err)
		}
		expected := tc.first
		for _, r := range rows {
			if expected == 2359 {
				expected = 1599
			}
			if r.RequestID != fmt.Sprintf("%04d", expected) {
				t.Errorf("page %d got %s, want %04d", tc.page, r.RequestID, expected)
			}
			expected--
		}
		if expected+1 != tc.last {
			t.Fatalf("page %d last %d != %d", tc.page, expected+1, tc.last)
		}
	}
}

// The count must inspect JSON, but the page needn't read the status of
// the oldest match. Each of the newest six in range fails one predicate.
func TestCompoundSummaryPrefix(t *testing.T) {
	for _, enc := range []string{"UTF-8", "UTF-16le", "UTF-16be"} {
		t.Run(enc, func(t *testing.T) {
			s := newEncodedStore(t, enc)
			s.db.SetMaxOpenConns(1)
			_, err := s.db.Exec(`WITH RECURSIVE ids(i) AS (SELECT 0 UNION ALL SELECT i+1 FROM ids WHERE i < 2099)
				INSERT INTO finished_requests SELECT printf('%04d',i), 1000.25+i/8,
					CASE WHEN i=1994 THEN 'other' WHEN i%2=1 THEN 'models/m' ELSE 'm' END,
					CASE WHEN i%2=1 THEN 'current' ELSE 'a' END, 'k',
					CASE WHEN i=1995 THEN 'interrupted' ELSE 'success' END, 200,
					json_object('account_name', CASE WHEN i=1996 OR i%2=1 THEN 'other!' ELSE '旧%_!' END,
						'elapsed_ms', CASE WHEN i=1997 THEN '30000' ELSE 30000 END,
						'attempt_count', CASE WHEN i=1998 THEN 1 ELSE 2 END,
						'protocol', CASE WHEN i=1999 THEN 'other' ELSE 'openai' END) FROM ids;
				CREATE TEMP VIEW finished_requests AS
					SELECT request_id, started_at, model, account_id, key_id, result,
						CASE WHEN request_id='0000' THEN abs(-9223372036854775808) ELSE status_code END AS status_code,
						payload FROM main.finished_requests`)
			if err != nil {
				t.Fatal(err)
			}
			retry := true
			f := QueryFilters{Model: "models/m", Result: "success", Since: 1000.25, Until: 1249.25,
				Protocol: "openai", MinElapsed: 30000, Retried: &retry, Search: "%_!", SearchAccountIDs: []string{"current"}}
			rows, total, err := s.QuerySummaryPage(t.Context(), 2, 50, f)
			if err != nil || total != 1994 || len(rows) != 50 {
				t.Fatalf("page = %d/%d, err=%v", len(rows), total, err)
			}
			for j, row := range rows {
				if row.RequestID != fmt.Sprint(1943-j) {
					t.Fatalf("row %d = %s", j, row.RequestID)
				}
			}
			if _, _, err := s.QuerySummaryPage(t.Context(), 40, 50, f); err == nil {
				t.Fatal("missing last page error")
			}

			// Leave just four matches for page two in the prefix. The retry
			// must replace them, not append a second copy or skip four.
			_, err = s.db.Exec(`DROP VIEW temp.finished_requests;
				UPDATE finished_requests SET payload=json_set(payload, '$.protocol','other')
				WHERE request_id BETWEEN '1800' AND '1939'`)
			if err != nil {
				t.Fatal(err)
			}
			rows, total, err = s.QuerySummaryPage(t.Context(), 2, 50, f)
			if err != nil || total != 1854 || len(rows) != 50 {
				t.Fatalf("fallback page = %d/%d, err=%v", len(rows), total, err)
			}
			for j, row := range rows {
				want := 1943 - j
				if j >= 4 {
					want -= 140
				}
				if row.RequestID != fmt.Sprint(want) {
					t.Fatalf("fallback row %d = %s, want %d", j, row.RequestID, want)
				}
			}
		})
	}
}

// The oldest ID in each window is encountered first by an unordered
// model/result scan. Sorting all its summaries would read the poisoned
// status even when we're only asking for the second page.
func TestNarrowSummaryWindow(t *testing.T) {
	for _, enc := range []string{"UTF-8", "UTF-16le", "UTF-16be"} {
		t.Run(enc, func(t *testing.T) {
			s := newEncodedStore(t, enc)
			s.db.SetMaxOpenConns(1)
			_, err := s.db.Exec(`WITH RECURSIVE ids(i) AS (SELECT 0 UNION ALL SELECT i+1 FROM ids WHERE i < 599)
				INSERT INTO finished_requests SELECT printf('%04d',i), 1000.25+i/8,
					CASE WHEN i%2=0 THEN 'm' ELSE 'models/m' END, 'a', 'k','success',200,
					'{"protocol":"openai"}' FROM ids;
				CREATE TEMP VIEW finished_requests AS
					SELECT request_id, started_at, model, account_id, key_id, result,
						CASE WHEN request_id IN ('0000','0200','0400') THEN abs(-9223372036854775808) ELSE status_code END AS status_code,
						payload FROM main.finished_requests`)
			if err != nil {
				t.Fatal(err)
			}
			for i, f := range []QueryFilters{
				{Result: "success", Until: 1024.25},
				{Model: "models/m", Result: "success", Protocol: "openai", Since: 1025.25, Until: 1049.25},
				{Model: "m", Since: 1050.25},
			} {
				rows, n, err := s.QuerySummaryPage(t.Context(), 2, 25, f)
				if err != nil || n != 200 || len(rows) != 25 {
					t.Errorf("%+v: got %d/%d, err=%v", f, len(rows), n, err)
					continue
				}
				for j, r := range rows {
					if want := fmt.Sprintf("%04d", i*200+174-j); r.RequestID != want {
						t.Errorf("row %d = %s, want %s", j, r.RequestID, want)
					}
				}
				if _, _, err := s.QuerySummaryPage(t.Context(), 8, 25, f); err == nil {
					t.Error("missing error on last page")
				}
			}
		})
	}
}

// Make a visit to a key outside the window observable, not just the
// projection of its document. A model/result index walk hits that key
// even if all of the requested documents are near the end of the index.
func TestNarrowDetailWindow(t *testing.T) {
	for _, enc := range []string{"UTF-8", "UTF-16le", "UTF-16be"} {
		t.Run(enc, func(t *testing.T) {
			s := newEncodedStore(t, enc)
			s.db.SetMaxOpenConns(1)
			_, err := s.db.Exec(`WITH RECURSIVE ids(i) AS (SELECT 0 UNION ALL SELECT i+1 FROM ids WHERE i < 399)
				INSERT INTO requests SELECT printf('%04d',i), 1000.25+i/4,
					CASE WHEN i%2=0 THEN 'm' ELSE 'models/m' END, 'a', 'k', 'success', 200,
					json_object('request_id',printf('%04d',i),'protocol','openai') FROM ids;
				CREATE TEMP VIEW finished_requests AS SELECT * FROM main.finished_requests
					WHERE CASE WHEN request_id='0000' THEN abs(-9223372036854775808) ELSE 1 END`)
			if err != nil {
				t.Fatal(err)
			}
			check := func(f QueryFilters, rows []Record, first, count int) {
				t.Helper()
				if len(rows) != count {
					t.Fatalf("%+v: got %d rows, want %d", f, len(rows), count)
				}
				for j, row := range rows {
					if want := fmt.Sprintf("%04d", first-j); row.RequestID != want {
						t.Fatalf("%+v: row %d = %s, want %s", f, j, row.RequestID, want)
					}
				}
			}
			for _, f := range []QueryFilters{
				{Model: "models/m", Protocol: "openai", Since: 1050.25, Until: 1099.25},
				{Result: "success", Since: 1050.25},
			} {
				rows, n, err := s.QueryPage(t.Context(), 4, 50, f)
				if err != nil || n != 200 {
					t.Errorf("%+v: total=%d err=%v", f, n, err)
				} else {
					check(f, rows, 249, 50)
				}

				var dst bytes.Buffer
				result, err := s.Export(t.Context(), &dst, f, true, 1<<20)
				if err != nil || result.Count != 200 || result.Total != 200 || result.Truncated {
					t.Errorf("%+v: export=%+v err=%v", f, result, err)
					continue
				}
				var items []Record
				if err := json.Unmarshal(dst.Bytes(), &items); err != nil {
					t.Fatal(err)
				}
				check(f, items, 399, 200)
			}
			bad := QueryFilters{Model: "m", Until: 1000.25}
			if _, _, err := s.QueryPage(t.Context(), 1, 50, bad); err == nil {
				t.Fatal("missing in-window error")
			}
			var dst bytes.Buffer
			if _, err := s.Export(t.Context(), &dst, bad, true, 1<<20); err == nil {
				t.Fatal("missing export error")
			}
		})
	}
}

// A journal without the time index must not scan the whole projection
// just to decide whether to hint a query for a model that doesn't exist.
func TestWindowProbeWithoutTimeIndex(t *testing.T) {
	s := newEncodedStore(t, "UTF-8")
	s.db.SetMaxOpenConns(1)
	_, err := s.db.Exec(`DROP INDEX finished_requests_order;
		INSERT INTO finished_requests VALUES ('id',1000,'m','a','k','success',200,'{}');
		CREATE TEMP VIEW finished_requests AS SELECT * FROM main.finished_requests
			WHERE abs(-9223372036854775808)`)
	if err != nil {
		t.Fatal(err)
	}
	tx, err := s.db.BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	f := QueryFilters{Model: "missing", Since: 999}
	if narrow, err := f.narrowWindow(t.Context(), tx); err != nil || narrow {
		t.Fatalf("narrow=%v err=%v", narrow, err)
	}
}

// A single timestamp can contain more than a page of keys, even if the
// selected model only matches once. Don't steer those scans by time.
func TestSummaryWindowCountsKeysBeforeFiltering(t *testing.T) {
	s := newEncodedStore(t, "UTF-8")
	_, err := s.db.Exec(`WITH RECURSIVE ids(i) AS (SELECT 0 UNION ALL SELECT i+1 FROM ids WHERE i < 200)
		INSERT INTO finished_requests SELECT printf('%04d',i), 1000.25,
			CASE WHEN i=0 THEN 'rare' ELSE 'other' END,'a','k','success',200,'{}' FROM ids`)
	if err != nil {
		t.Fatal(err)
	}
	tx, err := s.db.BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	f := QueryFilters{Since: 1000.25, Until: 1000.25, Model: "rare"}
	if narrow, err := f.narrowWindow(t.Context(), tx); err != nil || narrow {
		t.Fatalf("201 keys: narrow=%t err=%v", narrow, err)
	}
	if _, err := tx.Exec("DELETE FROM finished_requests WHERE request_id='0200'"); err != nil {
		t.Fatal(err)
	}
	if narrow, err := f.narrowWindow(t.Context(), tx); err != nil || !narrow {
		t.Fatalf("200 keys: narrow=%t err=%v", narrow, err)
	}
}

// Deep pages must keep SQL's ID tie-breaker and apply the whole filter
// before skipping. Missing optional indexes may require a key sort, but
// never reading the status of an off-page row to perform that sort.
func TestDeepSummaryPage(t *testing.T) {
	for _, enc := range []string{"UTF-8", "UTF-16le", "UTF-16be"} {
		t.Run(enc, func(t *testing.T) {
			s := newEncodedStore(t, enc)
			s.db.SetMaxOpenConns(1)
			_, err := s.db.Exec(`WITH RECURSIVE ids(i) AS (SELECT 0 UNION ALL SELECT i+1 FROM ids WHERE i < 1803)
				INSERT INTO finished_requests SELECT printf('请求%04d',i), 1000.25+i/600, 'm',
					CASE WHEN i%2=0 THEN '账号' ELSE '' END, CASE WHEN i%2=0 THEN '' ELSE 'k' END,
					'success',200,json_object('total_tokens',i) FROM ids`)
			if err != nil {
				t.Fatal(err)
			}
			check := func() {
				t.Helper()
				for _, tc := range []struct {
					f                              QueryFilters
					page, size, total, first, step int
				}{
					{QueryFilters{}, 9, 200, 1804, 203, 1},
					{QueryFilters{Since: 1001.25, Until: 1001.25}, 9, 50, 600, 799, 1},
					{QueryFilters{AccountID: "账号", Until: 1002.25}, 9, 50, 900, 998, 2},
					{QueryFilters{KeyID: "k", Since: 1001.25}, 13, 50, 602, 603, 2},
					{QueryFilters{KeyID: "__anonymous__"}, 9, 50, 902, 1002, 2},
					{QueryFilters{AccountID: "__unassigned__"}, 9, 50, 902, 1003, 2},
				} {
					rows, n, err := s.QuerySummaryPage(t.Context(), tc.page, tc.size, tc.f)
					if err != nil || n != tc.total || len(rows) != min(tc.size, n-(tc.page-1)*tc.size) {
						t.Fatalf("%+v: got %d/%d, err=%v", tc, len(rows), n, err)
					}
					for j, r := range rows {
						i := tc.first - j*tc.step
						if r.RequestID != fmt.Sprintf("请求%04d", i) || fmt.Sprint(r.TotalTokens) != fmt.Sprint(i) {
							t.Fatalf("%+v: row %d = %+v", tc, j, r)
						}
					}
				}
			}
			check()
			_, err = s.db.Exec(`DROP INDEX finished_requests_order;
				DROP INDEX finished_requests_account_time;
				DROP INDEX finished_requests_key_time;
				CREATE TEMP VIEW finished_requests AS SELECT request_id, started_at, model, account_id, key_id, result,
					CASE WHEN request_id IN ('请求0003','请求1803') THEN abs(-9223372036854775808) ELSE status_code END AS status_code,
					payload FROM main.finished_requests`)
			if err != nil {
				t.Fatal(err)
			}
			check()
			if _, _, err := s.QuerySummaryPage(t.Context(), 10, 200, QueryFilters{}); err == nil {
				t.Fatal("missing error on the page containing the bad row")
			}
		})
	}
}

func TestSummaryCancelledDuringLastRow(t *testing.T) {
	s := newEncodedStore(t, "UTF-8")
	_, err := s.db.Exec(`WITH RECURSIVE ids(i) AS (SELECT 0 UNION ALL SELECT i+1 FROM ids WHERE i < 400)
		INSERT INTO finished_requests SELECT i, 1000, 'm', 'a', 'k', 'success', 200, '{}' FROM ids`)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	rows, total, err := queryPage(ctx, s, 401, 1, QueryFilters{}, pageSummaries, func(*sql.Rows) (bool, bool, error) {
		cancel()
		return true, true, nil
	})
	if !errors.Is(err, context.Canceled) || rows != nil || total != 0 {
		t.Fatalf("cancelled page = %v/%d, err=%v", rows, total, err)
	}
}

func BenchmarkDeepSummaryPage(b *testing.B) {
	const n = 8192
	s := New(filepath.Join(b.TempDir(), "requests.sqlite3"), true, 7, n)
	b.Cleanup(s.Close)
	if s.db == nil {
		b.Fatal("history unavailable")
	}
	_, err := s.db.Exec(`WITH RECURSIVE ids(i) AS (SELECT 0 UNION ALL SELECT i+1 FROM ids WHERE i+1 < ?)
		INSERT INTO requests SELECT printf('req_%032x',(i*131)%?), 1000.25+i/4, 'm',
			'a'||(i%2), 'k'||(i%4), 'success', 200, '{"protocol":"openai"}' FROM ids`, n, n)
	if err != nil {
		b.Fatal(err)
	}
	for _, tc := range []struct {
		name              string
		f                 QueryFilters
		page, size, total int
	}{
		{"first", QueryFilters{}, 1, 50, n},
		{"time", QueryFilters{}, 100, 50, n},
		{"window", QueryFilters{Since: 1000.25, Until: 3000.25}, 100, 50, 8004},
		{"account", QueryFilters{AccountID: "a0"}, 70, 50, n / 2},
		{"key", QueryFilters{KeyID: "k3"}, 39, 50, n / 4},
		{"maxPageSize", QueryFilters{}, 40, 200, n},
	} {
		b.Run(tc.name, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				items, total, err := s.QuerySummaryPage(b.Context(), tc.page, tc.size, tc.f)
				if err != nil || total != tc.total || len(items) != tc.size {
					b.Fatalf("got %d/%d err=%v", len(items), total, err)
				}
			}
		})
	}
}

func TestCountDensityRequiresLargeMajorityOnOneIndex(t *testing.T) {
	s := newEncodedStore(t, "UTF-8")
	exec := func(q string) {
		t.Helper()
		if _, err := s.db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	check := func(f QueryFilters, want bool) {
		t.Helper()
		tx, err := s.db.BeginTx(t.Context(), &sql.TxOptions{ReadOnly: true})
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		if got, err := f.denseCount(t.Context(), tx); err != nil || got != want {
			t.Errorf("%+v: dense=%v want %v, err=%v", f, got, want, err)
		}
	}
	exec(`WITH RECURSIVE ids(i) AS (SELECT 0 UNION ALL SELECT i+1 FROM ids WHERE i<401)
		INSERT INTO finished_requests SELECT i, i, CASE WHEN i>200 THEN 'other'
			WHEN i%2=0 THEN 'm' ELSE 'models/m' END, 'a','k','success',200,'{}' FROM ids`)
	model := QueryFilters{Model: "models/m", Protocol: "openai"}
	result := QueryFilters{Result: "success", Search: "a"}
	check(model, false) // Exactly half.
	exec("DELETE FROM finished_requests WHERE request_id = '401'")
	check(model, true)
	check(result, true)
	for _, f := range []QueryFilters{
		{Model: "m"}, {Model: "m", Retried: new(false)}, {Model: "m", Result: "success", Search: "a"},
		{Result: "failed", Protocol: "openai"}, {Model: "m", MinElapsed: 1, Since: 1},
		{Model: "m", KeyID: "k", Search: "a"}, {AccountID: "a", Result: "success", MinElapsed: 1},
	} {
		check(f, false)
	}
	exec("DELETE FROM finished_requests WHERE started_at >= 200")
	check(model, false) // All match, but only 200 candidates.
	exec("INSERT INTO finished_requests VALUES ('extra', 201,'m','a','k','success',200,'{}')")
	check(model, true)
	exec("DROP INDEX finished_requests_model")
	check(model, false)
	check(result, true)
	exec("ANALYZE")
	check(result, false)
}

func TestDenseCountsKeepPayloadFiltersAndReadErrorsInScope(t *testing.T) {
	for _, enc := range []string{"UTF-8", "UTF-16le", "UTF-16be"} {
		t.Run(enc, func(t *testing.T) {
			s := newEncodedStore(t, enc)
			// Only the oldest two match. A bad payload outside the candidate
			// set must never reach json_extract, even in a sequential scan.
			_, err := s.db.Exec(`WITH RECURSIVE ids(i) AS (SELECT 0 UNION ALL SELECT i+1 FROM ids WHERE i<300)
				INSERT INTO requests SELECT printf('%03d',i), i,
					CASE WHEN i=300 THEN 'other' WHEN i%2=0 THEN 'm' ELSE 'models/m' END,
					'a','k',CASE WHEN i=300 THEN 'error' ELSE 'success' END,200,
					json_object('request_id',printf('%03d',i),'protocol','openai','elapsed_ms',301-i) FROM ids;
				UPDATE finished_requests SET payload='{' WHERE request_id='300'`)
			if err != nil {
				t.Fatal(err)
			}
			for _, f := range []QueryFilters{
				{Model: "m", Protocol: "openai", MinElapsed: 300},
				{Result: "success", Search: "live", SearchAccountIDs: []string{"a"}, MinElapsed: 300},
			} {
				short, n, err := s.QuerySummaryPage(t.Context(), 2, 1, f)
				if err != nil || n != 2 || len(short) != 1 || short[0].RequestID != "000" {
					t.Fatalf("%+v summary: %v/%d, %v", f, short, n, err)
				}
				full, n, err := s.QueryPage(t.Context(), 1, 1, f)
				if err != nil || n != 2 || len(full) != 1 || full[0].RequestID != "001" {
					t.Fatalf("%+v details: %v/%d, %v", f, full, n, err)
				}
				var buf bytes.Buffer
				out, err := s.Export(t.Context(), &buf, f, true, 4096)
				if err != nil || out.Total != 2 || out.Count != 2 || out.Truncated {
					t.Fatalf("%+v export: %+v, %v", f, out, err)
				}
			}
			if _, err := s.db.Exec("UPDATE finished_requests SET payload='{' WHERE request_id='002'"); err != nil {
				t.Fatal(err)
			}
			if _, _, err := s.QuerySummaryPage(t.Context(), 1, 1, QueryFilters{Model: "m", Protocol: "missing"}); err == nil {
				t.Fatal("matching model's malformed payload was ignored")
			}
		})
	}
}
