package application

import (
	"context"
	"strings"
	"testing"
)

func TestPythonCompatibilityPreflight(t *testing.T) {
	s := &Service{}
	for _, tc := range []struct{ proto, excerpt, body string }{
		{"responses", "item_reference", `{"input":[{"role":"user","content":"read"},{"id":"item_1"}]}`},
		{"responses", "file_search_call", `{"input":[{"type":"file_search_call","status":"completed","results":[{"text":"source"}]}]}`},
		{"responses", "reasoning_text", `{"input":[{"status":"completed","type":"reasoning","summary":[],"content":[{"type":"reasoning_text","text":"old context"}]}]}`},
		{"responses", "custom_tool_call", `{"input":[{"type":"custom_tool_call","name":"runner","call_id":"c","input":"data"}]}`},
		{"responses", "namespaced", `{"input":"hi","tools":[{"type":"namespace","name":"ops","description":"ops","tools":[{"type":"function","name":"query","parameters":{}}]}]}`},
		{"responses", "custom tool", `{"input":"hi","tools":[{"type":"custom","name":"format"}],"tool_choice":{"type":"custom","name":"format"}}`},
		{"chat", "allowed_tools", `{"messages":[{"role":"user","content":"hi"}],"tool_choice":{"type":"allowed_tools","allowed_tools":{"mode":"required","tools":[{"type":"custom","custom":{"name":"x"}}]}}}`},
		{"chat", "custom tool", `{"messages":[{"role":"user","content":"hi"}],"tools":[{"type":"custom","custom":{"name":"format"}}],"tool_choice":{"type":"custom","custom":{"name":"format"}}}`},
		{"claude", "tool_reference", `{"messages":[{"role":"user","content":[{"type":"tool_result","tool_use_id":"a","content":[{"type":"tool_reference","tool_name":"read"}]}]}]}`},
		{"claude", "search_result", `{"messages":[{"role":"user","content":[{"type":"search_result","source":"a","title":"b","content":[]}]}]}`},
		{"claude", "citations", `{"messages":[{"role":"user","content":[{"type":"document","source":{"type":"text","media_type":"text/plain","data":"x"},"citations":{"enabled":true}}]}]}`},
		{"claude", "redacted_thinking", `{"messages":[{"role":"assistant","content":[{"type":"redacted_thinking","data":"opaque"}]}]}`},
		{"claude", ".strict", `{"messages":[{"role":"user","content":"hi"}],"tools":[{"name":"fn","strict":true,"input_schema":{"type":"object"}}]}`},
		{"claude", "allowed_callers", `{"messages":[{"role":"user","content":"hi"}],"tools":[{"name":"fn","allowed_callers":["code_execution_20260120"],"input_schema":{"type":"object"}}]}`},
		{"claude", "source.url", `{"messages":[{"role":"user","content":[{"type":"tool_result","tool_use_id":"a","content":[{"type":"image","source":{"type":"url","url":"http://127.0.0.1/x.png"}}]}]}]}`},
	} {
		t.Run(tc.proto+"/"+tc.excerpt, func(t *testing.T) {
			raw, err := ParseRawMap([]byte(tc.body))
			if err != nil {
				t.Fatal(err)
			}
			raw["model"] = "fixture"
			switch tc.proto {
			case "claude":
				_, _, err = s.ClaudeRequestFromObject(context.Background(), raw)
			case "responses":
				_, _, err = s.ResponsesRequestFromObject(context.Background(), raw)
			default:
				_, _, err = s.OpenAIRequestFromObject(context.Background(), raw)
			}
			if err == nil || !strings.Contains(err.Error(), tc.excerpt) {
				t.Errorf("want %q, got %v", tc.excerpt, err)
			}
		})
	}
}

func TestPythonClaudeDocumentToolOutput(t *testing.T) {
	r, _, err := (&Service{}).ClaudeRequestFromObject(context.Background(), mustCompatObject(t, []byte(`{"model":"fixture","messages":[{"role":"user","content":[{"type":"tool_result","tool_use_id":"id_1","content":[{"type":"text","text":"one"},{"type":"document","source":{"type":"content","content":[{"type":"text","text":"two"},{"type":"text","text":"three"}]}},{"type":"document","source":{"type":"base64","media_type":"application/pdf","data":"JVBERi0="}}]}]}]}`)))
	if err != nil {
		t.Fatal(err)
	}
	parts := r.Contents[0].Parts
	if len(parts) != 2 || pickString(pickMap(pickMap(parts[0], "functionResponse"), "response"), "result") != "one\ntwo\nthree" || pickString(pickMap(parts[1], "inlineData"), "data") != "JVBERi0=" {
		t.Fatalf("incorrect tool result or missing PDF: %#v", parts)
	}
}

