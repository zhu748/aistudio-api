package wire

import (
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"math"
	"strconv"
	"strings"
	"unicode/utf8"

	"aistudioapi/internal/domain"
)

// ParsedPart is a decoded response part.
type ParsedPart struct {
	Text                string
	TextPresent         bool
	InlineData          *[2]string
	Thought             bool
	FunctionCall        map[string]any
	FunctionResponse    map[string]any
	ThoughtSignature    string
	ExecutableCode      any
	CodeExecutionResult any
	FileData            map[string]string
	VideoMetadata       map[string]any
}

var roleNames = map[string]bool{"model": true, "user": true, "system": true, "assistant": true}

// ParseResponsePart decodes a single wire part.
func ParseResponsePart(raw any) ParsedPart {
	row, ok := raw.([]any)
	if !ok {
		return ParsedPart{}
	}
	if len(row) == 2 && row[0] == nil {
		if s, ok := row[1].(string); ok {
			return ParsedPart{Text: s, TextPresent: true}
		}
	}
	if len(row) > 0 {
		if _, ok := row[0].([]any); ok {
			return ParsedPart{}
		}
	}
	if len(row) == 2 {
		if s, ok := row[1].(string); ok && roleNames[s] {
			first := row[0]
			if _, isList := first.([]any); isList {
				return ParsedPart{}
			}
			if fs, ok := first.(string); ok && roleNames[fs] {
				return ParsedPart{}
			}
		}
	}

	part := ParsedPart{Thought: partIsThought(row)}
	if inline, ok := GetAt(row, PartInlineData).([]any); ok && len(inline) >= 2 {
		part.InlineData = &[2]string{stringValue(inline[0]), stringValue(inline[1])}
	}
	part.FunctionCall = coerceStructuralPayload(GetAt(row, PartFunctionCall), "functionCall")
	if part.FunctionCall == nil {
		part.FunctionCall = coerceStructuralPayload(GetAt(row, PartFunctionCallAlt), "functionCall")
	}
	if s, ok := GetAt(row, PartThoughtSignature).(string); ok {
		part.ThoughtSignature = s
	}
	if part.FunctionCall != nil {
		if part.ThoughtSignature != "" {
			part.FunctionCall["thought_signature"] = part.ThoughtSignature
		}
		if rawCall, ok := part.FunctionCall["raw"].([]any); ok && len(rawCall) > 2 {
			if id, ok := rawCall[2].(string); ok {
				part.FunctionCall["call_id"] = id
			}
		}
	}
	part.FunctionResponse = coerceStructuralPayload(GetAt(row, PartFunctionResponse), "functionResponse")
	if part.FunctionResponse == nil {
		part.FunctionResponse = coerceStructuralPayload(GetAt(row, PartFunctionResponseAlt), "functionResponse")
	}
	part.ExecutableCode = GetAt(row, PartExecutableCode)
	part.CodeExecutionResult = GetAt(row, PartCodeResult)
	if len(row) > PartFileData {
		part.FileData = fileData(row[PartFileData])
	}
	if len(row) > PartVideoMetadata {
		part.VideoMetadata = videoMetadata(row[PartVideoMetadata])
	}
	if s, ok := GetAt(row, PartText).(string); ok {
		part.Text = s
		part.TextPresent = true
	}
	return part
}

func partIsThought(row []any) bool {
	if thought, ok := GetAt(row, PartThoughtFlag).(bool); ok {
		return thought
	}
	if thought, ok := GetAt(row, PartThoughtLead).(bool); ok {
		return thought
	}
	level, _ := asInt(GetAt(row, PartThoughtAltFlag))
	return level == 1
}

func coerceStructuralPayload(raw any, payloadType string) map[string]any {
	switch raw.(type) {
	case []any, map[string]any:
		return coerceWirePayload(raw, payloadType)
	}
	return nil
}

func coerceWirePayload(raw any, payloadType string) map[string]any {
	if raw == nil {
		return nil
	}
	if m, ok := raw.(map[string]any); ok {
		out := map[string]any{}
		for k, v := range m {
			out[k] = v
		}
		if _, ok := out["type"]; !ok {
			out["type"] = payloadType
		}
		return out
	}
	list, ok := raw.([]any)
	if !ok {
		return map[string]any{"type": payloadType, "raw": raw}
	}
	out := map[string]any{}
	if payloadType == "functionCall" && len(list) > 1 {
		if _, ok := list[1].(string); ok {
			out["argument_text"] = list[1]
		}
	}
	out["type"] = payloadType
	out["raw"] = list
	if len(list) > 0 {
		if s, ok := list[0].(string); ok {
			out["name"] = s
		}
	}
	if len(list) > 1 {
		second := list[1]
		switch v := second.(type) {
		case map[string]any:
			out["args"] = v
		case []any:
			out["args"] = decodeWireStruct(v, 0)
		case string:
			trimmed := strings.TrimSpace(v)
			if strings.HasPrefix(trimmed, "{") || strings.HasPrefix(trimmed, "[") {
				var parsed any
				dec := json.NewDecoder(strings.NewReader(trimmed))
				dec.UseNumber()
				if err := dec.Decode(&parsed); err == nil {
					out["args"] = parsed
				} else {
					out["arguments"] = v
				}
			} else {
				out["arguments"] = v
			}
		default:
			if v != nil {
				out["args"] = v
			}
		}
	}
	if len(list) > 2 {
		if id, ok := list[2].(string); ok {
			out["call_id"] = id
		}
	}
	return out
}

