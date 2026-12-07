package application

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"iter"
	"strings"
	"time"

	"aistudioapi/internal/domain"
	"aistudioapi/internal/requestctx"
	"aistudioapi/internal/requestmemory"
	"aistudioapi/internal/signatures"
	"aistudioapi/internal/wire"
)

// StreamEvent is one protocol-specific streaming event.
type StreamEvent struct {
	Event string
	Data  map[string]any
}

// streamInterrupted marks a local cancellation or deadline. An adapter must
// not publish text that it was still holding as a possible stop prefix.
const streamInterrupted = "_gateway_stream_interrupted"

func randomHex(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// OpenAIMessage is a parsed OpenAI chat message.
type OpenAIMessage struct {
	Role             string
	Content          any
	Name             string
	ToolCallID       string
	ToolCalls        []any
	ReasoningContent *string
	ReasoningSig     string
	ReasoningDetails []any
	Refusal          any
}

func parseOpenAIMessages(raw []any) []OpenAIMessage {
	var out []OpenAIMessage
	for _, item := range raw {
		m := asMap(item)
		if m == nil {
			continue
		}
		reasoning, hasReasoning := m["reasoning_content"].(string)
		sig := realThoughtSignature(claudeBlockSignature(m))
		if reasoning == "" && (!hasReasoning || sig == "") {
			if legacy, ok := m["reasoning"].(string); ok {
				reasoning, hasReasoning = legacy, true
			}
		}
		var reasoningContent *string
		if hasReasoning {
			reasoningContent = &reasoning
		}
		out = append(out, OpenAIMessage{
			Role:             pickString(m, "role"),
			Content:          m["content"],
			Name:             pickString(m, "name"),
			ToolCallID:       pickString(m, "tool_call_id"),
			ToolCalls:        pickList(m, "tool_calls"),
			ReasoningContent: reasoningContent,
			ReasoningSig:     sig,
			ReasoningDetails: pickList(m, "reasoning_details"),
			Refusal:          m["refusal"],
		})
	}
	return out
}

func openAIReasoningHistory(msg OpenAIMessage) []map[string]any {
	hasScalar := msg.ReasoningContent != nil && (*msg.ReasoningContent != "" || msg.ReasoningSig != "")
	var details []map[string]any
	var detailText strings.Builder
	signedDetail := false
	for _, detail := range msg.ReasoningDetails {
		dm := asMap(detail)
		text, hasText := dm["text"].(string)
		if !hasText {
			text, hasText = dm["summary"].(string)
		}
		rawSig := pickString(dm, "signature")
		sig := realThoughtSignature(decodeSignatureEnvelope(rawSig))
		format := strings.ToLower(strings.TrimSpace(pickString(dm, "format")))
		googleFormat := format == "" || strings.Contains(format, "google") || strings.Contains(format, "gemini")
		if sig == "" && (format == "google-gemini-v1" || (!hasScalar && googleFormat)) {
			sig = realThoughtSignature(rawSig)
		}
		if !hasText || (text == "" && sig == "") {
			continue
		}
		part := map[string]any{"text": text, "thought": true}
		if sig != "" {
			part["thoughtSignature"] = sig
			signedDetail = true
		}
		details = append(details, part)
		detailText.WriteString(text)
	}
	if !hasScalar {
		return details
	}
	// Some clients echo signed, individually owned details with a flattened
	// display string. Prefer those owners only when they are an exact mirror.
	if msg.ReasoningSig == "" && signedDetail && detailText.String() == *msg.ReasoningContent {
		return details
	}
	part := map[string]any{"text": *msg.ReasoningContent, "thought": true}
	if msg.ReasoningSig != "" {
		part["thoughtSignature"] = msg.ReasoningSig
	}
	return []map[string]any{part}
}

// OpenAIGeminiRequest converts an OpenAI chat request to Gemini.
func (s *Service) OpenAIGeminiRequest(ctx context.Context, body []byte) (*GeminiRequest, string, error) {
	raw, err := decodeObject(body)
	if err != nil {
		return nil, "", err
	}
	return s.OpenAIRequestFromObject(ctx, raw)
}

func (s *Service) OpenAIRequestFromObject(ctx context.Context, raw map[string]any) (*GeminiRequest, string, error) {
	requestedModel := pickString(raw, "model")
	if requestedModel == "" {
		return nil, "", domain.RequestError(400, "model is required")
	}
	if raw["n"] != nil {
		if n, ok := asInt(raw["n"]); !ok || n != 1 {
			return nil, "", domain.RequestError(400, "only n=1 is supported")
		}
	}
	messages := parseOpenAIMessages(pickList(raw, "messages"))
	if len(messages) == 0 {
		return nil, "", domain.RequestError(400, "messages is required")
	}
	resolvedModel := s.ResolveCompatModel("openai", requestedModel)
	req := &GeminiRequest{Model: resolvedModel, Raw: raw}
	proxy := s.activeProxy()
	var systemParts []map[string]any
	toolNames := map[string]string{}
	hasExplicitSig := false
	for _, msg := range messages {
		for _, tc := range msg.ToolCalls {
			tcm := asMap(tc)
			if tcm == nil {
				continue
			}
			fn := pickMap(tcm, "function")
			if fn == nil {
				continue
			}
			if id := pickString(tcm, "id"); id != "" {
				toolNames[id] = pickString(fn, "name")
			}
		}
	}
	for _, msg := range messages {
		switch strings.ToLower(msg.Role) {
		case "system", "developer":
			for _, text := range textFromContent(msg.Content) {
				systemParts = append(systemParts, map[string]any{"text": text})
			}
		case "assistant":
			content := GeminiContent{Role: "model"}
			for _, part := range openAIReasoningHistory(msg) {
				content.Parts = append(content.Parts, part)
				hasExplicitSig = hasExplicitSig || part["thoughtSignature"] != nil
			}
			if msg.Refusal != nil {
				if s, ok := msg.Refusal.(string); ok && s != "" {
					content.Parts = append(content.Parts, map[string]any{"text": s})
				}
			}
			parts, err := openAIContentParts(ctx, msg.Content, proxy)
			if err != nil {
				return nil, "", mediaRequestError(err)
			}
			content.Parts = append(content.Parts, parts...)
			for _, tc := range msg.ToolCalls {
				tcm := asMap(tc)
				if tcm == nil {
					continue
				}
				fn := pickMap(tcm, "function")
				if fn == nil {
					continue
				}
				args := map[string]any{}
				argsRewritten := false
				if rawArgs, ok := fn["arguments"].(string); ok {
					if strings.TrimSpace(rawArgs) != "" {
						if parsed, err := decodeObject([]byte(rawArgs)); err == nil {
							args = parsed
						} else {
							argsRewritten = true
						}
					}
				} else if m, ok := fn["arguments"].(map[string]any); ok {
					args = m
				} else if fn["arguments"] != nil {
					argsRewritten = true
				}
				call := map[string]any{"name": pickString(fn, "name"), "args": args}
				if id := pickString(tcm, "id"); id != "" {
					call["id"] = id
				}
				part := map[string]any{"functionCall": call}
				if argsRewritten {
					part["_compat_args_rewritten"] = true
				}
				if sig := claudeBlockSignature(tcm); sig != "" {
					part["thoughtSignature"] = sig
					hasExplicitSig = true
				}
				content.Parts = append(content.Parts, part)
			}
			if len(content.Parts) > 0 {
				req.Contents = append(req.Contents, content)
			}
		case "tool", "function":
			text := strings.Join(textFromContent(msg.Content), "\n")
			response := map[string]any{"result": text}
			trimmed := strings.TrimSpace(text)
			if strings.HasPrefix(trimmed, "{") {
				if parsed, err := decodeObject([]byte(trimmed)); err == nil {
					response = parsed
				}
			}
			name := msg.Name
			if name == "" && msg.ToolCallID != "" {
				name = toolNames[msg.ToolCallID]
			}
			nameRewritten := false
			if name == "" {
				name = "unknown"
				nameRewritten = true
			}
			resp := map[string]any{"name": name, "response": response}
			if msg.ToolCallID != "" {
				resp["id"] = msg.ToolCallID
			}
			part := map[string]any{"functionResponse": resp}
			if nameRewritten {
				part["_compat_name_rewritten"] = true
			}
			// Merge consecutive tool responses into a single user turn so
			// multi-tool calls stay paired with their single model turn.
			if n := len(req.Contents); n > 0 && req.Contents[n-1].Role == "user" && isFunctionResponseTurn(req.Contents[n-1]) {
				req.Contents[n-1].Parts = append(req.Contents[n-1].Parts, part)
			} else {
				req.Contents = append(req.Contents, GeminiContent{Role: "user", Parts: []map[string]any{part}})
			}
		default:
			content := GeminiContent{Role: "user"}
			parts, err := openAIContentParts(ctx, msg.Content, proxy)
			if err != nil {
				return nil, "", mediaRequestError(err)
			}
			content.Parts = append(content.Parts, parts...)
			if len(content.Parts) == 0 {
				content.Parts = append(content.Parts, map[string]any{"text": ""})
			}
			req.Contents = append(req.Contents, content)
		}
	}
	if len(systemParts) > 0 {
		req.SystemInstruction = &GeminiContent{Role: "user", Parts: systemParts}
	}
	if hasExplicitSig {
		req.MigrateHistory = true
	}
	req.Tools = openAITools(pickList(raw, "tools"))
	req.ToolConfig = openAIToolChoice(raw["tool_choice"])
	req.GenerationConfig = openAIGenerationConfig(raw)
	req.ReasoningEffort = openAIReasoningEffort(raw)
	return req, requestedModel, nil
}

func isFunctionResponseTurn(c GeminiContent) bool {
	if len(c.Parts) == 0 || c.Parts[0]["functionResponse"] == nil {
		return false
	}
	for _, p := range c.Parts[1:] {
		if p["functionResponse"] == nil && p["inlineData"] == nil {
			return false
		}
	}
	return true
}

func textFromContent(content any) []string {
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
			switch pickString(m, "type") {
			case "text", "output_text", "input_text", "summary_text":
				if s, ok := m["text"].(string); ok {
					out = append(out, s)
				}
			}
		}
		return out
	}
	return nil
}

