package application

import (
	"bytes"
	"encoding/json"
	"fmt"
	"maps"
	"math"
	"strconv"
	"strings"

	"aistudioapi/internal/domain"
	"aistudioapi/internal/wire"
)

// decodeObject parses JSON preserving number literals.
func decodeObject(data []byte) (map[string]any, error) {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	var out map[string]any
	if err := dec.Decode(&out); err != nil {
		return nil, err
	}
	if out == nil || len(bytes.TrimSpace(data[dec.InputOffset():])) != 0 {
		return nil, fmt.Errorf("request body must contain exactly one JSON object")
	}
	return out, nil
}

func asMap(v any) map[string]any {
	switch x := v.(type) {
	case map[string]any:
		return x
	}
	return nil
}

func asList(v any) []any {
	switch x := v.(type) {
	case []any:
		return x
	case []string:
		out := make([]any, len(x))
		for i, s := range x {
			out[i] = s
		}
		return out
	case []map[string]any:
		out := make([]any, len(x))
		for i, m := range x {
			out[i] = m
		}
		return out
	}
	return nil
}

func asString(v any) string {
	switch x := v.(type) {
	case string:
		return x
	case json.Number:
		return x.String()
	}
	return ""
}

func asFloat(v any) (float64, bool) {
	switch x := v.(type) {
	case int:
		return float64(x), true
	case int64:
		return float64(x), true
	case float64:
		if !math.IsNaN(x) && !math.IsInf(x, 0) {
			return x, true
		}
	case json.Number:
		if f, err := x.Float64(); err == nil && !math.IsNaN(f) && !math.IsInf(f, 0) {
			return f, true
		}
	}
	return 0, false
}

func asInt(v any) (int, bool) {
	switch x := v.(type) {
	case int:
		return x, true
	case int64:
		return int(x), true
	case float64:
		if !math.IsNaN(x) && !math.IsInf(x, 0) && x == math.Trunc(x) {
			return int(x), true
		}
	case json.Number:
		if i, err := x.Int64(); err == nil {
			return int(i), true
		}
		if f, err := x.Float64(); err == nil && !math.IsNaN(f) && !math.IsInf(f, 0) && f == math.Trunc(f) {
			return int(f), true
		}
	}
	return 0, false
}

func asBool(v any) bool {
	b, _ := v.(bool)
	return b
}

func pickOK(m map[string]any, keys ...string) (any, bool) {
	for _, k := range keys {
		if v, ok := m[k]; ok {
			return v, true
		}
	}
	return nil, false
}

func pick(m map[string]any, keys ...string) any {
	for _, k := range keys {
		if v, ok := m[k]; ok {
			return v
		}
	}
	return nil
}

func pickMap(m map[string]any, keys ...string) map[string]any {
	return asMap(pick(m, keys...))
}

func pickString(m map[string]any, keys ...string) string {
	return asString(pick(m, keys...))
}

func pickList(m map[string]any, keys ...string) []any {
	return asList(pick(m, keys...))
}

// GeminiRequest is the parsed native Gemini request.
type GeminiRequest struct {
	Model             string
	Raw               map[string]any
	Contents          []GeminiContent
	SystemInstruction *GeminiContent
	Tools             []map[string]any
	ToolConfig        map[string]any
	GenerationConfig  map[string]any
	SafetySettings    []map[string]any
	ReasoningEffort   string
	// MigrateHistory enables the signature-migration 400 retry when a request
	// carries explicit signatures (native Gemini or compat echoed signatures).
	MigrateHistory bool
}

// GeminiContent is a role plus raw parts.
type GeminiContent struct {
	Role  string
	Parts []map[string]any
}

