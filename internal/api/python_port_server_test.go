package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"aistudioapi/internal/accounts"
	"aistudioapi/internal/config"
)

func TestPythonPortPersistedPanelSessions(t *testing.T) {
	s, dir := newTestServer(t, "panel-test")
	fp := s.sessionFingerprint()
	now := time.Now().Unix()
	file := filepath.Join(dir, "web_sessions.json")
	legacy := map[string]any{"version": 1, "sessions": map[string]any{
		"synthetic-session-for-migration": map[string]any{"expires_at": float64(now+7200) + 0.875, "fingerprint": fp},
		"expired-panel-test":              map[string]any{"expires_at": now - 7, "fingerprint": fp},
		"stale-panel-test":                map[string]any{"expires_at": now + 7200, "fingerprint": "obsolete password"},
		"bad-entry":                       "invalid",
	}}
	raw, _ := json.Marshal(legacy)
	if err := os.WriteFile(file, raw, 0600); err != nil {
		t.Fatal(err)
	}
	t.Run("reads Python format and migrates only matching live sessions", func(t *testing.T) {
		s.loadSessions()
		for token, code := range map[string]int{"synthetic-session-for-migration": 204, "expired-panel-test": 401, "stale-panel-test": 401} {
			r := httptest.NewRequest("GET", "/auth/verify", nil)
			r.Header.Set("Authorization", "Bearer "+token)
			w := httptest.NewRecorder()
			s.Handler().ServeHTTP(w, r)
			if w.Code != code {
				t.Fatalf("session verification: got %d want %d", w.Code, code)
			}
		}
		saved, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		var doc persistedSessionsDoc
		if bytes.Contains(saved, []byte("synthetic-session-for-migration")) || json.Unmarshal(saved, &doc) != nil ||
			doc.Fingerprint != fp || len(doc.Tokens) != 1 || doc.Tokens[sessionTokenHash("synthetic-session-for-migration")] <= float64(now) {
			t.Fatalf("did not migrate to a password-bound, digest-only file")
		}
	})
	t.Run("keeps disk state on read failure and merges after recovery", func(t *testing.T) {
		if err := os.WriteFile(file, []byte("unreadable-document"), 0600); err != nil {
			t.Fatal(err)
		}
		s2 := &Server{Settings: s.Settings, sessionPath: file, sessions: map[string]time.Time{}}
		s2.loadSessions()
		fresh, _ := s2.issueSession()
		if !s2.validSession(fresh) {
			t.Fatal("temporary session not usable")
		}
		data, _ := os.ReadFile(file)
		if string(data) != "unreadable-document" {
			t.Fatal("unreadable store was overwritten")
		}
		if err := os.WriteFile(file, raw, 0600); err != nil {
			t.Fatal(err)
		}
		next, _ := s2.issueSession()
		s3 := &Server{Settings: s.Settings, sessionPath: file, sessions: map[string]time.Time{}}
		s3.loadSessions()
		for _, tok := range []string{"synthetic-session-for-migration", fresh, next} {
			if !s3.validSession(tok) {
				t.Fatal("missing recovered session")
			}
		}
	})
	t.Run("logout does not report a persisted revocation when storage failed", func(t *testing.T) {
		s2, dir := newTestServer(t, "test-panel")
		token, _ := s2.issueSession()
		original := s2.sessionPath
		// A regular file cannot act as the parent directory for a replacement file.
		s2.sessionPath = filepath.Join(dir, "config.yaml", "web_sessions.json")
		logout := func() int {
			w := httptest.NewRecorder()
			r := httptest.NewRequest(http.MethodDelete, "/auth/session", nil)
			r.Header.Set("Authorization", "Bearer "+token)
			s2.Handler().ServeHTTP(w, r)
			return w.Code
		}
		if code := logout(); code != 503 {
			t.Fatalf("unpersisted revocation reported HTTP %d", code)
		}
		s2.sessionPath = original
		if code := logout(); code != 204 {
			t.Fatalf("retry after storage recovery: HTTP %d", code)
		}
		s2.loadSessions()
		if s2.validSession(token) {
			t.Fatal("logout did not survive restart")
		}
	})

}