// openAIContentParts keeps text and attachments in the caller's order.
func openAIContentParts(ctx context.Context, content any, proxy string) ([]map[string]any, error) {
	if text, ok := content.(string); ok {
		return []map[string]any{{"text": text}}, nil
	}
	list, ok := content.([]any)
	if !ok {
		return nil, nil
	}
	var out []map[string]any
	for _, item := range list {
		m := asMap(item)
		if m == nil {
			continue
		}
		switch pickString(m, "type") {
		case "text", "output_text", "input_text", "summary_text":
			if text, ok := m["text"].(string); ok {
				out = append(out, map[string]any{"text": text})
			}
		case "refusal":
			if text := pickString(m, "refusal", "text"); text != "" {
				out = append(out, map[string]any{"text": text})
			}
		case "image_url":
			rawURL := ""
			if iu := pickMap(m, "image_url"); iu != nil {
				rawURL = pickString(iu, "url")
			} else if s, ok := m["image_url"].(string); ok {
				rawURL = s
			}
			if rawURL == "" {
				return nil, domain.RequestError(400, "image_url requires a URL or data URL")
			}
			mimeType, data, err := mediaToInline(ctx, rawURL, proxy)
			if err != nil {
				return nil, err
			}
			out = append(out, map[string]any{"inlineData": map[string]any{"mimeType": mimeType, "data": data}})
		case "input_audio":
			part, err := audioInputPart(pickMap(m, "input_audio"))
			if err != nil {
				return nil, err
			}
			out = append(out, part)
		case "file":
			file := pickMap(m, "file")
			data, _ := pick(file, "file_data", "file_data_url").(string)
			if data == "" {
				return nil, domain.RequestError(400, "file requires inline file.file_data")
			}
			part, err := fileInputPart(data, pickString(file, "filename"))
			if err != nil {
				return nil, err
			}
			out = append(out, part)
		}
	}
	return out, nil
}

