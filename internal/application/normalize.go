package application

import (
	"bytes"
	"encoding/json"
	"fmt"
	"maps"
	"math"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"aistudioapi/internal/domain"
	"aistudioapi/internal/modeldefs"
	"aistudioapi/internal/wire"
)

// decodeObject parses JSON preserving number literals.
func decodeObject(data []byte) (map[string]any, error) {
	// encoding/json substitutes U+FFFD for invalid bytes inside strings.
	// Reject malformed input rather than changing the caller's prompt.
	if !utf8.Valid(data) {
		return nil, fmt.Errorf("request body must be valid UTF-8")
	}
	if err := wire.ValidateJSONSurrogates(data, false); err != nil {
		return nil, fmt.Errorf("request body contains an unpaired Unicode surrogate")
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	var out map[string]any
	if err := dec.Decode(&out); err != nil {
		return nil, err
	}
	// Only the four whitespace bytes in JSON may follow the object.
	if out == nil || len(bytes.Trim(data[dec.InputOffset():], " \t\r\n")) != 0 {
		return nil, fmt.Errorf("request body must contain exactly one JSON object")
	}
	return out, nil
}

func asMap(v any) map[string]any {
	m, _ := v.(map[string]any)
	return m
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
	n, status := coerceInt(v)
	return n, status == integerExact
}

func coerceInt(v any) (int, integerStatus) {
	switch x := v.(type) {
	case int:
		return x, integerExact
	case int64:
		if int64(int(x)) == x {
			return int(x), integerExact
		}
	case float64:
		if math.IsNaN(x) || math.IsInf(x, 0) {
			return 0, integerNonFinite
		}
		if x != math.Trunc(x) {
			return 0, integerFractional
		}
		if x >= math.MinInt && x < -float64(math.MinInt) {
			return int(x), integerExact
		}
	case json.Number:
		return exactNumberInt(x.String())
	default:
		return 0, integerSyntax
	}
	return 0, integerRange
}

type integerStatus uint8

const (
	integerExact integerStatus = iota
	integerSyntax
	integerFractional
	integerRange
	integerNonFinite
)

// Numeric JSON literals can be integral even with a decimal point or an
// exponent. Shift the decimal point without ever rounding via float64 or
// allocating a big integer for a caller-controlled exponent.
func exactNumberInt(raw string) (int, integerStatus) {
	if !strings.ContainsAny(raw, ".eE") {
		n, err := strconv.Atoi(raw)
		if err == nil {
			return n, integerExact
		}
		if err.(*strconv.NumError).Err == strconv.ErrRange {
			return 0, integerRange
		}
		return 0, integerSyntax
	}
	var exponent int64
	if e := strings.IndexAny(raw, "eE"); e >= 0 {
		var err error
		exponent, err = strconv.ParseInt(raw[e+1:], 10, 32)
		// ParseInt saturates an out-of-range exponent. That is sufficient
		// to classify a JSON body much smaller than 2^31 bytes.
		if err != nil && err.(*strconv.NumError).Err != strconv.ErrRange {
			return 0, integerSyntax
		}
		raw = raw[:e]
	}
	signless, negative := strings.CutPrefix(raw, "-")
	whole, fraction, decimal := strings.Cut(signless, ".")
	if whole == "" || (decimal && fraction == "") {
		return 0, integerSyntax
	}
	end := int64(len(whole)) + exponent
	limit := uint64(math.MaxInt)
	if negative {
		limit++
	}
	var pos int64
	var n uint64
	overflow := false
	for _, digits := range [...]string{whole, fraction} {
		for i := 0; i < len(digits); i++ {
			b := digits[i]
			if b < '0' || b > '9' {
				return 0, integerSyntax
			}
			digit := uint64(b - '0')
			if pos >= end {
				if digit != 0 {
					return 0, integerFractional
				}
			} else if n > (limit-digit)/10 {
				overflow = true
			} else if !overflow {
				n = n*10 + digit
			}
			pos++
		}
	}
	if overflow {
		return 0, integerRange
	}
	if n == 0 {
		return 0, integerExact
	}
	// At most the number of decimal digits in a machine integer are
	// appended before the overflow check stops even very large exponents.
	for ; pos < end; pos++ {
		if n > limit/10 {
			return 0, integerRange
		}
		n *= 10
	}
	if negative {
		return int(-n), integerExact
	}
	return int(n), integerExact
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

// parseGeminiObject converts an already selected, validated native request.
func parseGeminiObject(model string, src map[string]any) (*GeminiRequest, error) {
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
			// FunctionResponseBlob uses displayName for references between the
			// result payload and its attachments. Ordinary Gemini Blobs do not.
			blobKey := selectedKey(attachment, "inlineData", "inline_data")
			if blob := asMap(attachment[blobKey]); blob != nil {
				if _, named := pickOK(blob, "filename", "file_name"); !named {
					if name, ok := pick(blob, "displayName", "display_name").(string); ok {
						blob = maps.Clone(blob)
						blob["filename"] = name
						attachment = maps.Clone(attachment)
						attachment[blobKey] = blob
					}
				}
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
	if len(req.Contents) == 0 {
		return nil, nil, nil, domain.RequestError(400, "contents is required")
	}
	contents, system, err := normalizeTurns(req.Model, req)
	if err != nil {
		return nil, nil, nil, err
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

// Generation and countTokens must agree on turn boundaries. Each content
// and its parts slice are new, so adjacent turns can grow in place without
// copying the entire prefix on every merge or modifying the parsed history.
func normalizeTurns(model string, req *GeminiRequest) ([]*wire.Content, *wire.Content, error) {
	turns := make([]*wire.Content, 0, len(req.Contents))
	for _, c := range req.Contents {
		role := c.Role
		if role == "" {
			role = "user"
		}
		if n := len(turns); n > 0 && turns[n-1].Role == role {
			last := turns[n-1]
			last.Parts = mergeTurnParts(last.Parts, c.Parts)
			continue
		}
		if turn := convertContent(c); !isHollowContent(turn) {
			turns = append(turns, turn)
		}
	}
	var system *wire.Content
	if req.SystemInstruction != nil {
		system = convertContent(*req.SystemInstruction)
	}
	return rewriteModelTailForContinuation(turns, system, !modeldefs.ModelSupportsNativePrefill(model), continuationPrompt)
}

// Merge into the request-owned previous turn without allocating a temporary
// Content and parts slice. A wholly hollow turn is still omitted; a mixed
// turn retains every part (including its empty/signature-bound boundaries).
func mergeTurnParts(dst []*wire.Part, source []map[string]any) []*wire.Part {
	merged := slices.Grow(dst, len(source))
	meaningful := false
	for _, raw := range source {
		part := convertPart(raw)
		merged = append(merged, part)
		meaningful = meaningful || !isHollowPart(part)
	}
	if !meaningful {
		clear(merged[len(dst):])
		return dst
	}
	return merged
}

func convertContent(c GeminiContent) *wire.Content {
	content := &wire.Content{Role: c.Role}
	if content.Role == "" {
		content.Role = "user"
	}
	if len(c.Parts) > 0 {
		content.Parts = make([]*wire.Part, len(c.Parts))
		for i, part := range c.Parts {
			content.Parts[i] = convertPart(part)
		}
	}
	return content
}

func convertPart(part map[string]any) *wire.Part {
	p := &wire.Part{}
	if text, ok := part["text"].(string); ok {
		p.Text = &text
		// Ordinary text-only turns have no media, calls or signature
		// metadata to decode. Keep compound parts on the complete path.
		if len(part) == 1 {
			return p
		}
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
				shortAllowed := make([]any, 0, len(allowed))
				for _, item := range allowed {
					if name, ok := item.(string); ok && strings.TrimSpace(name) != "" {
						shortAllowed = append(shortAllowed, wire.WireFunctionName(name))
					} else {
						shortAllowed = append(shortAllowed, item)
					}
				}
				inner = append(inner, shortAllowed)
			}
			config = []any{nil, inner}
		}
	}
	return wireTools, config, nil
}

// ExtractFunctionNameRestore builds a reverse map from wire-shortened tool names
// back to client-declared >63-char names.
func ExtractFunctionNameRestore(tools []map[string]any) map[string]string {
	var restore map[string]string
	for _, tool := range tools {
		decls := pickList(tool, "functionDeclarations", "function_declarations")
		if single, ok := pick(tool, "functionDeclaration", "function_declaration").(map[string]any); ok {
			decls = append(decls, single)
		}
		for _, raw := range decls {
			dm := asMap(raw)
			if dm == nil {
				continue
			}
			if nested, ok := dm["function"].(map[string]any); ok {
				dm = nested
			}
			orig := pickString(dm, "name")
			if orig == "" {
				continue
			}
			short := wire.WireFunctionName(orig)
			if short != "" && short != orig {
				if restore == nil {
					restore = map[string]string{}
				}
				restore[short] = orig
			}
		}
	}
	return restore
}

// RestoreOutputFunctionNames rewrites wire-truncated tool names in unary output
// back to the client's original function declaration names.
func RestoreOutputFunctionNames(output *domain.ModelOutput, restore map[string]string) {
	if output == nil || len(restore) == 0 {
		return
	}
	for ci := range output.Candidates {
		cand := &output.Candidates[ci]
		for pi := range cand.OrderedParts {
			p := &cand.OrderedParts[pi]
			if p.FunctionCall != nil {
				if name, ok := p.FunctionCall["name"].(string); ok {
					if orig, found := restore[name]; found {
						p.FunctionCall["name"] = orig
					}
				}
			}
			if p.FunctionResponse != nil {
				if name, ok := p.FunctionResponse["name"].(string); ok {
					if orig, found := restore[name]; found {
						p.FunctionResponse["name"] = orig
					}
				}
			}
		}
	}
}

// RestoreOutPartFunctionNames rewrites wire-truncated tool names in one encoded protocol part.
func RestoreOutPartFunctionNames(part map[string]any, restore map[string]string) {
	if part == nil || len(restore) == 0 {
		return
	}
	if fc, ok := part["functionCall"].(map[string]any); ok {
		if name, ok := fc["name"].(string); ok {
			if orig, found := restore[name]; found {
				fc["name"] = orig
			}
		}
	}
	if fr, ok := part["functionResponse"].(map[string]any); ok {
		if name, ok := fr["name"].(string); ok {
			if orig, found := restore[name]; found {
				fr["name"] = orig
			}
		}
	}
}

func setCompatSampling(gc, raw map[string]any) {
	if v, ok := asFloat(raw["temperature"]); ok {
		gc["temperature"] = v
	}
	if v, ok := asFloat(raw["top_p"]); ok {
		gc["topP"] = v
	}
}

func generationOverrides(req *GeminiRequest) map[string]any {
	gc := req.GenerationConfig
	out := map[string]any{}
	if gc == nil {
		applyReasoningEffort(out, req.ReasoningEffort)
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
	switch schema := pick(gc, "responseSchema", "response_schema", "responseJsonSchema", "response_json_schema").(type) {
	case map[string]any:
		out["response_schema"] = EncodeResponseSchema(schema, pickString(gc, "_response_schema_note"))
	case []any:
		out["response_schema"] = schema // native Gemini already-encoded schema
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
	if _, hasThinking := out["thinking_config"]; !hasThinking {
		effort := pickString(gc, "reasoningEffort", "reasoning_effort")
		if effort == "" {
			effort = req.ReasoningEffort
		}
		applyReasoningEffort(out, effort)
	}
	if modeldefs.IsTTSModel(req.Model) {
		if _, ok := out["response_modalities"]; !ok {
			out["response_modalities"] = []any{3}
		}
		if _, ok := out["speech_config"]; !ok {
			out["speech_config"] = []any{[]any{[]any{"Zephyr"}}}
		}
	}
	if mods, ok := out["response_modalities"].([]any); ok && len(mods) == 1 {
		if n, ok := asInt(mods[0]); ok && n == 3 {
			out["thinking_config"] = nil
			out["max_tokens"] = nil
		}
	}
	return out
}

func applyReasoningEffort(out map[string]any, effort string) {
	if level, ok := parseThinkingLevel(effort); ok {
		if level == 0 {
			out["thinking_config"] = []any{0}
		} else {
			out["thinking_config"] = []any{1, nil, nil, level}
		}
	}
}

func normalizeThinkingConfig(tc any) []any {
	if list := asList(tc); len(list) > 0 {
		return list
	}
	m := asMap(tc)
	if len(m) == 0 {
		return nil
	}
	rawLevel := pick(m, "thinkingLevel", "thinking_level", "level")
	level, levelSet := asInt(rawLevel)
	if !levelSet || level < 0 || level > 6 {
		level, levelSet = parseThinkingLevel(asString(rawLevel))
	}
	budget, hasBudget := asInt(pick(m, "thinkingBudget", "thinking_budget", "budget"))
	mode, modeSet := asInt(m["mode"])
	include, hasInclude := pick(m, "includeThoughts", "include_thoughts").(bool)
	if !levelSet && !hasBudget && !modeSet && !hasInclude {
		return nil
	}
	if !modeSet {
		mode = 1
		if hasInclude && !include {
			mode = 0
		}
	}

	// A lone zero budget disables thinking, but an explicit mode or
	// includeThoughts:true can keep the zero slot alongside that mode.
	budgetOnly := hasBudget && !modeSet && !levelSet && !hasInclude
	if level == 0 && budget == 0 && (levelSet || mode == 0 || budgetOnly) {
		return []any{0}
	}
	var budgetSlot any
	if hasBudget && budget >= 0 {
		budgetSlot = budget
	}
	if level > 0 {
		return []any{mode, budgetSlot, nil, level}
	}
	if budgetSlot != nil {
		return []any{mode, budgetSlot}
	}
	return []any{mode}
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

func extractSpeechVoice(vc map[string]any) string {
	if vc == nil {
		return ""
	}
	if pv := pickMap(vc, "prebuiltVoiceConfig", "prebuilt_voice_config"); pv != nil {
		if v := strings.TrimSpace(pickString(pv, "voiceName", "voice_name")); v != "" {
			return v
		}
	}
	return strings.TrimSpace(pickString(vc, "voice"))
}

func encodeSpeechConfig(speech map[string]any) []any {
	voice := extractSpeechVoice(pickMap(speech, "voiceConfig", "voice_config"))
	lang := strings.TrimSpace(pickString(speech, "languageCode", "language_code"))
	var speakers []any
	modeVal := 0
	if msc := pickMap(speech, "multiSpeakerVoiceConfig", "multi_speaker_voice_config"); msc != nil {
		if mode := pickString(msc, "mode"); mode != "" {
			if strings.EqualFold(mode, "CONVERSATIONAL") {
				modeVal = 2
			} else if strings.EqualFold(mode, "VERBATIM") {
				modeVal = 1
			}
		}
		for _, item := range pickList(msc, "speakerVoiceConfigs", "speaker_voice_configs") {
			sm := asMap(item)
			if sm == nil {
				continue
			}
			speaker := strings.TrimSpace(pickString(sm, "speaker"))
			voiceName := extractSpeechVoice(pickMap(sm, "voiceConfig", "voice_config"))
			if speaker != "" && voiceName != "" {
				speakers = append(speakers, []any{speaker, []any{[]any{voiceName}}})
			}
		}
	}
	var voiceWire, langWire, multiWire any
	if len(speakers) > 0 {
		multi := []any{nil, speakers}
		if modeVal != 0 {
			multi = append(multi, modeVal)
		}
		multiWire = multi
	} else {
		if voice == "" {
			voice = "Zephyr"
		}
		voiceWire = []any{[]any{voice}}
	}
	if lang != "" {
		langWire = lang
	}
	return wire.Compact([]any{voiceWire, langWire, multiWire}, -1)
}

// namedReasoningEffort returns the compatibility spelling and its wire level.
// An empty spelling is unknown, distinct from an explicit "none" (level 0).
func namedReasoningEffort(raw any) (string, int) {
	s, ok := raw.(string)
	if !ok {
		return "", 0
	}
	switch strings.ReplaceAll(strings.ToLower(strings.TrimSpace(s)), "-", "_") {
	case "low":
		return "low", 1
	case "medium":
		return "medium", 2
	case "high":
		return "high", 3
	case "minimal":
		return "minimal", 4
	case "very_high", "veryhigh":
		return "very_high", 5
	case "extra_high", "extrahigh", "max", "xhigh":
		return "xhigh", 6
	case "none", "off", "disabled":
		return "none", 0
	}
	return "", 0
}

func parseThinkingLevel(raw string) (int, bool) {
	if raw == "" {
		return 0, false
	}
	if word, level := namedReasoningEffort(raw); word != "" {
		return level, true
	}
	// Native thinking levels also accept numeric strings; effort names don't.
	if n, err := strconv.Atoi(strings.TrimSpace(raw)); err == nil && n >= 0 && n <= 6 {
		return n, true
	}
	return 0, false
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
