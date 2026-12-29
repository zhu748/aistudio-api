package history

import (
	"bytes"
	"context"
	"errors"
	"io"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestExportMixedCapturesRespectExactByteLimit(t *testing.T) {
	s := newTestHistory(t, 7, 100)
	now := float64(time.Now().Unix())
	body := strings.Repeat("中", 32<<10)
	for i, raw := range []string{
		"",
		" null ",
		`{"other":9007199254740993,"client_headers":[["Authorization","fixture"]],"body":"` + body + `"}`,
		`{ "id" : "plain" }`,
		`{"client_headers":"incorrect"}`,
		`{"Client_Headers":[["X-Page-Token","page"]],"id":"tail"}`,
	} {
		if _, err := s.db.Exec("INSERT INTO requests VALUES (?, ?, '', '', '', 'success', 200, ?)", strconv.Itoa(i), now-float64(i), raw); err != nil {
			t.Fatal(err)
		}
	}
	head := `[{"body":"` + body + `","client_headers":[["Authorization","[REDACTED]"]],"other":9007199254740993},{ "id" : "plain" }`
	full := head + `,{"Client_Headers":[["X-Page-Token","page"]],"id":"tail"}` + "]\n"
	for _, tc := range []struct {
		budget, count int
		want          string
	}{
		{len(full), 3, full},
		{len(full) - 1, 2, head + "]\n"},
	} {
		var dst bytes.Buffer
		result, err := s.Export(t.Context(), &dst, QueryFilters{}, true, tc.budget)
		if err != nil || result.Count != tc.count || result.Total != 6 || !result.Truncated || dst.String() != tc.want {
			t.Fatalf("budget=%d, result=%+v, bytes=%d, err=%v", tc.budget, result, dst.Len(), err)
		}
	}
}

func TestExportSkipsEmptyRowsButStopsAtOversizedDocument(t *testing.T) {
	s := newTestHistory(t, 7, 100)
	now := float64(time.Now().Unix())
	for i, raw := range []string{
		`{"id":"first"}`,
		"",
		`{"id":"second"}`,
		`{"large":"` + strings.Repeat("x", 1024) + `"}`,
		`{"id":"tail"}`,
	} {
		if _, err := s.db.Exec("INSERT INTO requests VALUES (?, ?, '', '', '', 'success', 200, ?)", strconv.Itoa(i), now-float64(i), raw); err != nil {
			t.Fatal(err)
		}
	}
	for _, limit := range []int{128, 2048} {
		var dst bytes.Buffer
		result, err := s.Export(t.Context(), &dst, QueryFilters{}, true, limit)
		if err != nil || !result.Truncated || result.Total != 5 {
			t.Fatalf("limit %d: %+v, %v", limit, result, err)
		}
		if limit == 128 {
			if result.Count != 2 || dst.String() != "[{\"id\":\"first\"},{\"id\":\"second\"}]\n" {
				t.Fatalf("export continued past a NULL placeholder or stopped on an empty row: %s", dst.String())
			}
		} else if result.Count != 4 || !strings.HasSuffix(dst.String(), ",{\"id\":\"tail\"}]\n") {
			t.Fatalf("complete export lost rows: %s", dst.String())
		}
	}
}

func BenchmarkHistoryExportCaptures(b *testing.B) {
	const count = 32
	for _, n := range []int{0, 32 << 10, 240 << 10} {
		b.Run(strconv.Itoa(n), func(b *testing.B) {
			s := newTestHistory(b, 7, 1000)
			rec := Record{Result: "success", StatusCode: 200, StartedAt: float64(time.Now().Unix())}
			if n > 0 {
				rec.ClientBody = strings.Repeat("x", n)
				rec.ClientHeaders = [][2]string{{"Authorization", "fixture"}, {"Content-Type", "application/json"}}
			}
			for i := range count {
				rec.RequestID = strconv.Itoa(i)
				s.Finish(rec)
			}
			b.ReportAllocs()
			for b.Loop() {
				result, err := s.Export(b.Context(), io.Discard, QueryFilters{}, true, 64<<20)
				if err != nil || result.Count != count || result.Truncated {
					b.Fatalf("export: %+v, %v", result, err)
				}
			}
		})
	}
}

func TestExportUsesUTF8BudgetAcrossDatabaseEncodings(t *testing.T) {
	for _, enc := range []string{"UTF-8", "UTF-16le", "UTF-16be"} {
		t.Run(enc, func(t *testing.T) {
			s := newEncodedStore(t, enc)
			now := time.Now().Unix()
			first := `{"id":"first","legacy":9007199254740993,"text":"` + strings.Repeat("abc中🙂", 120) + `"}`
			// The raw row exceeds the budget in UTF-8 but not UTF-16. Do not
			// admit it just because protecting old headers would shrink it.
			large := `{"client_headers":[["Authorization","` + strings.Repeat("汉", 500) + `"]]}`
			for i, raw := range []string{first, large, `{"id":"tail"}`} {
				if _, err := s.db.Exec("INSERT INTO requests VALUES (?, ?, '', '', '', 'success', 200, ?)", strconv.Itoa(i), now-int64(i), raw); err != nil {
					t.Fatal(err)
				}
			}
			array := "[" + first + "]\n"
			wrapped := `{"items":[` + first + `],"total":1,"page":1,"page_size":5000,"truncated":false}` + "\n"
			for _, tc := range []struct {
				itemsOnly bool
				limit     int
				count     int
				want      string
			}{
				{true, len(array), 1, array},
				{true, len(array) - 1, 0, "[]\n"},
				{false, len(wrapped), 1, wrapped},
				{false, len(wrapped) - 1, 0, `{"items":[],"total":1,"page":1,"page_size":5000,"truncated":true}` + "\n"},
			} {
				var dst bytes.Buffer
				r, err := s.Export(t.Context(), &dst, QueryFilters{Since: float64(now)}, tc.itemsOnly, tc.limit)
				if err != nil || r.Total != 1 || r.Count != tc.count || r.Truncated != (tc.count == 0) || dst.String() != tc.want {
					t.Errorf("items=%t cap=%d: %+v bytes=%d err=%v", tc.itemsOnly, tc.limit, r, dst.Len(), err)
				}
			}
			var dst bytes.Buffer
			r, err := s.Export(t.Context(), &dst, QueryFilters{}, true, len(array)+128)
			if err != nil || r.Total != 3 || !r.Truncated || r.Count != 1 || dst.String() != array {
				t.Fatalf("oversized raw document: %+v bytes=%d err=%v", r, dst.Len(), err)
			}
		})
	}
}

func TestExportFitsExactTruncatedEnvelope(t *testing.T) {
	s := newEncodedStore(t, "UTF-8")
	now := time.Now().Unix()
	for i, raw := range []string{`{"id":"first"}`, `{"id":"second"}`} {
		if _, err := s.db.Exec("INSERT INTO requests VALUES (?, ?, '', '', '', 'success', 200, ?)", strconv.Itoa(i), now-int64(i), raw); err != nil {
			t.Fatal(err)
		}
	}
	const want = `{"items":[{"id":"first"}],"total":2,"page":1,"page_size":5000,"truncated":true}` + "\n"
	var dst bytes.Buffer
	r, err := s.Export(t.Context(), &dst, QueryFilters{}, false, len(want))
	if err != nil || !r.Truncated || r.Count != 1 || r.Total != 2 || dst.String() != want {
		t.Fatalf("exact truncated envelope: %+v body=%q err=%v", r, dst.String(), err)
	}
}

// Give an off-page document an observable read cost. A temporary view on
// one connection raises a SQL error if the document reaches the projection.
// This checks actual reads, independently of SQLite's query-plan wording.
func TestFilteredDetailsDeferDocumentsUntilNeeded(t *testing.T) {
	for _, enc := range []string{"UTF-8", "UTF-16le", "UTF-16be"} {
		t.Run(enc, func(t *testing.T) {
			s := newEncodedStore(t, enc)
			s.db.SetMaxOpenConns(1)
			now := time.Now().Unix()
			const first = `{"request_id":"z","n":9007199254740993,"text":"示例"}`
			for _, item := range []struct{ id, model, raw string }{
				{"a", "model", `{"request_id":"a"}`},
				{"b", "models/model", `{"request_id":"b","text":"` + strings.Repeat("x", 512) + `"}`},
				{"z", "model", first},
			} {
				if _, err := s.db.Exec("INSERT INTO requests VALUES (?, ?, ?, '', '', 'success', 200, ?)", item.id, now, item.model, item.raw); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := s.db.Exec(`PRAGMA reverse_unordered_selects = ON;
				CREATE TEMP VIEW requests AS
				SELECT request_id, CASE WHEN request_id = 'a' THEN abs(-9223372036854775808) ELSE payload END AS payload
				FROM main.requests`); err != nil {
				t.Fatal(err)
			}
			for _, filter := range []QueryFilters{
				{Model: "model"}, {Result: "success"},
				{Model: "models/model", Result: "success", Since: float64(now)},
			} {
				rows, total, err := s.QueryPage(t.Context(), 2, 1, filter)
				if err != nil || total != 3 || len(rows) != 1 || rows[0].RequestID != "b" {
					t.Errorf("%+v: second detail: %d/%d, %v", filter, len(rows), total, err)
				}
				if _, _, err := s.QueryPage(t.Context(), 3, 1, filter); err == nil {
					t.Errorf("%+v: third detail should report the read error", filter)
				}
				var buf bytes.Buffer
				out, err := s.Export(t.Context(), &buf, filter, true, 128)
				if err != nil || out.Total != 3 || out.Count != 1 || !out.Truncated || buf.String() != "["+first+"]\n" {
					t.Errorf("%+v: limited export: %+v bytes=%d, %v", filter, out, buf.Len(), err)
				}
				if _, err := s.Export(t.Context(), io.Discard, filter, true, 1024); err == nil {
					t.Errorf("%+v: full export should report the read error", filter)
				}
			}
		})
	}
}

func BenchmarkFilteredCaptures(b *testing.B) {
	const n = 256
	s := newTestHistory(b, 7, n)
	now := float64(time.Now().Unix())
	body := strings.Repeat("x", 32<<10)
	for i := range n {
		s.Finish(Record{RequestID: strconv.Itoa(i), StartedAt: now - float64(i), Result: "success", Model: "example", ClientBody: body})
	}
	f := QueryFilters{Model: "example"}
	b.Run("limitedExport", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			out, err := s.Export(b.Context(), io.Discard, f, true, 128<<10)
			if err != nil || out.Count != 3 || !out.Truncated || out.Total != n {
				b.Fatalf("export: %+v, %v", out, err)
			}
		}
	})
	b.Run("deepPage", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			rows, total, err := s.QueryPage(b.Context(), n/4, 4, f)
			if err != nil || total != n || len(rows) != 4 || rows[0].RequestID != strconv.Itoa(n-4) {
				b.Fatalf("page: %d/%d, %v", len(rows), total, err)
			}
		}
	})
}

