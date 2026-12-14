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

func presetDeleteVersions(t *testing.T, h http.Handler) map[string]string {
	t.Helper()
	w := snapshotRequest(h, "GET", presetApplyBase+"list", snapshotAdmin, "")
	checkSnapshotStatus(t, w, 200)
	var rows []struct {
		accounts.Preset
		Revision string `json:"delete_revision"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &rows); err != nil || rows == nil || w.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("bad list %s, err=%v", w.Body, err)
	}
	out := make(map[string]string)
	last := ""
	for _, row := range rows {
		if row.ID <= last || row.AccountIDs == nil || row.TargetGroups == nil || row.TargetTiers == nil ||
			(row.IsSystem && row.Revision != "") || (!row.IsSystem && !accounts.ValidProfileRevision(row.Revision)) {
			t.Fatalf("unexpected directory row: %+v", row)
		}
		last = row.ID
		out[row.ID] = row.Revision
	}
	return out
}

func TestPresetDeleteChecksStoredInstanceNotReusableSnapshotKey(t *testing.T) {
	srv, _ := newTestServer(t, snapshotAdmin)
	h := srv.Handler()
	post := func(path, body string) *httptest.ResponseRecorder {
		return snapshotRequest(h, "POST", path, snapshotAdmin, body)
	}
	const body = `{"request_id":"` + snapshotKey + `","name":"night","expected_account_ids":[]}`
	w := post(snapshotOnce, body)
	p := readSavedSnapshot(t, w)
	if strings.Contains(w.Body.String(), "delete_revision") {
		t.Fatal("volatile version in durable save receipt")
	}
	twin := readSavedSnapshot(t, post(snapshotCheck, `{"name":"night","expected_account_ids":[]}`))
	list := presetDeleteVersions(t, h)
	rev := list[p.ID]
	if len(list) != 2 || rev == list[twin.ID] {
		t.Fatal("duplicate names or empty snapshots shared a version")
	}
	checkSnapshotStatus(t, post(snapshotOnce, body), 200)
	if presetDeleteVersions(t, h)[p.ID] != rev {
		t.Fatal("a receipt replay invalidated an open confirmation")
	}
	path := presetApplyBase + p.ID + "/delete/checked"
	checkPresetApplyCode(t, post(path, presetApplyPayload(list[twin.ID])), 409, "preset_delete_conflict")
	checkSnapshotStatus(t, snapshotRequest(h, "DELETE", presetApplyBase+p.ID, snapshotAdmin, ""), 200)
	checkPresetApplyCode(t, post(path, presetApplyPayload(rev)), 404, "preset_not_found")
	readSavedSnapshot(t, post(snapshotOnce, body))
	fresh := presetDeleteVersions(t, h)
	if fresh[p.ID] == rev || fresh[twin.ID] != list[twin.ID] {
		t.Fatal("delete and recreate did not isolate the affected version")
	}
	file := filepath.Join(srv.Store.Dir(), "presets.json")
	before, err := os.Stat(file)
	if err != nil {
		t.Fatal(err)
	}
	checkPresetApplyCode(t, post(path, presetApplyPayload(rev)), 409, "preset_delete_conflict")
	after, err := os.Stat(file)
	if err != nil || !os.SameFile(before, after) {
		t.Fatal("stale request rewrote the replacement")
	}
	contents, err := os.ReadFile(file)
	if err != nil || bytes.Contains(contents, []byte("delete_revision")) || bytes.Contains(contents, []byte(fresh[p.ID])) {
		t.Fatal("transient condition persisted")
	}
	valid := presetApplyPayload(fresh[p.ID])
	checkSnapshotStatus(t, post(path, valid+strings.Repeat(" ", (1<<20)-len(valid)+1)), 413)
	w = post("/accounts/presets/"+p.ID+"/delete/checked", valid+strings.Repeat(" ", (1<<20)-len(valid)))
	checkSnapshotStatus(t, w, 200)
	var result struct {
		OK       bool
		ID       string `json:"preset_id"`
		Revision string
	}
	if err := json.Unmarshal(w.Body.Bytes(), &result); err != nil || !result.OK || result.ID != p.ID || result.Revision != fresh[p.ID] {
		t.Fatalf("unbound receipt: %s", w.Body)
	}
	if got := presetDeleteVersions(t, h); len(got) != 1 || got[twin.ID] != list[twin.ID] {
		t.Fatal("wrong same-name preset removed")
	}
}

func TestPresetDeleteHTTPValidationAndSystemProtection(t *testing.T) {
	srv, _ := newTestServer(t, snapshotAdmin)
	for _, id := range []string{"snapshot", "delete", "list", "system"} {
		if err := srv.Store.SavePreset(accounts.Preset{ID: id, IsSystem: id == "system"}); err != nil {
			t.Fatal(err)
		}
	}
	h := srv.Handler()
	revs := presetDeleteVersions(t, h)
	path := presetApplyBase + "list/delete/checked"
	bad := snapshotRequest(h, "DELETE", path, snapshotAdmin, "")
	checkSnapshotStatus(t, bad, 405)
	if bad.Header().Get("Allow") != "POST" {
		t.Fatal("wrong allowed methods")
	}
	for _, payload := range []string{"", "null", "{}", `{"expected_revision":1}`, presetApplyPayload(""), presetApplyPayload(strings.Repeat("A", 32)), presetApplyPayload(revs["list"]) + "{}"} {
		checkSnapshotStatus(t, snapshotRequest(h, "POST", path, snapshotAdmin, payload), 400)
	}
	checkPresetApplyCode(t, snapshotRequest(h, "POST", presetApplyBase+"system/delete/checked", snapshotAdmin, presetApplyPayload(revs["delete"])), 409, "preset_delete_conflict")
	for _, id := range []string{"snapshot", "delete", "list"} {
		checkSnapshotStatus(t, snapshotRequest(h, "POST", presetApplyBase+id+"/delete/checked", snapshotAdmin, presetApplyPayload(revs[id])), 200)
	}
	if p := srv.Store.Presets(); len(p) != 1 || !p[0].IsSystem {
		t.Fatal("system preset was changed")
	}
}

func TestPresetDeleteHTTPAuthAndUpdateGuard(t *testing.T) {
	srv, _ := newTestServer(t, "")
	if err := srv.Store.SavePreset(accounts.Preset{ID: "p"}); err != nil {
		t.Fatal(err)
	}
	h := srv.Handler()
	p, _ := srv.Store.GetPreset("p")
	body := presetApplyPayload(p.DeleteRevision())
	paths := []string{presetApplyBase + "p/delete/checked", "/accounts/presets/p/delete/checked"}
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
	if srv.updateGuard.accountsEdited || len(srv.Store.Presets()) != 1 {
		t.Fatal("guarded delete changed state")
	}
}

func TestPresetDeleteHTTPConcurrentSingleWinner(t *testing.T) {
	srv, _ := newTestServer(t, snapshotAdmin)
	if err := srv.Store.SavePreset(accounts.Preset{ID: "one"}); err != nil {
		t.Fatal(err)
	}
	h := srv.Handler()
	body := presetApplyPayload(presetDeleteVersions(t, h)["one"])
	start := make(chan struct{})
	results := make(chan int, 16)
	for range cap(results) {
		go func() {
			<-start
			results <- snapshotRequest(h, "POST", presetApplyBase+"one/delete/checked", snapshotAdmin, body).Code
		}()
	}
	close(start)
	status := map[int]int{}
	for range cap(results) {
		status[<-results]++
	}
	st, err := accounts.NewStore(srv.Store.Dir())
	if err != nil || status[200] != 1 || status[404] != 15 || len(st.Presets()) != 0 {
		t.Fatalf("got %v, err=%v", status, err)
	}
}
