package api

import (
	"net/http"
	"strings"
	"testing"
)

func TestPublicJSONRejectsNonJSONTrailingWhitespace(t *testing.T) {
	s, _ := newTestServer(t, "")
	h := s.Handler()
	for _, route := range []struct{ name, path, payload string }{
		{"chat", "/v1/chat/completions", `{"model":"fixture","messages":[{"role":"user","content":"hello"}]}`},
		{"responses", "/v1/responses", `{"model":"fixture","input":"hello"}`},
		{"messages", "/v1/messages", `{"model":"fixture","messages":[{"role":"user","content":"hello"}]}`},
		{"messages_count", "/v1/messages/count_tokens", `{"model":"fixture","messages":[{"role":"user","content":"hello"}]}`},
		{"gemini", "/v1beta/models/gemini-3.8-flash:generateContent", `{"contents":[{"parts":[{"text":"hello"}]}]}`},
		{"gemini_count", "/v1beta/models/gemini-3.8-flash:countTokens", `{"contents":[{"parts":[{"text":"hello"}]}]}`},
	} {
		t.Run(route.name, func(t *testing.T) {
			ok := nativeParityCall(h, http.MethodPost, route.path, route.payload+" \r\n\t")
			if ok.Code == http.StatusBadRequest {
				t.Fatalf("valid JSON whitespace failed: %s", ok.Body)
			}
			for _, suffix := range []string{"\u00a0", "\v", " \n{}"} {
				bad := nativeParityCall(h, http.MethodPost, route.path, route.payload+suffix)
				if bad.Code != http.StatusBadRequest || !strings.Contains(bad.Body.String(), "exactly one JSON object") {
					t.Errorf("trailing %q: want public JSON decode error; got HTTP %d: %s", suffix, bad.Code, bad.Body)
				}
			}
		})
	}
}