// ParseGeminiRequest parses a native Gemini JSON body.
// Supports both direct requests and countTokens's generateContentRequest wrapper.
func ParseGeminiRequest(model string, body []byte) (*GeminiRequest, error) {
	raw, err := decodeObject(body)
	if err != nil {
		return nil, err
	}
	src := raw
	if wrapped := pickMap(raw, "generateContentRequest", "generate_content_request"); wrapped != nil {
		if m := pickString(wrapped, "model"); m != "" && model == "" {
			model = m
		}
		src = wrapped
	}
	req := &GeminiRequest{Model: model, Raw: src}
	contents := pickList(src, "contents")
	for _, item := range contents {
		m := asMap(item)
		if m == nil {
			continue
		}
		content, err := parseGeminiContent(m)
		if err != nil {
			return nil, err
		}
		req.Contents = append(req.Contents, content)
	}
	if sys := pickMap(src, "systemInstruction", "system_instruction"); sys != nil {
		content, err := parseGeminiContent(sys)
		if err != nil {
			return nil, err
		}
		req.SystemInstruction = &content
	}
	for _, item := range pickList(src, "tools") {
		if m := asMap(item); m != nil {
			req.Tools = append(req.Tools, m)
		}
	}
	req.ToolConfig = pickMap(src, "toolConfig", "tool_config")
	req.GenerationConfig = pickMap(src, "generationConfig", "generation_config")
	for _, item := range pickList(src, "safetySettings", "safety_settings") {
		if m := asMap(item); m != nil {
			req.SafetySettings = append(req.SafetySettings, m)
		}
	}
	req.ReasoningEffort = pickString(src, "reasoningEffort", "reasoning_effort")
	return req, nil
}

func parseGeminiContent(raw map[string]any) (GeminiContent, error) {
	content := GeminiContent{Role: pickString(raw, "role")}
	for _, item := range pickList(raw, "parts") {
		part := asMap(item)
		if part == nil {
			continue
		}
		if err := validateGeminiInlineMedia(part); err != nil {
			return GeminiContent{}, err
		}
		result := pickMap(part, "functionResponse", "function_response")
		attachments := pickList(result, "parts")
		if len(attachments) == 0 {
			content.Parts = append(content.Parts, part)
			continue
		}
		// The wire format carries result attachments as siblings. A signature
		// from the compound input must not be copied onto the rewritten result.
		wireResult := maps.Clone(part)
		delete(wireResult, "thoughtSignature")
		delete(wireResult, "thought_signature")
		content.Parts = append(content.Parts, wireResult)
		for _, item := range attachments {
			attachment := asMap(item)
			if pick(attachment, "fileData", "file_data") != nil {
				return GeminiContent{}, domain.RequestError(400, "tool result attachments require inline data")
			}
			if err := validateGeminiInlineMedia(attachment); err != nil {
				return GeminiContent{}, err
			}
			if attachment["text"] != nil || pick(attachment, "inlineData", "inline_data") != nil {
				content.Parts = append(content.Parts, attachment)
			}
		}
	}
	return content, nil
}

func validateGeminiInlineMedia(part map[string]any) error {
	if raw := pick(part, "inlineData", "inline_data"); raw != nil {
		data, _ := asMap(raw)["data"].(string)
		_, err := normalizeMediaBase64(data)
		return err
	}
	return nil
}

// BuildWireRequest converts the parsed request into a typed wire request.
// It also returns the normalized wire tools and tool config for model-turn
// scope hashing.
func BuildWireRequest(req *GeminiRequest) (*wire.Request, []any, []any, error) {
	var contents []*wire.Content
	for _, c := range req.Contents {
		role := c.Role
		if role == "" {
			role = "user"
		}
		content := &wire.Content{Role: role}
		for _, part := range c.Parts {
			content.Parts = append(content.Parts, convertPart(part))
		}
		contents = append(contents, content)
	}
	var system *wire.Content
	if req.SystemInstruction != nil {
		role := req.SystemInstruction.Role
		if role == "" {
			role = "user"
		}
		system = &wire.Content{Role: role}
		for _, part := range req.SystemInstruction.Parts {
			system.Parts = append(system.Parts, convertPart(part))
		}
	}
	tools, toolConfig, err := normalizeTools(req.Tools, req.ToolConfig)
	if err != nil {
		return nil, nil, nil, err
	}
	overrides := generationOverrides(req)
	safety := safetySettings(req.SafetySettings)
	wireReq, err := wire.BuildRequest(wire.BuildRequestParams{
		Model: req.Model, Contents: contents, SystemInstructionContent: system,
		Tools: tools, ToolConfig: toolConfig, SafetySettings: safety,
		GenerationConfigOverrides: overrides,
	})
	if err != nil {
		return nil, nil, nil, err
	}
	return wireReq, tools, toolConfig, nil
}