func TestPythonResponsesMetadataBounds(t *testing.T) {
	r := BuildResponsesOptions(map[string]any{"instructions": strings.Repeat("中", 5500), "metadata": map[string]any{strings.Repeat("中", 60): strings.Repeat("😀", 510)}}, nil)
	if r.HasInstructions || !r.HasMetadata {
		t.Fatalf("must bound UTF-8 bytes for instructions, but code points for metadata: instructions=%v metadata=%v", r.HasInstructions, r.HasMetadata)
	}
	r = BuildResponsesOptions(map[string]any{"metadata": map[string]any{}, "instructions": ""}, nil)
	if r.HasMetadata || r.HasInstructions {
		t.Fatalf("empty metadata/instructions should not be echoed")
	}
}
func TestPythonResponsesRoundTripThought(t *testing.T) {
	r, _, err := (&Service{}).ResponsesRequestFromObject(context.Background(), mustCompatObject(t, []byte(`{"model":"fixture","input":[{"type":"reasoning","summary":[{"type":"summary_text","text":"a"},{"type":"summary_text","text":"b"}],"extra_content":{"google":{"thought_signature":"aGVsbG8="}}},{"role":"user","content":"continue"}]}`)))
	if err != nil {
		t.Fatal(err)
	}
	p := r.Contents[0].Parts[0]
	if p["text"] != "ab" || p["thoughtSignature"] != "aGVsbG8=" {
		t.Fatalf("altered reasoning history: %v", p)
	}
}

func TestPythonClaudeStartUsage(t *testing.T) {
	frames := make(chan map[string]any, 2)
	frames <- map[string]any{"candidates": []any{map[string]any{"content": map[string]any{"parts": []any{map[string]any{"text": "a"}}}}}, "usageMetadata": map[string]any{"promptTokenCount": 17, "cachedContentTokenCount": 5}}
	frames <- map[string]any{"candidates": []any{map[string]any{"finishReason": "STOP"}}, "usageMetadata": map[string]any{"promptTokenCount": 23, "candidatesTokenCount": 2}}
	close(frames)
	var first, last map[string]any
	for e := range ClaudeStreamWithContext(t.Context(), frames, "fixture") {
		switch e.Event {
		case "message_start":
			first = pickMap(pickMap(e.Data, "message"), "usage")
		case "message_delta":
			last = pickMap(e.Data, "usage")
		}
	}
	if first["input_tokens"] != 12 || first["cache_read_input_tokens"] != 5 || first["output_tokens"] != 1 || last["input_tokens"] != 23 || last["cache_read_input_tokens"] != 0 || last["output_tokens"] != 2 {
		t.Fatalf("incorrect message_start usage=%v terminal usage=%v", first, last)
	}
}

func TestPythonIncompleteTerminal(t *testing.T) {
	// Neither a syntactically complete call nor EOF is a model confirmation.
	body := map[string]any{"candidates": []any{map[string]any{"content": map[string]any{"parts": []any{map[string]any{"text": "partial"}, map[string]any{"functionCall": map[string]any{"id": "a", "name": "read", "args": map[string]any{}}}}}}}}
	chat := asMap(pickList(OpenAIResponseWithContext(t.Context(), body, "fixture"), "choices")[0])
	if chat["finish_reason"] != "length" || pickMap(chat, "message")["tool_calls"] != nil {
		t.Errorf("unconfirmed Chat call: %v", chat)
	}
	claude := ClaudeResponseWithContext(t.Context(), body, "fixture")
	if claude["stop_reason"] != "max_tokens" || len(pickList(claude, "content")) != 1 {
		t.Errorf("unconfirmed Claude call: %v", claude)
	}
	res := ResponsesResponseWithContext(t.Context(), body, "fixture")
	if res["status"] != "incomplete" || len(pickList(res, "output")) != 1 {
		t.Errorf("unconfirmed Responses call: %v", res)
	}
	for _, mk := range []func() map[string]any{func() map[string]any { return map[string]any{} }, func() map[string]any {
		return map[string]any{"candidates": []any{map[string]any{"content": map[string]any{"parts": []any{map[string]any{"text": "partial"}}}}}}
	}} {
		src := func() chan map[string]any { ch := make(chan map[string]any, 1); ch <- mk(); close(ch); return ch }
		rs := ""
		for e := range ResponsesStreamWithContext(t.Context(), src(), "fixture") {
			if strings.HasPrefix(e.Event, "response.") {
				rs = e.Event
			}
		}
		if rs != "response.incomplete" {
			t.Errorf("Responses delivered %q at EOF", rs)
		}
		cs := ""
		for e := range ClaudeStreamWithContext(t.Context(), src(), "fixture") {
			if e.Event == "message_delta" {
				cs = pickString(pickMap(e.Data, "delta"), "stop_reason")
			}
		}
		if cs != "max_tokens" {
			t.Errorf("Claude delivered %q at EOF", cs)
		}
		ch := ""
		for e := range OpenAIStreamWithContext(t.Context(), src(), "fixture", false) {
			choices := pickList(e.Data, "choices")
			if len(choices) > 0 {
				if x := pickString(asMap(choices[0]), "finish_reason"); x != "" {
					ch = x
				}
			}
		}
		if ch != "length" {
			t.Errorf("Chat delivered %q at EOF", ch)
		}
	}
}

