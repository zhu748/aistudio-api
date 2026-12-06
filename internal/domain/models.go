package domain

// GeneratedImage is an upstream inlineData image.
type GeneratedImage struct {
	Mime             string `json:"mime"`
	RawB64           string `json:"raw_b64"`
	ThoughtSignature string `json:"thought_signature,omitempty"`
}

// ResponsePart is one decoded upstream Part.
type ResponsePart struct {
	Text                string            `json:"text,omitempty"`
	TextPresent         bool              `json:"text_present,omitempty"`
	InlineData          *[2]string        `json:"inline_data,omitempty"`
	Thought             bool              `json:"thought,omitempty"`
	FunctionCall        map[string]any    `json:"function_call,omitempty"`
	FunctionResponse    map[string]any    `json:"function_response,omitempty"`
	ThoughtSignature    string            `json:"thought_signature,omitempty"`
	ExecutableCode      any               `json:"executable_code,omitempty"`
	CodeExecutionResult any               `json:"code_execution_result,omitempty"`
	Image               *GeneratedImage   `json:"image,omitempty"`
	WireChunk           int               `json:"wire_chunk,omitempty"`
	FileData            map[string]string `json:"file_data,omitempty"`
	VideoMetadata       map[string]any    `json:"video_metadata,omitempty"`
}

// Candidate is one upstream candidate.
type Candidate struct {
	Text              string           `json:"text"`
	Thinking          string           `json:"thinking"`
	Images            []GeneratedImage `json:"images"`
	ReasoningImages   []GeneratedImage `json:"reasoning_images"`
	FunctionCalls     []map[string]any `json:"function_calls"`
	FunctionResponses []map[string]any `json:"function_responses"`
	ThoughtSignature  string           `json:"thought_signature"`
	Sources           []map[string]any `json:"sources"`
	CodeOutput        string           `json:"code_output"`
	FinishReason      int              `json:"finish_reason"`
	FinishMessage     string           `json:"finish_message"`
	SafetyRatings     []map[string]any `json:"safety_ratings"`
	RawParts          [][]any          `json:"raw_parts,omitempty"`
	OrderedParts      []ResponsePart   `json:"ordered_parts,omitempty"`
	ToolInterrupted   bool             `json:"tool_interrupted,omitempty"`
	FinishReasonSet   bool             `json:"finish_reason_set,omitempty"`
}

// HasContent reports whether the candidate carries visible content.
func (c *Candidate) HasContent() bool {
	if c.Text != "" || len(c.Images) > 0 || c.CodeOutput != "" || len(c.FunctionCalls) > 0 || len(c.FunctionResponses) > 0 {
		return true
	}
	for _, p := range c.OrderedParts {
		if p.FileData != nil || p.VideoMetadata != nil || p.ExecutableCode != nil || p.CodeExecutionResult != nil {
			return true
		}
	}
	return false
}

// ModelOutput is the assembled upstream response.
type ModelOutput struct {
	Candidates  []Candidate    `json:"candidates"`
	Model       string         `json:"model"`
	RawResponse string         `json:"raw_response"`
	ResponseID  string         `json:"response_id"`
	Usage       map[string]any `json:"usage"`
}

// Text returns the first candidate text.
func (o *ModelOutput) Text() string {
	if len(o.Candidates) > 0 {
		return o.Candidates[0].Text
	}
	return ""
}

// Thinking returns the first candidate thinking.
func (o *ModelOutput) Thinking() string {
	if len(o.Candidates) > 0 {
		return o.Candidates[0].Thinking
	}
	return ""
}

// Images returns the first candidate images.
func (o *ModelOutput) Images() []GeneratedImage {
	if len(o.Candidates) > 0 {
		return o.Candidates[0].Images
	}
	return nil
}

// ReasoningImages returns the first candidate reasoning images.
func (o *ModelOutput) ReasoningImages() []GeneratedImage {
	if len(o.Candidates) > 0 {
		return o.Candidates[0].ReasoningImages
	}
	return nil
}

// FunctionCalls returns the first candidate function calls.
func (o *ModelOutput) FunctionCalls() []map[string]any {
	if len(o.Candidates) > 0 {
		return o.Candidates[0].FunctionCalls
	}
	return nil
}

// FunctionResponses returns the first candidate function responses.
func (o *ModelOutput) FunctionResponses() []map[string]any {
	if len(o.Candidates) > 0 {
		return o.Candidates[0].FunctionResponses
	}
	return nil
}

// Sources returns the first candidate sources.
func (o *ModelOutput) Sources() []map[string]any {
	if len(o.Candidates) > 0 {
		return o.Candidates[0].Sources
	}
	return nil
}

// CodeOutput returns the first candidate code output.
func (o *ModelOutput) CodeOutput() string {
	if len(o.Candidates) > 0 {
		return o.Candidates[0].CodeOutput
	}
	return ""
}

// HasContent reports whether any candidate has content.
func (o *ModelOutput) HasContent() bool {
	for i := range o.Candidates {
		if o.Candidates[i].HasContent() {
			return true
		}
	}
	return false
}

// WireToGeminiFinishReason maps wire finish reasons to Gemini names.
var WireToGeminiFinishReason = map[int]string{
	0: "FINISH_REASON_UNSPECIFIED", 1: "STOP", 2: "MAX_TOKENS", 3: "SAFETY",
	4: "RECITATION", 5: "OTHER", 6: "LANGUAGE", 7: "BLOCKLIST",
	8: "PROHIBITED_CONTENT", 9: "SPII", 10: "MALFORMED_FUNCTION_CALL",
	11: "IMAGE_SAFETY", 12: "UNEXPECTED_TOOL_CALL", 13: "TOO_MANY_TOOL_CALLS",
	14: "IMAGE_PROHIBITED_CONTENT", 15: "IMAGE_OTHER", 16: "NO_IMAGE",
	17: "IMAGE_RECITATION", 18: "MISSING_THOUGHT_SIGNATURE",
}

// ToGeminiFinishReason converts a wire code to the Gemini enum name.
func ToGeminiFinishReason(reason int, set bool) string {
	if !set {
		return "OTHER"
	}
	if name, ok := WireToGeminiFinishReason[reason]; ok {
		return name
	}
	return "FINISH_REASON_UNSPECIFIED"
}
