package application

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"strings"

	"aistudioapi/internal/domain"
)

// ClaudeGeminiRequest converts an Anthropic Messages request to Gemini.
func (s *Service) ClaudeGeminiRequest(ctx context.Context, body []byte) (*GeminiRequest, string, error) {
	raw, err := decodeObject(body)
	if err != nil {
		return nil, "", err
	}
	return s.ClaudeRequestFromObject(ctx, raw)
}

// HasUnsupportedClaudeThread reports whether raw carries a stateful thread directive.
func HasUnsupportedClaudeThread(raw map[string]any) bool {
	thread := pickMap(raw, "thread")
	if thread == nil {
		return false
	}
	switch pickString(thread, "type") {
	case "create":
		return true
	case "continue":
		return strings.TrimSpace(pickString(thread, "previous_message_id")) != ""
	}
	return false
}

func (s *Service) ClaudeRequestFromObject(ctx context.Context, raw map[string]any) (*GeminiRequest, string, error) {
	requestedModel := pickString(raw, "model")
	if requestedModel == "" {
		return nil, "", domain.RequestError(400, "model is required")
	}
	if HasUnsupportedClaudeThread(raw) {
		return nil, "", domain.RequestError(400, "Message threads are not supported. Send the full conversation without 'thread'.")
	}
	rawMessages := pickList(raw, "messages")
	if len(rawMessages) == 0 {
		return nil, "", domain.RequestError(400, "messages is required")
	}
	if err := claudePreflight(raw); err != nil {
		return nil, "", err
	}
	resolvedModel := s.ResolveCompatModel("claude", requestedModel)
	req := &GeminiRequest{Model: resolvedModel, Raw: raw}
	proxy := s.activeProxy()
	var systemParts []map[string]any
	toolNames := map[string]string{}
	hasExplicitSig := false
	for _, item := range rawMessages {
		m := asMap(item)
		if m == nil {
			continue
		}
		if !strings.EqualFold(strings.TrimSpace(pickString(m, "role")), "assistant") {
			continue
		}
		for _, block := range pickList(m, "content") {
			bm := asMap(block)
			if bm == nil {
				continue
			}
			if pickString(bm, "type") == "tool_use" {
				if id := pickString(bm, "id"); id != "" {
					indexCompatCall(toolNames, id, pickString(bm, "name"))
				}
			}
		}
	}
	appendSystem := func(text string) {
		if text != "" {
			systemParts = append(systemParts, map[string]any{"text": text})
		}
	}
	switch v := raw["system"].(type) {
	case string:
		appendSystem(v)
	case []any:
		for _, item := range v {
			m := asMap(item)
			if m == nil {
				continue
			}
			if pickString(m, "type") == "text" {
				appendSystem(pickString(m, "text"))
			}
		}
	}
	for _, item := range rawMessages {
		m := asMap(item)
		if m == nil {
			continue
		}
		role := strings.ToLower(strings.TrimSpace(pickString(m, "role")))
		if role == "system" {
			for _, text := range claudeTexts(m["content"]) {
				appendSystem(text)
			}
			continue
		}
		content := GeminiContent{Role: "user"}
		if role == "assistant" {
			content.Role = "model"
		}
		blocks, _ := m["content"].([]any)
		if s, ok := m["content"].(string); ok {
			blocks = []any{map[string]any{"type": "text", "text": s}}
		}
		for _, block := range blocks {
			bm := asMap(block)
			if bm == nil {
				continue
			}
			switch pickString(bm, "type") {
			case "text":
				if s, ok := bm["text"].(string); ok {
					content.Parts = append(content.Parts, map[string]any{"text": s})
				}
			case "thinking":
				part := map[string]any{"text": pickString(bm, "thinking"), "thought": true}
				if sig := decodeSignatureEnvelope(pickString(bm, "signature")); sig != "" {
					part["thoughtSignature"] = sig
					hasExplicitSig = true
				}
				content.Parts = append(content.Parts, part)
			case "image":
				inline, err := claudeSourceToInline(ctx, pickMap(bm, "source"), proxy, "image/png")
				if err != nil {
					return nil, "", mediaRequestError(err)
				}
				content.Parts = append(content.Parts, inline)
			case "document":
				src := pickMap(bm, "source")
				if src == nil {
					return nil, "", domain.RequestError(400, "document requires a source")
				}
				switch pickString(src, "type") {
				case "text":
					content.Parts = append(content.Parts, map[string]any{"text": pickString(src, "data")})
				case "content":
					if s, ok := src["content"].(string); ok {
						content.Parts = append(content.Parts, map[string]any{"text": s})
					} else {
						for _, sub := range pickList(src, "content") {
							sm := asMap(sub)
							if sm == nil {
								continue
							}
							switch pickString(sm, "type") {
							case "text":
								if s, ok := sm["text"].(string); ok {
									content.Parts = append(content.Parts, map[string]any{"text": s})
								}
							case "image":
								inline, err := claudeSourceToInline(ctx, pickMap(sm, "source"), proxy, "image/png")
								if err != nil {
									return nil, "", mediaRequestError(err)
								}
								content.Parts = append(content.Parts, inline)
							}
						}
					}
				case "file":
					return nil, "", domain.RequestError(400, "file references (source.type=file) are not supported; provide inline base64, text, or content")
				default:
					inline, err := claudeSourceToInline(ctx, src, proxy, "application/pdf")
					if err != nil {
						return nil, "", mediaRequestError(err)
					}
					content.Parts = append(content.Parts, inline)
				}
			case "tool_use":
				args := map[string]any{}
				argsRewritten := false
				switch v := bm["input"].(type) {
				case nil:
				case map[string]any:
					args = v
				case string:
					if strings.TrimSpace(v) != "" {
						if parsed, err := decodeObject([]byte(v)); err == nil {
							args = parsed
						} else {
							argsRewritten = true
						}
					}
				default:
					argsRewritten = true
				}
				call := map[string]any{"name": pickString(bm, "name"), "args": args}
				if id := pickString(bm, "id"); id != "" {
					call["id"] = id
				}
				part := map[string]any{"functionCall": call}
				if argsRewritten {
					part["_compat_args_rewritten"] = true
				}
				if sig := claudeBlockSignature(bm); sig != "" {
					part["thoughtSignature"] = sig
					hasExplicitSig = true
				}
				content.Parts = append(content.Parts, part)
			case "tool_result":
				name, nameRewritten := compatResultName(toolNames, pickString(bm, "tool_use_id"), pickString(bm, "tool_name"))
				var texts []string
				var media []map[string]any
				if contentList, ok := bm["content"].([]any); ok {
					for _, item := range contentList {
						im := asMap(item)
						if im == nil {
							continue
						}
						switch pickString(im, "type") {
						case "text":
							texts = append(texts, pickString(im, "text"))
						case "document":
							if role == "user" {
								docText, docMedia, err := claudeResultDocument(im)
								if err != nil {
									return nil, "", mediaRequestError(err)
								}
								texts = append(texts, docText...)
								if docMedia != nil {
									media = append(media, docMedia)
								}
							}
						case "image":
							// Remote tool output is untrusted. Never fetch a URL on a tool's behalf.
							source := pickMap(im, "source")
							if source["type"] != "base64" && !(source["type"] == "url" && hasDataScheme(pickString(source, "url"))) {
								continue
							}
							inline, err := claudeSourceToInline(ctx, source, proxy, "image/png")
							if err != nil {
								return nil, "", mediaRequestError(err)
							}
							media = append(media, inline)
						}
					}
				} else if s, ok := bm["content"].(string); ok {
					texts = append(texts, s)
				}
				response := map[string]any{}
				if text, ok := bm["content"].(string); ok {
					response["result"] = text
				} else {
					nonempty := texts[:0]
					for _, text := range texts {
						if text != "" {
							nonempty = append(nonempty, text)
						}
					}
					if len(nonempty) > 0 {
						response["result"] = strings.Join(nonempty, "\n")
					}
				}
				if isError, _ := bm["is_error"].(bool); isError {
					response["is_error"] = true
				}
				resp := map[string]any{"name": name, "response": response}
				if id := pickString(bm, "tool_use_id"); id != "" {
					resp["id"] = id
				}
				part := map[string]any{"functionResponse": resp}
				if ambiguousCompatID(toolNames, pickString(bm, "tool_use_id")) {
					part = map[string]any{"text": compatTranscript("tool_result", name, pickString(bm, "tool_use_id"), response)}
				} else if nameRewritten {
					part["_compat_name_rewritten"] = true
				}
				content.Parts = append(content.Parts, part)
				content.Parts = append(content.Parts, media...)
			}
		}
		if len(content.Parts) > 0 {
			req.Contents = append(req.Contents, content)
		}
	}
	if len(systemParts) > 0 {
		req.SystemInstruction = &GeminiContent{Role: "user", Parts: systemParts}
	}
	if hasExplicitSig {
		req.MigrateHistory = true
	}
	req.Tools = claudeTools(pickList(raw, "tools"))
	req.ToolConfig = claudeToolChoice(raw["tool_choice"])
	req.GenerationConfig = claudeGenerationConfig(raw)
	if effort := claudeEffortWord(pickMap(raw, "thinking"), pickMap(raw, "output_config")); effort != "" {
		req.ReasoningEffort = effort
	}
	return req, requestedModel, nil
}

