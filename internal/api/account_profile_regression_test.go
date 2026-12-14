package api

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"aistudioapi/internal/accounts"
)

type accountProfileResponse struct {
	ID            string  `json:"id"`
	Name          string  `json:"name"`
	Notes         string  `json:"notes"`
	ProxyURL      *string `json:"proxy_url"`
	ProxyRevision string  `json:"proxy_revision"`
}

func profileRequest(h http.Handler, method, path, token, body string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, path, strings.NewReader(body))
	r.Header.Set("Authorization", "Bearer "+token)
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}

func requireProfileStatus(t *testing.T, r *httptest.ResponseRecorder, want int) {
	t.Helper()
	if r.Code != want {
		t.Fatalf("got %d %s, want %d", r.Code, r.Body, want)
	}
}

func readAccountProfiles(t *testing.T, h http.Handler, token string) map[string]accountProfileResponse {
	t.Helper()
	r := profileRequest(h, http.MethodGet, "/api/accounts", token, "")
	requireProfileStatus(t, r, 200)
	var rows []accountProfileResponse
	if err := json.Unmarshal(r.Body.Bytes(), &rows); err != nil {
		t.Fatal(err)
	}
	byID := make(map[string]accountProfileResponse, len(rows))
	for _, row := range rows {
		byID[row.ID] = row
	}
	return byID
}

func TestAccountConditionalProfileValidatesAndKeepsLegacyPUT(t *testing.T) {
	srv, _ := newTestServer(t, "fixture-pass")
	if err := srv.Store.Create(accounts.Meta{ID: "row", Name: " Orig ", Group: "keep"}, nil); err != nil {
		t.Fatal(err)
	}
	h := srv.Handler()
	const path = "/api/accounts/row"
	write := func(method, suffix, body string, want int) *httptest.ResponseRecorder {
		t.Helper()
		r := profileRequest(h, method, path+suffix, "fixture-pass", body)
		requireProfileStatus(t, r, want)
		return r
	}
	for _, bad := range []struct{ suffix, body string }{
		{"", `{"name":"next"}`},
		{"", `{"name":"next","expected_name":null}`},
		{"", `{"name":"   ","expected_name":" Orig "}`},
		{"/notes", `{"notes":"note"}`},
		{"/notes", `{"notes":"note","expected_notes":null}`},
		{"/notes", `{"notes":null,"expected_notes":""}`},
		{"/proxy", `{"expected_proxy_revision":""}`},
		{"/proxy", `{"proxy_url":"http://good.invalid:8080"}`},
		{"/proxy", `{"proxy_url":null,"expected_proxy_revision":null}`},
		{"/proxy", `{"proxy_url":false,"expected_proxy_revision":""}`},
		{"/proxy", `{"proxy_url":"invalid","expected_proxy_revision":""}`},
	} {
		write(http.MethodPatch, bad.suffix, bad.body, 400)
	}
	write(http.MethodPatch, "", `{"name":"next","expected_name":"Orig"}`, 409)
	write(http.MethodPatch, "", `{"name":" next ","expected_name":" Orig "}`, 200)
	write(http.MethodPatch, "/notes", `{"notes":"\r\n新备注\n","expected_notes":""}`, 200)
	write(http.MethodPatch, "/notes", `{"notes":"","expected_notes":"\n新备注\n"}`, 409)
	write(http.MethodPatch, "/notes", `{"notes":"","expected_notes":"\r\n新备注\n"}`, 200)

	// Keep the registry open to pin its inode so a replacement cannot masquerade
	// as the original file, even if both files have byte-identical data.
	reg := filepath.Join(srv.Store.Dir(), "registry.json")
	snapshot, err := os.Open(reg)
	if err != nil {
		t.Fatal(err)
	}
	defer snapshot.Close()
	before, err := snapshot.Stat()
	if err != nil {
		t.Fatal(err)
	}
	write(http.MethodPatch, "", `{"name":"next","expected_name":"next"}`, 200)
	write(http.MethodPatch, "/notes", `{"notes":"","expected_notes":""}`, 200)
	write(http.MethodPatch, "/proxy", `{"proxy_url":null,"expected_proxy_revision":""}`, 200)
	conflict := write(http.MethodPatch, "", `{"name":"changed","expected_name":" Orig "}`, 409)
	if strings.Contains(conflict.Body.String(), "Orig") || strings.Contains(conflict.Body.String(), "next") || !strings.Contains(conflict.Body.String(), `"code":"account_edit_conflict"`) {
		t.Fatalf("unexpected conflict response: %s", conflict.Body)
	}
	after, err := os.Stat(reg)
	if err != nil || !os.SameFile(before, after) {
		t.Fatalf("no-ops or conflict replaced registry: %v", err)
	}

	write(http.MethodPut, "", `{"name":"legacy"}`, 200)
	write(http.MethodPut, "/notes", `{"notes":"legacy note"}`, 200)
	write(http.MethodPut, "/proxy", `{"proxy_url":"http://legacy.invalid:3128"}`, 200)
	write(http.MethodPatch, "/proxy", `{"proxy_url":null,"expected_proxy_revision":""}`, 409)
	write(http.MethodPut, "/proxy", `{}`, 200) // Keep legacy clearing semantics.
	restored, err := accounts.NewStore(srv.Store.Dir())
	if err != nil {
		t.Fatal(err)
	}
	got, ok := restored.Get("row")
	if !ok || got.Name != "legacy" || got.Notes != "legacy note" || got.Group != "keep" || got.ProxyURL != nil {
		t.Fatalf("unexpected restored metadata: %+v", got)
	}
}