func inlineDataMarkdown(pm map[string]any) string {
	inline := pickMap(pm, "inlineData", "inline_data")
	if inline == nil {
		return ""
	}
	mimeType := pickString(inline, "mimeType", "mime_type")
	data := pickString(inline, "data")
	if data == "" {
		return ""
	}
	if mimeType == "" {
		mimeType = "image/png"
	}
	if strings.HasPrefix(strings.ToLower(mimeType), "image/") {
		return "![image](data:" + mimeType + ";base64," + data + ")"
	}
	return ""
}

func openAITools(tools []any) []map[string]any {
	var decls []any
	for _, item := range tools {
		m := asMap(item)
		if m == nil {
			continue
		}
		if t := pickString(m, "type"); t != "" && t != "function" {
			continue
		}
		fn := pickMap(m, "function")
		if fn == nil {
			fn = m
		}
		decl := map[string]any{"name": pickString(fn, "name")}
		if desc := pickString(fn, "description"); desc != "" {
			decl["description"] = desc
		}
		if params := pickMap(fn, "parameters"); params != nil {
			decl["parameters"] = params
		}
		if strict, ok := fn["strict"].(bool); ok {
			decl["strict"] = strict
		}
		decls = append(decls, decl)
	}
	if len(decls) == 0 {
		return nil
	}
	return []map[string]any{{"functionDeclarations": decls}}
}

