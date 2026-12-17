package application

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"aistudioapi/internal/config"
	"aistudioapi/internal/domain"
	"aistudioapi/internal/requestctx"
	"aistudioapi/internal/requestmemory"
)

func mustCompatObject(t *testing.T, body []byte) map[string]any {
	t.Helper()
	raw, err := ParseRawMap(body)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func TestBufferedOutputChecksOnlyEmittedParts(t *testing.T) {
	for _, out := range []*domain.ModelOutput{nil, {}} {
		if got := BuildGeminiResponse(out, ""); !reflect.DeepEqual(got, map[string]any{"candidates": []any{}}) {
			t.Fatalf("absent candidates: %#v", got)
		}
	}

	// Neither an aggregate field nor an unselected candidate supplies a part.
	out := &domain.ModelOutput{Candidates: []domain.Candidate{
		{Text: "summary"},
		{OrderedParts: []domain.ResponsePart{{Text: "other"}}},
	}}
	first := &out.Candidates[0]
	if !first.HasContent() || HasBufferedOutput(BuildGeminiResponse(out, "")) {
		t.Fatal("candidate content must not be mistaken for an emitted part")
	}

	*first = domain.Candidate{OrderedParts: []domain.ResponsePart{{FileData: map[string]string{"fileUri": "fixture"}}}}
	got := BuildGeminiResponse(out, "")
	if !first.HasContent() || !HasBufferedOutput(got) {
		t.Fatalf("file-only content lost: %#v", got)
	}
}

func TestUsageMetadataPresence(t *testing.T) {
	response := BuildGeminiResponse(&domain.ModelOutput{Candidates: []domain.Candidate{{}}}, "")
	value, present := response["usageMetadata"]
	if data, err := json.Marshal(value); !present || err != nil || string(data) != "null" {
		t.Fatalf("missing usage must encode as null: %v", response)
	}

	details := map[string]any{"reasoning_tokens": 3}
	usage := map[string]any{"completion_tokens": 8, "completion_tokens_details": details}
	first := EncodeUsageMetadata(usage)
	details["visible_tokens"], usage["cached_tokens"] = 0, 0
	second := EncodeUsageMetadata(usage)
	if _, ok := first["cachedContentTokenCount"]; ok || first["candidatesTokenCount"] != 5 ||
		second["cachedContentTokenCount"] != 0 || second["candidatesTokenCount"] != 0 {
		t.Fatalf("absent and explicit zero counters: %v, %v", first, second)
	}
}

func TestStatsSnapshotOwnsItsValuesAcrossSaveAndReload(t *testing.T) {
	path := filepath.Join(t.TempDir(), "stats.json")
	stats := NewStats(path, true, "UTC")
	stats.Record("models/fixture", "success", map[string]any{"total_tokens": 9}, "STOP")

	item := stats.Snapshot()["fixture"]
	lastUsed := *item.LastUsed
	*item.LastUsed = "mutated timestamp"
	item.FinishReasons["STOP"] = 999
	if err := stats.Save(); err != nil {
		t.Fatal(err)
	}
	reloaded := NewStats(path, true, "UTC")
	reloaded.Load()
	saved := reloaded.Snapshot()["fixture"]
	if saved.LastUsed == nil || *saved.LastUsed != lastUsed || saved.FinishReasons["STOP"] != 1 || saved.TotalTokens != 9 {
		t.Fatalf("persisted statistics changed through a snapshot: %+v", saved)
	}
}

func TestResponsesFailureRetainsResponseMetadataAndCompletedItems(t *testing.T) {
	frames := make(chan map[string]any, 2)
	frames <- map[string]any{
		"candidates": []any{map[string]any{"content": map[string]any{"parts": []any{
			map[string]any{"text": "prior reasoning", "thought": true},
			map[string]any{"functionCall": map[string]any{"id": "call_1", "name": "lookup"}},
			map[string]any{"text": "unfinished message"},
		}}}},
		"usageMetadata": map[string]any{"promptTokenCount": 17},
	}
	frames <- map[string]any{"error": map[string]any{"code": 429, "message": "rate limited"}}
	close(frames)

	var created, failed map[string]any
	var done []map[string]any
	for event := range ResponsesStreamWithContext(t.Context(), frames, "fixture-model") {
		switch event.Event {
		case "response.created":
			created = pickMap(event.Data, "response")
		case "response.output_item.done":
			done = append(done, pickMap(event.Data, "item"))
		case "response.failed":
			failed = pickMap(event.Data, "response")
		case "response.completed", "response.incomplete":
			t.Fatalf("unexpected terminal event: %s", event.Event)
		}
	}
	if failed["id"] == nil || failed["id"] != created["id"] ||
		failed["created_at"] == nil || failed["created_at"] != created["created_at"] ||
		failed["model"] != "fixture-model" || failed["status"] != "failed" {
		t.Fatalf("inconsistent response metadata: created=%+v failed=%+v", created, failed)
	}
	items := pickList(failed, "output")
	if len(items) != 2 || len(done) != 2 || done[0]["type"] != "reasoning" || done[0]["status"] != "completed" ||
		done[1]["type"] != "message" || done[1]["status"] != "incomplete" ||
		asMap(items[0])["id"] != done[0]["id"] || asMap(items[1])["id"] != done[1]["id"] {
		t.Fatalf("failed output = %+v, emitted finalized items = %+v", items, done)
	}
	if pickMap(failed, "error")["code"] != "rate_limit_exceeded" || pickMap(failed, "usage")["input_tokens"] != 17 {
		t.Fatalf("missing error or usage: %+v", failed)
	}
}

func TestContentDecoderUnicodeAndSurrogates(t *testing.T) {
	var dec ContentDecoder
	got := dec.Feed(`{"content":"Hello \u4e2d\u6587 \uD83D\uDE00"}`, 16)
	if dec.invalid || !dec.complete {
		t.Fatalf("expected valid complete decode, invalid=%v complete=%v", dec.invalid, dec.complete)
	}
	if got != "Hello 中文 😀" {
		t.Fatalf("got %q, want %q", got, "Hello 中文 😀")
	}

	// Lone high surrogate followed by normal char must not emit NUL byte.
	var dec2 ContentDecoder
	got2 := dec2.Feed(`{"content":"\uD83Da"}`, 16)
	if strings.ContainsRune(got2, 0) {
		t.Fatalf("lone high surrogate emitted NUL rune: %q", got2)
	}
	if !strings.HasSuffix(got2, "a") {
		t.Fatalf("expected trailing 'a' preserved, got %q", got2)
	}
}

func TestNormalizeThinkingConfigIntAndDisable(t *testing.T) {
	for _, tc := range []struct {
		in   map[string]any
		want []any
	}{
		{map[string]any{"thinkingLevel": 3}, []any{1, nil, nil, 3}},
		{map[string]any{"thinkingLevel": "NONE"}, []any{0}},
		{map[string]any{"include_thoughts": true}, []any{1}},
		{map[string]any{}, nil},
		{map[string]any{"budget": 0}, []any{0}},
		{map[string]any{"budget": 0, "includeThoughts": true}, []any{1, 0}},
		{map[string]any{"mode": 0, "level": "3", "budget": 0}, []any{0, 0, nil, 3}},
		{map[string]any{"level": "3", "includeThoughts": false}, []any{0, nil, nil, 3}},
		{map[string]any{"mode": 1, "level": "off", "budget": 0}, []any{0}},
	} {
		if got := normalizeThinkingConfig(tc.in); !reflect.DeepEqual(got, tc.want) {
			t.Errorf("%v: got %#v, want %#v", tc.in, got, tc.want)
		}
	}
	ov := generationOverrides(&GeminiRequest{ReasoningEffort: "none"})
	tc, _ := ov["thinking_config"].([]any)
	if len(tc) != 1 || tc[0] != 0 {
		t.Fatalf("ReasoningEffort=none expected [0], got %#v", ov["thinking_config"])
	}
}

func TestReasoningEffortProtocolPrecedence(t *testing.T) {
	svc := &Service{}
	for _, tc := range []struct {
		shape           GenerationShape
		options, effort string
		config          any
	}{
		{ChatCompletionShape, `"thinking":{"type":"enabled","budget_tokens":32769}`, "xhigh", []any{1, nil, nil, 6}},
		{ChatCompletionShape, `"reasoning_effort":"3","reasoning":{"enabled":false},"enable_thinking":true`, "none", []any{0}},
		{ResponseShape, `"reasoning":{"effort":" VERY-HIGH "}`, "very_high", []any{1, nil, nil, 5}},
		{ResponseShape, `"reasoning":{"effort":"3"}`, "", nil},
		{ClaudeMessageShape, `"thinking":{"type":"enabled","budget_tokens":32769}`, "", []any{1, nil, nil, 5}},
		{ClaudeMessageShape, `"thinking":{"type":"enabled","budget_tokens":0}`, "", []any{1, nil, nil, 3}},
		{ClaudeMessageShape, `"thinking":{"type":"adaptive","effort":"invalid"}`, "", []any{1, nil, nil, 2}},
		{ClaudeMessageShape, `"thinking":{"type":"enabled","effort":"high"},"output_config":{"effort":"off"}`, "none", []any{0}},
		{ClaudeMessageShape, `"thinking":{"type":"disabled","effort":"max"},"output_config":{"effort":"9"}`, "xhigh", []any{0}},
	} {
		convert := svc.OpenAIRequestFromObject
		body := `{"model":"gemini-3.7-flash","messages":[{"role":"user","content":"hi"}],`
		switch tc.shape {
		case ResponseShape:
			convert, body = svc.ResponsesRequestFromObject, `{"model":"gemini-3.7-flash","input":"hi",`
		case ClaudeMessageShape:
			convert = svc.ClaudeRequestFromObject
		}
		req, _, err := convert(t.Context(), mustCompatObject(t, []byte(body+tc.options+"}")))
		if err != nil {
			t.Fatal(err)
		}
		got, present := generationOverrides(req)["thinking_config"]
		if req.ReasoningEffort != tc.effort || present != (tc.config != nil) || !reflect.DeepEqual(got, tc.config) {
			t.Errorf("%s: got %q %#v, want %q %#v", tc.options, req.ReasoningEffort, got, tc.effort, tc.config)
		}
	}
}

func TestOpenAICompatRegressions(t *testing.T) {
	cfgDir := t.TempDir()
	cfgPath := filepath.Join(cfgDir, "config.yaml")
	_ = os.WriteFile(cfgPath, []byte("compat:\n  openai:\n    default_model: gemini-3.7-flash\n    model_mapping:\n      gpt-4o: gemini-3.8-flash\n"), 0o600)
	t.Setenv("AISTUDIO_CONFIG_FILE", cfgPath)
	config.Invalidate()
	t.Cleanup(config.Invalidate)

	svc := &Service{}
	body := []byte(`{
		"model": "gpt-4o",
		"messages": [
			{"role": "system", "content": [{"type": "text", "text": "Be concise"}]},
			{"role": "user", "content": [{"type": "text", "text": "Part 1"}, {"type": "text", "text": "Part 2"}]},
			{"role": "assistant", "tool_calls": [
				{"id": "c1", "type": "function", "extra_content": {"google": {"thought_signature": "SIG_ONE_1234567890"}}, "function": {"name": "get_a", "arguments": "{}"}},
				{"id": "c2", "type": "function", "function": {"name": "get_b", "arguments": "{}"}}
			]},
			{"role": "tool", "tool_call_id": "c1", "content": [{"type": "text", "text": "{\"a\":1}"}]},
			{"role": "tool", "tool_call_id": "c2", "content": "ok"}
		]
	}`)
	req, requestedModel, err := svc.OpenAIRequestFromObject(context.Background(), mustCompatObject(t, body))
	if err != nil {
		t.Fatalf("OpenAIRequestFromObject: %v", err)
	}
	if requestedModel != "gpt-4o" {
		t.Fatalf("requestedModel = %q, want gpt-4o", requestedModel)
	}
	if req.Model != "gemini-3.8-flash" {
		t.Fatalf("resolved req.Model = %q, want gemini-3.8-flash", req.Model)
	}
	if req.SystemInstruction == nil || len(req.SystemInstruction.Parts) != 1 || req.SystemInstruction.Parts[0]["text"] != "Be concise" {
		t.Fatalf("system array text lost: %+v", req.SystemInstruction)
	}
	// User content array must have 2 text parts (not empty!).
	if len(req.Contents) != 3 {
		t.Fatalf("expected 3 contents (user, model, merged tool user), got %d: %+v", len(req.Contents), req.Contents)
	}
	if len(req.Contents[0].Parts) != 2 || req.Contents[0].Parts[0]["text"] != "Part 1" || req.Contents[0].Parts[1]["text"] != "Part 2" {
		t.Fatalf("user array content lost: %+v", req.Contents[0].Parts)
	}
	// Thought signature passthrough on assistant functionCall part.
	if req.Contents[1].Parts[0]["thoughtSignature"] != "SIG_ONE_1234567890" {
		t.Fatalf("missing thoughtSignature passthrough: %+v", req.Contents[1].Parts[0])
	}
	// Adjacent tool responses merged into single user turn with 2 parts.
	if req.Contents[2].Role != "user" || len(req.Contents[2].Parts) != 2 {
		t.Fatalf("expected merged tool response turn with 2 parts, got %+v", req.Contents[2])
	}

	// Gemini usageMetadata reports visible candidatesTokenCount and thoughtsTokenCount separately;
	// OpenAI completion_tokens includes both (no double-counting through EncodeUsageMetadata).
	encodedUsage := EncodeUsageMetadata(map[string]any{
		"prompt_tokens":     100,
		"completion_tokens": 50,
		"total_tokens":      150,
		"completion_tokens_details": map[string]any{
			"visible_tokens":   30,
			"reasoning_tokens": 20,
		},
	})
	if encodedUsage["candidatesTokenCount"] != 30 || encodedUsage["thoughtsTokenCount"] != 20 {
		t.Fatalf("EncodeUsageMetadata must separate visible and thoughts tokens, got %#v", encodedUsage)
	}
	gemini := map[string]any{
		"candidates": []any{map[string]any{
			"finishReason": "STOP",
			"content": map[string]any{
				"role": "model",
				"parts": []any{
					map[string]any{
						"functionCall":     map[string]any{"id": "c1", "name": "fn", "args": map[string]any{"x": 1}},
						"thoughtSignature": "OUT_SIG_1234567890",
					},
				},
			},
		}},
		"usageMetadata": encodedUsage,
	}
	resp := OpenAIResponseWithContext(t.Context(), gemini, "gpt-4o")
	usage := resp["usage"].(map[string]any)
	if usage["completion_tokens"] != 50 {
		t.Fatalf("expected completion_tokens=50 (visible 30 + thoughts 20, no double-count), got %v", usage["completion_tokens"])
	}
	// OpenAIStreamWithContext must set finish_reason="tool_calls" when tools were streamed.
	frames := make(chan map[string]any, 2)
	frames <- gemini
	close(frames)
	var lastFinish any
	for ev := range OpenAIStreamWithContext(t.Context(), frames, "gpt-4o", false) {
		if choices, ok := ev.Data["choices"].([]any); ok && len(choices) > 0 {
			if fr := choices[0].(map[string]any)["finish_reason"]; fr != nil {
				lastFinish = fr
			}
		}
	}
	if lastFinish != "tool_calls" {
		t.Fatalf("OpenAIStreamWithContext finish_reason = %v, want tool_calls", lastFinish)
	}
}

func TestClaudeCompatRegressions(t *testing.T) {
	svc := &Service{}
	body := []byte(`{
		"model": "gemini-3.7-flash",
		"thinking": {"type": "adaptive", "effort": "high"},
		"messages": [
			{"role": "system", "content": [{"type": "text", "text": "Sys A"}]},
			{"role": "assistant", "content": [
				{"type": "tool_use", "id": "t1", "name": "search", "input": {"q": "go"}, "thoughtSignature": "CLAUDE_SIG_1234567890"}
			]},
			{"role": "user", "content": "hi"}
		]
	}`)
	req, _, err := svc.ClaudeRequestFromObject(context.Background(), mustCompatObject(t, body))
	if err != nil {
		t.Fatalf("ClaudeRequestFromObject: %v", err)
	}
	if req.SystemInstruction == nil || len(req.SystemInstruction.Parts) != 1 || req.SystemInstruction.Parts[0]["text"] != "Sys A" {
		t.Fatalf("claudeTexts system block lost: %+v", req.SystemInstruction)
	}
	// thoughtSignature must be at top-level part, NOT inside functionCall.
	fcPart := req.Contents[0].Parts[0]
	if fcPart["thoughtSignature"] != "CLAUDE_SIG_1234567890" {
		t.Fatalf("thoughtSignature missing at part level: %+v", fcPart)
	}
	if fcMap, _ := fcPart["functionCall"].(map[string]any); fcMap["thoughtSignature"] != nil {
		t.Fatalf("thoughtSignature must not be nested inside functionCall")
	}
	if tc, _ := req.GenerationConfig["thinkingConfig"].(map[string]any); tc["thinkingLevel"] != 3 {
		t.Fatalf("adaptive thinking expected level 3, got %#v", req.GenerationConfig["thinkingConfig"])
	}

	// ClaudeResponseWithContext clamps negative input_tokens and ClaudeStreamWithContext returns tool_use stop_reason.
	gemini := map[string]any{
		"candidates": []any{map[string]any{
			"finishReason": "STOP",
			"content": map[string]any{
				"role":  "model",
				"parts": []any{map[string]any{"functionCall": map[string]any{"id": "t1", "name": "f", "args": map[string]any{}}}},
			},
		}},
		"usageMetadata": map[string]any{
			"promptTokenCount":        10,
			"cachedContentTokenCount": 50,
			"candidatesTokenCount":    5,
		},
	}
	cresp := ClaudeResponseWithContext(t.Context(), gemini, "claude-test")
	if cresp["usage"].(map[string]any)["input_tokens"] != 0 {
		t.Fatalf("expected input_tokens clamped to 0, got %v", cresp["usage"])
	}
	frames := make(chan map[string]any, 1)
	frames <- gemini
	close(frames)
	stopReason := ""
	for ev := range ClaudeStreamWithContext(t.Context(), frames, "claude-test") {
		if ev.Event == "message_delta" {
			stopReason, _ = ev.Data["delta"].(map[string]any)["stop_reason"].(string)
		}
	}
	if stopReason != "tool_use" {
		t.Fatalf("ClaudeStreamWithContext stop_reason = %q, want tool_use", stopReason)
	}
}

func TestResponsesCompatRegressions(t *testing.T) {
	svc := &Service{}
	body := []byte(`{
		"model": "gemini-3.7-flash",
		"input": [
			{"type": "message", "role": "developer", "content": "Dev rules"},
			{"type": "message", "role": "user", "content": "hello"},
			{"type": "function_call", "call_id": "call_9", "name": "lookup", "arguments": "{\"k\":1}"},
			{"type": "function_call_output", "call_id": "call_9", "output": "{\"ok\":true}"}
		]
	}`)
	req, _, err := svc.ResponsesRequestFromObject(context.Background(), mustCompatObject(t, body))
	if err != nil {
		t.Fatalf("ResponsesRequestFromObject: %v", err)
	}
	if req.SystemInstruction == nil || req.SystemInstruction.Parts[0]["text"] != "Dev rules" {
		t.Fatalf("developer message not added to SystemInstruction: %+v", req.SystemInstruction)
	}
	if len(req.Contents) != 3 {
		t.Fatalf("expected 3 turns, got %d", len(req.Contents))
	}
	fr := req.Contents[2].Parts[0]["functionResponse"].(map[string]any)
	if fr["name"] != "lookup" {
		t.Fatalf("function_call_output failed to resolve call name from call_id: %+v", fr)
	}

	// ResponsesStreamWithContext: stable msgID, incrementing output_index, and done events.
	frames := make(chan map[string]any, 2)
	frames <- map[string]any{
		"candidates": []any{map[string]any{
			"content": map[string]any{"role": "model", "parts": []any{map[string]any{"text": "Hello "}}},
		}},
	}
	frames <- map[string]any{
		"candidates": []any{map[string]any{
			"finishReason": "STOP",
			"content": map[string]any{"role": "model", "parts": []any{
				map[string]any{"text": "world"},
				map[string]any{"functionCall": map[string]any{"id": "c1", "name": "ping", "args": map[string]any{}}},
			}},
		}},
	}
	close(frames)

	var msgID string
	sawTextDone := false
	sawPartDone := false
	sawMsgItemDone := false
	fcOutputIdx := -1
	for ev := range ResponsesStreamWithContext(t.Context(), frames, "gpt-5") {
		switch ev.Event {
		case "response.output_item.added":
			item := ev.Data["item"].(map[string]any)
			if item["type"] == "message" {
				msgID = item["id"].(string)
			}
			if item["type"] == "function_call" {
				fcOutputIdx = ev.Data["output_index"].(int)
			}
		case "response.output_text.delta":
			if ev.Data["item_id"] != msgID {
				t.Fatalf("delta item_id %v != message id %q", ev.Data["item_id"], msgID)
			}
		case "response.output_text.done":
			sawTextDone = ev.Data["item_id"] == msgID && ev.Data["text"] == "Hello world"
		case "response.content_part.done":
			sawPartDone = ev.Data["item_id"] == msgID
		case "response.output_item.done":
			item := ev.Data["item"].(map[string]any)
			if item["type"] == "message" && item["id"] == msgID {
				sawMsgItemDone = true
			}
		}
	}
	if !sawTextDone || !sawPartDone || !sawMsgItemDone {
		t.Fatalf("missing message done events: text=%v part=%v item=%v", sawTextDone, sawPartDone, sawMsgItemDone)
	}
	if fcOutputIdx != 1 {
		t.Fatalf("expected function_call output_index=1 after message 0, got %d", fcOutputIdx)
	}
}

func TestResponseCodeTupleFields(t *testing.T) {
	type object = map[string]any
	for _, tc := range []struct {
		code, result any
		want         object
	}{
		{"", "ok", object{
			"executableCode":      object{"language": "PYTHON", "code": ""},
			"codeExecutionResult": object{"outcome": "OUTCOME_OK", "output": "ok"},
		}},
		{[]any{}, []any(nil), object{"executableCode": object{}, "codeExecutionResult": object{}}},
		{[]any{"1"}, []any{"2", nil, "r"}, object{
			"executableCode":      object{"language": "PYTHON"},
			"codeExecutionResult": object{"outcome": "OUTCOME_FAILED", "output": nil, "id": "r"},
		}},
		{[]any{2, "a", "c"}, []any{json.Number("3"), 0, 9}, object{
			"executableCode":      object{"language": "LANGUAGE_UNSPECIFIED", "code": "a", "id": "c"},
			"codeExecutionResult": object{"outcome": "OUTCOME_DEADLINE_EXCEEDED", "output": 0},
		}},
		{[]any{"2", nil, ""}, []any{0}, object{
			"executableCode":      object{"language": "2", "code": nil},
			"codeExecutionResult": object{"outcome": "OUTCOME_UNSPECIFIED"},
		}},
		{true, []any{"03"}, object{"codeExecutionResult": object{"outcome": "03"}}},
		{[]any{nil}, []any{nil}, object{
			"executableCode":      object{"language": "PYTHON"},
			"codeExecutionResult": object{"outcome": "OUTCOME_OK"},
		}},
	} {
		got := EncodeResponsePart(domain.ResponsePart{ExecutableCode: tc.code, CodeExecutionResult: tc.result})
		if !reflect.DeepEqual(got, tc.want) {
			t.Errorf("code=%#v result=%#v: got %#v, want %#v", tc.code, tc.result, got, tc.want)
		}
	}
}

func TestMediaSSRFAndDataURLAndResponseEnumsAndStats(t *testing.T) {
	// SSRF protection: loopback server must be blocked.
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("secret"))
	}))
	defer ts.Close()
	if _, _, err := FetchRemoteMedia(context.Background(), ts.URL+"/secret.png", ""); err == nil {
		t.Fatalf("expected SSRF block for loopback URL %s", ts.URL)
	}

	mime, data, err := ParseDataURL("DATA:text/plain;charset=utf-8;base64,SGVsbG8=")
	if err != nil || mime != "text/plain" || data != "SGVsbG8=" {
		t.Fatalf("ParseDataURL = (%q, %q, %v)", mime, data, err)
	}

	// Executable code & result enum strings.
	part := EncodeResponsePart(domain.ResponsePart{
		ExecutableCode:      []any{1, "print(1)"},
		CodeExecutionResult: []any{1, "1"},
	})
	ec := part["executableCode"].(map[string]any)
	cer := part["codeExecutionResult"].(map[string]any)
	if ec["language"] != "PYTHON" || cer["outcome"] != "OUTCOME_OK" {
		t.Fatalf("unexpected code execution encoding: %#v", part)
	}

	// Recorded model IDs must be normalized before taking a snapshot.
	st := NewStats("", false, "UTC")
	st.Record("models/gemini-3.7-flash", "success", map[string]any{"prompt_tokens": 10, "completion_tokens": 5, "total_tokens": 15}, "STOP")
	if got := st.Snapshot()["gemini-3.7-flash"]; got.TotalTokens != 15 || got.Requests != 1 {
		t.Fatalf("expected counters for normalized model id, got %#v", got)
	}
}