func claudeTexts(content any) []string {
	switch v := content.(type) {
	case string:
		return []string{v}
	case []any:
		var out []string
		for _, item := range v {
			m := asMap(item)
			if m == nil {
				continue
			}
			if pickString(m, "type") == "text" {
				out = append(out, pickString(m, "text"))
			}
		}
		return out
	}
	return nil
}

func claudeSourceToInline(ctx context.Context, src map[string]any, proxy, defaultMime string) (map[string]any, error) {
	switch pickString(src, "type") {
	case "base64":
		raw, _ := src["data"].(string)
		data, err := normalizeMediaBase64(raw)
		if err != nil {
			return nil, err
		}
		mimeType := pickString(src, "media_type")
		if mimeType == "" {
			mimeType = defaultMime
		}
		if mimeType == "" {
			mimeType = "image/png"
		}
		return map[string]any{"inlineData": map[string]any{"mimeType": mimeType, "data": data}}, nil
	case "url":
		mimeType, data, err := mediaToInline(ctx, pickString(src, "url"), proxy)
		if err != nil {
			return nil, err
		}
		return map[string]any{"inlineData": map[string]any{"mimeType": mimeType, "data": data}}, nil
	case "file":
		return nil, domain.RequestError(400, "file references (source.type=file) are not supported; provide inline base64 or url")
	default:
		return nil, domain.RequestError(400, "media source.type must be base64 or url")
	}
}

