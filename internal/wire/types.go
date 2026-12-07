package wire

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"sort"
	"strings"
	"unicode/utf8"
)

// SkipThoughtSignature is the upstream sentinel for skipped signatures.
const SkipThoughtSignature = "skip_thought_signature_validator"

const maxWireFunctionNameLength = 63
const maxWireInlineFilenameLength = 255

var pyWhitespace = map[rune]bool{
	'\t': true, '\n': true, '\v': true, '\f': true, '\r': true, ' ': true,
	0x1c: true, 0x1d: true, 0x1e: true, 0x1f: true, 0x85: true, 0xa0: true,
	0x1680: true, 0x2028: true, 0x2029: true, 0x202f: true, 0x205f: true, 0x3000: true,
}

func isPySpace(r rune) bool {
	if pyWhitespace[r] {
		return true
	}
	return r >= 0x2000 && r <= 0x200a
}

func stripAllWhitespace(v string) string {
	var b strings.Builder
	b.Grow(len(v))
	for _, r := range v {
		if !isPySpace(r) {
			b.WriteRune(r)
		}
	}
	return b.String()
}

func isStandardB64(v string) bool {
	if v == "" {
		return true
	}
	eq := 0
	for i := 0; i < len(v); i++ {
		c := v[i]
		if c == '=' {
			eq++
			if eq > 2 {
				return false
			}
			continue
		}
		if eq > 0 {
			return false
		}
		if !(c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '+' || c == '/') {
			return false
		}
	}
	return true
}

// NormalizeStandardBase64 converts URL-safe/unpadded base64 to standard.
func NormalizeStandardBase64(v string, padStandard bool) string {
	cleaned := stripAllWhitespace(v)
	if cleaned == "" || (!padStandard && len(cleaned) < 16) {
		return v
	}
	hasURLSafe := strings.ContainsAny(cleaned, "-_")
	if !hasURLSafe && (!padStandard || len(cleaned)%4 == 0) {
		return cleaned
	}
	standard := strings.ReplaceAll(strings.ReplaceAll(cleaned, "-", "+"), "_", "/")
	padLen := (4 - len(standard)%4) % 4
	if padLen > 0 {
		standard += strings.Repeat("=", padLen)
	}
	if len(standard)%4 == 0 && isStandardB64(standard) {
		return standard
	}
	return v
}

// NormalizeInlineBase64 canonicalizes media base64.
func NormalizeInlineBase64(v string) string {
	normalized, ok := CanonicalInlineBase64(v)
	if !ok {
		return v
	}
	return normalized
}

// CanonicalInlineBase64 validates nonempty media and returns padded standard base64.
func CanonicalInlineBase64(v string) (string, bool) {
	if v == "" {
		return "", false
	}
	standard := v
	compact := false
	if !isStandardB64(v) {
		urlsafe := strings.Contains(v, "-") || strings.Contains(v, "_")
		if urlsafe && (strings.Contains(v, "+") || strings.Contains(v, "/")) {
			return "", false
		}
		compact = urlsafe && len(v) >= 32768 && len(v)%4 == 0 && isASCII(v) && !hasPyWhitespace(v)
		if compact {
			standard = translateB64(v)
		} else {
			standard = translateB64(v)
			if standard == "" || !isStandardB64(standard) {
				return "", false
			}
		}
	}
	padding := 0
	if strings.HasSuffix(standard, "==") {
		padding = 2
	} else if strings.HasSuffix(standard, "=") {
		padding = 1
	}
	length := len(standard) - padding
	if compact && (strings.ContainsRune(standard, 0) || strings.IndexByte(standard[:length], '=') >= 0) {
		return "", false
	}
	required := (4 - length%4) % 4
	if required == 3 || (padding != 0 && padding != required) {
		return "", false
	}
	if required > 0 {
		last := standard[length-1]
		idx := strings.IndexByte(b64Alphabet, last)
		if idx < 0 {
			return "", false
		}
		mask := (1 << (2 * required)) - 1
		if idx&mask != 0 {
			return "", false
		}
	}
	return standard + strings.Repeat("=", required-padding), true
}

const b64Alphabet = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789+/"

func isASCII(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] > 127 {
			return false
		}
	}
	return true
}

func hasPyWhitespace(s string) bool {
	for _, r := range s {
		if isPySpace(r) {
			return true
		}
	}
	return false
}