func TestResponsesBudgetKeepsOnlyAdmittedStreamOutput(t *testing.T) {
	const prior, visible = "prior", "accepted"
	for _, tc := range []struct {
		name    string
		thought bool
		next    map[string]any
	}{
		{"text", false, map[string]any{"text": "rejected"}},
		{"summary", true, map[string]any{"thought": true, "text": "rejected"}},
		{"new summary", false, map[string]any{"thought": true, "text": "rejected"}},
		{"tool", false, map[string]any{"functionCall": map[string]any{"name": "rejected"}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			budget := requestmemory.NewBudget(3 * (len(prior) + len(visible)))
			mem := requestmemory.NewRequest(budget)
			defer mem.Close()
			tracker := requestctx.NewTracker(time.Now())
			ctx := requestctx.WithTracker(mem.Context(t.Context()), tracker)
			frames := make(chan map[string]any, 1)
			frames <- map[string]any{"candidates": []any{map[string]any{
				"finishReason": "STOP", "content": map[string]any{"parts": []any{
					map[string]any{"text": prior, "thought": !tc.thought},
					map[string]any{"text": visible, "thought": tc.thought}, tc.next,
				}},
			}}}
			close(frames)
			var added, failed int
			var done []any
			var response map[string]any
			for e := range ResponsesStreamWithContext(ctx, frames, "fixture") {
				if failed != 0 {
					t.Fatalf("event after terminal failure: %s", e.Event)
				}
				data, err := json.Marshal(e.Data)
				if err != nil || strings.Contains(string(data), "rejected") {
					t.Fatalf("rejected delta or invalid event: %s (%v)", data, err)
				}
				switch e.Event {
				case "response.output_item.added":
					added++
				case "response.output_item.done":
					done = append(done, pickMap(e.Data, "item"))
				case "response.failed":
					failed++
					response = pickMap(e.Data, "response")
				}
			}
			if added != 2 || len(done) != 2 || failed != 1 || response["status"] != "failed" || tracker.Outcome().ErrorCode != 503 || budget.Rejections() != 1 {
				t.Fatalf("unbalanced output: added=%d done=%d failed=%d history=%+v", added, len(done), failed, tracker.Outcome())
			}
			output := pickList(response, "output")
			item := asMap(done[1])
			if !reflect.DeepEqual(output, done) || asMap(done[0])["status"] != "completed" || item["status"] != "incomplete" {
				t.Fatalf("failure snapshot does not match accepted items: done=%v output=%v", done, output)
			}
			field := "content"
			if tc.thought {
				field = "summary"
			}
			parts := pickList(item, field)
			if len(parts) != 1 || asMap(parts[0])["text"] != visible {
				t.Fatalf("partial item differs from the accepted output: item=%v output=%v", item, output)
			}
		})
	}
}

