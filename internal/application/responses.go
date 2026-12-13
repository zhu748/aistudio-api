package application

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"strings"
	"time"
	"unicode/utf8"

	"aistudioapi/internal/domain"
	"aistudioapi/internal/requestctx"
	"aistudioapi/internal/requestmemory"
)

// ResponsesGeminiRequest converts an OpenAI Responses request to Gemini.
func (s *Service) ResponsesGeminiRequest(ctx context.Context, body []byte) (*GeminiRequest, string, error) {
	raw, err := decodeObject(body)
	if err != nil {
		return nil, "", err
	}
	return s.ResponsesRequestFromObject(ctx, raw)
}

func validateResponsesInput(input any) error {
	switch data := input.(type) {
	case string:
		return nil
	case []any:
		if len(data) == 0 {
			return domain.RequestError(400, "input cannot be empty")
		}
		for i, item := range data {
			m := asMap(item)
			kind := pickString(m, "type")
			_, hasType := m["type"]
			if kind == "item_reference" || (m["type"] == nil && ((!hasType && len(m) == 1) || (hasType && len(m) == 2))) {
				if nonblank(m["id"]) {
					return rejectCompat(fmt.Sprintf("input[%d].id (item_reference)", i), "state cannot be resolved; provide the referenced item inline")
				}
			}
			switch kind {
			case "compaction":
				if nonblank(m["encrypted_content"]) {
					return rejectCompat(fmt.Sprintf("input[%d].encrypted_content (compaction)", i), "opaque compaction is not supported; send full history")
				}
			case "custom_tool_call", "custom_tool_call_output":
				return rejectCompat(fmt.Sprintf("input[%d].type (%s)", i, kind), "custom tool history is not supported; provide ordinary function history or text")
			case "reasoning":
				if summary := pickList(m, "summary"); m["status"] == "completed" && summary != nil && len(summary) == 0 {
					for j, b := range pickList(m, "content") {
						p := asMap(b)
						if p["type"] == "reasoning_text" && nonblank(p["text"]) {
							return rejectCompat(fmt.Sprintf("input[%d].content[%d].text (reasoning_text)", i, j), "opaque reasoning history cannot be replayed as a summary")
						}
					}
				}
			case "file_search_call":
				if m["status"] == "completed" {
					for j, x := range pickList(m, "results") {
						if nonblank(asMap(x)["text"]) {
							return rejectCompat(fmt.Sprintf("input[%d].results[%d].text (file_search_call)", i, j), "provide retrieved passages as input_text")
						}
					}
				}
			}
			if (kind != "" && kind != "message") || strings.ToLower(strings.TrimSpace(pickString(m, "role"))) != "user" {
				continue
			}
			for j, block := range pickList(m, "content") {
				bm := asMap(block)
				var inline string
				switch pickString(bm, "type") {
				case "input_image":
					inline = pickString(bm, "image_url")
				case "input_file":
					inline = pickString(bm, "file_data")
				default:
					continue
				}
				if inline == "" && pickString(bm, "file_id", "file_url") != "" {
					return domain.RequestError(400, fmt.Sprintf("input[%d].content[%d] contains an unsupported file reference; provide image_url or inline file_data", i, j))
				}
			}
		}
		return nil
	default:
		return domain.RequestError(400, "input must be a string or an array of items")
	}
}

