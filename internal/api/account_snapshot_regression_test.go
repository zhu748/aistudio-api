package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"aistudioapi/internal/accounts"
)

const (
	snapshotPath  = "/api/accounts/presets/snapshot"
	snapshotCheck = snapshotPath + "/checked"
	snapshotOnce  = snapshotPath + "/once"
	snapshotKey   = "0123456789abcdef0123456789abcdef"
	snapshotAdmin = "snapshot-fixture"
)

func snapshotRequest(h http.Handler, method, path, token, body string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, path, strings.NewReader(body))
	if token != "" {
		r.Header.Set("Authorization", "Bearer "+token)
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}

func checkSnapshotStatus(t *testing.T, w *httptest.ResponseRecorder, status int) {
	t.Helper()
	if w.Code != status {
		t.Fatalf("status %d, want %d: %s", w.Code, status, w.Body)
	}
}

func checkSnapshotPostGuards(t *testing.T, srv *Server, h http.Handler, body string, paths ...string) {
	t.Helper()
	for _, path := range paths {
		checkSnapshotStatus(t, snapshotRequest(h, http.MethodPost, path, "", body), http.StatusUnauthorized)
		checkSnapshotStatus(t, snapshotRequest(h, http.MethodPost, path, "sk-test-key", body), http.StatusForbidden)
	}
	enableSnapshotUpdateGuard(t, srv)
	for _, path := range paths {
		checkSnapshotStatus(t, snapshotRequest(h, http.MethodPost, path, snapshotAdmin, body), http.StatusConflict)
	}
}

func enableSnapshotUpdateGuard(t *testing.T, srv *Server) {
	t.Helper()
	t.Setenv("RENDER", "true")
	t.Setenv("AISTUDIO_UPDATE_STATELESS", "1")
	srv.Settings.WebPassword = snapshotAdmin
	srv.updateGuard.submitting = true
}

func readSavedSnapshot(t *testing.T, w *httptest.ResponseRecorder, ids ...string) accounts.Preset {
	t.Helper()
	checkSnapshotStatus(t, w, http.StatusOK)
	var p accounts.Preset
	if err := json.Unmarshal(w.Body.Bytes(), &p); err != nil {
		t.Fatal(err)
	}
	if p.ID == "" || p.IsSystem || p.CreatedAt == "" || p.UpdatedAt == "" || p.Action != "snapshot" ||
		p.AccountIDs == nil || !slices.Equal(p.AccountIDs, ids) || len(p.TargetTiers)+len(p.TargetGroups) != 0 {
		t.Fatalf("saved preset %#v, expected IDs %v", p, ids)
	}
	return p
}

func checkSnapshotConflict(t *testing.T, w *httptest.ResponseRecorder) {
	t.Helper()
	checkSnapshotStatus(t, w, http.StatusConflict)
	var doc struct{ Code, Detail string }
	if err := json.Unmarshal(w.Body.Bytes(), &doc); err != nil || doc.Code != "snapshot_conflict" || doc.Detail == "" {
		t.Fatalf("invalid conflict receipt: %s", w.Body)
	}
}

func testSnapshotAccounts(t *testing.T, store *accounts.Store, rows ...accounts.Meta) {
	t.Helper()
	for _, row := range rows {
		if err := store.Create(row, nil); err != nil {
			t.Fatal(err)
		}
	}
}