func isWireValue(v any) bool {
	list, ok := v.([]any)
	if !ok || len(list) == 0 {
		return false
	}
	if list[0] == nil {
		return true
	}
	if n, ok := asInt(list[0]); ok && n == 0 && len(list) == 1 {
		return true
	}
	return false
}

const maxWireDepth = 100

func decodeWireStruct(raw any, depth int) map[string]any {
	if m, ok := raw.(map[string]any); ok {
		return m
	}
	list, ok := raw.([]any)
	if !ok || len(list) == 0 || depth >= maxWireDepth {
		return map[string]any{}
	}
	if len(list) >= 2 {
		if key, ok := list[0].(string); ok {
			return map[string]any{key: decodeWireValue(list[1], depth+1)}
		}
	}
	entries := list
	for len(entries) == 1 {
		inner, ok := entries[0].([]any)
		if !ok || (len(inner) >= 2 && isString(inner[0])) {
			break
		}
		entries = inner
	}
	result := map[string]any{}
	for _, item := range entries {
		if pair, ok := item.([]any); ok && len(pair) >= 2 {
			if key, ok := pair[0].(string); ok {
				result[key] = decodeWireValue(pair[1], depth+1)
			}
		}
	}
	return result
}

func decodeWireList(raw any, depth int) []any {
	list, ok := raw.([]any)
	if !ok || len(list) == 0 || depth >= maxWireDepth {
		return []any{}
	}
	items := list
	if len(list) == 1 {
		if inner, ok := list[0].([]any); ok && !isWireValue(inner) {
			items = inner
		}
	}
	out := make([]any, 0, len(items))
	for _, item := range items {
		out = append(out, decodeWireValue(item, depth+1))
	}
	return out
}

func decodeWireValue(value any, depth int) any {
	list, ok := value.([]any)
	if !ok {
		return value
	}
	if len(list) == 0 {
		return []any{}
	}
	if depth >= maxWireDepth {
		return nil
	}
	if len(list) == 1 {
		if n, ok := asInt(list[0]); ok && n == 0 {
			return nil
		}
	}
	if len(list) >= 2 {
		switch n := list[1].(type) {
		case int, int64, float64, json.Number:
			_ = n
			return list[1]
		}
	}
	if len(list) >= 3 {
		if s, ok := list[2].(string); ok {
			return s
		}
	}
	if len(list) >= 4 && list[3] != nil {
		if b, ok := list[3].(bool); ok {
			return b
		}
		if n, ok := asInt(list[3]); ok && (n == 0 || n == 1) {
			return n == 1
		}
	}
	if len(list) >= 5 && list[4] != nil {
		return decodeWireStruct(list[4], depth+1)
	}
	if len(list) >= 6 && list[5] != nil {
		return decodeWireList(list[5], depth+1)
	}
	if len(list) >= 3 && list[2] != nil {
		return list[2]
	}
	out := make([]any, 0, len(list))
	for _, item := range list {
		out = append(out, decodeWireValue(item, depth+1))
	}
	return out
}

func fileData(raw any) map[string]string {
	var uri, mime any
	switch v := raw.(type) {
	case map[string]any:
		uri = v["fileUri"]
		if uri == nil {
			uri = v["file_uri"]
		}
		mime = v["mimeType"]
		if mime == nil {
			mime = v["mime_type"]
		}
	case []any:
		if len(v) > 0 {
			uri = v[0]
		}
		if len(v) > 1 {
			mime = v[1]
		}
	}
	uriStr, ok := uri.(string)
	if !ok || uriStr == "" {
		return nil
	}
	out := map[string]string{"fileUri": uriStr}
	if s, ok := mime.(string); ok && s != "" {
		out["mimeType"] = s
	}
	return out
}

