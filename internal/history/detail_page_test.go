package history

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func newEncodedStore(t *testing.T, enc string) *Store {
	t.Helper()
	path := filepath.Join(t.TempDir(), "history.sqlite3")
	db, err := sql.Open("sqlite", sqliteDSN(path))
	if err != nil {
		t.Fatal(err)
	}
	if _, err = db.Exec("PRAGMA encoding = '" + enc + "'; " + requestsSchema); err != nil {
		_ = db.Close()
		t.Fatal(err)
	}
	if err = db.Close(); err != nil {
		t.Fatal(err)
	}
	s := New(path, true, 7, 100)
	t.Cleanup(s.Close)
	if s.db == nil {
		t.Fatal("history unavailable")
	}
	var actual string
	if err := s.db.QueryRow("PRAGMA encoding").Scan(&actual); err != nil || actual != enc {
		t.Fatalf("encoding = %q: %v", actual, err)
	}
	return s
}

func TestDetailReadsPreserveTextAndBorrowedRows(t *testing.T) {
	for _, enc := range []string{"UTF-8", "UTF-16le", "UTF-16be"} {
		t.Run(enc, func(t *testing.T) {
			s := newEncodedStore(t, enc)
			now := float64(time.Now().Unix())
			for i := range 4 {
				id := fmt.Sprintf("req_%d", i)
				s.Finish(Record{RequestID: id, StartedAt: now - float64(i), Result: "success", Model: "示例", Payload: json.RawMessage(`{"id":"` + id + `","n":9007199254740993}`)})
			}
			if _, err := s.db.Exec("INSERT INTO requests VALUES ('empty',?,'','','','error',500,'')", now+1); err != nil {
				t.Fatal(err)
			}
			details, total, err := s.QueryPage(t.Context(), 1, 50, QueryFilters{})
			if err != nil || total != 5 || len(details) != 4 {
				t.Fatalf("details: %d/%d %v", len(details), total, err)
			}
			summaries, total, err := s.QuerySummaries(t.Context(), 1, 50, QueryFilters{Result: "success"})
			if err != nil || total != 4 || len(summaries) != 4 {
				t.Fatalf("summaries: %d/%d %v", len(summaries), total, err)
			}
			for i, row := range details {
				id := fmt.Sprintf("req_%d", i)
				expected := `{"id":"` + id + `","n":9007199254740993}`
				one, ok, err := s.GetContext(t.Context(), id)
				var summary RequestSummary
				if err != nil || !ok || json.Unmarshal(summaries[i], &summary) != nil || summary.RequestID != id || summary.Model != "示例" ||
					row.RequestID != id || row.Model != "示例" || string(row.Payload) != expected || one.Model != row.Model || string(one.Payload) != expected {
					t.Fatalf("row %d: detail=%s, single=%s, summary=%s, err=%v", i, row.Payload, one.Payload, summaries[i], err)
				}
			}
			if _, err := s.db.Exec(`INSERT INTO finished_requests VALUES ('missing',?,'','','','error',500,'{}')`, now); err != nil {
				t.Fatal(err)
			}
			if _, _, err := s.QueryPage(t.Context(), 1, 50, QueryFilters{}); err == nil {
				t.Fatal("missing detail was silently ignored")
			}
		})
	}
}

func BenchmarkHistoryDetailPage(b *testing.B) {
	const count = 32
	for _, n := range []int{0, 32 << 10, 240 << 10} {
		b.Run(fmt.Sprint(n), func(b *testing.B) {
			s := New(filepath.Join(b.TempDir(), "requests.sqlite3"), true, 7, count)
			b.Cleanup(s.Close)
			now := float64(time.Now().Unix())
			for i := range count {
				rec := Record{RequestID: fmt.Sprintf("req_%d", i), StartedAt: now - float64(i), Result: "success", StatusCode: 200, Model: "fixture", Usage: map[string]any{"total_tokens": 7}}
				if n > 0 {
					rec.Payload = json.RawMessage(`{"text":"` + strings.Repeat("x", n) + `"}`)
				}
				s.Finish(rec)
			}
			b.Run("single", func(b *testing.B) {
				b.ReportAllocs()
				for b.Loop() {
					item, ok, err := s.GetContext(b.Context(), "req_0")
					if err != nil || !ok || item.Model != "fixture" {
						b.Fatal(err)
					}
				}
			})
			b.Run("summaries", func(b *testing.B) {
				b.ReportAllocs()
				for b.Loop() {
					items, total, err := s.QuerySummaries(b.Context(), 1, count, QueryFilters{})
					if err != nil || total != count || len(items) != count {
						b.Fatal(err)
					}
				}
			})
			for _, size := range []int{1, count} {
				b.Run(fmt.Sprint(size), func(b *testing.B) {
					b.ReportAllocs()
					for b.Loop() {
						items, total, err := s.QueryPage(b.Context(), 1, size, QueryFilters{})
						if err != nil || total != count || len(items) != size || items[size-1].Model != "fixture" {
							b.Fatalf("detail count %d/%d, err=%v", len(items), total, err)
						}
					}
				})
			}
		})
	}
}