func claudeBlockSignature(block map[string]any) string {
	for _, carrier := range []string{"extra_content", "provider_specific_fields"} {
		if m := pickMap(block, carrier); m != nil {
			if sig := pickString(m, "thought_signature", "thoughtSignature"); sig != "" {
				return sig
			}
			if google := pickMap(m, "google"); google != nil {
				if sig := pickString(google, "thought_signature", "thoughtSignature"); sig != "" {
					return sig
				}
			}
		}
	}
	return pickString(block, "thought_signature", "thoughtSignature")
}

func claudeTools(tools []any) []map[string]any {
	var decls []any
	for _, item := range tools {
		m := asMap(item)
		if m == nil {
			continue
		}
		if t := pickString(m, "type"); t != "" && t != "custom" {
			continue
		}
		name := pickString(m, "name")
		if name == "" {
			continue
		}
		decl := map[string]any{"name": name}
		if desc := pickString(m, "description"); desc != "" {
			decl["description"] = desc
		}
		if schema := pickMap(m, "input_schema", "inputSchema"); schema != nil {
			decl["parameters"] = schema
		}
		decls = append(decls, decl)
	}
	if len(decls) == 0 {
		if tools != nil {
			return []map[string]any{}
		}
		return nil
	}
	return []map[string]any{{"functionDeclarations": decls}}
}

func claudeToolChoice(choice any) map[string]any {
	if choice == nil {
		return nil
	}
	m := asMap(choice)
	if m == nil {
		return nil
	}
	switch pickString(m, "type") {
	case "auto", "any":
		mode := "AUTO"
		if pickString(m, "type") == "any" {
			mode = "ANY"
		}
		return map[string]any{"functionCallingConfig": map[string]any{"mode": mode}}
	case "none":
		return map[string]any{"functionCallingConfig": map[string]any{"mode": "NONE"}}
	case "tool":
		return map[string]any{"functionCallingConfig": map[string]any{
			"mode": "ANY", "allowedFunctionNames": []string{pickString(m, "name")},
		}}
	}
	return nil
}

