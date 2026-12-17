// Package wire implements the AI Studio Protobuf-over-JSON (JSPB) codec.
package wire

import (
	"bytes"
	"encoding/json"
)

// Top-level request indexes.
const (
	IdxModel             = 0
	IdxContents          = 1
	IdxSafetySettings    = 2
	IdxGenerationConfig  = 3
	IdxSnapshot          = 4
	IdxSystemInstruction = 5
	IdxTools             = 6
	IdxEvergreenModelURI = 7
	IdxRequestFlag       = 10
	IdxSessionToken      = 11
	IdxRequestContext    = 13
)

// Part indexes.
const (
	PartThoughtLead         = 0
	PartText                = 1
	PartInlineData          = 2
	PartFunctionCall        = 3
	PartFunctionResponse    = 4
	PartFileData            = 5
	PartExecutableCode      = 8
	PartCodeResult          = 9
	PartThoughtFlag         = 10
	PartFunctionCallAlt     = 10
	PartFunctionResponseAlt = 11
	PartThoughtAltFlag      = 12
	PartThoughtSignature    = 14
	PartVideoMetadata       = 40
)

// Generation config indexes.
const (
	GCStopSequences      = 1
	GCMaxTokens          = 3
	GCTemperature        = 4
	GCTopP               = 5
	GCTopK               = 6
	GCResponseMimeType   = 7
	GCResponseSchema     = 8
	GCPresencePenalty    = 9
	GCFrequencyPenalty   = 10
	GCResponseLogprobs   = 11
	GCLogprobs           = 12
	GCUnknownFlag13      = 13
	GCImageOutputMode    = 14
	GCResponseModalities = 14
	GCSpeechConfig       = 15
	GCThinkingConfig     = 16
	GCMediaResolution    = 17
	GCSeed               = 18
	GCVideoConfig        = 24
	GCOutputResolution   = 26
	GCUnknownFlag45      = 45
)

// Function calling configuration and declaration indexes.
const (
	toolCallingConfig = 1
	callingMode       = 0
	callingNames      = 1
	toolDeclarations  = 1
	declarationName   = 0
)

// Schema indexes.
const (
	SchemaType             = 0
	SchemaFormat           = 1
	SchemaDescription      = 2
	SchemaNullable         = 3
	SchemaEnum             = 4
	SchemaItems            = 5
	SchemaProperties       = 6
	SchemaRequired         = 7
	SchemaMinProperties    = 8
	SchemaMaxProperties    = 9
	SchemaMinimum          = 10
	SchemaMaximum          = 11
	SchemaMinLength        = 12
	SchemaMaxLength        = 13
	SchemaPattern          = 14
	SchemaExample          = 15
	SchemaOneOf            = 16
	SchemaAnyOf            = 17
	SchemaAllOf            = 18
	SchemaNot              = 19
	SchemaMaxItems         = 20
	SchemaMinItems         = 21
	SchemaPropertyOrdering = 22
)

// Finish reason codes.
const (
	FinishStop       = 1
	FinishContinuing = 22
)

// Response chunk, candidate, usage, inline-data, and thinking wire slot indexes.
const (
	ChunkCandidates       = 0
	ChunkUsage            = 2
	ChunkResponseID       = 7
	CandContent           = 0
	CandFinishReason      = 1
	CandFinishMessage     = 3
	CandSafetyRatings     = 4
	CandGroundingMetadata = 7
	UsagePromptTokens     = 0
	UsageVisibleTokens    = 1
	UsageTotalTokens      = 2
	UsageCachedTokens     = 3
	UsagePromptDetails    = 4
	UsageReasoningTokens  = 9
	InlineFilenameSlot    = 5
	ThinkingModeSlot      = 0
	ThinkingBudgetSlot    = 1
	ThinkingLevelSlot     = 3
)

// Code result outcomes.
var CodeResultOutcomes = map[int]string{1: "OUTCOME_OK", 2: "OUTCOME_FAILED", 3: "OUTCOME_DEADLINE_EXCEEDED"}

// CodeResultTags maps outcome names to codes.
var CodeResultTags = map[string]int{"OUTCOME_OK": 1, "OUTCOME_FAILED": 2, "OUTCOME_DEADLINE_EXCEEDED": 3}

// SetAt pads the slice with nils and assigns index.
func SetAt(arr *[]any, idx int, value any) {
	for len(*arr) <= idx {
		*arr = append(*arr, nil)
	}
	(*arr)[idx] = value
}

// GetAt returns index or nil.
func GetAt(arr []any, idx int) any {
	if idx >= 0 && idx < len(arr) {
		return arr[idx]
	}
	return nil
}

// Compact trims trailing nils up to maxIdx.
func Compact(arr []any, maxIdx int) []any {
	res := append([]any{}, arr...)
	if maxIdx >= 0 && len(res) > maxIdx+1 {
		res = res[:maxIdx+1]
	}
	for len(res) > 0 && res[len(res)-1] == nil {
		res = res[:len(res)-1]
	}
	return res
}

// TrimTrailingNil removes trailing nils in place.
func TrimTrailingNil(arr []any) []any {
	for len(arr) > 0 && arr[len(arr)-1] == nil {
		arr = arr[:len(arr)-1]
	}
	return arr
}

// CompactJSON serializes with compact separators and no HTML escaping.
// It returns an empty string on failure; even an empty JSON string encodes as "".
func CompactJSON(v any) string {
	var buf compactText
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return ""
	}
	return string(buf)
}

type compactText string

// Encode writes one compact value. Its only literal newline is the final
// delimiter. Omit it before copying to avoid retaining a larger allocation.
func (s *compactText) Write(p []byte) (int, error) {
	*s += compactText(bytes.TrimSuffix(p, []byte{'\n'}))
	return len(p), nil
}