func TestCompatibilityListErrorOrderAndCount(t *testing.T) {
	parts := make([]any, 2048)
	parts[0] = map[string]any{"text": "fixture"}
	turn := map[string]any{"role": "user", "content": parts}
	const want = "2050 validation errors: messages.0.content.str: Input should be a valid string; " +
		"messages.0.content.list[dict[str,any]].1: Input should be a valid dictionary; " +
		"messages.0.content.list[dict[str,any]].2: Input should be a valid dictionary"
	for _, kind := range []GenerationShape{ChatCompletionShape, ClaudeMessageShape} {
		body := map[string]any{
			"model": "fixture", "messages": []any{turn, nil}, "tools": []any{false}, "stream": json.Number("1.0"),
		}
		err := NormalizeGenerationShape(body, kind)
		if err == nil || err.Error() != want || body["stream"] != true {
			t.Fatalf("shape %d: %v, stream %v", kind, err, body["stream"])
		}
	}
	body := map[string]any{"model": "fixture", "input": "text", "include": []any{"a", false}, "store": "yes"}
	if err := NormalizeGenerationShape(body, ResponseShape); err == nil ||
		err.Error() != "1 validation error: include.1: Input should be a valid string" || body["store"] != "yes" {
		t.Fatalf("responses: %v, store %v", err, body["store"])
	}
}