func videoMetadata(raw any) map[string]any {
	m, ok := raw.(map[string]any)
	if !ok {
		return nil
	}
	out := map[string]any{}
	for field, alias := range map[string]string{"startOffset": "start_offset", "endOffset": "end_offset"} {
		v := m[field]
		if v == nil {
			v = m[alias]
		}
		if s, ok := v.(string); ok && s != "" {
			out[field] = s
		}
	}
	if fps, ok := coerceFloat(m["fps"]); ok {
		out["fps"] = fps
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func coerceFloat(v any) (float64, bool) {
	var f float64
	switch n := v.(type) {
	case float64:
		f = n
	case int:
		f = float64(n)
	case int64:
		f = float64(n)
	case json.Number:
		parsed, err := n.Float64()
		if err != nil {
			return 0, false
		}
		f = parsed
	default:
		return 0, false
	}
	if math.IsNaN(f) || math.IsInf(f, 0) {
		return 0, false
	}
	return f, true
}

// WireFileID reads a file id from the positional wire format.
func WireFileID(row []any) *string {
	slot := GetAt(row, PartFileData)
	if list, ok := slot.([]any); ok && len(list) > 0 {
		if s, ok := list[0].(string); ok {
			return &s
		}
	}
	return nil
}

// ParseUsageMetadata reads one usage snapshot.
func ParseUsageMetadata(raw any, previous map[string]any) map[string]any {
	list, ok := raw.([]any)
	if !ok {
		return map[string]any{}
	}
	prompt, promptOK := coerceInt(GetAt(list, UsagePromptTokens))
	visible, visibleOK := coerceInt(GetAt(list, UsageVisibleTokens))
	total, totalOK := coerceInt(GetAt(list, UsageTotalTokens))
	cached, cachedOK := coerceInt(GetAt(list, UsageCachedTokens))
	reasoning, reasoningOK := coerceInt(GetAt(list, UsageReasoningTokens))
	if !promptOK && !visibleOK && !reasoningOK && !totalOK && !cachedOK {
		return map[string]any{}
	}
	// Meters can arrive in separate chunks. Preserve omitted counters, but
	// never replace an explicit zero with a value from an earlier snapshot.
	if !promptOK {
		prompt, promptOK = previous["prompt_tokens"].(int)
	}
	if !cachedOK {
		cached, cachedOK = previous["cached_tokens"].(int)
	}
	previousDetails, _ := previous["completion_tokens_details"].(map[string]any)
	if _, ok := previous["completion_tokens"]; !ok {
		previousDetails = nil
	}
	if !visibleOK {
		visible, visibleOK = previousDetails["visible_tokens"].(int)
	}
	if !reasoningOK {
		reasoning, reasoningOK = previousDetails["reasoning_tokens"].(int)
	}
	if visible > math.MaxInt-reasoning {
		return map[string]any{}
	}
	completion := visible + reasoning
	completionOK := visibleOK || reasoningOK
	if !totalOK && promptOK && completionOK && prompt <= math.MaxInt-completion {
		total = prompt + completion
		totalOK = true
	}
	out := map[string]any{}
	if promptOK {
		out["prompt_tokens"] = prompt
	}
	if completionOK {
		out["completion_tokens"] = completion
	}
	if totalOK {
		out["total_tokens"] = total
	}
	if cachedOK {
		out["cached_tokens"] = cached
	}
	if details := GetAt(list, UsagePromptDetails); details != nil {
		out["prompt_tokens_details"] = details
	} else if details := previous["prompt_tokens_details"]; details != nil {
		out["prompt_tokens_details"] = details
	}
	details := map[string]any{"reasoning_tokens": 0, "visible_tokens": 0}
	if reasoningOK {
		details["reasoning_tokens"] = reasoning
	}
	if visibleOK {
		details["visible_tokens"] = visible
	}
	out["completion_tokens_details"] = details
	return out
}

// ParseChunkUsage reads usage from a chunk row.
func ParseChunkUsage(chunk any, previous map[string]any) map[string]any {
	list, ok := chunk.([]any)
	if !ok {
		return map[string]any{}
	}
	return ParseUsageMetadata(GetAt(list, ChunkUsage), previous)
}

// Usage counters must be nonnegative and representable on this platform.
func coerceInt(v any) (int, bool) {
	var value int
	switch n := v.(type) {
	case int:
		value = n
	case int64:
		if n > math.MaxInt || n < 0 {
			return 0, false
		}
		value = int(n)
	case float64:
		if n < 0 || n != math.Trunc(n) || n >= float64(uint64(math.MaxInt)+1) {
			return 0, false
		}
		value = int(n)
	case json.Number:
		return coerceInt(string(n))
	case string:
		i, err := strconv.Atoi(strings.TrimSpace(n))
		if err != nil {
			return 0, false
		}
		value = i
	default:
		return 0, false
	}
	if value < 0 {
		return 0, false
	}
	return value, true
}

func isString(v any) bool {
	_, ok := v.(string)
	return ok
}

// WireSizeEstimate approximates the JSON size of a value.
func WireSizeEstimate(v any) int {
	switch x := v.(type) {
	case string:
		return len(x) + 2
	case map[string]any:
		total := 0
		for k, val := range x {
			total += len(k) + 4 + WireSizeEstimate(val)
		}
		return total
	case []any:
		total := 2
		for _, item := range x {
			total += WireSizeEstimate(item) + 1
		}
		return total
	case nil, bool:
		return 4
	case int, int64:
		return 8
	case float64, json.Number:
		return 16
	default:
		return 32
	}
}

// ParseResponseChunk parses a single response chunk row into a candidate.
func ParseResponseChunk(chunk []any) *domain.Candidate {
	candidate := &domain.Candidate{OrderedParts: []domain.ResponsePart{}}
	if len(chunk) == 0 {
		return candidate
	}
	container, ok := chunk[0].([]any)
	if !ok || len(container) == 0 {
		return candidate
	}
	rawCandidate, ok := container[0].([]any)
	if !ok {
		return candidate
	}
	var rawParts []any
	if len(rawCandidate) > 0 {
		if content, ok := rawCandidate[0].([]any); ok && len(content) > 0 {
			rawParts, _ = content[0].([]any)
		}
	}
	var textParts, thinkingParts, codeOutputs []string
	var images, reasoningImages []domain.GeneratedImage
	var functionCalls, functionResponses []map[string]any
	thoughtSignature := ""
	ordered := []domain.ResponsePart{}
	for _, rawPart := range rawParts {
		if list, ok := rawPart.([]any); ok {
			candidate.RawParts = append(candidate.RawParts, list)
		}
		part := ParseResponsePart(rawPart)
		dp := domain.ResponsePart{
			Text: part.Text, TextPresent: part.TextPresent, InlineData: part.InlineData,
			Thought: part.Thought, FunctionCall: part.FunctionCall, FunctionResponse: part.FunctionResponse,
			ThoughtSignature: part.ThoughtSignature, ExecutableCode: part.ExecutableCode,
			CodeExecutionResult: part.CodeExecutionResult, FileData: part.FileData, VideoMetadata: part.VideoMetadata,
		}
		if part.InlineData != nil {
			img := &domain.GeneratedImage{Mime: part.InlineData[0], RawB64: part.InlineData[1], ThoughtSignature: part.ThoughtSignature}
			dp.Image = img
			if part.Thought {
				reasoningImages = append(reasoningImages, *img)
			} else {
				images = append(images, *img)
			}
		}
		for _, code := range []any{part.ExecutableCode, part.CodeExecutionResult} {
			switch v := code.(type) {
			case []any:
				if len(v) > 1 {
					if s, ok := v[1].(string); ok {
						codeOutputs = append(codeOutputs, s)
					}
				}
			case string:
				if v != "" {
					codeOutputs = append(codeOutputs, v)
				}
			}
		}
		if part.FunctionCall != nil {
			functionCalls = append(functionCalls, part.FunctionCall)
		}
		if part.FunctionResponse != nil {
			functionResponses = append(functionResponses, part.FunctionResponse)
		}
		if part.ThoughtSignature != "" {
			thoughtSignature = part.ThoughtSignature
		}
		if part.Text != "" {
			if part.Thought {
				thinkingParts = append(thinkingParts, part.Text)
			} else {
				textParts = append(textParts, part.Text)
			}
		}
		if part.TextPresent || dp.Image != nil || part.FileData != nil || part.VideoMetadata != nil ||
			part.FunctionCall != nil || part.FunctionResponse != nil || part.ThoughtSignature != "" ||
			part.ExecutableCode != nil || part.CodeExecutionResult != nil {
			ordered = append(ordered, dp)
		}
	}
	candidate.Text = strings.Join(textParts, "")
	candidate.Thinking = strings.Join(thinkingParts, "")
	candidate.Images = images
	candidate.ReasoningImages = reasoningImages
	candidate.FunctionCalls = functionCalls
	candidate.FunctionResponses = functionResponses
	candidate.ThoughtSignature = thoughtSignature
	candidate.CodeOutput = strings.Join(codeOutputs, "\n")
	candidate.OrderedParts = ordered
	if len(rawCandidate) > CandFinishReason {
		if n, ok := asInt(rawCandidate[CandFinishReason]); ok {
			candidate.FinishReason = n
			candidate.FinishReasonSet = true
		}
	}
	if len(rawCandidate) > CandFinishMessage {
		if s, ok := rawCandidate[CandFinishMessage].(string); ok {
			candidate.FinishMessage = s
		}
	}
	if len(rawCandidate) > CandSafetyRatings {
		if ratings, ok := rawCandidate[CandSafetyRatings].([]any); ok {
			for _, item := range ratings {
				switch r := item.(type) {
				case map[string]any:
					candidate.SafetyRatings = append(candidate.SafetyRatings, r)
				case []any:
					if converted := parseWireSafetyRating(r); converted != nil {
						candidate.SafetyRatings = append(candidate.SafetyRatings, converted)
					}
				}
			}
		}
	}
	if len(rawCandidate) > CandGroundingMetadata {
		if sources := parseGroundingSources(rawCandidate[CandGroundingMetadata]); len(sources) > 0 {
			candidate.Sources = sources
		}
	}
	return candidate
}

var wireHarmCategoryNames = map[int]string{
	7:  "HARM_CATEGORY_HARASSMENT",
	8:  "HARM_CATEGORY_HATE_SPEECH",
	9:  "HARM_CATEGORY_SEXUALLY_EXPLICIT",
	10: "HARM_CATEGORY_DANGEROUS_CONTENT",
	11: "HARM_CATEGORY_CIVIC_INTEGRITY",
}

var wireHarmProbabilityNames = map[int]string{
	0: "HARM_PROBABILITY_UNSPECIFIED",
	1: "NEGLIGIBLE",
	2: "LOW",
	3: "MEDIUM",
	4: "HIGH",
}

func parseWireSafetyRating(row []any) map[string]any {
	if len(row) < 2 {
		return nil
	}
	catCode, ok1 := asInt(row[0])
	probCode, ok2 := asInt(row[1])
	if !ok1 || !ok2 {
		return nil
	}
	catName, ok := wireHarmCategoryNames[catCode]
	if !ok {
		return nil
	}
	probName, ok := wireHarmProbabilityNames[probCode]
	if !ok {
		probName = "HARM_PROBABILITY_UNSPECIFIED"
	}
	out := map[string]any{
		"category":    catName,
		"probability": probName,
	}
	if len(row) > 3 {
		if blocked, ok := row[3].(bool); ok {
			out["blocked"] = blocked
		}
	}
	return out
}

func parseGroundingSources(raw any) []map[string]any {
	var out []map[string]any
	seen := map[string]bool{}
	var walk func(v any, depth int)
	walk = func(v any, depth int) {
		if depth > 12 || v == nil {
			return
		}
		switch x := v.(type) {
		case map[string]any:
			if uri, _ := x["uri"].(string); uri != "" && !seen[uri] {
				seen[uri] = true
				entry := map[string]any{"uri": uri}
				if title, _ := x["title"].(string); title != "" {
					entry["title"] = title
				}
				out = append(out, entry)
			}
			for _, val := range x {
				walk(val, depth+1)
			}
		case []any:
			if len(x) >= 2 {
				if uri, ok := x[0].(string); ok && (strings.HasPrefix(uri, "http://") || strings.HasPrefix(uri, "https://")) {
					if !seen[uri] {
						seen[uri] = true
						entry := map[string]any{"uri": uri}
						if title, ok := x[1].(string); ok && title != "" {
							entry["title"] = title
						}
						out = append(out, entry)
					}
					return
				}
			}
			for _, item := range x {
				walk(item, depth+1)
			}
		}
	}
	walk(raw, 0)
	return out
}

// RecoveredResponseText projects a repaired EOF row to visible text only.
// The missing bytes can change the interpretation of every other field.
func RecoveredResponseText(row []any) []domain.ResponsePart {
	candidates, _ := GetAt(row, ChunkCandidates).([]any)
	candidate, _ := GetAt(candidates, 0).([]any)
	content, _ := GetAt(candidate, CandContent).([]any)
	parts, _ := GetAt(content, 0).([]any)
	var recovered []domain.ResponsePart
	for _, raw := range parts {
		part, _ := raw.([]any)
		if text, ok := GetAt(part, PartText).(string); ok && text != "" {
			recovered = append(recovered, domain.ResponsePart{Text: text, TextPresent: true, Thought: partIsThought(part)})
		}
	}
	return recovered
}

// ExtractOuterJSON extracts outer JSON documents from a response body.
func ExtractOuterJSON(raw string) []any {
	trimmed := strings.TrimFunc(raw, isPySpace)
	if rest, ok := strings.CutPrefix(trimmed, ")]}'"); ok {
		trimmed = strings.TrimLeftFunc(rest, isPySpace)
	}
	decodeOne := func(doc string) (any, bool) {
		if doc == "" {
			return nil, false
		}
		dec := json.NewDecoder(strings.NewReader(doc))
		dec.UseNumber()
		var value any
		// The caller stripped surrounding framing. A valid JSON prefix is not
		// a complete record, and adjacent documents require an actual newline.
		if err := dec.Decode(&value); err != nil || dec.InputOffset() != int64(len(doc)) {
			return nil, false
		}
		return value, true
	}
	if value, ok := decodeOne(trimmed); ok {
		return []any{value}
	}
	if !strings.Contains(trimmed, "\n") {
		return nil
	}
	var results []any
	for line := range strings.SplitSeq(trimmed, "\n") {
		if value, ok := decodeOne(strings.TrimFunc(line, isPySpace)); ok {
			results = append(results, value)
		}
	}
	return results
}

// ErrInvalidJSONUTF8 means the buffered upstream response contained invalid UTF-8.
var ErrInvalidJSONUTF8 = errors.New("invalid UTF-8 in upstream JSON response")

// ParseTextOutput parses a buffered upstream response.
func ParseTextOutput(raw string) (*domain.ModelOutput, error) {
	// encoding/json silently replaces invalid input bytes with U+FFFD.
	if !utf8.ValidString(raw) {
		return nil, ErrInvalidJSONUTF8
	}
	if err := ValidateJSONSurrogates(raw, false); err != nil {
		return nil, err
	}
	output := &domain.ModelOutput{RawResponse: raw}
	parts := ExtractOuterJSON(raw)
	if len(parts) == 0 {
		return output, nil
	}
	var chunks [][]any
	for _, outer := range parts {
		chunks = append(chunks, iterResponseChunks(outer)...)
	}
	if len(chunks) == 0 {
		return output, nil
	}
	merged := &domain.Candidate{}
	var textParts, thinkingParts, codeParts []string
	retainParts := true
	replayBytes := 0
	sawCandidate := false
	for chunkIndex, chunk := range chunks {
		usage := ParseChunkUsage(chunk, output.Usage)
		if len(usage) > 0 {
			output.Usage = usage
		}
		if rid := ResponseChunkID(chunk); rid != "" {
			output.ResponseID = rid
		}
		if GetAt(chunk, ChunkCandidates) == nil {
			continue
		}
		sawCandidate = true
		parsed := ParseResponseChunk(chunk)
		for i := range parsed.OrderedParts {
			parsed.OrderedParts[i].WireChunk = chunkIndex
			merged.OrderedParts = append(merged.OrderedParts, parsed.OrderedParts[i])
		}
		if len(parsed.Images) > 0 || len(parsed.ReasoningImages) > 0 || len(parsed.FunctionResponses) > 0 {
			retainParts = false
			merged.RawParts = nil
		}
		if retainParts {
			for _, wire := range parsed.RawParts {
				replayBytes += WireSizeEstimate(wire)
				if replayBytes > 4*1024*1024 || len(merged.RawParts) >= 16384 {
					merged.RawParts = nil
					retainParts = false
					break
				}
				merged.RawParts = append(merged.RawParts, wire)
			}
		}
		if parsed.HasContent() || parsed.Thinking != "" || len(parsed.ReasoningImages) > 0 {
			merged.FinishReason = 0
			merged.FinishReasonSet = false
			merged.ToolInterrupted = false
		}
		if parsed.Text != "" {
			textParts = append(textParts, parsed.Text)
		}
		if parsed.Thinking != "" {
			thinkingParts = append(thinkingParts, parsed.Thinking)
		}
		merged.Images = append(merged.Images, parsed.Images...)
		merged.ReasoningImages = append(merged.ReasoningImages, parsed.ReasoningImages...)
		merged.FunctionCalls = append(merged.FunctionCalls, parsed.FunctionCalls...)
		merged.FunctionResponses = append(merged.FunctionResponses, parsed.FunctionResponses...)
		if len(parsed.Sources) > 0 {
			merged.Sources = append(merged.Sources, parsed.Sources...)
		}
		if parsed.ThoughtSignature != "" {
			merged.ThoughtSignature = parsed.ThoughtSignature
		}
		if parsed.CodeOutput != "" {
			codeParts = append(codeParts, parsed.CodeOutput)
		}
		if parsed.FinishReasonSet && parsed.FinishReason != 0 && parsed.FinishReason != FinishContinuing {
			merged.FinishReason = parsed.FinishReason
			merged.FinishReasonSet = true
			if parsed.FinishReason != FinishStop {
				merged.ToolInterrupted = true
			}
		}
		if parsed.FinishMessage != "" {
			merged.FinishMessage = parsed.FinishMessage
		}
		if len(parsed.SafetyRatings) > 0 {
			merged.SafetyRatings = parsed.SafetyRatings
		}
	}
	merged.Text = strings.Join(textParts, "")
	merged.Thinking = strings.Join(thinkingParts, "")
	merged.CodeOutput = strings.Join(codeParts, "\n")
	merged.OrderedParts = mergeAudioResponseParts(merged.OrderedParts)
	merged.Images = mergeAudioImages(merged.Images)
	merged.ReasoningImages = mergeAudioImages(merged.ReasoningImages)
	if sawCandidate {
		output.Candidates = []domain.Candidate{*merged}
	}
	return output, nil
}

// ResponseChunkID returns the response ID carried by a complete upstream row.
func ResponseChunkID(row []any) string {
	if len(row) > ChunkResponseID {
		if s, ok := row[ChunkResponseID].(string); ok {
			return s
		}
	}
	return ""
}

func hasCandidateEnvelope(row []any) bool {
	if len(row) == 0 {
		return false
	}
	container, ok := row[0].([]any)
	if !ok {
		return false
	}
	if len(container) == 0 {
		return true
	}
	candidate, ok := container[0].([]any)
	if !ok || len(candidate) == 0 {
		return false
	}
	content := GetAt(candidate, 0)
	if list, ok := content.([]any); ok && len(list) > 0 {
		parts, partsOK := list[0].([]any)
		if len(list) > 1 {
			if _, ok := list[1].(string); ok {
				return true
			}
		}
		if len(list) == 1 {
			if !partsOK || len(parts) == 0 {
				return true
			}
			first, ok := parts[0].([]any)
			return ok && len(first) > 0 && !isAnyList(first[0])
		}
	}
	return content == nil && len(candidate) >= 2 && len(candidate) <= 5 &&
		isStrictInt(candidate[1]) && (len(candidate) == 2 || candidate[2] == nil)
}

func isAnyList(v any) bool {
	_, ok := v.([]any)
	return ok
}

func isStrictInt(v any) bool {
	switch v.(type) {
	case int, int64, json.Number:
		return true
	case float64:
		return true
	}
	return false
}

func usableChunk(row []any) bool {
	if len(row) == 0 {
		return false
	}
	if _, ok := row[0].([]any); ok {
		return true
	}
	if row[0] == nil && (ResponseChunkID(row) != "" || len(ParseChunkUsage(row, nil)) > 0) {
		return true
	}
	return false
}

func iterResponseChunks(outer any) [][]any {
	list, ok := outer.([]any)
	if !ok || len(list) == 0 {
		return nil
	}
	depth := 0
	for depth < 2 {
		first := list[0]
		if first == nil {
			if usableChunk(list) {
				return [][]any{list}
			}
			return nil
		}
		if hasCandidateEnvelope(list) {
			return [][]any{list}
		}
		if len(list) == 1 {
			if inner, ok := first.([]any); ok {
				list = inner
				depth++
				continue
			}
		}
		break
	}
	first := list[0]
	if firstList, ok := first.([]any); ok && len(firstList) > 0 && (firstList[0] == nil || hasCandidateEnvelope(firstList)) {
		allLists := true
		for _, item := range list {
			if _, ok := item.([]any); !ok {
				allLists = false
				break
			}
		}
		if allLists {
			var out [][]any
			for _, item := range list {
				if row, ok := item.([]any); ok && usableChunk(row) {
					out = append(out, row)
				}
			}
			return out
		}
	}
	var candidates [][]any
	for _, item := range list {
		if row, ok := item.([]any); ok && len(row) > 0 {
			if _, ok := row[0].([]any); ok {
				candidates = append(candidates, row)
			}
		}
	}
	if len(candidates) > 1 || (depth == 1 && len(candidates) > 0) {
		return candidates
	}
	if usableChunk(list) {
		return [][]any{list}
	}
	return nil
}

const (
	ttsSampleRate = 24000
	ttsChannels   = 1
	ttsBitDepth   = 16
)

// PCMToWAV wraps raw PCM in a WAV header.
func PCMToWAV(pcm []byte) []byte {
	byteRate := ttsSampleRate * ttsChannels * ttsBitDepth / 8
	blockAlign := ttsChannels * ttsBitDepth / 8
	header := make([]byte, 44)
	copy(header[0:4], "RIFF")
	binary.LittleEndian.PutUint32(header[4:8], uint32(36+len(pcm)))
	copy(header[8:12], "WAVE")
	copy(header[12:16], "fmt ")
	binary.LittleEndian.PutUint32(header[16:20], 16)
	binary.LittleEndian.PutUint16(header[20:22], 1)
	binary.LittleEndian.PutUint16(header[22:24], uint16(ttsChannels))
	binary.LittleEndian.PutUint32(header[24:28], uint32(ttsSampleRate))
	binary.LittleEndian.PutUint32(header[28:32], uint32(byteRate))
	binary.LittleEndian.PutUint16(header[32:34], uint16(blockAlign))
	binary.LittleEndian.PutUint16(header[34:36], uint16(ttsBitDepth))
	copy(header[36:40], "data")
	binary.LittleEndian.PutUint32(header[40:44], uint32(len(pcm)))
	return append(header, pcm...)
}

func isPCMAudio(mime string) bool {
	lower := strings.ToLower(strings.TrimSpace(mime))
	if !strings.HasPrefix(lower, "audio/") {
		return false
	}
	base := lower
	if idx := strings.IndexByte(base, ';'); idx >= 0 {
		base = strings.TrimSpace(base[:idx])
	}
	switch base {
	case "audio/wav", "audio/x-wav", "audio/wave":
		return false
	case "audio/l16", "audio/pcm", "audio/raw":
		return true
	}
	return strings.Contains(lower, "rate=24000")
}

func audioPayload(img domain.GeneratedImage) []byte {
	if img.RawB64 == "" {
		return nil
	}
	if b, err := base64.StdEncoding.DecodeString(img.RawB64); err == nil {
		return b
	}
	norm := NormalizeStandardBase64(img.RawB64, true)
	b, err := base64.StdEncoding.DecodeString(norm)
	if err != nil {
		return nil
	}
	return b
}

// MergeAudioImages merges raw PCM chunks into WAV.
func MergeAudioImages(images []domain.GeneratedImage) []domain.GeneratedImage {
	return mergeAudioImages(images)
}

func mergeAudioImages(images []domain.GeneratedImage) []domain.GeneratedImage {
	has := false
	for _, img := range images {
		if isPCMAudio(img.Mime) {
			has = true
			break
		}
	}
	if !has {
		return images
	}
	var merged []domain.GeneratedImage
	var pcm []byte
	var first *domain.GeneratedImage
	lastSig := ""
	flush := func() {
		if first == nil {
			return
		}
		sig := first.ThoughtSignature
		if lastSig != "" {
			sig = lastSig
		}
		if len(pcm) > 0 {
			merged = append(merged, domain.GeneratedImage{
				Mime:             "audio/wav",
				RawB64:           base64.StdEncoding.EncodeToString(PCMToWAV(pcm)),
				ThoughtSignature: sig,
			})
		} else {
			item := *first
			item.ThoughtSignature = sig
			merged = append(merged, item)
		}
		pcm = nil
		first = nil
		lastSig = ""
	}
	for i := range images {
		img := images[i]
		if isPCMAudio(img.Mime) {
			payload := audioPayload(img)
			if payload == nil {
				continue
			}
			if first == nil {
				first = &img
			}
			if img.ThoughtSignature != "" {
				lastSig = img.ThoughtSignature
			}
			pcm = append(pcm, payload...)
		} else {
			flush()
			merged = append(merged, img)
		}
	}
	flush()
	return merged
}

func mergeAudioResponseParts(parts []domain.ResponsePart) []domain.ResponsePart {
	has := false
	for _, p := range parts {
		if p.Image != nil && isPCMAudio(p.Image.Mime) {
			has = true
			break
		}
	}
	if !has {
		return parts
	}
	var result []domain.ResponsePart
	var buffer []domain.ResponsePart
	flush := func() {
		if len(buffer) == 0 {
			return
		}
		var payloads []byte
		lastSig := ""
		for _, b := range buffer {
			if b.ThoughtSignature != "" {
				lastSig = b.ThoughtSignature
			}
			if b.Image == nil {
				continue
			}
			if b.Image.ThoughtSignature != "" {
				lastSig = b.Image.ThoughtSignature
			}
			if data := audioPayload(*b.Image); data != nil {
				payloads = append(payloads, data...)
			}
		}
		head := buffer[0]
		if head.Image != nil {
			sig := head.Image.ThoughtSignature
			if lastSig != "" {
				sig = lastSig
			}
			if len(payloads) > 0 {
				head.Image = &domain.GeneratedImage{
					Mime:             "audio/wav",
					RawB64:           base64.StdEncoding.EncodeToString(PCMToWAV(payloads)),
					ThoughtSignature: sig,
				}
				head.InlineData = &[2]string{head.Image.Mime, head.Image.RawB64}
				head.ThoughtSignature = sig
			}
			result = append(result, head)
		}
		buffer = nil
	}
	for _, p := range parts {
		if p.Image != nil && isPCMAudio(p.Image.Mime) {
			buffer = append(buffer, p)
		} else {
			flush()
			result = append(result, p)
		}
	}
	flush()
	return result
}
