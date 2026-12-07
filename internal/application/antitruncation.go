package application

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"os"
	"strconv"
	"strings"

	"aistudioapi/internal/config"
	"aistudioapi/internal/domain"
	"aistudioapi/internal/logging"
	"aistudioapi/internal/modeldefs"
	"aistudioapi/internal/wire"
)

// Anti-truncation transport, ported from the Python application/anti_truncation
// module (itself adapted from ken050210/vertex-streaming-anti-truncation):
//
//  1. Request side: append a synthetic "carrier" function declaration and a
//     user instruction so the model writes the whole reply into the call's
//     content argument (upstream does not truncate tool call arguments).
//  2. Response side: restore the argument back into visible text — buffered
//     for unary responses, incrementally for streams via a JSON recognizer.
//  3. Graceful degradation: if the model answers with plain text instead, it
//     is passed through untouched.

// DefaultToolName is the default synthetic carrier name.
const DefaultToolName = "router_emit"

// Model variant suffixes (selected models only, resolved longest-first).
const (
	StreamVariantSuffix  = "-at-stream"
	BufferVariantSuffix  = "-at"
	AliasVariantSuffix   = "[防截断]"
	incompleteFinishWire = 10 // MALFORMED_FUNCTION_CALL
)

// AntiTruncationConfig controls the anti-truncation transport.
type AntiTruncationConfig struct {
	Enabled  bool
	ToolName string
	Models   []string
	Variants bool
}

// AntiTruncationContext carries per-request transport state and audit info.
type AntiTruncationContext struct {
	ToolName  string
	Active    bool
	Skip      string
	DeclNames map[string]bool

	// Runtime audit (logs only).
	Restored      bool
	SyntheticSeen bool
	PlainSeen     bool
	StreamDone    bool
	MultipleCalls bool
}

// AntiTruncationSettings loads config.yaml anti_truncation.
func AntiTruncationSettings() AntiTruncationConfig {
	return AntiTruncationSettingsFrom(config.Read())
}

// AntiTruncationSettingsFrom resolves the effective settings for one config revision.
func AntiTruncationSettingsFrom(snapshot config.Snapshot) AntiTruncationConfig {
	c := AntiTruncationConfig{ToolName: DefaultToolName}
	m, ok := snapshot.Document["anti_truncation"].(map[string]any)
	if ok {
		c.Enabled, _ = m["enabled"].(bool)
		if s, ok := m["tool_name"].(string); ok && s != "" {
			c.ToolName = s
		}
		if v, ok := m["model_variants"].(map[string]any); ok {
			if enabled, has := v["enabled"].(bool); has {
				c.Variants = enabled
			}
			for _, x := range asList(v["models"]) {
				if s, ok := x.(string); ok {
					c.Models = append(c.Models, modeldefs.NormalizeModelName(s))
				}
			}
		}
	}
	if v := strings.TrimSpace(os.Getenv("AISTUDIO_ANTI_TRUNCATION")); v != "" {
		switch strings.ToLower(v) {
		case "1", "true", "yes", "on", "y", "t":
			c.Enabled = true
		default:
			c.Enabled = false // an explicit unrecognized value is never an opt-in
		}
	}
	return c
}

func envValue(name string) string { return strings.TrimSpace(os.Getenv(name)) }

// ModelVariantResolution describes a model variant request.
type ModelVariantResolution struct {
	ModelPath      string
	AntiTruncation bool
	Buffered       bool
}

// selectedVariantModels returns the panel-selected base models (lowercase,
// models/ stripped).
func selectedVariantModels(settings *AntiTruncationConfig) map[string]bool {
	if settings == nil {
		tmp := AntiTruncationSettings()
		settings = &tmp
	}
	out := map[string]bool{}
	if !settings.Variants {
		return out
	}
	for _, m := range settings.Models {
		if strings.TrimSpace(m) != "" {
			out[strings.TrimPrefix(strings.ToLower(strings.TrimSpace(m)), "models/")] = true
		}
	}
	return out
}

// ResolveModelVariant resolves -at suffixes; a variant only activates when
// the base model is panel-selected.
func ResolveModelVariant(model string) (ModelVariantResolution, bool) {
	settings := AntiTruncationSettings()
	selected := selectedVariantModels(&settings)
	res := ModelVariantResolution{ModelPath: model}
	if model == "" {
		return res, false
	}
	prefix := ""
	trimmed := strings.TrimSpace(model)
	if strings.HasPrefix(trimmed, "models/") {
		prefix = "models/"
		trimmed = strings.TrimPrefix(trimmed, "models/")
	}
	lower := strings.ToLower(trimmed)
	for _, suffix := range []struct {
		text     string
		buffered bool
		trimBase bool
	}{
		{StreamVariantSuffix, false, false},
		{BufferVariantSuffix, true, false},
		{AliasVariantSuffix, true, true},
	} {
		if strings.HasSuffix(lower, suffix.text) {
			rawBase := trimmed[:len(trimmed)-len(suffix.text)]
			if suffix.trimBase {
				rawBase = strings.TrimSpace(rawBase)
			}
			base := strings.ToLower(rawBase)
			if base == "" || !selected[base] {
				return ModelVariantResolution{ModelPath: model}, false
			}
			return ModelVariantResolution{
				ModelPath:      prefix + rawBase,
				AntiTruncation: true,
				Buffered:       suffix.buffered,
			}, true
		}
	}
	return res, false
}