func openAIToolChoice(choice any) map[string]any {
	if choice == nil {
		return nil
	}
	if s, ok := choice.(string); ok {
		switch strings.ToLower(s) {
		case "none":
			return map[string]any{"functionCallingConfig": map[string]any{"mode": "NONE"}}
		case "required":
			return map[string]any{"functionCallingConfig": map[string]any{"mode": "ANY"}}
		default:
			return map[string]any{"functionCallingConfig": map[string]any{"mode": "AUTO"}}
		}
	}
	m := asMap(choice)
	if m == nil {
		return nil
	}
	switch pickString(m, "type") {
	case "function":
		name := pickString(pickMap(m, "function"), "name")
		if name == "" {
			name = pickString(m, "name")
		}
		return map[string]any{"functionCallingConfig": map[string]any{"mode": "ANY", "allowedFunctionNames": []string{name}}}
	case "none":
		return map[string]any{"functionCallingConfig": map[string]any{"mode": "NONE"}}
	case "allowed_tools":
		src := m
		if nested := pickMap(m, "allowed_tools"); nested != nil {
			src = nested
		}
		mode := "AUTO"
		switch strings.ToLower(pickString(src, "mode")) {
		case "required":
			mode = "ANY"
		case "none":
			mode = "NONE"
		}
		names := []string{}
		for _, t := range pickList(src, "tools") {
			if s, ok := t.(string); ok && s != "" {
				names = append(names, s)
			} else if tm := asMap(t); tm != nil {
				if fn := pickMap(tm, "function"); fn != nil {
					if n := pickString(fn, "name"); n != "" {
						names = append(names, n)
					}
				} else if n := pickString(tm, "name"); n != "" {
					names = append(names, n)
				}
			}
		}
		cfg := map[string]any{"mode": mode}
		if len(names) > 0 {
			cfg["allowedFunctionNames"] = names
		}
		return map[string]any{"functionCallingConfig": cfg}
	}
	return nil
}

func openAIGenerationConfig(raw map[string]any) map[string]any {
	gc := map[string]any{}
	if v, ok := asFloat(raw["temperature"]); ok {
		gc["temperature"] = v
	}
	if v, ok := asFloat(raw["top_p"]); ok {
		gc["topP"] = v
	}
	if n, ok := asInt(pick(raw, "max_completion_tokens", "max_tokens")); ok {
		gc["maxOutputTokens"] = n
	}
	if stop := raw["stop"]; stop != nil {
		switch v := stop.(type) {
		case string:
			if v != "" {
				gc["stopSequences"] = []string{v}
			}
		case []any:
			var list []string
			for _, x := range v {
				if s, ok := x.(string); ok && s != "" {
					list = append(list, s)
				}
			}
			if len(list) > 0 {
				gc["stopSequences"] = list
			}
		}
	}
	if v, ok := asFloat(raw["frequency_penalty"]); ok {
		gc["frequencyPenalty"] = v
	}
	if v, ok := asFloat(raw["presence_penalty"]); ok {
		gc["presencePenalty"] = v
	}
	if n, ok := asInt(raw["seed"]); ok {
		gc["seed"] = n
	}
	if v, ok := raw["logprobs"].(bool); ok {
		gc["responseLogprobs"] = v
	}
	if n, ok := asInt(raw["top_logprobs"]); ok {
		gc["logprobs"] = n
	}
	if rf := pickMap(raw, "response_format"); rf != nil {
		switch pickString(rf, "type") {
		case "json_object":
			gc["responseMimeType"] = "application/json"
		case "json_schema":
			if schema := pickMap(rf, "json_schema"); schema != nil {
				gc["responseMimeType"] = "application/json"
				if s := pickMap(schema, "schema"); s != nil {
					gc["responseSchema"] = s
				}
			}
		}
	}
	return gc
}

