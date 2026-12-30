package api

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime/debug"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"aistudioapi/internal/accounts"
	"aistudioapi/internal/config"
)

const (
	updateHost    = "example.onrender.com"
	updateOrigin  = "https://" + updateHost
	updateService = "srv-example12345"
	updateOld     = "1111111111111111111111111111111111111111"
	updateNew     = "2222222222222222222222222222222222222222"
	testGH        = "github_test_token_not_real"
	testRender    = "render_test_key_not_real"
)

type mockUpdate struct {
	t             *testing.T
	server        *Server
	session       string
	calls, writes atomic.Int32
	fault         string
	once, release chan struct{}
}

func updateFixture(t *testing.T) *mockUpdate {
	t.Helper()
	s, dir := newTestServer(t, "admin-test")
	t.Cleanup(s.StartShutdown)
	for k, v := range map[string]string{
		"RENDER": "true", "RENDER_GIT_REPO_SLUG": upstreamRepo, "RENDER_GIT_BRANCH": "main",
		"RENDER_GIT_COMMIT": updateOld, "RENDER_SERVICE_ID": updateService, "RENDER_EXTERNAL_HOSTNAME": updateHost,
		"IS_PULL_REQUEST": "false", "AISTUDIO_UPDATE_STATELESS": "1", "AISTUDIO_UPDATE_RENDER_SERVICE_ID": updateService,
	} {
		t.Setenv(k, v)
	}
	defaults, err := os.ReadFile("../config/defaults.yaml")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(config.ConfigFileResolution(), defaults, 0600); err != nil {
		t.Fatal(err)
	}
	s.Settings.RequestHistory = false
	secrets := t.TempDir()
	if err := os.WriteFile(filepath.Join(secrets, "aistudio-render-key"), []byte(testRender), 0600); err != nil {
		t.Fatal(err)
	}
	s.updates = newUpdateManager(dir, secrets, false)
	s.updates.info.installedBuild = installedBuild{Mode: "render", Source: "render", Platform: "linux/amd64", Commit: updateOld}
	f := &mockUpdate{t: t, server: s}
	s.updates.client.Transport = f
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, httptest.NewRequest("POST", "/auth/session", strings.NewReader(`{"password":"admin-test"}`)))
	var data struct{ Token string }
	if rec.Code != 200 || json.Unmarshal(rec.Body.Bytes(), &data) != nil || data.Token == "" {
		t.Fatal("session exchange failed")
	}
	f.session = data.Token
	return f
}

func (f *mockUpdate) request(path, body, origin, token string) *httptest.ResponseRecorder {
	method := "POST"
	if path == "" {
		method = "GET"
	}
	return f.admin(method, "/api/updates"+path, strings.NewReader(body), origin, token)
}

func (f *mockUpdate) admin(method, path string, body io.Reader, origin, token string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, updateOrigin+path, body)
	req.Header.Set("Content-Type", "application/json")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	if origin != "" {
		req.Header.Set("Origin", origin)
	}
	rec := httptest.NewRecorder()
	f.server.Handler().ServeHTTP(rec, req)
	if strings.Contains(rec.Body.String(), testGH) || strings.Contains(rec.Body.String(), testRender) {
		f.t.Error("credential exposed")
	}
	return rec
}

func (f *mockUpdate) do(path, body string, want int) string {
	f.t.Helper()
	rec := f.request(path, body, updateOrigin, f.session)
	if rec.Code != want {
		f.t.Errorf("%s: status %d want %d: %s", path, rec.Code, want, rec.Body.String())
	}
	return rec.Body.String()
}

