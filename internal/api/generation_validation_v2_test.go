package api

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"aistudioapi/internal/application"
)

// The paired Python reference uses the original HTTP app and a synthetic
// dispatch marker. Here an empty account store serves as the boundary: an
// accepted shape reaches normal dispatch but no external provider is contacted.
func TestPythonGenerationShapeHTTPReference(t *testing.T) {
	s, _ := newTestServer(t, "admin-fixture")
	h := s.Handler()
	data, err := os.ReadFile("testdata/generation_shape_http.json")
	if err != nil {
		t.Fatal(err)
	}
	var cases []struct {
		Protocol string
		Body     json.RawMessage
		Accepted bool
		Error    string
	}
	if err = json.Unmarshal(data, &cases); err != nil {
		t.Fatal(err)
	}
	paths := map[string]string{"chat": "/v1/chat/completions", "responses": "/v1/responses", "messages": "/v1/messages"}
	for i, tc := range cases {
		t.Run(fmt.Sprintf("%s-%02d", tc.Protocol, i), func(t *testing.T) {
			r := httptest.NewRequest(http.MethodPost, paths[tc.Protocol], bytes.NewReader(tc.Body))
			r.Header.Set("Authorization", "Bearer sk-test-key")
			r.Header.Set("Content-Type", "application/json")
			w := httptest.NewRecorder()
			h.ServeHTTP(w, r)
			var out struct {
				Type  string
				Error struct{ Type, Message string }
			}
			if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
				t.Fatalf("invalid JSON HTTP %d: %s", w.Code, w.Body)
			}
			if tc.Accepted {
				// Depending on configuration this may describe an empty account
				// store or an absent local provider; neither is a validation error.
				lower := strings.ToLower(out.Error.Message)
				if w.Code == 400 || w.Code < 400 || !(strings.Contains(lower, "account") || strings.Contains(lower, "cookie") || strings.Contains(lower, "账号")) {
					t.Errorf("valid shape failed before empty-store boundary: HTTP %d %s", w.Code, w.Body)
				}
				return
			}
			if w.Code != 400 || out.Error.Type != "invalid_request_error" || out.Error.Message != tc.Error ||
				(tc.Protocol == "messages" && out.Type != "error") || strings.Contains(out.Error.Message, "private-test-only") {
				t.Errorf("reference expects %q; HTTP %d: %s", tc.Error, w.Code, w.Body)
			}
		})
	}
}

func TestPythonGenerationCoercionsReachAdapter(t *testing.T) {
	s, _ := newTestServer(t, "admin-fixture")
	for _, tc := range []struct {
		kind application.GenerationShape
		raw  string
	}{
		{application.ChatCompletionShape, `{"model":"fixture","messages":[{"role":"user","content":"hello"}],"n":"1.0","stream":1.0,"temperature":".25","max_tokens":"1_0.0"}`},
		{application.ResponseShape, `{"model":"fixture","input":"hello","stream":1.0,"temperature":".25","max_output_tokens":"1_0.0","store":"yes"}`},
		{application.ClaudeMessageShape, `{"model":"fixture","messages":[{"role":"user","content":"hello"}],"stream":1.0,"temperature":".25","max_tokens":"1_0.0"}`},
	} {
		raw, err := application.ParseRawMap([]byte(tc.raw))
		if err != nil {
			t.Fatal(err)
		}
		if err = application.NormalizeGenerationShape(raw, tc.kind); err != nil {
			t.Fatal(err)
		}
		if !streamRequested(raw) {
			t.Fatalf("unexpected stream value: %#v", raw["stream"])
		}
		var req *application.GeminiRequest
		switch tc.kind {
		case application.ChatCompletionShape:
			req, _, err = s.Service.OpenAIRequestFromObject(t.Context(), raw)
		case application.ResponseShape:
			req, _, err = s.Service.ResponsesRequestFromObject(t.Context(), raw)
		case application.ClaudeMessageShape:
			req, _, err = s.Service.ClaudeRequestFromObject(t.Context(), raw)
		}
		if err != nil {
			t.Fatal(err)
		}
		if req.GenerationConfig["temperature"] != 0.25 || req.GenerationConfig["maxOutputTokens"] != 10 {
			t.Fatalf("coercion lost during conversion: %+v", req.GenerationConfig)
		}
	}
}

