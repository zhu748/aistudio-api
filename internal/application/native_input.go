package application

import (
	"encoding/json"
	"fmt"
	"maps"
	"strings"

	"aistudioapi/internal/domain"
	"aistudioapi/internal/modeldefs"
	"aistudioapi/internal/wire"
)

// ParseGeminiRequest parses a native generate/stream request. The count-only
// wrapper must never replace a generation client's actual conversation.
func ParseGeminiRequest(model string, body []byte) (*GeminiRequest, error) {
	return parseNativeInput(model, body, false)
}

// ParseGeminiCountRequest selects the CountTokens envelope independently of
// generation. Top-level nonempty contents win, but systemInstruction and tools
// come only from the selected generateContentRequest.
func ParseGeminiCountRequest(model string, body []byte) (*GeminiRequest, error) {
	return parseNativeInput(model, body, true)
}

func selectedKey(m map[string]any, first, second string) string {
	if _, ok := m[first]; ok {
		return first
	}
	return second
}

func parseNativeInput(model string, body []byte, count bool) (*GeminiRequest, error) {
	raw, err := decodeObject(body)
	if err != nil {
		return nil, err
	}
	src := raw
	contentsPath, prefix := "contents", ""
	if count {
		wrapper := selectedKey(raw, "generateContentRequest", "generate_content_request")
		selected := raw[wrapper]
		wrapped, ok := selected.(map[string]any)
		if selected != nil && !ok {
			return nil, fmt.Errorf("%s must be an object", wrapper)
		}
		if wrapped != nil {
			if _, ok := wrapped["contents"].([]any); !ok {
				return nil, fmt.Errorf("%s.contents must be a list", wrapper)
			}
			src = maps.Clone(wrapped)
			prefix = wrapper + "."
		} else {
			src = make(map[string]any)
		}
		outer, ok := raw["contents"].([]any)
		if raw["contents"] != nil && !ok {
			return nil, fmt.Errorf("contents must be a list")
		}
		if len(outer) > 0 {
			src["contents"] = outer
		} else {
			contentsPath = prefix + "contents"
		}
	}
	contents, ok := src["contents"].([]any)
	if !ok || len(contents) == 0 {
		return nil, fmt.Errorf("%s is required and must be a nonempty list", contentsPath)
	}
	serverTool := ""
	for i, content := range contents {
		m, ok := content.(map[string]any)
		if !ok {
			return nil, fmt.Errorf("%s[%d] must be an object", contentsPath, i)
		}
		if err := validateNativeParts(m, contentsPath, i, &serverTool); err != nil {
			return nil, err
		}
	}
	sys := selectedKey(src, "systemInstruction", "system_instruction")
	if v := src[sys]; v != nil {
		m, ok := v.(map[string]any)
		if !ok {
			return nil, fmt.Errorf("%s%s must be an object", prefix, sys)
		}
		if err := validateNativeParts(m, prefix+sys, -1, nil); err != nil {
			return nil, err
		}
	}
	cache := selectedKey(src, "cachedContent", "cached_content")
	if ref, ok := src[cache].(string); ok && strings.TrimSpace(ref) != "" {
		return nil, fmt.Errorf("%s%s is not supported: send the history and system instruction inline instead", prefix, cache)
	}
	if !count {
		gc := pickMap(src, "generationConfig", "generation_config")
		switch pick(gc, "responseSchema", "response_schema").(type) {
		case nil:
			switch pick(gc, "responseJsonSchema", "response_json_schema").(type) {
			case map[string]any, bool:
				return nil, fmt.Errorf("generationConfig.responseJsonSchema is not supported; use responseSchema for a Gemini Schema")
			}
		case map[string]any, []any:
		default:
			return nil, fmt.Errorf("generationConfig.responseSchema must be an object or array")
		}
		// Only integer JSON literals >1 explicitly request multiple candidates.
		// The Python input deliberately ignores placeholders and integral floats.
		if number, ok := pick(gc, "candidateCount", "candidate_count").(json.Number); ok {
			n := number.String()
			if !strings.ContainsAny(n, "-.eE") && n != "0" && n != "1" {
				return nil, fmt.Errorf("generationConfig.candidateCount: this proxy supports only 1 candidate")
			}
		}
	}
	if serverTool != "" {
		return nil, fmt.Errorf("%s: server-side tool history is not supported", serverTool)
	}
	if !count && asBool(pick(pickMap(src, "toolConfig", "tool_config"), "includeServerSideToolInvocations", "include_server_side_tool_invocations")) {
		return nil, fmt.Errorf("toolConfig.includeServerSideToolInvocations: this proxy cannot return server-side tool calls or results")
	}
	req, err := parseGeminiObject(model, src)
	if err != nil || count {
		return req, err
	}
	if err := validateNativeModelOptions(req); err != nil {
		return nil, err
	}
	if err := prepareNativeTools(req); err != nil {
		return nil, err
	}
	return req, nil
}