func (f *mockUpdate) RoundTrip(r *http.Request) (*http.Response, error) {
	f.calls.Add(1)
	u := r.URL
	if u.Scheme != "https" || u.User != nil || strings.Contains(u.String(), testGH) || strings.Contains(u.String(), testRender) {
		f.t.Error("unsafe URL")
	}
	token := ""
	switch u.Host {
	case "api.github.com":
		if f.server.updates.info.TokenSet {
			token = "Bearer " + testGH
		}
		if !strings.HasPrefix(u.Path, "/repos/"+upstreamRepo+"/") || r.Method != "GET" {
			f.t.Error("unexpected GitHub request")
		}
	case "api.render.com":
		token = "Bearer " + testRender
		if !strings.HasPrefix(u.Path, "/v1/services/"+updateService) {
			f.t.Error("unexpected service")
		}
	default:
		f.t.Error("cross-origin request")
	}
	if r.Header.Get("Authorization") != token {
		f.t.Error("wrong credential destination")
	}
	status, body := 200, ""
	headers := make(http.Header)
	switch {
	case strings.HasSuffix(u.Path, "/branches/main"):
		headers.Set("ETag", `"branch"`)
		body = `{"name":"main","commit":{"sha":"` + updateNew + `"}}`
		switch f.fault {
		case "304":
			if r.Header.Get("If-None-Match") != `"branch"` {
				f.t.Error("missing conditional fetch")
			}
			status = 304
		case "changed":
			body = strings.ReplaceAll(body, updateNew, updateOld)
		case "native-no-main":
			status = 503
		case "bad-sha":
			body = strings.ReplaceAll(body, updateNew, "invalid")
		case "redirect":
			status = 307
			headers.Set("Location", "https://elsewhere.invalid/")
		case "rate":
			status = 429
			body = testGH
		case "invalid-token":
			status = 401
			body = testGH
		case "offline":
			return nil, errors.New(testGH)
		}
	case strings.HasSuffix(u.Path, "/releases/latest"):
		switch f.fault {
		case "no-release":
			status = 404
		case "uncached-release":
			status = 304
		}
		body = `{"tag_name":"v1.0.0","assets":[{"browser_download_url":"https://elsewhere.invalid/"}]}`
	case strings.HasSuffix(u.Path, "/compare/"+updateOld+"..."+updateNew):
		body = `{"status":"ahead","ahead_by":3,"behind_by":0,"merge_base_commit":{"sha":"` + updateOld + `"}}`
		if f.fault == "diverged" {
			body = strings.ReplaceAll(body, "ahead", "diverged")
		}
	case strings.HasSuffix(u.Path, "/actions/workflows/native-gateway.yml/runs"):
		if u.Query().Get("head_sha") != updateNew || u.Query().Get("event") != "push" || u.Query().Get("branch") != "main" {
			f.t.Fatal("native branch binding")
		}
		repo := `{"full_name":"zhu748/aistudio-api","id":1486114678,"owner":{"id":212748551}}`
		body = `{"workflow_runs":[{"id":81,"run_number":2,"run_attempt":1,"head_branch":"main","head_sha":"` + updateNew + `","event":"push","status":"completed","conclusion":"success","path":".github/workflows/native-gateway.yml","repository":` + repo + `,"head_repository":` + repo + `}]}`
		switch f.fault {
		case "working":
			body = strings.ReplaceAll(body, "completed", "in_progress")
		case "bad-workflow":
			body = strings.ReplaceAll(body, "native-gateway.yml", "other.yml")
		case "fork":
			body = strings.ReplaceAll(body, "1486114678", "123")
		case "wrong-head":
			body = strings.ReplaceAll(body, updateNew, updateOld)
		}
	case strings.HasSuffix(u.Path, "/actions/runs/81/attempts/1/jobs"):
		var jobs []map[string]any
		for _, name := range []string{"Build and test native gateways", "Publish native amd64", "Publish native arm64"} {
			jobs = append(jobs, map[string]any{"run_id": 81, "run_attempt": 1, "head_sha": updateNew, "name": name, "status": "completed", "conclusion": "success"})
		}
		if f.fault == "missing-job" {
			jobs = jobs[1:]
		}
		if f.fault == "wrong-attempt" {
			jobs[1]["run_attempt"] = 3
		}
		b, _ := json.Marshal(map[string]any{"jobs": jobs})
		body = string(b)
	case strings.HasSuffix(u.Path, "/actions/workflows/docker-image.yml/runs"):
		if u.Query().Get("head_sha") != updateNew || u.Query().Get("branch") != "main" || u.Query().Get("event") != "push" {
			f.t.Error("not bound to target")
		}
		body = `{"workflow_runs":[{"id":42,"run_attempt":2,"path":".github/workflows/docker-image.yml","head_branch":"main","head_sha":"` + updateNew + `","event":"push","status":"completed","conclusion":"success","repository":{"full_name":"zhu748/aistudio-api"},"head_repository":{"full_name":"zhu748/aistudio-api"}}]}`
		if f.fault == "fork" {
			body = strings.ReplaceAll(body, upstreamRepo, "other/fork")
		}
		if f.fault == "wrong-path" {
			body = strings.ReplaceAll(body, "docker-image.yml", "another.yml")
		}
	case strings.HasSuffix(u.Path, "/actions/runs/42/attempts/2/jobs"):
		var jobs []map[string]any
		for _, name := range []string{"Build Linux amd64", "Build Linux arm64", "Release Quality / Verify Release Commit", "Publish Verified Docker Image"} {
			jobs = append(jobs, map[string]any{"run_id": 42, "name": name, "head_sha": updateNew, "status": "completed", "conclusion": "success"})
		}
		if f.fault == "skipped" {
			jobs[3]["conclusion"] = "skipped"
		}
		if f.fault == "missing" {
			jobs = jobs[1:]
		}
		b, _ := json.Marshal(map[string]any{"jobs": jobs})
		body = string(b)
	case u.Path == "/v1/services/"+updateService:
		body = `{"id":"` + updateService + `","type":"web_service","suspended":"not_suspended","repo":"https://github.com/zhu748/aistudio-api","branch":"main","autoDeploy":"no","autoDeployTrigger":"off","serviceDetails":{"runtime":"docker","healthCheckPath":"/healthz","numInstances":1,"url":"` + updateOrigin + `","envSpecificDetails":{"dockerfilePath":"./Dockerfile","dockerContext":"."}}}`
		switch f.fault {
		case "disk":
			body = strings.ReplaceAll(body, `"runtime"`, `"disk":{},"runtime"`)
		case "scaled":
			body = strings.ReplaceAll(body, `"numInstances":1`, `"numInstances":2`)
		case "auto":
			body = strings.ReplaceAll(body, `"off"`, `"commit"`)
		case "repo":
			body = strings.ReplaceAll(body, upstreamRepo, "other/fork")
		case "health":
			body = strings.ReplaceAll(body, "/healthz", "/")
		case "service":
			body = strings.ReplaceAll(body, updateService, "srv-other")
		}
	case u.Path == "/v1/services/"+updateService+"/deploys" && r.Method == "GET":
		body = `[{"deploy":{"id":"dep-previous123","status":"live","commit":{"id":"` + updateOld + `"}}}]`
		if f.fault == "busy" {
			body = strings.Replace(body, "[", `[{"deploy":{"status":"queued"}},`, 1)
		}
		if f.fault == "switched" {
			body = strings.NewReplacer(updateOld, updateNew, "previous123", "updated1234").Replace(body)
		}
	case u.Path == "/v1/services/"+updateService+"/deploys" && r.Method == "POST":
		f.writes.Add(1)
		data, _ := io.ReadAll(r.Body)
		if string(data) != `{"commitId":"`+updateNew+`"}` || u.RawQuery != "" {
			f.t.Error("not an exact commit deployment")
		}
		if f.once != nil {
			close(f.once)
			<-f.release
		}
		status = 201
		body = `{"id":"dep-updated1234","commit":{"id":"` + updateNew + `"}}`
		switch f.fault {
		case "timeout":
			return nil, errors.New(testRender)
		case "queued":
			status = 202
			body = ""
		case "no-receipt":
			body = "{}"
		case "rejected":
			status = 403
			body = testRender
		}
	case u.Path == "/v1/services/"+updateService+"/deploys/dep-updated1234":
		body = `{"id":"dep-updated1234","status":"build_failed","commit":{"id":"` + updateNew + `"}}`
	default:
		f.t.Error("unexpected external path")
		status = 404
	}
	return &http.Response{StatusCode: status, Header: headers, Body: io.NopCloser(strings.NewReader(body)), Request: r}, nil
}