func (s *Service) ResponsesRequestFromObject(ctx context.Context, raw map[string]any) (*GeminiRequest, string, error) {
	if pickString(raw, "previous_response_id") != "" {
		return nil, "", domain.RequestError(400, "previous_response_id is not supported: this stateless proxy cannot load prior response state; send conversation history inline in input")
	}
	if nonblank(raw["conversation"]) || nonblank(pickMap(raw, "conversation")["id"]) {
		return nil, "", domain.RequestError(400, "conversation is not supported: send conversation history inline in input")
	}
	if nonblank(pickMap(raw, "prompt")["id"]) {
		return nil, "", domain.RequestError(400, "hosted prompt references are not supported; provide instructions and input inline")
	}
	if raw["input"] == nil {
		return nil, "", domain.RequestError(400, "input is required")
	}
	if err := validateResponsesInput(raw["input"]); err != nil {
		return nil, "", err
	}
	if bg, ok := raw["background"].(bool); ok && bg {
		return nil, "", domain.RequestError(400, "background mode is not supported on this proxy")
	}
	if store, ok := raw["store"].(bool); ok && store {
		return nil, "", domain.RequestError(400, "store=true is not supported; set store=false and pass prior input and output inline")
	}
	requestedModel := pickString(raw, "model")
	if requestedModel == "" {
		return nil, "", domain.RequestError(400, "model is required")
	}
	if err := validateToolSelection(raw, false); err != nil {
		return nil, "", err
	}
	resolvedModel := s.ResolveCompatModel("openai", requestedModel)
	req := &GeminiRequest{Model: resolvedModel, Raw: raw}
	proxy := s.activeProxy()
	var systemParts []map[string]any
	hasExplicitSig := false
	if instructions := pickString(raw, "instructions"); instructions != "" {
		systemParts = append(systemParts, map[string]any{"text": instructions})
	}
	var items []any
	switch v := raw["input"].(type) {
	case string:
		items = []any{map[string]any{"type": "message", "role": "user", "content": []any{map[string]any{"type": "input_text", "text": v}}}}
	case []any:
		items = v
	}
	callNames := map[string]string{}
	draftCalls := map[string]bool{}
	replayableCalls := map[string]bool{}
	for _, item := range items {
		m := asMap(item)
		if pickString(m, "type") != "function_call" {
			continue
		}
		id := pickString(m, "call_id", "id")
		if id == "" {
			continue
		}
		if unfinishedResponseToolItem(m) {
			draftCalls[id] = true
			continue
		}
		replayableCalls[id] = true
		if name := pickString(m, "name"); name != "" {
			indexCompatCall(callNames, id, name)
		}
	}
	for _, item := range items {
		m := asMap(item)
		if m == nil {
			continue
		}
		switch pickString(m, "type") {
		case "function_call":
			if unfinishedResponseToolItem(m) {
				continue
			}
			args := map[string]any{}
			argsRewritten := false
			if rawArgs, ok := m["arguments"].(string); ok {
				if strings.TrimSpace(rawArgs) != "" {
					if parsed, err := decodeObject([]byte(rawArgs)); err == nil {
						args = parsed
					} else {
						argsRewritten = true
						args = map[string]any{"raw_arguments": rawArgs}
					}
				}
			} else if pm, ok := m["arguments"].(map[string]any); ok {
				args = pm
			} else if m["arguments"] != nil {
				argsRewritten = true
			}
			call := map[string]any{"name": pickString(m, "name"), "args": args}
			if id := pickString(m, "call_id", "id"); id != "" {
				call["id"] = id
			}
			part := map[string]any{"functionCall": call}
			if argsRewritten {
				part["_compat_args_rewritten"] = true
			}
			if sig := claudeBlockSignature(m); sig != "" {
				part["thoughtSignature"] = sig
				hasExplicitSig = true
			}
			if n := len(req.Contents); n > 0 && req.Contents[n-1].Role == "model" {
				req.Contents[n-1].Parts = append(req.Contents[n-1].Parts, part)
			} else {
				req.Contents = append(req.Contents, GeminiContent{Role: "model", Parts: []map[string]any{part}})
			}
		case "function_call_output":
			callID := pickString(m, "call_id")
			if unfinishedResponseToolItem(m) || (draftCalls[callID] && !replayableCalls[callID]) {
				continue
			}
			text, media, err := responsesToolOutput(m["output"])
			if err != nil {
				return nil, "", err
			}
			name, nameRewritten := compatResultName(callNames, callID, pickString(m, "name"))
			response := map[string]any{"result": text}
			trimmed := strings.TrimSpace(text)
			if strings.HasPrefix(trimmed, "{") {
				if parsed, err := decodeObject([]byte(trimmed)); err == nil {
					response = parsed
				}
			}
			resp := map[string]any{"name": name, "response": response}
			if callID != "" {
				resp["id"] = callID
			}
			part := map[string]any{"functionResponse": resp}
			if ambiguousCompatID(callNames, callID) {
				part = map[string]any{"text": compatTranscript("tool_result", name, callID, response)}
			} else if nameRewritten {
				part["_compat_name_rewritten"] = true
			}
			if n := len(req.Contents); n > 0 && req.Contents[n-1].Role == "user" && isFunctionResponseTurn(req.Contents[n-1]) {
				req.Contents[n-1].Parts = append(req.Contents[n-1].Parts, part)
				req.Contents[n-1].Parts = append(req.Contents[n-1].Parts, media...)
			} else {
				req.Contents = append(req.Contents, GeminiContent{Role: "user", Parts: append([]map[string]any{part}, media...)})
			}
		case "reasoning":
			var texts []string
			for _, sItem := range pickList(m, "summary") {
				sm := asMap(sItem)
				if sm == nil {
					continue
				}
				if s, ok := sm["text"].(string); ok {
					texts = append(texts, s)
				}
			}
			summary := pickList(m, "summary")
			body := strings.Join(texts, "")
			sig := claudeBlockSignature(m)
			if sig == "" {
				sig = decodeSignatureEnvelope(pickString(m, "encrypted_content"))
			}
			if body == "" && !(len(summary) == 1 && asMap(summary[0])["type"] == "summary_text" && asMap(summary[0])["text"] == "" && realThoughtSignature(sig) != "") {
				continue
			}
			part := map[string]any{"text": body, "thought": true}
			if sig != "" {
				part["thoughtSignature"] = sig
				hasExplicitSig = true
			}
			if n := len(req.Contents); n > 0 && req.Contents[n-1].Role == "model" {
				req.Contents[n-1].Parts = append(req.Contents[n-1].Parts, part)
			} else {
				req.Contents = append(req.Contents, GeminiContent{Role: "model", Parts: []map[string]any{part}})
			}
		case "message", "":
			role := strings.ToLower(strings.TrimSpace(pickString(m, "role")))
			var blocks []any
			if s, ok := m["content"].(string); ok {
				blocks = []any{map[string]any{"type": "input_text", "text": s}}
			} else {
				blocks = pickList(m, "content")
			}
			if role == "system" || role == "developer" {
				for _, block := range blocks {
					bm := asMap(block)
					if bm == nil {
						continue
					}
					if s, ok := bm["text"].(string); ok && s != "" {
						systemParts = append(systemParts, map[string]any{"text": s})
					}
				}
				continue
			}
			content := GeminiContent{Role: "user"}
			if role == "assistant" {
				content.Role = "model"
			}
			for _, block := range blocks {
				bm := asMap(block)
				if bm == nil {
					continue
				}
				switch pickString(bm, "type") {
				case "input_text", "text", "output_text":
					if s, ok := bm["text"].(string); ok {
						content.Parts = append(content.Parts, map[string]any{"text": s})
					}
				case "refusal":
					if s, ok := bm["refusal"].(string); ok {
						content.Parts = append(content.Parts, map[string]any{"text": s})
					}
				case "input_image":
					imgURL := pickString(bm, "image_url")
					if imgURL == "" {
						return nil, "", domain.RequestError(400, "input_image requires image_url")
					}
					mimeType, data, err := mediaToInline(ctx, imgURL, proxy)
					if err != nil {
						return nil, "", mediaRequestError(err)
					}
					content.Parts = append(content.Parts, map[string]any{"inlineData": map[string]any{"mimeType": mimeType, "data": data}})
				case "input_audio":
					audio := pickMap(bm, "input_audio")
					if audio == nil {
						audio = bm
					}
					part, err := audioInputPart(audio)
					if err != nil {
						return nil, "", err
					}
					content.Parts = append(content.Parts, part)
				case "input_file":
					data, _ := bm["file_data"].(string)
					part, err := fileInputPart(data, pickString(bm, "filename"))
					if err != nil {
						return nil, "", mediaRequestError(err)
					}
					content.Parts = append(content.Parts, part)
				}
			}
			if len(content.Parts) > 0 {
				if content.Role == "model" {
					if n := len(req.Contents); n > 0 && req.Contents[n-1].Role == "model" {
						req.Contents[n-1].Parts = append(req.Contents[n-1].Parts, content.Parts...)
						continue
					}
				}
				req.Contents = append(req.Contents, content)
			}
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
	gc := map[string]any{}
	if n, ok := compatInteger(raw["max_output_tokens"]); ok {
		gc["maxOutputTokens"] = n
	}
	if v, ok := asFloat(raw["temperature"]); ok {
		gc["temperature"] = v
	}
	if v, ok := asFloat(raw["top_p"]); ok {
		gc["topP"] = v
	}
	if text := pickMap(raw, "text"); text != nil {
		if format := pickMap(text, "format"); format != nil {
			switch pickString(format, "type") {
			case "json_object":
				gc["responseMimeType"] = "application/json"
			case "json_schema":
				gc["responseMimeType"] = "application/json"
				if schema := pickMap(format, "schema"); len(schema) > 0 {
					gc["responseSchema"] = schema
					if desc, ok := format["description"].(string); ok && len(desc) <= 4096 && nonblank(desc) {
						gc["_response_schema_note"] = desc
					}
				}
			}
		}
	}
	req.GenerationConfig = gc
	if reasoning := pickMap(raw, "reasoning"); reasoning != nil {
		if effort := normalizeReasoningEffortWord(pick(reasoning, "effort")); effort != "" {
			req.ReasoningEffort = effort
		}
	}
	return req, requestedModel, nil
}

// ResponsesOptions carries per-request receipts, tool catalog, and include
// gating flags from an HTTP /v1/responses call without altering the Gemini wire model.
type ResponsesOptions struct {
	requestedModel            string
	IncludeEncryptedReasoning bool
	DisableParallelToolCalls  bool
	Tools                     []any
	ToolChoice                any
	Metadata                  map[string]any
	HasMetadata               bool
	Instructions              string
	HasInstructions           bool
	MaxOutputTokens           int
	HasMaxOutputTokens        bool
}

type responsesOptionsContextKey struct{}

// WithResponsesOptions attaches route-local Responses response metadata to ctx.
func WithResponsesOptions(ctx context.Context, opts *ResponsesOptions) context.Context {
	if opts == nil {
		return ctx
	}
	return context.WithValue(ctx, responsesOptionsContextKey{}, opts)
}

func responsesOptionsFromContext(ctx context.Context) *ResponsesOptions {
	if ctx == nil {
		return nil
	}
	opts, _ := ctx.Value(responsesOptionsContextKey{}).(*ResponsesOptions)
	return opts
}

// BuildResponsesOptions constructs response receipts, public tool catalog metadata,
// and include flags for Responses outputs.
func BuildResponsesOptions(raw map[string]any, req *GeminiRequest) *ResponsesOptions {
	opts := &ResponsesOptions{
		requestedModel:           pickString(raw, "model"),
		Tools:                    []any{},
		ToolChoice:               "auto",
		DisableParallelToolCalls: raw["parallel_tool_calls"] == false,
	}
	for _, entry := range pickList(raw, "include") {
		if s, ok := entry.(string); ok && s == "reasoning.encrypted_content" {
			opts.IncludeEncryptedReasoning = true
			break
		}
	}
	if instr, ok := raw["instructions"].(string); ok && len(instr) > 0 && len(instr) <= 16384 {
		opts.Instructions = instr
		opts.HasInstructions = true
	}
	if n, ok := compatInteger(raw["max_output_tokens"]); ok && n > 0 {
		opts.MaxOutputTokens = n
		opts.HasMaxOutputTokens = true
	}
	if meta := copyResponsesMetadata(raw["metadata"]); meta != nil {
		opts.Metadata = meta
		opts.HasMetadata = true
	}
	if req != nil {
		opts.Tools, opts.ToolChoice = responsesPublicTools(req.Tools, req.ToolConfig)
	}
	return opts
}

func copyResponsesMetadata(raw any) map[string]any {
	m, ok := raw.(map[string]any)
	if !ok || len(m) == 0 || len(m) > 16 {
		return nil
	}
	out := make(map[string]any, len(m))
	for k, v := range m {
		s, ok := v.(string)
		if !ok || utf8.RuneCountInString(k) > 64 || utf8.RuneCountInString(s) > 512 {
			return nil
		}
		out[k] = s
	}
	return out
}

func responsesPublicTools(tools []map[string]any, toolConfig map[string]any) ([]any, any) {
	declared := make(map[string]bool)
	publicTools := make([]any, 0)
	for _, tool := range tools {
		for _, item := range pickList(tool, "functionDeclarations", "function_declarations") {
			decl := asMap(item)
			if decl == nil {
				continue
			}
			name := pickString(decl, "name")
			if name == "" {
				continue
			}
			declared[name] = true
			var strictVal any
			if _, hasStrict := decl["strict"]; hasStrict {
				strictVal = false
			}
			publicTools = append(publicTools, map[string]any{
				"type":        "function",
				"name":        name,
				"description": decl["description"],
				"parameters":  decl["parameters"],
				"strict":      strictVal,
			})
		}
	}
	choice := any("auto")
	if fc := pickMap(toolConfig, "functionCallingConfig"); fc != nil {
		mode := strings.ToUpper(pickString(fc, "mode"))
		allowed := pickList(fc, "allowedFunctionNames")
		switch {
		case mode == "NONE":
			choice = "none"
		case mode == "ANY" && len(allowed) == 0:
			choice = "required"
		case len(allowed) > 0:
			seen := map[string]bool{}
			selected := []any{}
			for _, entry := range allowed {
				name, _ := entry.(string)
				if name == "" || seen[name] || !declared[name] {
					continue
				}
				seen[name] = true
				selected = append(selected, map[string]any{"type": "function", "name": name})
			}
			switch {
			case len(selected) == 0:
				if tools != nil {
					choice = "none"
				}
			case mode == "ANY" && len(selected) == 1:
				choice = selected[0]
			default:
				restriction := "auto"
				if mode == "ANY" {
					restriction = "required"
				}
				choice = map[string]any{
					"type": "allowed_tools", "mode": restriction, "tools": selected,
				}
			}
		}
	}
	return publicTools, choice
}

func (opts *ResponsesOptions) singleToolCall() bool {
	return opts != nil && opts.DisableParallelToolCalls
}

// Count only calls the Responses adapter would actually expose. Inputs here
// are assembled parts, not argument fragments or previous turns. Two
// is sufficient to establish a conflict.
func responsesCallCount(frame map[string]any) int {
	candidates := pickList(frame, "candidates")
	if len(candidates) == 0 {
		return 0
	}
	n := 0
	for _, entry := range pickList(pickMap(asMap(candidates[0]), "content"), "parts") {
		part := asMap(entry)
		if part["thought"] != true && pickMap(part, "functionCall") != nil {
			n++
			if n > 1 {
				break
			}
		}
	}
	return n
}

func parallelResponseError(ctx context.Context) *domain.Error {
	err := domain.TransportErrorf("Model returned multiple function calls with parallel_tool_calls=false; cannot deliver this batch")
	requestctx.GetTracker(ctx).SetFailure(err.Status, err.Message)
	return err
}

func responsesBase(requestedModel string, opts *ResponsesOptions) map[string]any {
	resp := map[string]any{
		"id": "resp_" + randomHex(24), "object": "response", "created_at": time.Now().Unix(),
		"status": "in_progress", "model": requestedModel, "output": []any{},
		"parallel_tool_calls": !opts.singleToolCall(),
	}
	if opts == nil {
		resp["tools"] = []any{}
		resp["tool_choice"] = "auto"
		return resp
	}
	tools := opts.Tools
	if tools == nil {
		tools = []any{}
	}
	choice := opts.ToolChoice
	if choice == nil {
		choice = "auto"
	}
	resp["tools"] = tools
	resp["tool_choice"] = choice
	if opts.HasMetadata {
		resp["metadata"] = opts.Metadata
	}
	if opts.HasInstructions {
		resp["instructions"] = opts.Instructions
	}
	if opts.HasMaxOutputTokens {
		resp["max_output_tokens"] = opts.MaxOutputTokens
	}
	return resp
}

func unfinishedResponseToolItem(item map[string]any) bool {
	switch pickString(item, "status") {
	case "in_progress", "incomplete":
		return true
	}
	return false
}

// responsesToolOutput restores inline media beside its tool result in the same user turn.
func responsesToolOutput(output any) (string, []map[string]any, error) {
	switch value := output.(type) {
	case string:
		return value, nil, nil
	case []any:
		var texts []string
		var media []map[string]any
		for _, item := range value {
			part := asMap(item)
			switch pickString(part, "type") {
			case "input_image", "input_file":
				image := pickString(part, "type") == "input_image"
				field, omitted := "file_data", "[file omitted]"
				if image {
					field, omitted = "image_url", "[image omitted]"
				}
				encoded := strings.TrimSpace(pickString(part, field))
				// Images must be inline data URLs. Files provide their bytes
				// in file_data (as base64 or a data URL); references use
				// separate fields and are never fetched from tool history.
				if encoded == "" || (image && !hasDataScheme(encoded)) {
					texts = append(texts, omitted)
					continue
				}
				inline, err := fileInputPart(encoded, pickString(part, "filename"))
				if err != nil {
					return "", nil, mediaRequestError(err)
				}
				if image && !strings.HasPrefix(strings.ToLower(pickString(pickMap(inline, "inlineData"), "mimeType")), "image/") {
					return "", nil, domain.RequestError(400, "tool result image must have an image media type")
				}
				media = append(media, inline)
			default:
				if text, ok := part["text"].(string); ok {
					texts = append(texts, text)
				}
			}
		}
		return strings.Join(texts, "\n"), media, nil
	case map[string]any:
		encoded, err := json.Marshal(value)
		if err != nil {
			return "", nil, domain.RequestError(400, "malformed tool result")
		}
		return string(encoded), nil, nil
	}
	return "", nil, nil
}

func responsesIncompleteReason(finishReason string) string {
	switch finishReason {
	case "STOP":
		return ""
	case "SAFETY", "RECITATION", "BLOCKLIST", "PROHIBITED_CONTENT", "SPII",
		"IMAGE_SAFETY", "IMAGE_PROHIBITED_CONTENT", "IMAGE_OTHER", "IMAGE_RECITATION",
		"LANGUAGE", "MALFORMED_FUNCTION_CALL", "UNEXPECTED_TOOL_CALL", "TOO_MANY_TOOL_CALLS",
		"NO_IMAGE", "MISSING_THOUGHT_SIGNATURE":
		return "content_filter"
	default:
		return "max_output_tokens"
	}
}

// ResponseError.code is a closed enum, distinct from an HTTP error's
// numeric code and type. Keep that type alongside the protocol code.
func setResponsesFailure(resp map[string]any, status int, message string) {
	code := "server_error"
	switch status {
	case 400:
		code = "invalid_prompt"
	case 429:
		code = "rate_limit_exceeded"
	}
	resp["status"] = "failed"
	resp["error"] = map[string]any{"code": code, "message": message, "type": domain.OpenAIErrorType(status)}
}

// ResponsesUnaryFailure is only for an error after a JSON heartbeat committed
// HTTP 200. A client will now decode a Response, including its request receipts.
func ResponsesUnaryFailure(ctx context.Context, status int, message string) map[string]any {
	opts := responsesOptionsFromContext(ctx)
	var model string
	if opts != nil {
		model = opts.requestedModel
	}
	resp := responsesBase(model, opts)
	setResponsesFailure(resp, status, message)
	return resp
}

func responsesUsageFromGemini(um map[string]any) map[string]any {
	prompt, _ := asInt(um["promptTokenCount"])
	candidatesTokens, _ := asInt(um["candidatesTokenCount"])
	reasoning, _ := asInt(um["thoughtsTokenCount"])
	cached, _ := asInt(um["cachedContentTokenCount"])
	outputTokens := candidatesTokens + reasoning
	total, _ := asInt(um["totalTokenCount"])
	if total == 0 {
		total = prompt + outputTokens
	}
	return map[string]any{
		"input_tokens": prompt, "output_tokens": outputTokens, "total_tokens": total,
		"input_tokens_details":  map[string]any{"cached_tokens": cached, "cache_write_tokens": 0},
		"output_tokens_details": map[string]any{"reasoning_tokens": reasoning},
	}
}

// Use the same public part shape in buffered responses, SSE events, and the
// final streamed snapshot. Token scores and annotations are unavailable.
func responsesTextPart(text string) map[string]any {
	return map[string]any{
		"type": "output_text", "text": text, "annotations": []any{}, "logprobs": []any{},
	}
}

// ResponsesResponse builds an OpenAI Responses API object.
func ResponsesResponse(gemini map[string]any, requestedModel string) map[string]any {
	return ResponsesResponseWithContext(context.Background(), gemini, requestedModel)
}

func ResponsesResponseWithContext(ctx context.Context, gemini map[string]any, requestedModel string) map[string]any {
	trace := traceFromContext(ctx)
	if trace != nil {
		defer trace.EmitInboundLog()
	}
	opts := responsesOptionsFromContext(ctx)
	includeEncrypted := opts == nil || opts.IncludeEncryptedReasoning
	resp := responsesBase(requestedModel, opts)
	resp["usage"] = responsesUsageFromGemini(pickMap(gemini, "usageMetadata"))
	candidates, _ := gemini["candidates"].([]any)
	output := []any{}
	status := "incomplete"
	incompleteReason := "max_output_tokens"
	if len(candidates) > 0 {
		cm := asMap(candidates[0])
		rawFinish := pickString(cm, "finishReason")
		incompleteReason = responsesIncompleteReason(rawFinish)
		if incompleteReason == "" {
			if opts.singleToolCall() && responsesCallCount(gemini) > 1 {
				err := parallelResponseError(ctx)
				setResponsesFailure(resp, err.Status, err.Message)
				return resp
			}
			status = "completed"
		}
		var reasoningTexts, messageTexts []string
		var reasoningSig string
		flushReasoning := func(itemStatus string) {
			if len(reasoningTexts) == 0 {
				return
			}
			output = append(output, responsesReasoningItem(strings.Join(reasoningTexts, ""), reasoningSig, includeEncrypted, itemStatus))
			if reasoningSig != "" && trace != nil {
				field := "extra_content"
				if includeEncrypted {
					field = "extra_content+encrypted_content"
				}
				trace.RecordClientOutSig("thought", field, reasoningSig, "", "")
			}
			reasoningTexts = reasoningTexts[:0]
			reasoningSig = ""
		}
		flushMessage := func(itemStatus string) {
			if len(messageTexts) > 0 {
				output = append(output, map[string]any{
					"type": "message", "id": "msg_" + randomHex(12), "status": itemStatus, "role": "assistant",
					"content": []any{responsesTextPart(strings.Join(messageTexts, ""))},
				})
				messageTexts = messageTexts[:0]
			}
		}
		contentMap := pickMap(cm, "content")
		for _, p := range pickList(contentMap, "parts") {
			pm := asMap(p)
			if pm == nil {
				continue
			}
			if thought, _ := pm["thought"].(bool); thought {
				text, sig := pickString(pm, "text"), ownedThoughtSignature(pm)
				if sig == "" {
					recordCompatSignatureDrop(trace, pm, "unrepresentable_thought_signature")
				}
				if text != "" || sig != "" {
					flushMessage("completed")
					if sig != "" || reasoningSig != "" {
						flushReasoning("completed")
					}
					reasoningTexts = append(reasoningTexts, text)
					reasoningSig = sig
				}
				continue
			}
			call := pickMap(pm, "functionCall")
			if call == nil {
				recordCompatSignatureDrop(trace, pm, "unsupported_responses_signature_carrier")
			}
			if s, ok := pm["text"].(string); ok && s != "" {
				flushReasoning("completed")
				messageTexts = append(messageTexts, s)
			}
			if md := inlineDataMarkdown(pm); md != "" {
				flushReasoning("completed")
				messageTexts = append(messageTexts, md)
			}
			if code := codeText(pm); code != "" {
				flushReasoning("completed")
				messageTexts = append(messageTexts, code)
			}
			if call != nil {
				if !upstreamStoppedNormally(rawFinish) {
					recordCompatSignatureDrop(trace, pm, "unconfirmed_tool_call")
					continue
				}
				flushReasoning("completed")
				flushMessage("completed")
				argsJSON := marshalToolArgs(call["args"])
				callID := pickString(call, "id")
				if callID == "" {
					callID = "call_" + randomHex(12)
				}
				fcItem := map[string]any{
					"type": "function_call", "status": "completed", "id": "fc_" + randomHex(12),
					"call_id": callID, "name": pickString(call, "name"), "arguments": argsJSON,
				}
				if sig := pickString(pm, "thoughtSignature"); sig != "" {
					fcItem["extra_content"] = chatSignatureExtra(sig)
					if trace != nil {
						trace.RecordClientOutSig("function_call", "extra_content", sig, callID, pickString(call, "name"))
					}
				}
				output = append(output, fcItem)
			}
		}
		flushReasoning(status)
		flushMessage(status)
	}
	resp["status"] = status
	resp["output"] = output
	if status == "incomplete" && incompleteReason != "" {
		resp["incomplete_details"] = map[string]any{"reason": incompleteReason}
	}
	return resp
}

func responsesReasoningItem(text, sig string, includeEncrypted bool, status string) map[string]any {
	if status == "" {
		status = "completed"
	}
	summary := []any{}
	if text != "" || sig != "" {
		summary = append(summary, map[string]any{"type": "summary_text", "text": text})
	}
	item := map[string]any{"type": "reasoning", "id": "rs_" + randomHex(12), "status": status, "summary": summary}
	if sig != "" {
		item["extra_content"] = chatSignatureExtra(sig)
		if includeEncrypted {
			item["encrypted_content"] = encodeSignatureEnvelope(sig)
		}
	}
	return item
}

// ResponsesStream converts Gemini frames to Responses API events.
func ResponsesStream(frames <-chan map[string]any, requestedModel string) <-chan StreamEvent {
	return ResponsesStreamWithContext(context.Background(), frames, requestedModel)
}

// ResponsesStreamWithContext converts Gemini frames to Responses API events,
// keeping item IDs consistent across incremental and terminal events and
// stopping cleanly when ctx is cancelled.
func ResponsesStreamWithContext(ctx context.Context, frames <-chan map[string]any, requestedModel string) <-chan StreamEvent {
	opts := responsesOptionsFromContext(ctx)
	includeEncrypted := opts == nil || opts.IncludeEncryptedReasoning
	out := make(chan StreamEvent, 1)
	go func() {
		defer close(out)
		trace := traceFromContext(ctx)
		if trace != nil {
			defer trace.EmitInboundLog()
		}
		seq := 0
		emit := func(event string, data map[string]any) bool {
			data["type"] = event
			data["sequence_number"] = seq
			seq++
			return emitStreamEvent(ctx, out, StreamEvent{Event: event, Data: data})
		}
		base := responsesBase(requestedModel, opts)
		emittedItems := []any{}
		var usage map[string]any
		fail := func(status int, message string) {
			failed := maps.Clone(base)
			setResponsesFailure(failed, status, message)
			failed["output"] = emittedItems
			if usage != nil {
				failed["usage"] = usage
			}
			emit("response.failed", map[string]any{"response": failed})
		}
		mem := requestmemory.FromContext(ctx)
		reserveOutput := func(size int) bool {
			if err := mem.AddBufferedOutput(size); err != nil {
				failure := domain.MemoryLimitError()
				if tracker := requestctx.GetTracker(ctx); tracker != nil {
					tracker.SetError(failure.Message)
				}
				fail(failure.Status, failure.Message)
				return false
			}
			return true
		}
		if !emit("response.created", map[string]any{"response": base}) {
			return
		}
		if !emit("response.in_progress", map[string]any{"response": base}) {
			return
		}
		outputIndex := 0

		rsOpen := false
		rsPartAdded := false
		rsID := ""
		rsOutputIndex := 0
		rsSig := ""
		var rsText strings.Builder
		closeReasoning := func(status string) bool {
			if !rsOpen {
				return true
			}
			full := rsText.String()
			summary := []any{}
			if rsPartAdded {
				part := map[string]any{"type": "summary_text", "text": full}
				if !emit("response.reasoning_summary_text.done", map[string]any{
					"item_id": rsID, "output_index": rsOutputIndex, "summary_index": 0, "text": full,
				}) {
					return false
				}
				if !emit("response.reasoning_summary_part.done", map[string]any{
					"item_id": rsID, "output_index": rsOutputIndex, "summary_index": 0, "part": part,
				}) {
					return false
				}
				summary = append(summary, part)
			}
			item := map[string]any{
				"type": "reasoning", "id": rsID, "status": status, "summary": summary,
			}
			if rsSig != "" {
				item["extra_content"] = chatSignatureExtra(rsSig)
				if includeEncrypted {
					item["encrypted_content"] = encodeSignatureEnvelope(rsSig)
				}
			}
			if !emit("response.output_item.done", map[string]any{
				"output_index": rsOutputIndex, "item": item,
			}) {
				return false
			}
			if trace != nil {
				wireField := "extra_content"
				if includeEncrypted {
					wireField = "extra_content+encrypted_content"
				}
				trace.RecordClientOutSig("thought", wireField, rsSig, "", "")
			}
			emittedItems = append(emittedItems, item)
			rsOpen = false
			rsPartAdded = false
			rsID = ""
			rsSig = ""
			rsText.Reset()
			return true
		}

		msgOpen := false
		msgID := ""
		msgOutputIndex := 0
		var msgText strings.Builder
		closeMessage := func(status string) bool {
			if !msgOpen {
				return true
			}
			fullText := msgText.String()
			part := responsesTextPart(fullText)
			if !emit("response.output_text.done", map[string]any{
				"item_id": msgID, "output_index": msgOutputIndex, "content_index": 0, "text": fullText, "logprobs": []any{},
			}) {
				return false
			}
			if !emit("response.content_part.done", map[string]any{
				"item_id": msgID, "output_index": msgOutputIndex, "content_index": 0, "part": part,
			}) {
				return false
			}
			item := map[string]any{
				"type": "message", "id": msgID, "status": status, "role": "assistant",
				"content": []any{part},
			}
			if !emit("response.output_item.done", map[string]any{
				"output_index": msgOutputIndex, "item": item,
			}) {
				return false
			}
			emittedItems = append(emittedItems, item)
			msgOpen = false
			msgID = ""
			msgText.Reset()
			return true
		}
		appendMessageText := func(textOut string) bool {
			if textOut == "" {
				return true
			}
			if !reserveOutput(len(textOut)) || !closeReasoning("completed") {
				return false
			}
			if !msgOpen {
				msgOpen = true
				msgID = "msg_" + randomHex(12)
				msgOutputIndex = outputIndex
				outputIndex++
				if !emit("response.output_item.added", map[string]any{
					"output_index": msgOutputIndex,
					"item":         map[string]any{"type": "message", "id": msgID, "status": "in_progress", "role": "assistant", "content": []any{}},
				}) {
					return false
				}
				if !emit("response.content_part.added", map[string]any{
					"item_id": msgID, "output_index": msgOutputIndex, "content_index": 0,
					"part": responsesTextPart(""),
				}) {
					return false
				}
			}
			msgText.WriteString(textOut)
			return emit("response.output_text.delta", map[string]any{
				"item_id": msgID, "output_index": msgOutputIndex, "content_index": 0,
				"delta": textOut, "logprobs": []any{},
			})
		}

		finish := ""
		for frame := range confirmedCompatStreamFrames(ctx, frames) {
			if um := pickMap(frame, "usageMetadata"); um != nil {
				usage = responsesUsageFromGemini(um)
			}
			if errMap := pickMap(frame, "error"); errMap != nil {
				if frame[streamInterrupted] != true && (!closeReasoning("incomplete") || !closeMessage("incomplete")) {
					return
				}
				code, _ := asInt(errMap["code"])
				fail(code, pickString(errMap, "message"))
				return
			}
			candidates, _ := frame["candidates"].([]any)
			for _, c := range candidates {
				cm := asMap(c)
				if fr := pickString(cm, "finishReason"); fr != "" {
					finish = fr
				}
				contentMap := pickMap(cm, "content")
				for _, p := range pickList(contentMap, "parts") {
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
						if !closeMessage("completed") {
							return
						}
						if (rsSig != "" || sig != "") && !closeReasoning("completed") {
							return
						}
						if !rsOpen {
							rsOpen = true
							rsID = "rs_" + randomHex(12)
							rsOutputIndex = outputIndex
							outputIndex++
							if !emit("response.output_item.added", map[string]any{
								"output_index": rsOutputIndex,
								"item":         map[string]any{"type": "reasoning", "id": rsID, "status": "in_progress", "summary": []any{}},
							}) {
								return
							}
						}
						if sig != "" {
							if !reserveOutput(len(sig)) {
								return
							}
							rsSig = sig
						}
						if !rsPartAdded {
							rsPartAdded = true
							if !emit("response.reasoning_summary_part.added", map[string]any{
								"item_id": rsID, "output_index": rsOutputIndex, "summary_index": 0,
								"part": map[string]any{"type": "summary_text", "text": ""},
							}) {
								return
							}
						}
						if text != "" {
							if !reserveOutput(len(text)) {
								return
							}
							rsText.WriteString(text)
							if !emit("response.reasoning_summary_text.delta", map[string]any{
								"item_id": rsID, "output_index": rsOutputIndex, "summary_index": 0, "delta": text,
							}) {
								return
							}
						}
						continue
					}
					call := pickMap(pm, "functionCall")
					if call == nil {
						recordCompatSignatureDrop(trace, pm, "unsupported_responses_signature_carrier")
					}
					if s, ok := pm["text"].(string); ok && s != "" && !appendMessageText(s) {
						return
					}
					if md := inlineDataMarkdown(pm); md != "" && !appendMessageText(md) {
						return
					}
					if code := codeText(pm); code != "" && !appendMessageText(code) {
						return
					}
					if call != nil {
						if !closeReasoning("completed") || !closeMessage("completed") {
							return
						}
						argsJSON := marshalToolArgs(call["args"])
						sig := pickString(pm, "thoughtSignature")
						if !reserveOutput(len(argsJSON) + len(sig)) {
							return
						}
						callID := pickString(call, "id")
						if callID == "" {
							callID = "call_" + randomHex(12)
						}
						fcID := "fc_" + randomHex(12)
						fcName := pickString(call, "name")
						idx := outputIndex
						outputIndex++
						addedItem := map[string]any{
							"type": "function_call", "status": "in_progress", "id": fcID,
							"call_id": callID, "name": fcName, "arguments": "",
						}
						if !emit("response.output_item.added", map[string]any{"output_index": idx, "item": addedItem}) {
							return
						}
						if argsJSON != "" {
							if !emit("response.function_call_arguments.delta", map[string]any{
								"item_id": fcID, "output_index": idx, "delta": argsJSON,
							}) {
								return
							}
						}
						if !emit("response.function_call_arguments.done", map[string]any{
							"item_id": fcID, "output_index": idx, "arguments": argsJSON,
						}) {
							return
						}
						doneItem := map[string]any{
							"type": "function_call", "status": "completed", "id": fcID,
							"call_id": callID, "name": fcName, "arguments": argsJSON,
						}
						if sig != "" {
							doneItem["extra_content"] = chatSignatureExtra(sig)
						}
						if !emit("response.output_item.done", map[string]any{"output_index": idx, "item": doneItem}) {
							return
						}
						if trace != nil {
							trace.RecordClientOutSig("function_call", "extra_content", sig, callID, fcName)
						}
						emittedItems = append(emittedItems, doneItem)
					}
				}
			}
		}
		status := "completed"
		incompleteReason := responsesIncompleteReason(finish)
		if incompleteReason != "" {
			status = "incomplete"
		}
		if ctx.Err() != nil || !closeReasoning(status) || !closeMessage(status) {
			return
		}
		if usage == nil {
			usage = responsesUsageFromGemini(nil)
		}
		final := maps.Clone(base)
		final["status"] = status
		final["output"] = emittedItems
		final["usage"] = usage
		event := "response.completed"
		if status == "incomplete" {
			event = "response.incomplete"
			final["incomplete_details"] = map[string]any{"reason": incompleteReason}
		}
		emit(event, map[string]any{"response": final})
	}()
	return out
}