func TestSummaryProjectionPreservesOptionalFieldsAndIntegerCounts(t *testing.T) {
	s := New(filepath.Join(t.TempDir(), "history.sqlite3"), true, 7, 100)
	t.Cleanup(s.Close)
	now := float64(time.Now().Unix())
	for i, raw := range []string{
		`{"is_stream":1.0,"protocol":"openai","attempts":[{}],"elapsed_ms":1.5,"first_byte_ms":0,"usage":{"prompt_tokens":9007199254740993,"completion_tokens":2}}`,
		`{"is_stream":null,"elapsed_ms":"unknown","first_byte_ms":"unknown","usage":{"total_tokens":9007199254740993}}`,
		`{"stage":42,"usage":{"prompt_tokens":9223372036854775807,"completion_tokens":1}}`,
		`{}`,
	} {
		if _, err := s.db.Exec("INSERT INTO requests VALUES (?, ?, 'model', '', '', 'success', 200, ?)", fmt.Sprintf("req_%d", i), now-float64(i), raw); err != nil {
			t.Fatal(err)
		}
	}
	rows, n, err := s.QuerySummaryPage(t.Context(), 1, 50, QueryFilters{})
	if err != nil || n != 4 || len(rows) != 4 {
		t.Fatalf("summary page: rows=%d total=%d err=%v", len(rows), n, err)
	}
	for i, row := range rows {
		total, err := json.Marshal(row.TotalTokens)
		want := []string{"9007199254740995", "9007199254740993", "null", "null"}[i]
		if err != nil || string(total) != want {
			t.Fatalf("row %d tokens = %s (%v), want %s", i, total, err, want)
		}
		if i == 0 {
			if !row.IsStream || row.Protocol == nil || *row.Protocol != "openai" || row.AttemptCount != 1 ||
				row.ElapsedMs == nil || *row.ElapsedMs != 1.5 || row.FirstByteMs == nil || *row.FirstByteMs != 0 {
				t.Fatalf("lost first row fields: %+v", row)
			}
		} else if row.IsStream || row.Protocol != nil || row.AttemptCount != 0 || row.ElapsedMs != nil || row.FirstByteMs != nil || row.Stage != nil {
			t.Fatalf("row %d inherited fields or reported an unknown duration: %+v", i, row)
		}
	}
}

func TestArchivedDurationsAreOptionalNotCoerced(t *testing.T) {
	s := New(filepath.Join(t.TempDir(), "history.sqlite3"), true, 7, 100)
	t.Cleanup(s.Close)
	now := time.Now().Unix()
	values := []string{`"30000"`, `"unknown"`, `{"v":4}`, `[7]`, `true`, `false`, `1e999`, `null`, `0`, `102.93`}
	for i, value := range values {
		id := fmt.Sprintf("req_%d", i)
		doc := fmt.Sprintf(`{"request_id":%q,"elapsed_ms":%s,"first_byte_ms":%[2]s,"first_content_ms":%[2]s,"first_thought_ms":%[2]s,"generation_ms":%[2]s,
			"client_headers":[["Authorization","old-private"]],"payload":{"elapsed_ms":"original","id":9007199254740993},
			"attempts":[{"elapsed_ms":8.5}],"events":[{"stage":"finished","elapsed_ms":9}],"model":"示例"}`, id, value)
		if _, err := s.db.Exec("INSERT INTO requests VALUES (?, ?, 'm', '', '', 'success', 200, ?)", id, now-int64(i), doc); err != nil {
			t.Fatal(err)
		}
	}
	items, total, err := s.QueryPage(t.Context(), 1, 50, QueryFilters{})
	if err != nil || total != len(values) || len(items) != total {
		t.Fatalf("details: %d/%d, err=%v", len(items), total, err)
	}
	for i, entry := range items {
		id := fmt.Sprintf("req_%d", i)
		one, found, err := s.GetContext(t.Context(), id)
		if err != nil || !found {
			t.Fatalf("read %s: found=%v err=%v", id, found, err)
		}
		for _, item := range []Record{entry, one} {
			if item.RequestID != id || item.Model != "示例" || len(item.ClientHeaders) != 1 || item.ClientHeaders[0][1] != "[REDACTED]" ||
				string(item.Payload) != `{"elapsed_ms":"original","id":9007199254740993}` || len(item.Attempts) != 1 || item.Attempts[0].ElapsedMs != 8.5 ||
				len(item.Events) != 1 || item.Events[0].Stage != "finished" || item.Events[0].ElapsedMs != 9 {
				t.Fatalf("%s: lost metadata or capture", id)
			}
			check := func(key string, n *float64) {
				t.Helper()
				switch values[i] {
				case "0", "102.93":
					if n == nil || fmt.Sprint(*n) != values[i] {
						t.Errorf("%s: %s lost %s", id, key, values[i])
					}
				default:
					if n != nil {
						t.Errorf("%s: %s became %g", id, key, *n)
					}
				}
			}
			check("elapsed", item.Summary().ElapsedMs)
			check("byte", item.FirstByteMs)
			check("thought", item.FirstThoughtMs)
			check("content", item.FirstContentMs)
			check("generation", item.GenerationMs)
		}
	}
}