func convertPart(part map[string]any) *wire.Part {
	p := &wire.Part{}
	if text, ok := pick(part, "text").(string); ok {
		p.Text = &text
	}
	if inline := pickMap(part, "inlineData", "inline_data"); inline != nil {
		mime := pickString(inline, "mimeType", "mime_type")
		data := pickString(inline, "data")
		if mime == "" {
			mime = "application/octet-stream"
		}
		p.InlineData = &[2]string{mime, data}
		if fn, ok := pick(inline, "filename", "file_name").(string); ok && fn != "" {
			p.InlineFilename = &fn
		}
	}
	if fd := pickMap(part, "fileData", "file_data"); fd != nil {
		if uri := pickString(fd, "fileUri", "file_uri"); uri != "" {
			p.FileID = &uri
		}
	}
	if call := pickMap(part, "functionCall", "function_call"); call != nil {
		name := pickString(call, "name")
		args := pick(call, "args", "arguments")
		if args == nil {
			args = map[string]any{}
		}
		p.FunctionCall = []any{name, args}
		if id := pickString(call, "id"); id != "" {
			p.FunctionCall = append(p.FunctionCall, id)
		}
	}
	if resp := pickMap(part, "functionResponse", "function_response"); resp != nil {
		name := pickString(resp, "name")
		response := pick(resp, "response", "content", "output")
		if response == nil {
			response = map[string]any{}
		}
		p.FunctionResponse = []any{name, response}
		if id := pickString(resp, "id"); id != "" {
			p.FunctionResponse = append(p.FunctionResponse, id)
		}
	}
	if code := pickMap(part, "executableCode", "executable_code"); code != nil {
		var lang any
		if n, ok := asInt(code["language"]); ok {
			lang = n
		} else if s := pickString(code, "language"); s != "" {
			lang = s
		} else {
			lang = "PYTHON"
		}
		p.ExecutableCode = []any{lang, pickString(code, "code")}
		if id := pickString(code, "id"); id != "" {
			p.ExecutableCodeID = &id
		}
	}
	if result := pickMap(part, "codeExecutionResult", "code_execution_result"); result != nil {
		var outcome any
		if n, ok := asInt(result["outcome"]); ok {
			outcome = n
		} else if s := pickString(result, "outcome"); s != "" {
			outcome = s
		} else {
			outcome = "OUTCOME_OK"
		}
		var output any
		if v, ok := result["output"]; ok {
			output = v
		}
		p.CodeExecutionResult = []any{outcome, output}
		if id := pickString(result, "id"); id != "" {
			p.CodeResultID = &id
		}
	}
	if sig := pickString(part, "thoughtSignature", "thought_signature"); sig != "" {
		p.ThoughtSignature = sig
	}
	if thought, ok := pick(part, "thought").(bool); ok {
		p.Thought = thought
	}
	if asBool(part["_compat_args_rewritten"]) {
		p.CompatArgsRewritten = true
	}
	if asBool(part["_compat_name_rewritten"]) {
		p.CompatNameRewritten = true
	}
	return p
}

var modeCodes = map[string]int{"AUTO": 1, "ANY": 2, "NONE": 3, "VALIDATED": 4, "MODE_UNSPECIFIED": 0}