func TestPythonTerminalReasoningSummary(t *testing.T) {
	sig := "Zml4dHVyZS1zaWduYXR1cmU="
	frame := map[string]any{"candidates": []any{map[string]any{"finishReason": "MAX_TOKENS", "content": map[string]any{"parts": []any{map[string]any{"text": "before"}, map[string]any{"thought": true, "text": "", "thoughtSignature": sig}, map[string]any{"functionCall": map[string]any{"name": "never_execute"}}}}}}}
	ch := make(chan map[string]any, 1)
	ch <- frame
	close(ch)
	var stream map[string]any
	for e := range ResponsesStreamWithContext(t.Context(), ch, "fixture") {
		if e.Event == "response.incomplete" {
			stream = pickMap(e.Data, "response")
		}
	}
	for _, result := range []map[string]any{ResponsesResponseWithContext(t.Context(), frame, "fixture"), stream} {
		items := pickList(result, "output")
		if len(items) != 2 {
			t.Fatalf("items=%v", items)
		}
		thought := asMap(items[1])
		summary := pickList(thought, "summary")
		if asMap(items[0])["status"] != "completed" || thought["status"] != "incomplete" || len(summary) != 1 || asMap(summary[0])["text"] != "" || claudeBlockSignature(thought) != sig {
			t.Errorf("last actual item must keep status and exact empty summary; got %v", items)
		}
	}
}

func TestPythonSupportedCompatibilityInputs(t *testing.T) {
	svc := &Service{}
	body := `{"model":"fixture","conversation":{},"prompt":{},"instructions":"flat","max_output_tokens":"37","input":[{"type":"item_reference","id":""},{"type":"compaction","encrypted_content":" "},{"type":"file_search_call","status":"incomplete","results":[{"text":"draft"}]},{"type":"message","role":"developer","content":"rules"},{"type":"message","role":"user","content":"hi"}],"tools":[],"text":{"format":{"type":"json_schema","schema":{"type":"object"},"description":"wrapper guidance"}}}`
	r, _, err := svc.ResponsesRequestFromObject(context.Background(), mustCompatObject(t, []byte(body)))
	if err != nil {
		t.Fatal(err)
	}
	if r.Tools == nil || r.GenerationConfig["maxOutputTokens"] != 37 || r.GenerationConfig["_response_schema_note"] != "wrapper guidance" || !BuildResponsesOptions(r.Raw, r).HasMaxOutputTokens {
		t.Fatalf("valid Responses receipt or config lost %+v", r)
	}
	chat, _, err := svc.OpenAIRequestFromObject(context.Background(), mustCompatObject(t, []byte(`{"model":"fixture","messages":[{"role":"assistant","content":"known","refusal":"known"},{"role":"assistant","content":"text","refusal":"reason"}],"tools":[{"type":"function","name":"read","function":{"description":"query"},"parameters":{"type":"object"}}],"tool_choice":{"type":"allowed_tools","allowed_tools":{"mode":"required","tools":[{"type":"custom","name":"wrong"},{"type":"function","function":{"name":"read"}}]}},"max_completion_tokens":null,"max_tokens":12,"logprobs":false,"top_logprobs":2}`)))
	if err != nil {
		t.Fatal(err)
	}
	fc := pickMap(chat.ToolConfig, "functionCallingConfig")
	names := pickList(fc, "allowedFunctionNames")
	if len(chat.Contents[0].Parts) != 1 || len(chat.Contents[1].Parts) != 2 || chat.Contents[1].Parts[1]["text"] != "reason" || fc["mode"] != "AUTO" || len(names) != 1 || names[0] != "read" || chat.GenerationConfig["maxOutputTokens"] != 12 || chat.GenerationConfig["logprobs"] != nil {
		t.Fatalf("Chat selection/history/config changed %#v / %#v / %#v", fc, chat.GenerationConfig, chat.Contents)
	}
	decl := asMap(pickList(chat.Tools[0], "functionDeclarations")[0])
	if decl["name"] != "read" || decl["description"] != "query" || decl["parameters"] == nil {
		t.Fatal(decl)
	}
	_, _, err = svc.ClaudeRequestFromObject(context.Background(), mustCompatObject(t, []byte(`{"model":"fixture","tools":[{"name":"blocked","strict":true,"input_schema":{"type":"object"}},{"name":"selected","input_schema":{"type":"object"}}],"tool_choice":{"type":"tool","name":"selected"},"messages":[{"role":"user","content":[{"type":"text","text":"ok"}]}]}`)))
	if err != nil {
		t.Fatal("unselected declaration should not reject", err)
	}
}

