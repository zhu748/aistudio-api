package application

import (
	"encoding/json"
	"maps"
	"strings"

	"aistudioapi/internal/domain"
	"aistudioapi/internal/signatures"
)

func responseHasFunctionCall(frame map[string]any) bool {
	for _, candidate := range pickList(frame, "candidates") {
		for _, part := range pickList(pickMap(asMap(candidate), "content"), "parts") {
			if pickMap(asMap(part), "functionCall") != nil {
				return true
			}
		}
	}
	return false
}

func recordCompatSignatureDrop(trace *signatures.Trace, part map[string]any, reason string) {
	if sig := pickString(part, "thoughtSignature"); trace != nil && sig != "" {
		carrier, name, callID := partSignatureCarrier(part)
		trace.RecordClientOutDrop(carrier, sig, reason, callID, name)
	}
}

func withoutUnconfirmedCalls(frame map[string]any, trace *signatures.Trace) map[string]any {
	if !responseHasFunctionCall(frame) {
		return frame
	}
	filtered := maps.Clone(frame)
	candidates := pickList(frame, "candidates")
	out := make([]any, 0, len(candidates))
	for _, entry := range candidates {
		candidate := maps.Clone(asMap(entry))
		content := maps.Clone(pickMap(candidate, "content"))
		if content != nil {
			var parts []any
			for _, entry := range pickList(content, "parts") {
				part := asMap(entry)
				if pickMap(part, "functionCall") == nil {
					parts = append(parts, entry)
					continue
				}
				recordCompatSignatureDrop(trace, part, "unconfirmed_tool_call")
				rest := maps.Clone(part)
				delete(rest, "functionCall")
				delete(rest, "thoughtSignature")
				if len(rest) > 0 {
					parts = append(parts, rest)
				}
			}
			content["parts"] = parts
			candidate["content"] = content
		}
		out = append(out, candidate)
	}
	filtered["candidates"] = out
	return filtered
}

// ownedThoughtSignature accepts only a signature attached to its own thought
// text. Detached carriers and compound parts cannot identify that owner.
func ownedThoughtSignature(part map[string]any) string {
	if thought, _ := part["thought"].(bool); !thought {
		return ""
	}
	if _, ok := part["text"].(string); !ok {
		return ""
	}
	for _, key := range [...]string{"functionCall", "functionResponse", "inlineData", "fileData", "executableCode", "codeExecutionResult"} {
		if part[key] != nil {
			return ""
		}
	}
	return realThoughtSignature(pickString(part, "thoughtSignature"))
}

func realThoughtSignature(signature string) string {
	if signatures.ClassifySignature(signature) == "real" {
		return signature
	}
	return ""
}

// marshalToolArgs serializes tool call arguments without double-encoding
// pre-serialized JSON object strings.
func marshalToolArgs(args any) string {
	if args == nil {
		return "{}"
	}
	if s, ok := args.(string); ok {
		trimmed := strings.TrimSpace(s)
		if strings.HasPrefix(trimmed, "{") && json.Valid([]byte(trimmed)) {
			return trimmed
		}
		b, _ := json.Marshal(map[string]any{"raw": s})
		return string(b)
	}
	b, err := json.Marshal(args)
	if err != nil {
		return "{}"
	}
	return string(b)
}