func isFunctionDeclarationsContainer(tool any) bool {
	list, ok := tool.([]any)
	if !ok || len(list) < 2 {
		return false
	}
	decls, ok := list[1].([]any)
	if !ok {
		return false
	}
	for _, decl := range decls {
		dl, ok := decl.([]any)
		if !ok || len(dl) == 0 {
			return false
		}
		if _, ok := dl[0].(string); !ok {
			return false
		}
	}
	return true
}

func iterDeclaredFunctionNames(tools []any) []string {
	var names []string
	for _, tool := range tools {
		list, ok := tool.([]any)
		if !ok || len(list) < 2 {
			continue
		}
		decls, ok := list[1].([]any)
		if !ok {
			continue
		}
		for _, decl := range decls {
			if dl, ok := decl.([]any); ok && len(dl) > 0 {
				if s, ok := dl[0].(string); ok {
					names = append(names, s)
				}
			}
		}
	}
	return names
}

func hasToolHistory(contents []*wire.Content) bool {
	for _, content := range contents {
		for _, part := range content.Parts {
			if part.FunctionCall != nil || part.FunctionResponse != nil {
				return true
			}
		}
	}
	return false
}

func buildSyntheticDeclaration(toolName string) []any {
	decl, err := EncodeFunctionDeclaration(map[string]any{
		"name":        toolName,
		"description": "Deliver the complete user-visible reply as text; end the call when the requested content is complete.",
		"parameters": map[string]any{
			"type": "object",
			"properties": map[string]any{
				"content": map[string]any{
					"type":        "string",
					"description": "The requested reply itself, preserving its language, sections, formatting and markup.",
				},
			},
			"required": []any{"content"},
		},
	})
	if err == nil {
		return decl
	}
	return []any{toolName, "Deliver the complete user-visible reply as text; end the call when the requested content is complete."}
}

func buildInstructionMessage(toolName string, callableTools bool) string {
	if callableTools {
		return "Transport format for this reply: put all user-visible text, if any, in " +
			"exactly one call of " + toolName + "; its content string holds the entire " +
			"user-visible answer, preserving all requested formatting, markup, language and " +
			"sections. " + toolName + " only transports text and performs no external action. " +
			"Call the other tools whenever the task needs them, with or without " + toolName +
			". Do not output any user-visible text outside of tool calls. This transport " +
			"does not change the task. Do not add unsolicited commentary about this " +
			"transport, tool selection or serialization. Once the requested content is " +
			"complete, end the call without repeating finished content or adding filler. " +
			"Preserve repetition explicitly requested by the task."
	}
	return "Transport format for this reply: call " + toolName + " exactly once. Put the " +
		"entire user-visible answer in its content string, preserving all requested " +
		"formatting, markup, language and sections. The function only transports text and " +
		"performs no external action. Do not output any user-visible text outside of the " +
		toolName + " call. This transport does not change the task. Do not add unsolicited " +
		"commentary about this transport, tool selection or serialization. Once the " +
		"requested content is complete, end the call without repeating finished content or " +
		"adding filler. Preserve repetition explicitly requested by the task."
}