func TestResponsesHTTPRejectsMalformedToolResultFileData(t *testing.T) {
	s, _ := newTestServer(t, "admin-fixture")
	r := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(`{
		"model":"gemini-fixture","input":[
			{"type":"function_call","call_id":"lookup","name":"lookup","arguments":"{}"},
			{"type":"function_call_output","call_id":"lookup","output":[
				{"type":"input_file","filename":"fixture.pdf","file_data":"not!base64"}]}
		]
	}`))
	r.Header.Set("Authorization", "Bearer sk-test-key")
	r.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	s.Handler().ServeHTTP(w, r)
	if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "invalid_request_error") {
		t.Fatalf("malformed file_data should fail validation before dispatch: HTTP %d: %s", w.Code, w.Body)
	}
}

func TestCompatGenerationRejectsInvalidJSONBeforeShape(t *testing.T) {
	for _, path := range []string{"/v1/chat/completions", "/v1/messages", "/v1/responses"} {
		for _, tc := range []struct{ body, want string }{
			{"null", "request body must contain exactly one JSON object"},
			{`{"stream":true} {}`, "request body must contain exactly one JSON object"},
			{`{"model":"` + "\xff" + `"}`, "request body must be valid UTF-8"},
		} {
			r := httptest.NewRequest(http.MethodPost, path, strings.NewReader(tc.body))
			w := httptest.NewRecorder()
			new(Server).handleCompat(w, r)
			var got struct {
				Error struct{ Type, Message string }
			}
			if w.Code != http.StatusBadRequest || json.Unmarshal(w.Body.Bytes(), &got) != nil ||
				got.Error.Type != "invalid_request_error" || got.Error.Message != tc.want {
				t.Errorf("%s %q: HTTP %d: %s", path, tc.body, w.Code, w.Body)
			}
		}
	}
}

func TestQueryAndBodyScalarBoundaries(t *testing.T) {
	for _, tc := range []struct {
		raw             string
		want            int
		queryOK, bodyOK bool
	}{
		{" +1_2.00 ", 12, true, true}, {"0", 0, false, true}, {"201", 201, false, true},
		{"1__2", 0, false, false}, {"12.0_0", 0, false, false}, {"1e2", 0, false, false},
	} {
		q := operationalQuery{values: map[string]string{"page_size": tc.raw}}
		size := q.intRange("page_size", 50, 1, 200)
		body := map[string]any{"model": "fixture", "max_output_tokens": tc.raw}
		err := application.NormalizeGenerationShape(body, application.ResponseShape)
		if (q.err == nil) != tc.queryOK || (tc.queryOK && size != tc.want) ||
			(err == nil) != tc.bodyOK || (tc.bodyOK && body["max_output_tokens"] != tc.want) {
			t.Errorf("%q: size=%d (%v), body=%v (%v)", tc.raw, size, q.err, body, err)
		}
	}
	q := operationalQuery{values: map[string]string{"summary": " ON "}}
	if q.boolean("summary") || q.err == nil || !compatTruthy(" ON ") || compatTruthy(json.Number("1")) {
		t.Error("only include_usage trims spaces, and it does not accept JSON numbers")
	}
	for _, bad := range []string{" ON ", "yeſ", "falſe"} {
		if _, ok := application.CompatStreamFlag(bad); ok {
			t.Errorf("unexpected boolean alias %q", bad)
		}
	}
	q = operationalQuery{values: map[string]string{"summary": "YeS", "since": "1e999"}}
	if !q.boolean("summary") || q.err != nil {
		t.Error("mixed-case boolean rejected")
	}
	if q.nonnegative("since") != 0 || q.err == nil {
		t.Error("overflowed query number accepted")
	}
}
