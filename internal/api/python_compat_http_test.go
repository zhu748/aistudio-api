package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestPythonCompatibilityHTTP(t *testing.T) {
	srv, _ := newTestServer(t, "")
	h := srv.Handler()
	req := func(path, body string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
		r.Header.Set("Authorization", "Bearer sk-test-key")
		r.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w
	}
	for _, tc := range []struct{ path, input, field string }{
		{"/v1/responses", `{"model":"fixture","stream":true,"input":[{"role":"user","content":"x"},{"id":"item_1"}]}`, "item_reference"},
		{"/v1/messages", `{"model":"fixture","max_tokens":5,"messages":[{"role":"user","content":"x"}],"tools":[{"name":"f","strict":true,"input_schema":{"type":"object"}}]}`, ".strict"},
		{"/v1/chat/completions", `{"model":"fixture","messages":[{"role":"user","content":"x"}],"tool_choice":{"type":"allowed_tools","allowed_tools":{"mode":"required","tools":[]}}}`, "allowed_tools"},
	} {
		t.Run(tc.path, func(t *testing.T) {
			w := req(tc.path, tc.input)
			if w.Code != 400 || !strings.Contains(w.Body.String(), tc.field) {
				t.Errorf("want 400 for %s; got %d: %s", tc.field, w.Code, w.Body)
			}
		})
	}
	for i, tc := range []struct {
		body   string
		tokens int
	}{
		{`{"model":"fixture","messages":[{"role":"user","content":"hello"}]}`, 24},
		{`{"model":"fixture","system":"éかな漢🙂","tools":[{"name":"f","input_schema":{"type":"object"}}],"messages":[{"role":"user","ignored":true,"content":[{"type":"text","text":"data:image/png;base64,` + strings.Repeat("A", 320) + `"},{"type":"image","source":{"type":"base64","media_type":"image/png","data":"` + strings.Repeat("A", 320) + `"}},{"type":"tool_result","content":[{"type":"document","source":{"type":"url","url":"data:application/pdf;base64,` + strings.Repeat("A", 320) + `"}}]}]}]}`, 213},
	} {
		w := req("/v1/messages/count_tokens", tc.body)
		var out struct {
			Tokens int `json:"input_tokens"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil || w.Code != 200 || out.Tokens != tc.tokens {
			t.Errorf("count %d want %d got %d: %s", i, tc.tokens, w.Code, w.Body)
		}
	}
	// An intentionally supplied replacement character is data. Invalid raw
	// bytes, however, must not be silently changed into it before submission.
	for _, tc := range []struct {
		name, text string
		status     int
	}{
		{"invalid UTF-8", "\xff", 400},
		{"literal replacement", "\ufffd", 200},
		{"escaped replacement", `\ufffd`, 200},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := req("/v1/messages/count_tokens", `{"model":"fixture","messages":[{"role":"user","content":"`+tc.text+`"}]}`)
			if w.Code != tc.status || (tc.status == 200 && !strings.Contains(w.Body.String(), `"input_tokens":23`)) {
				t.Errorf("want %d; got %d: %s", tc.status, w.Code, w.Body)
			}
		})
	}
}
