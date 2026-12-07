package application

import (
	"encoding/json"
	"fmt"
	"maps"
	"strconv"
	"strings"

	"aistudioapi/internal/modeldefs"
	"aistudioapi/internal/wire"
)

func nativeInt(v any) (int, bool) {
	if s, ok := v.(string); ok {
		n, err := strconv.Atoi(strings.TrimSpace(s))
		return n, err == nil
	}
	return asInt(v)
}

// The native API rejects unsupported explicit settings instead of silently
// replaying a different request. CountTokens ignores generation options.
func validateNativeModelOptions(req *GeminiRequest) error {
	model := modeldefs.NormalizeModelName(req.Model)
	gc := req.GenerationConfig
	thinking := pick(gc, "thinkingConfig", "thinking_config")
	level := pick(gc, "reasoningEffort", "reasoning_effort")
	if level == nil || level == "" {
		level = req.ReasoningEffort
	}
	var budget, mode any
	switch v := thinking.(type) {
	case map[string]any:
		level = pick(v, "thinkingLevel", "thinking_level", "level")
		budget = pick(v, "thinkingBudget", "thinking_budget", "budget")
		mode = v["mode"]
		// includeThoughts controls presentation, not the thinking mode. In
		// particular false must not turn a requested reasoning level off.
		if _, ok := pickOK(v, "includeThoughts", "include_thoughts"); ok {
			cfg := maps.Clone(gc)
			tc := maps.Clone(v)
			delete(tc, "includeThoughts")
			delete(tc, "include_thoughts")
			cfg[selectedKey(gc, "thinkingConfig", "thinking_config")] = tc
			req.GenerationConfig = cfg
		}
	case []any:
		level = wire.GetAt(v, wire.ThinkingLevelSlot)
		budget = wire.GetAt(v, wire.ThinkingBudgetSlot)
		mode = wire.GetAt(v, wire.ThinkingModeSlot)
	}
	if model != "gemini-4" && !strings.HasPrefix(model, "gemini-4-") {
		return nil
	}
	if v := pick(gc, "maxOutputTokens", "max_output_tokens"); v != nil {
		if n, ok := nativeInt(v); !ok || n < 1 || n > 65536 {
			return fmt.Errorf("generationConfig.maxOutputTokens must be between 1 and 65536 on Gemini 4")
		}
	}
	if s, ok := level.(string); ok && strings.TrimSpace(s) == "" {
		level = nil
	}
	if level != nil {
		n, ok := nativeInt(level)
		if !ok {
			s, strOK := level.(string)
			if strOK && strings.EqualFold(strings.TrimSpace(s), "disable") {
				ok = true
				n = 0
			} else {
				n, ok = parseThinkingLevel(s)
			}
		}
		switch {
		case !ok || n > 6 || n < 0:
			return fmt.Errorf("unknown Gemini 4 thinkingLevel")
		case n == 0:
			return fmt.Errorf("thinking cannot be disabled on Gemini 4")
		case n == 4:
			return fmt.Errorf("MINIMAL thinkingLevel is not supported on Gemini 4")
		}
	}
	for _, item := range [...]struct {
		key   string
		value any
	}{{"thinkingBudget", budget}, {"mode", mode}} {
		if item.value != nil {
			if n, ok := nativeInt(item.value); !ok || n <= 0 {
				return fmt.Errorf("thinkingConfig.%s must be positive on Gemini 4", item.key)
			}
		}
	}
	return nil
}

func namedDeclarationList(tool map[string]any) []any {
	decl := pick(tool, "functionDeclarations", "function_declarations", "functionDeclaration", "function_declaration")
	if m := asMap(decl); m != nil {
		return []any{m}
	}
	return asList(decl)
}

func schemaSizeField(key string) bool {
	switch key {
	case "minItems", "min_items", "minLength", "min_length", "minProperties", "min_properties",
		"maxItems", "max_items", "maxLength", "max_length", "maxProperties", "max_properties":
		return true
	}
	return false
}