func openAIReasoningEffort(raw map[string]any) string {
	if v := pickString(raw, "reasoning_effort"); v != "" {
		return v
	}
	if reasoning := pickMap(raw, "reasoning"); reasoning != nil {
		if v := pickString(reasoning, "effort"); v != "" {
			return v
		}
	}
	if thinking := pickMap(raw, "thinking"); thinking != nil {
		if strings.EqualFold(pickString(thinking, "type"), "disabled") {
			return "none"
		}
		if n, ok := asInt(pick(thinking, "budget_tokens", "max_budget_tokens")); ok {
			switch {
			case n <= 0:
				return "none"
			case n <= 2048:
				return "low"
			case n <= 8192:
				return "medium"
			case n <= 32768:
				return "high"
			default:
				return "xhigh"
			}
		}
	}
	if v, ok := raw["enable_thinking"].(bool); ok {
		if v {
			return "medium"
		}
		return "none"
	}
	return ""
}

// OpenAIResponse builds a chat.completion response.
type chatReasoning struct {
	trace      *signatures.Trace
	count      int
	sawBody    bool
	firstEmpty bool
	signature  string
}

func (r *chatReasoning) thought(part map[string]any) string {
	text, _ := part["text"].(string)
	sig := ownedThoughtSignature(part)
	if text != "" || sig != "" {
		r.count++
		if r.count == 1 && !r.sawBody {
			r.signature, r.firstEmpty = sig, text == ""
			if sig != "" {
				return text
			}
		}
	}
	if r.trace != nil {
		reason := "thought_part_unrepresentable"
		if sig != "" {
			reason = "multi_thought_scalar_limit"
			if r.sawBody {
				reason = "thought_after_body"
			}
		}
		r.trace.RecordClientOutDrop("thought", pickString(part, "thoughtSignature"), reason, "", "")
	}
	return text
}

func (r *chatReasoning) writeSignature(message map[string]any) {
	if r.signature == "" {
		return
	}
	if r.count != 1 {
		if r.trace != nil {
			r.trace.RecordClientOutDrop("thought", r.signature, "multi_thought_scalar_limit", "", "")
		}
		return
	}
	message["extra_content"] = chatSignatureExtra(r.signature)
	if r.firstEmpty {
		message["reasoning_content"] = ""
	}
	if r.trace != nil {
		r.trace.RecordClientOutSig("thought", "extra_content.google.thought_signature", r.signature, "", "")
	}
}

func (r *chatReasoning) observeBody(part map[string]any) {
	carrier, name, callID := partSignatureCarrier(part)
	if carrier == "function_call" || carrier == "inline_data" || pickString(part, "text") != "" ||
		part["functionResponse"] != nil || part["fileData"] != nil || part["executableCode"] != nil || part["codeExecutionResult"] != nil {
		r.sawBody = true
	}
	if r.trace != nil && carrier != "function_call" {
		r.trace.RecordClientOutDrop(carrier, pickString(part, "thoughtSignature"), "unsupported_chat_signature_carrier", callID, name)
	}
}

func chatSignatureExtra(signature string) map[string]any {
	return map[string]any{"google": map[string]any{"thought_signature": signature}}
}

func OpenAIResponse(gemini map[string]any, requestedModel string, stopSequences ...string) map[string]any {
	return OpenAIResponseWithContext(context.Background(), gemini, requestedModel, stopSequences...)
}