func TestPythonPortReplayLineEndingsAndIncompleteEOF(t *testing.T) {
	receipt := func(t *testing.T, chunks [][]byte, expected []string, broken bool) {
		t.Helper()
		reg := newResumeRegistry()
		defer reg.close()
		run, _ := reg.create(reg.ownerMAC("fixture"), reg.runMAC("fixture"), "", func() {}, time.Minute, nil)
		run.headersSet = true
		run.isSSE = true
		for i, chunk := range chunks {
			if !run.recordWrite(reg, chunk) && !broken {
				t.Fatalf("write %d rejected", i)
			}
		}
		run.finish(reg, time.Minute)
		if run.broken != broken {
			t.Fatalf("broken=%v want %v", run.broken, broken)
		}
		if len(run.records) != len(expected) {
			t.Fatalf("count=%d want %d", len(run.records), len(expected))
		}
		n := 0
		for i, want := range expected {
			if string(run.records[i].data) != want {
				t.Fatalf("record %d: %q, want %q", i, run.records[i].data, want)
			}
			n += len(want)
		}
		if run.bytes != n || reg.bytes != n {
			t.Fatalf("reservation %d/%d want %d", run.bytes, reg.bytes, n)
		}
	}
	records := []string{": ping\r\n\r\n", "event: ping\rdata: {}\r\r", "data\r\n\r", "data: 连续✨\r\ndata: [DONE]\n\n", "event: ignore\n\n", "data: last\r\r"}
	want := []string{records[1], records[2], records[3], records[5]}
	wire := []byte(strings.Join(records, ""))
	for cut := 0; cut <= len(wire); cut++ {
		receipt(t, [][]byte{wire[:cut], wire[cut:]}, want, false)
	}
	pieces := make([][]byte, len(wire))
	for i := range wire {
		pieces[i] = wire[i : i+1]
	}
	receipt(t, pieces, want, false)
	receipt(t, [][]byte{[]byte("data: first\n\ndata: incomplete")}, nil, true)
	receipt(t, [][]byte{[]byte("data: first\n\nid: change\r\r")}, nil, true)
}

func TestPythonPortNavigationAndReadOnlyMethods(t *testing.T) {
	s, _ := newTestServer(t, "panel-test")
	for _, tt := range []struct {
		method, path, accept string
		want                 int
	}{
		{"GET", "/dashboard", "text/html", 200}, {"GET", "/made-up-endpoint", "application/json", 404},
		{"POST", "/dashboard", "text/html", 404}, {"GET", "/api/accounts/active", "text/html", 401},
		{"POST", "/healthz", "application/json", 405}, {"POST", "/auth/check", "application/json", 405},
		{"POST", "/auth/verify", "application/json", 405},
	} {
		r := httptest.NewRequest(tt.method, tt.path, nil)
		r.Header.Set("Accept", tt.accept)
		w := httptest.NewRecorder()
		s.Handler().ServeHTTP(w, r)
		if w.Code != tt.want {
			t.Errorf("%s %s [%s]: got %d want %d", tt.method, tt.path, tt.accept, w.Code, tt.want)
		}
		if tt.want == http.StatusMethodNotAllowed && w.Header().Get("Allow") == "" {
			t.Errorf("missing Allow for %s", tt.path)
		}
	}
}

func TestPythonPortLiveIncompleteReplayHasNoSuccessfulEOF(t *testing.T) {
	s, _ := newTestServer(t, "test-panel")
	defer s.StartShutdown()
	const key = "36000000-0000-4000-8000-000000000022"
	reg := s.resumes
	run, _ := reg.create(reg.ownerMAC("sk-test-key"), reg.runMAC(key), "", nil, time.Minute, nil)
	run.headersSet = true
	run.isSSE = true
	if !run.recordWrite(reg, []byte("data: first\n\ndata: unfinished")) {
		t.Fatal("unable to stage local frames")
	}
	server := httptest.NewServer(s.Handler())
	defer server.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	r, _ := http.NewRequestWithContext(ctx, http.MethodGet, server.URL+"/v1/request-resume", nil)
	r.Header.Set("Authorization", "Bearer sk-test-key")
	r.Header.Set("X-AIStudio-Run-Key", key)
	response, err := server.Client().Do(r)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	if response.StatusCode != 200 {
		t.Fatalf("status %d", response.StatusCode)
	}
	wire := make([]byte, len("data: first\n\n"))
	if _, err := io.ReadFull(response.Body, wire); err != nil || string(wire) != "data: first\n\n" {
		t.Fatalf("initial wire %q, err=%v", wire, err)
	}
	run.finish(reg, time.Minute)
	if _, err := io.ReadAll(response.Body); !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("incomplete replay must not return clean EOF: %v", err)
	}
}

