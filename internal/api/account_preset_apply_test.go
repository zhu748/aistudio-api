package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"regexp"
	"slices"
	"strings"
	"testing"

	"aistudioapi/internal/accounts"
)

const presetApplyBase = "/api/accounts/presets/"

func readPresetPreview(t *testing.T, w *httptest.ResponseRecorder) accounts.PresetApplyPreview {
	t.Helper()
	checkSnapshotStatus(t, w, http.StatusOK)
	var p accounts.PresetApplyPreview
	if err := json.Unmarshal(w.Body.Bytes(), &p); err != nil ||
		!regexp.MustCompile(`^[0-9a-f]{64}$`).MatchString(p.Revision) ||
		p.EnabledAccountIDs == nil || p.DisabledAccountIDs == nil || p.EnableIDs == nil || p.DisableIDs == nil || p.MissingAccountIDs == nil ||
		w.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("invalid preview: %+v err=%v", p, err)
	}
	return p
}

func checkPresetApplyCode(t *testing.T, w *httptest.ResponseRecorder, status int, code string) {
	t.Helper()
	checkSnapshotStatus(t, w, status)
	var doc struct{ Code, Detail string }
	if err := json.Unmarshal(w.Body.Bytes(), &doc); err != nil || doc.Code != code || doc.Detail == "" {
		t.Fatalf("invalid error receipt: %s", w.Body)
	}
}

func presetApplyPayload(revision string) string {
	return `{"expected_revision":"` + revision + `"}`
}

