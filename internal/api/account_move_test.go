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

const accountMovePath = "/api/accounts/move/checked"

func movePayload(row accounts.Meta, group string) string {
	data, _ := json.Marshal(map[string]string{"id": row.ID, "group": group, "expected_revision": row.GroupRevision()})
	return string(data)
}

func TestAccountMoveContractAndLegacyCompatibility(t *testing.T) {
	s, _ := newTestServer(t, snapshotAdmin)
	testSnapshotAccounts(t, s.Store, accounts.Meta{ID: "a", Group: "A", Notes: "private"}, accounts.Meta{ID: "b", Group: "A"})
	h := s.Handler()
	call := func(method, path, payload string, want int) *httptest.ResponseRecorder {
		t.Helper()
		w := snapshotRequest(h, method, path, snapshotAdmin, payload)
		checkSnapshotStatus(t, w, want)
		if w.Header().Get("Cache-Control") != "no-store" {
			t.Fatal("cacheable account response")
		}
		return w
	}
	var list []struct {
		ID       string
		Revision string `json:"group_revision"`
	}
	w := call("GET", "/api/accounts", "", 200)
	row, _ := s.Store.Get("a")
	revision := row.GroupRevision()
	if json.Unmarshal(w.Body.Bytes(), &list) != nil || len(list) != 2 || list[0].ID != row.ID ||
		list[0].Revision != revision || revision == list[1].Revision || !accounts.ValidProfileRevision(revision) {
		t.Fatalf("missing or mixed revisions: %+v", list)
	}
	body := movePayload(row, "西/南")
	for _, method := range []string{"GET", "PATCH", "PUT", "DELETE"} {
		if call(method, accountMovePath, body, 405).Header().Get("Allow") != "POST" {
			t.Fatalf("wrong Allow header for %s", method)
		}
	}
	for _, bad := range []string{
		"", "null", "{}", body + "[]", `{"id":"a","group":"B","expected_group":"A"}`,
		strings.Replace(body, revision, strings.Repeat("F", 32), 1), strings.Replace(body, revision, revision[:31], 1),
		strings.Replace(body, `"a"`, `"a/b"`, 1), strings.Replace(body, `"西/南"`, "null", 1),
		strings.Replace(body, `"西/南"`, "42", 1), strings.Replace(body, `"group":"西/南",`, "", 1),
	} {
		call("POST", accountMovePath, bad, 400)
	}
	call("POST", accountMovePath, strings.Replace(body, `"a"`, `"b"`, 1), 409)
	exact := body + strings.Repeat(" ", (1<<20)-len(body))
	call("POST", accountMovePath, exact+" ", 413)
	w = call("POST", "/accounts/move/checked", exact, 200)
	var receipt struct {
		OK                  bool
		ID, Group, Revision string
	}
	if json.Unmarshal(w.Body.Bytes(), &receipt) != nil || !receipt.OK || receipt.ID != row.ID ||
		receipt.Revision != revision || receipt.Group != "西/南" || strings.Contains(w.Body.String(), "private") {
		t.Fatalf("wrong receipt: %s", w.Body)
	}
	call("POST", accountMovePath, body, 409)
	const legacy = "/api/accounts/a/group"
	call("PUT", legacy, `{"group":"B","expected_group":"A"}`, 409)
	call("PUT", legacy, `{"group":"B","expected_group":"西/南"}`, 200)
	call("PUT", legacy, `{"group":"A"}`, 200)
	// Even a move back via the old route cannot revive the original revision.
	call("POST", accountMovePath, body, 409)
}

func TestAccountMoveRejectsIdenticalReplacementBeforeNoop(t *testing.T) {
	s, _ := newTestServer(t, snapshotAdmin)
	testSnapshotAccounts(t, s.Store, accounts.Meta{ID: "a", Group: "A", Name: "Twin", Notes: "keep"})
	row, _ := s.Store.Get("a")
	h := s.Handler()
	post := func(row accounts.Meta, group string, code int) {
		t.Helper()
		w := snapshotRequest(h, "POST", accountMovePath, snapshotAdmin, movePayload(row, group))
		checkSnapshotStatus(t, w, code)
		if code == 409 && (!strings.Contains(w.Body.String(), "account_group_conflict") || strings.Contains(w.Body.String(), "keep")) {
			t.Fatalf("wrong conflict: %s", w.Body)
		}
	}
	if err := s.Store.Delete("a"); err != nil {
		t.Fatal(err)
	}
	post(row, "B", 409)
	testSnapshotAccounts(t, s.Store, row) // same ID, timestamp, fields and even the original Meta
	replacement, _ := s.Store.Get("a")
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
		post(row, "B", 409)
		post(row, "A", 409)
		post(replacement, "A", 200)
		after, err := os.Stat(f.Name())
		if err != nil || !os.SameFile(before, after) {
			t.Fatalf("unexpected write: %s", name)
		}
	}
	post(replacement, "B", 200)
}