func translateB64(v string) string {
	var b strings.Builder
	b.Grow(len(v))
	for _, r := range v {
		switch {
		case r == '-':
			b.WriteByte('+')
		case r == '_':
			b.WriteByte('/')
		case isPySpace(r):
			// dropped
		case r < 128 && (r >= 'A' && r <= 'Z' || r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || r == '+' || r == '/' || r == '='):
			b.WriteRune(r)
		default:
			return "\x00"
		}
	}
	return b.String()
}

// WireFunctionName shortens long names with a stable hash suffix.
func WireFunctionName(name string) string {
	encoded := []byte(name)
	if len(encoded) <= maxWireFunctionNameLength {
		return name
	}
	sum := sha256.Sum256(encoded)
	suffix := "_" + hex.EncodeToString(sum[:6])
	budget := maxWireFunctionNameLength - len(suffix)
	prefix := encoded[:budget]
	for len(prefix) > 0 && !utf8.Valid(prefix) {
		prefix = prefix[:len(prefix)-1]
	}
	return string(prefix) + suffix
}

func wireInlineFilename(v any) *string {
	var s string
	switch x := v.(type) {
	case string:
		s = x
	case *string:
		if x == nil {
			return nil
		}
		s = *x
	default:
		return nil
	}
	var b strings.Builder
	for _, r := range strings.TrimSpace(s) {
		if r >= ' ' && r != 0x7f {
			b.WriteRune(r)
		}
	}
	cleaned := strings.TrimSpace(b.String())
	if cleaned == "" {
		return nil
	}
	if len([]rune(cleaned)) > maxWireInlineFilenameLength {
		runes := []rune(cleaned)[:maxWireInlineFilenameLength]
		cleaned = strings.TrimRight(string(runes), " \t\r\n")
	}
	if cleaned == "" {
		return nil
	}
	return &cleaned
}

// ThinkingLevel enumerates wire thinking levels.
type ThinkingLevel int

// Thinking levels.
const (
	ThinkingLow       ThinkingLevel = 1
	ThinkingMedium    ThinkingLevel = 2
	ThinkingHigh      ThinkingLevel = 3
	ThinkingMinimal   ThinkingLevel = 4
	ThinkingVeryHigh  ThinkingLevel = 5
	ThinkingExtraHigh ThinkingLevel = 6
)

// Name returns the API spelling of a known thinking level.
func (level ThinkingLevel) Name() string {
	switch level {
	case ThinkingLow:
		return "LOW"
	case ThinkingMedium:
		return "MEDIUM"
	case ThinkingHigh:
		return "HIGH"
	case ThinkingMinimal:
		return "MINIMAL"
	case ThinkingVeryHigh:
		return "VERY_HIGH"
	case ThinkingExtraHigh:
		return "EXTRA_HIGH"
	default:
		return ""
	}
}

// ThinkingConfig is the typed thinking config.
type ThinkingConfig struct {
	Level  *ThinkingLevel
	Mode   int
	Budget *int
}

// ToWire encodes the thinking config.
func (t ThinkingConfig) ToWire() []any {
	wire := []any{t.Mode}
	if t.Budget != nil {
		wire = append(wire, *t.Budget)
	}
	if t.Level != nil {
		for len(wire) < 4 {
			wire = append(wire, nil)
		}
		wire[3] = int(*t.Level)
	}
	return Compact(wire, -1)
}

// ImageOutputMode encodes image generation output.
type ImageOutputMode struct {
	OutputType  int
	IncludeText bool
}

// ToWire encodes image output mode.
func (m ImageOutputMode) ToWire() []any {
	if m.IncludeText {
		return []any{m.OutputType, 1}
	}
	return []any{m.OutputType}
}

// GenerationConfig is a sparse JSPB generation config.
type GenerationConfig struct {
	Values []any
}

// Get returns a slot value.
func (g *GenerationConfig) Get(idx int) any { return GetAt(g.Values, idx) }

// Set writes a slot, trimming trailing nils when clearing.
func (g *GenerationConfig) Set(idx int, value any) {
	if isNilSlotValue(value) {
		if idx < len(g.Values) {
			g.Values[idx] = nil
			g.Values = TrimTrailingNil(g.Values)
		}
		return
	}
	SetAt(&g.Values, idx, value)
}

func isNilSlotValue(value any) bool {
	if value == nil {
		return true
	}
	if s, ok := value.([]any); ok && s == nil {
		return true
	}
	return false
}