func (f *mockUpdate) prepare() string {
	f.t.Helper()
	data := f.do("/check", "{}", 200)
	var out struct{ Check updateCheck }
	if json.Unmarshal([]byte(data), &out) != nil || out.Check.Confirmation == "" || out.Check.Head != updateNew || out.Check.RunID != 42 {
		f.t.Fatalf("not eligible: %s", data)
	}
	return fmt.Sprintf(`{"target":"%s","confirmation":"%s","accept_ephemeral":true}`, out.Check.Head, out.Check.Confirmation)
}

func TestUpdateEntryAndCutover(t *testing.T) {
	f := updateFixture(t)
	f.do("", "", 200)
	if f.calls.Load() != 0 {
		t.Fatal("passive visit contacted a remote")
	}
	if !strings.Contains(f.do("/token", fmt.Sprintf(`{"revision":"%s","token":"%s"}`, f.server.updates.info.Revision, testGH), 200), `"token_set":true`) {
		t.Fatal("masked token not set")
	}
	body := f.prepare()
	n := f.calls.Load()
	f.do("/check", "{}", 200)
	if f.calls.Load() != n {
		t.Fatal("cache missed")
	}
	f.do("/apply", strings.Replace(body, updateNew, updateOld, 1), 409)
	f.do("/apply", strings.Replace(body, "true", "false", 1), 409)
	f.fault = "304"
	f.once, f.release = make(chan struct{}), make(chan struct{})
	done := make(chan string, 1)
	go func() { done <- f.do("/apply", body, 202) }()
	select {
	case <-f.once:
	case <-time.After(3 * time.Second):
		t.Fatal("no POST")
	}
	if strings.Contains(f.do("/apply", body, 409), "update_not_submitted") {
		t.Error("a concurrent submission may be in progress")
	}
	for _, tc := range []struct {
		method, path, body string
		want               int
	}{
		{"GET", "/healthz", "", 200},
		{"GET", "/api/accounts/presets/list", "", 200},
		{"PUT", "/config/logging", `{"level":"WARN"}`, 409},
		{"POST", "/api/accounts/presets", `{"name":"local"}`, 409},
		{"POST", "/v1/chat/completions", "{}", 503},
		{"POST", "/v1/messages/count_tokens", "{}", 503},
	} {
		token := f.session
		if strings.HasPrefix(tc.path, "/v1/") {
			token = "admin-test"
		}
		res := f.admin(tc.method, tc.path, strings.NewReader(tc.body), updateOrigin, token)
		if res.Code != tc.want {
			t.Errorf("during deployment %s: status %d, want %d", tc.path, res.Code, tc.want)
		}
	}
	close(f.release)
	if !strings.Contains(<-done, `"state":"submitted"`) {
		t.Fatal("missing receipt")
	}
	if strings.Contains(f.do("/apply", body, 409), "update_not_submitted") {
		t.Error("the deployment is already pending")
	}
	if f.admin("POST", "/v1/chat/completions", strings.NewReader("{}"), updateOrigin, "admin-test").Code != 400 {
		t.Error("model admission remained paused after the POST")
	}
	if f.writes.Load() != 1 {
		t.Fatal("duplicate deployment")
	}
	for range 2 {
		if !strings.Contains(f.do("/status", "{}", 200), `"state":"failed"`) || f.server.updates.info.Pending != nil {
			t.Fatal("failure not observed on repeated status poll")
		}
	}
	f.prepare() // A failed attempt must not block a new, explicitly confirmed check.
	f.fault = "switched"
	f.server.updates.info.Commit = updateNew
	t.Setenv("RENDER_GIT_COMMIT", updateNew)
	result := f.do("/status", "{}", 200)
	if !strings.Contains(result, `"live":"`+updateNew+`"`) || !strings.Contains(result, `"current":"`+updateNew+`"`) {
		t.Fatal("missing live version")
	}
}

