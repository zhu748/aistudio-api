package application

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"aistudioapi/internal/accounts"
	"aistudioapi/internal/config"
	"aistudioapi/internal/domain"
	"aistudioapi/internal/gateway"
	"aistudioapi/internal/requestctx"
	"aistudioapi/internal/rotator"
	"aistudioapi/internal/signatures"
	"aistudioapi/internal/transport"
	"aistudioapi/internal/waa"
	"aistudioapi/internal/wire"
)

func TestWave3BToolsAssemblerAndLongFunctionNameRestore(t *testing.T) {
	// 1. OutToolAssembler coalesces IDs, keeps post-call suffix ordered, and strips calls on BlockTools.
	asm := NewOutToolAssembler()
	lead := asm.Feed([]OutPart{
		{Part: map[string]any{"text": "lead"}},
		{Part: map[string]any{"functionCall": map[string]any{"id": "c1", "name": "fn", "args": map[string]any{}}}},
		{Part: map[string]any{"functionCall": map[string]any{"id": "c1", "name": "fn", "args": map[string]any{"x": 1}}}},
		{Part: map[string]any{"text": "tail"}},
	})
	if len(lead) != 1 || lead[0].Part["text"] != "lead" {
		t.Fatalf("expected only lead emitted before STOP, got %#v", lead)
	}
	fin := asm.Finish(wire.FinishStop, true)
	if len(fin) != 2 || fin[0].Part["functionCall"].(map[string]any)["args"].(map[string]any)["x"] != 1 || fin[1].Part["text"] != "tail" {
		t.Fatalf("expected coalesced call + tail in order, got %#v", fin)
	}

	asm2 := NewOutToolAssembler()
	asm2.Feed([]OutPart{
		{Part: map[string]any{"functionCall": map[string]any{"id": "c2", "name": "bad", "args": map[string]any{}}}},
		{Part: map[string]any{"text": "safe_caption"}},
	})
	safe := asm2.BlockTools()
	if len(safe) != 1 || safe[0].Part["text"] != "safe_caption" {
		t.Fatalf("expected safe caption after BlockTools, got %#v", safe)
	}

	// 2. >63-char function name restore + allowedFunctionNames wire shortening.
	longName := "mcp_very_long_server_namespace_and_operation_name_exceeding_sixty_three_bytes"
	shortName := wire.WireFunctionName(longName)
	if shortName == longName {
		t.Fatalf("expected %q shortened by WireFunctionName", longName)
	}
	tools := []map[string]any{{
		"functionDeclarations": []any{
			map[string]any{"name": longName, "description": "long tool"},
		},
	}}
	restore := ExtractFunctionNameRestore(tools)
	if restore[shortName] != longName {
		t.Fatalf("restore map = %#v, want %s -> %s", restore, shortName, longName)
	}
	_, toolCfg, err := normalizeTools(tools, map[string]any{
		"functionCallingConfig": map[string]any{
			"mode":                 "ANY",
			"allowedFunctionNames": []any{longName},
		},
	})
	if err != nil {
		t.Fatalf("normalizeTools: %v", err)
	}
	if !strings.Contains(wire.CompactJSON(toolCfg), shortName) {
		t.Fatalf("expected allowedFunctionNames shortened to %s, got %#v", shortName, toolCfg)
	}

	out := &domain.ModelOutput{
		Candidates: []domain.Candidate{{
			OrderedParts: []domain.ResponsePart{{
				FunctionCall: map[string]any{"name": shortName, "args": map[string]any{"k": "v"}},
			}},
		}},
	}
	RestoreOutputFunctionNames(out, restore)
	if out.Candidates[0].OrderedParts[0].FunctionCall["name"] != longName {
		t.Fatalf("expected restored tool name %q, got %#v", longName, out.Candidates[0].OrderedParts[0].FunctionCall["name"])
	}
}

