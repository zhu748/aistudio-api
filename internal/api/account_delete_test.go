package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"aistudioapi/internal/accounts"
)

const accountDeletePath = "/api/accounts/delete/checked"

func accountDeleteBody(id, revision string) string {
	payload, _ := json.Marshal(map[string]string{"id": id, "expected_revision": revision})
	return string(payload)
}

func TestAccountDeleteHTTPRevisionAndReplay(t *testing.T) {
	srv, _ := newTestServer(t, snapshotAdmin)
	for _, id := range []string{"a", "b"} {
		if err := srv.Store.Create(accounts.Meta{ID: id, Name: "Twin", Enabled: true}, map[string]string{"SID": "fixture-" + id}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := srv.activateAccount("a"); err != nil {
		t.Fatal(err)
	}
	h := srv.Handler()
	call := func(method, path, body string, code int) *httptest.ResponseRecorder {
		t.Helper()
		w := snapshotRequest(h, method, path, snapshotAdmin, body)
		checkSnapshotStatus(t, w, code)
		if w.Header().Get("Cache-Control") != "no-store" {
			t.Fatal("cacheable account response")
		}
		return w
	}
	var rows []struct {
		ID       string
		Revision string `json:"delete_revision"`
	}
	list := call("GET", "/api/accounts", "", 200)
	if err := json.Unmarshal(list.Body.Bytes(), &rows); err != nil || len(rows) != 2 || rows[0].ID != "a" || !regexp.MustCompile("^[0-9a-f]{32}$").MatchString(rows[0].Revision) || rows[0].Revision == rows[1].Revision {
		t.Fatalf("invalid deletion versions: %+v", rows)
	}
	old := accountDeleteBody("a", rows[0].Revision)
	for _, method := range []string{"GET", "DELETE", "PUT", "PATCH"} {
		if w := call(method, accountDeletePath, old, 405); w.Header().Get("Allow") != "POST" {
			t.Fatalf("incorrect Allow for %s", method)
		}
	}
	for _, bad := range []string{"", "null", "{}", `{"id":"a"}`, `{"id":"a","expected_revision":null}`, `{"id":"a","expected_revision":2}`, accountDeleteBody("", rows[0].Revision), accountDeleteBody("a", ""), accountDeleteBody("a", strings.Repeat("F", 32)), accountDeleteBody("a", rows[0].Revision[:31]), old + "{}"} {
		call("POST", accountDeletePath, bad, 400)
	}
	call("POST", accountDeletePath, accountDeleteBody("a", rows[1].Revision), 409)
	updated := call("PUT", "/api/accounts/a/notes", `{"notes":"Reassigned"}`, 200)
	var reply struct {
		Revision string `json:"delete_revision"`
	}
	if err := json.Unmarshal(updated.Body.Bytes(), &reply); err != nil || reply.Revision == "" || reply.Revision == rows[0].Revision {
		t.Fatal("edit did not return new revision")
	}
	stale := call("POST", accountDeletePath, old, 409)
	if !strings.Contains(stale.Body.String(), `"code":"account_delete_conflict"`) || strings.Contains(stale.Body.String(), "Reassigned") || srv.Store.ActiveID() != "a" || srv.Client.Session.AuthFilePath() != srv.Store.AuthPath("a") {
		t.Fatal("stale confirmation changed session or returned wrong conflict")
	}
	valid := accountDeleteBody("a", reply.Revision)
	exact := valid + strings.Repeat(" ", (1<<20)-len(valid))
	call("POST", accountDeletePath, exact+" ", 413)
	receipt := func(w *httptest.ResponseRecorder, deleted bool) {
		t.Helper()
		var r struct {
			OK           bool
			ID, Revision string
			Deleted      *bool
		}
		if err := json.Unmarshal(w.Body.Bytes(), &r); err != nil || !r.OK || r.ID != "a" || r.Revision != reply.Revision || r.Deleted == nil || *r.Deleted != deleted {
			t.Fatalf("wrong receipt: %s", w.Body)
		}
	}
	receipt(call("POST", "/accounts/delete/checked", exact, 200), true)
	if srv.Store.ActiveID() != "b" || srv.Client.Session.AuthFilePath() != srv.Store.AuthPath("b") {
		t.Fatal("successful removal did not switch active session")
	}
	f, err := os.Open(filepath.Join(srv.Store.Dir(), "registry.json"))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	before, err := f.Stat()
	if err != nil {
		t.Fatal(err)
	}
	receipt(call("POST", accountDeletePath, valid, 200), false)
	after, err := os.Stat(f.Name())
	if err != nil || !os.SameFile(before, after) {
		t.Fatal("replay rewrote registry")
	}
	call("DELETE", "/api/accounts/a", "", 404)
	legacy := call("DELETE", "/api/accounts/b", "", 200)
	if strings.TrimSpace(legacy.Body.String()) != `{"ok":true}` || len(srv.Store.List()) != 0 {
		t.Fatal("legacy delete changed")
	}
}

func TestAccountDeleteHTTPGuardAndConcurrentConfirmations(t *testing.T) {
	srv, _ := newTestServer(t, "")
	testSnapshotAccounts(t, srv.Store, accounts.Meta{ID: "target"}, accounts.Meta{ID: "peer"})
	row, _ := srv.Store.Get("target")
	body := accountDeleteBody("target", row.DeleteRevision())
	h := srv.Handler()
	paths := []string{accountDeletePath, "/accounts/delete/checked"}
	for _, path := range paths {
		checkSnapshotStatus(t, snapshotRequest(h, "POST", path, "", body), 401)
		checkSnapshotStatus(t, snapshotRequest(h, "POST", path, "sk-test-key", body), 403)
	}
	t.Setenv("RENDER", "true")
	t.Setenv("AISTUDIO_UPDATE_STATELESS", "1")
	srv.Settings.WebPassword = snapshotAdmin
	srv.updateGuard.submitting = true
	for _, path := range paths {
		checkSnapshotStatus(t, snapshotRequest(h, "POST", path, snapshotAdmin, body), 409)
	}
	if len(srv.Store.List()) != 2 || srv.updateGuard.accountsEdited {
		t.Fatal("denied request changed state")
	}
	srv.updateGuard.submitting = false
	const n = 16
	results := make(chan *httptest.ResponseRecorder, n)
	start := make(chan struct{})
	for i := range n {
		go func() {
			<-start
			results <- snapshotRequest(h, http.MethodPost, paths[i%2], snapshotAdmin, body)
		}()
	}
	close(start)
	deleted := 0
	for range n {
		w := <-results
		checkSnapshotStatus(t, w, 200)
		var result struct {
			Deleted      *bool
			ID, Revision string
			OK           bool
		}
		if err := json.Unmarshal(w.Body.Bytes(), &result); err != nil || result.Deleted == nil || result.ID != "target" || result.Revision != row.DeleteRevision() || !result.OK {
			t.Fatalf("invalid receipt: %s", w.Body)
		}
		if *result.Deleted {
			deleted++
		}
	}
	restored, err := accounts.NewStore(srv.Store.Dir())
	if err != nil || deleted != 1 || len(restored.List()) != 1 || restored.List()[0].ID != "peer" {
		t.Fatalf("delete count = %d, reopen: %v", deleted, err)
	}
}

func TestAccountDeleteGroupHTTPDoesNotAcceptEditedMember(t *testing.T) {
	srv, _ := newTestServer(t, snapshotAdmin)
	cid := "shared"
	testSnapshotAccounts(t, srv.Store, accounts.Meta{ID: "a", CookieID: &cid}, accounts.Meta{ID: "b", CookieID: &cid}, accounts.Meta{ID: "c"})
	h := srv.Handler()
	const path = "/api/accounts/group/shared/members"
	preview := func() string {
		w := snapshotRequest(h, http.MethodGet, path, snapshotAdmin, "")
		checkSnapshotStatus(t, w, 200)
		var p struct {
			Revision        string
			ProfilesChecked bool `json:"profiles_checked"`
			Members         []accounts.CookieGroupMember
		}
		if err := json.Unmarshal(w.Body.Bytes(), &p); err != nil || !p.ProfilesChecked || len(p.Revision) != 64 || len(p.Members) != 2 {
			t.Fatalf("invalid group preview: %s", w.Body)
		}
		return p.Revision
	}
	remove := func(rev string) *httptest.ResponseRecorder {
		return snapshotRequest(h, http.MethodDelete, path+"?expected_revision="+rev, snapshotAdmin, "")
	}
	old := preview()
	if _, err := srv.Store.Edit("a", func(m *accounts.Meta) { m.Notes = "new owner" }); err != nil {
		t.Fatal(err)
	}
	checkSnapshotStatus(t, remove(old), 409)
	if len(srv.Store.List()) != 3 {
		t.Fatal("stale group removed members")
	}
	fresh := preview()
	if _, err := srv.Store.Edit("c", func(m *accounts.Meta) { m.Notes = "unrelated" }); err != nil {
		t.Fatal(err)
	}
	w := remove(fresh)
	checkSnapshotStatus(t, w, 200)
	var r struct {
		Revision string
		Deleted  int
	}
	if err := json.Unmarshal(w.Body.Bytes(), &r); err != nil || r.Revision != fresh || r.Deleted != 2 || len(srv.Store.List()) != 1 || srv.Store.List()[0].ID != "c" {
		t.Fatalf("wrong group receipt or resulting pool: %s", w.Body)
	}
}