func TestUpdateRejectsUnsafeApply(t *testing.T) {
	for _, fault := range []string{"offline", "changed", "bad-sha", "diverged", "fork", "wrong-path", "missing", "skipped", "disk", "scaled", "repo", "health", "service", "auto", "busy", "expired", "stateful", "local-config", "stored-preset", "platform", "credential", "active"} {
		t.Run(fault, func(t *testing.T) {
			f := updateFixture(t)
			body := f.prepare()
			f.fault = fault
			switch fault {
			case "expired":
				f.server.updates.info.Check.CheckedAt = time.Now().Add(-3 * time.Minute)
			case "stateful":
				f.server.Settings.RequestHistory = true
			case "platform":
				f.server.updates.info.Platform = "windows/amd64"
			case "credential":
				f.server.updates.renderKey = ""
			case "active":
				f.server.active = 1
			case "stored-preset":
				if err := f.server.Store.SavePreset(accounts.Preset{Name: "Local preset"}); err != nil {
					t.Fatal(err)
				}
			case "local-config":
				if err := os.WriteFile(config.ConfigFileResolution(), []byte("local: true"), 0600); err != nil {
					t.Fatal(err)
				}
			}
			if !strings.Contains(f.do("/apply", body, 409), `"code":"update_not_submitted"`) {
				t.Error("missing definitive rejection")
			}
			if f.writes.Load() != 0 {
				t.Fatal("unsafe apply")
			}
		})
	}
}