var nativePartMediaOptions = [...]struct {
	key    string
	fields []string
}{
	{"videoMetadata", []string{"startOffset", "start_offset", "endOffset", "end_offset", "fps"}},
	{"video_metadata", []string{"startOffset", "start_offset", "endOffset", "end_offset", "fps"}},
	{"mediaResolution", []string{"level", "numTokens", "num_tokens"}},
	{"media_resolution", []string{"level", "numTokens", "num_tokens"}},
}

func nativeOptionSet(key string, value any) bool {
	switch v := value.(type) {
	case string:
		s := strings.TrimSpace(v)
		return s != "" && !(key == "level" && (s == "0" || s == "MEDIA_RESOLUTION_UNSPECIFIED"))
	case json.Number:
		if key == "level" {
			n, err := v.Float64()
			return err != nil || n != 0
		}
		return true
	}
	return false
}

// A real server-owned history record is not a client function call. Reject it
// before counting/generation, without recursing into opaque tool arguments.
func nativeServerTool(part map[string]any) string {
	for _, def := range [...][3]string{{"toolCall", "tool_call", "args"}, {"toolResponse", "tool_response", "response"}} {
		key := selectedKey(part, def[0], def[1])
		rec := asMap(part[key])
		if len(rec) == 0 || len(rec) > 4 {
			continue
		}
		valid := true
		for k := range rec {
			if k != "id" && k != "toolType" && k != "tool_type" && k != def[2] {
				valid = false
				break
			}
		}
		if !valid {
			continue
		}
		idVal, typeVal, payload := rec["id"], pick(rec, "toolType", "tool_type"), rec[def[2]]
		id, idOK := idVal.(string)
		tool, toolOK := typeVal.(string)
		_, payloadOK := payload.(map[string]any)
		if (idVal != nil && !idOK) || (typeVal != nil && !toolOK) || (payload != nil && !payloadOK) {
			continue
		}
		tool = strings.TrimSpace(tool)
		if payloadOK || strings.TrimSpace(id) != "" || (tool != "" && !strings.EqualFold(tool, "TOOL_TYPE_UNSPECIFIED")) {
			return key
		}
	}
	return ""
}

func validateNativeParts(content map[string]any, path string, turn int, serverTool *string) error {
	parts, ok := content["parts"].([]any)
	if !ok {
		return fmt.Errorf("%s.parts must be a list", path)
	}
	location := func(index int) string {
		if turn >= 0 {
			return fmt.Sprintf("%s[%d].parts[%d]", path, turn, index)
		}
		return fmt.Sprintf("%s.parts[%d]", path, index)
	}
	for i, raw := range parts {
		part, ok := raw.(map[string]any)
		if !ok {
			return fmt.Errorf("%s must be an object", location(i))
		}
		for _, option := range nativePartMediaOptions {
			if values := asMap(part[option.key]); values != nil {
				for _, field := range option.fields {
					if nativeOptionSet(field, values[field]) {
						return fmt.Errorf("%s.%s.%s is not supported on a Gemini Part", location(i), option.key, field)
					}
				}
			}
		}
		if pick(part, "fileData", "file_data") != nil {
			return fmt.Errorf("%s: fileData is not supported; send inlineData instead", location(i))
		}
		if serverTool != nil && *serverTool == "" {
			if key := nativeServerTool(part); key != "" {
				*serverTool = location(i) + "." + key
			}
		}
	}
	return nil
}

func hasNamedCountDeclaration(tools []map[string]any) bool {
	for _, tool := range tools {
		for _, obj := range namedDeclarationList(tool) {
			m := asMap(obj)
			if f := asMap(m["function"]); f != nil {
				m = f
			}
			if name, ok := m["name"].(string); ok && strings.TrimSpace(name) != "" {
				return true
			}
		}
	}
	return false
}

func countContents(model string, req *GeminiRequest) ([]*wire.Content, error) {
	convert := func(c GeminiContent) *wire.Content {
		role := c.Role
		if role == "" {
			role = "user"
		}
		wc := &wire.Content{Role: role}
		for _, part := range c.Parts {
			wc.Parts = append(wc.Parts, convertPart(part))
		}
		return wc
	}
	var turns []*wire.Content
	for _, c := range req.Contents {
		turns = append(turns, convert(c))
	}
	turns = dropHollowAndMergeSameRole(turns)
	var system *wire.Content
	if req.SystemInstruction != nil {
		system = convert(*req.SystemInstruction)
	}
	var err error
	turns, system, err = rewriteModelTailForContinuation(turns, system, !modeldefs.ModelSupportsNativePrefill(model), continuationPrompt)
	if err != nil {
		return nil, err
	}
	if system != nil && !isHollowContent(system) {
		turns = append([]*wire.Content{system}, turns...)
	}
	if hasNamedCountDeclaration(req.Tools) {
		return nil, domain.RequestError(400, "This gateway cannot count generateContentRequest.tools.functionDeclarations. Omit the declarations to count only contents and systemInstruction.")
	}
	return turns, nil
}