// Only a real typed return schema is unsupported. Unknown fields and empty
// SDK placeholders remain inert, and user-owned nested payloads are not scanned.
func nativeReturnSchema(s map[string]any) bool {
	if v := s["type"]; v != nil {
		kind, ok := v.(string)
		if !ok || len(kind) > len("TYPE_UNSPECIFIED") {
			return false
		}
		switch strings.ToUpper(kind) {
		case "STRING", "NUMBER", "INTEGER", "BOOLEAN", "ARRAY", "OBJECT", "NULL":
			return true
		case "TYPE_UNSPECIFIED":
		default:
			return false
		}
	}
	for k, v := range s {
		if (k == "example" || k == "default") && v != nil {
			return true
		}
		switch x := v.(type) {
		case string:
			if schemaSizeField(k) {
				if x != "" && strings.Trim(x, "0123456789") == "" {
					return true
				}
				continue
			}
			switch k {
			case "ref", "title", "description", "format", "pattern":
				if strings.TrimSpace(x) != "" {
					return true
				}
			}
		case []any:
			switch k {
			case "anyOf", "any_of", "enum", "required", "propertyOrdering", "property_ordering":
				if len(x) > 0 {
					return true
				}
			}
		case map[string]any:
			switch k {
			case "defs", "items", "properties", "additionalProperties", "additional_properties":
				if len(x) > 0 {
					return true
				}
			}
		case bool:
			if k == "nullable" || k == "additionalProperties" || k == "additional_properties" {
				return true
			}
		case json.Number:
			if k == "minimum" || k == "maximum" {
				return true
			}
			if schemaSizeField(k) && !strings.ContainsAny(x.String(), ".eE") {
				return true
			}
		}
	}
	return false
}

func nativeReturnField(decl map[string]any) string {
	name, _ := decl["name"].(string)
	if strings.TrimSpace(name) == "" || asMap(decl["function"]) != nil {
		return ""
	}
	if nativeReturnSchema(asMap(decl["response"])) {
		return "response"
	}
	k := selectedKey(decl, "responseJsonSchema", "response_json_schema")
	switch v := decl[k].(type) {
	case bool:
		if !v {
			return k
		}
	case map[string]any:
		if len(v) > 0 {
			return k
		}
	}
	return ""
}

// Apply the public allowlist in the original declaration namespace, before a
// long name is encoded to its shorter wire name. The raw body stays unchanged.
func prepareNativeTools(req *GeminiRequest) error {
	if len(req.Tools) == 0 {
		return nil
	}
	fcc := pickMap(req.ToolConfig, "functionCallingConfig", "function_calling_config")
	rawMode := fcc["mode"]
	mode, _ := asInt(rawMode)
	if s, ok := rawMode.(string); ok {
		mode = modeCodes[strings.ToUpper(strings.TrimSpace(s))]
	}
	if mode == 3 {
		req.Tools = nil
		return nil
	}
	var allowed map[string]bool
	if list := pickList(fcc, "allowedFunctionNames", "allowed_function_names"); len(list) > 0 {
		allowed = make(map[string]bool, len(list))
		for _, n := range list {
			if name, ok := n.(string); ok {
				allowed[name] = true
			}
		}
	}
	selected := make(map[string]string)
	fileIndex := -1
	for ti, original := range req.Tools {
		tool := original
		if search, ok := pickOK(tool, "fileSearch", "file_search"); ok {
			m := asMap(search)
			if fileIndex < 0 {
				for _, x := range pickList(m, "fileSearchStoreNames", "file_search_store_names") {
					if name, ok := x.(string); ok && strings.TrimSpace(name) != "" {
						fileIndex = ti
						break
					}
				}
			}
			tool = maps.Clone(tool)
			delete(tool, "fileSearch")
			delete(tool, "file_search")
		}
		if _, has := pickOK(tool, "functionDeclarations", "function_declarations", "functionDeclaration", "function_declaration"); has {
			decls := namedDeclarationList(tool)
			var kept []any
			for di, raw := range decls {
				d := asMap(raw)
				effective := d
				if fn := asMap(d["function"]); fn != nil {
					effective = fn
				}
				name := pickString(effective, "name")
				if name == "" {
					return fmt.Errorf("functionDeclarations[].name is required")
				}
				if allowed != nil {
					if !allowed[name] {
						continue
					}
					short := wire.WireFunctionName(name)
					if old, ok := selected[short]; ok && old != name {
						return fmt.Errorf("selected functions have the same wire name; rename one of them")
					}
					selected[short] = name
				}
				if k := nativeReturnField(d); k != "" {
					return fmt.Errorf("tools[%d].functionDeclarations[%d].%s: this proxy cannot forward the function's return schema", ti, di, k)
				}
				kept = append(kept, raw)
			}
			tool = maps.Clone(tool)
			for _, k := range [...]string{"functionDeclarations", "function_declarations", "functionDeclaration", "function_declaration"} {
				delete(tool, k)
			}
			if len(kept) > 0 {
				tool["functionDeclarations"] = kept
			}
		}
		req.Tools[ti] = tool
	}
	if fileIndex >= 0 {
		return fmt.Errorf("tools[%d].fileSearch.fileSearchStoreNames: this proxy cannot search the specified file stores", fileIndex)
	}
	return nil
}