func TestArchivedDurationsDoNotMaskOtherErrors(t *testing.T) {
	for _, doc := range []string{
		`{"elapsed_ms":"bad","status_code":"200"}`,
		`{"client_headers":42,"first_byte_ms":false}`,
		`{"elapsed_ms":1.5,"generation_ms":[}`,
	} {
		if _, ok := decodeRecord([]byte(doc)); ok {
			t.Errorf("accepted %s", doc)
		}
	}
}

func TestUnknownDurationsDoNotLowerPercentiles(t *testing.T) {
	s := New(filepath.Join(t.TempDir(), "history.sqlite3"), true, 7, 100)
	t.Cleanup(s.Close)
	now := time.Now().Unix()
	values := []string{`"1000"`, `[]`, `{}`, `1e999`, `null`, `0`, `100`}
	for i, v := range values {
		doc := fmt.Sprintf(`{"elapsed_ms":%s,"first_byte_ms":%[1]s}`, v)
		if _, err := s.db.Exec("INSERT INTO requests VALUES (?, ?, 'm', '', '', 'success', 200, ?)", fmt.Sprint(i), now-int64(i), doc); err != nil {
			t.Fatal(err)
		}
	}
	rows, n, err := s.QuerySummaryPage(t.Context(), 1, 50, QueryFilters{})
	if err != nil || n != len(values) || len(rows) != n {
		t.Fatalf("summary rows: %d/%d %v", len(rows), n, err)
	}
	for i, row := range rows[:5] {
		if row.ElapsedMs != nil || row.FirstByteMs != nil {
			t.Errorf("sample %s should be unknown", values[i])
		}
	}
	stats, err := s.Metrics(float64(now-10), float64(now), "", "")
	if err != nil {
		t.Fatal(err)
	}
	totals := stats["totals"].(map[string]any)
	if totals["requests"] != len(values) || totals["latency_p50_ms"] != 50.0 || totals["first_byte_p95_ms"] != 95.0 {
		t.Fatalf("wrong counts or percentiles: %v", totals)
	}
}

func TestNullDetailIsNotAnEmptyRecord(t *testing.T) {
	s := New(filepath.Join(t.TempDir(), "history.sqlite3"), true, 7, 100)
	t.Cleanup(s.Close)
	now := time.Now().Unix()
	for i, raw := range []string{" \t null\n", `{"request_id":"1"}`} {
		if _, err := s.db.Exec("INSERT INTO requests VALUES (?, ?, '', '', '', 'success', 200, ?)", fmt.Sprint(i), now-int64(i), raw); err != nil {
			t.Fatal(err)
		}
	}
	if _, found, err := s.GetContext(t.Context(), "0"); found || err == nil {
		t.Errorf("null detail: found=%v err=%v", found, err)
	}
	rows, n, err := s.QueryPage(t.Context(), 1, 10, QueryFilters{})
	if err != nil || n != 2 || len(rows) != 1 || rows[0].RequestID != "1" {
		t.Errorf("page with null detail: %d/%d err=%v", len(rows), n, err)
	}
}