func claudeGenerationConfig(raw map[string]any) map[string]any {
	gc := map[string]any{}
	if n, ok := asInt(raw["max_tokens"]); ok {
		gc["maxOutputTokens"] = n
	}
	if v, ok := asFloat(raw["temperature"]); ok {
		gc["temperature"] = v
	}
	if v, ok := asFloat(raw["top_p"]); ok {
		gc["topP"] = v
	}
	if n, ok := asInt(raw["top_k"]); ok {
		gc["topK"] = n
	}
	if stop, ok := raw["stop_sequences"].([]any); ok {
		var list []string
		for _, x := range stop {
			if s, ok := x.(string); ok && s != "" {
				list = append(list, s)
			}
		}
		if len(list) > 0 {
			gc["stopSequences"] = list
		}
	}
	if oc := pickMap(raw, "output_config"); oc != nil {
		if format := pickMap(oc, "format"); format != nil {
			switch pickString(format, "type") {
			case "json_schema":
				gc["responseMimeType"] = "application/json"
				if schema := pickMap(format, "schema"); schema != nil {
					gc["responseSchema"] = schema
				}
			case "json_object":
				gc["responseMimeType"] = "application/json"
			}
		}
	}
	effortWord := claudeEffortWord(pickMap(raw, "thinking"), pickMap(raw, "output_config"))
	if thinking := pickMap(raw, "thinking"); thinking != nil {
		switch strings.ToLower(strings.TrimSpace(pickString(thinking, "type"))) {
		case "enabled":
			if level, ok := parseThinkingLevel(effortWord); ok {
				if level == 0 {
					gc["thinkingConfig"] = map[string]any{"thinkingLevel": "NONE"}
				} else {
					gc["thinkingConfig"] = map[string]any{"thinkingLevel": level}
				}
			} else {
				budget, _ := asInt(thinking["budget_tokens"])
				level := 3
				switch {
				case budget <= 0:
					level = 3
				case budget <= 2048:
					level = 1
				case budget <= 8192:
					level = 2
				case budget <= 32768:
					level = 3
				default:
					level = 5
				}
				gc["thinkingConfig"] = map[string]any{"thinkingLevel": level}
			}
		case "adaptive":
			if level, ok := parseThinkingLevel(effortWord); ok {
				if level == 0 {
					gc["thinkingConfig"] = map[string]any{"thinkingLevel": "NONE"}
				} else {
					gc["thinkingConfig"] = map[string]any{"thinkingLevel": level}
				}
			} else {
				gc["thinkingConfig"] = map[string]any{"thinkingLevel": 2}
			}
		case "disabled":
			gc["thinkingConfig"] = map[string]any{"thinkingLevel": "NONE"}
		}
	}
	if effortWord != "" {
		gc["reasoningEffort"] = effortWord
	}
	return gc
}

func claudeEffortWord(thinking, outputConfig map[string]any) string {
	if word := normalizeReasoningEffortWord(pick(outputConfig, "effort")); word != "" {
		return word
	}
	if word := normalizeReasoningEffortWord(pick(thinking, "effort")); word != "" {
		return word
	}
	return ""
}

func claudeUsageFromGemini(um map[string]any) map[string]any {
	prompt, _ := asInt(um["promptTokenCount"])
	candidatesTokens, _ := asInt(um["candidatesTokenCount"])
	thoughts, _ := asInt(um["thoughtsTokenCount"])
	cached, _ := asInt(um["cachedContentTokenCount"])
	inputTokens := prompt - cached
	if inputTokens < 0 {
		inputTokens = 0
	}
	out := map[string]any{"input_tokens": inputTokens, "output_tokens": candidatesTokens + thoughts}
	if cached != 0 {
		out["cache_read_input_tokens"] = cached
	}
	return out
}

func claudeErrorType(status int) string {
	switch status {
	case 400:
		return "invalid_request_error"
	case 401:
		return "authentication_error"
	case 403:
		return "permission_error"
	case 404:
		return "not_found_error"
	case 413:
		return "request_too_large"
	case 429:
		return "rate_limit_error"
	case 503, 529:
		return "overloaded_error"
	default:
		return "api_error"
	}
}

