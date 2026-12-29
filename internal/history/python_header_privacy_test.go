package history

import (
	"bytes"
	"strings"
	"testing"
	"time"
)

func TestOldAndNewDiagnosticsHidePrivateHeaderFields(t *testing.T) {
	store := newTestHistory(t, 7, 100)
	now := float64(time.Now().Unix())
	headers := [][2]string{{"X-Client-Token", "synthetic-private-value"}, {"X-Page-Token", "visible-cursor"}}
	store.Finish(Record{RequestID: "new", StartedAt: now, Result: "success", ClientHeaders: headers})
	var dbCopy string
	if err := store.db.QueryRow("SELECT payload FROM requests WHERE request_id='new'").Scan(&dbCopy); err != nil || strings.Contains(dbCopy, "synthetic-private-value") {
		t.Fatalf("new record was not protected before persistence: %v", err)
	}
	// Older Go versions stored custom private headers without masking.
	if _, err := store.db.Exec(`INSERT INTO requests VALUES ('old',?,'','','','success',200,'{"request_id":"old","result":"success","client_headers":[["X-Custom-Secret","synthetic-private-value"],["X-Page-Token","visible-cursor"]],"legacy_extra":9007199254740993}')`, now); err != nil {
		t.Fatal(err)
	}
	row, found, err := store.GetContext(t.Context(), "old")
	if err != nil || !found || len(row.ClientHeaders) != 2 || row.ClientHeaders[0][1] != "[REDACTED]" || row.ClientHeaders[1][1] != "visible-cursor" {
		t.Fatalf("old detail not safe: found %v err %v", found, err)
	}
	var dst bytes.Buffer
	res, err := store.Export(t.Context(), &dst, QueryFilters{}, true, 1<<20)
	if err != nil || res.Count != 2 || strings.Contains(dst.String(), "synthetic-private-value") || !strings.Contains(dst.String(), "visible-cursor") || !strings.Contains(dst.String(), "9007199254740993") {
		t.Fatalf("export did not protect old and new header values and preserve unrelated fields: %+v %v", res, err)
	}
}

func TestHistoryProtectsLegacyProxyAndErrorDiagnostics(t *testing.T) {
	store := newTestHistory(t, 7, 100)
	now := float64(time.Now().Unix())
	rec := Record{RequestID: "new", StartedAt: now, Result: "success",
		Proxy:  "proxy.example.com:1080:fixture-user:fixture-secret",
		Signer: "https://user:fixture-secret@example.com", Error: "Authorization: fixture-secret",
		Attempts: []Attempt{{Proxy: "user:fixture-secret@[::1]:1080", Error: "Bearer fixture-secret"}},
		Events:   []Event{{Message: "password=fixture-secret"}},
	}
	store.Finish(rec)
	var saved string
	if err := store.db.QueryRow("SELECT payload FROM requests WHERE request_id='new'").Scan(&saved); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(saved, "fixture-secret") {
		t.Error("new persisted diagnostics expose credentials")
	}
	if rec.Attempts[0].Error != "Bearer fixture-secret" || rec.Events[0].Message != "password=fixture-secret" {
		t.Fatal("persisting diagnostics mutated the caller")
	}
	const legacy = `{"request_id":"old","Proxy":"http://user:fixture-secret@example.com","signer":"Bearer fixture-secret","error":"password=fixture-secret","attempts":[{"proxy":"http://user:fixture-secret@example.com","unknown":9007199254740993}],"events":[{"message":"Bearer fixture-secret","unknown":9007199254740993}],"legacy":9007199254740993}`
	if _, err := store.db.Exec("INSERT INTO requests VALUES ('old',?,'','','','success',200,?)", now, legacy); err != nil {
		t.Fatal(err)
	}
	row, found, err := store.GetContext(t.Context(), "old")
	if err != nil || !found || strings.Contains(row.Proxy+row.Signer+row.Error+row.Attempts[0].Proxy+row.Events[0].Message, "fixture-secret") {
		t.Fatalf("detail exposes legacy credentials: %#v (%v, %v)", row, found, err)
	}
	var buf bytes.Buffer
	result, err := store.Export(t.Context(), &buf, QueryFilters{}, true, 1<<20)
	if err != nil || result.Count != 2 || strings.Contains(buf.String(), "fixture-secret") || strings.Count(buf.String(), "9007199254740993") != 3 {
		t.Fatalf("export exposes credentials or changed legacy numbers: %s (%+v, %v)", buf.String(), result, err)
	}
}

func TestExportDropsShadowedPrivateDiagnosticFields(t *testing.T) {
	store := newTestHistory(t, 7, 100)
	now := float64(time.Now().Unix())
	const raw = `{"request_id":"old","proxy":"user:fixture-secret@[::1]:1080","proxy":"direct","attempts":[{"proxy":"Bearer fixture-secret"}],"attempts":[],"events":[{"message":"password=fixture-secret","message":"normal"}]}`
	if _, err := store.db.Exec("INSERT INTO requests VALUES ('old',?,'','','','success',200,?)", now, raw); err != nil {
		t.Fatal(err)
	}
	var dst bytes.Buffer
	result, err := store.Export(t.Context(), &dst, QueryFilters{}, true, 1<<20)
	if err != nil || result.Count != 1 || strings.Contains(dst.String(), "fixture-secret") || !strings.Contains(dst.String(), "direct") || !strings.Contains(dst.String(), "normal") {
		t.Fatalf("shadowed diagnostic field escaped redaction: %s (%+v, %v)", dst.String(), result, err)
	}
}
