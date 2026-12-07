package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestPythonPublicDocsPaths(t *testing.T) {
	s, _ := newTestServer(t, "docs-test")
	h := s.Handler()
	for _, path := range []string{"/docs", "/redoc", "/openapi.json"} {
		t.Run(path, func(t *testing.T) {
			w := httptest.NewRecorder()
			r := httptest.NewRequest("GET", path, nil)
			r.Header.Set("Accept", "text/html")
			h.ServeHTTP(w, r)
			if w.Code != 200 {
				t.Fatalf("GET %s: %d", path, w.Code)
			}
			if path == "/openapi.json" {
				var doc struct {
					OpenAPI string                    `json:"openapi"`
					Paths   map[string]map[string]any `json:"paths"`
				}
				if err := json.Unmarshal(w.Body.Bytes(), &doc); err != nil || doc.OpenAPI != "3.1.0" {
					t.Fatalf("not an OpenAPI document: %v", err)
				}
				for _, p := range []string{"/v1/responses", "/v1/chat/completions", "/v1/messages", "/v1/messages/count_tokens", "/v1beta/models/{model}:streamGenerateContent"} {
					if doc.Paths[p]["post"] == nil {
						t.Errorf("missing POST %s", p)
					}
				}
			} else if !strings.Contains(w.Body.String(), "/openapi.json") || !strings.Contains(w.Body.String(), "/v1/messages") {
				t.Errorf("expected standalone API reference, not the dashboard")
			}
			wr := httptest.NewRecorder()
			h.ServeHTTP(wr, httptest.NewRequest("POST", path, nil))
			if wr.Code != http.StatusMethodNotAllowed {
				t.Errorf("POST %s = %d", path, wr.Code)
			}
		})
	}
}

func TestPublicSchemaReferencesResolve(t *testing.T) {
	var doc map[string]any
	if err := json.Unmarshal(publicSchema, &doc); err != nil {
		t.Fatal(err)
	}
	var walk func(any)
	walk = func(v any) {
		switch val := v.(type) {
		case []any:
			for _, c := range val {
				walk(c)
			}
		case map[string]any:
			for k, c := range val {
				if k == "$ref" {
					ref, ok := c.(string)
					if !ok || !strings.HasPrefix(ref, "#/components/schemas/") {
						t.Errorf("unexpected schema reference %v", c)
						continue
					}
					var target any = doc
					for _, p := range strings.Split(strings.TrimPrefix(ref, "#/"), "/") {
						m, _ := target.(map[string]any)
						target = m[p]
					}
					if target == nil {
						t.Errorf("unresolved %s", ref)
					}
				} else {
					walk(c)
				}
			}
		}
	}
	walk(doc)
}