func OpenAIResponseWithContext(ctx context.Context, gemini map[string]any, requestedModel string, stopSequences ...string) map[string]any {
	trace := traceFromContext(ctx)
	if trace != nil {
		defer trace.EmitInboundLog()
	}
	reasoning := chatReasoning{trace: trace}
	candidates, _ := gemini["candidates"].([]any)
	var contentParts, reasoningParts []string
	var toolCalls []any
	rawFinish := "STOP"
	usage := map[string]any{"prompt_tokens": 0, "completion_tokens": 0, "total_tokens": 0}
	stops := NewStopSequenceBuffer(stopSequences)
	flushContent := func() {
		if pending := stops.Flush(); pending != "" {
			contentParts = append(contentParts, pending)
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
				if s := reasoning.thought(pm); s != "" {
					flushContent()
					reasoningParts = append(reasoningParts, s)
				}
				continue
			}
			reasoning.observeBody(pm)
			if call := pickMap(pm, "functionCall"); call != nil {
				flushContent()
				if !upstreamStoppedNormally(rawFinish) {
					recordCompatSignatureDrop(trace, pm, "unconfirmed_tool_call")
					continue
				}
				argsJSON := marshalToolArgs(call["args"])
				id := pickString(call, "id")
				if id == "" {
					id = "call_" + randomHex(12)
				}
				tc := map[string]any{
					"id":   id,
					"type": "function",
					"function": map[string]any{
						"name":      pickString(call, "name"),
						"arguments": argsJSON,
					},
				}
				if sig := pickString(pm, "thoughtSignature"); sig != "" {
					tc["extra_content"] = chatSignatureExtra(sig)
					if trace != nil {
						trace.RecordClientOutSig("function_call", "tool_calls.extra_content.google.thought_signature", sig, id, pickString(call, "name"))
					}
				}
				toolCalls = append(toolCalls, tc)
				continue
			}
			if md := inlineDataMarkdown(pm); md != "" {
				flushContent()
				if n := len(contentParts); n > 0 && !strings.HasSuffix(contentParts[n-1], "\n") {
					contentParts = append(contentParts, "\n")
				}
				contentParts = append(contentParts, md)
				continue
			}
			if s := pickString(pm, "text"); s != "" {
				if text := stops.Feed(s, false); text != "" {
					contentParts = append(contentParts, text)
				}
			}
		}
	}
	flushContent()
	content := strings.Join(contentParts, "")
	finish := openAIFinishReason(rawFinish, len(toolCalls) > 0)
	if stops.Matched() && upstreamStoppedNormally(rawFinish) {
		finish = "stop"
	}
	if um := pickMap(gemini, "usageMetadata"); um != nil {
		usage = openAIUsage(um)
	}
	message := map[string]any{"role": "assistant", "content": content}
	if len(reasoningParts) > 0 {
		message["reasoning_content"] = strings.Join(reasoningParts, "")
	}
	reasoning.writeSignature(message)
	if len(toolCalls) > 0 {
		message["tool_calls"] = toolCalls
	}
	return map[string]any{
		"id": "chatcmpl-" + randomHex(14), "object": "chat.completion",
		"created": time.Now().Unix(), "model": requestedModel,
		"choices": []any{map[string]any{
			"index": 0, "message": message, "finish_reason": finish, "logprobs": nil,
		}},
		"usage": usage, "system_fingerprint": "aistudio-api",
	}
}

func openAIFinishReason(raw string, hasTools bool) string {
	switch raw {
	case "", "STOP":
		if hasTools {
			return "tool_calls"
		}
		return "stop"
	case "MAX_TOKENS", "OTHER", "FINISH_REASON_UNSPECIFIED":
		return "length"
	case "SAFETY", "RECITATION", "BLOCKLIST", "PROHIBITED_CONTENT", "SPII",
		"IMAGE_SAFETY", "IMAGE_PROHIBITED_CONTENT", "IMAGE_OTHER", "IMAGE_RECITATION",
		"LANGUAGE", "MALFORMED_FUNCTION_CALL", "UNEXPECTED_TOOL_CALL", "TOO_MANY_TOOL_CALLS",
		"NO_IMAGE", "MISSING_THOUGHT_SIGNATURE":
		return "content_filter"
	default:
		return "length"
	}
}

