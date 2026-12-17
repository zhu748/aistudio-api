package application

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"aistudioapi/internal/config"
	"aistudioapi/internal/wire"
)

func TestEncodeSchemaToWireRound2(t *testing.T) {
	// Schema using $defs/$ref, recursive cycle, nullable type array, const, anyOf with null, and explicit propertyOrdering.
	schema := map[string]any{
		"$defs": map[string]any{
			"Node": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"id":   map[string]any{"type": []any{"string", "null"}},
					"kind": map[string]any{"const": "leaf"},
					"next": map[string]any{"$ref": "#/$defs/Node"},
				},
			},
		},
		"type": "object",
		"properties": map[string]any{
			"status": map[string]any{"enum": []any{"ok", "fail"}},
			"opt": map[string]any{
				"anyOf": []any{
					map[string]any{"type": "integer"},
					map[string]any{"type": "null"},
				},
			},
			"root": map[string]any{"$ref": "#/$defs/Node"},
		},
		"propertyOrdering": []any{"root", "status", "opt"},
	}

	// Copy JSON before encoding to ensure EncodeResponseSchema does NOT mutate caller's map.
	beforeJSON, _ := json.Marshal(schema)
	encoded := EncodeResponseSchema(schema, "")
	afterJSON, _ := json.Marshal(schema)
	if string(beforeJSON) != string(afterJSON) {
		t.Fatalf("EncodeResponseSchema mutated input schema:\nbefore=%s\nafter=%s", beforeJSON, afterJSON)
	}
	if len(encoded) <= wire.SchemaPropertyOrdering {
		t.Fatalf("unexpected encoded schema length %d: %#v", len(encoded), encoded)
	}
	// Slot wire.SchemaPropertyOrdering should hold explicit propertyOrdering ["root", "status", "opt"].
	ordering, ok := encoded[wire.SchemaPropertyOrdering].([]any)
	if !ok || len(ordering) != 3 || ordering[0] != "root" || ordering[1] != "status" || ordering[2] != "opt" {
		t.Fatalf("expected explicit propertyOrdering at slot %d, got %#v", wire.SchemaPropertyOrdering, encoded[wire.SchemaPropertyOrdering])
	}

	// Verify props map entries were encoded (status inferred STRING from enum, opt collapsed anyOf null -> nullable INTEGER, root resolved $ref).
	props, ok := encoded[wire.SchemaProperties].([]any)
	if !ok || len(props) != 3 {
		t.Fatalf("expected 3 encoded properties at slot %d, got %#v", wire.SchemaProperties, encoded[wire.SchemaProperties])
	}
	byName := map[string][]any{}
	for _, entry := range props {
		pair := entry.([]any)
		byName[pair[0].(string)] = pair[1].([]any)
	}
	// status: STRING = 1
	if byName["status"][0] != 1 {
		t.Fatalf("expected enum string type inference (1), got %#v", byName["status"])
	}
	// opt: INTEGER = 3, nullable = true at wire.SchemaNullable
	if byName["opt"][0] != 3 || byName["opt"][wire.SchemaNullable] != true {
		t.Fatalf("expected anyOf [integer, null] collapsed to nullable INTEGER, got %#v", byName["opt"])
	}
	// root: OBJECT = 6 with resolved Node properties including kind (const -> enum ["leaf"]) and nullable id.
	if byName["root"][0] != 6 {
		t.Fatalf("expected $ref Node resolved to OBJECT (6), got %#v", byName["root"])
	}
}

func TestParseGeminiCountRequestUnwrapsCountTokensEnvelope(t *testing.T) {
	body := []byte(`{
		"generateContentRequest": {
			"model": "models/gemini-3.8-flash",
			"contents": [{"role": "user", "parts": [{"text": "count me"}]}],
			"systemInstruction": {"parts": [{"text": "sys"}]}
		}
	}`)
	req, err := ParseGeminiCountRequest("gemini-3.8-flash", body)
	if err != nil {
		t.Fatalf("ParseGeminiRequest failed: %v", err)
	}
	if len(req.Contents) != 1 || req.Contents[0].Parts[0]["text"] != "count me" {
		t.Fatalf("expected unwrapped contents, got %#v", req.Contents)
	}
	if req.SystemInstruction == nil || len(req.SystemInstruction.Parts) != 1 {
		t.Fatalf("expected unwrapped systemInstruction, got %#v", req.SystemInstruction)
	}
}