func TestCheckedSnapshotRequestContractAndLegacyCompatibility(t *testing.T) {
	srv, _ := newTestServer(t, snapshotAdmin)
	testSnapshotAccounts(t, srv.Store,
		accounts.Meta{ID: "zulu", Name: "Zulu", Enabled: true, VerificationRequired: true},
		accounts.Meta{ID: "middle", Name: "Middle"},
		accounts.Meta{ID: "alpha", Name: "Alpha", Enabled: true},
	)
	h := srv.Handler()
	post := func(path, body string) *httptest.ResponseRecorder {
		return snapshotRequest(h, http.MethodPost, path, snapshotAdmin, body)
	}
	for _, body := range []string{
		`{"expected_account_ids":["alpha","zulu"]}`,
		`{"name":null,"expected_account_ids":["alpha","zulu"]}`,
		`{"name":"missing"}`,
		`{"name":"null","expected_account_ids":null}`,
		`{"name":"wrong type","expected_account_ids":"alpha,zulu"}`,
		`{"name":"non-string","expected_account_ids":[1]}`,
		`{"name":"null ID","expected_account_ids":[null]}`,
		`{"name":"empty ID","expected_account_ids":[""]}`,
		`{"name":"non-ID","expected_account_ids":[" spaced "]}`,
		`{"name":"duplicate","expected_account_ids":["alpha","zulu","alpha"]}`,
	} {
		checkSnapshotStatus(t, post(snapshotCheck, body), http.StatusBadRequest)
	}
	w := snapshotRequest(h, http.MethodGet, snapshotCheck, snapshotAdmin, "")
	checkSnapshotStatus(t, w, http.StatusMethodNotAllowed)
	if w.Header().Get("Allow") != http.MethodPost {
		t.Fatalf("wrong Allow header: %v", w.Header())
	}
	valid := `{"name":" checked ","description":" fixture ","expected_account_ids":["zulu","alpha"],"action":"disable_all","target_tiers":["Ultra"],"account_ids":["middle"],"id":"client","is_system":true}`
	exactLimit := valid + strings.Repeat(" ", (1<<20)-len(valid))
	checkSnapshotStatus(t, post(snapshotCheck, exactLimit+" "), http.StatusRequestEntityTooLarge)
	checkSnapshotStatus(t, post(snapshotPath, exactLimit+" "), http.StatusBadRequest)
	if _, err := os.Stat(filepath.Join(srv.Store.Dir(), "presets.json")); !os.IsNotExist(err) {
		t.Fatalf("an invalid request touched preset storage: %v", err)
	}

	checked := readSavedSnapshot(t, post("/accounts/presets/snapshot/checked", exactLimit), "alpha", "zulu")
	if checked.Name != "checked" || checked.Description != "fixture" || checked.ID == "client" {
		t.Fatalf("client fields were not honored as intended: %+v", checked)
	}
	legacy := readSavedSnapshot(t, post(snapshotPath, `{"name":" ","expected_account_ids":"ignored","account_ids":["middle"]}`), "alpha", "zulu")
	if legacy.Name != "自定义快照方案" || legacy.ID == checked.ID {
		t.Fatalf("legacy result changed: %+v", legacy)
	}
}

func TestCheckedSnapshotRemainsAdminOnlyAndUpdateGuarded(t *testing.T) {
	const valid = `{"name":"test","expected_account_ids":[],"request_id":"` + snapshotKey + `"}`
	for _, path := range []string{snapshotCheck, "/accounts/presets/snapshot/checked", snapshotOnce, "/accounts/presets/snapshot/once"} {
		t.Run(path, func(t *testing.T) {
			srv, _ := newTestServer(t, "")
			h := srv.Handler()
			checkSnapshotStatus(t, snapshotRequest(h, http.MethodPost, path, "", valid), http.StatusUnauthorized)
			checkSnapshotStatus(t, snapshotRequest(h, http.MethodPost, path, "sk-test-key", valid), http.StatusForbidden)

			t.Setenv("RENDER", "true")
			t.Setenv("AISTUDIO_UPDATE_STATELESS", "1")
			srv.Settings.WebPassword = snapshotAdmin
			srv.updateGuard.submitting = true
			blocked := snapshotRequest(h, http.MethodPost, path, snapshotAdmin, valid)
			checkSnapshotStatus(t, blocked, http.StatusConflict)
			if strings.Contains(blocked.Body.String(), "snapshot_conflict") {
				t.Fatalf("deployment guard misreported as a membership conflict: %s", blocked.Body)
			}
			if len(srv.Store.Presets()) != 0 || srv.updateGuard.accountsEdited {
				t.Fatal("a denied request changed data")
			}
		})
	}
}