func TestCompatGenerationOptions(t *testing.T) {
	svc := &Service{}
	format := map[string]any{"type": "json_schema", "schema": map[string]any{"type": "string"}, "description": " note "}
	raw := map[string]any{
		"model": "fixture", "messages": []any{map[string]any{"role": "user", "content": "hi"}}, "input": "hi",
		"temperature": 0, "top_p": json.Number("0.25"), "stop": []any{"", " ", "end", "end"}, "stop_sequences": []any{"quit"},
		"response_format": map[string]any{"type": "json_schema", "json_schema": format},
		"text":            map[string]any{"format": format}, "output_config": map[string]any{"format": format},
	}
	for _, tc := range []struct {
		name    string
		convert func(context.Context, map[string]any) (*GeminiRequest, string, error)
		stops   []string
	}{
		{"chat", svc.OpenAIRequestFromObject, []string{" ", "end", "end"}},
		{"responses", svc.ResponsesRequestFromObject, nil},
		{"messages", svc.ClaudeRequestFromObject, []string{"quit"}},
	} {
		req, _, err := tc.convert(t.Context(), raw)
		if err != nil {
			t.Fatal(tc.name, err)
		}
		want := map[string]any{"temperature": 0.0, "topP": 0.25, "responseMimeType": "application/json", "responseSchema": format["schema"]}
		if tc.name != "messages" {
			want["_response_schema_note"] = " note "
		}
		stops := ExtractStopSequences(req)
		if !reflect.DeepEqual(stops, tc.stops) {
			t.Fatal(tc.name, stops)
		}
		if len(stops) > 0 {
			want["stopSequences"] = tc.stops
			stops[0] = "mutated"
		}
		if !reflect.DeepEqual(req.GenerationConfig, want) {
			t.Errorf("%s: %#v", tc.name, req.GenerationConfig)
		}
	}
}