func TestWave3B403ReplayEmptyStreamDiagnosticAndCancelCredit(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("AISTUDIO_CONFIG_FILE", filepath.Join(tmp, "config.yaml"))
	if err := config.Update(func(doc map[string]any) error {
		doc["rotator"] = map[string]any{"max_retries": 3}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	store, err := accounts.NewStore(filepath.Join(tmp, "accounts"))
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Create(accounts.Meta{ID: "a1", Name: "A1", Tier: "Free", Enabled: true}, map[string]string{
		"SAPISID": "cookie-1",
		"SIDCC":   "sidcc-1",
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Activate("a1", nil); err != nil {
		t.Fatal(err)
	}
	rot := rotator.New(store, filepath.Join(tmp, "state.json"), false)

	var mintCalls atomic.Int32
	signerSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mintCalls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true,"proof":"waa-proof"}`))
	}))
	defer signerSrv.Close()

	var mode atomic.Int32 // 0 = [403,403,200], 1 = empty 200 stream, 2 = cancel after chunk
	var upstreamAttempts atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		att := upstreamAttempts.Add(1)
		switch mode.Load() {
		case 0:
			if att <= 2 {
				http.Error(w, "permission denied", http.StatusForbidden)
				return
			}
			txt := "ok after replay"
			cand := make([]any, wire.CandFinishReason+1)
			cand[0] = (&wire.Content{Role: "model", Parts: []*wire.Part{{Text: &txt}}}).ToWire()
			cand[wire.CandFinishReason] = wire.FinishStop
			enc, _ := json.Marshal([]any{[]any{cand}})
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprintf(w, "[[%s]]", enc)
		case 1:
			cand := make([]any, wire.CandFinishReason+1)
			cand[wire.CandFinishReason] = wire.FinishStop
			enc, _ := json.Marshal([]any{[]any{cand}})
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprintf(w, "[[%s]]", enc)
		case 2:
			txt := "partial answer"
			cand := make([]any, wire.CandFinishReason+1)
			cand[0] = (&wire.Content{Role: "model", Parts: []*wire.Part{{Text: &txt}}}).ToWire()
			enc, _ := json.Marshal([]any{[]any{cand}})
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprintf(w, "[[%s,", enc)
			if fl, ok := w.(http.Flusher); ok {
				fl.Flush()
			}
			select {
			case <-r.Context().Done():
			case <-time.After(2 * time.Second):
			}
		}
	}))
	defer upstream.Close()

	prevGen := transport.GenerateContentURL
	transport.GenerateContentURL = upstream.URL
	t.Cleanup(func() { transport.GenerateContentURL = prevGen })

	mgr := transport.NewManager()
	signer := waa.NewSigner(signerSrv.URL, "")
	sess := gateway.NewSession(mgr, signer)
	sess.BindStore(store)
	_ = sess.SyncActiveAccount(store, "")
	client := gateway.NewClient(sess, mgr, signer, &config.Settings{})
	defer client.Close()
	stats := NewStats(tmp, false, "stats.json")
	svc := NewService(store, rot, client, gateway.NewDiscovery(client), &config.Settings{})
	svc.Stats = stats

	// 1. 403 steps 1-2 replay must reuse Prepared without re-minting proof.
	req := &GeminiRequest{Contents: []GeminiContent{{Role: "user", Parts: []map[string]any{{"text": "hi"}}}}}
	resp, err := svc.GenerateContent(context.Background(), "gemini-2.5-flash", req, nil)
	if err != nil {
		t.Fatalf("GenerateContent after 403 replay: %v", err)
	}
	if !HasBufferedOutput(resp) || mintCalls.Load() != 1 || upstreamAttempts.Load() != 3 {
		t.Fatalf("expected 1 MintProof call + 3 upstream attempts, got mint=%d attempts=%d resp=%#v", mintCalls.Load(), upstreamAttempts.Load(), resp)
	}

	// 2. Empty normal stream emits EmptyOutputDiagnostic and separates diagnostic from STOP SDK terminal.
	mode.Store(1)
	stream, err := svc.StreamGenerateContent(context.Background(), "gemini-2.5-flash", &GeminiRequest{
		Contents: []GeminiContent{{Role: "user", Parts: []map[string]any{{"text": "hi"}}}},
	}, nil, false)
	if err != nil {
		t.Fatalf("StreamGenerateContent: %v", err)
	}
	var frames []map[string]any
	for f := range NativeStreamFrames(context.Background(), stream, true) {
		frames = append(frames, f)
	}
	if len(frames) != 2 {
		t.Fatalf("expected diagnostic + separate empty STOP terminal frame in sdkTerminal mode, got %d: %#v", len(frames), frames)
	}
	if !strings.Contains(wire.CompactJSON(frames[0]), "空回诊断") || len(nativeParts(frames[1])) != 0 || nativeFinishReason(frames[1]) != "STOP" {
		t.Fatalf("unexpected diagnostic/terminal split: %#v", frames)
	}

	// 3. Client cancel after yielded output credits Rotator + Stats as success.
	mode.Store(2)
	beforeSuccess := rot.AllStats()["a1"].Success
	cctx, cancel := context.WithCancel(context.Background())
	stream2, err := svc.StreamGenerateContent(cctx, "gemini-2.5-flash", &GeminiRequest{
		Contents: []GeminiContent{{Role: "user", Parts: []map[string]any{{"text": "hi"}}}},
	}, nil, false)
	if err != nil {
		t.Fatalf("StreamGenerateContent cancel: %v", err)
	}
	firstFrame := <-stream2
	if firstFrame == nil || !HasBufferedOutput(firstFrame) {
		t.Fatalf("expected visible first frame before cancel, got %#v", firstFrame)
	}
	cancel()
	for range stream2 {
	}
	afterSuccess := rot.AllStats()["a1"].Success
	if afterSuccess != beforeSuccess+1 {
		t.Fatalf("expected client cancel after output to credit success (%d -> %d)", beforeSuccess, afterSuccess)
	}
}

func TestWave3CCluster1TTSSchemaAndAntiTruncationSig(t *testing.T) {
	// 1. TTS auto defaults via both wire.BuildRequest and BuildWireRequest.
	wireTTS, err := wire.BuildRequest(wire.BuildRequestParams{
		Model: "gemini-2.5-flash-preview-tts",
		Contents: []*wire.Content{{
			Role:  "user",
			Parts: []*wire.Part{{Text: ptrStr("hello audio")}},
		}},
		MaxTokens: ptrInt(1024),
	})
	if err != nil {
		t.Fatalf("wire.BuildRequest TTS failed: %v", err)
	}
	if modWire := wireTTS.GenerationConfig.Get(wire.GCResponseModalities); wire.CompactJSON(modWire) != "[3]" {
		t.Fatalf("expected TTS response_modalities [3], got %#v", modWire)
	}
	if speechWire := wireTTS.GenerationConfig.Get(wire.GCSpeechConfig); wire.CompactJSON(speechWire) != `[[["Zephyr"]]]` {
		t.Fatalf("expected default Zephyr speech_config, got %s", wire.CompactJSON(speechWire))
	}
	if wireTTS.GenerationConfig.Get(wire.GCThinkingConfig) != nil || wireTTS.GenerationConfig.Get(wire.GCMaxTokens) != nil {
		t.Fatalf("expected speech-only TTS request to strip thinking_config and max_tokens, got thinking=%#v max_tokens=%#v",
			wireTTS.GenerationConfig.Get(wire.GCThinkingConfig), wireTTS.GenerationConfig.Get(wire.GCMaxTokens))
	}

	reqTTS := &GeminiRequest{
		Model: "gemini-3.8-flash-tts",
		Contents: []GeminiContent{{
			Role:  "user",
			Parts: []map[string]any{{"text": "speak"}},
		}},
		GenerationConfig: map[string]any{
			"thinkingConfig":  map[string]any{"thinkingLevel": "HIGH"},
			"maxOutputTokens": 512,
		},
	}
	builtTTS, _, _, err := BuildWireRequest(reqTTS)
	if err != nil {
		t.Fatalf("BuildWireRequest TTS failed: %v", err)
	}
	if wire.CompactJSON(builtTTS.GenerationConfig.Get(wire.GCResponseModalities)) != "[3]" {
		t.Fatalf("expected BuildWireRequest TTS modalities [3], got %#v", builtTTS.GenerationConfig.Get(wire.GCResponseModalities))
	}
	if wire.CompactJSON(builtTTS.GenerationConfig.Get(wire.GCSpeechConfig)) != `[[["Zephyr"]]]` {
		t.Fatalf("expected BuildWireRequest Zephyr speech config, got %s", wire.CompactJSON(builtTTS.GenerationConfig.Get(wire.GCSpeechConfig)))
	}
	if builtTTS.GenerationConfig.Get(wire.GCThinkingConfig) != nil || builtTTS.GenerationConfig.Get(wire.GCMaxTokens) != nil {
		t.Fatalf("expected BuildWireRequest TTS to strip thinking/max_tokens")
	}
	if compactSpeech := encodeSpeechConfig(map[string]any{"voiceConfig": map[string]any{}}); wire.CompactJSON(compactSpeech) != `[[["Zephyr"]]]` {
		t.Fatalf("expected compact speech config without trailing empty slots, got %s", wire.CompactJSON(compactSpeech))
	}

	// 2. Schema fallback chain: defineRequiredProperties, strict, lossy keys, additionalProperties=false, empty enum, and response note.
	params := map[string]any{
		"$schema": "https://json-schema.org/draft/2020-12/schema",
		"type":    "object",
		"required": []any{
			"missing_req",
		},
		"properties": map[string]any{
			"kind": map[string]any{"type": "string", "enum": []any{"", "a", "b"}},
		},
		"additionalProperties": false,
	}
	beforeParams := wire.CompactJSON(params)
	declCompact, err := EncodeFunctionDeclaration(map[string]any{
		"name":        "closed_with_empty_enum",
		"description": "Closed tool",
		"parameters":  params,
	})
	if err != nil {
		t.Fatalf("EncodeFunctionDeclaration failed: %v", err)
	}
	if wire.CompactJSON(params) != beforeParams {
		t.Fatalf("EncodeFunctionDeclaration mutated caller schema")
	}
	declDesc, _ := declCompact[1].(string)
	if !strings.Contains(declDesc, toolArgumentsSchemaNote) || strings.Contains(declDesc, `"$schema"`) {
		t.Fatalf("expected tool schema note without $schema on empty enum, got %q", declDesc)
	}
	if !strings.Contains(declDesc, `"missing_req":{}`) {
		t.Fatalf("expected defineRequiredProperties in embedded schema, got %q", declDesc)
	}
	// Enum empty string must be filtered from wire slot.
	if strings.Contains(wire.CompactJSON(declCompact[2]), `""`) {
		t.Fatalf("expected empty enum filtered from wire params, got %s", wire.CompactJSON(declCompact[2]))
	}
	// Closed additionalProperties=false without lossy/strict must NOT attach note.
	closedClean, err := EncodeFunctionDeclaration(map[string]any{
		"name":        "closed_clean",
		"description": "Clean",
		"parameters": map[string]any{
			"type": "object",
			"properties": map[string]any{
				"q": map[string]any{"type": "string"},
			},
			"additionalProperties": false,
		},
	})
	if err != nil {
		t.Fatalf("closedClean failed: %v", err)
	}
	if strings.Contains(closedClean[1].(string), toolArgumentsSchemaNote) {
		t.Fatalf("did not expect note for closed additionalProperties=false clean schema, got %q", closedClean[1])
	}
	// strict=true triggers note even on simple schemas.
	strictDecl, err := EncodeFunctionDeclaration(map[string]any{
		"name":   "strict_fn",
		"strict": true,
		"parameters": map[string]any{
			"type": "object",
			"properties": map[string]any{
				"q": map[string]any{"type": "string"},
			},
		},
	})
	if err != nil || !strings.Contains(strictDecl[1].(string), toolArgumentsSchemaNote) {
		t.Fatalf("expected strict=true schema note, got %#v (err=%v)", strictDecl, err)
	}

	respWire := EncodeResponseSchema(map[string]any{
		"type":                 "object",
		"additionalProperties": true,
		"properties": map[string]any{
			"bad_ref": map[string]any{"$ref": "#/$defs/Missing"},
		},
	}, "wrapper note")
	if d, _ := respWire[wire.SchemaDescription].(string); !strings.Contains(d, responseSchemaNote) || !strings.HasPrefix(d, "wrapper note\n") {
		t.Fatalf("expected wrapper + responseSchemaNote on lossy/unresolved response schema, got %#v", respWire)
	}

	// 3. AntiTruncationStream standalone thoughtSignature emission and plain-channel protection.
	atCtx := &AntiTruncationContext{Active: true, ToolName: "router_emit", DeclNames: map[string]bool{}}
	streamAT := NewAntiTruncationStream(atCtx)
	_ = streamAT.FeedParts([]domain.ResponsePart{{
		ThoughtSignature: "sig_abc",
		FunctionCall: map[string]any{
			"id":            "syn1",
			"name":          "router_emit",
			"argument_text": `{"content":`,
		},
	}})
	outParts := streamAT.FeedParts([]domain.ResponsePart{{
		FunctionCall: map[string]any{
			"id":            "syn1",
			"name":          "router_emit",
			"argument_text": `"hello"}`,
		},
	}})
	if len(outParts) != 2 || outParts[0].Part["thoughtSignature"] != "sig_abc" || outParts[0].Part["text"] != nil {
		t.Fatalf("expected standalone thoughtSignature metadata part before body delta, got %#v", outParts)
	}
	if outParts[1].Part["text"] != "hello" || outParts[1].Part["thoughtSignature"] != nil {
		t.Fatalf("expected restored text part without thoughtSignature on text part, got %#v", outParts[1])
	}
	// Plain text winning before synthetic call must suppress synthetic delta and signature.
	streamPlain := NewAntiTruncationStream(&AntiTruncationContext{Active: true, ToolName: "router_emit", DeclNames: map[string]bool{}})
	plainOut := streamPlain.FeedParts([]domain.ResponsePart{{Text: "direct", TextPresent: true}})
	synAfterPlain := streamPlain.FeedParts([]domain.ResponsePart{{
		ThoughtSignature: "sig_ignored",
		FunctionCall: map[string]any{
			"id":            "syn2",
			"name":          "router_emit",
			"argument_text": `{"content":"dup"}`,
		},
	}})
	if len(plainOut) != 1 || len(synAfterPlain) != 0 {
		t.Fatalf("expected plain win to ignore synthetic delta & sig, got plain=%#v syn=%#v", plainOut, synAfterPlain)
	}
}

func ptrStr(s string) *string { return &s }
func ptrInt(i int) *int       { return &i }

func TestWave3CCluster2ContinuationCodeTextOpenAIClaudeResponses(t *testing.T) {
	// 1. Continuation rewrite for non-native prefill models + hollow drop/same-role merge.
	nonNativeReq := &GeminiRequest{
		Model: "gemini-2.5-flash",
		SystemInstruction: &GeminiContent{
			Role:  "user",
			Parts: []map[string]any{{"text": "Be concise."}},
		},
		Contents: []GeminiContent{
			{Role: "user", Parts: []map[string]any{{"text": "hi"}}},
			{Role: "user", Parts: []map[string]any{{"text": "there"}}},
			{Role: "model", Parts: []map[string]any{{"text": ""}}},
			{Role: "model", Parts: []map[string]any{{"text": "Partial answer"}}},
		},
	}
	wireReq, _, _, err := BuildWireRequest(nonNativeReq)
	if err != nil {
		t.Fatalf("BuildWireRequest non-native prefill: %v", err)
	}
	if len(wireReq.Contents) != 1 || wireReq.Contents[0].Role != "user" || len(wireReq.Contents[0].Parts) != 2 {
		t.Fatalf("expected merged single user turn with stripped trailing model turn, got %#v", wireReq.Contents)
	}
	if wireReq.SystemInstruction == nil || len(wireReq.SystemInstruction.Parts) != 2 {
		t.Fatalf("expected continuation instruction appended as separate system part, got %#v", wireReq.SystemInstruction)
	}
	if gotSys := *wireReq.SystemInstruction.Parts[1].Text; !strings.Contains(gotSys, continuationPrompt) || !strings.Contains(gotSys, "Partial answer") {
		t.Fatalf("missing continuation prefix in system instruction: %q", gotSys)
	}

	// Empty conversation after stripping model tail promotes system instruction into user turn.
	sysOnlyReq := &GeminiRequest{
		Model:             "gemini-2.5-flash",
		SystemInstruction: &GeminiContent{Role: "user", Parts: []map[string]any{{"text": "Only system"}}},
		Contents:          []GeminiContent{{Role: "model", Parts: []map[string]any{{"text": ""}}}},
	}
	wireSysOnly, _, _, err := BuildWireRequest(sysOnlyReq)
	if err != nil || len(wireSysOnly.Contents) != 1 || wireSysOnly.Contents[0].Role != "user" || wireSysOnly.SystemInstruction != nil {
		t.Fatalf("expected system promotion when conversation empties: err=%v req=%#v", err, wireSysOnly)
	}

	// Native prefill model preserves trailing model turn untouched.
	nativeReq := &GeminiRequest{
		Model: "gemini-3.1-pro-preview",
		Contents: []GeminiContent{
			{Role: "user", Parts: []map[string]any{{"text": "hi"}}},
			{Role: "model", Parts: []map[string]any{{"text": "Start"}}},
		},
	}
	wireNative, _, _, err := BuildWireRequest(nativeReq)
	if err != nil || len(wireNative.Contents) != 2 || wireNative.Contents[1].Role != "model" {
		t.Fatalf("expected native prefill to keep trailing model turn: err=%v contents=%#v", err, wireNative.Contents)
	}

	// 2. codeText + co-located functionCall ordering across OpenAI, Claude, and Responses.
	sig1 := base64.StdEncoding.EncodeToString([]byte("sig-one-bytes"))
	sig2 := base64.StdEncoding.EncodeToString([]byte("sig-two-bytes"))
	codeGemini := map[string]any{
		"candidates": []any{map[string]any{
			"finishReason": "STOP",
			"content": map[string]any{
				"role": "model",
				"parts": []any{
					map[string]any{
						"text":                "Let me compute:\n",
						"executableCode":      map[string]any{"language": "PYTHON", "code": "print(2+2)"},
						"codeExecutionResult": map[string]any{"outcome": "OUTCOME_OK", "output": "4"},
						"functionCall":        map[string]any{"id": "call_co", "name": "confirm", "args": map[string]any{"n": 4}},
						"thoughtSignature":    sig1,
					},
				},
			},
		}},
	}
	oaiCode := OpenAIResponseWithContext(t.Context(), codeGemini, "gpt-5")
	oaiMsg := asMap(pickList(oaiCode, "choices")[0])["message"].(map[string]any)
	if c, _ := oaiMsg["content"].(string); !strings.Contains(c, "print(2+2)") || !strings.Contains(c, "4") {
		t.Fatalf("OpenAIResponseWithContext dropped code execution output: %q", c)
	}
	if calls := pickList(oaiMsg, "tool_calls"); len(calls) != 1 {
		t.Fatalf("expected co-located tool_call after presentation, got %#v", oaiMsg)
	}

	clCode := ClaudeResponseWithContext(t.Context(), codeGemini, "claude-sonnet-4")
	clBlocks := toMapSlice(t, clCode["content"])
	if len(clBlocks) != 2 || !strings.Contains(pickString(clBlocks[0], "text"), "print(2+2)") || clBlocks[1]["type"] != "tool_use" {
		t.Fatalf("unexpected Claude code+call blocks: %#v", clBlocks)
	}
	if claudeBlockSignature(clBlocks[1]) != sig1 || clBlocks[1]["thoughtSignature"] != nil {
		t.Fatalf("expected Claude tool_use signature in extra_content only: %#v", clBlocks[1])
	}

	// 3. openAIReasoningEffort variants & reasoning.encrypted detail_tool_sigs.
	effortCases := []struct {
		raw  map[string]any
		want string
	}{
		{map[string]any{"reasoning_effort": "max"}, "xhigh"},
		{map[string]any{"reasoning_effort": "xhigh"}, "xhigh"},
		{map[string]any{"reasoning": map[string]any{"enabled": true}}, "medium"},
		{map[string]any{"reasoning": map[string]any{"enabled": false}}, "none"},
		{map[string]any{"thinking": map[string]any{"type": "custom", "budget_tokens": 2048}}, "low"},
		{map[string]any{"thinking": map[string]any{"type": "off"}}, "none"},
		{map[string]any{"chat_template_kwargs": map[string]any{"thinking": "very-high"}}, "very_high"},
	}
	for _, tc := range effortCases {
		if got := openAIReasoningEffort(tc.raw); got != tc.want {
			t.Fatalf("openAIReasoningEffort(%#v) = %q, want %q", tc.raw, got, tc.want)
		}
	}

	svc := &Service{}
	encReq, _, err := svc.OpenAIRequestFromObject(context.Background(), map[string]any{
		"model": "gemini-3.8-flash",
		"messages": []any{
			map[string]any{
				"role":    "assistant",
				"content": nil,
				"reasoning_details": []any{
					map[string]any{"type": "reasoning.encrypted", "format": "google-gemini-v1", "id": "", "data": encodeSignatureEnvelope(sig1)},
					map[string]any{"type": "reasoning.encrypted", "format": "google-gemini-v1", "id": "tc_enc_1", "data": sig2},
				},
				"tool_calls": []any{
					map[string]any{"id": "tc_enc_1", "type": "function", "function": map[string]any{"name": "lookup", "arguments": "{}"}},
				},
			},
			map[string]any{"role": "tool", "tool_call_id": "tc_enc_1", "content": "ok"},
		},
	})
	if err != nil {
		t.Fatalf("OpenAI reasoning.encrypted history: %v", err)
	}
	if parts := encReq.Contents[0].Parts; len(parts) != 2 || parts[0]["thoughtSignature"] != sig1 || parts[1]["thoughtSignature"] != sig2 {
		t.Fatalf("unexpected parts from reasoning.encrypted details: %#v", parts)
	}
	if _, _, err := svc.OpenAIRequestFromObject(context.Background(), map[string]any{
		"model": "gpt-5",
		"messages": []any{
			map[string]any{"role": "assistant", "audio": map[string]any{"id": "aud_1"}},
		},
	}); err == nil {
		t.Fatal("expected assistant audio.id rejection")
	}

	// 4. UnaryChatPrefix inspects raw JSPB response and populates OpenAI reasoning_details.
	rawWireDoc := fmt.Sprintf(`)]}'
[[[[[[null,"thought 1",null,null,null,null,null,null,null,null,true,null,null,null,%q],[null,"thought 2",null,null,null,null,null,null,null,null,true,null,null,null,%q],[null,"final body"]],"model"],1,null,"STOP"]]]`, sig1, sig2)
	prefix := &UnaryChatPrefix{}
	prefix.Inspect(&domain.ModelOutput{
		RawResponse: rawWireDoc,
		Candidates: []domain.Candidate{{
			FinishReason:    wire.FinishStop,
			FinishReasonSet: true,
			OrderedParts: []domain.ResponsePart{
				{Thought: true, Text: "thought 1", TextPresent: true, ThoughtSignature: sig1},
				{Thought: true, Text: "thought 2", TextPresent: true, ThoughtSignature: sig2},
				{Text: "final body", TextPresent: true},
			},
		}},
	})
	if len(prefix.Owners) != 2 {
		t.Fatalf("expected 2 verified prefix owners, got %#v", prefix.Owners)
	}
	trace := signatures.NewTrace("openai")
	oaiCtx := WithUnaryChatPrefix(requestctx.WithTrace(context.Background(), trace), prefix)
	multiThoughtResp := map[string]any{
		"candidates": []any{map[string]any{
			"finishReason": "STOP",
			"content": map[string]any{
				"role": "model",
				"parts": []any{
					map[string]any{"thought": true, "text": "thought 1", "thoughtSignature": sig1},
					map[string]any{"thought": true, "text": "thought 2", "thoughtSignature": sig2},
					map[string]any{"text": "final body"},
				},
			},
		}},
	}
	multiOut := OpenAIResponseWithContext(oaiCtx, multiThoughtResp, "gpt-5")
	multiMsg := asMap(pickList(multiOut, "choices")[0])["message"].(map[string]any)
	details := pickList(multiMsg, "reasoning_details")
	if len(details) != 2 || pickString(asMap(details[1]), "signature") != sig2 {
		t.Fatalf("expected verified reasoning_details on OpenAI unary completion, got %#v", multiMsg)
	}
	outTrace := pickMap(trace.ToDict(), "client_out")
	if outTrace["total_sigs"] != 2 || outTrace["dropped"] != 0 {
		t.Fatalf("expected 2 emitted reasoning_details sigs and 0 drops, got %#v", outTrace)
	}

	// 5. Claude adaptive + none maps to thinkingLevel NONE (not medium 2).
	clAdaptiveNone, _, err := svc.ClaudeRequestFromObject(context.Background(), map[string]any{
		"model":         "claude-3-7-sonnet",
		"thinking":      map[string]any{"type": "adaptive"},
		"output_config": map[string]any{"effort": "none"},
		"messages":      []any{map[string]any{"role": "user", "content": "hi"}},
	})
	if err != nil {
		t.Fatalf("ClaudeRequestFromObject adaptive+none: %v", err)
	}
	if clAdaptiveNone.ReasoningEffort != "none" {
		t.Fatalf("expected ReasoningEffort=none, got %q", clAdaptiveNone.ReasoningEffort)
	}
	if ov := generationOverrides(clAdaptiveNone); len(ov["thinking_config"].([]any)) != 1 || ov["thinking_config"].([]any)[0] != 0 {
		t.Fatalf("adaptive+none must override thinking_config to [0], got %#v", ov)
	}

	// 6. Responses include gating, cache_write_tokens fallback, and request receipts.
	noIncludeOpts := BuildResponsesOptions(map[string]any{
		"instructions":      "Follow steps.",
		"max_output_tokens": 512,
		"metadata":          map[string]any{"env": "test"},
	}, &GeminiRequest{
		Tools: []map[string]any{{"functionDeclarations": []any{map[string]any{"name": "fn1", "description": "d", "parameters": map[string]any{"type": "object"}}}}},
	})
	respNoEnc := ResponsesResponseWithContext(WithResponsesOptions(context.Background(), noIncludeOpts), map[string]any{
		"candidates": []any{map[string]any{
			"finishReason": "STOP",
			"content": map[string]any{
				"role": "model",
				"parts": []any{
					map[string]any{"thought": true, "text": "step", "thoughtSignature": sig1},
					map[string]any{"executableCode": map[string]any{"code": "x=1"}},
				},
			},
		}},
	}, "gpt-5")
	outItems := toMapSlice(t, respNoEnc["output"])
	if outItems[0]["encrypted_content"] != nil || claudeBlockSignature(outItems[0]) != sig1 {
		t.Fatalf("expected include-gated reasoning item without encrypted_content but with extra_content: %#v", outItems[0])
	}
	if c0 := pickList(outItems[1], "content"); pickString(asMap(c0[0]), "text") != "x=1" {
		t.Fatalf("expected codeText in Responses output: %#v", outItems[1])
	}
	if pickMap(pickMap(respNoEnc, "usage"), "input_tokens_details")["cache_write_tokens"] != 0 {
		t.Fatalf("expected cache_write_tokens=0 in zero usage: %#v", respNoEnc["usage"])
	}
	if respNoEnc["instructions"] != "Follow steps." || respNoEnc["max_output_tokens"] != 512 || len(pickList(respNoEnc, "tools")) != 1 {
		t.Fatalf("missing Responses receipts/tools: %#v", respNoEnc)
	}
}

func TestNativeBuiltinToolTemplates(t *testing.T) {
	const body = `{"contents":[{"parts":[{"text":"ok"}]}],"tools":[
		{"code_execution":{}},{"googleSearch":{}},{"google_maps":{}},{"urlContext":{}}
	]}`
	req, err := ParseGeminiRequest("gemini-fixture", []byte(body))
	if err != nil {
		t.Fatal(err)
	}
	w, _, _, err := BuildWireRequest(req)
	if err != nil {
		t.Fatal(err)
	}
	want := []any{
		wire.ToolsTemplates["code_execution"], wire.ToolsTemplates["google_search"],
		wire.ToolsTemplates["google_maps"], wire.ToolsTemplates["url_context"],
	}
	if got := wire.CompactJSON(w.Tools); got != wire.CompactJSON(want) {
		t.Fatalf("built-in tools: %s, want %v", got, want)
	}
}

func TestBlockedToolKeepsOnlyCaption(t *testing.T) {
	a := NewOutToolAssembler()
	parts := []OutPart{{
		Part:             map[string]any{"text": "caption", "functionCall": map[string]any{"name": "lookup"}, "thoughtSignature": "fixture"},
		ThoughtSignature: "fixture",
	}}
	if got := a.Feed(parts); len(got) != 0 {
		t.Fatalf("premature delivery: %#v", got)
	}
	check := func(got []OutPart) {
		t.Helper()
		if len(got) != 1 || len(got[0].Part) != 1 || got[0].Part["text"] != "caption" || got[0].ThoughtSignature != "" {
			t.Fatalf("blocked: %#v", got)
		}
	}
	check(a.BlockTools())
	check(a.Feed(parts))
	if got := a.Finish(wire.FinishStop, true); len(got) != 0 {
		t.Fatalf("replayed blocked call: %#v", got)
	}
}