func TestUpdateAmbiguousResults(t *testing.T) {
	for _, fault := range []string{"queued", "timeout", "no-receipt", "rejected"} {
		t.Run(fault, func(t *testing.T) {
			f := updateFixture(t)
			body := f.prepare()
			f.fault = fault
			if fault == "rejected" {
				f.do("/apply", body, 409)
				return
			}
			rec := f.do("/apply", body, 202)
			if !strings.Contains(rec, "uncertain") && !strings.Contains(rec, "queued") {
				t.Fatal("misreported result")
			}
			f.do("/apply", body, 409)
			if f.writes.Load() != 1 {
				t.Fatal("unsafe retry")
			}
		})
	}
}

func TestUpdateAuthorizationAndVersionChecks(t *testing.T) {
	f := updateFixture(t)
	for _, origin := range []string{"", "null", "https://other.invalid", updateOrigin + "/", "http://" + updateHost} {
		if f.request("/check", "{}", origin, f.session).Code != 403 {
			t.Fatal("origin allowed")
		}
	}
	for _, tok := range []string{"", "sk-test-key"} {
		if f.request("/check", "{}", updateOrigin, tok).Code != 401 {
			t.Fatal("unauthorized")
		}
	}
	f.do("/apply", `{"url":"https://other.invalid"}`, 400)
	f.do("/token", `{"revision":"stale","token":"foo"}`, 409)
	if f.calls.Load() != 0 {
		t.Fatal("made external request")
	}
	for _, mode := range []string{"docker", "standalone"} {
		f.server.updates.info.Mode = mode
		for _, fault := range []string{"redirect", "rate", "invalid-token", "offline", "bad-sha", "no-release", ""} {
			f.fault = fault
			f.server.updates.info.Check = nil
			f.server.updates.githubRetry = time.Time{}
			out := f.do("/check", "{}", 200)
			c := f.server.updates.info.Check
			if c.Reason == "" || c.Confirmation != "" || strings.Contains(out, "elsewhere") || (fault == "" || fault == "no-release") != (c.Head == updateNew) {
				t.Errorf("bad check %s: %s", fault, out)
			}
		}
	}
	f.server.Settings.WebPassword = ""
	f.server.Settings.AllowNoAuth = true
	if f.request("/check", "{}", updateOrigin, "").Code != 403 {
		t.Fatal("open mode allowed")
	}
}

