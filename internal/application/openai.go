package application

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"iter"
	"maps"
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
	LegacyCall       map[string]any
	ReasoningContent *string
	ReasoningSig     string
	ReasoningDetails []any
	Refusal          any
	Audio            map[string]any
}

func parseOpenAIMessages(raw []any) []OpenAIMessage {
	// Direct callers can include non-object entries that must be skipped.
	// Size the parsed history for messages only, not arbitrary array items.
	n := 0
	for _, item := range raw {
		if asMap(item) != nil {
			n++
		}
	}
	out := make([]OpenAIMessage, 0, n)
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
			LegacyCall:       pickMap(m, "function_call"),
			ReasoningContent: reasoningContent,
			ReasoningSig:     sig,
			ReasoningDetails: pickList(m, "reasoning_details"),
			Refusal:          m["refusal"],
			Audio:            pickMap(m, "audio"),
		})
	}
	return out
}

func encryptedDetailSignature(data string, googleFormat bool) string {
	if data == "" || data == wire.SkipThoughtSignature {
		return ""
	}
	if decoded := realThoughtSignature(decodeSignatureEnvelope(data)); decoded != "" {
		return decoded
	}
	if googleFormat {
		return realThoughtSignature(data)
	}
	return ""
}

func openAIReasoningHistory(msg OpenAIMessage, trace *signatures.Trace) ([]map[string]any, map[string]string) {
	hasScalar := msg.ReasoningContent != nil && (*msg.ReasoningContent != "" || msg.ReasoningSig != "")
	if len(msg.ReasoningDetails) == 0 && !hasScalar {
		return nil, nil
	}
	toolCallCounts := map[string]int{}
	if len(msg.ReasoningDetails) > 0 {
		for _, tc := range msg.ToolCalls {
			if id := pickString(asMap(tc), "id"); id != "" {
				toolCallCounts[id]++
			}
		}
	}
	var details []map[string]any
	signedDetail := false
	toolSigs := map[string]string{}
	toolSigConflicts := map[string]bool{}

	for _, detail := range msg.ReasoningDetails {
		dm := asMap(detail)
		if dm == nil {
			continue
		}
		entryType := strings.ToLower(strings.TrimSpace(pickString(dm, "type")))
		format := strings.ToLower(strings.TrimSpace(pickString(dm, "format")))
		googleFormat := format == "" || strings.Contains(format, "google") || strings.Contains(format, "gemini")

		if entryType == "reasoning.encrypted" {
			data := pickString(dm, "data")
			if data == "" {
				continue
			}
			sig := encryptedDetailSignature(data, googleFormat)
			if sig == "" {
				if trace != nil {
					trace.RecordClientDrop("thought", data, "client_reasoning_details", pickString(dm, "id"), "foreign_reasoning_details_ignored")
				}
				continue
			}
			entryID, hasID := dm["id"].(string)
			if !hasID || entryID == "" {
				if !hasScalar {
					part := map[string]any{"text": "", "thought": true, "thoughtSignature": sig}
					details = append(details, part)
					signedDetail = true
				}
				continue
			}
			if toolCallCounts[entryID] != 1 {
				continue
			}
			if existing, exists := toolSigs[entryID]; exists && existing != sig {
				toolSigConflicts[entryID] = true
				delete(toolSigs, entryID)
			} else if !toolSigConflicts[entryID] {
				toolSigs[entryID] = sig
			}
			continue
		}

		var text string
		var hasText bool
		switch entryType {
		case "reasoning.summary":
			text, hasText = dm["summary"].(string)
		case "reasoning.text":
			text, hasText = dm["text"].(string)
		case "":
			text, hasText = dm["text"].(string)
			if !hasText {
				text, hasText = dm["summary"].(string)
			}
		default:
			continue
		}
		rawSig := pickString(dm, "signature")
		sig := realThoughtSignature(decodeSignatureEnvelope(rawSig))
		if sig == "" && (format == "google-gemini-v1" || (!hasScalar && googleFormat)) {
			sig = realThoughtSignature(rawSig)
		}
		if rawSig != "" && sig == "" && trace != nil {
			trace.RecordClientDrop("thought", rawSig, "client_reasoning_details", "", "foreign_reasoning_details_ignored")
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
	}
	if !hasScalar {
		return details, toolSigs
	}
	// Some clients echo signed, individually owned details with a flattened
	// display string. Prefer those owners only when they are an exact mirror.
	if msg.ReasoningSig == "" && signedDetail && reasoningTextMatches(details, *msg.ReasoningContent) {
		return details, toolSigs
	}
	part := map[string]any{"text": *msg.ReasoningContent, "thought": true}
	if msg.ReasoningSig != "" {
		part["thoughtSignature"] = msg.ReasoningSig
	}
	return []map[string]any{part}, toolSigs
}

// Compare only the accepted fragments, without rebuilding their full text.
func reasoningTextMatches(details []map[string]any, remaining string) bool {
	for _, part := range details {
		var ok bool
		remaining, ok = strings.CutPrefix(remaining, pickString(part, "text"))
		if !ok {
			return false
		}
	}
	return remaining == ""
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
	results := openAIToolResults{names: make(map[string]string)}
	hasExplicitSig := false
	fmtTrace := traceFromContext(ctx)
	for msgIndex, msg := range messages {
		role := strings.ToLower(strings.TrimSpace(msg.Role))
		if role == "user" {
			for j, block := range asList(msg.Content) {
				b := asMap(block)
				file := pickMap(b, "file")
				if b["type"] == "file" && nonblank(file["file_id"]) && !hasDataScheme(pickString(file, "file_data", "file_data_url")) {
					return nil, "", rejectCompat(fmt.Sprintf("messages[%d].content[%d].file.file_id", msgIndex, j), "hosted file references are not supported; provide inline file_data")
				}
			}
		}
		if role == "assistant" && msg.Audio != nil {
			if audioID := strings.TrimSpace(pickString(msg.Audio, "id")); audioID != "" {
				return nil, "", domain.RequestError(400, fmt.Sprintf("messages[%d].audio.id is not supported for Chat Completions; send the transcript as assistant text or provide base64-encoded audio bytes in a user input_audio content block", msgIndex))
			}
		}
		if role == "assistant" {
			for tcIdx, tc := range msg.ToolCalls {
				tcm := asMap(tc)
				if tcm == nil {
					continue
				}
				if pickString(tcm, "type") == "custom" {
					return nil, "", domain.RequestError(400, fmt.Sprintf("messages[%d].tool_calls[%d].type (custom) is not supported; use function tool calls with JSON arguments or send the call and result as plain text", msgIndex, tcIdx))
				}
				fn := pickMap(tcm, "function")
				if fn == nil {
					continue
				}
				if id := pickString(tcm, "id"); id != "" {
					indexCompatCall(results.names, id, pickString(fn, "name"))
				}
			}
		}
	}
	if err := validateToolSelection(raw, true); err != nil {
		return nil, "", err
	}
	legacyNames := map[string]bool{}
	newModelGroup := true
	for _, msg := range messages {
		role := strings.ToLower(strings.TrimSpace(msg.Role))
		switch role {
		case "system", "developer":
			for _, text := range textFromContent(msg.Content) {
				systemParts = append(systemParts, map[string]any{"text": text})
			}
		case "assistant":
			if newModelGroup {
				clear(legacyNames)
				newModelGroup = false
			}
			reasoningParts, detailToolSigs := openAIReasoningHistory(msg, fmtTrace)
			content := GeminiContent{Role: "model", Parts: reasoningParts}
			for _, part := range reasoningParts {
				hasExplicitSig = hasExplicitSig || part["thoughtSignature"] != nil
			}

			parts, err := openAIContentParts(ctx, msg.Content, proxy)
			if err != nil {
				return nil, "", mediaRequestError(err)
			}
			content.Parts = append(content.Parts, parts...)
			if refusal, ok := msg.Refusal.(string); ok && nonblank(refusal) {
				duplicate := false
				for _, p := range parts {
					if p["text"] == refusal {
						duplicate = true
						break
					}
				}
				if !duplicate {
					content.Parts = append(content.Parts, map[string]any{"text": refusal})
				}
			}
			if msg.LegacyCall != nil {
				name, _ := msg.LegacyCall["name"].(string)
				args, ok := msg.LegacyCall["arguments"].(string)
				if nonblank(name) && ok {
					legacyNames[name] = true
					if len(msg.ToolCalls) == 0 {
						content.Parts = append(content.Parts, map[string]any{"text": compatTranscript("tool_call", name, "", args)})
					}
				}
			}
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
				id := pickString(tcm, "id")
				call := map[string]any{"name": pickString(fn, "name"), "args": args}
				if id != "" {
					call["id"] = id
				}
				part := map[string]any{"functionCall": call}
				if argsRewritten {
					part["_compat_args_rewritten"] = true
				}
				sig := claudeBlockSignature(tcm)
				if sig == "" && id != "" {
					sig = detailToolSigs[id]
				}
				if sig != "" {
					part["thoughtSignature"] = sig
					hasExplicitSig = true
				}
				content.Parts = append(content.Parts, part)
			}
			if len(content.Parts) > 0 {
				req.Contents = append(req.Contents, content)
			}
		case "tool", "function":
			newModelGroup = true
			text := strings.Join(textFromContent(msg.Content), "\n")
			legacy := role == "function" && msg.ToolCallID == "" && legacyNames[msg.Name]
			results.appendTo(req, msg.ToolCallID, msg.Name, text, nil, legacy)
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
			for _, part := range content.Parts {
				if part["text"] != "" || len(part) > 1 {
					clear(legacyNames)
					newModelGroup = true
					break
				}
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

// Chat and Responses build append-only histories. Only appendTo can extend
// a user turn in place, so a new message invalidates openTurn automatically.
// Skipped items and system instructions do not break a group of tool results.
type openAIToolResults struct {
	names    map[string]string
	openTurn int // one-based index of the extendable user turn; zero if closed
}

func (r *openAIToolResults) appendTo(req *GeminiRequest, id, hint, text string, media []map[string]any, legacy bool) {
	var response map[string]any
	if trimmed := strings.TrimSpace(text); strings.HasPrefix(trimmed, "{") {
		if parsed, err := decodeObject([]byte(trimmed)); err == nil {
			response = parsed
		}
	}
	if response == nil {
		response = map[string]any{"result": text}
	}
	if r.openTurn == 0 || r.openTurn != len(req.Contents) {
		req.Contents = append(req.Contents, GeminiContent{Role: "user"})
	}
	name, rewritten := compatResultName(r.names, id, hint)
	var part map[string]any
	if legacy || ambiguousCompatID(r.names, id) {
		// A transcript joins the preceding batch but closes it, even when
		// followed by inline attachments belonging to this same result.
		part = map[string]any{"text": compatTranscript("tool_result", name, id, response)}
		r.openTurn = 0
	} else {
		result := map[string]any{"name": name, "response": response}
		if id != "" {
			result["id"] = id
		}
		part = map[string]any{"functionResponse": result}
		if rewritten {
			part["_compat_name_rewritten"] = true
		}
		r.openTurn = len(req.Contents)
	}
	turn := &req.Contents[len(req.Contents)-1]
	turn.Parts = append(turn.Parts, part)
	turn.Parts = append(turn.Parts, media...)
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

// Keep the data URL in pieces so it can be copied straight into the final
// message. Start on a new line: a trailing backslash would escape the '!'.
func imageMarkdownChunks(previous, mimeType, data string) []string {
	const start = "![image](data:"
	prefix := start
	if previous != "" && !strings.HasSuffix(previous, "\n") {
		prefix = "\n" + start
	}
	return []string{prefix, mimeType, ";base64,", data, ")"}
}

func appendImageMarkdown(parts []string, mimeType, data string) []string {
	var last string
	if len(parts) != 0 {
		last = parts[len(parts)-1]
	}
	return append(parts, imageMarkdownChunks(last, mimeType, data)...)
}

func inlineImageData(pm map[string]any) (mimeType, data string) {
	inline := pickMap(pm, "inlineData", "inline_data")
	data = pickString(inline, "data")
	if data == "" {
		return "", ""
	}
	mimeType = pickString(inline, "mimeType", "mime_type")
	if mimeType == "" {
		mimeType = "image/png"
	}
	if !strings.HasPrefix(strings.ToLower(mimeType), "image/") {
		return "", ""
	}
	return mimeType, data
}

// codeText presents native code tool payloads (executableCode.code and
// codeExecutionResult.output) as plain text for non-Gemini protocols.
func codeText(pm map[string]any) string {
	var chunks []string
	if code := pickMap(pm, "executableCode", "executable_code"); code != nil {
		if s, ok := code["code"].(string); ok && s != "" {
			chunks = append(chunks, s)
		}
	}
	if result := pickMap(pm, "codeExecutionResult", "code_execution_result"); result != nil {
		if s, ok := result["output"].(string); ok && s != "" {
			chunks = append(chunks, s)
		}
	}
	return strings.Join(chunks, "\n")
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
		name := pickString(fn, "name")
		if name == "" {
			name = pickString(m, "name")
		}
		if name == "" {
			continue
		}
		decl := map[string]any{"name": name}
		desc := pickString(fn, "description")
		if desc == "" {
			desc = pickString(m, "description")
		}
		if desc != "" {
			decl["description"] = desc
		}
		params := pickMap(fn, "parameters")
		if len(params) == 0 {
			params = pickMap(m, "parameters")
		}
		if len(params) > 0 {
			decl["parameters"] = params
		}
		strict, ok := fn["strict"].(bool)
		if !ok {
			strict, ok = m["strict"].(bool)
		}
		if ok {
			decl["strict"] = strict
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

func openAIToolChoice(choice any) map[string]any {
	var mode string
	var names []string
	if word, ok := choice.(string); ok {
		switch strings.ToLower(strings.TrimSpace(word)) {
		case "auto":
			mode = "AUTO"
		case "required":
			mode = "ANY"
		case "none":
			mode = "NONE"
		default:
			return nil
		}
	} else {
		m := asMap(choice)
		switch pickString(m, "type") {
		case "auto":
			mode = "AUTO"
		case "any", "required":
			mode = "ANY"
		case "none":
			mode = "NONE"
		case "function":
			name := pickString(pickMap(m, "function"), "name")
			if name == "" {
				name = pickString(m, "name")
			}
			if name == "" {
				return nil
			}
			mode = "ANY"
			names = []string{name}
		case "allowed_tools":
			src := m
			nested := false
			if env := pickMap(m, "allowed_tools"); env != nil {
				src = env
				nested = true
			}
			for _, entry := range pickList(src, "tools") {
				t := asMap(entry)
				var name string
				if nested {
					if t["type"] != "function" {
						continue
					}
					name = pickString(pickMap(t, "function"), "name")
				} else if t != nil {
					name = pickString(pickMap(t, "function"), "name")
					if name == "" {
						name = pickString(t, "name")
					}
				} else {
					name, _ = entry.(string)
				}
				if name != "" {
					names = append(names, name)
				}
			}
			if len(names) == 0 {
				return nil
			}
			// This transport supports narrowing declarations, not forcing a call.
			mode = "AUTO"
		default:
			return nil
		}
	}
	fc := map[string]any{"mode": mode}
	if len(names) > 0 {
		fc["allowedFunctionNames"] = names
	}
	return map[string]any{"functionCallingConfig": fc}
}

func openAIGenerationConfig(raw map[string]any) map[string]any {
	gc := map[string]any{}
	if v, ok := asFloat(raw["temperature"]); ok {
		gc["temperature"] = v
	}
	if v, ok := asFloat(raw["top_p"]); ok {
		gc["topP"] = v
	}
	maxTokens := raw["max_completion_tokens"]
	if maxTokens == nil {
		maxTokens = raw["max_tokens"]
	}
	if n, ok := compatInteger(maxTokens); ok {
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
	if raw["logprobs"] == true {
		gc["responseLogprobs"] = true
		if n, ok := asInt(raw["top_logprobs"]); ok {
			gc["logprobs"] = n
		}
	}
	if rf := pickMap(raw, "response_format"); rf != nil {
		switch pickString(rf, "type") {
		case "json_object":
			gc["responseMimeType"] = "application/json"
		case "json_schema":
			if schema := pickMap(rf, "json_schema"); schema != nil {
				gc["responseMimeType"] = "application/json"
				if s := pickMap(schema, "schema"); len(s) > 0 {
					gc["responseSchema"] = s
					if desc, ok := schema["description"].(string); ok && len(desc) <= 4096 && nonblank(desc) {
						gc["_response_schema_note"] = desc
					}
				}
			}
		}
	}
	return gc
}

func normalizeReasoningEffortWord(raw any) string {
	s, ok := raw.(string)
	if !ok {
		return ""
	}
	normalized := strings.ReplaceAll(strings.ToLower(strings.TrimSpace(s)), "-", "_")
	switch normalized {
	case "low", "medium", "high", "minimal":
		return normalized
	case "very_high", "veryhigh":
		return "very_high"
	case "xhigh", "extra_high", "extrahigh", "max":
		return "xhigh"
	case "none", "off", "disabled":
		return "none"
	default:
		return ""
	}
}

func budgetToEffort(n int) string {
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

func openAIReasoningEffort(raw map[string]any) string {
	if word := normalizeReasoningEffortWord(raw["reasoning_effort"]); word != "" {
		return word
	}
	if reasoning := pickMap(raw, "reasoning"); reasoning != nil {
		if word := normalizeReasoningEffortWord(reasoning["effort"]); word != "" {
			return word
		}
		if enabled, ok := reasoning["enabled"].(bool); ok {
			if enabled {
				return "medium"
			}
			return "none"
		}
	}
	if thinking := pickMap(raw, "thinking"); thinking != nil {
		thinkingType := strings.ToLower(strings.TrimSpace(pickString(thinking, "type")))
		budget, hasBudget := asInt(pick(thinking, "budget_tokens", "max_budget_tokens"))
		switch thinkingType {
		case "disabled", "off", "none":
			return "none"
		case "enabled", "on", "custom", "auto":
			if hasBudget && budget > 0 {
				return budgetToEffort(budget)
			}
			return "medium"
		}
		if hasBudget {
			return budgetToEffort(budget)
		}
	}
	if v, ok := raw["enable_thinking"].(bool); ok {
		if v {
			return "medium"
		}
		return "none"
	}
	if kwargs := pickMap(raw, "chat_template_kwargs"); kwargs != nil {
		switch tv := kwargs["thinking"].(type) {
		case bool:
			if tv {
				return "medium"
			}
			return "none"
		case string:
			if word := normalizeReasoningEffortWord(tv); word != "" {
				return word
			}
		}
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
	deferDrops bool
	dropped    []struct {
		sig    string
		reason string
	}
}

func (r *chatReasoning) recordDrop(sig, reason string) {
	if r.trace == nil || sig == "" {
		return
	}
	if r.deferDrops {
		r.dropped = append(r.dropped, struct {
			sig    string
			reason string
		}{sig: sig, reason: reason})
		return
	}
	r.trace.RecordClientOutDrop("thought", sig, reason, "", "")
}

func (r *chatReasoning) flushDropped() {
	if r.trace == nil {
		return
	}
	for _, d := range r.dropped {
		r.trace.RecordClientOutDrop("thought", d.sig, d.reason, "", "")
	}
	r.dropped = nil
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
	reason := "thought_part_unrepresentable"
	if sig != "" {
		reason = "multi_thought_scalar_limit"
		if r.sawBody {
			reason = "thought_after_body"
		}
	}
	if rawSig := pickString(part, "thoughtSignature"); rawSig != "" {
		if r.deferDrops {
			r.recordDrop(rawSig, reason)
		} else if r.trace != nil {
			r.trace.RecordClientOutDrop("thought", rawSig, reason, "", "")
		}
	}
	return text
}

func (r *chatReasoning) writeSignature(message map[string]any) {
	if r.signature == "" {
		r.flushDropped()
		return
	}
	if r.count != 1 {
		if r.trace != nil {
			r.trace.RecordClientOutDrop("thought", r.signature, "multi_thought_scalar_limit", "", "")
		}
		r.flushDropped()
		return
	}
	message["extra_content"] = chatSignatureExtra(r.signature)
	if r.firstEmpty {
		message["reasoning_content"] = ""
	}
	if r.trace != nil {
		r.trace.RecordClientOutSig("thought", "extra_content.google.thought_signature", r.signature, "", "")
	}
	r.flushDropped()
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
	var verifiedPrefix []UnaryChatOwner
	if p := unaryChatPrefixFromContext(ctx); p != nil {
		verifiedPrefix = p.Owners
	}
	reasoning := chatReasoning{trace: trace, deferDrops: true}
	candidates, _ := gemini["candidates"].([]any)
	var contentParts, reasoningParts []string
	var toolCalls []any
	rawFinish := ""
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
		for idx, p := range pickList(contentMap, "parts") {
			pm := asMap(p)
			if pm == nil {
				verifiedPrefix = nil
				continue
			}
			if len(verifiedPrefix) > 0 {
				if thought, _ := pm["thought"].(bool); thought {
					textVal, _ := pm["text"].(string)
					if idx >= len(verifiedPrefix) || verifiedPrefix[idx].Text != textVal || verifiedPrefix[idx].Signature != ownedThoughtSignature(pm) {
						verifiedPrefix = nil
					}
				} else if idx < len(verifiedPrefix) {
					verifiedPrefix = nil
				}
			}
			if stops.Matched() {
				break
			}
			if thought, _ := pm["thought"].(bool); thought {
				s := reasoning.thought(pm)
				// Don't split a pending stop sequence for an empty, unsigned
				// placeholder. A signed part still carries unary metadata.
				if s != "" || ownedThoughtSignature(pm) != "" {
					flushContent()
					if _, ok := pm["text"].(string); ok {
						reasoningParts = append(reasoningParts, s)
					}
				}
				continue
			}
			reasoning.observeBody(pm)
			if s := pickString(pm, "text"); s != "" {
				if text := stops.Feed(s, false); text != "" {
					contentParts = append(contentParts, text)
				}
			}
			if !stops.Matched() {
				if mimeType, data := inlineImageData(pm); data != "" {
					flushContent()
					contentParts = appendImageMarkdown(contentParts, mimeType, data)
				}
			}
			if code := codeText(pm); code != "" && !stops.Matched() {
				if text := stops.Feed(code, false); text != "" {
					contentParts = append(contentParts, text)
				}
			}
			if call := pickMap(pm, "functionCall"); call != nil {
				if stops.Matched() {
					continue
				}
				if !upstreamStoppedNormally(rawFinish) {
					recordCompatSignatureDrop(trace, pm, "unconfirmed_tool_call")
					continue
				}
				// A discarded call is not a boundary between visible text fragments.
				flushContent()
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
			}
		}
	}
	flushContent()
	content := strings.Join(contentParts, "")
	finish := openAIFinishReason(rawFinish, len(toolCalls) > 0)
	if um := pickMap(gemini, "usageMetadata"); um != nil {
		usage = openAIUsage(um)
	}
	message := map[string]any{"role": "assistant", "content": content}
	if len(reasoningParts) > 0 {
		message["reasoning_content"] = strings.Join(reasoningParts, "")
	}
	if len(reasoningParts) > 1 && len(verifiedPrefix) == len(reasoningParts) && upstreamStoppedNormally(rawFinish) && !stops.Matched() {
		details := make([]any, len(verifiedPrefix))
		for i, owner := range verifiedPrefix {
			details[i] = map[string]any{
				"type":      "reasoning.text",
				"format":    "google-gemini-v1",
				"index":     i,
				"text":      owner.Text,
				"signature": owner.Signature,
			}
			if trace != nil {
				trace.RecordClientOutSig("thought", "reasoning_details", owner.Signature, "", "")
			}
		}
		message["reasoning_details"] = details
		reasoning.dropped = nil
	} else {
		reasoning.writeSignature(message)
	}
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
	case "STOP":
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
	return streamFramesWithConfirmedCalls(ctx, frames, false, nil)
}

// The compatibility protocols expose exactly one candidate. A clean EOF for
// that candidate is an incomplete model turn, not an upstream transport error.
func confirmedCompatStreamFrames(ctx context.Context, frames <-chan map[string]any) iter.Seq[map[string]any] {
	var check compatBatchCheck
	if responsesOptionsFromContext(ctx).singleToolCall() {
		check = singleOpenAICallCheck(ctx, countCompatBatchCalls)
	}
	return streamFramesWithConfirmedCalls(ctx, frames, true, check)
}

func streamFramesWithConfirmedCalls(ctx context.Context, frames <-chan map[string]any, compat bool, check compatBatchCheck) iter.Seq[map[string]any] {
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
					if len(pending) > 0 && ctx.Err() == nil && publishPending(false) && !compat {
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
				if candidates := pickList(frame, "candidates"); compat && len(candidates) > 1 {
					// A second candidate must not confirm or supply tool calls to
					// the first candidate, or inject its text into that answer.
					frame = maps.Clone(frame)
					frame["candidates"] = candidates[:1:1]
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
					// Check the entire confirmed batch before releasing its first
					// call. The ordinary incomplete/error path still owns drafts.
					if confirmed && check != nil {
						if err := check(pending, frame); err != nil {
							failed := StreamFailureFrame(err)
							failed["usageMetadata"] = frame["usageMetadata"]
							yield(failed)
							return
						}
					}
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
		rawFinish := ""
		toolIndex := 0
		stopBuf := NewStopSequenceBuffer(stopSequences)
		needsMediaBreak := false
		emitContent := func(text string) bool {
			if text == "" {
				return true
			}
			needsMediaBreak = !strings.HasSuffix(text, "\n")
			return emitStreamEvent(ctx, out, StreamEvent{Data: chunk(map[string]any{"content": text}, nil)})
		}
		var check compatBatchCheck
		if chatSingleToolCallRequested(ctx) {
			check = singleOpenAICallCheck(ctx, func(pending []map[string]any, terminal map[string]any, limit int) int {
				return countChatBatchCalls(pending, terminal, limit, stopBuf)
			})
		}
		for frame := range streamFramesWithConfirmedCalls(ctx, frames, true, check) {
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
					if text := pickString(pm, "text"); text != "" {
						if !emitContent(stopBuf.Feed(text, false)) {
							return
						}
					}
					if !stopBuf.Matched() {
						if mimeType, data := inlineImageData(pm); data != "" {
							// Keep Chat's separate separator delta.
							if !emitContent(stopBuf.Flush()) || (needsMediaBreak && !emitContent("\n")) ||
								!emitContent(strings.Join(imageMarkdownChunks("", mimeType, data), "")) {
								return
							}
						}
					}
					if code := codeText(pm); code != "" && !stopBuf.Matched() {
						if !emitContent(stopBuf.Feed(code, false)) {
							return
						}
					}
					if call := pickMap(pm, "functionCall"); call != nil {
						if stopBuf.Matched() {
							continue
						}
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
