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
)

func TestPythonPortClaudeCountHttpContract(t *testing.T) {
	s, _ := newTestServer(t, "")
	h := s.Handler()
	var cases []struct {
		Name        string
		Body        json.RawMessage
		Status      int
		InputTokens int `json:"input_tokens"`
	}
	b, err := os.ReadFile("testdata/claude_count_http.json")
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(b, &cases); err != nil {
		t.Fatal(err)
	}
	for _, tc := range cases {
		t.Run(tc.Name, func(t *testing.T) {
			r := httptest.NewRequest(http.MethodPost, "/v1/messages/count_tokens", bytes.NewReader(tc.Body))
			r.Header.Set("Authorization", "Bearer sk-test-key")
			r.Header.Set("Content-Type", "application/json")
			w := httptest.NewRecorder()
			h.ServeHTTP(w, r)
			var result struct {
				InputTokens int    `json:"input_tokens"`
				Type        string `json:"type"`
				Error       struct {
					Type string `json:"type"`
				}
			}
			if err := json.Unmarshal(w.Body.Bytes(), &result); err != nil || w.Code != tc.Status || result.InputTokens != tc.InputTokens {
				t.Fatalf("want HTTP %d/%d tokens, got HTTP %d: %s (%v)", tc.Status, tc.InputTokens, w.Code, w.Body, err)
			}
			if w.Code == 400 && (result.Type != "error" || result.Error.Type != "invalid_request_error") {
				t.Fatalf("non-Claude validation error: %s", w.Body)
			}
		})
	}
}

func TestPythonPortRootIndexAndMissingAssetsFallback(t *testing.T) {
	s, _ := newTestServer(t, "admin-fixture")
	h := s.Handler()
	for _, accept := range []string{"*/*", "application/json", "text/html", "text/html, application/json", ""} {
		for _, path := range []string{"/", "/healthz", "/api/unknown"} {
			r := httptest.NewRequest(http.MethodGet, path, nil)
			r.Header.Set("Accept", accept)
			w := httptest.NewRecorder()
			h.ServeHTTP(w, r)
			if path == "/" && (w.Code != 200 || !strings.Contains(w.Header().Get("Content-Type"), "text/html") ||
				!strings.Contains(w.Body.String(), "SPA") || !strings.Contains(w.Header().Get("Cache-Control"), "no-store")) {
				t.Errorf("root index with %q: %d %v %s", accept, w.Code, w.Header(), w.Body)
			}
			if path == "/healthz" && (w.Code != 200 || !strings.Contains(w.Body.String(), `"status":"ok"`)) {
				t.Errorf("healthz changed with %q: %d %s", accept, w.Code, w.Body)
			}
			if path == "/api/unknown" && (w.Code != 404 || strings.Contains(w.Body.String(), "SPA")) {
				t.Errorf("API error routed as index with %q: %d %s", accept, w.Code, w.Body)
			}
		}
	}
	if err := os.Remove(filepath.Join(s.staticDir(), "index.html")); err != nil {
		t.Fatal(err)
	}
	for _, accept := range []string{"*/*", "application/json", "text/html", ""} {
		r := httptest.NewRequest(http.MethodGet, "/", nil)
		r.Header.Set("Accept", accept)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != 200 || !strings.Contains(w.Header().Get("Content-Type"), "application/json") ||
			!strings.Contains(w.Body.String(), "AI Studio API Web UI") {
			t.Errorf("missing index with %q: %d %s", accept, w.Code, w.Body)
		}
	}
}