// AttrIndex maps an attribute name to its slot.
func AttrIndex(attr string) (int, bool) {
	idx, ok := map[string]int{
		"stop_sequences": GCStopSequences, "max_tokens": GCMaxTokens, "temperature": GCTemperature,
		"top_p": GCTopP, "top_k": GCTopK, "response_mime_type": GCResponseMimeType,
		"response_schema": GCResponseSchema, "presence_penalty": GCPresencePenalty,
		"frequency_penalty": GCFrequencyPenalty, "response_logprobs": GCResponseLogprobs,
		"logprobs": GCLogprobs, "unknown_flag_13": GCUnknownFlag13, "unknown_flag_45": GCUnknownFlag45,
		"image_output_mode": GCImageOutputMode, "response_modalities": GCResponseModalities,
		"speech_config": GCSpeechConfig, "thinking_config": GCThinkingConfig,
		"media_resolution": GCMediaResolution, "seed": GCSeed, "video_config": GCVideoConfig,
		"output_resolution": GCOutputResolution,
	}[attr]
	return idx, ok
}

// SetAttr writes an attribute by name.
func (g *GenerationConfig) SetAttr(attr string, value any) {
	if idx, ok := AttrIndex(attr); ok {
		g.Set(idx, value)
	}
}

// GetAttr reads an attribute by name.
func (g *GenerationConfig) GetAttr(attr string) any {
	if idx, ok := AttrIndex(attr); ok {
		return g.Get(idx)
	}
	return nil
}

// Part is one typed wire Part.
type Part struct {
	Text                *string
	InlineData          *[2]string
	InlineFilename      *string
	FileID              *string
	FunctionCall        []any // [name, args, callID?]
	FunctionResponse    []any
	ExecutableCode      []any // [lang, code]
	CodeExecutionResult []any // [outcome, output?]
	ExecutableCodeID    *string
	CodeResultID        *string
	ThoughtSignature    string
	Thought             bool
	RawWire             []any
	CompatArgsRewritten bool
	CompatNameRewritten bool
}

// ToWire encodes the part.
func (p *Part) ToWire() []any {
	if p == nil {
		return nil
	}
	if p.RawWire != nil {
		return append([]any{}, p.RawWire...)
	}
	var wire []any
	if p.Thought {
		SetAt(&wire, PartThoughtAltFlag, 1)
	}
	if p.ThoughtSignature != "" {
		sig := p.ThoughtSignature
		if sig != SkipThoughtSignature {
			sig = NormalizeStandardBase64(sig, true)
		}
		SetAt(&wire, PartThoughtSignature, sig)
	}
	if p.FileID != nil && *p.FileID != "" {
		SetAt(&wire, PartFileData, []any{*p.FileID})
	}
	if p.InlineData != nil {
		inline := []any{p.InlineData[0], NormalizeInlineBase64(p.InlineData[1])}
		if fn := wireInlineFilename(p.InlineFilename); fn != nil {
			SetAt(&inline, InlineFilenameSlot, *fn)
		}
		SetAt(&wire, PartInlineData, Compact(inline, -1))
	}
	if len(p.FunctionCall) > 0 {
		name := WireFunctionName(stringValue(p.FunctionCall[0]))
		args := any(map[string]any{})
		if len(p.FunctionCall) > 1 {
			args = p.FunctionCall[1]
		}
		call := []any{name, EncodeWireArgs(args)}
		if len(p.FunctionCall) > 2 {
			if id, ok := p.FunctionCall[2].(string); ok && id != "" {
				call = append(call, id)
			}
		}
		SetAt(&wire, PartFunctionCallAlt, call)
	}
	if len(p.FunctionResponse) > 0 {
		name := WireFunctionName(stringValue(p.FunctionResponse[0]))
		resp := any(map[string]any{})
		if len(p.FunctionResponse) > 1 {
			resp = p.FunctionResponse[1]
		}
		out := []any{name, EncodeWireArgs(resp)}
		if len(p.FunctionResponse) > 2 {
			if id, ok := p.FunctionResponse[2].(string); ok && id != "" {
				out = append(out, id)
			}
		}
		SetAt(&wire, PartFunctionResponseAlt, out)
	}
	if len(p.ExecutableCode) > 0 {
		lang := "PYTHON"
		if len(p.ExecutableCode) > 0 {
			lang = stringValue(p.ExecutableCode[0])
		}
		code := ""
		if len(p.ExecutableCode) > 1 {
			code = stringValue(p.ExecutableCode[1])
		}
		langCode := 0
		if strings.EqualFold(strings.ToUpper(lang), "PYTHON") || lang == "1" {
			langCode = 1
		}
		codeWire := []any{langCode, code}
		if p.ExecutableCodeID != nil && *p.ExecutableCodeID != "" {
			codeWire = append(codeWire, *p.ExecutableCodeID)
		}
		SetAt(&wire, PartExecutableCode, codeWire)
	}
	if len(p.CodeExecutionResult) > 0 {
		outcome := p.CodeExecutionResult[0]
		var output any
		if len(p.CodeExecutionResult) > 1 {
			output = p.CodeExecutionResult[1]
		}
		outcomeCode := 1
		recognized := false
		if n, ok := asInt(outcome); ok {
			if _, valid := CodeResultOutcomes[n]; valid || output != nil {
				outcomeCode = n
				recognized = true
			}
		} else if s, ok := outcome.(string); ok {
			if code, exists := CodeResultTags[strings.ToUpper(strings.TrimSpace(s))]; exists {
				outcomeCode = code
				recognized = true
			}
		}
		if !recognized && output == nil {
			outcomeCode = 1
		}
		resultWire := []any{outcomeCode}
		if output != nil || (p.CodeResultID != nil && *p.CodeResultID != "") {
			resultWire = append(resultWire, output)
		}
		if p.CodeResultID != nil && *p.CodeResultID != "" {
			resultWire = append(resultWire, *p.CodeResultID)
		}
		SetAt(&wire, PartCodeResult, resultWire)
	}
	if p.Text != nil {
		if len(wire) == 0 {
			return []any{nil, *p.Text}
		}
		SetAt(&wire, PartText, *p.Text)
	}
	return Compact(wire, -1)
}