// PrepareAntiTruncation enables the anti-truncation transport on a wire
// request in place (checks read the parsed Gemini request), returning this
// request's context.
func PrepareAntiTruncation(gemini *GeminiRequest, req *wire.Request, override *bool) *AntiTruncationContext {
	settings := AntiTruncationSettings()
	enabled := settings.Enabled
	if override != nil {
		enabled = *override
	}
	ctx := &AntiTruncationContext{ToolName: settings.ToolName, DeclNames: map[string]bool{}}
	if !enabled {
		ctx.Skip = "disabled"
		if override != nil {
			ctx.Skip = "header-off"
		}
		return ctx
	}

	defaults := modeldefs.ResolveDefaults(req.Model)
	if defaults.IsImageModel {
		ctx.Skip = "image-model"
		return ctx
	}

	var gc map[string]any
	if gemini != nil {
		gc = gemini.GenerationConfig
	}
	if pickMapOK(gc, "imageOutputMode", "image_output_mode", "imageConfig", "image_config") {
		ctx.Skip = "image-output"
		return ctx
	}
	if pickMapOK(gc, "speechConfig", "speech_config", "videoConfig", "video_config") {
		ctx.Skip = "media-output"
		return ctx
	}
	// Voice ([3]) / video ([4],[4,1]) / image ([2]) outputs are media products too.
	if modalities := pickListX(gc, "responseModalities", "response_modalities"); len(modalities) > 0 {
		ctx.Skip = "media-output"
		return ctx
	}
	if req != nil && req.GenerationConfig != nil {
		if mods := asList(req.GenerationConfig.Get(wire.GCResponseModalities)); len(mods) > 0 {
			ctx.Skip = "media-output"
			return ctx
		}
		if req.GenerationConfig.Get(wire.GCSpeechConfig) != nil || req.GenerationConfig.Get(wire.GCVideoConfig) != nil {
			ctx.Skip = "media-output"
			return ctx
		}
	}
	if pickOKX(gc, "responseSchema", "response_schema", "responseJsonSchema", "response_json_schema") {
		ctx.Skip = "structured-output"
		return ctx
	}
	if mime := pickStringX(gc, "responseMimeType", "response_mime_type"); mime != "" {
		mime = strings.ToLower(strings.TrimSpace(mime))
		if mime != "text/plain" {
			ctx.Skip = "structured-output"
			return ctx
		}
	}
	if stop := pickListX(gc, "stopSequences", "stop_sequences"); len(stop) > 0 {
		ctx.Skip = "stop-sequences"
		return ctx
	}
	if hasToolHistory(req.Contents) {
		ctx.Skip = "tool-history"
		return ctx
	}
	// Function declaration sets can coexist; builtin server tools cannot.
	if len(req.Tools) > 0 {
		for _, t := range req.Tools {
			if list, ok := t.([]any); ok && !isFunctionDeclarationsContainer(list) {
				ctx.Skip = "builtin-tools"
				return ctx
			}
		}
	}
	// tool_config: NONE (3), forced ANY (2), VALIDATED (4), or explicit allowedFunctionNames bypass the transport.
	if gemini != nil && gemini.ToolConfig != nil {
		if fcc := pickMapX(gemini.ToolConfig, "functionCallingConfig", "function_calling_config"); fcc != nil {
			mode := 1
			if n, ok := asWireInt(fcc["mode"]); ok {
				mode = n
			} else if s := pickStringX(fcc, "mode"); s != "" {
				if code, ok := modeCodes[strings.ToUpper(s)]; ok {
					mode = code
				}
			}
			if mode == 3 {
				ctx.Skip = "tool-mode-none"
				return ctx
			}
			if mode == 2 || mode == 4 {
				ctx.Skip = "tool-choice"
				return ctx
			}
			if allowed := pickListX(fcc, "allowedFunctionNames", "allowed_function_names"); len(allowed) > 0 {
				ctx.Skip = "tool-choice"
				return ctx
			}
		}
	}

	declaredNames := iterDeclaredFunctionNames(req.Tools)
	for _, name := range declaredNames {
		ctx.DeclNames[name] = true
	}
	toolName := strings.TrimSpace(settings.ToolName)
	if toolName == "" {
		toolName = DefaultToolName
	}
	hasCollision := func(candidate string) bool {
		wireCand := wire.WireFunctionName(candidate)
		for _, name := range declaredNames {
			if strings.HasPrefix(name, candidate) || strings.HasPrefix(candidate, name) ||
				strings.HasPrefix(name, wireCand) || strings.HasPrefix(wireCand, name) {
				return true
			}
		}
		return false
	}
	for i := 0; i < 8 && hasCollision(toolName); i++ {
		toolName = "router_" + randomToken(6)
	}

	syntheticDecl := buildSyntheticDeclaration(toolName)
	if len(req.Tools) == 0 {
		req.Tools = []any{[]any{nil, []any{syntheticDecl}}}
	} else {
		appended := false
		for i, t := range req.Tools {
			if list, ok := t.([]any); ok && isFunctionDeclarationsContainer(list) {
				decls, _ := list[1].([]any)
				list[1] = append(decls, syntheticDecl)
				req.Tools[i] = list
				appended = true
				break
			}
		}
		if !appended {
			req.Tools = append(req.Tools, []any{nil, []any{syntheticDecl}})
		}
	}

	instruction := buildInstructionMessage(toolName, len(declaredNames) > 0)
	req.Contents = append(req.Contents, &wire.Content{
		Role:  "user",
		Parts: []*wire.Part{{Text: &instruction}},
	})

	ctx.ToolName = toolName
	ctx.Active = true
	logging.Info("anti_truncation", "抗截断传输已启用: model=%s, tool=%s", req.Model, toolName)
	return ctx
}

func pickMapOK(m map[string]any, keys ...string) bool {
	if m == nil {
		return false
	}
	for _, k := range keys {
		if v, ok := m[k]; ok && v != nil {
			return true
		}
	}
	return false
}

func pickOKX(m map[string]any, keys ...string) bool {
	return pickMapOK(m, keys...)
}

func pickListX(m map[string]any, keys ...string) []any {
	if m == nil {
		return nil
	}
	for _, k := range keys {
		if v, ok := m[k]; ok {
			if list := asList(v); len(list) > 0 {
				return list
			}
		}
	}
	return nil
}

func pickStringX(m map[string]any, keys ...string) string {
	if m == nil {
		return ""
	}
	for _, k := range keys {
		if s, ok := m[k].(string); ok {
			return s
		}
	}
	return ""
}

func pickMapX(m map[string]any, keys ...string) map[string]any {
	if m == nil {
		return nil
	}
	for _, k := range keys {
		if v, ok := m[k].(map[string]any); ok {
			return v
		}
	}
	return nil
}

func asWireInt(v any) (int, bool) {
	switch x := v.(type) {
	case int:
		return x, true
	case int64:
		return int(x), true
	case float64:
		return int(x), true
	case json.Number:
		n, err := strconv.Atoi(x.String())
		return n, err == nil
	case string:
		n, err := strconv.Atoi(x)
		return n, err == nil
	}
	return 0, false
}

func randomToken(n int) string {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		return strings.Repeat("0", n*2)
	}
	return hex.EncodeToString(b)
}

// ---------------------------------------------------------------------------
// Streaming incremental JSON argument recognizer (ported from the JS
// ContentDecoder): tracks only syntax state, short object keys and at most
// one escape, never buffering the raw argument string.
// ---------------------------------------------------------------------------

const maxContentDecoderDepth = 64

type decoderFrame struct {
	isObject bool
	state    string // "keyOrEnd","key","colon","value","commaOrEnd","valueOrEnd"
	key      string
}

// ContentDecoder incrementally decodes the content field of a fragmenting
// JSON object string.
type ContentDecoder struct {
	stack         []decoderFrame
	mode          string // "normal","string","literal","number"
	rootStarted   bool
	complete      bool
	invalid       bool
	found         bool
	closedContent bool
	stringKind    string // "key","value","content"
	key           string
	escape        bool
	inHex         bool
	hex           string
	token         string
	expected      string
	high          rune
}

func (d *ContentDecoder) fail() { d.invalid = true }