func TestAccountConditionalProxyChecksRawValueBehindMask(t *testing.T) {
	srv, _ := newTestServer(t, "")
	first := "http://fixture:secret-A@proxy.invalid:8080"
	second := "http://fixture:secret-B@proxy.invalid:8080"
	for _, id := range []string{"row", "peer"} {
		if err := srv.Store.Create(accounts.Meta{ID: id, Name: id, ProxyURL: &first}, nil); err != nil {
			t.Fatal(err)
		}
	}
	h := srv.Handler()
	const path = "/api/accounts/row/proxy"
	const key = "sk-test-key"
	before := readAccountProfiles(t, h, key)
	a, b := before["row"], before["peer"]
	if a.ProxyURL == nil || strings.Contains(*a.ProxyURL, "secret-A") || a.ProxyRevision == "" || b.ProxyRevision == "" || a.ProxyRevision == b.ProxyRevision {
		t.Fatalf("expected distinct nonempty opaque revisions and masked display: %+v, %+v", a, b)
	}
	requireProfileStatus(t, profileRequest(h, http.MethodPatch, path, key, `{"proxy_url":null,"expected_proxy_revision":"`+a.ProxyRevision+`"}`), 403)
	srv.Settings.WebPassword = "fixture-pass"
	put := profileRequest(h, http.MethodPut, path, "fixture-pass", `{"proxy_url":"`+second+`"}`)
	requireProfileStatus(t, put, 200)
	var written accountProfileResponse
	if err := json.Unmarshal(put.Body.Bytes(), &written); err != nil {
		t.Fatal(err)
	}
	if written.ProxyRevision == "" || written.ProxyRevision == a.ProxyRevision {
		t.Fatalf("raw proxy replacement did not change revision: %+v", written)
	}
	for _, stale := range []string{"", a.ProxyRevision, b.ProxyRevision, *a.ProxyURL} {
		bad := profileRequest(h, http.MethodPatch, path, "fixture-pass", `{"proxy_url":null,"expected_proxy_revision":"`+stale+`"}`)
		requireProfileStatus(t, bad, 409)
		if bytes.Contains(bad.Body.Bytes(), []byte("secret-")) {
			t.Fatalf("conflict leaked proxy: %s", bad.Body)
		}
	}
	row, _ := srv.Store.Get("row")
	if row.ProxyURL == nil || *row.ProxyURL != second {
		t.Fatalf("conflict mutated proxy: %+v", row)
	}
	if mask := accountResponse(row, false).ProxyURL; mask == nil || *mask != *a.ProxyURL {
		t.Fatalf("fixture proxies must have the same masked display, got %v and %v", *a.ProxyURL, mask)
	}
	good := profileRequest(h, http.MethodPatch, path, "fixture-pass", `{"proxy_url":null,"expected_proxy_revision":"`+written.ProxyRevision+`"}`)
	requireProfileStatus(t, good, 200)
	after := readAccountProfiles(t, h, "fixture-pass")
	if after["row"].ProxyURL != nil || after["row"].ProxyRevision != "" || after["peer"].ProxyRevision != b.ProxyRevision {
		t.Fatalf("unexpected proxy clear or changed peer: %+v", after)
	}
}