func TestPythonClaudeBinaryOutputIsANotice(t *testing.T) {
	for _, media := range []string{"image/png", "audio/wav"} {
		frame := map[string]any{"candidates": []any{map[string]any{"finishReason": "STOP", "content": map[string]any{"parts": []any{map[string]any{"text": "caption"}, map[string]any{"inlineData": map[string]any{"mimeType": media, "data": "ZW5jb2RlZC1maXh0dXJl"}}, map[string]any{"text": "followup"}}}}}}
		blocks := pickList(ClaudeResponseWithContext(t.Context(), frame, "fixture"), "content")
		if len(blocks) != 3 || !strings.Contains(pickString(asMap(blocks[1]), "text"), "native Gemini endpoint") {
			t.Fatalf("expected separate text notice: %v", blocks)
		}
		c := make(chan map[string]any, 1)
		c <- frame
		close(c)
		var texts []string
		for e := range ClaudeStreamWithContext(t.Context(), c, "fixture") {
			if e.Event == "content_block_delta" {
				texts = append(texts, pickString(pickMap(e.Data, "delta"), "text"))
			}
		}
		joined := strings.Join(texts, "")
		if strings.Contains(joined, "ZW5jb2Rl") || !strings.Contains(joined, "native Gemini endpoint") || len(texts) != 3 {
			t.Fatal(texts)
		}
	}
}

func TestPythonLegacyChatAndAmbiguousOutput(t *testing.T) {
	r, _, err := (&Service{}).OpenAIRequestFromObject(context.Background(), mustCompatObject(t, []byte(`{"model":"fixture","messages":[{"role":"assistant","function_call":{"name":"read","arguments":"{}"}},{"role":"function","name":"read","content":"old result"},{"role":"assistant","tool_calls":[{"id":"id1","function":{"name":"fresh","arguments":"{}"}}]},{"role":"tool","tool_call_id":"id1","name":"obsolete","content":"new result"}]}`)))
	if err != nil {
		t.Fatal(err)
	}
	if r.Contents[0].Parts[0]["text"] != `{"tool_call":{"name":"read","id":null,"payload":"{}"}}` || r.Contents[1].Parts[0]["text"] != `{"tool_result":{"name":"read","id":null,"payload":{"result":"old result"}}}` || pickMap(r.Contents[3].Parts[0], "functionResponse")["name"] != "fresh" {
		t.Fatal(r.Contents)
	}
	r, _, err = (&Service{}).ResponsesRequestFromObject(context.Background(), mustCompatObject(t, []byte(`{"model":"fixture","input":[{"type":"function_call","call_id":"c","name":"A","arguments":"{}"},{"type":"function_call","call_id":"c","name":"B","arguments":"{}"},{"type":"function_call_output","call_id":"c","output":"ambiguous result"}]}`)))
	if err != nil {
		t.Fatal(err)
	}
	last := r.Contents[len(r.Contents)-1].Parts[0]
	if last["functionResponse"] != nil || !strings.Contains(pickString(last, "text"), "ambiguous result") {
		t.Fatalf("ambiguous owner misattributed: %v", last)
	}
}

// These working Go extensions are retained rather than removing functionality
// solely to imitate the old Python rejection or projection-only behavior.
func TestCompatRetainedGoExtensions(t *testing.T) {
	s := &Service{}
	r, _, err := s.ResponsesRequestFromObject(context.Background(), mustCompatObject(t, []byte(`{"model":"fixture","input":[{"role":"user","content":[{"type":"input_audio","input_audio":{"data":"QUJD","format":"wav"}}]}]}`)))
	if err != nil {
		t.Fatal(err)
	}
	if p := pickMap(r.Contents[0].Parts[0], "inlineData"); p["data"] != "QUJD" || p["mimeType"] != "audio/wav" {
		t.Fatal(p)
	}
	c, _, err := s.ClaudeRequestFromObject(context.Background(), mustCompatObject(t, []byte(`{"model":"fixture","messages":[{"role":"user","content":"hello"}],"output_config":{"format":{"type":"json_schema","schema":{"type":"object","properties":{"a":{"type":"string"}}}}}}`)))
	if err != nil || c.GenerationConfig["responseSchema"] == nil || c.GenerationConfig["responseMimeType"] != "application/json" {
		t.Fatal(c, err)
	}
}
