package wire

import (
	"encoding/json"
	"os"
	"slices"
	"strings"

	"aistudioapi/internal/config"
	"aistudioapi/internal/modeldefs"
)

// ToolsTemplates are the built-in tool containers.
var ToolsTemplates = map[string][]any{
	"code_execution": {[]any{}},
	"google_search":  {nil, nil, nil, []any{nil, []any{[]any{}}}},
	"google_maps":    {nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, []any{}},
	"url_context":    {nil, nil, nil, nil, nil, nil, nil, []any{}},
}

var shippedThinkingPlaceholder = []any{1, nil, nil, 2}

// HasSearchGroundingTools reports whether tools include a search grounding container.
func HasSearchGroundingTools(tools []any) bool {
	for _, t := range tools {
		list, ok := t.([]any)
		if !ok || len(list) < 4 {
			continue
		}
		if list[0] == nil && list[1] == nil && list[3] != nil {
			return true
		}
	}
	return false
}

// BuildRequestParams holds explicit request parameters.
type BuildRequestParams struct {
	Model                     string
	Snapshot                  *string
	Prompt                    *string
	Contents                  []*Content
	SystemInstruction         *string
	SystemInstructionContent  *Content
	Tools                     []any
	ToolConfig                []any
	SafetySettings            []any
	Images                    [][2]string
	Temperature               *float64
	TopP                      *float64
	TopK                      *int
	MaxTokens                 *int
	GenerationConfigOverrides map[string]any
	SessionToken              *string
	Location                  []any
}

// BuildRequest constructs a typed request with model defaults applied.
func BuildRequest(p BuildRequestParams) (*Request, error) {
	model := p.Model
	if model == "" {
		model = "gemini-3.7-flash"
	}
	contents := p.Contents
	if contents == nil {
		prompt := ""
		if p.Prompt != nil {
			prompt = *p.Prompt
		}
		contents = []*Content{FromUserPrompt(prompt, p.Images)}
	}
	var sys *Content
	if p.SystemInstructionContent != nil {
		sys = p.SystemInstructionContent
	} else if p.SystemInstruction != nil && *p.SystemInstruction != "" {
		text := *p.SystemInstruction
		sys = &Content{Role: "user", Parts: []*Part{{Text: &text}}}
	}

	defaults := modeldefs.ResolveDefaults(model)
	gc := &GenerationConfig{}
	userOverrides := map[string]any{}
	for k, v := range p.GenerationConfigOverrides {
		userOverrides[k] = v
	}
	for attr, value := range modeldefs.EffectiveGenerationConfigOverrides(defaults) {
		gc.SetAttr(attr, value)
	}
	effectiveSafety := p.SafetySettings
	if effectiveSafety == nil {
		effectiveSafety = safetyToAny(defaults.SafetySettings)
	}
	if p.MaxTokens != nil {
		gc.SetAttr("max_tokens", *p.MaxTokens)
	}
	if p.Temperature != nil {
		gc.SetAttr("temperature", *p.Temperature)
	}
	if p.TopP != nil {
		gc.SetAttr("top_p", *p.TopP)
	}
	if p.TopK != nil {
		gc.SetAttr("top_k", *p.TopK)
	}
	for attr, value := range userOverrides {
		gc.SetAttr(attr, value)
	}
	if modeldefs.IsTTSModel(model) {
		if gc.Get(GCResponseModalities) == nil {
			gc.Set(GCResponseModalities, []any{3})
		}
		if gc.Get(GCSpeechConfig) == nil {
			gc.Set(GCSpeechConfig, []any{[]any{[]any{"Zephyr"}}})
		}
	}

	locked := modeldefs.LockedGenerationConfigOverrides(defaults)
	if equalAny(gc.Get(GCResponseModalities), []any{3}) || gc.Get(GCSpeechConfig) != nil {
		delete(locked, "thinking_config")
		delete(locked, "max_tokens")
		gc.Set(GCThinkingConfig, nil)
		gc.Set(GCMaxTokens, nil)
	}
	for attr, value := range locked {
		gc.SetAttr(attr, value)
	}

	_, userThinking := userOverrides["thinking_config"]
	_, lockedThinking := locked["thinking_config"]
	if !userThinking && !lockedThinking && equalAny(gc.Get(GCThinkingConfig), shippedThinkingPlaceholder) {
		gc.Set(GCThinkingConfig, modeldefs.BrowserDefaultThinkingWire(model))
	}
	if !lockedThinking {
		thinking, _ := gc.Get(GCThinkingConfig).([]any)
		if snapped := modeldefs.SnapThinkingWireToModel(model, thinking); len(snapped) == 0 {
			gc.Set(GCThinkingConfig, nil)
		} else {
			gc.Set(GCThinkingConfig, snapped)
		}
	}
	if gc.Get(GCUnknownFlag13) == nil && !slices.Contains(defaults.ClearGenerationConfigIndexes, GCUnknownFlag13) {
		if flag, ok := modeldefs.ModelUnknownFlag13(model); ok {
			gc.Set(GCUnknownFlag13, flag)
		}
	}
	if gc.Get(GCUnknownFlag45) == nil && !slices.Contains(defaults.ClearGenerationConfigIndexes, GCUnknownFlag45) {
		if flag, ok := modeldefs.ModelUnknownFlag45(model); ok {
			gc.Set(GCUnknownFlag45, flag)
		}
	}
	_, overrideMaxTokens := userOverrides["max_tokens"]
	if p.MaxTokens == nil && !overrideMaxTokens {
		if _, lockedMax := locked["max_tokens"]; !lockedMax {
			if current, ok := asInt(gc.Get(GCMaxTokens)); ok {
				capped := modeldefs.BrowserDefaultMaxTokens(model)
				if capped < current {
					gc.Set(GCMaxTokens, capped)
				}
			}
		}
	}
	gc.Values = TrimTrailingNil(gc.Values)

	return &Request{
		Model:             model,
		Contents:          contents,
		SafetySettings:    effectiveSafety,
		GenerationConfig:  gc,
		Snapshot:          p.Snapshot,
		SystemInstruction: sys,
		Tools:             configuredTools(p.Tools, p.ToolConfig),
		SessionToken:      p.SessionToken,
		Location:          p.Location,
	}, nil
}