func normalizeTools(tools []map[string]any, toolConfig map[string]any) ([]any, []any, error) {
	var wireTools []any
	for _, tool := range tools {
		if v, ok := pickOK(tool, "fileSearch", "file_search"); ok && v != nil {
			return nil, nil, domain.RequestError(400, "tools.fileSearch.fileSearchStoreNames: this proxy cannot search the specified file stores")
		}
		if v, ok := pickOK(tool, "codeExecution", "code_execution"); ok && v != nil {
			wireTools = append(wireTools, append([]any{}, wire.ToolsTemplates["code_execution"]...))
		}
		if v, ok := pickOK(tool, "googleSearch", "google_search"); ok && v != nil {
			wireTools = append(wireTools, append([]any{}, wire.ToolsTemplates["google_search"]...))
		}
		if v, ok := pickOK(tool, "googleSearchRetrieval", "google_search_retrieval"); ok && v != nil {
			wireTools = append(wireTools, append([]any{}, wire.ToolsTemplates["google_search"]...))
		}
		if v, ok := pickOK(tool, "googleMaps", "google_maps"); ok && v != nil {
			wireTools = append(wireTools, append([]any{}, wire.ToolsTemplates["google_maps"]...))
		}
		if v, ok := pickOK(tool, "urlContext", "url_context"); ok && v != nil {
			wireTools = append(wireTools, append([]any{}, wire.ToolsTemplates["url_context"]...))
		}
		decls := pickList(tool, "functionDeclarations", "function_declarations")
		if single, ok := pick(tool, "functionDeclaration", "function_declaration").(map[string]any); ok {
			decls = []any{single}
		}
		if len(decls) > 0 {
			var encoded []any
			for _, d := range decls {
				dm := asMap(d)
				if dm == nil {
					continue
				}
				decl, err := EncodeFunctionDeclaration(dm)
				if err != nil {
					return nil, nil, err
				}
				encoded = append(encoded, decl)
			}
			if len(encoded) > 0 {
				wireTools = append(wireTools, []any{nil, encoded})
			}
		}
	}
	var config []any
	if toolConfig != nil {
		fcc := pickMap(toolConfig, "functionCallingConfig", "function_calling_config")
		if fcc != nil {
			mode := 1
			if n, ok := asInt(fcc["mode"]); ok {
				mode = n
			} else if s := pickString(fcc, "mode"); s != "" {
				if code, ok := modeCodes[strings.ToUpper(s)]; ok {
					mode = code
				}
			}
			inner := []any{mode}
			if allowed := pickList(fcc, "allowedFunctionNames", "allowed_function_names"); len(allowed) > 0 {
				inner = append(inner, allowed)
			}
			config = []any{nil, inner}
		}
	}
	return wireTools, config, nil
}

func generationOverrides(req *GeminiRequest) map[string]any {
	gc := req.GenerationConfig
	out := map[string]any{}
	if gc == nil {
		if req.ReasoningEffort != "" {
			if level, ok := parseThinkingLevel(req.ReasoningEffort); ok {
				if level == 0 {
					out["thinking_config"] = []any{0}
				} else {
					out["thinking_config"] = []any{1, nil, nil, level}
				}
			}
		}
		return out
	}
	if v := pickList(gc, "stopSequences", "stop_sequences"); len(v) > 0 {
		stops := make([]any, 0, len(v))
		for _, item := range v {
			if s, ok := item.(string); ok && s != "" {
				stops = append(stops, s)
			}
		}
		if len(stops) > 0 {
			out["stop_sequences"] = stops
		}
	}
	if n, ok := asInt(pick(gc, "maxOutputTokens", "max_output_tokens")); ok {
		out["max_tokens"] = n
	}
	if f, ok := asFloat(gc["temperature"]); ok {
		out["temperature"] = f
	}
	if f, ok := asFloat(pick(gc, "topP", "top_p")); ok {
		out["top_p"] = f
	}
	if n, ok := asInt(pick(gc, "topK", "top_k")); ok {
		out["top_k"] = n
	}
	if s := pickString(gc, "responseMimeType", "response_mime_type"); s != "" {
		out["response_mime_type"] = s
	}
	if schema := pickMap(gc, "responseSchema", "response_schema"); schema != nil {
		out["response_schema"] = EncodeSchemaToWire(schema)
	}
	if f, ok := asFloat(pick(gc, "presencePenalty", "presence_penalty")); ok {
		out["presence_penalty"] = f
	}
	if f, ok := asFloat(pick(gc, "frequencyPenalty", "frequency_penalty")); ok {
		out["frequency_penalty"] = f
	}
	if v, ok := pick(gc, "responseLogprobs", "response_logprobs").(bool); ok {
		out["response_logprobs"] = v
	}
	if n, ok := asInt(gc["logprobs"]); ok {
		out["logprobs"] = n
	}
	if n, ok := asInt(gc["seed"]); ok {
		out["seed"] = n
	}
	if mr := pick(gc, "mediaResolution", "media_resolution"); mr != nil {
		if n, ok := asInt(mr); ok {
			out["media_resolution"] = n
		} else if s := asString(mr); s != "" {
			switch strings.ToUpper(s) {
			case "MEDIA_RESOLUTION_LOW":
				out["media_resolution"] = 1
			case "MEDIA_RESOLUTION_MEDIUM":
				out["media_resolution"] = 2
			case "MEDIA_RESOLUTION_HIGH":
				out["media_resolution"] = 3
			}
		}
	}
	if tc := pick(gc, "thinkingConfig", "thinking_config"); tc != nil {
		if normalized := normalizeThinkingConfig(tc); len(normalized) > 0 {
			out["thinking_config"] = normalized
		}
	}
	if modalities := pickList(gc, "responseModalities", "response_modalities"); len(modalities) > 0 {
		if encoded := encodeModalities(modalities); len(encoded) > 0 {
			out["response_modalities"] = encoded
		}
	}
	if img := pickMap(gc, "imageConfig", "image_config"); img != nil {
		aspect := pickString(img, "aspectRatio", "aspect_ratio")
		size := pickString(img, "imageSize", "image_size")
		out["output_resolution"] = []any{aspect, size}
	}
	if speech := pickMap(gc, "speechConfig", "speech_config"); speech != nil {
		out["speech_config"] = encodeSpeechConfig(speech)
		if _, ok := out["response_modalities"]; !ok {
			out["response_modalities"] = []any{3}
		}
	}
	if video := pickMap(gc, "videoConfig", "video_config"); video != nil {
		out["video_config"] = []any{
			pickString(video, "aspectRatio", "aspect_ratio"),
			pickString(video, "duration"),
			pickString(video, "resolution"),
		}
	}
	effort := req.ReasoningEffort
	if effort == "" {
		effort = pickString(gc, "reasoningEffort", "reasoning_effort")
	}
	if _, hasThinking := out["thinking_config"]; !hasThinking && effort != "" {
		if level, ok := parseThinkingLevel(effort); ok {
			if level == 0 {
				out["thinking_config"] = []any{0}
			} else {
				out["thinking_config"] = []any{1, nil, nil, level}
			}
		}
	}
	return out
}

