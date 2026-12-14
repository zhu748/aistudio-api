package api

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"aistudioapi/internal/accounts"
)

const profilePath = "/api/accounts/profile/checked"

func checkedProfileBody(row accounts.Meta, field string, value any) string {
	body, _ := json.Marshal(map[string]any{
		"id": row.ID, "field": field, "value": value, "expected_revision": row.EditRevision(field),
	})
	return string(body)
}

func TestAccountProfileCheckedContractAndReceipt(t *testing.T) {
	s, _ := newTestServer(t, snapshotAdmin)
	testSnapshotAccounts(t, s.Store, accounts.Meta{ID: "a", Name: "old", Notes: "private", ProxyURL: new("http://x:old-secret@proxy.invalid:8080")}, accounts.Meta{ID: "b"})
	h := s.Handler()
	call := func(method, path, body string, want int) *httptest.ResponseRecorder {
		t.Helper()
		w := snapshotRequest(h, method, path, snapshotAdmin, body)
		checkSnapshotStatus(t, w, want)
		if w.Header().Get("Cache-Control") != "no-store" {
			t.Fatal("cacheable edit")
		}
		return w
	}
	list := func() []map[string]any {
		var rows []map[string]any
		if err := json.Unmarshal(call("GET", "/api/accounts", "", 200).Body.Bytes(), &rows); err != nil || len(rows) != 2 {
			t.Fatal("missing account list")
		}
		return rows
	}
	rows := list()
	a, _ := s.Store.Get("a")
	if rows[0]["edit_instance"] != a.EditInstance() || rows[0]["edit_instance"] == rows[1]["edit_instance"] ||
		rows[0]["notes_edit"] != nil || rows[0]["proxy_revision"] == nil {
		t.Fatalf("wrong initial conditions: %v", rows)
	}
	body := checkedProfileBody(a, "name", " next ")
	for _, method := range []string{"GET", "PATCH", "PUT", "DELETE"} {
		if call(method, profilePath, body, 405).Header().Get("Allow") != "POST" {
			t.Fatal("wrong method advertised")
		}
	}
	for _, bad := range []string{
		"", "{}", "null", body + "[]", body + "\xff", strings.Replace(body, a.EditInstance(), "", 1),
		strings.Replace(body, a.EditInstance(), strings.Repeat("A", 32), 1),
		strings.Replace(body, `"a"`, `"a/b"`, 1), strings.Replace(body, `"name"`, `"group"`, 1),
		checkedProfileBody(a, "name", "  "), checkedProfileBody(a, "name", nil),
		checkedProfileBody(a, "notes", nil), checkedProfileBody(a, "notes", 42),
		checkedProfileBody(a, "proxy_url", "bad"), checkedProfileBody(a, "proxy_url", false),
		strings.Replace(checkedProfileBody(a, "proxy_url", nil), `,"value":null`, "", 1),
	} {
		call("POST", profilePath, bad, 400)
	}
	call("POST", profilePath, strings.Replace(body, `"a"`, `"b"`, 1), 409)
	exact := body + strings.Repeat(" ", (1<<20)-len(body))
	call("POST", profilePath, exact+" ", 413)
	receipt := func(path, body, field, before string, want any) {
		t.Helper()
		w := call("POST", path, body, 200)
		row, _ := s.Store.Get("a")
		var r map[string]any
		if json.Unmarshal(w.Body.Bytes(), &r) != nil || len(r) != 7 || r["ok"] != true || r["id"] != "a" || r["field"] != field ||
			r["value"] != want || r["revision"] != before || r["edit_instance"] != a.EditInstance() ||
			r["edit_revision"] != row.EditRevision(field) || strings.Contains(w.Body.String(), "secret") || strings.Contains(w.Body.String(), "private") {
			t.Fatalf("wrong single-field receipt: %s", w.Body)
		}
	}
	receipt("/accounts/profile/checked", exact, "name", a.EditInstance(), "next")
	receipt(profilePath, checkedProfileBody(a, "notes", "\r\n  备注\n"), "notes", a.EditInstance(), "\r\n  备注\n")
	previous := a
	for _, value := range []string{"http://x:new-secret@proxy.invalid:8080", "turn:proxy.invalid:3478?username=secret&password=other"} {
		receipt(profilePath, checkedProfileBody(previous, "proxy_url", value), "proxy_url", previous.EditRevision("proxy_url"), "***")
		previous, _ = s.Store.Get("a")
		if previous.ProxyURL == nil || *previous.ProxyURL != value {
			t.Fatal("mask replaced the real submitted proxy")
		}
	}
	receipt(profilePath, checkedProfileBody(previous, "proxy_url", nil), "proxy_url", previous.EditRevision("proxy_url"), nil)
	saved, _ := s.Store.Get("a")
	row := list()[0]
	if saved.ProxyURL != nil || row["notes_edit"] != saved.EditRevision("notes") || row["name_edit"] != saved.EditRevision("name") ||
		row["proxy_edit"] != saved.EditRevision("proxy_url") || row["proxy_revision"] != nil {
		t.Fatal("wrong sparse versions after clear")
	}
	for _, name := range []string{"registry.json", "a/meta.json", "a/auth.json"} {
		b, err := os.ReadFile(filepath.Join(s.Store.Dir(), name))
		if err != nil || bytes.Contains(b, []byte(a.EditInstance())) || bytes.Contains(b, []byte(saved.EditRevision("notes"))) {
			t.Fatalf("process-local revision in %s or read failed: %v", name, err)
		}
	}
}