// Filter declaration groups without rewriting the caller's full tool list.
// NONE takes precedence; an empty name list does not restrict selection.
func configuredTools(tools, config []any) []any {
	if tools == nil || config == nil {
		return tools
	}
	calling, _ := GetAt(config, toolCallingConfig).([]any)
	if mode, ok := asInt(GetAt(calling, callingMode)); ok && mode == 3 {
		return nil
	}
	names, _ := GetAt(calling, callingNames).([]any)
	if len(names) == 0 {
		return tools
	}
	allowed := map[string]bool{}
	for _, raw := range names {
		name := stringValue(raw)
		allowed[name] = true
		allowed[WireFunctionName(name)] = true
	}
	var filtered []any
	for _, tool := range tools {
		row, _ := tool.([]any)
		decls, ok := GetAt(row, toolDeclarations).([]any)
		if !ok {
			filtered = append(filtered, tool)
			continue
		}
		var kept []any
		for _, decl := range decls {
			fields, _ := decl.([]any)
			if len(fields) == 0 {
				continue
			}
			name := stringValue(fields[declarationName])
			if allowed[name] || allowed[WireFunctionName(name)] {
				kept = append(kept, decl)
			}
		}
		if len(kept) > 0 {
			entry := slices.Clone(row)
			entry[toolDeclarations] = kept
			filtered = append(filtered, entry)
		}
	}
	return filtered
}

func safetyToAny(settings [][]any) []any {
	if settings == nil {
		return nil
	}
	out := make([]any, 0, len(settings))
	for _, s := range settings {
		out = append(out, s)
	}
	return out
}

func asInt(v any) (int, bool) {
	switch n := v.(type) {
	case int:
		return n, true
	case int64:
		return int(n), true
	case float64:
		return int(n), true
	case json.Number:
		if i, err := n.Int64(); err == nil {
			return int(i), true
		}
	}
	return 0, false
}

func equalAny(a, b any) bool {
	return CompactJSON(a) == CompactJSON(b)
}