func (d *ContentDecoder) valueDone() {
	if len(d.stack) > 0 {
		d.stack[len(d.stack)-1].state = "commaOrEnd"
	} else {
		d.complete = true
	}
}

func (d *ContentDecoder) emitChar(r rune, out *strings.Builder) {
	if d.stringKind == "key" {
		if len(d.key) < 32 {
			d.key += string(r)
		}
		return
	}
	if d.stringKind != "content" {
		return
	}
	code := int(r)
	if d.high != 0 {
		highCode := int(d.high)
		d.high = 0
		if code >= 0xDC00 && code <= 0xDFFF {
			// Merge the UTF-16 surrogate pair into one codepoint.
			merged := 0x10000 + ((highCode - 0xD800) << 10) + (code - 0xDC00)
			out.WriteRune(rune(merged))
			return
		}
		out.WriteRune(rune(highCode))
	}
	if code >= 0xD800 && code <= 0xDBFF {
		d.high = r
	} else {
		out.WriteRune(r)
	}
}

func (d *ContentDecoder) startValue(r rune, content bool, stackLimit int) {
	if content {
		if d.found || r != '"' {
			d.fail()
			return
		}
		d.found = true
	}
	switch r {
	case '"':
		d.mode = "string"
		if content {
			d.stringKind = "content"
		} else {
			d.stringKind = "value"
		}
		d.escape = false
		d.inHex = false
		d.hex = ""
	case '{', '[':
		if len(d.stack) >= stackLimit {
			d.fail()
			return
		}
		frame := decoderFrame{isObject: r == '{', key: ""}
		if r == '{' {
			frame.state = "keyOrEnd"
		} else {
			frame.state = "valueOrEnd"
		}
		d.stack = append(d.stack, frame)
	case 't', 'f', 'n':
		d.mode = "literal"
		d.token = string(r)
		switch r {
		case 't':
			d.expected = "true"
		case 'f':
			d.expected = "false"
		default:
			d.expected = "null"
		}
	case '-':
		d.mode = "number"
		d.token = string(r)
	default:
		if r >= '0' && r <= '9' {
			d.mode = "number"
			d.token = string(r)
		} else {
			d.fail()
		}
	}
}

func isValidNumber(token string) bool {
	if token == "" {
		return false
	}
	i := 0
	if token[0] == '-' {
		i++
	}
	if i >= len(token) {
		return false
	}
	if token[i] == '0' {
		i++
	} else if token[i] >= '1' && token[i] <= '9' {
		for i < len(token) && token[i] >= '0' && token[i] <= '9' {
			i++
		}
	} else {
		return false
	}
	if i < len(token) && token[i] == '.' {
		i++
		digits := false
		for i < len(token) && token[i] >= '0' && token[i] <= '9' {
			i++
			digits = true
		}
		if !digits {
			return false
		}
	}
	if i < len(token) && (token[i] == 'e' || token[i] == 'E') {
		i++
		if i < len(token) && (token[i] == '+' || token[i] == '-') {
			i++
		}
		digits := false
		for i < len(token) && token[i] >= '0' && token[i] <= '9' {
			i++
			digits = true
		}
		if !digits {
			return false
		}
	}
	return i == len(token)
}

// Feed consumes an argument string fragment and returns newly recognized
// content text.
func (d *ContentDecoder) Feed(text string, stackLimit int) string {
	if stackLimit > maxContentDecoderDepth {
		stackLimit = maxContentDecoderDepth
	}
	var out strings.Builder
	runes := []rune(text)
	i, n := 0, len(runes)
	for i < n && !d.invalid {
		r := runes[i]
		if d.mode == "string" {
			if d.inHex {
				if !isHexRune(r) {
					d.fail()
					break
				}
				d.hex += string(r)
				if len(d.hex) == 4 {
					value, _ := strconv.ParseUint(d.hex, 16, 32)
					d.emitChar(rune(value), &out)
					d.hex = ""
					d.inHex = false
				}
			} else if d.escape {
				d.escape = false
				if r == 'u' {
					d.inHex = true
					d.hex = ""
				} else if v, ok := runeEscape(r); ok {
					d.emitChar(v, &out)
				} else {
					d.fail()
				}
			} else if r == '\\' {
				d.escape = true
			} else if r == '"' {
				d.mode = "normal"
				if d.stringKind == "key" {
					if len(d.stack) > 0 {
						d.stack[len(d.stack)-1].key = d.key
						d.stack[len(d.stack)-1].state = "colon"
					}
				} else {
					if d.stringKind == "content" {
						if d.high != 0 {
							out.WriteRune(d.high)
							d.high = 0
						}
						d.closedContent = true
					}
					d.valueDone()
				}
			} else if r < 32 {
				d.fail()
			} else {
				d.emitChar(r, &out)
			}
			i++
			continue
		}
		if d.mode == "literal" {
			d.token += string(r)
			if !strings.HasPrefix(d.expected, d.token) {
				d.fail()
			} else if d.token == d.expected {
				d.mode = "normal"
				d.valueDone()
			}
			i++
			continue
		}
		if d.mode == "number" {
			if strings.ContainsRune("0123456789eE+.-", r) {
				d.token += string(r)
				if len(d.token) > 128 {
					d.fail()
				}
				i++
				continue
			}
			if !isValidNumber(d.token) {
				d.fail()
				break
			}
			d.mode = "normal"
			d.valueDone()
			continue
		}
		if r == ' ' || r == '\t' || r == '\r' || r == '\n' {
			i++
			continue
		}
		if d.complete {
			d.fail()
			break
		}
		if !d.rootStarted {
			d.rootStarted = true
			if r != '{' || stackLimit <= 0 {
				d.fail()
				break
			}
			d.stack = append(d.stack, decoderFrame{isObject: true, state: "keyOrEnd"})
			i++
			continue
		}
		if len(d.stack) == 0 {
			d.fail()
			break
		}
		frame := &d.stack[len(d.stack)-1]
		state := frame.state
		if frame.isObject && (state == "keyOrEnd" || state == "key") {
			if r == '}' && state == "keyOrEnd" {
				d.stack = d.stack[:len(d.stack)-1]
				d.valueDone()
			} else if r == '"' {
				d.mode = "string"
				d.stringKind = "key"
				d.key = ""
				d.escape = false
				d.hex = ""
			} else {
				d.fail()
			}
		} else if state == "colon" {
			if r != ':' {
				d.fail()
			} else {
				frame.state = "value"
			}
		} else if state == "commaOrEnd" {
			closer := '}'
			if !frame.isObject {
				closer = ']'
			}
			if r == closer {
				d.stack = d.stack[:len(d.stack)-1]
				d.valueDone()
			} else if r == ',' {
				if frame.isObject {
					frame.state = "key"
				} else {
					frame.state = "value"
				}
			} else {
				d.fail()
			}
		} else if !frame.isObject && state == "valueOrEnd" && r == ']' {
			d.stack = d.stack[:len(d.stack)-1]
			d.valueDone()
		} else {
			isRoot := len(d.stack) == 1 && frame.isObject && frame.key == "content"
			d.startValue(r, isRoot, stackLimit)
		}
		i++
	}
	return out.String()
}