func TestAccountProfileCheckedRejectsRecreationAndLegacyChangeBack(t *testing.T) {
	s, _ := newTestServer(t, snapshotAdmin)
	testSnapshotAccounts(t, s.Store, accounts.Meta{ID: "a", Name: "A", Notes: "before"})
	h := s.Handler()
	old, _ := s.Store.Get("a")
	post := func(row accounts.Meta, field string, value any, want int) {
		t.Helper()
		w := snapshotRequest(h, "POST", profilePath, snapshotAdmin, checkedProfileBody(row, field, value))
		checkSnapshotStatus(t, w, want)
		if want == 409 && (!strings.Contains(w.Body.String(), "account_edit_conflict") || strings.Contains(w.Body.String(), "before")) {
			t.Fatalf("unexpected conflict: %s", w.Body)
		}
	}
	if err := s.Store.Delete("a"); err != nil {
		t.Fatal(err)
	}
	post(old, "notes", "pending", 409)
	testSnapshotAccounts(t, s.Store, old)
	replacement, _ := s.Store.Get("a")
	post(old, "notes", "pending", 409)
	post(old, "name", "pending", 409)
	post(old, "proxy_url", "http://test.invalid:8080", 409)
	for _, edit := range []struct{ method, path, body string }{
		{"PATCH", "", `{"name":"B","expected_name":"A"}`},
		{"PUT", "", `{"name":"A"}`},
		{"PATCH", "/notes", `{"notes":"","expected_notes":"before"}`},
		{"PUT", "/notes", `{"notes":"before"}`},
		{"PUT", "/proxy", `{"proxy_url":"http://fixture.invalid:9012"}`},
		{"PUT", "/proxy", `{"proxy_url":null}`},
	} {
		checkSnapshotStatus(t, snapshotRequest(h, edit.method, "/api/accounts/a"+edit.path, snapshotAdmin, edit.body), 200)
	}
	current, _ := s.Store.Get("a")
	if old.EditInstance() == current.EditInstance() || replacement.EditInstance() != current.EditInstance() {
		t.Fatal("wrong instance transition")
	}
	for _, name := range []string{"registry.json", "a/meta.json", "a/auth.json"} {
		f, err := os.Open(filepath.Join(s.Store.Dir(), name))
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close()
		before, err := f.Stat()
		if err != nil {
			t.Fatal(err)
		}
		for field, value := range map[string]any{"name": "A", "notes": "before", "proxy_url": nil} {
			post(old, field, value, 409)
			post(replacement, field, value, 409)
			post(current, field, value, 200)
		}
		after, err := os.Stat(f.Name())
		if err != nil || !os.SameFile(before, after) {
			t.Fatalf("conflict or no-op replaced %s", name)
		}
	}
	reloaded, err := accounts.NewStore(s.Store.Dir())
	if err != nil {
		t.Fatal(err)
	}
	s.Store = reloaded
	post(current, "notes", "pending", 409)
}