// The embedded and on-disk shells both support HEAD and ranges. A date
// validator for an older deployment must never hide a new entry point.
func TestConsoleIndexHTTPMetadata(t *testing.T) {
	for _, source := range []string{"disk", "embedded"} {
		t.Run(source, func(t *testing.T) {
			if source == "embedded" && nativeUI == nil {
				t.Skip("embedded console requires a native build")
			}
			s, _ := newTestServer(t, "")
			if source == "embedded" {
				s.native = &mockLauncher{}
			}
			h := s.Handler()
			get := httptest.NewRequest("GET", "/", nil)
			get.Header.Set("If-Modified-Since", "Fri, 31 Dec 9999 23:59:59 GMT")
			full := httptest.NewRecorder()
			h.ServeHTTP(full, get)
			head := httptest.NewRecorder()
			h.ServeHTTP(head, httptest.NewRequest("HEAD", "/", nil))
			if full.Code != 200 || full.Body.Len() < 5 || head.Code != 200 || head.Body.Len() != 0 || head.Result().ContentLength != int64(full.Body.Len()) {
				t.Fatalf("conditional GET %d/%d bytes, HEAD %d/%v", full.Code, full.Body.Len(), head.Code, head.Header())
			}
			alias := httptest.NewRecorder()
			aliasGet := httptest.NewRequest("GET", "/static/index.html", nil)
			aliasGet.Header = get.Header.Clone()
			h.ServeHTTP(alias, aliasGet)
			if alias.Code != 200 || !bytes.Equal(alias.Body.Bytes(), full.Body.Bytes()) || alias.Header().Get("Cache-Control") != full.Header().Get("Cache-Control") {
				t.Errorf("static index alias: status %d, cache %q", alias.Code, alias.Header().Get("Cache-Control"))
			}
			part := httptest.NewRecorder()
			get.Header.Set("Range", "bytes=0-4")
			h.ServeHTTP(part, get)
			if part.Code != http.StatusPartialContent || !bytes.Equal(part.Body.Bytes(), full.Body.Bytes()[:5]) {
				t.Fatalf("range: status %d, length %d", part.Code, part.Body.Len())
			}
		})
	}
}

func TestPythonPortReadinessUsesConsoleGate(t *testing.T) {
	s, _ := newTestServer(t, "admin-fixture")
	h := s.Handler()
	for _, token := range []string{"", "sk-test-key"} {
		w := historyV2Request(h, "/api/ready", token)
		if w.Code != http.StatusUnauthorized || strings.Contains(w.Body.String(), "available_accounts") {
			t.Fatalf("readiness bypassed the management gate: %d %s", w.Code, w.Body)
		}
	}
	for _, path := range []string{"/health", "/healthz"} {
		w := historyV2Request(h, path, "")
		if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"status":"ok"`) {
			t.Fatalf("public liveness changed: %d %s", w.Code, w.Body)
		}
	}
}

func TestPythonPortHistoryStreamCoercionFollowsGeneration(t *testing.T) {
	s, _ := newTestServer(t, "")
	h := s.Handler()
	for _, path := range []string{"/v1/chat/completions", "/v1/responses", "/v1/messages"} {
		for _, tc := range []struct {
			raw    string
			stream bool
		}{
			{`true`, true}, {`"on"`, true}, {`1.0`, true}, {`"Y"`, true},
			{`"off"`, false}, {`0.0`, false}, {`"invalid"`, false}, {`null`, false},
			// The adapters look up case-sensitive JSON keys, not Go struct fields.
			{`true,"STREAM":false,"MODEL":"other"`, true},
		} {
			// Missing input rejects the request locally after parsing the envelope.
			r := httptest.NewRequest(http.MethodPost, path, strings.NewReader(`{"model":"models/fixture","stream":`+tc.raw+`}`))
			r.Header.Set("Authorization", "Bearer sk-test-key")
			w := httptest.NewRecorder()
			h.ServeHTTP(w, r)
			rec, ok := s.History.Get(w.Header().Get("X-Request-ID"))
			if w.Code != 400 || !ok || rec.Model != "fixture" || rec.RequestedModel != "fixture" || rec.IsStream != tc.stream {
				t.Errorf("%s stream %s: HTTP %d got %q / %q stream=%t, want fixture/%t", path, tc.raw, w.Code, rec.Model, rec.RequestedModel, rec.IsStream, tc.stream)
			}
		}
	}
}