func TestSnapshotOnceRequiresBothKeyAndConditionWithoutChangingOlderRoutes(t *testing.T) {
	srv, _ := newTestServer(t, snapshotAdmin)
	h := srv.Handler()
	post := func(body string) *httptest.ResponseRecorder {
		return snapshotRequest(h, http.MethodPost, snapshotOnce, snapshotAdmin, body)
	}
	const valid = `{"request_id":"` + snapshotKey + `","name":"backup","expected_account_ids":[]}`
	for _, body := range []string{
		`{"name":"missing key","expected_account_ids":[]}`,
		`{"name":"missing list","request_id":"` + snapshotKey + `"}`,
		strings.Replace(valid, "[]", "null", 1),
		strings.Replace(valid, "[]", `["a","a"]`, 1),
		strings.Replace(valid, snapshotKey, "", 1),
		strings.Replace(valid, snapshotKey, snapshotKey[:31], 1),
		strings.Replace(valid, snapshotKey, snapshotKey+"a", 1),
		strings.Replace(valid, snapshotKey, strings.ToUpper(snapshotKey), 1),
		strings.Replace(valid, snapshotKey, "z"+snapshotKey[1:], 1),
	} {
		checkSnapshotStatus(t, post(body), http.StatusBadRequest)
	}
	checkSnapshotStatus(t, post(valid+strings.Repeat(" ", (1<<20)-len(valid)+1)), http.StatusRequestEntityTooLarge)
	checkSnapshotConflict(t, post(strings.Replace(valid, "[]", `["absent"]`, 1)))
	if len(srv.Store.Presets()) != 0 {
		t.Fatal("unexpected write")
	}
	once := readSavedSnapshot(t, post(valid))
	if once.ID != "preset_"+snapshotKey {
		t.Fatalf("wrong operation ID: %q", once.ID)
	}
	for _, path := range []string{snapshotCheck, snapshotPath} {
		for _, body := range []string{valid, strings.Replace(valid, `"`+snapshotKey+`"`, `{}`, 1)} {
			legacy := readSavedSnapshot(t, snapshotRequest(h, http.MethodPost, path, snapshotAdmin, body))
			if legacy.ID == once.ID {
				t.Fatalf("legacy endpoint honored request_id: %q", path)
			}
		}
	}
	if len(srv.Store.Presets()) != 5 {
		t.Fatal("distinct creates were coalesced")
	}
}

func TestSnapshotOnceReturnsOriginalReceiptAfterRestartAndMembershipChange(t *testing.T) {
	srv, _ := newTestServer(t, snapshotAdmin)
	testSnapshotAccounts(t, srv.Store, accounts.Meta{ID: "a", Enabled: true}, accounts.Meta{ID: "b", Enabled: true})
	h := srv.Handler()
	post := func(body string) *httptest.ResponseRecorder {
		return snapshotRequest(h, http.MethodPost, snapshotOnce, snapshotAdmin, body)
	}
	const body = `{"request_id":"` + snapshotKey + `","name":" backup ","description":" note ","expected_account_ids":["b","a"],"id":"other","is_system":true}`
	first := post(body)
	saved := readSavedSnapshot(t, first, "a", "b")
	if saved.ID != "preset_"+snapshotKey || saved.Name != "backup" || saved.Description != "note" {
		t.Fatalf("wrong receipt: %+v", saved)
	}
	checkSnapshotStatus(t, snapshotRequest(h, http.MethodPost, "/api/accounts/b/toggle", snapshotAdmin, `{"enabled":false}`), 200)
	reopened, err := accounts.NewStore(srv.Store.Dir())
	if err != nil {
		t.Fatal(err)
	}
	srv.Store = reopened
	file := filepath.Join(reopened.Dir(), "presets.json")
	f, err := os.Open(file)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	before, err := f.Stat()
	if err != nil {
		t.Fatal(err)
	}
	retry := post(strings.Replace(body, `"b","a"`, `"a","b"`, 1))
	checkSnapshotStatus(t, retry, 200)
	if first.Body.String() != retry.Body.String() {
		t.Fatalf("receipt changed: %s", retry.Body)
	}
	for _, changed := range []string{
		strings.Replace(body, "backup", "new", 1),
		strings.Replace(body, "note", "other", 1),
		strings.Replace(body, `"b","a"`, `"a"`, 1),
	} {
		w := post(changed)
		checkSnapshotStatus(t, w, 409)
		if !strings.Contains(w.Body.String(), `"snapshot_request_conflict"`) {
			t.Fatalf("wrong conflict: %s", w.Body)
		}
	}
	fresh := strings.Replace(body, snapshotKey, strings.Repeat("a", 32), 1)
	checkSnapshotConflict(t, post(fresh))
	after, err := os.Stat(file)
	if err != nil || !os.SameFile(before, after) || len(reopened.Presets()) != 1 {
		t.Fatalf("a retry or conflict rewrote the file: %v", err)
	}
	second := readSavedSnapshot(t, post(strings.Replace(fresh, `"b","a"`, `"a"`, 1)), "a")
	if second.ID == saved.ID || len(reopened.Presets()) != 2 {
		t.Fatal("a second explicit save should create a separate preset")
	}
}