// ClaudeResponse builds an Anthropic message response.
func ClaudeResponse(gemini map[string]any, requestedModel string, stopSequences ...string) map[string]any {
	return ClaudeResponseWithContext(context.Background(), gemini, requestedModel, stopSequences...)
}

func ClaudeResponseWithContext(ctx context.Context, gemini map[string]any, requestedModel string, stopSequences ...string) map[string]any {
	trace := traceFromContext(ctx)
	if trace != nil {
		defer trace.EmitInboundLog()
	}
	candidates, _ := gemini["candidates"].([]any)
	var blocks []any
	rawFinish := ""
	var stopSequence any
	usage := map[string]any{"input_tokens": 0, "output_tokens": 0}
	hasToolUse := false
	var blockType, signature string
	var fragments []string
	stops := NewStopSequenceBuffer(stopSequences)
	flushText := func() {
		if blockType == "" {
			return
		}
		block := map[string]any{"type": blockType, blockType: strings.Join(fragments, "")}
		if blockType == "thinking" {
			block["signature"] = signature
		}
		blocks = append(blocks, block)
		blockType, signature = "", ""
		fragments = fragments[:0]
	}
	appendText := func(kind, text, sig string) {
		if blockType != kind || (kind == "thinking" && (signature != "" || sig != "")) {
			flushText()
			blockType = kind
		}
		if text != "" {
			fragments = append(fragments, text)
		}
		if sig != "" {
			signature = sig
		}
	}
	flushPending := func() {
		if text := stops.Flush(); text != "" {
			appendText("text", text, "")
		}
	}
	if len(candidates) > 0 {
		cm := asMap(candidates[0])
		rawFinish = pickString(cm, "finishReason")
		contentMap := pickMap(cm, "content")
		for _, p := range pickList(contentMap, "parts") {
			if stops.Matched() {
				break
			}
			pm := asMap(p)
			if pm == nil {
				continue
			}
			if thought, _ := pm["thought"].(bool); thought {
				text, sig := pickString(pm, "text"), ownedThoughtSignature(pm)
				if sig == "" {
					recordCompatSignatureDrop(trace, pm, "unrepresentable_thought_signature")
				} else if trace != nil {
					trace.RecordClientOutSig("thought", "thinking.signature", sig, "", "")
				}
				if text != "" || sig != "" {
					flushPending()
					appendText("thinking", text, encodeSignatureEnvelope(sig))
				}
				continue
			}
			call := pickMap(pm, "functionCall")
			if call == nil {
				recordCompatSignatureDrop(trace, pm, "unsupported_claude_signature_carrier")
			}
			if s := pickString(pm, "text"); s != "" {
				if text := stops.Feed(s, false); text != "" {
					appendText("text", text, "")
				}
			}
			if !stops.Matched() {
				if notice := claudeMediaNotice(pm); notice != "" {
					flushPending()
					flushText()
					blocks = append(blocks, map[string]any{"type": "text", "text": notice})
				}
			}
			if code := codeText(pm); code != "" && !stops.Matched() {
				if text := stops.Feed(code, false); text != "" {
					appendText("text", text, "")
				}
			}
			if call != nil && !stops.Matched() {
				if !upstreamStoppedNormally(rawFinish) {
					recordCompatSignatureDrop(trace, pm, "unconfirmed_tool_call")
					continue
				}
				// Only a delivered tool block separates adjacent text, as in SSE.
				flushPending()
				flushText()
				hasToolUse = true
				args := call["args"]
				if args == nil {
					args = map[string]any{}
				}
				id := pickString(call, "id")
				if id == "" {
					id = "toolu_" + randomHex(12)
				}
				block := map[string]any{
					"type": "tool_use", "id": id, "name": pickString(call, "name"), "input": args,
				}
				if sig := pickString(pm, "thoughtSignature"); sig != "" {
					block["extra_content"] = chatSignatureExtra(sig)
					if trace != nil {
						trace.RecordClientOutSig("function_call", "extra_content", sig, id, pickString(call, "name"))
					}
				}
				blocks = append(blocks, block)
			}
		}
	}
	flushPending()
	flushText()
	stopReason := claudeStopReason(rawFinish, hasToolUse)
	if !hasToolUse && stops.Matched() && upstreamStoppedNormally(rawFinish) {
		stopReason = "stop_sequence"
		stopSequence = stops.Hit()
	}
	if len(blocks) == 0 {
		blocks = []any{}
		if upstreamStoppedNormally(rawFinish) {
			blocks = append(blocks, map[string]any{"type": "text", "text": ""})
		}
	}
	if um := pickMap(gemini, "usageMetadata"); um != nil {
		usage = claudeUsageFromGemini(um)
	}
	return map[string]any{
		"id": "msg_" + randomHex(12), "type": "message", "role": "assistant",
		"model": requestedModel, "content": blocks, "stop_reason": stopReason,
		"stop_sequence": stopSequence, "usage": usage,
	}
}