func TestExportProtectsDecodedHeaderNamesAndKeepsRawValues(t *testing.T) {
	for _, enc := range []string{"UTF-8", "UTF-16le", "UTF-16be"} {
		t.Run(enc, func(t *testing.T) {
			s := newEncodedStore(t, enc)
			now := time.Now().Unix()
			// A nested field or string value isn't a captured header.
			const plain = "  " + `{ "x": {"client_headers":[]}, "s":"client_headers", "x": 22 }` + " "
			const large = `{"client_headers":[["Authorization","hidden"]],"z":9007199254740993,"b":1.230e-12,"nested": [ {"id":2, "id":3}, null, true ],"a":"`
			const aliases = `{"Cli\u0065nt_Headers":[["X-Client-Token","hidden"]],"client_headerſ":[["Authorization","hidden"]],"z":0,"\u007a":1}`
			const repeated = `{"client_headers":[["Authorization","hidden"]],"client_he\u0061ders":[["X-Page-Token","cursor"]],"CLIENT_HEADERS":null}`
			body := strings.Repeat("abc中文🙂", 4096)
			rows := []string{
				plain, large + body + `"}`,
				`{"client_headers":[]} true`, `[{"client_headers":[]}]`,
				`{"client_headers":[],"client_he\u0061ders":false}`,
				`{"client_headers":[],}`, `{"client_headers":[]`, aliases, repeated,
			}
			for i, raw := range rows {
				if _, err := s.db.Exec("INSERT INTO requests VALUES (?, ?, 'm', '', '', 'success', 200, ?)", strconv.Itoa(i), now-int64(i), raw); err != nil {
					t.Fatal(err)
				}
			}
			want := "[" + plain +
				`,{"a":"` + body + `","b":1.230e-12,"client_headers":[["Authorization","[REDACTED]"]],"nested":[{"id":2,"id":3},null,true],"z":9007199254740993}` +
				`,{"Client_Headers":[["X-Client-Token","[REDACTED]"]],"client_headerſ":[["Authorization","[REDACTED]"]],"z":1}` +
				`,{"CLIENT_HEADERS":null,"client_headers":[["X-Page-Token","cursor"]]}` + "]\n"
			var got bytes.Buffer
			result, err := s.Export(t.Context(), &got, QueryFilters{Model: "m"}, true, len(want))
			if err != nil || result.Total != len(rows) || result.Count != 4 || !result.Truncated || got.String() != want {
				t.Fatalf("result=%+v, bytes=%d (want %d), hidden=%v, err=%v", result, got.Len(), len(want), strings.Contains(got.String(), "hidden"), err)
			}
		})
	}
}

