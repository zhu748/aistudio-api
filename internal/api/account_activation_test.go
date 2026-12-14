package api

import (
	"encoding/json"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"aistudioapi/internal/accounts"
)

const checkedActivation = "/api/accounts/activate/checked"

func activationFixture(t *testing.T, password string) *Server {
	t.Helper()
	srv, _ := newTestServer(t, password)
	for _, id := range []string{"a", "b", "c"} {
		if err := srv.Store.Create(accounts.Meta{ID: id, Enabled: true, Notes: "private"}, map[string]string{"fixture": id}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := srv.activateAccount("a"); err != nil {
		t.Fatal(err)
	}
	return srv
}

func activationBody(target accounts.Meta, revision string) string {
	raw, _ := json.Marshal(map[string]string{"id": target.ID, "expected_instance": target.EditInstance(), "expected_active_revision": revision})
	return string(raw)
}

func TestAccountActivationContractAndLegacy(t *testing.T) {
	srv := activationFixture(t, snapshotAdmin)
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
	var active struct {
		ID       string
		Revision string `json:"active_revision"`
	}
	w := call("GET", "/api/accounts/active", "", 200)
	if err := json.Unmarshal(w.Body.Bytes(), &active); err != nil || active.ID != "a" || !accounts.ValidProfileRevision(active.Revision) {
		t.Fatalf("invalid active view: %s", w.Body)
	}
	if w := call("GET", "/accounts", "", 200); strings.Contains(w.Body.String(), "active_revision") {
		t.Fatal("repeated active revision in list")
	}
	row, _ := srv.Store.Get("b")
	body := activationBody(row, active.Revision)
	for _, method := range []string{"GET", "DELETE", "PUT", "PATCH"} {
		if call(method, checkedActivation, body, 405).Header().Get("Allow") != "POST" {
			t.Fatalf("wrong Allow for %s", method)
		}
	}
	for _, field := range []string{"id", "expected_instance", "expected_active_revision"} {
		var fields map[string]any
		if err := json.Unmarshal([]byte(body), &fields); err != nil {
			t.Fatal(err)
		}
		for _, bad := range []any{nil, true, "", "a/b", "omit"} {
			fields[field] = bad
			if bad == "omit" {
				delete(fields, field)
			}
			raw, _ := json.Marshal(fields)
			call("POST", checkedActivation, string(raw), 400)
		}
	}
	for _, bad := range []string{"", "null", body + "{}", strings.Replace(body, active.Revision, strings.Repeat("F", 32), 1)} {
		call("POST", checkedActivation, bad, 400)
	}
	exact := body + strings.Repeat(" ", 1<<20-len(body))
	call("POST", checkedActivation, exact+" ", 413)
	w = call("POST", "/accounts/activate/checked", exact, 200)
	var receipt struct {
		OK       bool
		ID       string
		Instance string `json:"edit_instance"`
		Previous string `json:"previous_revision"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &receipt); err != nil || !receipt.OK || receipt.ID != "b" ||
		receipt.Instance != row.EditInstance() || receipt.Previous != active.Revision || strings.Contains(w.Body.String(), "private") {
		t.Fatalf("wrong receipt %s", w.Body)
	}
	if srv.Store.ActiveID() != "b" || srv.Client.Session.AuthFilePath() != srv.Store.AuthPath("b") {
		t.Fatal("switch did not publish chosen instance")
	}
	call("POST", checkedActivation, body, 409)
	if w := call("POST", "/api/accounts/a/activate", "", 200); !strings.Contains(w.Body.String(), "private") {
		t.Fatal("legacy response lost account data")
	}
	call("POST", checkedActivation, body, 409)
	if srv.Store.ActiveID() != "a" || srv.Client.Session.AuthFilePath() != srv.Store.AuthPath("a") {
		t.Fatal("stale selection overrode legacy switch")
	}
}

func TestAccountActivationReplacementAndRollback(t *testing.T) {
	srv := activationFixture(t, snapshotAdmin)
	h := srv.Handler()
	_, revision, _ := srv.Store.ActiveSelection()
	row, _ := srv.Store.Get("b")
	post := func(row accounts.Meta, status int) {
		t.Helper()
		w := snapshotRequest(h, "POST", checkedActivation, snapshotAdmin, activationBody(row, revision))
		checkSnapshotStatus(t, w, status)
		if status == 409 && !strings.Contains(w.Body.String(), "account_activation_conflict") {
			t.Fatalf("wrong conflict: %s", w.Body)
		}
	}
	if err := srv.Store.Delete("b"); err != nil {
		t.Fatal(err)
	}
	post(row, 409)
	if err := srv.Store.Create(row, map[string]string{"fixture": "replacement"}); err != nil {
		t.Fatal(err)
	}
	post(row, 409)
	next, _ := srv.Store.Get("b")
	path := filepath.Join(srv.Store.Dir(), "registry.json")
	if err := os.Rename(path, path+".saved"); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(path, 0700); err != nil {
		t.Fatal(err)
	}
	post(next, 500)
	if srv.Store.ActiveID() != "a" || srv.Client.Session.AuthFilePath() != srv.Store.AuthPath("a") {
		t.Fatal("failed write switched account")
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(path+".saved", path); err != nil {
		t.Fatal(err)
	}
	post(next, 200)
	_, rev, _ := srv.Store.ActiveSelection()
	s, err := accounts.NewStore(srv.Store.Dir())
	if err != nil {
		t.Fatal(err)
	}
	if active, reopened, ok := s.ActiveSelection(); !ok || active.ID != "b" || reopened == rev || active.EditInstance() == next.EditInstance() {
		t.Fatal("bad selection after restart")
	}
}

func TestAccountActivationGuardAndConcurrentSelections(t *testing.T) {
	srv := activationFixture(t, "")
	h := srv.Handler()
	_, revision, _ := srv.Store.ActiveSelection()
	b, _ := srv.Store.Get("b")
	c, _ := srv.Store.Get("c")
	paths := []string{checkedActivation, "/accounts/activate/checked"}
	for _, path := range paths {
		checkSnapshotStatus(t, snapshotRequest(h, "POST", path, "", activationBody(b, revision)), 401)
		checkSnapshotStatus(t, snapshotRequest(h, "POST", path, "sk-test-key", activationBody(c, revision)), 403)
	}
	t.Setenv("RENDER", "true")
	t.Setenv("AISTUDIO_UPDATE_STATELESS", "1")
	srv.Settings.WebPassword = snapshotAdmin
	srv.updateGuard.submitting = true
	for _, path := range paths {
		checkSnapshotStatus(t, snapshotRequest(h, "POST", path, snapshotAdmin, activationBody(b, revision)), 409)
	}
	if srv.updateGuard.accountsEdited {
		t.Fatal("blocked request edited accounts")
	}
	srv.updateGuard.submitting = false
	const count = 16
	start := make(chan struct{})
	results := make(chan *httptest.ResponseRecorder, count)
	for i := range count {
		go func() {
			<-start
			target := []accounts.Meta{b, c}[i%2]
			results <- snapshotRequest(h, "POST", paths[i%2], snapshotAdmin, activationBody(target, revision))
		}()
	}
	close(start)
	success := 0
	for range count {
		w := <-results
		if w.Code == 200 && strings.Contains(w.Body.String(), `"id":"`+srv.Store.ActiveID()+`"`) {
			success++
		} else if w.Code != 409 || !strings.Contains(w.Body.String(), "account_activation_conflict") {
			t.Fatalf("concurrent result %d: %s", w.Code, w.Body)
		}
	}
	id := srv.Store.ActiveID()
	if success != 1 || id == "a" || srv.Client.Session.AuthFilePath() != srv.Store.AuthPath(id) {
		t.Fatalf("successes: %d, active: %s", success, id)
	}
}
