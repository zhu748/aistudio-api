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
	Enabled        bool
	ToolName       string
	PresetToolName string
	MeowCompat     bool
	TagStop        TagStopConfig
	Models         []string
	Variants       bool
}

// AntiTruncationContext carries per-request transport state and audit info.
type AntiTruncationContext struct {
	ToolName    string
	TextField   string
	ReusedTool  bool
	Soliumbra   *SoliumbraSchema
	MeowCompat  bool
	MeowAliases map[string]string
	TagStop     TagStopConfig
	Active      bool
	Skip        string
	DeclNames   map[string]bool

	// Runtime audit (logs only).
	Restored      bool
	SyntheticSeen bool
	PlainSeen     bool
	StreamDone    bool
	MultipleCalls bool
	StopMarker    string
}

// AntiTruncationSettings loads config.yaml anti_truncation.
func AntiTruncationSettings() AntiTruncationConfig {
	return AntiTruncationSettingsFrom(config.Read())
}

// AntiTruncationSettingsFrom resolves the effective settings for one config revision.
func AntiTruncationSettingsFrom(snapshot config.Snapshot) AntiTruncationConfig {
	c := AntiTruncationConfig{
		ToolName: DefaultToolName,
		TagStop:  DefaultTagStopConfig(),
	}
	m, ok := snapshot.Document["anti_truncation"].(map[string]any)
	if ok {
		c.Enabled, _ = m["enabled"].(bool)
		if s, ok := m["tool_name"].(string); ok && s != "" {
			c.ToolName = s
		}
		if s, ok := m["preset_tool_name"].(string); ok {
			c.PresetToolName = strings.TrimSpace(s)
		}
		c.MeowCompat, _ = m["meow_compat"].(bool)
		if ts, ok := m["tag_stop"].(map[string]any); ok {
			c.TagStop.Enabled, _ = ts["enabled"].(bool)
			if s, ok := ts["tag"].(string); ok && strings.TrimSpace(s) != "" {
				c.TagStop.Tag = strings.TrimSpace(s)
			}
			if n, ok := asWireInt(ts["count"]); ok && n > 0 {
				c.TagStop.Count = n
			}
			if s, ok := ts["exempt_tag"].(string); ok {
				c.TagStop.ExemptTag = strings.TrimSpace(s)
			}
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

func buildInstructionMessage(toolName, textField string, callableTools bool) string {
	if textField == "" {
		textField = "content"
	}
	if callableTools {
		return "Transport format for this reply: put all user-visible text, if any, in " +
			"exactly one call of " + toolName + "; its " + textField + " string holds the entire " +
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
		"entire user-visible answer in its " + textField + " string, preserving all requested " +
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
	ctx := &AntiTruncationContext{
		ToolName:  settings.ToolName,
		TextField: "content",
		TagStop:   settings.TagStop,
		DeclNames: map[string]bool{},
	}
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
	// Function declaration sets can coexist; builtin server tools cannot.
	if len(req.Tools) > 0 {
		for _, t := range req.Tools {
			if list, ok := t.([]any); ok && !isFunctionDeclarationsContainer(list) {
				ctx.Skip = "builtin-tools"
				return ctx
			}
		}
	}

	geminiDecls := collectGeminiFunctionDecls(gemini)
	declaredNames := iterDeclaredFunctionNames(req.Tools)
	for _, name := range declaredNames {
		ctx.DeclNames[name] = true
	}

	targetTool := strings.TrimSpace(settings.PresetToolName)
	meowCompat := settings.MeowCompat
	if meowCompat {
		if useBuiltinForMeow(gemini, geminiDecls) {
			meowCompat = false
			targetTool = ""
		} else {
			targetTool = SoliumbraToolName
		}
	}
	if err := ValidateTransportToolName(targetTool); err != nil {
		ctx.Skip = "invalid-preset-tool"
		return ctx
	}

	mode, allowed := functionCallingPolicy(gemini)

	if targetTool != "" {
		// Reusing a preset-declared tool allows tool history and explicit
		// toolConfig policies that still permit the target tool.
		if mode == 3 {
			ctx.Skip = "target-tool-choice"
			return ctx
		}
		if len(allowed) > 0 && !containsString(allowed, targetTool) {
			ctx.Skip = "target-tool-choice"
			return ctx
		}
		solSchema := matchSoliumbraSchema(targetTool, geminiDecls, meowCompat)
		if meowCompat && solSchema == nil {
			ctx.Skip = "target-tool-schema"
			return ctx
		}
		if solSchema != nil {
			var aliases map[string]string
			if meowCompat {
				aliases = prepareMeowFields(req, geminiDecls, solSchema)
			}
			ctx.ToolName = targetTool
			ctx.ReusedTool = true
			ctx.Soliumbra = solSchema
			ctx.MeowCompat = meowCompat
			ctx.MeowAliases = aliases
			ctx.Active = true
			logging.Info("anti_truncation", "抗截断传输已启用(预设多栏工具): model=%s, tool=%s, meow=%v, aliased=%v", req.Model, targetTool, meowCompat, len(aliases) > 0)
			return ctx
		}
		// Check declaration presence before schema validation.
		found := false
		for _, d := range geminiDecls {
			if name, _ := d["name"].(string); name == targetTool {
				found = true
				break
			}
		}
		if !found {
			ctx.Skip = "target-tool-missing"
			return ctx
		}
		field, ok := matchSingleTextField(targetTool, geminiDecls)
		if !ok {
			ctx.Skip = "target-tool-schema"
			return ctx
		}
		hasOtherCallable := false
		for _, name := range declaredNames {
			if name != targetTool && name != wire.WireFunctionName(targetTool) {
				hasOtherCallable = true
				break
			}
		}
		instruction := buildInstructionMessage(targetTool, field, hasOtherCallable)
		req.Contents = append(req.Contents, &wire.Content{
			Role:  "user",
			Parts: []*wire.Part{{Text: &instruction}},
		})
		ctx.ToolName = targetTool
		ctx.TextField = field
		ctx.ReusedTool = true
		ctx.Active = true
		logging.Info("anti_truncation", "抗截断传输已启用(复用预设单栏工具): model=%s, tool=%s, field=%s", req.Model, targetTool, field)
		return ctx
	}

	if hasToolHistory(req.Contents) {
		ctx.Skip = "tool-history"
		return ctx
	}
	// tool_config: NONE (3), forced ANY (2), VALIDATED (4), or explicit allowedFunctionNames bypass the built-in transport.
	if mode == 3 {
		ctx.Skip = "tool-mode-none"
		return ctx
	}
	if mode == 2 || mode == 4 || len(allowed) > 0 {
		ctx.Skip = "tool-choice"
		return ctx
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

	instruction := buildInstructionMessage(toolName, "content", len(declaredNames) > 0)
	req.Contents = append(req.Contents, &wire.Content{
		Role:  "user",
		Parts: []*wire.Part{{Text: &instruction}},
	})

	ctx.ToolName = toolName
	ctx.TextField = "content"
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
// ContentDecoder): never retains raw argument text. Across fragments we
// keep the syntax stack, a key match position and at most one partial token.
// ---------------------------------------------------------------------------

const (
	maxContentDecoderDepth = 64
	maxContentNumberBytes  = 128
	contentKey             = "content"
)

type decoderFrame struct {
	isObject bool
	state    string // "keyOrEnd","key","colon","value","commaOrEnd","valueOrEnd"
}

// ContentDecoder incrementally decodes the content field of a fragmenting
// JSON object string.
type ContentDecoder struct {
	field         string
	stack         []decoderFrame
	complete      bool
	invalid       bool
	found         bool
	closedContent bool
	stringKind    string // "key","value","content"
	keyPos        int    // matched bytes of targetKey, or -1 for a different key
	escape        bool
	inHex         bool
	hex           string
	literal       string // remaining ASCII suffix of true, false or null
	number        []byte
	high          rune
}

func (d *ContentDecoder) targetKey() string {
	if d.field != "" {
		return d.field
	}
	return contentKey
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
		target := d.targetKey()
		if d.keyPos >= 0 && d.keyPos < len(target) && r == rune(target[d.keyPos]) {
			d.keyPos++
		} else {
			d.keyPos = -1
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
		if content {
			d.stringKind = "content"
		} else {
			d.stringKind = "value"
		}
	case '{', '[':
		if len(d.stack) >= stackLimit {
			d.fail()
			return
		}
		frame := decoderFrame{isObject: r == '{'}
		if r == '{' {
			frame.state = "keyOrEnd"
		} else {
			frame.state = "valueOrEnd"
		}
		d.stack = append(d.stack, frame)
	case 't':
		d.literal = "rue"
	case 'f':
		d.literal = "alse"
	case 'n':
		d.literal = "ull"
	default:
		if r == '-' || (r >= '0' && r <= '9') {
			d.number = append(d.number, byte(r))
		} else {
			d.fail()
		}
	}
}

// Feed consumes an argument string fragment and returns newly recognized
// content text.
func (d *ContentDecoder) Feed(text string, stackLimit int) string {
	stackLimit = min(stackLimit, maxContentDecoderDepth)
	var out strings.Builder
	for _, r := range text {
		if d.invalid {
			break
		}
		if d.stringKind != "" {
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
				if d.stringKind == "key" {
					d.stack[len(d.stack)-1].state = "colon"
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
				d.stringKind = ""
			} else if r < 32 {
				d.fail()
			} else {
				d.emitChar(r, &out)
			}
			continue
		}
		if d.literal != "" {
			if r != rune(d.literal[0]) {
				d.fail()
				break
			}
			d.literal = d.literal[1:]
			if d.literal == "" {
				d.valueDone()
			}
			continue
		}
		if len(d.number) > 0 {
			if strings.ContainsRune("0123456789eE+.-", r) {
				if len(d.number) == maxContentNumberBytes {
					d.fail()
					break
				}
				d.number = append(d.number, byte(r))
				continue
			}
			// A single digit is already valid. Check longer numbers and
			// a lone minus without converting them, then handle the delimiter.
			if (len(d.number) > 1 || d.number[0] == '-') && !json.Valid(d.number) {
				d.fail()
				break
			}
			d.number = d.number[:0]
			d.valueDone()
		}
		if r == ' ' || r == '\t' || r == '\r' || r == '\n' {
			continue
		}
		if d.complete {
			d.fail()
			break
		}
		if len(d.stack) == 0 {
			if r != '{' || stackLimit <= 0 {
				d.fail()
				break
			}
			d.stack = append(d.stack, decoderFrame{isObject: true, state: "keyOrEnd"})
			continue
		}
		frame := &d.stack[len(d.stack)-1]
		state := frame.state
		if frame.isObject && (state == "keyOrEnd" || state == "key") {
			if r == '}' && state == "keyOrEnd" {
				d.stack = d.stack[:len(d.stack)-1]
				d.valueDone()
			} else if r == '"' {
				d.stringKind = "key"
				d.keyPos = 0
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
			// Only a root field can yield content. By the time a nested
			// key overwrites keyPos, the outer value has already started.
			content := len(d.stack) == 1 && d.keyPos == len(d.targetKey())
			d.startValue(r, content, stackLimit)
		}
	}
	return out.String()
}

func runeEscape(r rune) (rune, bool) {
	switch r {
	case '"', '\\', '/':
		return r, true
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
	textField        string
	fragments        []string
	keptBytes        int
	decoder          ContentDecoder
	soliumbra        *SoliumbraDecoder
	signatureEmitted bool
	dictSeen         bool
	overLimit        bool
}

func (s *presentationCallState) fieldName() string {
	if s.textField != "" {
		return s.textField
	}
	return contentKey
}

func (s *presentationCallState) complete() bool {
	if s.overLimit {
		return false
	}
	if s.soliumbra != nil {
		return s.soliumbra.reply.stop.Marker() != "" || s.soliumbra.Valid()
	}
	return s.dictSeen || s.decoder.Valid()
}

func (s *presentationCallState) decode(raw any, stackLimit int, allowEarlyStory bool) (string, string) {
	if s.soliumbra != nil {
		if m, ok := raw.(map[string]any); ok {
			text, okDec := s.soliumbra.FeedMap(m)
			s.dictSeen = okDec
			if !okDec {
				logging.Warning("anti_truncation", "抗截断多栏工具参数解析失败")
				return "", ""
			}
			return text, ""
		}
		str, ok := raw.(string)
		if !ok || str == "" || s.soliumbra.invalid {
			return "", ""
		}
		text := s.soliumbra.Feed(str, allowEarlyStory)
		if s.soliumbra.invalid {
			logging.Warning("anti_truncation", "抗截断多栏工具流式参数 JSON 识别失败，跳过后续解码")
			return "", ""
		}
		return text, ""
	}
	field := s.fieldName()
	if m, ok := raw.(map[string]any); ok {
		content, isStr := m[field].(string)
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
	s.decoder.field = field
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
	textField            string
	soliumbraSchema      *SoliumbraSchema
	meowCompat           bool
	meowAliases          map[string]string
	stop                 *TagStopper
	longerToolName       bool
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
		textField:            "content",
		legacyStreamFallback: legacyStreamFallback,
		byID:                 map[string]*presentationCallState{},
		hasOwner:             map[string]bool{},
	}
}

func newPresentationTrackerForContext(ctx *AntiTruncationContext, stop *TagStopper, legacyStreamFallback bool) *presentationTracker {
	t := newPresentationTracker(ctx.ToolName, legacyStreamFallback)
	if ctx.TextField != "" {
		t.textField = ctx.TextField
	}
	t.soliumbraSchema = ctx.Soliumbra
	t.meowCompat = ctx.MeowCompat
	t.meowAliases = ctx.MeowAliases
	t.stop = stop
	for name := range ctx.DeclNames {
		if name != t.toolName && name != t.wireToolName &&
			(strings.HasPrefix(name, t.toolName) || strings.HasPrefix(name, t.wireToolName)) {
			t.longerToolName = true
			break
		}
	}
	return t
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
	if t.stop.Marker() != "" {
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
		// With "emit" and "emit_image" both declared, wait for arguments before
		// confirming the shorter target name.
		if t.longerToolName && presentationRaw(call) == nil {
			return false
		}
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
		state = &presentationCallState{callID: ident, textField: t.textField}
		if t.soliumbraSchema != nil {
			state.soliumbra = newSoliumbraDecoder(t.soliumbraSchema, t.stop, t.meowAliases)
		}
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
		text = m[state.fieldName()]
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
	delta, snapshot := state.decode(raw, stackLimit, !t.meowCompat)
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

func isCutShortFinish(reason int) bool {
	return reason == 2 || reason == 3 || reason == 4 // MAX_TOKENS, SAFETY, RECITATION
}

func clipUnaryPlainText(candidate *domain.Candidate, stop *TagStopper, ctx *AntiTruncationContext) {
	if stop == nil || candidate == nil {
		return
	}
	var ordered []domain.ResponsePart
	var sb strings.Builder
	clippedAny := false
	for _, part := range candidate.OrderedParts {
		if stop.Marker() != "" {
			if part.Thought {
				ordered = append(ordered, part)
			}
			clippedAny = true
			continue
		}
		if part.Text != "" && !part.Thought {
			next := stop.Clip(part.Text, "plain")
			if next != part.Text {
				clippedAny = true
			}
			part.Text = next
			if part.Text == "" && !hasResponsePartPayload(withoutPlainText(part)) {
				continue
			}
			sb.WriteString(part.Text)
		}
		ordered = append(ordered, part)
	}
	if stop.Marker() != "" {
		ctx.StopMarker = stop.Marker()
		candidate.OrderedParts = ordered
		candidate.Text = sb.String()
		candidate.FunctionCalls = nil
		candidate.FinishReason = wire.FinishStop
		candidate.FinishReasonSet = true
		candidate.FinishMessage = ""
		return
	}
	if clippedAny {
		candidate.OrderedParts = ordered
		candidate.Text = sb.String()
	}
}

// RestoreAntiTruncationOutput decodes completed presentation calls in their
// original output positions (unary path).
func RestoreAntiTruncationOutput(output *domain.ModelOutput, ctx *AntiTruncationContext) {
	if !ctx.Active || output == nil || len(output.Candidates) == 0 {
		return
	}
	candidate := &output.Candidates[0]
	stop := NewTagStopper(ctx.TagStop)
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
		if ctx.Soliumbra != nil {
			realCount := len(candidate.FunctionCalls)
			cutShort := isCutShortFinish(candidate.FinishReason)
			if !(ctx.MeowCompat && realCount > 0) && !cutShort && candidate.FinishReason == wire.FinishStop {
				candidate.FinishReason = incompleteFinishWire
				candidate.FinishReasonSet = true
				candidate.FinishMessage = "MALFORMED_FUNCTION_CALL"
			}
			return
		}
		clipUnaryPlainText(candidate, stop, ctx)
		return
	}

	original := candidate.OrderedParts
	tracker := newPresentationTrackerForContext(ctx, stop, false)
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
	cutShort := isCutShortFinish(candidate.FinishReason)
	if ctx.Soliumbra != nil {
		for _, st := range tracker.states {
			if st.soliumbra == nil {
				continue
			}
			tail, ok := st.soliumbra.Finish(cutShort)
			if tail != "" {
				// Attach any trailing ordered section at the last part position.
				lastIdx := len(original) - 1
				if prev, exists := positions[lastIdx]; exists && prev.state == st {
					prev.delta += tail
					positions[lastIdx] = prev
				} else {
					positions[lastIdx] = position{state: st, delta: tail}
				}
			}
			if !ok && !cutShort && stop.Marker() == "" {
				st.overLimit = true
			}
		}
	}

	ctx.MultipleCalls = tracker.count() > 1
	if ctx.MultipleCalls {
		logging.Warning("anti_truncation", "抗截断传输出现多次合成调用，已按顺序拼接: tool=%s, calls=%d", ctx.ToolName, tracker.count())
	}
	candidate.FunctionCalls = realCalls
	restored := map[int]string{}
	for index := 0; index < len(original); index++ {
		pos, exists := positions[index]
		if !exists {
			continue
		}
		if !pos.state.complete() && !(ctx.Soliumbra != nil && cutShort) {
			continue
		}
		delta := pos.delta
		if stop != nil && ctx.Soliumbra == nil {
			delta = stop.Clip(delta, "tool")
		}
		if delta != "" {
			restored[index] = delta
		}
		if stop.Marker() != "" {
			break
		}
	}
	ctx.Restored = len(restored) > 0
	if ctx.Soliumbra != nil && cutShort {
		ctx.Restored = false
	}
	if stop.Marker() != "" {
		ctx.StopMarker = stop.Marker()
		candidate.FinishReason = wire.FinishStop
		candidate.FinishReasonSet = true
		candidate.FinishMessage = ""
		if len(realCalls) == 0 {
			candidate.FunctionCalls = nil
		}
	} else {
		plainWon := candidate.Text != "" && !ctx.Restored && ctx.Soliumbra == nil
		if candidate.FinishReason == wire.FinishStop && tracker.incomplete(plainWon) {
			candidate.FinishReason = incompleteFinishWire
			candidate.FinishReasonSet = true
			candidate.FinishMessage = "MALFORMED_FUNCTION_CALL"
		}
	}
	if ctx.Restored || (ctx.Soliumbra != nil && len(restored) > 0) {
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
			if (ctx.Restored || ctx.Soliumbra != nil) && part.TextPresent && !part.Thought {
				part = withoutPlainText(part)
			}
			if stop.Marker() != "" && part.FunctionCall != nil && ctx.ToolName != "" {
				continue
			}
			if hasResponsePartPayload(part) {
				ordered = append(ordered, part)
			}
		}
		candidate.OrderedParts = ordered
	}
	logging.Info("anti_truncation", "抗截断非流式还原完成: restored=%v, real_calls=%d, text_len=%d, stop=%q", ctx.Restored, len(realCalls), len(candidate.Text), ctx.StopMarker)
}

// ---------------------------------------------------------------------------
// Streaming restore: plain/synthetic channel arbitration.
// ---------------------------------------------------------------------------

// AntiTruncationStream restores a streaming response. Feed observed parts and
// finish reasons; outbound frames come back as protocol part maps.
type AntiTruncationStream struct {
	ctx            *AntiTruncationContext
	tracker        *presentationTracker
	stop           *TagStopper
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
	stop := NewTagStopper(ctx.TagStop)
	return &AntiTruncationStream{
		ctx:     ctx,
		stop:    stop,
		tracker: newPresentationTrackerForContext(ctx, stop, true),
	}
}

// StopMatched reports whether custom tag stopping has fired on this stream.
func (s *AntiTruncationStream) StopMatched() bool {
	return s != nil && s.stop.Marker() != ""
}

// StopMarker returns the closing tag that triggered stopping, if any.
func (s *AntiTruncationStream) StopMarker() string {
	return s.stop.Marker()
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
	if s.stop.Marker() != "" {
		return nil
	}
	var out []OutPart
	for _, part := range parts {
		if s.stop.Marker() != "" {
			break
		}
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
				if delta != "" && s.stop != nil && s.ctx.Soliumbra == nil {
					delta = s.stop.Clip(delta, "tool")
				}
				if s.stop.Marker() != "" {
					s.ctx.StopMarker = s.stop.Marker()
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
				if s.stop.Marker() != "" {
					break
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
			if s.ctx.Soliumbra != nil || s.channel == "synthetic" {
				part = withoutPlainText(part)
			} else {
				s.channel = "plain"
				s.ctx.PlainSeen = true
				s.pendingSig = ""
				if s.stop != nil {
					part.Text = s.stop.Clip(part.Text, "plain")
					if s.stop.Marker() != "" {
						s.ctx.StopMarker = s.stop.Marker()
					}
				}
			}
		}
		encoded := EncodeResponsePart(part)
		if len(encoded) > 0 {
			s.emittedAnyPart = true
		}
		out = append(out, OutPart{Part: encoded, ThoughtSignature: part.ThoughtSignature})
		if s.stop.Marker() != "" {
			break
		}
	}
	return out
}

// Interrupt clears sparse-frame attribution across an interruption boundary.
func (s *AntiTruncationStream) Interrupt() { s.tracker.interrupt() }

// RewriteFinish rewrites an upstream terminal reason when local display
// assembly cannot be certified. Returns the wire reason and its string form.
func (s *AntiTruncationStream) RewriteFinish(reason int, set bool) (int, bool, string) {
	if s.stop.Marker() != "" {
		s.ctx.StopMarker = s.stop.Marker()
		return wire.FinishStop, true, "STOP"
	}
	if s.ctx.Active && set {
		if s.ctx.Soliumbra != nil && reason == wire.FinishStop &&
			!s.ctx.SyntheticSeen && !(s.ctx.MeowCompat && s.realSeen) {
			return incompleteFinishWire, true, "MALFORMED_FUNCTION_CALL"
		}
		plainWon := s.channel == "plain" && s.ctx.Soliumbra == nil
		if s.tracker.incomplete(plainWon) || (s.prefixLimited && s.channel != "synthetic") {
			if reason == wire.FinishStop {
				return incompleteFinishWire, true, "MALFORMED_FUNCTION_CALL"
			}
		}
	}
	return reason, set, domain.ToGeminiFinishReason(reason, set)
}

// Done finishes the stream, flushing any buffered SoliUmbra sections and held name fragments.
func (s *AntiTruncationStream) Done() []OutPart {
	s.ctx.StreamDone = true
	var out []OutPart
	if s.ctx.Soliumbra != nil && s.stop.Marker() == "" {
		for _, st := range s.tracker.states {
			if st.soliumbra == nil {
				continue
			}
			tail, ok := st.soliumbra.Finish(false)
			if tail != "" {
				s.channel = "synthetic"
				s.emittedAnyPart = true
				out = append(out, OutPart{Part: map[string]any{"text": tail}})
			}
			if !ok {
				st.overLimit = true
			}
		}
		if s.stop.Marker() != "" {
			s.ctx.StopMarker = s.stop.Marker()
		}
	}
	if s.channel == "synthetic" {
		s.ctx.Restored = true
	}
	if len(s.held) > 0 && s.channel != "synthetic" && s.stop.Marker() == "" {
		logging.Warning("anti_truncation", "抗截断：流结束时仍有 %d 个未决名称分片，按真实调用透传", len(s.held))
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
	if len(out) > 0 {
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
	fields := map[string]any{
		"transport":      c.Active,
		"skip_reason":    c.Skip,
		"restored":       c.Restored,
		"synthetic_seen": c.SyntheticSeen,
		"plain_seen":     c.PlainSeen,
		"stream_done":    c.StreamDone,
		"reused_tool":    c.ReusedTool,
		"meow_compat":    c.MeowCompat,
	}
	if c.StopMarker != "" {
		fields["stop_after"] = c.StopMarker
	}
	return fields
}