func normalizeThinkingConfig(tc any) []any {
	if list := asList(tc); len(list) > 0 {
		return list
	}
	m := asMap(tc)
	if m == nil {
		return nil
	}
	level := 0
	levelSet := false
	if rawLevel := pick(m, "thinkingLevel", "thinking_level", "level"); rawLevel != nil {
		if n, ok := asInt(rawLevel); ok && n >= 0 && n <= 6 {
			level = n
			levelSet = true
		} else if lv, ok := parseThinkingLevel(asString(rawLevel)); ok {
			level = lv
			levelSet = true
		}
	}
	budget := 0
	hasBudget := false
	if n, ok := asInt(pick(m, "thinkingBudget", "thinking_budget", "budget")); ok {
		budget = n
		hasBudget = true
	}
	mode := 1
	modeSet := false
	if n, ok := asInt(m["mode"]); ok {
		mode = n
		modeSet = true
	}
	include, hasInclude := pick(m, "includeThoughts", "include_thoughts").(bool)
	if levelSet && level == 0 && (!hasBudget || budget == 0) {
		return []any{0}
	}
	if modeSet && mode == 0 && level == 0 && (!hasBudget || budget == 0) {
		return []any{0}
	}
	if hasBudget && budget == 0 && !levelSet && !modeSet && (!hasInclude || !include) {
		return []any{0}
	}
	if !levelSet && !hasBudget && !modeSet {
		if !hasInclude {
			return nil
		}
		if !include {
			return []any{0}
		}
		return []any{1}
	}
	if hasInclude && !include && !modeSet {
		mode = 0
		if !levelSet && (!hasBudget || budget == 0) {
			return []any{0}
		}
	}
	out := []any{mode}
	if hasBudget && budget >= 0 {
		out = append(out, budget)
	}
	if level > 0 {
		for len(out) < 4 {
			out = append(out, nil)
		}
		out[3] = level
	}
	return out
}