// Without a time index, sorting documents instead of keys would read
// off-page bodies and even the last body before returning the first.
func TestDeepDetailPage(t *testing.T) {
	for _, enc := range []string{"UTF-8", "UTF-16le", "UTF-16be"} {
		t.Run(enc, func(t *testing.T) {
			s := newEncodedStore(t, enc)
			s.db.SetMaxOpenConns(1)
			_, err := s.db.Exec(`WITH RECURSIVE ids(i) AS (SELECT 0 UNION ALL SELECT i+1 FROM ids WHERE i < 1803)
				INSERT INTO requests SELECT printf('请求%04d',i), 1000.25+i/600,'m',
				 CASE WHEN i%2=0 THEN '账号' ELSE '' END, CASE WHEN i%2=0 THEN '' ELSE 'k' END,
				 'success',200,CASE i WHEN 202 THEN 'null' WHEN 201 THEN '{' WHEN 200 THEN ''
				  ELSE json_object('request_id',printf('请求%04d',i),'payload',json('{"n":9007199254740993}')) END FROM ids;
				CREATE TEMP VIEW requests AS SELECT request_id,
				 CASE WHEN request_id IN ('请求1803','请求0002') THEN abs(-9223372036854775808) ELSE payload END AS payload
				 FROM main.requests WHERE request_id != '请求0000'`)
			if err != nil {
				t.Fatal(err)
			}
			check := func() {
				t.Helper()
				for _, tc := range []struct {
					f                        QueryFilters
					size, total, first, step int
				}{
					{QueryFilters{}, 200, 1804, 203, 1},
					{QueryFilters{Since: 1001.25, Until: 1001.25}, 50, 600, 799, 1},
					{QueryFilters{AccountID: "账号"}, 50, 902, 1002, 2},
					{QueryFilters{KeyID: "k"}, 50, 902, 1003, 2},
				} {
					rows, n, err := s.QueryPage(t.Context(), 9, tc.size, tc.f)
					if err != nil || n != tc.total {
						t.Fatalf("%+v: total=%d err=%v", tc, n, err)
					}
					j := 0
					for k := range tc.size {
						i := tc.first - k*tc.step
						if i >= 200 && i <= 202 {
							continue // Bad documents occupy their slots.
						}
						if j >= len(rows) || rows[j].RequestID != fmt.Sprintf("请求%04d", i) || string(rows[j].Payload) != `{"n":9007199254740993}` {
							t.Fatalf("%+v: missing or wrong row %d at %d/%d", tc, i, j, len(rows))
						}
						j++
					}
					if len(rows) != j {
						t.Fatalf("%+v: got %d rows, want %d", tc, len(rows), j)
					}
				}
			}
			check()
			if _, err := s.db.Exec("DROP INDEX finished_requests_order; DROP INDEX finished_requests_account_time; DROP INDEX finished_requests_key_time"); err != nil {
				t.Fatal(err)
			}
			check()

			// Page 10 starts with 0003; the read of 0002 must fail only after
			// that row, and must discard the partial result.
			scanned := 0
			rows, n, err := queryPage(t.Context(), s, 10, 200, QueryFilters{}, pageDetails, func(r *sql.Rows) (string, bool, error) {
				scanned++
				var body string
				err := r.Scan(&body)
				return body, true, err
			})
			if scanned != 1 || err == nil || rows != nil || n != 0 {
				t.Fatalf("scanned=%d result=%v/%d err=%v", scanned, rows, n, err)
			}
			if rows, n, err := s.QueryPage(t.Context(), 1804, 1, QueryFilters{}); err == nil || rows != nil || n != 0 {
				t.Fatalf("missing document: got %d/%d err=%v", len(rows), n, err)
			}
		})
	}
}

func BenchmarkDeepDetailPage(b *testing.B) {
	const n = 8192
	s := New(filepath.Join(b.TempDir(), "requests.sqlite3"), true, 7, n)
	b.Cleanup(s.Close)
	if s.db == nil {
		b.Fatal("history unavailable")
	}
	_, err := s.db.Exec(`WITH RECURSIVE ids(i) AS (SELECT 0 UNION ALL SELECT i+1 FROM ids WHERE i+1 < ?)
		INSERT INTO requests SELECT printf('req_%032x',(i*131)%?),1000.25+i/4,'m','a','k','success',200,
			json_object('request_id',printf('req_%032x',(i*131)%?),'protocol','openai') FROM ids`, n, n, n)
	if err != nil {
		b.Fatal(err)
	}
	for _, tc := range []struct{ page, size int }{{1, 50}, {9, 50}, {100, 50}, {40, 200}} {
		b.Run(fmt.Sprintf("page%d-size%d", tc.page, tc.size), func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				items, count, err := s.QueryPage(b.Context(), tc.page, tc.size, QueryFilters{})
				if err != nil || count != n || len(items) != tc.size {
					b.Fatalf("got %d/%d err=%v", len(items), count, err)
				}
			}
		})
	}
}