// Messages cannot return binary content as a text block. Report the format
// limitation rather than turning a potentially large attachment into prose.
func claudeMediaNotice(part map[string]any) string {
	inline := pickMap(part, "inlineData", "inline_data")
	if pickString(inline, "data") == "" {
		return ""
	}
	kind := "Inline media"
	if strings.HasPrefix(strings.ToLower(pickString(inline, "mimeType", "mime_type")), "image/") {
		kind = "Image"
	}
	return "[" + kind + " output is unavailable in the Claude Messages format. Use the native Gemini endpoint for binary output.]"
}

func claudeStopReason(raw string, hasToolUse bool) string {
	switch raw {
	case "STOP":
		if hasToolUse {
			return "tool_use"
		}
		return "end_turn"
	case "MAX_TOKENS":
		return "max_tokens"
	case "SAFETY", "RECITATION", "BLOCKLIST", "PROHIBITED_CONTENT", "SPII",
		"IMAGE_SAFETY", "IMAGE_PROHIBITED_CONTENT", "IMAGE_OTHER", "IMAGE_RECITATION",
		"LANGUAGE", "MALFORMED_FUNCTION_CALL", "UNEXPECTED_TOOL_CALL", "TOO_MANY_TOOL_CALLS",
		"NO_IMAGE", "MISSING_THOUGHT_SIGNATURE":
		return "refusal"
	default:
		return "max_tokens"
	}
}

func encodeSignatureEnvelope(sig string) string {
	if sig == "" {
		return ""
	}
	payload, _ := json.Marshal(map[string]string{"aistudio_thought_signature": sig})
	return base64.StdEncoding.EncodeToString(payload)
}

func decodeSignatureEnvelope(value string) string {
	if value == "" {
		return ""
	}
	decoded, err := base64.StdEncoding.DecodeString(value)
	if err != nil {
		return ""
	}
	var payload struct {
		Signature string `json:"aistudio_thought_signature"`
	}
	if json.Unmarshal(decoded, &payload) == nil && payload.Signature != "" {
		return payload.Signature
	}
	return ""
}

// ClaudeStream converts Gemini stream frames to Anthropic SSE events.
func ClaudeStream(frames <-chan map[string]any, requestedModel string, stopSequences ...string) <-chan StreamEvent {
	return ClaudeStreamWithContext(context.Background(), frames, requestedModel, stopSequences...)
}