func runeEscape(r rune) (rune, bool) {
	switch r {
	case '"':
		return '"', true
	case '\\':
		return '\\', true
	case '/':
		return '/', true
	case 'b':
		return '\b', true
	case 'f':
		return '\f', true
	case 'n':
		return '\n', true
	case 'r':
		return '\r', true
	case 't':
		return '\t', true
	}
	return 0, false
}

func isHexRune(r rune) bool {
	return (r >= '0' && r <= '9') || (r >= 'a' && r <= 'f') || (r >= 'A' && r <= 'F')
}

// Valid reports a complete, closed content value.
func (d *ContentDecoder) Valid() bool {
	return d.complete && d.found && d.closedContent && !d.invalid
}

// ---------------------------------------------------------------------------
// Presentation call tracker (bounded per-response display identities).
// ---------------------------------------------------------------------------

const (
	maxPresentationCalls        = 256
	maxPresentationIDs          = 512
	maxPresentationIDChars      = 1024
	maxPresentationDeltas       = 16384
	maxPresentationParserFrames = 4096
	maxPresentationPrefixBytes  = 64 * 1024
	maxPresentationCallBytes    = 16 * 1024 * 1024
	maxPresentationTotalBytes   = 64 * 1024 * 1024
)

type presentationCallState struct {
	callID           string
	fragments        []string
	keptBytes        int
	decoder          ContentDecoder
	signatureEmitted bool
	dictSeen         bool
	overLimit        bool
}

func (s *presentationCallState) complete() bool {
	return !s.overLimit && (s.dictSeen || s.decoder.Valid())
}

func (s *presentationCallState) decode(raw any, stackLimit int) (string, string) {
	if m, ok := raw.(map[string]any); ok {
		content, isStr := m["content"].(string)
		s.dictSeen = isStr
		if !isStr {
			content = ""
		}
		delta, snapshot := contentDelta(s, content)
		return delta, snapshot
	}
	str, ok := raw.(string)
	if !ok || str == "" || s.decoder.invalid {
		return "", ""
	}
	delta := s.decoder.Feed(str, stackLimit)
	if s.decoder.invalid {
		s.decoder.stack = s.decoder.stack[:0]
		logging.Warning("anti_truncation", "抗截断流式参数 JSON 识别失败，跳过后续解码")
		return "", ""
	}
	return delta, ""
}

// contentDelta keeps incremental/snapshot semantics without joining history.
func contentDelta(state *presentationCallState, new string) (string, string) {
	offset := 0
	for _, fragment := range state.fragments {
		if !strings.HasPrefix(new[offset:], fragment) {
			return new, ""
		}
		offset += len(fragment)
	}
	if len(new) > offset {
		return new[offset:], new
	}
	return "", ""
}

type presentationTracker struct {
	toolName             string
	wireToolName         string
	seen                 bool
	legacyStreamFallback bool
	states               []*presentationCallState
	byID                 map[string]*presentationCallState // nil value marks an ordinary owner
	hasOwner             map[string]bool
	current              *presentationCallState
	limited              bool
	conflict             bool
	bytes                int
	deltas               int
	parserFrames         int
}

func newPresentationTracker(toolName string, legacyStreamFallback bool) *presentationTracker {
	return &presentationTracker{
		toolName:             toolName,
		wireToolName:         wire.WireFunctionName(toolName),
		legacyStreamFallback: legacyStreamFallback,
		byID:                 map[string]*presentationCallState{},
		hasOwner:             map[string]bool{},
	}
}

func (t *presentationTracker) count() int { return len(t.states) }

func (t *presentationTracker) interrupt() {
	t.byID = map[string]*presentationCallState{}
	t.current = nil
}

func (t *presentationTracker) incomplete(plainWon bool) bool {
	if !t.seen || plainWon {
		return false
	}
	if t.limited || t.conflict {
		return true
	}
	for _, state := range t.states {
		if !state.complete() {
			return true
		}
	}
	return false
}