func confirmedStreamFrames(ctx context.Context, frames <-chan map[string]any) iter.Seq[map[string]any] {
	return func(yield func(map[string]any) bool) {
		// A complete JSON object can still be an unfinished tool call in a
		// truncated generation. Preserve order while waiting for an explicit STOP.
		mem := requestmemory.FromContext(ctx)
		trace := traceFromContext(ctx)
		var pending []map[string]any
		publishPending := func(confirmed bool) bool {
			for _, frame := range pending {
				if !confirmed {
					frame = withoutUnconfirmedCalls(frame, trace)
				}
				if !yield(frame) {
					return false
				}
			}
			pending = nil
			return true
		}
		for {
			select {
			case <-ctx.Done():
				return
			case frame, ok := <-frames:
				if !ok {
					if len(pending) > 0 && ctx.Err() == nil && publishPending(false) {
						yield(StreamFailureFrame(domain.TransportErrorf("upstream stream closed before confirming its tool calls")))
					}
					return
				}
				if frame["error"] != nil {
					if frame[streamInterrupted] == true || publishPending(false) {
						yield(frame)
					}
					return
				}
				finish := ""
				for _, c := range pickList(frame, "candidates") {
					if reason := pickString(asMap(c), "finishReason"); reason != "" {
						finish = reason
						break
					}
				}
				if finish != "" {
					confirmed := finish == "STOP"
					if !publishPending(confirmed) {
						return
					}
					if !confirmed {
						frame = withoutUnconfirmedCalls(frame, trace)
					}
				} else if len(pending) > 0 || responseHasFunctionCall(frame) {
					if err := mem.AddBufferedOutput(wire.WireSizeEstimate(frame)); err != nil {
						budgetErr := domain.MemoryLimitError()
						requestctx.GetTracker(ctx).SetFailure(budgetErr.Status, budgetErr.Message)
						yield(StreamFailureFrame(budgetErr))
						return
					}
					pending = append(pending, frame)
					continue
				}
				if !yield(frame) {
					return
				}
			}
		}
	}
}

func emitStreamEvent(ctx context.Context, out chan<- StreamEvent, ev StreamEvent) bool {
	select {
	case out <- ev:
		return true
	case <-ctx.Done():
		return false
	}
}

// OpenAIStream converts Gemini stream frames to chat.completion.chunk events.
func OpenAIStream(frames <-chan map[string]any, requestedModel string, includeUsage bool, stopSequences ...string) <-chan StreamEvent {
	return OpenAIStreamWithContext(context.Background(), frames, requestedModel, includeUsage, stopSequences...)
}