// ClaudeStreamWithContext converts Gemini stream frames to Anthropic SSE
// events, stopping cleanly when ctx is cancelled.
func ClaudeStreamWithContext(ctx context.Context, frames <-chan map[string]any, requestedModel string, stopSequences ...string) <-chan StreamEvent {
	out := make(chan StreamEvent, 1)
	go func() {
		defer close(out)
		trace := traceFromContext(ctx)
		if trace != nil {
			defer trace.EmitInboundLog()
		}
		id := "msg_" + randomHex(12)
		started, startCached := false, false
		startMessage := func(meter map[string]any) bool {
			if started {
				return true
			}
			usage := claudeUsageFromGemini(meter)
			if usage["output_tokens"] == 0 {
				usage["output_tokens"] = 1
			}
			_, startCached = usage["cache_read_input_tokens"]
			started = true
			return emitStreamEvent(ctx, out, StreamEvent{Event: "message_start", Data: map[string]any{
				"type": "message_start", "message": map[string]any{
					"id": id, "type": "message", "role": "assistant", "model": requestedModel,
					"content": []any{}, "stop_reason": nil, "stop_sequence": nil, "usage": usage,
				},
			}}) && emitStreamEvent(ctx, out, StreamEvent{Event: "ping", Data: map[string]any{"type": "ping"}})
		}
		blockIndex := 0
		openBlock := ""
		thinkingSigned := false
		usage := map[string]any{"input_tokens": 0, "output_tokens": 0}
		rawFinish := ""
		hasToolUse := false
		stopBuf := NewStopSequenceBuffer(stopSequences)
		closeBlock := func() bool {
			if openBlock != "" {
				if !emitStreamEvent(ctx, out, StreamEvent{Event: "content_block_stop", Data: map[string]any{"type": "content_block_stop", "index": blockIndex}}) {
					return false
				}
				blockIndex++
				openBlock = ""
				thinkingSigned = false
			}
			return true
		}
		emitText := func(textOut string) bool {
			if textOut == "" {
				return true
			}
			if openBlock != "text" {
				if !closeBlock() {
					return false
				}
				if !emitStreamEvent(ctx, out, StreamEvent{Event: "content_block_start", Data: map[string]any{
					"type": "content_block_start", "index": blockIndex,
					"content_block": map[string]any{"type": "text", "text": ""},
				}}) {
					return false
				}
				openBlock = "text"
			}
			return emitStreamEvent(ctx, out, StreamEvent{Event: "content_block_delta", Data: map[string]any{
				"type": "content_block_delta", "index": blockIndex,
				"delta": map[string]any{"type": "text_delta", "text": textOut},
			}})
		}
		rule, _ := ctx.Value(claudeToolRuleKey{}).(claudeToolRule)
		for frame := range streamFramesWithConfirmedCalls(ctx, frames, true, rule.check(ctx, stopBuf)) {
			// Anthropic clients may read initial input usage only from message_start.
			// Use the first publishable frame; do not wait for a later meter.
			if !startMessage(pickMap(frame, "usageMetadata")) {
				return
			}
			if errMap := pickMap(frame, "error"); errMap != nil {
				if frame[streamInterrupted] != true && (!emitText(stopBuf.Flush()) || !closeBlock()) {
					return
				}
				code, _ := asInt(errMap["code"])
				emitStreamEvent(ctx, out, StreamEvent{Event: "error", Data: map[string]any{
					"type": "error", "error": map[string]any{
						"type":    claudeErrorType(code),
						"message": pickString(errMap, "message"),
					},
				}})
				return
			}
			if um := pickMap(frame, "usageMetadata"); um != nil {
				usage = claudeUsageFromGemini(um)
			}
			candidates, _ := frame["candidates"].([]any)
			for _, c := range candidates {
				cm := asMap(c)
				if fr := pickString(cm, "finishReason"); fr != "" {
					rawFinish = fr
				}
				contentMap := pickMap(cm, "content")
				for _, p := range pickList(contentMap, "parts") {
					if stopBuf.Matched() {
						break
					}
					pm := asMap(p)
					if pm == nil {
						continue
					}
					if thought, _ := pm["thought"].(bool); thought {
						text, sig := pickString(pm, "text"), ownedThoughtSignature(pm)
						if sig == "" {
							recordCompatSignatureDrop(trace, pm, "unrepresentable_thought_signature")
						}
						if text == "" && sig == "" {
							continue
						}
						if !emitText(stopBuf.Flush()) {
							return
						}
						if openBlock != "thinking" || thinkingSigned || sig != "" {
							if !closeBlock() {
								return
							}
							if !emitStreamEvent(ctx, out, StreamEvent{Event: "content_block_start", Data: map[string]any{
								"type": "content_block_start", "index": blockIndex,
								"content_block": map[string]any{"type": "thinking", "thinking": "", "signature": ""},
							}}) {
								return
							}
							openBlock = "thinking"
						}
						if text != "" {
							if !emitStreamEvent(ctx, out, StreamEvent{Event: "content_block_delta", Data: map[string]any{
								"type": "content_block_delta", "index": blockIndex,
								"delta": map[string]any{"type": "thinking_delta", "thinking": text},
							}}) {
								return
							}
						}
						if sig != "" {
							thinkingSigned = true
							if !emitStreamEvent(ctx, out, StreamEvent{Event: "content_block_delta", Data: map[string]any{
								"type": "content_block_delta", "index": blockIndex,
								"delta": map[string]any{"type": "signature_delta", "signature": encodeSignatureEnvelope(sig)},
							}}) {
								return
							}
							if trace != nil {
								trace.RecordClientOutSig("thought", "signature_delta.signature", sig, "", "")
							}
						}
						continue
					}
					call := pickMap(pm, "functionCall")
					if call == nil {
						recordCompatSignatureDrop(trace, pm, "unsupported_claude_signature_carrier")
					}
					if text := pickString(pm, "text"); text != "" && !emitText(stopBuf.Feed(text, false)) {
						return
					}
					if !stopBuf.Matched() {
						if notice := claudeMediaNotice(pm); notice != "" {
							if !emitText(stopBuf.Flush()) || !closeBlock() || !emitText(notice) || !closeBlock() {
								return
							}
						}
					}
					if code := codeText(pm); code != "" && !stopBuf.Matched() && !emitText(stopBuf.Feed(code, false)) {
						return
					}
					if call != nil && !stopBuf.Matched() {
						hasToolUse = true
						if !emitText(stopBuf.Flush()) || !closeBlock() {
							return
						}
						argsJSON := marshalToolArgs(call["args"])
						callID := pickString(call, "id")
						if callID == "" {
							callID = "toolu_" + randomHex(12)
						}
						toolBlock := map[string]any{"type": "tool_use", "id": callID, "name": pickString(call, "name"), "input": map[string]any{}}
						sig := pickString(pm, "thoughtSignature")
						if sig != "" {
							toolBlock["extra_content"] = chatSignatureExtra(sig)
						}
						if !emitStreamEvent(ctx, out, StreamEvent{Event: "content_block_start", Data: map[string]any{
							"type": "content_block_start", "index": blockIndex,
							"content_block": toolBlock,
						}}) {
							return
						}
						if !emitStreamEvent(ctx, out, StreamEvent{Event: "content_block_delta", Data: map[string]any{
							"type": "content_block_delta", "index": blockIndex,
							"delta": map[string]any{"type": "input_json_delta", "partial_json": argsJSON},
						}}) {
							return
						}
						if !emitStreamEvent(ctx, out, StreamEvent{Event: "content_block_stop", Data: map[string]any{"type": "content_block_stop", "index": blockIndex}}) {
							return
						}
						if trace != nil {
							trace.RecordClientOutSig("function_call", "extra_content", sig, callID, pickString(call, "name"))
						}
						blockIndex++
					}
				}
			}
		}
		if ctx.Err() != nil || !startMessage(nil) {
			return
		}
		if _, ok := usage["cache_read_input_tokens"]; startCached && !ok {
			usage["cache_read_input_tokens"] = 0
		}
		if !emitText(stopBuf.Flush()) || !closeBlock() {
			return
		}
		if blockIndex == 0 && upstreamStoppedNormally(rawFinish) {
			if !emitStreamEvent(ctx, out, StreamEvent{Event: "content_block_start", Data: map[string]any{
				"type": "content_block_start", "index": 0,
				"content_block": map[string]any{"type": "text", "text": ""},
			}}) {
				return
			}
			if !emitStreamEvent(ctx, out, StreamEvent{Event: "content_block_stop", Data: map[string]any{
				"type": "content_block_stop", "index": 0,
			}}) {
				return
			}
		}
		stopReason := claudeStopReason(rawFinish, hasToolUse)
		var stopSeqVal any
		if !hasToolUse && stopBuf.Matched() && upstreamStoppedNormally(rawFinish) {
			stopReason = "stop_sequence"
			stopSeqVal = stopBuf.Hit()
		}
		if !emitStreamEvent(ctx, out, StreamEvent{Event: "message_delta", Data: map[string]any{
			"type":  "message_delta",
			"delta": map[string]any{"stop_reason": stopReason, "stop_sequence": stopSeqVal},
			"usage": usage,
		}}) {
			return
		}
		emitStreamEvent(ctx, out, StreamEvent{Event: "message_stop", Data: map[string]any{"type": "message_stop"}})
	}()
	return out
}