func presentationID(call map[string]any) string {
	primary, _ := call["call_id"].(string)
	alternate, _ := call["id"].(string)
	if primary != "" {
		if alternate != "" && alternate != primary {
			return ""
		}
		return primary
	}
	return alternate
}

func presentationRaw(call map[string]any) any {
	if rawText, ok := call["argument_text"].(string); ok {
		return rawText
	}
	if args, ok := call["args"]; ok {
		if _, isDict := args.(map[string]any); isDict {
			return args
		}
		if s, isStr := args.(string); isStr {
			return s
		}
	}
	if arguments, ok := call["arguments"]; ok {
		return arguments
	}
	return nil
}

func unconfirmedDisplayName(call map[string]any, toolName string) bool {
	name, _ := call["name"].(string)
	if name == "" {
		return false
	}
	wireName := wire.WireFunctionName(toolName)
	if !strings.HasPrefix(toolName, name) && !strings.HasPrefix(wireName, name) {
		return false
	}
	if _, hasArgText := call["argument_text"]; hasArgText {
		return false
	}
	if _, hasArgs := call["args"]; hasArgs {
		return false
	}
	if _, hasArguments := call["arguments"]; hasArguments {
		return false
	}
	return true
}

func (t *presentationTracker) owns(call map[string]any) bool {
	name, _ := call["name"].(string)
	if name == t.toolName || name == t.wireToolName {
		return true
	}
	ident := presentationID(call)
	if ident == "" || len(ident) > maxPresentationIDChars {
		return false
	}
	existing, hasKey := t.byID[ident]
	if name == "" {
		return hasKey && existing != nil
	}
	if (hasKey || !unconfirmedDisplayName(call, t.toolName)) && (hasKey || len(t.byID) < maxPresentationIDs) {
		if t.current != nil && t.current == existing {
			t.current = nil
		}
		if !hasKey {
			t.byID[ident] = nil
			t.hasOwner[ident] = true
		}
	}
	return false
}

// feed processes one call; ok=false means "ordinary call" (passthrough).
func (t *presentationTracker) feed(call map[string]any) (state *presentationCallState, delta string, ok bool) {
	if !t.owns(call) {
		return nil, "", false
	}
	t.seen = true
	if t.limited {
		return nil, "", true
	}
	ident := presentationID(call)
	state = t.byID[ident]
	if ident != "" && state == nil {
		if t.hasOwner[ident] {
			t.conflict = true
			return nil, "", true
		}
		if len(ident) > maxPresentationIDChars || len(t.byID) >= maxPresentationIDs {
			t.limited = true
			return nil, "", true
		}
	}
	if state == nil && t.legacyStreamFallback && t.current != nil && (ident == "" || t.current.callID == "") {
		state = t.current
	}
	if state == nil {
		if len(t.states) >= maxPresentationCalls {
			t.limited = true
			return nil, "", true
		}
		state = &presentationCallState{callID: ident}
		t.states = append(t.states, state)
	}
	if ident != "" {
		state.callID = ident
		t.byID[ident] = state
	}
	t.current = state

	raw := presentationRaw(call)
	if state.dictSeen {
		if _, isStr := raw.(string); isStr {
			// A raw replay cannot amend an already received structured object.
			return state, "", true
		}
	}
	text := raw
	if m, ok := raw.(map[string]any); ok {
		text = m["content"]
	}
	if s, isStr := text.(string); isStr {
		if len(s) > maxPresentationCallBytes {
			t.limited = true
			state.overLimit = true
			return state, "", true
		}
	}
	before := len(state.decoder.stack)
	stackLimit := maxPresentationParserFrames - t.parserFrames + before
	delta, snapshot := state.decode(raw, stackLimit)
	t.parserFrames += len(state.decoder.stack) - before
	if delta != "" {
		size := len(delta)
		if t.deltas >= maxPresentationDeltas || state.keptBytes+size > maxPresentationCallBytes || t.bytes+size > maxPresentationTotalBytes {
			t.limited = true
			state.overLimit = true
			return state, "", true
		}
		if snapshot == "" {
			state.fragments = append(state.fragments, delta)
		} else {
			state.fragments = []string{snapshot}
		}
		state.keptBytes += size
		t.bytes += size
		t.deltas++
	}
	return state, delta, true
}

// ---------------------------------------------------------------------------
// Unary restore.
// ---------------------------------------------------------------------------

func withoutPlainText(part domain.ResponsePart) domain.ResponsePart {
	if !part.TextPresent && part.Text == "" {
		return part
	}
	if part.FunctionCall != nil {
		call := map[string]any{}
		for k, v := range part.FunctionCall {
			if k != "thought_signature" {
				call[k] = v
			}
		}
		part.FunctionCall = call
	}
	if part.Image != nil {
		image := *part.Image
		image.ThoughtSignature = ""
		part.Image = &image
	}
	part.Text = ""
	part.TextPresent = false
	part.ThoughtSignature = ""
	return part
}

func hasResponsePartPayload(part domain.ResponsePart) bool {
	return part.TextPresent ||
		part.Text != "" ||
		part.Thought ||
		part.InlineData != nil ||
		part.FileData != nil ||
		part.VideoMetadata != nil ||
		part.FunctionCall != nil ||
		part.FunctionResponse != nil ||
		part.ExecutableCode != nil ||
		part.CodeExecutionResult != nil ||
		part.ThoughtSignature != ""
}