func stringValue(v any) string {
	switch x := v.(type) {
	case string:
		return x
	case nil:
		return ""
	default:
		return strings.TrimSpace(strings.Trim(CompactJSON(x), "\""))
	}
}

// EncodeWireArgs wraps a dict into the JSPB struct form.
func EncodeWireArgs(value any) any {
	if m, ok := value.(map[string]any); ok {
		return []any{EncodeWireStructFields(m)}
	}
	return value
}

// EncodeWireStructFields encodes an ordered struct.
func EncodeWireStructFields(d map[string]any) []any {
	keys := make([]string, 0, len(d))
	for k := range d {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	out := make([]any, 0, len(keys))
	for _, k := range keys {
		out = append(out, []any{k, EncodeWireValue(d[k])})
	}
	return out
}

// EncodeWireValue encodes one JSPB value.
func EncodeWireValue(value any) any {
	switch v := value.(type) {
	case nil:
		return []any{0}
	case bool:
		return []any{nil, nil, nil, v}
	case int:
		return []any{nil, v}
	case int64:
		return []any{nil, v}
	case float64:
		return []any{nil, v}
	case json.Number:
		return []any{nil, v}
	case string:
		return []any{nil, nil, v}
	case map[string]any:
		return []any{nil, nil, nil, nil, []any{EncodeWireStructFields(v)}}
	case []any:
		items := make([]any, 0, len(v))
		for _, item := range v {
			items = append(items, EncodeWireValue(item))
		}
		return []any{nil, nil, nil, nil, nil, []any{items}}
	default:
		return []any{nil, nil, stringValue(v)}
	}
}

// Content is a role plus ordered parts.
type Content struct {
	Role  string
	Parts []*Part
}

// ToWire encodes the content.
func (c *Content) ToWire() []any {
	if c == nil {
		return nil
	}
	parts := make([]any, 0, len(c.Parts))
	for _, p := range c.Parts {
		if p == nil {
			continue
		}
		parts = append(parts, p.ToWire())
	}
	return []any{parts, c.Role}
}

// FromUserPrompt builds a user content.
func FromUserPrompt(prompt string, images [][2]string) *Content {
	c := &Content{Role: "user"}
	for _, img := range images {
		inline := img
		c.Parts = append(c.Parts, &Part{InlineData: &inline})
	}
	text := prompt
	c.Parts = append(c.Parts, &Part{Text: &text})
	return c
}

// Request is the typed upstream request.
type Request struct {
	Model             string
	Contents          []*Content
	SafetySettings    []any
	GenerationConfig  *GenerationConfig
	Snapshot          *string
	SystemInstruction *Content
	Tools             []any
	EvergreenModelURI *string
	RequestFlag       *int
	SessionToken      *string
	Location          []any
	RawBody           []any
}

// EncodeJSON is a helper to marshal arbitrary values compactly.
func EncodeJSON(v any) string { return CompactJSON(v) }
