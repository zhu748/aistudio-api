package api

import (
	"bytes"
	"encoding/json"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"aistudioapi/internal/accounts"
)

const checkedTogglePath = "/api/accounts/toggle/checked"

func checkedToggleBody(row accounts.Meta, enabled bool) string {
	payload, _ := json.Marshal(map[string]any{
		"id": row.ID, "enabled": enabled, "expected_revision": row.DeleteRevision(),
		"expected_enabled": row.Enabled, "expected_verification_required": row.VerificationRequired,
	})
	return string(payload)
}

func TestAccountToggleCheckedContractAndActiveSwitch(t *testing.T) {
	srv, _ := newTestServer(t, snapshotAdmin)
	for _, id := range []string{"a", "b"} {
		if err := srv.Store.Create(accounts.Meta{ID: id, Enabled: true, Notes: "private"}, map[string]string{"SID": "fixture-" + id}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := srv.activateAccount("a"); err != nil {
		t.Fatal(err)
	}
	h := srv.Handler()
	call := func(method, path, body string, status int) *httptest.ResponseRecorder {
		t.Helper()
		w := snapshotRequest(h, method, path, snapshotAdmin, body)
		checkSnapshotStatus(t, w, status)
		if w.Header().Get("Cache-Control") != "no-store" {
			t.Fatal("cacheable account response")
		}
		return w
	}
	row, _ := srv.Store.Get("a")
	body := checkedToggleBody(row, false)
	for _, method := range []string{"GET", "DELETE", "PUT", "PATCH"} {
		if w := call(method, checkedTogglePath, body, 405); w.Header().Get("Allow") != "POST" {
			t.Fatalf("wrong Allow for %s", method)
		}
	}
	for _, key := range []string{"id", "enabled", "expected_revision", "expected_enabled", "expected_verification_required"} {
		var fields map[string]any
		if err := json.Unmarshal([]byte(body), &fields); err != nil {
			t.Fatal(err)
		}
		for _, value := range []any{nil, 1, "omit"} {
			fields[key] = value
			if value == "omit" {
				delete(fields, key)
			}
			payload, _ := json.Marshal(fields)
			call("POST", checkedTogglePath, string(payload), 400)
		}
	}
	for _, bad := range []string{"", "null", body + "[]", strings.Replace(body, row.DeleteRevision(), strings.Repeat("F", 32), 1), strings.Replace(body, `"id":"a"`, `"id":"a/b"`, 1)} {
		call("POST", checkedTogglePath, bad, 400)
	}

	// Flags read by the UI can come from a different instant than the revision.
	for _, wrong := range []string{
		strings.Replace(body, `"expected_enabled":true`, `"expected_enabled":false`, 1),
		strings.Replace(body, `"expected_verification_required":false`, `"expected_verification_required":true`, 1),
		strings.Replace(body, `"id":"a"`, `"id":"b"`, 1),
	} {
		w := call("POST", checkedTogglePath, wrong, 409)
		if !strings.Contains(w.Body.String(), "account_toggle_conflict") || strings.Contains(w.Body.String(), "private") {
			t.Fatalf("wrong conflict: %s", w.Body)
		}
	}
	exact := body + strings.Repeat(" ", (1<<20)-len(body))
	call("POST", checkedTogglePath, exact+" ", 413)
	if srv.Store.ActiveID() != "a" || srv.Client.Session.AuthFilePath() != srv.Store.AuthPath("a") {
		t.Fatal("rejected change affected active session")
	}
	w := call("POST", "/accounts/toggle/checked", exact, 200)
	var receipt struct {
		OK           bool
		ID, Revision string
		Enabled      *bool
	}
	if err := json.Unmarshal(w.Body.Bytes(), &receipt); err != nil || !receipt.OK || receipt.ID != "a" ||
		receipt.Revision != row.DeleteRevision() || receipt.Enabled == nil || *receipt.Enabled || strings.Contains(w.Body.String(), "private") {
		t.Fatalf("wrong receipt: %s", w.Body)
	}
	if srv.Store.ActiveID() != "b" || srv.Client.Session.AuthFilePath() != srv.Store.AuthPath("b") {
		t.Fatal("disabling active account did not switch session")
	}
	call("POST", checkedTogglePath, body, 409)
	for _, legacy := range []string{"{}", `{"enabled":true}`} {
		if w := call("POST", "/api/accounts/a/toggle", legacy, 200); !strings.Contains(w.Body.String(), `"enabled":true`) || !strings.Contains(w.Body.String(), "private") {
			t.Fatal("legacy toggle no longer returned full updated account")
		}
	}
	// Even with matching enabled/verification flags the old confirmation is stale.
	call("POST", checkedTogglePath, body, 409)
}

func TestAccountToggleCheckedNoWritesOnSameStateOrReimport(t *testing.T) {
	srv, _ := newTestServer(t, snapshotAdmin)
	testSnapshotAccounts(t, srv.Store, accounts.Meta{ID: "a", VerificationRequired: true})
	row, _ := srv.Store.Get("a")
	h := srv.Handler()
	post := func(row accounts.Meta, goal bool, status int) {
		t.Helper()
		w := snapshotRequest(h, "POST", checkedTogglePath, snapshotAdmin, checkedToggleBody(row, goal))
		checkSnapshotStatus(t, w, status)
	}
	if err := srv.Store.Delete("a"); err != nil {
		t.Fatal(err)
	}
	post(row, true, 409)
	testSnapshotAccounts(t, srv.Store, row)
	replacement, _ := srv.Store.Get("a")
	for _, name := range []string{"registry.json", "a/meta.json", "a/auth.json"} {
		file, err := os.Open(filepath.Join(srv.Store.Dir(), name))
		if err != nil {
			t.Fatal(err)
		}
		defer file.Close()
		before, err := file.Stat()
		if err != nil {
			t.Fatal(err)
		}
		post(row, true, 409)
		post(replacement, false, 200)
		after, err := os.Stat(file.Name())
		if err != nil || !os.SameFile(before, after) {
			t.Fatalf("unchanged target rewrote %s", name)
		}
	}
	if got, _ := srv.Store.Get("a"); got.Enabled || !got.VerificationRequired || got.DeleteRevision() != replacement.DeleteRevision() {
		t.Fatal("same-state disable changed metadata")
	}
	post(replacement, true, 200)
	if got, _ := srv.Store.Get("a"); !got.Enabled || got.VerificationRequired || got.DeleteRevision() == replacement.DeleteRevision() {
		t.Fatal("confirmed enable did not update verification state")
	}
	pending, err := srv.Store.Edit("a", func(m *accounts.Meta) { m.VerificationRequired = true })
	if err != nil {
		t.Fatal(err)
	}
	post(pending, true, 200)
	if got, _ := srv.Store.Get("a"); !got.Enabled || got.VerificationRequired || got.DeleteRevision() == pending.DeleteRevision() {
		t.Fatal("enabling a pending record is not a no-op")
	}
}

func TestAccountToggleCheckedRegistryFailureAndRetry(t *testing.T) {
	srv, _ := newTestServer(t, snapshotAdmin)
	testSnapshotAccounts(t, srv.Store, accounts.Meta{ID: "a", VerificationRequired: true, Notes: "owner"})
	registry := filepath.Join(srv.Store.Dir(), "registry.json")
	meta := filepath.Join(srv.Store.Dir(), "a", "meta.json")
	before, err := os.ReadFile(meta)
	if err != nil {
		t.Fatal(err)
	}
	row, _ := srv.Store.Get("a")
	h := srv.Handler()
	post := func() *httptest.ResponseRecorder {
		return snapshotRequest(h, "POST", checkedTogglePath, snapshotAdmin, checkedToggleBody(row, true))
	}
	if err := os.Rename(registry, registry+".saved"); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(registry, 0700); err != nil {
		t.Fatal(err)
	}
	checkSnapshotStatus(t, post(), 500)
	if got, _ := srv.Store.Get("a"); got.Enabled || !got.VerificationRequired || got.DeleteRevision() != row.DeleteRevision() {
		t.Fatal("in-memory edit leaked after registry failure")
	}
	if data, err := os.ReadFile(meta); err != nil || !bytes.Equal(data, before) {
		t.Fatal("failed to restore metadata")
	}
	if err := os.Remove(registry); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(registry+".saved", registry); err != nil {
		t.Fatal(err)
	}
	checkSnapshotStatus(t, post(), 200)
	checkSnapshotStatus(t, post(), 409)
}

func TestAccountToggleCheckedGuardAndConcurrentEdits(t *testing.T) {
	srv, _ := newTestServer(t, "")
	testSnapshotAccounts(t, srv.Store, accounts.Meta{ID: "a", Enabled: true}, accounts.Meta{ID: "b"})
	row, _ := srv.Store.Get("a")
	body := checkedToggleBody(row, false)
	h := srv.Handler()
	paths := []string{checkedTogglePath, "/accounts/toggle/checked"}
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
	if got, _ := srv.Store.Get("a"); !got.Enabled || srv.updateGuard.accountsEdited {
		t.Fatal("blocked request edited data")
	}
	srv.updateGuard.submitting = false
	const count = 16
	start := make(chan struct{})
	results := make(chan *httptest.ResponseRecorder, count)
	for i := range count {
		go func() {
			<-start
			results <- snapshotRequest(h, "POST", paths[i%2], snapshotAdmin, body)
		}()
	}
	close(start)
	success := 0
	for range count {
		w := <-results
		if w.Code == 200 {
			success++
		} else if w.Code != 409 || !strings.Contains(w.Body.String(), "account_toggle_conflict") {
			t.Fatalf("unexpected concurrent result: %d %s", w.Code, w.Body)
		}
	}
	restored, err := accounts.NewStore(srv.Store.Dir())
	if err != nil || success != 1 || len(restored.List()) != 2 || restored.List()[0].Enabled || restored.List()[1].Enabled {
		t.Fatalf("successful writes: %d, reopen: %v", success, err)
	}
}