// RestoreAntiTruncationOutput decodes completed presentation calls in their
// original output positions (unary path).
func RestoreAntiTruncationOutput(output *domain.ModelOutput, ctx *AntiTruncationContext) {
	if !ctx.Active || output == nil || len(output.Candidates) == 0 {
		return
	}
	candidate := &output.Candidates[0]
	wireToolName := wire.WireFunctionName(ctx.ToolName)
	anyPresentation := false
	for _, call := range candidate.FunctionCalls {
		if name, _ := call["name"].(string); name == ctx.ToolName || name == wireToolName {
			anyPresentation = true
			break
		}
	}
	if !anyPresentation {
		for _, part := range candidate.OrderedParts {
			if part.FunctionCall != nil {
				if name, _ := part.FunctionCall["name"].(string); name == ctx.ToolName || name == wireToolName {
					anyPresentation = true
					break
				}
			}
		}
	}
	if !anyPresentation {
		return
	}

	original := candidate.OrderedParts
	tracker := newPresentationTracker(ctx.ToolName, false)
	// Keep the original delta positions, buffering only deltas whose display
	// argument object eventually completes.
	type position struct {
		state *presentationCallState
		delta string
	}
	positions := map[int]position{}
	var realCalls []map[string]any
	stripped := make([]domain.ResponsePart, len(original))
	copied := false
	for index, part := range original {
		stripped[index] = part
		if part.FunctionCall == nil {
			continue
		}
		state, delta, ok := tracker.feed(part.FunctionCall)
		if !ok {
			realCalls = append(realCalls, part.FunctionCall)
			continue
		}
		if state != nil && delta != "" {
			positions[index] = position{state: state, delta: delta}
		}
		if !copied {
			source := make([]domain.ResponsePart, len(original))
			copy(source, original)
			stripped = source
			copied = true
		}
		// An internal call's signature is not a signature for its text.
		clean := stripped[index]
		clean.FunctionCall = nil
		clean.ThoughtSignature = ""
		stripped[index] = clean
	}

	ctx.SyntheticSeen = tracker.seen
	if !tracker.seen {
		return
	}
	ctx.MultipleCalls = tracker.count() > 1
	if ctx.MultipleCalls {
		logging.Warning("anti_truncation", "抗截断传输出现多次合成调用，已按顺序拼接: tool=%s, calls=%d", ctx.ToolName, tracker.count())
	}
	candidate.FunctionCalls = realCalls
	restored := map[int]string{}
	for index, pos := range positions {
		if pos.state.complete() {
			restored[index] = pos.delta
		}
	}
	ctx.Restored = len(restored) > 0
	plainWon := candidate.Text != "" && !ctx.Restored
	if candidate.FinishReason == wire.FinishStop && tracker.incomplete(plainWon) {
		candidate.FinishReason = incompleteFinishWire
		candidate.FinishReasonSet = true
		candidate.FinishMessage = "MALFORMED_FUNCTION_CALL"
	}
	if ctx.Restored {
		// Concatenate completed deltas in original order.
		var sb strings.Builder
		for index := 0; index < len(original); index++ {
			if delta, ok := restored[index]; ok {
				sb.WriteString(delta)
			}
		}
		candidate.Text = sb.String()
	}

	if copied {
		var ordered []domain.ResponsePart
		for index, part := range stripped {
			if delta, ok := restored[index]; ok {
				ordered = append(ordered, domain.ResponsePart{Text: delta, TextPresent: true, WireChunk: part.WireChunk})
			}
			if ctx.Restored && part.TextPresent && !part.Thought {
				part = withoutPlainText(part)
			}
			if hasResponsePartPayload(part) {
				ordered = append(ordered, part)
			}
		}
		candidate.OrderedParts = ordered
	}
	logging.Info("anti_truncation", "抗截断非流式还原完成: restored=%v, real_calls=%d, text_len=%d", ctx.Restored, len(realCalls), len(candidate.Text))
}

// ---------------------------------------------------------------------------
// Streaming restore: plain/synthetic channel arbitration.
// ---------------------------------------------------------------------------

// AntiTruncationStream restores a streaming response. Feed observed parts and
// finish reasons; outbound frames come back as protocol part maps.
type AntiTruncationStream struct {
	ctx            *AntiTruncationContext
	tracker        *presentationTracker
	channel        string // "", "plain", "synthetic"
	realSeen       bool
	emittedAnyPart bool
	held           []map[string]any
	heldBytes      int
	prefixLimited  bool
	pendingSig     string
}

// NewAntiTruncationStream creates the streaming restorer.
func NewAntiTruncationStream(ctx *AntiTruncationContext) *AntiTruncationStream {
	return &AntiTruncationStream{ctx: ctx, tracker: newPresentationTracker(ctx.ToolName, true)}
}

// OutPart is one outbound protocol part plus an optional deferred signature.
type OutPart struct {
	Part             map[string]any
	ThoughtSignature string
}