// EncodeResponsePart converts a domain part into Gemini JSON.
func EncodeResponsePart(part domain.ResponsePart) map[string]any {
	out := map[string]any{}
	if part.TextPresent || part.Text != "" {
		out["text"] = part.Text
	}
	if part.Thought {
		out["thought"] = true
	}
	if part.InlineData != nil {
		out["inlineData"] = map[string]any{"mimeType": part.InlineData[0], "data": part.InlineData[1]}
		if part.Image != nil && part.Image.ThoughtSignature != "" {
			out["thoughtSignature"] = part.Image.ThoughtSignature
		}
	}
	if part.FileData != nil {
		fd := map[string]any{"fileUri": part.FileData["fileUri"]}
		if m := part.FileData["mimeType"]; m != "" {
			fd["mimeType"] = m
		}
		out["fileData"] = fd
	}
	if part.VideoMetadata != nil {
		out["videoMetadata"] = part.VideoMetadata
	}
	if part.FunctionCall != nil {
		call := map[string]any{"name": part.FunctionCall["name"]}
		var args any
		if a, ok := part.FunctionCall["args"]; ok && a != nil {
			args = a
		} else if a, ok := part.FunctionCall["arguments"]; ok && a != nil {
			args = a
		}
		if s, ok := args.(string); ok {
			if parsed, err := decodeObject([]byte(strings.TrimSpace(s))); err == nil {
				args = parsed
			} else {
				args = map[string]any{}
			}
		}
		if args == nil {
			args = map[string]any{}
		}
		call["args"] = args
		if id, ok := part.FunctionCall["call_id"].(string); ok && id != "" {
			call["id"] = id
		} else if id, ok := part.FunctionCall["id"].(string); ok && id != "" {
			call["id"] = id
		}
		out["functionCall"] = call
	}
	if part.FunctionResponse != nil {
		resp := map[string]any{"name": part.FunctionResponse["name"]}
		if r, ok := part.FunctionResponse["args"]; ok && r != nil {
			resp["response"] = r
		} else if r, ok := part.FunctionResponse["raw"].([]any); ok && len(r) > 1 {
			resp["response"] = r[1]
		} else {
			resp["response"] = map[string]any{}
		}
		if id, ok := part.FunctionResponse["call_id"].(string); ok && id != "" {
			resp["id"] = id
		} else if id, ok := part.FunctionResponse["id"].(string); ok && id != "" {
			resp["id"] = id
		}
		out["functionResponse"] = resp
	}
	switch v := part.ExecutableCode.(type) {
	case []any:
		out["executableCode"] = encodeCodeTuple(v, "language", "code", encodeExecutableCodeLanguage)
	case string:
		out["executableCode"] = map[string]any{"language": "PYTHON", "code": part.ExecutableCode}
	}
	switch v := part.CodeExecutionResult.(type) {
	case []any:
		out["codeExecutionResult"] = encodeCodeTuple(v, "outcome", "output", encodeCodeExecutionOutcome)
	case string:
		out["codeExecutionResult"] = map[string]any{"outcome": "OUTCOME_OK", "output": part.CodeExecutionResult}
	}
	if part.ThoughtSignature != "" {
		out["thoughtSignature"] = part.ThoughtSignature
	}
	return out
}

// Code and result tuples share [enum, payload, optional ID]. Preserve
// an explicit null payload; a missing slot must stay absent. Enum helpers
// return strings already boxed for the JSON map.
func encodeCodeTuple(v []any, enumKey, payloadKey string, encodeEnum func(any) any) map[string]any {
	out := map[string]any{}
	if len(v) > 0 {
		out[enumKey] = encodeEnum(v[0])
	}
	if len(v) > 1 {
		out[payloadKey] = v[1]
	}
	if len(v) > 2 {
		if id, ok := v[2].(string); ok && id != "" {
			out["id"] = id
		}
	}
	return out
}

func encodeExecutableCodeLanguage(v any) any {
	if s, ok := v.(string); ok && s != "" && s != "1" {
		return v
	}
	if n, ok := asInt(v); ok && n != 1 {
		return "LANGUAGE_UNSPECIFIED"
	}
	return "PYTHON"
}

func encodeCodeExecutionOutcome(v any) any {
	if s, ok := v.(string); ok && s != "" {
		// Only exact single-digit codes are aliases. Preserve other strings.
		if len(s) != 1 || s[0] < '1' || s[0] > '3' {
			return v
		}
		v = int(s[0] - '0')
	}
	if n, ok := asInt(v); ok && n != 1 {
		switch n {
		case 2:
			return "OUTCOME_FAILED"
		case 3:
			return "OUTCOME_DEADLINE_EXCEEDED"
		default:
			return "OUTCOME_UNSPECIFIED"
		}
	}
	return "OUTCOME_OK"
}