// Encode serializes a typed request into the wire body.
func Encode(req *Request) string {
	if req == nil {
		return "[]"
	}
	body := append([]any{}, req.RawBody...)
	for len(body) < IdxSnapshot+1 {
		body = append(body, nil)
	}
	model := req.Model
	if !strings.HasPrefix(model, "models/") {
		model = "models/" + model
	}
	body[IdxModel] = model
	contents := make([]any, 0, len(req.Contents))
	for _, c := range req.Contents {
		if c == nil {
			continue
		}
		contents = append(contents, c.ToWire())
	}
	body[IdxContents] = contents
	body[IdxSafetySettings] = req.SafetySettings
	if req.GenerationConfig != nil {
		gcVals := req.GenerationConfig.Values
		if config.HideNativeThinking() {
			gcVals = applyHideNativeThinking(gcVals)
		}
		body[IdxGenerationConfig] = gcVals
	} else {
		body[IdxGenerationConfig] = nil
	}
	if req.Snapshot != nil {
		body[IdxSnapshot] = *req.Snapshot
	} else {
		body[IdxSnapshot] = nil
	}

	setOptional := func(idx int, value any) {
		if value != nil || len(body) > idx {
			SetAt(&body, idx, value)
		}
	}
	if req.SystemInstruction != nil {
		setOptional(IdxSystemInstruction, req.SystemInstruction.ToWire())
	} else {
		setOptional(IdxSystemInstruction, nil)
	}
	setOptional(IdxTools, toolsOrNil(req.Tools))
	if req.EvergreenModelURI != nil {
		setOptional(IdxEvergreenModelURI, *req.EvergreenModelURI)
	} else {
		setOptional(IdxEvergreenModelURI, nil)
	}
	if req.RequestFlag != nil {
		setOptional(IdxRequestFlag, *req.RequestFlag)
	} else {
		setOptional(IdxRequestFlag, nil)
	}
	if req.SessionToken != nil {
		setOptional(IdxSessionToken, *req.SessionToken)
	} else {
		setOptional(IdxSessionToken, nil)
	}
	setOptional(IdxRequestContext, toolsOrNil(req.Location))

	defaults := modeldefs.ResolveDefaults(req.Model)
	if defaults.DisableSafetySettings {
		body[IdxSafetySettings] = nil
	}
	if !defaults.IsImageModel && (HasSearchGroundingTools(req.Tools) || req.Location != nil) {
		SetAt(&body, IdxRequestContext, orDefault(req.Location, []any{[]any{nil, nil, timezoneName()}}))
	} else {
		for len(body) > IdxSnapshot+1 && body[len(body)-1] == nil {
			body = body[:len(body)-1]
		}
	}
	return CompactJSON(body)
}

// applyHideNativeThinking clears gc[16][0] (mode=1 / includeThoughts) without
// mutating caller slices. When level/budget slots are present they are kept so
// internal reasoning strength is unchanged; otherwise gc[16] is cleared.
func applyHideNativeThinking(gcVals []any) []any {
	if len(gcVals) <= GCThinkingConfig {
		return gcVals
	}
	tc, ok := gcVals[GCThinkingConfig].([]any)
	if !ok || len(tc) == 0 {
		return gcVals
	}
	if mode, ok := asInt(tc[ThinkingModeSlot]); !ok || mode != 1 {
		return gcVals
	}
	updatedGC := slices.Clone(gcVals)
	hasOther := false
	for _, v := range tc[1:] {
		if v != nil {
			hasOther = true
			break
		}
	}
	if hasOther {
		updatedTC := slices.Clone(tc)
		updatedTC[ThinkingModeSlot] = 0
		updatedGC[GCThinkingConfig] = updatedTC
		return updatedGC
	}
	updatedGC[GCThinkingConfig] = nil
	return TrimTrailingNil(updatedGC)
}

func timezoneName() string {
	if v := os.Getenv("AISTUDIO_TIMEZONE"); v != "" {
		return v
	}
	return "America/Los_Angeles"
}

func toolsOrNil(v []any) any {
	if v == nil {
		return nil
	}
	if len(v) == 0 {
		return []any{}
	}
	return v
}

func orDefault(v []any, def []any) []any {
	if v != nil {
		return v
	}
	return def
}