func TestAccountMoveGuardAndConcurrentFieldEdits(t *testing.T) {
	s, _ := newTestServer(t, "")
	testSnapshotAccounts(t, s.Store, accounts.Meta{ID: "a", Group: "A", Name: "first", Notes: "old"})
	before, _ := s.Store.Get("a")
	h := s.Handler()
	const alias = "/accounts/move/checked"
	paths := []string{accountMovePath, alias}
	for _, path := range paths {
		body := movePayload(before, "B")
		checkSnapshotStatus(t, snapshotRequest(h, "POST", path, "", body), 401)
		checkSnapshotStatus(t, snapshotRequest(h, "POST", path, "sk-test-key", body), 403)
	}
	t.Setenv("RENDER", "true")
	t.Setenv("AISTUDIO_UPDATE_STATELESS", "1")
	s.Settings.WebPassword = snapshotAdmin
	s.updateGuard.submitting = true
	for _, path := range paths {
		w := snapshotRequest(h, "POST", path, snapshotAdmin, movePayload(before, "B"))
		checkSnapshotStatus(t, w, 409)
		if strings.Contains(w.Body.String(), "account_group_conflict") || s.updateGuard.accountsEdited {
			t.Fatal("account guard bypassed")
		}
	}
	s.updateGuard.submitting = false
	const n = 16
	start := make(chan struct{})
	results := make(chan *httptest.ResponseRecorder, n)
	for i := range n {
		go func() {
			<-start
			results <- snapshotRequest(h, "POST", paths[i%2], snapshotAdmin, movePayload(before, fmt.Sprint(i)))
		}()
	}
	others := make(chan *httptest.ResponseRecorder, 2)
	for path, body := range map[string]string{
		"/api/accounts/a":       `{"name":"rename","expected_name":"first"}`,
		"/api/accounts/a/notes": `{"notes":"saved","expected_notes":"old"}`,
	} {
		go func() { <-start; others <- snapshotRequest(h, "PATCH", path, snapshotAdmin, body) }()
	}
	close(start)
	var winner string
	for range n {
		w := <-results
		if w.Code == 409 {
			continue
		}
		checkSnapshotStatus(t, w, 200)
		var r struct{ Group string }
		if winner != "" || json.Unmarshal(w.Body.Bytes(), &r) != nil || r.Group == "" {
			t.Fatalf("unexpected winner %q after %q", r.Group, winner)
		}
		winner = r.Group
	}
	for range 2 {
		checkSnapshotStatus(t, <-others, 200)
	}
	row, _ := s.Store.Get("a")
	if winner == "" || row.Group != winner || row.Notes != "saved" || row.Name != "rename" || row.GroupRevision() == before.GroupRevision() {
		t.Fatalf("lost update: winner=%q; %+v", winner, row)
	}
	reloaded, err := accounts.NewStore(s.Store.Dir())
	if err != nil {
		t.Fatal(err)
	}
	got, _ := reloaded.Get("a")
	if got.Group != winner || got.Notes != row.Notes || got.Name != row.Name || got.GroupRevision() == row.GroupRevision() {
		t.Fatal("wrong fields or reused revision after restart")
	}
}

func TestAccountMoveRegistryRollbackAndRetry(t *testing.T) {
	s, _ := newTestServer(t, snapshotAdmin)
	testSnapshotAccounts(t, s.Store, accounts.Meta{ID: "a", Group: "A"})
	row, _ := s.Store.Get("a")
	h := s.Handler()
	post := func(want int) {
		checkSnapshotStatus(t, snapshotRequest(h, "POST", accountMovePath, snapshotAdmin, movePayload(row, "B")), want)
	}
	registry := filepath.Join(s.Store.Dir(), "registry.json")
	meta := filepath.Join(s.Store.Dir(), "a", "meta.json")
	data, err := os.ReadFile(meta)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(registry, registry+".old"); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(registry, 0700); err != nil {
		t.Fatal(err)
	}
	post(500)
	after, err := os.ReadFile(meta)
	got, _ := s.Store.Get("a")
	if err != nil || !bytes.Equal(data, after) || got.Group != row.Group || got.GroupRevision() != row.GroupRevision() || got.DeleteRevision() != row.DeleteRevision() {
		t.Fatal("failed move not rolled back")
	}
	if err := os.Remove(registry); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(registry+".old", registry); err != nil {
		t.Fatal(err)
	}
	post(200)
}