func TestExportStopsBeforeCancelledBody(t *testing.T) {
	s := newEncodedStore(t, "UTF-8")
	now := float64(time.Now().Unix())
	s.Finish(Record{RequestID: "first", StartedAt: now, Result: "success"})
	s.Finish(Record{RequestID: "second", StartedAt: now - 1, Result: "success", ClientBody: strings.Repeat("x", 64<<10), ClientHeaders: [][2]string{{"Authorization", "hidden"}}})
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	var after int
	dst := exportWriter(func(b []byte) (int, error) {
		if ctx.Err() != nil {
			after += len(b)
		}
		if bytes.Equal(b, []byte(",")) {
			cancel()
		}
		return len(b), nil
	})
	result, err := s.Export(ctx, dst, QueryFilters{}, true, 1<<20)
	if !errors.Is(err, context.Canceled) || after != 0 || result.Count != 1 {
		t.Fatalf("result=%+v, wrote %d bytes after cancellation, err=%v", result, after, err)
	}
	if res, err := s.Export(t.Context(), io.Discard, QueryFilters{}, true, 1<<20); err != nil || res.Count != 2 || res.Truncated {
		t.Fatalf("export after cancellation=%+v: %v", res, err)
	}
}

func TestExportPreservesAlreadyProtectedHeaderRows(t *testing.T) {
	for _, tc := range []struct{ raw, want string }{
		{` { "z":9007199254740993, "client_headers":[["Authorization","[REDACTED]"],["Content-Type","application/json"]], "a":1 } `, ""},
		{`{"client_headers":[["X-Page-Token","cursor","hidden-extra-value"]]}`, `{"client_headers":[["X-Page-Token","cursor"]]}`},
		{`{"client_headers":[["Authorization","hidden-previous-value"]],"client_he\u0061ders":[["Authorization","[REDACTED]"]]}`, `{"client_headers":[["Authorization","[REDACTED]"]]}`},
	} {
		var row exportRow
		row.WriteString(tc.raw)
		var protected bytes.Buffer
		want := tc.want
		if want == "" {
			want = tc.raw
		}
		if got := row.protect(&protected); string(got) != want {
			t.Errorf("protect %q = %q, want %q", tc.raw, got, want)
		}
	}
}