func TestPythonPortMasksSmallKeysAndKeepsUTF8(t *testing.T) {
	for input, want := range map[string]string{"": "", "x": "***", "abcdefghi": "***", "abcdefghij": "***", "完整多字节测试": "***", "甲乙丙丁戊己庚辛壬癸子丑": "甲乙***子丑", "abcdefghijklmnop": "abcdef***mnop"} {
		if got := maskAPIKey(input); got != want {
			t.Errorf("mask length %d = %q; want %q", len([]rune(input)), got, want)
		}
	}
}

func TestPythonPortPanelModesAndLimiterBudget(t *testing.T) {
	s, dir := newTestServer(t, "")
	s.Settings.AllowNoAuth = false
	if err := os.WriteFile(filepath.Join(dir, "config.yaml"), []byte("{}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	config.Invalidate()
	h := s.Handler()
	readMode := func(want string, enabled bool) {
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest("GET", "/auth/check", nil))
		var doc struct {
			Mode    string
			Enabled bool `json:"auth_enabled"`
		}
		if json.Unmarshal(w.Body.Bytes(), &doc) != nil || doc.Mode != want || doc.Enabled != enabled {
			t.Fatalf("auth check: %s", w.Body)
		}
	}
	readMode("unconfigured", true)
	s.Settings.AllowNoAuth = true
	readMode("open", false)
	if err := os.WriteFile(filepath.Join(dir, "config.yaml"), []byte("api_keys: [synthetic-panel-key]\n"), 0600); err != nil {
		t.Fatal(err)
	}
	config.Invalidate()
	readMode("api_key", true)
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest("POST", "/auth/session", strings.NewReader(`{"password":"synthetic-panel-key"}`)))
	var login map[string]any
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &login) != nil || login["mode"] != "api_key" || login["expires_at"] != nil {
		t.Fatal("key-only mode must not pretend to expire a long-lived API key")
	}
	var fixture = httptest.NewRequest("GET", "/", nil)
	for i := 0; i <= authFailureThreshold+3; i++ {
		if got := s.beginAuthAttempt(fixture); got != (i < authFailureThreshold) {
			t.Fatalf("incorrect window admission at attempt %d", i+1)
		}
	}
	window := s.authFailures[clientIP(fixture)].Value.(*authFailureHistory)
	if len(window.hits) > authFailureThreshold+1 {
		t.Fatal("failure history unbounded")
	}
	s.clearAuthFailures(fixture)
	if s.authOrder.Len() != 0 || len(s.authFailures) != 0 {
		t.Fatal("cleared client still registered")
	}
}

func TestPythonPortPresetCreationKeepsServerOwnedMetadata(t *testing.T) {
	s, _ := newTestServer(t, "panel-test")
	h := s.Handler()
	create := func(path, body string) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		r := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
		r.Header.Set("Authorization", "Bearer panel-test")
		h.ServeHTTP(w, r)
		return w
	}
	if w := create("/api/accounts/presets", "{}"); w.Code != http.StatusBadRequest {
		t.Fatalf("missing name accepted (%d)", w.Code)
	}
	w := create("/api/accounts/presets", `{"name":" Original ","description":" fixture "}`)
	var first accounts.Preset
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &first) != nil || first.Name != "Original" || first.Description != "fixture" {
		t.Fatalf("first: %d %#v", w.Code, first)
	}
	body, _ := json.Marshal(map[string]any{"id": first.ID, "created_at": "copied", "is_system": true, "name": "Copy"})
	w = create("/api/accounts/presets", string(body))
	var second accounts.Preset
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &second) != nil || second.ID == first.ID || second.IsSystem || second.CreatedAt == "copied" {
		t.Fatal("copied client metadata altered preset identity or flags")
	}
	if saved, ok := s.Store.GetPreset(first.ID); !ok || saved.Name != "Original" {
		t.Fatal("creating a copy changed the original")
	}
	w = create("/api/accounts/presets/snapshot", `{"name":"  "}`)
	var snap accounts.Preset
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &snap) != nil || snap.Name != "自定义快照方案" {
		t.Fatalf("snapshot: %d, %s", w.Code, w.Body)
	}
}

func TestPythonPortTerminalRecordsUseSSELineEndings(t *testing.T) {
	for _, end := range []string{"\r\r", "\r\n\r", "\r\n\n", "\n\r\n", "\r\n\r\n", "\n\n"} {
		if !isResumeTerminal("openai", true, []byte("data: [DONE]"+end)) {
			t.Errorf("valid terminal not recognized for %q", end)
		}
	}
	for _, end := range []string{"", "\n", "\r", "\r\n"} {
		if isResumeTerminal("openai", true, []byte("data: [DONE]"+end)) {
			t.Errorf("incomplete terminal recognized for %q", end)
		}
	}
}
