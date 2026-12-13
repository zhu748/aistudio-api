package api

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"aistudioapi/internal/accounts"
	"aistudioapi/internal/transport"
	"aistudioapi/internal/waa"
	"aistudioapi/internal/wire"
)

func TestNativeSDKTerminalPreservesReplayableParts(t *testing.T) {
	srv, _ := newTestServer(t, "")
	if err := srv.Store.Create(accounts.Meta{ID: "fixture", Enabled: true}, map[string]string{"SAPISID": "fixture-cookie"}); err != nil {
		t.Fatal(err)
	}
	signer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `{"ok":true,"proof":"fixture"}`)
	}))
	defer signer.Close()
	srv.Client.Signer = waa.NewSigner(signer.URL, "")

	const signature = "Zml4dHVyZS10b29sLXNpZw=="
	text := "Cobalt is blue."
	part := &wire.Part{FunctionCall: []any{"lookup", map[string]any{"color": "cobalt"}, "call-blue"}, ThoughtSignature: signature}
	encodeRow := func(usage bool, finish int, parts ...*wire.Part) string {
		t.Helper()
		candidate := make([]any, wire.CandFinishReason+1)
		candidate[wire.CandContent] = (&wire.Content{Role: "model", Parts: parts}).ToWire()
		candidate[wire.CandFinishReason] = finish
		row := make([]any, wire.ChunkResponseID+1)
		row[wire.ChunkCandidates] = []any{candidate}
		if usage {
			row[wire.ChunkUsage] = []any{8, 3, 11}
			row[wire.ChunkResponseID] = "turn-fixture"
		}
		data, err := json.Marshal(row)
		if err != nil {
			t.Fatal(err)
		}
		return string(data)
	}
	initial := encodeRow(false, wire.FinishContinuing, &wire.Part{Text: &text})
	call := encodeRow(false, wire.FinishContinuing, part)
	stop := encodeRow(true, wire.FinishStop)
	truncated := encodeRow(true, 2)
	var mode atomic.Int32
	var requestsMu sync.Mutex
	var lastRequest []byte
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		request, _ := io.ReadAll(r.Body)
		requestsMu.Lock()
		lastRequest = request
		requestsMu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		terminal := stop
		if mode.Load() == 1 {
			terminal = truncated
		}
		if mode.Load() == 2 {
			w.Header().Set("Content-Length", fmt.Sprint(len(initial)+len(call)+24))
			_, _ = fmt.Fprintf(w, "[[%s,%s,", initial, call)
			return
		}
		_, _ = fmt.Fprintf(w, "[[%s,%s,%s]]", initial, call, terminal)
	}))
	defer upstream.Close()
	previous := transport.GenerateContentURL
	transport.GenerateContentURL = upstream.URL
	defer func() { transport.GenerateContentURL = previous }()
	h := srv.Handler()

	for _, tt := range []struct {
		name, clientLabel, ua string
		mode                  int32
		wantEventParts        []int
		wantFinish            string
		wantTool              bool
	}{
		{"raw", "", "", 0, []int{1, 1, 0}, "STOP", true},
		{"python", "google-genai-sdk/1.68.0 gl-python/3.12.0", "", 0, []int{1, 1}, "STOP", true},
		{"node", "", "google-genai-sdk/3.6.1 gl-node/v24.22.3", 0, []int{1, 1}, "STOP", true},
		{"web", "google-genai-sdk/3.6.1 gl-node/web", "", 0, []int{1, 1}, "STOP", true},
		{"split headers", "google-genai-sdk/3.6.1", "gl-node/web", 0, []int{1, 1, 0}, "STOP", true},
		{"truncated", "google-genai-sdk/1.68.0 gl-python/3.12.0", "", 1, []int{1, 0}, "MAX_TOKENS", false},
		{"wire failure", "google-genai-sdk/1.68.0 gl-python/3.12.0", "", 2, []int{1}, "", false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			mode.Store(tt.mode)
			r := httptest.NewRequest(http.MethodPost, "/v1beta/models/gemini-3.8-flash:streamGenerateContent?alt=sse",
				strings.NewReader(`{"contents":[{"parts":[{"text":"Remember cobalt."}]}]}`))
			r.Header.Set("x-goog-api-key", "sk-test-key")
			r.Header.Set("x-goog-api-client", tt.clientLabel)
			r.Header.Set("User-Agent", tt.ua)
			w := httptest.NewRecorder()
			h.ServeHTTP(w, r)
			var parts []int
			var finish string
			var usage, tool, hasError bool
			for _, line := range strings.Split(w.Body.String(), "\n") {
				line, ok := strings.CutPrefix(line, "data: ")
				if !ok {
					continue
				}
				var event struct {
					Error      any
					Candidates []struct {
						FinishReason string
						Content      struct{ Parts []map[string]any }
					}
					UsageMetadata struct{ TotalTokenCount int }
					ResponseID    string
				}
				if err := json.Unmarshal([]byte(line), &event); err != nil {
					t.Fatal(err)
				}
				if event.Error != nil {
					hasError = true
				}
				if event.UsageMetadata.TotalTokenCount > 0 {
					if usage || event.UsageMetadata.TotalTokenCount != 11 || event.ResponseID != "turn-fixture" {
						t.Fatalf("invalid terminal usage or response ID: %q", line)
					}
					usage = true
				}
				for _, candidate := range event.Candidates {
					parts = append(parts, len(candidate.Content.Parts))
					if candidate.FinishReason != "" {
						finish = candidate.FinishReason
					}
					for _, item := range candidate.Content.Parts {
						if call, ok := item["functionCall"].(map[string]any); ok {
							tool = call["id"] == "call-blue" && item["thoughtSignature"] == signature
						}
					}
				}
			}
			if w.Code != 200 || !slices.Equal(parts, tt.wantEventParts) || finish != tt.wantFinish || tool != tt.wantTool || usage == hasError || hasError != (tt.mode == 2) {
				t.Fatalf("unexpected native stream %d: %s", w.Code, w.Body)
			}
		})
	}
	t.Run("resumed SDK terminal", func(t *testing.T) {
		mode.Store(0)
		const runKey = "41000000-0000-4000-8000-000000000001"
		post := httptest.NewRequest(http.MethodPost, "/v1beta/models/gemini-3.8-flash:streamGenerateContent",
			strings.NewReader(`{"contents":[{"parts":[{"text":"Remember cobalt."}]}]}`))
		post.Header.Set("x-goog-api-key", "sk-test-key")
		post.Header.Set("x-goog-api-client", "google-genai-sdk/1.68.0 gl-python/3.12.0")
		post.Header.Set("x-aistudio-run-key", runKey)
		original := httptest.NewRecorder()
		h.ServeHTTP(original, post)
		owner, key := srv.resumes.ownerMAC("sk-test-key"), srv.resumes.runMAC(runKey)
		run, _, _ := srv.resumes.lookup(owner, key)
		if run == nil {
			t.Fatalf("no journal for the native SDK response: %s", original.Body)
		}
		run.mu.Lock()
		kinds := make([]sseFrameKind, 0, len(run.records))
		for _, record := range run.records {
			kinds = append(kinds, record.kind)
		}
		run.mu.Unlock()
		if !slices.Equal(kinds, []sseFrameKind{contentSSEFrame, terminalSSEFrame}) {
			t.Fatalf("journal recorded invalid frame kinds: %v", kinds)
		}
		get := httptest.NewRequest(http.MethodGet, "/v1/request-resume?after=1", nil)
		get.Header.Set("Authorization", "Bearer sk-test-key")
		get.Header.Set("x-aistudio-run-key", runKey)
		resumed := httptest.NewRecorder()
		h.ServeHTTP(resumed, get)
		_, originalSuffix, hasFirstFrame := strings.Cut(original.Body.String(), "\n\n")
		if resumed.Code != 200 || !hasFirstFrame || resumed.Body.String() != originalSuffix ||
			strings.Count(originalSuffix, "data: ") != 1 || !strings.Contains(originalSuffix, `"finishReason":"STOP"`) || !strings.Contains(originalSuffix, signature) {
			t.Fatalf("SDK replay did not return the exact terminal suffix: %d %q", resumed.Code, resumed.Body)
		}
		get = httptest.NewRequest(http.MethodGet, "/v1/request-resume?after=0", nil)
		get.Header.Set("Authorization", "Bearer sk-test-key")
		get.Header.Set("x-aistudio-run-key", runKey)
		resumed = httptest.NewRecorder()
		h.ServeHTTP(resumed, get)
		if resumed.Code != 200 || resumed.Body.String() != original.Body.String() {
			t.Fatalf("SDK full replay changed the stored content or terminal frame: %d %q", resumed.Code, resumed.Body)
		}
	})

	// An optional integration check uses the official SDK against these same
	// local fixtures. The Go suite doesn't require a Python installation.
	if python := os.Getenv("AISTUDIO_TEST_GOOGLE_GENAI_PYTHON"); python != "" {
		mode.Store(0)
		local := httptest.NewServer(h)
		defer local.Close()
		script := `
import sys
from google import genai
from google.genai import types
with genai.Client(api_key="sk-test-key", http_options=types.HttpOptions(base_url=sys.argv[1], api_version="v1beta")) as client:
    chat = client.chats.create(model="gemini-3.8-flash")
    chunks = list(chat.send_message_stream("Remember cobalt."))
    assert chunks[-1].candidates[0].content.parts[0].function_call.id == "call-blue"
    curated = [part for message in chat.get_history(curated=True) if message.role == "model" for part in message.parts]
    assert len(curated) == 2 and curated[0].text == "Cobalt is blue."
    assert curated[1].thought_signature == b"fixture-tool-sig"
    chat.send_message(types.Part(function_response=types.FunctionResponse(name="lookup", id="call-blue", response={"color": "cobalt"})))
`
		if output, err := exec.CommandContext(t.Context(), python, "-c", script, local.URL).CombinedOutput(); err != nil {
			t.Fatalf("official SDK failed to retain the streamed turn: %v\n%s", err, output)
		}
		requestsMu.Lock()
		replay := string(lastRequest)
		requestsMu.Unlock()
		if !strings.Contains(replay, "Cobalt is blue.") || !strings.Contains(replay, signature) || !strings.Contains(replay, "call-blue") {
			t.Fatal("official SDK follow-up did not replay the exact signed turn upstream")
		}
	}
}