func TestPresetApplyHTTPPreviewMatchesReceiptAndKeepsLegacyCompatible(t *testing.T) {
	srv, _ := newTestServer(t, snapshotAdmin)
	for _, row := range []accounts.Meta{{ID: "b"}, {ID: "a", Enabled: true}} {
		if err := srv.Store.Create(row, map[string]string{"SAPISID": "fixture-" + row.ID}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := srv.activateAccount("a"); err != nil {
		t.Fatal(err)
	}
	preset := accounts.Preset{ID: "target", Name: "Restore", Action: "snapshot", AccountIDs: []string{"b", "absent", "absent"}}
	if err := srv.Store.SavePreset(preset); err != nil {
		t.Fatal(err)
	}
	h := srv.Handler()
	get := func(path string) *httptest.ResponseRecorder {
		return snapshotRequest(h, http.MethodGet, path, snapshotAdmin, "")
	}
	post := func(path, body string) *httptest.ResponseRecorder {
		return snapshotRequest(h, http.MethodPost, path, snapshotAdmin, body)
	}
	p := readPresetPreview(t, get(presetApplyBase+"target/preview"))
	if p.PresetID != "target" || p.PresetName != "Restore" || p.Blocked ||
		!slices.Equal(p.EnabledAccountIDs, []string{"b"}) || !slices.Equal(p.DisabledAccountIDs, []string{"a"}) ||
		!slices.Equal(p.EnableIDs, []string{"b"}) || !slices.Equal(p.DisableIDs, []string{"a"}) ||
		!slices.Equal(p.MissingAccountIDs, []string{"absent"}) {
		t.Fatalf("unexpected preview: %+v", p)
	}
	if current, _ := srv.Store.Get("a"); !current.Enabled || srv.Store.ActiveID() != "a" ||
		srv.Client.Session.AuthFilePath() != srv.Store.AuthPath("a") {
		t.Fatal("preview changed the pool or active session")
	}
	alias := "/accounts/presets/target"
	if q := readPresetPreview(t, get(alias+"/preview")); q.Revision != p.Revision {
		t.Fatalf("alias returned a different revision: %+v", q)
	}
	valid := presetApplyPayload(p.Revision)
	checkSnapshotStatus(t, post(alias+"/apply/checked", valid+strings.Repeat(" ", (1<<20)-len(valid)+1)), 413)
	checked := post(alias+"/apply/checked", valid+strings.Repeat(" ", (1<<20)-len(valid)))
	checkSnapshotStatus(t, checked, 200)
	if srv.Store.ActiveID() != "b" || srv.Client.Session.AuthFilePath() != srv.Store.AuthPath("b") ||
		srv.Client.Session.Cookies()["SAPISID"] != "fixture-b" {
		t.Fatal("checked apply did not sync the new active session")
	}
	legacy := post(alias+"/apply", "not JSON")
	checkSnapshotStatus(t, legacy, 200)
	const want = `{"disabled_account_ids":["a"],"disabled_count":1,"enabled_account_ids":["b"],"enabled_count":1,"ok":true,"preset_id":"target","preset_name":"Restore"}`
	if strings.TrimSpace(checked.Body.String()) != want || strings.TrimSpace(legacy.Body.String()) != want {
		t.Fatalf("inconsistent receipts: %s / %s", checked.Body, legacy.Body)
	}
	checkPresetApplyCode(t, post(alias+"/apply/checked", valid), 409, "preset_conflict")
	for _, payload := range []string{"", `null`, `{}`, `{"expected_revision":null}`, `{"expected_revision":2}`, presetApplyPayload(p.Revision[:63]), presetApplyPayload(strings.Repeat("A", 64)), valid + "{}"} {
		checkSnapshotStatus(t, post(alias+"/apply/checked", payload), 400)
	}
	for _, suffix := range []string{"/preview", "/apply/checked"} {
		path := presetApplyBase + "unknown" + suffix
		if suffix == "/preview" {
			checkPresetApplyCode(t, get(path), 404, "preset_not_found")
			bad := post(presetApplyBase+"target"+suffix, valid)
			checkSnapshotStatus(t, bad, 405)
			if bad.Header().Get("Allow") != "GET" {
				t.Fatalf("wrong Allow header: %s", bad.Header().Get("Allow"))
			}
		} else {
			checkPresetApplyCode(t, post(path, valid), 404, "preset_not_found")
			bad := get(presetApplyBase + "target" + suffix)
			checkSnapshotStatus(t, bad, 405)
			if bad.Header().Get("Allow") != "POST" {
				t.Fatalf("wrong Allow header: %s", bad.Header().Get("Allow"))
			}
		}
	}
}

func TestPresetApplyHTTPBlockedTargetsAndPreviewConflicts(t *testing.T) {
	srv, _ := newTestServer(t, snapshotAdmin)
	testSnapshotAccounts(t, srv.Store, accounts.Meta{ID: "target"}, accounts.Meta{ID: "active", Enabled: true})
	preset := accounts.Preset{ID: "p", Name: "Restore", Action: "snapshot", AccountIDs: []string{"target"}}
	save := func() {
		t.Helper()
		if err := srv.Store.SavePreset(preset); err != nil {
			t.Fatal(err)
		}
	}
	save()
	h := srv.Handler()
	p := func(id string) accounts.PresetApplyPreview {
		return readPresetPreview(t, snapshotRequest(h, http.MethodGet, presetApplyBase+id+"/preview", snapshotAdmin, ""))
	}
	apply := func(id, revision string) *httptest.ResponseRecorder {
		return snapshotRequest(h, http.MethodPost, presetApplyBase+id+"/apply/checked", snapshotAdmin, presetApplyPayload(revision))
	}
	revision := p("p").Revision
	preset.Description = "Only a note"
	save()
	if rev := p("p").Revision; rev != revision {
		t.Fatal("changing description invalidated the review")
	}
	if _, err := srv.Store.Edit("active", func(m *accounts.Meta) { m.Name, m.Notes = "Renamed account", "Other notes" }); err != nil {
		t.Fatal(err)
	}
	if rev := p("p").Revision; rev != revision {
		t.Fatal("unrelated account metadata invalidated the review")
	}
	preset.ID = "equivalent"
	save()
	checkPresetApplyCode(t, apply("equivalent", revision), 409, "preset_conflict")
	preset.ID, preset.Name = "p", "New title"
	save()
	checkPresetApplyCode(t, apply("p", revision), 409, "preset_conflict")
	revision = p("p").Revision
	// Adding an already-disabled non-target changes the full result, even
	// though the enabled set and change lists will be identical.
	testSnapshotAccounts(t, srv.Store, accounts.Meta{ID: "unrelated"})
	checkPresetApplyCode(t, apply("p", revision), 409, "preset_conflict")
	revision = p("p").Revision
	checkSnapshotStatus(t, snapshotRequest(h, http.MethodDelete, "/api/accounts/target", snapshotAdmin, ""), 200)
	checkPresetApplyCode(t, apply("p", revision), 409, "preset_conflict")
	blocked := p("p")
	if !blocked.Blocked || !slices.Equal(blocked.MissingAccountIDs, []string{"target"}) ||
		!slices.Equal(blocked.DisableIDs, []string{"active"}) {
		t.Fatalf("lost target should block clearing the pool: %+v", blocked)
	}
	checkPresetApplyCode(t, apply("p", blocked.Revision), 409, "preset_no_targets")
	preset.AccountIDs = append(preset.AccountIDs, "second-absent")
	save()
	checkPresetApplyCode(t, apply("p", blocked.Revision), 409, "preset_conflict")
	if row, ok := srv.Store.Get("active"); !ok || !row.Enabled {
		t.Fatal("rejected applies changed the pool")
	}
	preset.AccountIDs = []string{}
	save()
	clear := p("p")
	if clear.Blocked || len(clear.MissingAccountIDs) != 0 || !slices.Equal(clear.DisableIDs, []string{"active"}) {
		t.Fatalf("explicit clear was not distinguished: %+v", clear)
	}
	checkSnapshotStatus(t, apply("p", clear.Revision), 200)
	checkSnapshotStatus(t, snapshotRequest(h, http.MethodDelete, presetApplyBase+"p", snapshotAdmin, ""), 200)
	checkPresetApplyCode(t, apply("p", clear.Revision), 404, "preset_not_found")
}

func TestPresetApplyHTTPDoesNotTreatPresetIDAsAction(t *testing.T) {
	srv, _ := newTestServer(t, snapshotAdmin)
	h := srv.Handler()
	for _, id := range []string{"preview", "apply", "checked"} {
		if err := srv.Store.SavePreset(accounts.Preset{ID: id, Action: "disable_all"}); err != nil {
			t.Fatal(err)
		}
		path := presetApplyBase + id
		p := readPresetPreview(t, snapshotRequest(h, http.MethodGet, path+"/preview", snapshotAdmin, ""))
		checkSnapshotStatus(t, snapshotRequest(h, http.MethodPost, path+"/apply/checked", snapshotAdmin, presetApplyPayload(p.Revision)), 200)
		checkSnapshotStatus(t, snapshotRequest(h, http.MethodDelete, path, snapshotAdmin, ""), 200)
	}
}

func TestPresetApplyHTTPConcurrentConfirmationHasOneWinner(t *testing.T) {
	srv, _ := newTestServer(t, snapshotAdmin)
	testSnapshotAccounts(t, srv.Store, accounts.Meta{ID: "a", Enabled: true}, accounts.Meta{ID: "b"})
	for _, preset := range []accounts.Preset{
		{ID: "other", Action: "snapshot", AccountIDs: []string{"b"}},
		{ID: "all", Action: "enable_all"},
	} {
		if err := srv.Store.SavePreset(preset); err != nil {
			t.Fatal(err)
		}
	}
	h := srv.Handler()
	type result struct {
		id string
		w  *httptest.ResponseRecorder
	}
	results := make(chan result, 16)
	start := make(chan struct{})
	for i := range cap(results) {
		id := []string{"other", "all"}[i%2]
		p := readPresetPreview(t, snapshotRequest(h, http.MethodGet, presetApplyBase+id+"/preview", snapshotAdmin, ""))
		go func() {
			<-start
			results <- result{id, snapshotRequest(h, http.MethodPost, presetApplyBase+id+"/apply/checked", snapshotAdmin, presetApplyPayload(p.Revision))}
		}()
	}
	close(start)
	var winners []string
	for range cap(results) {
		r := <-results
		if r.w.Code == 200 {
			winners = append(winners, r.id)
		} else {
			checkPresetApplyCode(t, r.w, 409, "preset_conflict")
		}
	}
	if len(winners) != 1 {
		t.Fatalf("expected one confirmation with unchanged impact, got %v", winners)
	}
	reopened, err := accounts.NewStore(srv.Store.Dir())
	if err != nil {
		t.Fatal(err)
	}
	a, _ := reopened.Get("a")
	b, _ := reopened.Get("b")
	if a.Enabled != (winners[0] == "all") || !b.Enabled {
		t.Fatalf("persisted pool does not match winner %q: a=%t b=%t", winners[0], a.Enabled, b.Enabled)
	}
}

func TestPresetApplyHTTPAuthAndDeploymentGuard(t *testing.T) {
	srv, _ := newTestServer(t, "")
	if err := srv.Store.SavePreset(accounts.Preset{ID: "p", Action: "disable_all"}); err != nil {
		t.Fatal(err)
	}
	h := srv.Handler()
	for _, base := range []string{presetApplyBase, "/accounts/presets/"} {
		for _, route := range []struct{ method, suffix string }{
			{http.MethodGet, "/preview"},
			{http.MethodPost, "/apply/checked"},
		} {
			checkSnapshotStatus(t, snapshotRequest(h, route.method, base+"p"+route.suffix, "", ""), 401)
			status := http.StatusForbidden
			if route.method == http.MethodGet {
				status = http.StatusOK // Like account and preset lists, preview is read-only.
			}
			checkSnapshotStatus(t, snapshotRequest(h, route.method, base+"p"+route.suffix, "sk-test-key", ""), status)
		}
	}
	t.Setenv("RENDER", "true")
	t.Setenv("AISTUDIO_UPDATE_STATELESS", "1")
	srv.Settings.WebPassword = snapshotAdmin
	srv.updateGuard.submitting = true
	p := readPresetPreview(t, snapshotRequest(h, http.MethodGet, presetApplyBase+"p/preview", snapshotAdmin, ""))
	if p.Blocked || len(p.EnabledAccountIDs)+len(p.DisabledAccountIDs) != 0 {
		t.Fatalf("empty pool clear preview malformed: %+v", p)
	}
	for _, base := range []string{presetApplyBase, "/accounts/presets/"} {
		w := snapshotRequest(h, http.MethodPost, base+"p/apply/checked", snapshotAdmin, presetApplyPayload(p.Revision))
		checkPresetApplyCode(t, w, 409, "")
	}
	if srv.updateGuard.accountsEdited {
		t.Fatal("denied deployment writes dirtied account state")
	}
}

func TestPresetApplyHTTPRejectsReusedIDBeforeActiveSwitch(t *testing.T) {
	srv, _ := newTestServer(t, snapshotAdmin)
	for _, row := range []accounts.Meta{{ID: "a", Enabled: true}, {ID: "b"}} {
		if err := srv.Store.Create(row, map[string]string{"SAPISID": "fixture-" + row.ID}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := srv.activateAccount("a"); err != nil {
		t.Fatal(err)
	}
	if err := srv.Store.SavePreset(accounts.Preset{ID: "p", Action: "snapshot", AccountIDs: []string{"b"}}); err != nil {
		t.Fatal(err)
	}
	h := srv.Handler()
	preview := func() accounts.PresetApplyPreview {
		t.Helper()
		return readPresetPreview(t, snapshotRequest(h, "GET", presetApplyBase+"p/preview", snapshotAdmin, ""))
	}
	apply := func(p accounts.PresetApplyPreview) *httptest.ResponseRecorder {
		return snapshotRequest(h, "POST", presetApplyBase+"p/apply/checked", snapshotAdmin, presetApplyPayload(p.Revision))
	}
	old := preview()
	checkSnapshotStatus(t, snapshotRequest(h, "DELETE", "/api/accounts/b", snapshotAdmin, ""), 200)
	checkSnapshotStatus(t, snapshotRequest(h, "POST", "/api/accounts/import-bundle", snapshotAdmin,
		`{"accounts":[{"id":"b","enabled":false,"name":"New","auth_user":"2","cookie_id":"other","cookies":{"SAPISID":"replacement"}}]}`), 200)
	row, ok := srv.Store.Get("b")
	if !ok || row.Enabled || row.AuthUser != "2" {
		t.Fatalf("invalid replacement: %+v", row)
	}
	checkPresetApplyCode(t, apply(old), 409, "preset_conflict")
	if srv.Store.ActiveID() != "a" || srv.Client.Session.Cookies()["SAPISID"] != "fixture-a" {
		t.Fatal("stale request switched the active account")
	}
	fresh := preview()
	if !slices.Equal(fresh.EnableIDs, []string{"b"}) || !slices.Equal(fresh.DisableIDs, []string{"a"}) {
		t.Fatalf("stale request changed the account state: %+v", fresh)
	}
	checkSnapshotStatus(t, apply(fresh), 200)
	if srv.Store.ActiveID() != "b" || srv.Client.Session.Cookies()["SAPISID"] != "replacement" {
		t.Fatal("freshly confirmed preset did not activate the new account")
	}
}