// Counting a model or protocol doesn't need the oldest ID. An unordered
// key sort would touch it even when the newest keys fill the page.
func TestRecentDetailPage(t *testing.T) {
	for _, enc := range []string{"UTF-8", "UTF-16le", "UTF-16be"} {
		t.Run(enc, func(t *testing.T) {
			s := newEncodedStore(t, enc)
			s.db.SetMaxOpenConns(1)
			_, err := s.db.Exec(`WITH RECURSIVE ids(i) AS (SELECT 0 UNION ALL SELECT i+1 FROM ids WHERE i<2099)
				INSERT INTO requests SELECT printf('%04d',i),1000.25+i/8,
					CASE WHEN i=1999 THEN 'other' WHEN i%2=0 THEN 'm' ELSE 'models/m' END,'a','k',
					CASE WHEN i=1998 THEN 'timeout' ELSE 'success' END,200,
					json_object('request_id',printf('%04d',i),'protocol',CASE WHEN i=1997 THEN 'other' ELSE 'openai' END)
					FROM ids;
				CREATE TEMP VIEW finished_requests AS SELECT
					CASE WHEN request_id='0000' THEN abs(-9223372036854775808) ELSE request_id END AS request_id,
					started_at,model,account_id,key_id,result,status_code,payload FROM main.finished_requests`)
			if err != nil {
				t.Fatal(err)
			}
			f := QueryFilters{Model: "models/m", Until: 1249.25, Protocol: "openai", Result: "success"}
			rows, n, err := s.QueryPage(t.Context(), 2, 50, f)
			if err != nil || n != 1997 || len(rows) != 50 {
				t.Fatalf("page = %d/%d: %v", len(rows), n, err)
			}
			for i, row := range rows {
				if row.RequestID != fmt.Sprint(1946-i) {
					t.Fatalf("row %d: %s", i, row.RequestID)
				}
			}

			// A full page of undecodable details must not trigger a second
			// query. A missing document, by contrast, is still an error.
			_, err = s.db.Exec(`CREATE TEMP VIEW requests AS SELECT request_id,
				CASE WHEN request_id BETWEEN '1897' AND '1946' THEN 'null' ELSE payload END AS payload FROM main.requests`)
			if err != nil {
				t.Fatal(err)
			}
			if rows, n, err := s.QueryPage(t.Context(), 2, 50, f); err != nil || n != 1997 || len(rows) != 0 {
				t.Fatalf("null page = %d/%d: %v", len(rows), n, err)
			}
			if _, err = s.db.Exec(`DROP VIEW temp.requests;
				CREATE TEMP VIEW requests AS SELECT * FROM main.requests WHERE request_id!='1897'`); err != nil {
				t.Fatal(err)
			}
			if rows, n, err := s.QueryPage(t.Context(), 2, 50, f); err == nil || !strings.Contains(err.Error(), "missing request history document") || rows != nil || n != 0 {
				t.Fatalf("missing detail = %d/%d: %v", len(rows), n, err)
			}

			// A gap after 54 matches leaves four page keys in the prefix.
			// Read no partial details: the fallback should scan exactly 50.
			_, err = s.db.Exec(`DROP VIEW temp.requests; DROP VIEW temp.finished_requests;
				UPDATE finished_requests SET payload='{}' WHERE request_id BETWEEN '1800' AND '1942'`)
			if err != nil {
				t.Fatal(err)
			}
			scanned := 0
			body, n, err := queryPage(t.Context(), s, 2, 50, f, pageDetails, func(r *sql.Rows) (string, bool, error) {
				scanned++
				var doc string
				err := r.Scan(&doc)
				return doc, true, err
			})
			if err != nil || n != 1854 || scanned != 50 || len(body) != 50 {
				t.Fatalf("fallback = %d/%d, scanned %d: %v", len(body), n, scanned, err)
			}
			for i, doc := range body {
				want := 1946 - i
				if i >= 4 {
					want -= 143
				}
				if !strings.Contains(doc, fmt.Sprintf(`"request_id":"%d"`, want)) {
					t.Fatalf("fallback row %d: %s", i, doc)
				}
			}
		})
	}
}