func TestSnapshotOnceConcurrentFirstWriterWins(t *testing.T) {
	srv, _ := newTestServer(t, snapshotAdmin)
	testSnapshotAccounts(t, srv.Store, accounts.Meta{ID: "a", Enabled: true})
	h := srv.Handler()
	type response struct {
		name string
		w    *httptest.ResponseRecorder
	}
	start := make(chan struct{})
	results := make(chan response, 16)
	for i := range cap(results) {
		go func() {
			name := []string{"day", "night"}[i%2]
			body := `{"request_id":"` + snapshotKey + `","name":"` + name + `","expected_account_ids":["a"]}`
			<-start
			results <- response{name, snapshotRequest(h, http.MethodPost, snapshotOnce, snapshotAdmin, body)}
		}()
	}
	close(start)
	statuses := map[string][]int{}
	for range cap(results) {
		r := <-results
		statuses[r.name] = append(statuses[r.name], r.w.Code)
		if r.w.Code == 200 {
			p := readSavedSnapshot(t, r.w, "a")
			if p.ID != "preset_"+snapshotKey || p.Name != r.name {
				t.Fatalf("inconsistent receipt: %+v", p)
			}
		}
	}
	restored, err := accounts.NewStore(srv.Store.Dir())
	if err != nil {
		t.Fatal(err)
	}
	got := restored.Presets()
	if len(got) != 1 || got[0].ID != "preset_"+snapshotKey || len(statuses[got[0].Name]) != 8 {
		t.Fatalf("wrong winning preset: %+v", got)
	}
	for name, codes := range statuses {
		want := 409
		if name == got[0].Name {
			want = 200
		}
		for _, code := range codes {
			if code != want {
				t.Fatalf("%s: expected all %d, got %v", name, want, codes)
			}
		}
	}
}

func TestCheckedSnapshotRejectsSameCountSubstitutionAndDistinguishesEmpty(t *testing.T) {
	srv, _ := newTestServer(t, snapshotAdmin)
	testSnapshotAccounts(t, srv.Store,
		accounts.Meta{ID: "original", Enabled: true},
		accounts.Meta{ID: "replacement"},
	)
	h := srv.Handler()
	post := func(path, body string) *httptest.ResponseRecorder {
		return snapshotRequest(h, http.MethodPost, path, snapshotAdmin, body)
	}
	baseline := readSavedSnapshot(t, post(snapshotCheck, `{"name":"Original","expected_account_ids":["original"]}`), "original")
	file := filepath.Join(srv.Store.Dir(), "presets.json")
	pinned, err := os.Open(file)
	if err != nil {
		t.Fatal(err)
	}
	defer pinned.Close()
	before, err := pinned.Stat()
	if err != nil {
		t.Fatal(err)
	}

	checkSnapshotStatus(t, post("/api/accounts/original/toggle", `{"enabled":false}`), http.StatusOK)
	checkSnapshotStatus(t, post("/api/accounts/replacement/toggle", `{"enabled":true}`), http.StatusOK)
	checkSnapshotConflict(t, post(snapshotCheck, `{"name":"Same count, different row","expected_account_ids":["original"]}`))
	checkSnapshotConflict(t, post(snapshotCheck, `{"name":"Too few","expected_account_ids":[]}`))
	checkSnapshotConflict(t, post(snapshotCheck, `{"name":"Too many","expected_account_ids":["original","replacement"]}`))
	after, err := os.Stat(file)
	if err != nil || !os.SameFile(before, after) || len(srv.Store.Presets()) != 1 {
		t.Fatalf("conflict replaced the preset file or inserted a row: stat %v, presets %+v", err, srv.Store.Presets())
	}

	replacement := readSavedSnapshot(t, post(snapshotCheck, `{"name":"Reviewed","expected_account_ids":["replacement"]}`), "replacement")
	checkSnapshotStatus(t, post("/api/accounts/replacement/toggle", `{"enabled":false}`), http.StatusOK)
	checkSnapshotConflict(t, post(snapshotCheck, `{"name":"Must not save","expected_account_ids":["replacement"]}`))
	empty := readSavedSnapshot(t, post(snapshotCheck, `{"name":"Empty","expected_account_ids":[]}`))

	restored, err := accounts.NewStore(srv.Store.Dir())
	if err != nil {
		t.Fatal(err)
	}
	if got := restored.Presets(); len(got) != 3 {
		t.Fatalf("unexpected restored presets: %+v", got)
	}
	for _, want := range []accounts.Preset{baseline, replacement, empty} {
		got, ok := restored.GetPreset(want.ID)
		if !ok || got.Name != want.Name || !slices.Equal(got.AccountIDs, want.AccountIDs) {
			t.Fatalf("restored %+v; expected %+v", got, want)
		}
	}
}