// EncodeUsageMetadata converts internal usage into Gemini usageMetadata.
// Gemini counts visible candidate tokens and thoughtsTokenCount separately,
// while internal completion_tokens includes both.
func EncodeUsageMetadata(usage map[string]any) map[string]any {
	if len(usage) == 0 {
		return nil
	}
	prompt, _ := asInt(usage["prompt_tokens"])
	completion, _ := asInt(usage["completion_tokens"])
	total, _ := asInt(usage["total_tokens"])
	cached, hasCached := asInt(usage["cached_tokens"])
	details := asMap(usage["completion_tokens_details"])
	reasoning, _ := asInt(details["reasoning_tokens"])
	visible, hasVisible := asInt(details["visible_tokens"])
	if completion == 0 && (visible > 0 || reasoning > 0) {
		completion = visible + reasoning
	}
	if !hasVisible {
		visible = max(0, completion-reasoning)
	}
	if total == 0 && (prompt > 0 || completion > 0) {
		total = prompt + completion
	}
	out := map[string]any{
		"promptTokenCount":     prompt,
		"candidatesTokenCount": visible,
		"thoughtsTokenCount":   reasoning,
		"totalTokenCount":      total,
	}
	if hasCached {
		out["cachedContentTokenCount"] = cached
	}
	return out
}

type geminiTokenCounts struct {
	prompt, completion, reasoning, cached int
}

// Chat, Responses and Messages include thoughts in their output count.
// Each adapter still handles its own total and cache accounting.
func readGeminiTokens(um map[string]any) geminiTokenCounts {
	var counts geminiTokenCounts
	counts.prompt, _ = asInt(um["promptTokenCount"])
	visible, _ := asInt(um["candidatesTokenCount"])
	counts.reasoning, _ = asInt(um["thoughtsTokenCount"])
	counts.cached, _ = asInt(um["cachedContentTokenCount"])
	counts.completion = visible + counts.reasoning
	return counts
}

// BuildGeminiResponse assembles a native Gemini response.
func BuildGeminiResponse(output *domain.ModelOutput, modelVersion string) map[string]any {
	if output == nil || len(output.Candidates) == 0 {
		return map[string]any{"candidates": []any{}}
	}
	candidate := output.Candidates[0]
	parts := make([]any, 0, len(candidate.OrderedParts))
	for _, part := range candidate.OrderedParts {
		encoded := EncodeResponsePart(part)
		if len(encoded) > 0 {
			parts = append(parts, encoded)
		}
	}
	if len(parts) == 0 {
		parts = []any{map[string]any{"text": ""}}
	}
	cand := map[string]any{
		"content":      map[string]any{"role": "model", "parts": parts},
		"index":        0,
		"finishReason": domain.ToGeminiFinishReason(candidate.FinishReason, candidate.FinishReasonSet),
	}
	if len(candidate.SafetyRatings) > 0 {
		cand["safetyRatings"] = candidate.SafetyRatings
	}
	if len(candidate.Sources) > 0 {
		chunks := make([]any, 0, len(candidate.Sources))
		for _, src := range candidate.Sources {
			web := map[string]any{}
			if uri, ok := src["uri"].(string); ok && uri != "" {
				web["uri"] = uri
			} else if u, ok := src["url"].(string); ok && u != "" {
				web["uri"] = u
			}
			if title, ok := src["title"].(string); ok && title != "" {
				web["title"] = title
			}
			if len(web) > 0 {
				chunks = append(chunks, map[string]any{"web": web})
			}
		}
		if len(chunks) > 0 {
			cand["groundingMetadata"] = map[string]any{"groundingChunks": chunks}
		}
	}
	resp := map[string]any{
		"candidates":    []any{cand},
		"usageMetadata": EncodeUsageMetadata(output.Usage), // A nil map encodes as null.
	}
	if modelVersion != "" {
		resp["modelVersion"] = modelVersion
	}
	if output.ResponseID != "" {
		resp["responseId"] = output.ResponseID
	}
	return resp
}

// HasBufferedOutput reports whether a response contains meaningful content.
func HasBufferedOutput(resp map[string]any) bool {
	candidates, _ := resp["candidates"].([]any)
	for _, c := range candidates {
		cm := asMap(c)
		content := pickMap(cm, "content")
		for _, p := range pickList(content, "parts") {
			pm := asMap(p)
			for _, key := range []string{"text", "inlineData", "fileData", "videoMetadata", "functionCall", "functionResponse", "executableCode", "codeExecutionResult"} {
				if v, ok := pm[key]; ok && v != nil {
					if s, ok := v.(string); !ok || s != "" {
						return true
					}
				}
			}
		}
	}
	return false
}

// EmptyOutputDiagnostic is the user-visible diagnostic for empty 200 responses.
const EmptyOutputDiagnostic = "[aistudio-api 空回诊断] 上游返回 200 但内容为空 (finish=%s)。可能为账号风控拦截或安全策略，请在面板“运行日志”页查看详情。"