func TestUpdateTokenStorage(t *testing.T) {
	dir, secrets := t.TempDir(), t.TempDir()
	cred := loadGithubCredential(dir, secrets, false)
	if !cred.set(testGH) || cred.source != "memory" || loadGithubCredential(dir, secrets, false).value != "" {
		t.Fatal("unexpected persistence")
	}
	key := filepath.Join(secrets, "aistudio-update-key")
	if err := os.WriteFile(key, []byte(strings.Repeat("01", 32)), 0600); err != nil {
		t.Fatal(err)
	}
	cred = loadGithubCredential(dir, secrets, false)
	if !cred.set(testGH) || cred.source != "sealed" {
		t.Fatal("encrypted write failed")
	}
	raw, err := os.ReadFile(cred.path)
	if err != nil || strings.Contains(string(raw), testGH) || loadGithubCredential(dir, secrets, false).value != testGH {
		t.Fatal("encrypted round trip failed")
	}
	if err := os.WriteFile(key, []byte(strings.Repeat("02", 32)), 0600); err != nil {
		t.Fatal(err)
	}
	bad := loadGithubCredential(dir, secrets, false)
	if bad.source != "unavailable" || bad.set(testGH) {
		t.Fatal("wrong key allowed")
	}
	if !cred.set("") {
		t.Fatal("failed to clear")
	}
	if err := os.WriteFile(filepath.Join(secrets, "aistudio-github-token"), []byte(testGH), 0600); err != nil {
		t.Fatal(err)
	}
	managed := loadGithubCredential(dir, secrets, true)
	if managed.source != "managed" || managed.set("") {
		t.Fatal("overwrote deployment secret")
	}
}

func TestUpdateBackoffAndReadOnlyCases(t *testing.T) {
	f := updateFixture(t)
	f.fault = "rate"
	f.do("/check", "{}", 200)
	if f.calls.Load() != 1 || f.server.updates.info.Check.Reason != githubRateLimit {
		t.Fatal("rate limit not honored")
	}
	f.server.updates.info.Check = nil
	f.do("/check", "{}", 200)
	if f.calls.Load() != 1 {
		t.Fatal("retried before cooldown")
	}
	f.server.updates.githubRetry = time.Time{}
	f.fault = ""
	for _, build := range []installedBuild{
		{Mode: "render", Source: "render", Platform: "linux/amd64", Commit: updateNew},
		{Mode: "standalone", Modified: true, Commit: updateOld},
		{Mode: "docker", Source: "unknown"},
	} {
		f.server.updates.info.Check = nil
		f.server.updates.info.installedBuild = build
		f.do("/check", "{}", 200)
		if c := f.server.updates.info.Check; c.Confirmation != "" || c.Head != updateNew || c.Reason == "" {
			t.Fatal("unsafe revision was eligible or hidden")
		}
	}
}

func TestUpdateBuildIdentity(t *testing.T) {
	t.Setenv("RENDER", "")
	t.Setenv("AISTUDIO_DISTRIBUTION", "")
	t.Setenv("AISTUDIO_IMAGE_REVISION", updateOld)
	info := &debug.BuildInfo{Settings: []debug.BuildSetting{
		{Key: "vcs.revision", Value: updateNew},
		{Key: "vcs.modified", Value: "true"},
	}}
	check := func(info *debug.BuildInfo, baked, source, sha string) {
		t.Helper()
		b := identifyBuild(info, baked)
		if b.Source != source || b.Commit != sha || b.Modified != (info != nil) {
			t.Fatalf("unexpected build identity: %+v", b)
		}
	}
	check(nil, "", "unknown", "")
	check(info, "", "vcs", updateNew)
	t.Setenv("AISTUDIO_DISTRIBUTION", "docker")
	check(nil, "", "declared", updateOld)
	check(nil, updateNew, "image", updateNew)
	check(info, updateNew, "image", updateNew)
	check(info, updateOld, "conflict", "")
	for _, bad := range []string{"short", strings.Repeat("A", 40), updateOld + "f", updateNew + "\n", "invalid"} {
		check(nil, bad, "conflict", "")
	}
	t.Setenv("RENDER", "true")
	t.Setenv("RENDER_GIT_COMMIT", "")
	check(nil, "", "unknown", "")
	check(nil, updateNew, "image", updateNew)
	t.Setenv("RENDER_GIT_COMMIT", updateNew)
	check(nil, "", "render", updateNew)
	check(nil, updateNew, "render", updateNew)
	check(info, updateOld, "conflict", "")
	check(nil, updateOld, "conflict", "")
	t.Setenv("RENDER_GIT_COMMIT", "main")
	check(nil, updateNew, "conflict", "")
}