func TestAccountProfileCheckedGuardAndConcurrentSiblings(t *testing.T) {
	s, _ := newTestServer(t, "")
	testSnapshotAccounts(t, s.Store, accounts.Meta{ID: "a", Name: "old", Group: "A"})
	before, _ := s.Store.Get("a")
	h := s.Handler()
	paths := []string{profilePath, "/accounts/profile/checked"}
	one := checkedProfileBody(before, "notes", "new")
	for _, path := range paths {
		checkSnapshotStatus(t, snapshotRequest(h, "POST", path, "", one), 401)
		checkSnapshotStatus(t, snapshotRequest(h, "POST", path, "sk-test-key", one), 403)
	}
	t.Setenv("RENDER", "true")
	t.Setenv("AISTUDIO_UPDATE_STATELESS", "1")
	s.Settings.WebPassword = snapshotAdmin
	s.updateGuard.submitting = true
	for _, path := range paths {
		w := snapshotRequest(h, "POST", path, snapshotAdmin, one)
		checkSnapshotStatus(t, w, 409)
		if strings.Contains(w.Body.String(), "account_edit_conflict") || s.updateGuard.accountsEdited {
			t.Fatal("update guard bypassed")
		}
	}
	s.updateGuard.submitting = false
	const n = 4
	start := make(chan struct{})
	type result struct {
		field, value string
		code         int
	}
	results := make(chan result, 3*n)
	for i := range n {
		for _, field := range []string{"name", "notes", "proxy_url"} {
			go func() {
				value := fmt.Sprintf("http://test-%d.invalid:8080", i)
				<-start
				w := snapshotRequest(h, "POST", paths[i%2], snapshotAdmin, checkedProfileBody(before, field, value))
				results <- result{field, value, w.Code}
			}()
		}
	}
	close(start)
	checkSnapshotStatus(t, snapshotRequest(h, "POST", accountMovePath, snapshotAdmin, movePayload(before, "B")), 200)
	winners := map[string]string{}
	for range cap(results) {
		r := <-results
		if r.code == 409 {
			continue
		}
		if r.code != 200 || winners[r.field] != "" {
			t.Fatalf("unexpected result: %+v", r)
		}
		winners[r.field] = r.value
	}
	reloaded, err := accounts.NewStore(s.Store.Dir())
	if err != nil {
		t.Fatal(err)
	}
	got, _ := reloaded.Get("a")
	if len(winners) != 3 || got.Group != "B" || got.Name != winners["name"] || got.Notes != winners["notes"] || got.ProxyURL == nil || *got.ProxyURL != winners["proxy_url"] {
		t.Fatalf("persisted fields differ from winners: %v", winners)
	}
}

func TestAccountProfileCheckedLargeRollbackAndRetry(t *testing.T) {
	s, _ := newTestServer(t, snapshotAdmin)
	before, after := strings.Repeat("a", 512<<10), strings.Repeat("b", 512<<10)
	testSnapshotAccounts(t, s.Store, accounts.Meta{ID: "a", Name: "old", Notes: before})
	row, _ := s.Store.Get("a")
	h := s.Handler()
	post := func(field, value string, want int) *httptest.ResponseRecorder {
		t.Helper()
		w := snapshotRequest(h, "POST", profilePath, snapshotAdmin, checkedProfileBody(row, field, value))
		checkSnapshotStatus(t, w, want)
		return w
	}
	if post("name", "next", 200).Body.Len() > 512 {
		t.Fatal("rename echoed unrelated large note")
	}
	dir := s.Store.Dir()
	registry := filepath.Join(dir, "registry.json")
	meta := filepath.Join(dir, "a", "meta.json")
	original, err := os.ReadFile(meta)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(registry, registry+".old"); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(registry, 0700); err != nil {
		t.Fatal(err)
	}
	post("notes", after, 500)
	data, err := os.ReadFile(meta)
	got, _ := s.Store.Get("a")
	if err != nil || !bytes.Equal(data, original) || got.Notes != before || got.EditRevision("notes") != row.EditRevision("notes") {
		t.Fatal("failed edit not rolled back")
	}
	if err := os.Remove(registry); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(registry+".old", registry); err != nil {
		t.Fatal(err)
	}
	post("notes", after, 200)
	post("notes", before, 409)
	got, _ = s.Store.Get("a")
	if got.Notes != after || got.Name != "next" {
		t.Fatal("wrong fields after retry")
	}
}