// DecodePart decodes a part for signing/history.
func DecodePart(raw any) *Part {
	parsed := ParseResponsePart(raw)
	part := &Part{Thought: parsed.Thought, ThoughtSignature: parsed.ThoughtSignature}
	row, ok := raw.([]any)
	if !ok {
		return part
	}
	if fileID := WireFileID(row); fileID != nil {
		part.FileID = fileID
	} else if parsed.InlineData != nil {
		inline := *parsed.InlineData
		part.InlineData = &inline
		if rawInline, ok := GetAt(row, PartInlineData).([]any); ok && len(rawInline) > 5 {
			if fn, ok := rawInline[5].(string); ok {
				part.InlineFilename = &fn
			}
		}
	} else if parsed.FunctionCall != nil {
		if rawCall, ok := parsed.FunctionCall["raw"].([]any); ok {
			name := "unknown"
			if len(rawCall) > 0 {
				if s, ok := rawCall[0].(string); ok {
					name = s
				}
			}
			args := any(map[string]any{})
			if len(rawCall) > 1 {
				args = rawCall[1]
			}
			part.FunctionCall = []any{name, args}
			if len(rawCall) > 2 {
				if id, ok := rawCall[2].(string); ok {
					part.FunctionCall = append(part.FunctionCall, id)
				}
			}
		}
	} else if parsed.FunctionResponse != nil {
		if rawResp, ok := parsed.FunctionResponse["raw"].([]any); ok {
			name := "unknown"
			if len(rawResp) > 0 {
				if s, ok := rawResp[0].(string); ok {
					name = s
				}
			}
			resp := any(map[string]any{})
			if len(rawResp) > 1 {
				resp = rawResp[1]
			}
			part.FunctionResponse = []any{name, resp}
			if len(rawResp) > 2 {
				if id, ok := rawResp[2].(string); ok {
					part.FunctionResponse = append(part.FunctionResponse, id)
				}
			}
		}
	}

	handled := part.FileID != nil || part.FunctionCall != nil || part.FunctionResponse != nil || part.InlineData != nil
	if !handled {
		switch code := parsed.ExecutableCode.(type) {
		case string:
			if code != "" {
				part.ExecutableCode = []any{"PYTHON", code}
			}
		case []any:
			if len(code) > 1 {
				lang := "PYTHON"
				if n, ok := asInt(code[0]); ok && n != 1 {
					lang = stringValue(code[0])
				}
				part.ExecutableCode = []any{lang, stringValue(code[1])}
				if len(code) > 2 {
					if id, ok := code[2].(string); ok && id != "" {
						part.ExecutableCodeID = &id
					}
				}
			}
		}
		switch result := parsed.CodeExecutionResult.(type) {
		case string:
			if result != "" {
				part.CodeExecutionResult = []any{"OUTCOME_OK", result}
			}
		case []any:
			if len(result) > 0 {
				if status, ok := statusOnlyCodeOutcome(result); ok {
					part.CodeExecutionResult = []any{status, nil}
				} else if len(result) > 1 {
					outcome := "OUTCOME_OK"
					if n, ok := asInt(result[0]); ok {
						if name, ok := CodeResultOutcomes[n]; ok {
							outcome = name
						}
					} else if s, ok := result[0].(string); ok {
						outcome = s
					}
					part.CodeExecutionResult = []any{outcome, stringValue(result[1])}
				}
				if len(result) > 2 {
					if id, ok := result[2].(string); ok && id != "" {
						part.CodeResultID = &id
					}
				}
			}
		}
	}
	if len(row) > PartText {
		if s, ok := row[PartText].(string); ok {
			part.Text = &s
		}
	}
	return part
}

func statusOnlyCodeOutcome(record []any) (string, bool) {
	if len(record) < 1 || len(record) > 3 {
		return "", false
	}
	if len(record) > 1 && record[1] != nil {
		return "", false
	}
	if len(record) == 3 {
		if s, ok := record[2].(string); !ok || s == "" {
			return "", false
		}
	}
	code, ok := asInt(record[0])
	if !ok {
		return "", false
	}
	name, ok := CodeResultOutcomes[code]
	return name, ok
}