func TestAccountConditionalProfileConcurrentSameAndDifferentFields(t *testing.T) {
	srv, _ := newTestServer(t, "fixture-pass")
	if err := srv.Store.Create(accounts.Meta{ID: "row", Name: "start", Notes: "start", Group: "keep"}, nil); err != nil {
		t.Fatal(err)
	}
	h := srv.Handler()
	const base = "/api/accounts/row"
	start := make(chan struct{})
	type result struct {
		field, value string
		status       int
	}
	results := make(chan result, 9)
	for _, field := range []string{"name", "notes", "proxy_url"} {
		for _, val := range []string{"A", "B", "C"} {
			go func() {
				path, value, condition, expected := base, val, "expected_"+field, "start"
				switch field {
				case "notes":
					path += "/notes"
				case "proxy_url":
					path += "/proxy"
					value, condition, expected = "http://proxy"+val+".invalid:8080", "expected_proxy_revision", ""
				}
				<-start
				r := profileRequest(h, http.MethodPatch, path, "fixture-pass", `{"`+field+`":"`+value+`","`+condition+`":"`+expected+`"}`)
				results <- result{field, value, r.Code}
			}()
		}
	}
	close(start)
	wins := make(map[string]string)
	for range cap(results) {
		r := <-results
		switch r.status {
		case 200:
			if _, duplicate := wins[r.field]; duplicate {
				t.Errorf("more than one %s winner: %+v", r.field, r)
			}
			wins[r.field] = r.value
		case 409:
		default:
			t.Errorf("unexpected conditional result: %+v", r)
		}
	}
	if len(wins) != 3 {
		t.Fatalf("wanted one winner per field: %v", wins)
	}
	restored, err := accounts.NewStore(srv.Store.Dir())
	if err != nil {
		t.Fatal(err)
	}
	row, ok := restored.Get("row")
	if !ok || row.Name != wins["name"] || row.Notes != wins["notes"] || row.ProxyURL == nil || *row.ProxyURL != wins["proxy_url"] || row.Group != "keep" {
		t.Fatalf("persisted row differs from winners %v: %+v", wins, row)
	}
}

// The previous and replacement texts individually fit the management limit,
// but sending both in one request would prevent editing the field.
func TestAccountLargeTextEditRemainsBounded(t *testing.T) {
	srv, _ := newTestServer(t, "fixture-pass")
	before, after := strings.Repeat("a", 512<<10), strings.Repeat("b", 512<<10)
	if err := srv.Store.Create(accounts.Meta{ID: "row", Name: before, Notes: before}, nil); err != nil {
		t.Fatal(err)
	}
	h := srv.Handler()
	const base = "/api/accounts/row"
	r := profileRequest(h, http.MethodGet, "/api/accounts", "fixture-pass", "")
	requireProfileStatus(t, r, 200)
	var rows []map[string]any
	if err := json.Unmarshal(r.Body.Bytes(), &rows); err != nil || len(rows) != 1 {
		t.Fatal("missing account")
	}
	for _, field := range []string{"name", "notes"} {
		path := base
		if field == "notes" {
			path += "/notes"
		}
		revision, _ := rows[0][field+"_revision"].(string)
		if revision == "" {
			t.Fatalf("missing %s revision", field)
		}
		write := func(payload map[string]any, status int) {
			t.Helper()
			b, err := json.Marshal(payload)
			if err != nil {
				t.Fatal(err)
			}
			rec := profileRequest(h, http.MethodPatch, path, "fixture-pass", string(b))
			requireProfileStatus(t, rec, status)
		}
		key := "expected_" + field + "_revision"
		write(map[string]any{field: "bad", key: ""}, 400)
		write(map[string]any{field: "bad", key: revision, "expected_" + field: before}, 400)
		write(map[string]any{field: after, key: revision}, 200)
		write(map[string]any{field: "stale", key: revision}, 409)
		write(map[string]any{field: before, "expected_" + field: after}, 413)
	}
	row, _ := srv.Store.Get("row")
	if row.Name != after || row.Notes != after {
		t.Fatal("unexpected value after conflict or rejected write")
	}
}
