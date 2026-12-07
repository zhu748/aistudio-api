package wire

import (
	"encoding/json"
	"os"
	"strings"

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

// BuildImageGenerationSearchTool builds the image search tool container.
func BuildImageGenerationSearchTool(googleSearch, imageSearch bool) []any {
	if !googleSearch && !imageSearch {
		return nil
	}
	if googleSearch && imageSearch {
		return []any{nil, nil, nil, []any{nil, []any{[]any{}, []any{}}}}
	}
	if googleSearch {
		return []any{nil, nil, nil, []any{nil, []any{[]any{}}}}
	}
	return []any{nil, nil, nil, []any{nil, []any{nil, []any{}}}}
}

// NormalizeToolName normalizes built-in tool names.
func NormalizeToolName(raw string, isImageModel bool) string {
	name := strings.ToLower(strings.TrimSpace(raw))
	if isImageModel {
		switch name {
		case "google_search_and_image_search", "image_google_search_and_image_search":
			return "google_search_and_image_search"
		case "image_search", "google_image_search":
			return "image_search"
		case "google_search", "image_google_search":
			return "google_search"
		}
	}
	return name
}

// AllowedBuiltinTools returns allowed built-in tools for a model.
func AllowedBuiltinTools(model string, isImageModel bool) map[string]bool {
	allowed := map[string]bool{}
	if isImageModel {
		allowed["google_search"] = true
		allowed["image_search"] = true
		allowed["google_search_and_image_search"] = true
		return allowed
	}
	norm := modeldefs.NormalizeModelName(model)
	switch {
	case strings.HasPrefix(norm, "gemma-"):
		allowed["google_search"] = true
		allowed["code_execution"] = true
	case strings.HasPrefix(norm, "gemini-"):
		allowed["google_search"] = true
		allowed["code_execution"] = true
		allowed["google_maps"] = true
		allowed["url_context"] = true
	default:
		allowed["google_search"] = true
		allowed["code_execution"] = true
	}
	// Catalog capabilities can widen the set.
	if info := modeldefs.CachedInfo(model); info != nil {
		addCap := func(c string) {
			switch strings.ToLower(strings.TrimSpace(c)) {
			case "google_search", "code_execution", "google_maps", "url_context":
				allowed[strings.ToLower(strings.TrimSpace(c))] = true
			}
		}
		switch raw := info["capabilities"].(type) {
		case []string:
			for _, c := range raw {
				addCap(c)
			}
		case []any:
			for _, item := range raw {
				if c, ok := item.(string); ok {
					addCap(c)
				}
			}
		}
	}
	return allowed
}

// BuildToolsFromNames builds tool containers from names.
func BuildToolsFromNames(names []string, model string, isImageModel, dropUnsupported bool) ([]any, error) {
	allowed := AllowedBuiltinTools(model, isImageModel)
	if isImageModel {
		googleSearch, imageSearch := false, false
		for _, raw := range names {
			name := NormalizeToolName(raw, true)
			if name == "" {
				continue
			}
			if !allowed[name] {
				if dropUnsupported {
					continue
				}
				return nil, &ToolError{Message: "Tool '" + raw + "' is not allowed for model " + model}
			}
			switch name {
			case "google_search_and_image_search":
				googleSearch, imageSearch = true, true
			case "google_search":
				googleSearch = true
			case "image_search":
				imageSearch = true
			}
		}
		tool := BuildImageGenerationSearchTool(googleSearch, imageSearch)
		if tool == nil {
			return nil, nil
		}
		return []any{tool}, nil
	}
	var tools []any
	for _, raw := range names {
		name := NormalizeToolName(raw, false)
		if name == "" {
			continue
		}
		if !allowed[name] {
			if dropUnsupported {
				continue
			}
			return nil, &ToolError{Message: "Tool '" + raw + "' is not allowed for model " + model}
		}
		tpl, ok := ToolsTemplates[name]
		if !ok {
			if dropUnsupported {
				continue
			}
			return nil, &ToolError{Message: "Unsupported tool name: '" + raw + "'"}
		}
		tools = append(tools, append([]any{}, tpl...))
	}
	return tools, nil
}

// ToolError is a tool selection error.
type ToolError struct{ Message string }

func (e *ToolError) Error() string   { return e.Message }
func (e *ToolError) HTTPStatus() int { return 400 }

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
	userSpecifiedMaxTokens := p.MaxTokens != nil
	if _, ok := userOverrides["max_tokens"]; ok {
		userSpecifiedMaxTokens = true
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
		if _, ok := AttrIndex(attr); ok {
			gc.SetAttr(attr, value)
		}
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
		if snapped := modeldefs.SnapThinkingWireToModel(model, toAnySlice(gc.Get(GCThinkingConfig))); len(snapped) == 0 {
			gc.Set(GCThinkingConfig, nil)
		} else {
			gc.Set(GCThinkingConfig, snapped)
		}
	}
	if gc.Get(GCUnknownFlag13) == nil && !intInSlice(defaults.ClearGenerationConfigIndexes, GCUnknownFlag13) {
		if flag, ok := modeldefs.ModelUnknownFlag13(model); ok {
			gc.Set(GCUnknownFlag13, flag)
		}
	}
	if gc.Get(GCUnknownFlag45) == nil && !intInSlice(defaults.ClearGenerationConfigIndexes, GCUnknownFlag45) {
		if flag, ok := modeldefs.ModelUnknownFlag45(model); ok {
			gc.Set(GCUnknownFlag45, flag)
		}
	}
	if !userSpecifiedMaxTokens {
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

	effectiveTools := p.Tools
	if p.ToolConfig != nil {
		noneMode := false
		var allowedNames []string
		if len(p.ToolConfig) > 1 {
			if inner, ok := p.ToolConfig[1].([]any); ok && len(inner) > 0 {
				if mode, ok := asInt(inner[0]); ok && mode == 3 {
					noneMode = true
				} else if len(inner) > 1 {
					if names, ok := inner[1].([]any); ok {
						for _, n := range names {
							allowedNames = append(allowedNames, stringValue(n))
						}
					}
				}
			}
		}
		if noneMode {
			effectiveTools = nil
		} else if allowedNames != nil && effectiveTools != nil {
			allowedSet := map[string]bool{}
			for _, n := range allowedNames {
				allowedSet[n] = true
				allowedSet[WireFunctionName(n)] = true
			}
			var filtered []any
			for _, t := range effectiveTools {
				list, ok := t.([]any)
				if !ok || len(list) <= 1 {
					filtered = append(filtered, t)
					continue
				}
				decls, ok := list[1].([]any)
				if !ok {
					filtered = append(filtered, t)
					continue
				}
				var kept []any
				for _, d := range decls {
					if dl, ok := d.([]any); ok && len(dl) > 0 {
						name := stringValue(dl[0])
						if allowedSet[name] || allowedSet[WireFunctionName(name)] {
							kept = append(kept, d)
						}
					}
				}
				if len(kept) > 0 {
					entry := append([]any{}, list...)
					entry[1] = kept
					filtered = append(filtered, entry)
				}
			}
			effectiveTools = filtered
			if len(filtered) == 0 {
				effectiveTools = nil
			}
		}
	}

	return &Request{
		Model:             model,
		Contents:          contents,
		SafetySettings:    effectiveSafety,
		GenerationConfig:  gc,
		Snapshot:          p.Snapshot,
		SystemInstruction: sys,
		Tools:             effectiveTools,
		SessionToken:      p.SessionToken,
		Location:          p.Location,
	}, nil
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

func toAnySlice(v any) []any {
	if v == nil {
		return nil
	}
	if s, ok := v.([]any); ok {
		return s
	}
	return nil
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

func intInSlice(list []int, v int) bool {
	for _, x := range list {
		if x == v {
			return true
		}
	}
	return false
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
		body[IdxGenerationConfig] = req.GenerationConfig.Values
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

// Decode parses a wire body into a typed request.
func Decode(rawBody string) (*Request, error) {
	dec := json.NewDecoder(strings.NewReader(rawBody))
	dec.UseNumber()
	var parsed any
	if err := dec.Decode(&parsed); err != nil {
		return nil, err
	}
	body, ok := parsed.([]any)
	if !ok {
		return nil, &ToolError{Message: "wire body must be a JSON array"}
	}
	for len(body) < IdxRequestContext+1 {
		body = append(body, nil)
	}
	model := "gemini-3.7-flash"
	if s, ok := body[IdxModel].(string); ok && s != "" {
		model = s
	}
	rawGC, _ := body[IdxGenerationConfig].([]any)
	req := &Request{
		Model:            model,
		Contents:         decodeContents(body[IdxContents]),
		SafetySettings:   toAnySlice(body[IdxSafetySettings]),
		GenerationConfig: &GenerationConfig{Values: append([]any{}, rawGC...)},
		RawBody:          body,
	}
	if s, ok := body[IdxSnapshot].(string); ok {
		req.Snapshot = &s
	}
	if sys := decodeSystemInstruction(body[IdxSystemInstruction]); sys != nil {
		req.SystemInstruction = sys
	}
	req.Tools = toAnySlice(body[IdxTools])
	if s, ok := body[IdxEvergreenModelURI].(string); ok {
		req.EvergreenModelURI = &s
	}
	if n, ok := asInt(body[IdxRequestFlag]); ok {
		req.RequestFlag = &n
	}
	if s, ok := body[IdxSessionToken].(string); ok {
		req.SessionToken = &s
	}
	req.Location = toAnySlice(body[IdxRequestContext])
	return req, nil
}

func decodeContents(raw any) []*Content {
	list, ok := raw.([]any)
	if !ok {
		return nil
	}
	var out []*Content
	for _, item := range list {
		row, ok := item.([]any)
		if !ok || len(row) < 2 {
			continue
		}
		role := stringValue(row[1])
		content := &Content{Role: role}
		if parts, ok := row[0].([]any); ok {
			for _, rp := range parts {
				content.Parts = append(content.Parts, DecodePart(rp))
			}
		}
		out = append(out, content)
	}
	return out
}

func decodeSystemInstruction(raw any) *Content {
	list, ok := raw.([]any)
	if !ok || len(list) == 0 {
		return nil
	}
	if len(list) >= 2 {
		if role, ok := list[1].(string); ok {
			content := &Content{Role: role}
			if parts, ok := list[0].([]any); ok {
				for _, rp := range parts {
					content.Parts = append(content.Parts, DecodePart(rp))
				}
			}
			return content
		}
	}
	content := &Content{Role: "user"}
	for _, rp := range list {
		if _, ok := rp.([]any); ok {
			content.Parts = append(content.Parts, DecodePart(rp))
		}
	}
	if len(content.Parts) == 0 {
		return nil
	}
	return content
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