// OpenAIStreamWithContext converts Gemini stream frames to chat.completion.chunk
// events, stopping cleanly when ctx is cancelled.
func OpenAIStreamWithContext(ctx context.Context, frames <-chan map[string]any, requestedModel string, includeUsage bool, stopSequences ...string) <-chan StreamEvent {
	out := make(chan StreamEvent, 1)
	go func() {
		defer close(out)
		trace := traceFromContext(ctx)
		if trace != nil {
			defer trace.EmitInboundLog()
		}
		reasoning := chatReasoning{trace: trace}
		id := "chatcmpl-" + randomHex(14)
		created := time.Now().Unix()
		chunk := func(delta map[string]any, finish any) map[string]any {
			m := map[string]any{
				"id": id, "object": "chat.completion.chunk", "created": created,
				"model": requestedModel,
				"choices": []any{map[string]any{
					"index": 0, "delta": delta, "finish_reason": finish,
				}},
			}
			if includeUsage {
				m["usage"] = nil
			}
			return m
		}
		if !emitStreamEvent(ctx, out, StreamEvent{Data: chunk(map[string]any{"role": "assistant", "content": ""}, nil)}) {
			return
		}
		var usage map[string]any
		rawFinish := "STOP"
		toolIndex := 0
		stopBuf := NewStopSequenceBuffer(stopSequences)
		emitContent := func(text string) bool {
			return text == "" || emitStreamEvent(ctx, out, StreamEvent{Data: chunk(map[string]any{"content": text}, nil)})
		}
		for frame := range confirmedStreamFrames(ctx, frames) {
			if errMap := pickMap(frame, "error"); errMap != nil {
				if frame[streamInterrupted] != true && !emitContent(stopBuf.Flush()) {
					return
				}
				emitStreamEvent(ctx, out, StreamEvent{Data: map[string]any{"error": errMap}})
				return
			}
			if um := pickMap(frame, "usageMetadata"); um != nil {
				usage = openAIUsage(um)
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
						if s := reasoning.thought(pm); s != "" {
							if !emitContent(stopBuf.Flush()) || !emitStreamEvent(ctx, out, StreamEvent{Data: chunk(map[string]any{"reasoning_content": s}, nil)}) {
								return
							}
						}
						continue
					}
					reasoning.observeBody(pm)
					if call := pickMap(pm, "functionCall"); call != nil {
						if !emitContent(stopBuf.Flush()) {
							return
						}
						argsJSON := marshalToolArgs(call["args"])
						callID := pickString(call, "id")
						if callID == "" {
							callID = "call_" + randomHex(12)
						}
						tc := map[string]any{
							"index": toolIndex, "id": callID, "type": "function",
							"function": map[string]any{"name": pickString(call, "name"), "arguments": argsJSON},
						}
						sig := pickString(pm, "thoughtSignature")
						if sig != "" {
							tc["extra_content"] = chatSignatureExtra(sig)
						}
						if !emitStreamEvent(ctx, out, StreamEvent{Data: chunk(map[string]any{"tool_calls": []any{tc}}, nil)}) {
							return
						}
						if trace != nil {
							trace.RecordClientOutSig("function_call", "tool_calls.extra_content.google.thought_signature", sig, callID, pickString(call, "name"))
						}
						toolIndex++
						continue
					}
					if md := inlineDataMarkdown(pm); md != "" {
						if !emitContent(stopBuf.Flush()) || !emitContent(md) {
							return
						}
					} else if text := pickString(pm, "text"); text != "" && !emitContent(stopBuf.Feed(text, false)) {
						return
					}
				}
			}
		}
		if ctx.Err() != nil {
			return
		}
		if !emitContent(stopBuf.Flush()) {
			return
		}
		finish := openAIFinishReason(rawFinish, toolIndex > 0)
		if stopBuf.Matched() && upstreamStoppedNormally(rawFinish) {
			finish = "stop"
		}
		finalDelta := map[string]any{}
		reasoning.writeSignature(finalDelta)
		if !emitStreamEvent(ctx, out, StreamEvent{Data: chunk(finalDelta, finish)}) {
			return
		}
		if includeUsage {
			finalUsage := usage
			if finalUsage == nil {
				finalUsage = map[string]any{"prompt_tokens": 0, "completion_tokens": 0, "total_tokens": 0}
			}
			emitStreamEvent(ctx, out, StreamEvent{Data: map[string]any{
				"id": id, "object": "chat.completion.chunk", "created": created,
				"model": requestedModel, "choices": []any{}, "usage": finalUsage,
			}})
		}
	}()
	return out
}

func openAIUsage(um map[string]any) map[string]any {
	prompt, _ := asInt(um["promptTokenCount"])
	candidatesTokens, _ := asInt(um["candidatesTokenCount"])
	thoughts, _ := asInt(um["thoughtsTokenCount"])
	total, _ := asInt(um["totalTokenCount"])
	cached, _ := asInt(um["cachedContentTokenCount"])
	// Gemini counts visible candidate tokens and thoughts separately;
	// OpenAI completion_tokens includes both.
	completion := candidatesTokens + thoughts
	if total == 0 && (prompt > 0 || completion > 0) {
		total = prompt + completion
	}
	return map[string]any{
		"prompt_tokens": prompt, "completion_tokens": completion,
		"total_tokens":              total,
		"completion_tokens_details": map[string]any{"reasoning_tokens": thoughts},
		"prompt_tokens_details":     map[string]any{"cached_tokens": cached},
	}
}