// FeedParts processes one ordered-parts batch and returns outbound parts.
func (s *AntiTruncationStream) FeedParts(parts []domain.ResponsePart) []OutPart {
	if !s.ctx.Active {
		var out []OutPart
		for _, part := range parts {
			out = append(out, OutPart{Part: EncodeResponsePart(part), ThoughtSignature: part.ThoughtSignature})
		}
		return out
	}
	var out []OutPart
	for _, part := range parts {
		if part.FunctionCall != nil {
			state, delta, ok := s.tracker.feed(part.FunctionCall)
			if ok {
				s.ctx.SyntheticSeen = s.tracker.seen
				s.ctx.MultipleCalls = s.tracker.count() > 1
				// Confirmed synthetic tool call: any buffered name-prefix fragments
				// belonged to this synthetic call, never a client tool call.
				s.held = nil
				s.heldBytes = 0
				s.prefixLimited = false
				if s.channel == "plain" {
					s.pendingSig = ""
					if delta != "" {
						logging.Info("anti_truncation", "抗截断：纯文本频道已胜出，抑制工具通道重复正文")
					}
					continue
				}
				if state != nil && part.ThoughtSignature != "" && !state.signatureEmitted && s.pendingSig == "" {
					s.pendingSig = part.ThoughtSignature
				}
				if delta != "" {
					s.channel = "synthetic"
					if s.pendingSig != "" && state != nil && !state.signatureEmitted {
						state.signatureEmitted = true
						sig := s.pendingSig
						s.pendingSig = ""
						if !s.emittedAnyPart {
							s.emittedAnyPart = true
							out = append(out, OutPart{
								Part:             map[string]any{"thoughtSignature": sig},
								ThoughtSignature: sig,
							})
						}
					} else {
						s.pendingSig = ""
					}
					s.emittedAnyPart = true
					out = append(out, OutPart{Part: map[string]any{"text": delta}})
				}
				continue
			}
			if unconfirmedDisplayName(part.FunctionCall, s.ctx.ToolName) {
				// Name is still a prefix of the synthetic name without args:
				// hold it; if a complete frame never arrives, flush at done.
				if s.channel == "synthetic" || s.prefixLimited {
					continue
				}
				held := map[string]any{"name": part.FunctionCall["name"]}
				if ident := presentationID(part.FunctionCall); ident != "" {
					held["call_id"] = ident
				}
				if part.ThoughtSignature != "" {
					held["thought_signature"] = part.ThoughtSignature
				}
				size := 0
				for _, v := range held {
					if str, ok := v.(string); ok {
						size += len(str)
					}
				}
				remaining := maxPresentationPrefixBytes - s.heldBytes
				if size > remaining {
					s.prefixLimited = true
					s.held = nil
					s.heldBytes = 0
				} else if len(s.held) >= maxPresentationCalls {
					s.prefixLimited = true
					s.held = nil
					s.heldBytes = 0
				} else {
					s.heldBytes += size
					s.held = append(s.held, held)
				}
				continue
			}
			// A real call arrived: held name fragments were true prefixes.
			s.realSeen = true
			s.held = nil
			s.heldBytes = 0
			s.prefixLimited = false
			s.emittedAnyPart = true
			out = append(out, OutPart{Part: EncodeResponsePart(part), ThoughtSignature: part.ThoughtSignature})
			continue
		}
		if part.Text != "" && !part.Thought {
			if s.channel == "synthetic" {
				part = withoutPlainText(part)
			} else {
				s.channel = "plain"
				s.ctx.PlainSeen = true
				s.pendingSig = ""
			}
		}
		encoded := EncodeResponsePart(part)
		if len(encoded) > 0 {
			s.emittedAnyPart = true
		}
		out = append(out, OutPart{Part: encoded, ThoughtSignature: part.ThoughtSignature})
	}
	return out
}

// Interrupt clears sparse-frame attribution across an interruption boundary.
func (s *AntiTruncationStream) Interrupt() { s.tracker.interrupt() }

// RewriteFinish rewrites an upstream terminal reason when local display
// assembly cannot be certified. Returns the wire reason and its string form.
func (s *AntiTruncationStream) RewriteFinish(reason int, set bool) (int, bool, string) {
	if s.ctx.Active && set {
		plainWon := s.channel == "plain"
		if s.tracker.incomplete(plainWon) || (s.prefixLimited && s.channel != "synthetic") {
			if reason == wire.FinishStop {
				return incompleteFinishWire, true, "MALFORMED_FUNCTION_CALL"
			}
		}
	}
	return reason, set, domain.ToGeminiFinishReason(reason, set)
}

// Done finishes the stream, flushing held name fragments as real calls.
func (s *AntiTruncationStream) Done() []OutPart {
	s.ctx.StreamDone = true
	if s.channel == "synthetic" {
		s.ctx.Restored = true
	}
	if len(s.held) > 0 && s.channel != "synthetic" {
		logging.Warning("anti_truncation", "抗截断：流结束时仍有 %d 个未决名称分片，按真实调用透传", len(s.held))
		var out []OutPart
		for _, call := range s.held {
			sig, _ := call["thought_signature"].(string)
			cleanCall := map[string]any{}
			for k, v := range call {
				if k != "thought_signature" {
					cleanCall[k] = v
				}
			}
			part := domain.ResponsePart{
				FunctionCall:     cleanCall,
				ThoughtSignature: sig,
			}
			out = append(out, OutPart{Part: EncodeResponsePart(part), ThoughtSignature: sig})
		}
		s.held = nil
		s.heldBytes = 0
		return out
	}
	if s.ctx.Active && !s.ctx.SyntheticSeen && !s.ctx.PlainSeen && !s.realSeen {
		logging.Info("anti_truncation", "抗截断：模型未使用工具通道且无正文输出 (transport=%s)", s.ctx.Skip)
	} else if s.ctx.Active && !s.ctx.SyntheticSeen {
		logging.Info("anti_truncation", "抗截断：模型未使用工具通道，正文走纯文本透传")
	}
	return nil
}

// AuditFields returns the runtime audit summary.
func (c *AntiTruncationContext) AuditFields() map[string]any {
	return map[string]any{
		"transport":      c.Active,
		"skip_reason":    c.Skip,
		"restored":       c.Restored,
		"synthetic_seen": c.SyntheticSeen,
		"plain_seen":     c.PlainSeen,
		"stream_done":    c.StreamDone,
	}
}
