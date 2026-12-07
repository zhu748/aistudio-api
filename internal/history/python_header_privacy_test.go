package history

import (
	"bytes"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestOldAndNewDiagnosticsHidePrivateHeaderFields(t *testing.T) {
	store := New(filepath.Join(t.TempDir(), "history.sqlite3"), true, 7, 100)
	defer store.Close()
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