func TestCheckedSnapshotConcurrentGroupToggleCommitsOnlyConfirmedIDs(t *testing.T) {
	srv, _ := newTestServer(t, snapshotAdmin)
	testSnapshotAccounts(t, srv.Store,
		accounts.Meta{ID: "base", Group: "base", Enabled: true},
		accounts.Meta{ID: "peer1", Group: "peer"},
		accounts.Meta{ID: "peer2", Group: "peer"},
	)
	h := srv.Handler()
	post := func(path, body string) *httptest.ResponseRecorder {
		return snapshotRequest(h, http.MethodPost, path, snapshotAdmin, body)
	}
	const old = `{"name":"Before","expected_account_ids":["base"]}`
	const next = `{"name":"After","expected_account_ids":["peer2","peer1","base"]}`
	committed := map[string][]string{readSavedSnapshot(t, post(snapshotCheck, old), "base").ID: {"base"}}
	checkSnapshotConflict(t, post(snapshotCheck, next))
	type result struct {
		response *httptest.ResponseRecorder
		expected []string
	}
	start := make(chan struct{})
	rows := make(chan result, 12)
	toggle := make(chan *httptest.ResponseRecorder, 1)
	for i := range cap(rows) {
		go func() {
			<-start
			if i%2 == 0 {
				rows <- result{post(snapshotCheck, old), []string{"base"}}
			} else {
				rows <- result{post(snapshotCheck, next), []string{"base", "peer1", "peer2"}}
			}
		}()
	}
	go func() {
		<-start
		toggle <- post("/api/accounts/groups/peer/toggle", `{"enabled":true}`)
	}()
	close(start)
	checkSnapshotStatus(t, <-toggle, http.StatusOK)
	for range cap(rows) {
		out := <-rows
		if out.response.Code == http.StatusConflict {
			checkSnapshotConflict(t, out.response)
		} else {
			saved := readSavedSnapshot(t, out.response, out.expected...)
			if _, exists := committed[saved.ID]; exists {
				t.Fatalf("unexpected duplicate preset ID %q", saved.ID)
			}
			committed[saved.ID] = out.expected
		}
	}
	checkSnapshotConflict(t, post(snapshotCheck, old))
	latest := readSavedSnapshot(t, post(snapshotCheck, next), "base", "peer1", "peer2")
	committed[latest.ID] = latest.AccountIDs

	restored, err := accounts.NewStore(srv.Store.Dir())
	if err != nil {
		t.Fatal(err)
	}
	got := restored.Presets()
	if len(got) != len(committed) {
		t.Fatalf("saved %d records; got %d successful receipts", len(got), len(committed))
	}
	for _, preset := range got {
		if want, ok := committed[preset.ID]; !ok || !slices.Equal(preset.AccountIDs, want) {
			t.Fatalf("stored %+v did not match the confirmed set", preset)
		}
	}
}