func TestCompatProtocolsRound2Regressions(t *testing.T) {
	svc := &Service{}

	// 1. Responses API must reject unsupported stateful parameters with 400.
	for _, payload := range []string{
		`{"model":"gpt-4o","input":"hi","previous_response_id":"resp_123"}`,
		`{"model":"gpt-4o","input":"hi","conversation":"conv_123"}`,
		`{"model":"gpt-4o","input":"hi","background":true}`,
	} {
		if _, _, err := svc.ResponsesRequestFromObject(context.Background(), mustCompatObject(t, []byte(payload))); err == nil {
			t.Fatalf("expected error for unsupported stateful payload: %s", payload)
		}
	}

	// 2. Claude output_config effort/format and each adapter's media/finish contract.
	claudeBody := []byte(`{
		"model": "claude-3-7-sonnet",
		"output_config": {
			"effort": "high",
			"format": {"type": "json_schema", "schema": {"type": "object", "properties": {"a": {"type": "string"}}}}
		},
		"messages": [{"role": "user", "content": "hi"}]
	}`)
	creq, _, err := svc.ClaudeRequestFromObject(context.Background(), mustCompatObject(t, claudeBody))
	if err != nil {
		t.Fatalf("ClaudeRequestFromObject: %v", err)
	}
	if creq.GenerationConfig["responseMimeType"] != "application/json" {
		t.Fatalf("expected output_config.format -> responseMimeType=application/json, got %#v", creq.GenerationConfig)
	}
	if creq.ReasoningEffort != "high" {
		t.Fatalf("expected output_config.effort=high -> ReasoningEffort=high, got %q", creq.ReasoningEffort)
	}

	geminiWithImageAndUsage := map[string]any{
		"candidates": []any{map[string]any{
			"finishReason": "",
			"content": map[string]any{
				"role": "model",
				"parts": []any{
					map[string]any{"thought": true, "text": "thinking..."},
					map[string]any{"inlineData": map[string]any{"mimeType": "image/png", "data": "QUJD"}},
					map[string]any{"text": "Done"},
				},
			},
		}},
		"usageMetadata": map[string]any{
			"promptTokenCount":     40,
			"candidatesTokenCount": 12,
			"thoughtsTokenCount":   8,
			"totalTokenCount":      60,
		},
	}

	// OpenAI renders inlineData as markdown and sums candidates+thoughts into completion_tokens.
	oa := OpenAIResponseWithContext(t.Context(), geminiWithImageAndUsage, "gpt-4o")
	oaMsg := oa["choices"].([]any)[0].(map[string]any)["message"].(map[string]any)
	if !strings.Contains(oaMsg["content"].(string), "data:image/png;base64,QUJD") {
		t.Fatalf("OpenAIResponseWithContext missing inlineData markdown: %v", oaMsg["content"])
	}
	if oa["usage"].(map[string]any)["completion_tokens"] != 20 {
		t.Fatalf("OpenAIResponseWithContext completion_tokens = %v, want 20", oa["usage"])
	}

	// An absent finish is incomplete; inlineData and usage are still delivered.
	cl := ClaudeResponseWithContext(t.Context(), geminiWithImageAndUsage, "claude-3-7-sonnet")
	if cl["stop_reason"] != "max_tokens" {
		t.Fatalf("ClaudeResponseWithContext stop_reason = %v, want max_tokens", cl["stop_reason"])
	}
	if cl["usage"].(map[string]any)["output_tokens"] != 20 {
		t.Fatalf("ClaudeResponseWithContext output_tokens = %v, want 20", cl["usage"])
	}

	// Responses unary & stream: output_tokens sums candidates+thoughts, stream emits consistent item IDs and reasoning summary.
	rr := ResponsesResponseWithContext(t.Context(), geminiWithImageAndUsage, "gpt-4o")
	if rr["usage"].(map[string]any)["output_tokens"] != 20 {
		t.Fatalf("ResponsesResponseWithContext output_tokens = %v, want 20", rr["usage"])
	}
	frames := make(chan map[string]any, 1)
	frames <- geminiWithImageAndUsage
	close(frames)
	seenEvents := map[string]int{}
	itemIDs := map[string]string{}
	for ev := range ResponsesStreamWithContext(context.Background(), frames, "gpt-4o") {
		seenEvents[ev.Event]++
		if ev.Event == "response.output_item.added" {
			item := ev.Data["item"].(map[string]any)
			itemIDs[item["type"].(string)+"_added"] = item["id"].(string)
		}
		if ev.Event == "response.output_item.done" {
			item := ev.Data["item"].(map[string]any)
			itemIDs[item["type"].(string)+"_done"] = item["id"].(string)
		}
	}
	if seenEvents["response.reasoning_summary_text.delta"] == 0 {
		t.Fatalf("expected reasoning_summary_text.delta event in ResponsesStreamWithContext, got %v", seenEvents)
	}
	if itemIDs["reasoning_added"] == "" || itemIDs["reasoning_added"] != itemIDs["reasoning_done"] {
		t.Fatalf("reasoning item ID mismatch: %v", itemIDs)
	}
	if itemIDs["message_added"] == "" || itemIDs["message_added"] != itemIDs["message_done"] {
		t.Fatalf("message item ID mismatch: %v", itemIDs)
	}
}

func TestCompatModelMappingLongestWildcard(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.yaml")
	if err := os.WriteFile(cfgPath, []byte(`
compat:
  claude:
    model_mapping:
      "claude-*": "gemini-3.8-flash"
      "claude-3-7-*": "gemini-4-argon"
`), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}
	t.Setenv("AISTUDIO_CONFIG_FILE", cfgPath)
	t.Setenv("AISTUDIO_DEFAULT_TEXT_MODEL", "gemini-fallback-env")
	config.Invalidate()
	t.Cleanup(config.Invalidate)

	svc := &Service{}
	if got := svc.ResolveCompatModel("claude", "claude-3-7-sonnet"); got != "gemini-4-argon" {
		t.Fatalf("expected longest prefix wildcard match gemini-4-argon, got %q", got)
	}
	if got := svc.ResolveCompatModel("claude", "claude-haiku"); got != "gemini-3.8-flash" {
		t.Fatalf("expected shorter wildcard match gemini-3.8-flash, got %q", got)
	}
	if got := svc.ResolveCompatModel("claude", "unmapped-custom-model"); got != "gemini-fallback-env" {
		t.Fatalf("expected AISTUDIO_DEFAULT_TEXT_MODEL fallback, got %q", got)
	}
}