func encodeModalities(modalities []any) []any {
	var out []any
	for _, m := range modalities {
		if n, ok := asInt(m); ok && n >= 1 && n <= 4 {
			out = append(out, n)
			continue
		}
		switch strings.ToUpper(asString(m)) {
		case "TEXT":
			out = append(out, 1)
		case "IMAGE":
			out = append(out, 2)
		case "AUDIO":
			out = append(out, 3)
		case "VIDEO":
			out = append(out, 4)
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func encodeSpeechConfig(speech map[string]any) []any {
	voice := ""
	lang := ""
	var multi []any
	if vc := pickMap(speech, "voiceConfig", "voice_config"); vc != nil {
		if pv := pickMap(vc, "prebuiltVoiceConfig", "prebuilt_voice_config"); pv != nil {
			voice = pickString(pv, "voiceName", "voice_name")
		} else if v := pickString(vc, "voice"); v != "" {
			voice = v
		}
	}
	lang = pickString(speech, "languageCode", "language_code")
	if msc := pickMap(speech, "multiSpeakerVoiceConfig", "multi_speaker_voice_config"); msc != nil {
		var speakers []any
		for _, item := range pickList(msc, "speakerVoiceConfigs", "speaker_voice_configs") {
			sm := asMap(item)
			if sm == nil {
				continue
			}
			speaker := pickString(sm, "speaker")
			vc := pickMap(sm, "voiceConfig", "voice_config")
			voiceName := ""
			if vc != nil {
				if pv := pickMap(vc, "prebuiltVoiceConfig", "prebuilt_voice_config"); pv != nil {
					voiceName = pickString(pv, "voiceName", "voice_name")
				}
			}
			speakers = append(speakers, []any{speaker, []any{[]any{voiceName}}})
		}
		multi = []any{nil, speakers}
		if mode := pickString(msc, "mode"); mode != "" {
			if strings.EqualFold(mode, "CONVERSATIONAL") {
				multi = append(multi, 2)
			} else {
				multi = append(multi, 1)
			}
		}
	}
	if voice == "" && multi == nil {
		voice = "Zephyr"
	}
	var voiceWire any
	if multi == nil {
		voiceWire = []any{[]any{voice}}
	}
	out := []any{voiceWire, lang, multi}
	return wire.Compact(out, -1)
}

func parseThinkingLevel(raw string) (int, bool) {
	normalized := strings.ReplaceAll(strings.ToLower(strings.TrimSpace(raw)), "-", "_")
	switch normalized {
	case "low":
		return 1, true
	case "medium":
		return 2, true
	case "high":
		return 3, true
	case "minimal":
		return 4, true
	case "very_high", "veryhigh":
		return 5, true
	case "extra_high", "extrahigh", "max", "xhigh":
		return 6, true
	case "none", "off", "disabled":
		return 0, true
	}
	if n, err := parseIntStrict(raw); err == nil && n >= 0 && n <= 6 {
		return n, true
	}
	return 0, false
}

func parseIntStrict(s string) (int, error) {
	return strconv.Atoi(strings.TrimSpace(s))
}

var safetyCategories = map[string]int{
	"harassment": 7, "hate": 8, "hate_speech": 8, "sexually_explicit": 9,
	"dangerous_content": 10, "dangerous": 10,
	"civic_integrity": 11, "harm_category_civic_integrity": 11,
}

var safetyThresholds = map[string]int{
	"block_low_and_above": 1, "block_medium_and_above": 2, "block_only_high": 3,
	"block_none": 4, "off": 5,
}

func safetySettings(settings []map[string]any) []any {
	if len(settings) == 0 {
		return nil
	}
	out := make([]any, 0, len(settings))
	for _, s := range settings {
		category := 0
		if n, ok := asInt(s["category"]); ok {
			category = n
		} else if name := strings.ToLower(pickString(s, "category")); name != "" {
			category = safetyCategories[name]
			if category == 0 {
				for key, code := range safetyCategories {
					if strings.Contains(name, key) {
						category = code
						break
					}
				}
			}
		}
		threshold := 0
		if n, ok := asInt(s["threshold"]); ok {
			threshold = n
		} else if name := strings.ToLower(pickString(s, "threshold")); name != "" {
			threshold = safetyThresholds[name]
		}
		if category > 0 && threshold > 0 {
			out = append(out, []any{nil, nil, category, threshold})
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// AsInt exposes integer coercion for API validation.
func AsInt(v any) (int, bool) { return asInt(v) }

// ParseRawMap parses arbitrary JSON preserving number literals.
func ParseRawMap(data []byte) (map[string]any, error) {
	return decodeObject(data)
}