func TestUpdateLocalEditsPreventReplacement(t *testing.T) {
	for _, tc := range []struct{ method, path, body string }{
		{"POST", "/api/accounts/presets", `{"name":"local"}`},
		{"PUT", "/accounts/env_user", `{"name":"renamed"}`},
		{"POST", "/api/accounts/env_user/toggle", `{"enabled":false}`},
	} {
		t.Run(strings.TrimPrefix(tc.path, "/"), func(t *testing.T) {
			f := updateFixture(t)
			if err := f.server.Store.Create(accounts.Meta{ID: "env_user", Name: "Env Account 1", Source: "environment", Enabled: true}, nil); err != nil {
				t.Fatal(err)
			}
			body := f.prepare()
			if res := f.admin(tc.method, tc.path, strings.NewReader(tc.body), updateOrigin, f.session); res.Code != 200 {
				t.Fatal("local edit failed", res.Code)
			}
			f.do("/apply", body, 409)
			f.do("/check", "{}", 200)
			if f.writes.Load() != 0 || f.server.updates.info.Check.Confirmation != "" {
				t.Error("did not preserve local edits")
			}
		})
	}
}

// Simulate an overlapping, authorized UI action after the handler has
// accepted headers but before the body finishes uploading.
type onUpdateRead struct {
	io.Reader
	onRead func()
}

func (b *onUpdateRead) Read(p []byte) (int, error) {
	if b.onRead != nil {
		b.onRead()
		b.onRead = nil
	}
	return b.Reader.Read(p)
}

func TestUpdateConcurrentEdit(t *testing.T) {
	f := updateFixture(t)
	body := f.prepare()
	delayed := &onUpdateRead{Reader: strings.NewReader("{}"), onRead: func() {
		f.do("/apply", body, 409)
	}}
	if f.admin("POST", "/accounts/presets", delayed, updateOrigin, f.session).Code != 400 || f.writes.Load() != 0 {
		t.Fatal("deployment overlapped a pending edit")
	}
	f.prepare() // A rejected edit alone does not permanently block deployment.
}

func TestUpdateTokenSaveAfterLogout(t *testing.T) {
	f := updateFixture(t)
	pendingToken := &onUpdateRead{Reader: strings.NewReader(fmt.Sprintf(`{"revision":"%s","token":"%s"}`, f.server.updates.info.Revision, testGH)), onRead: func() {
		if f.admin("DELETE", "/auth/session", nil, updateOrigin, f.session).Code != 204 {
			t.Fatal("logout failed")
		}
	}}
	if f.admin("POST", "/api/updates/token", pendingToken, updateOrigin, f.session).Code != 403 || f.server.updates.info.TokenSet {
		t.Fatal("credential accepted after logout")
	}
}

func TestUpdateReleaseNeedsCachedValue(t *testing.T) {
	f := updateFixture(t)
	f.fault = "uncached-release"
	f.do("/check", "{}", 200)
	if c := f.server.updates.info.Check; c.ReleaseError == "" || c.Release != "" {
		t.Fatal("uncached 304 was not reported as a release metadata error")
	}
}

func TestUpdateCheckBodyContract(t *testing.T) {
	f := updateFixture(t)
	for _, body := range []string{
		"null", "[]", "{} {}", `{"unknown":false}`, `{"accept-restart":false}`, `{"acceptrestart":false}`,
		`{"target":"\uD800"}`, `{"target":"\uDC00"}`, "{\"target\":\"\xff\"}",
		"{}" + strings.Repeat(" ", 4095),
	} {
		f.do("/check", body, 400)
	}
	if f.calls.Load() != 0 {
		t.Fatalf("invalid body reached update transport %d times", f.calls.Load())
	}
	for _, body := range []string{`{"TARGET":"\uD83D\uDE00","ACCEPT_RESTART":false}`, "{}" + strings.Repeat(" ", 4094)} {
		f.do("/check", body, 200)
	}
}
