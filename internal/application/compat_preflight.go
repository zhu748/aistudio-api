// Validation shared by the public protocol adapters. Walk only the documented
// envelope: tool arguments, user JSON and example schemas are opaque data.
package application

import (
	"cmp"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/url"
	"strings"
	"unicode"

	"aistudioapi/internal/domain"
	"aistudioapi/internal/wire"
)

func nonblank(v any) bool {
	s, ok := v.(string)
	return ok && strings.TrimSpace(s) != ""
}

func rejectCompat(path, reason string) error {
	return domain.RequestError(400, path+": "+reason)
}

func remoteHTTPURL(v any) bool {
	s, ok := v.(string)
	if !ok || strings.IndexFunc(s, unicode.IsSpace) >= 0 {
		return false
	}
	u, err := url.Parse(s)
	return err == nil && (strings.EqualFold(u.Scheme, "https") || strings.EqualFold(u.Scheme, "http")) && u.Hostname() != ""
}

func isCitationSource(m map[string]any) bool {
	data, _ := m["data"].(string)
	switch m["type"] {
	case "text":
		return m["media_type"] == "text/plain" && nonblank(data)
	case "base64":
		if m["media_type"] != "application/pdf" || len(data)%4 != 0 {
			return false
		}
		prefix, err := base64.StdEncoding.DecodeString(data[:min(len(data), 12)])
		return err == nil && strings.HasPrefix(string(prefix), "%PDF-")
	}
	return false
}

func claudeCitationIndex(block map[string]any) int {
	if pickString(block, "text") == "" {
		return -1
	}
	for i, raw := range pickList(block, "citations") {
		m := asMap(raw)
		d, ok := asInt(m["document_index"])
		if !ok || d < 0 || !nonblank(m["cited_text"]) {
			continue
		}
		if m["document_title"] != nil {
			if _, ok := m["document_title"].(string); !ok {
				continue
			}
		}
		from, to, minIndex := "start_char_index", "end_char_index", 0
		switch m["type"] {
		case "char_location":
		case "page_location":
			from, to, minIndex = "start_page_number", "end_page_number", 1
		default:
			continue
		}
		a, okA := asInt(m[from])
		b, okB := asInt(m[to])
		if okA && okB && a >= minIndex && a < b {
			return i
		}
	}
	return -1
}

func claudePreflight(raw map[string]any) error {
	var firstResultURL string
	for i, entry := range pickList(raw, "messages") {
		msg := asMap(entry)
		role := strings.ToLower(strings.TrimSpace(pickString(msg, "role")))
		if role != "user" && role != "assistant" {
			continue
		}
		for j, b := range pickList(msg, "content") {
			block := asMap(b)
			kind := pickString(block, "type")
			path := func() string { return fmt.Sprintf("messages[%d].content[%d]", i, j) }
			if role == "assistant" {
				switch kind {
				case "redacted_thinking":
					if nonblank(block["data"]) {
						return rejectCompat(path()+".redacted_thinking.data", "opaque assistant history cannot be replayed; send visible history explicitly")
					}
				case "thinking":
					if block["thinking"] == "" && nonblank(block["signature"]) && decodeSignatureEnvelope(pickString(block, "signature")) == "" {
						return rejectCompat(path()+".thinking.signature", "opaque assistant history cannot be replayed")
					}
				case "text":
					if k := claudeCitationIndex(block); k >= 0 {
						return rejectCompat(fmt.Sprintf("%s.citations[%d]", path(), k), "structured document citations cannot be replayed")
					}
				}
				continue
			}
			check := func(m map[string]any, k int) error {
				kind := pickString(m, "type")
				src := pickMap(m, "source")
				field := func() string {
					if k < 0 {
						return path()
					}
					return fmt.Sprintf("%s.content[%d]", path(), k)
				}
				switch kind {
				case "document", "image":
					if k < 0 && kind == "document" && pickMap(m, "citations")["enabled"] == true && isCitationSource(src) {
						return rejectCompat(field()+".citations.enabled", "structured document citations are not supported")
					}
					if src["type"] == "file" && nonblank(src["file_id"]) {
						return rejectCompat(field()+".source.file_id", "hosted file references are not supported; use inline content")
					}
					if k >= 0 && kind == "image" && src["type"] == "url" && firstResultURL == "" && remoteHTTPURL(src["url"]) {
						firstResultURL = field() + ".source.url"
					}
				case "tool_reference":
					if k >= 0 && nonblank(m["tool_name"]) {
						return rejectCompat(field(), "tool_reference is not supported in tool_result content")
					}
				case "search_result":
					return rejectCompat(field(), "search_result is not supported; send plain text only if source metadata is not needed")
				}
				return nil
			}
			if kind == "tool_result" {
				for k, child := range pickList(block, "content") {
					if err := check(asMap(child), k); err != nil {
						return err
					}
				}
			} else if err := check(block, -1); err != nil {
				return err
			}
		}
	}
	choice := pickMap(raw, "tool_choice")
	if value, supplied := choice["disable_parallel_tool_use"]; supplied {
		disabled, ok := value.(bool)
		if !ok {
			return rejectCompat("tool_choice.disable_parallel_tool_use", "must be a boolean")
		}
		if disabled {
			switch choice["type"] {
			case "auto", "any":
			case "tool":
				if !nonblank(choice["name"]) {
					return rejectCompat("tool_choice.name", "must name the required tool")
				}
			default:
				return rejectCompat("tool_choice.disable_parallel_tool_use", "requires auto, any, or tool")
			}
		}
	}
	if choice["type"] != "none" {
		selected := ""
		if choice["type"] == "tool" {
			selected = pickString(choice, "name")
		}
		hosted := -1
		for i, item := range pickList(raw, "tools") {
			m := asMap(item)
			name := pickString(m, "name")
			if (m["type"] != nil && m["type"] != "custom") || strings.TrimSpace(name) == "" || (selected != "" && name != selected) || pickMap(m, "input_schema")["type"] != "object" {
				continue
			}
			if m["strict"] == true {
				return rejectCompat(fmt.Sprintf("tools[%d].strict", i), "strict tool input validation is not supported")
			}
			if callers := pickList(m, "allowed_callers"); hosted < 0 && len(callers) > 0 {
				hostedOnly := true
				for _, caller := range callers {
					switch caller {
					case "code_execution_20250825", "code_execution_20260120", "code_execution_20260521":
					default:
						hostedOnly = false
					}
				}
				if hostedOnly {
					hosted = i
				}
			}
		}
		if hosted >= 0 {
			return rejectCompat(fmt.Sprintf("tools[%d].allowed_callers", hosted), "only direct calls to custom tools are supported")
		}
	}
	if firstResultURL != "" {
		return rejectCompat(firstResultURL, "URL images are not supported in tool_result; use an inline base64 image")
	}
	return nil
}

// claudeResultDocument returns textual payload or an inline PDF next to the result.
// Typed file/URL references are never fetched in this narrow result projection.
func claudeResultDocument(doc map[string]any) ([]string, map[string]any, error) {
	src := pickMap(doc, "source")
	switch src["type"] {
	case "text":
		if s, ok := src["data"].(string); ok && src["media_type"] == "text/plain" {
			return []string{s}, nil, nil
		}
	case "content":
		if s, ok := src["content"].(string); ok {
			return []string{s}, nil, nil
		}
		if len(doc) != 2 || len(src) != 2 {
			return nil, nil, nil
		}
		var texts []string
		for _, part := range pickList(src, "content") {
			c := asMap(part)
			txt, ok := c["text"].(string)
			if len(c) != 2 || c["type"] != "text" || !ok {
				return nil, nil, nil
			}
			texts = append(texts, txt)
		}
		return texts, nil, nil
	case "base64":
		if src["media_type"] == "application/pdf" && nonblank(src["data"]) {
			data, err := normalizeMediaBase64(pickString(src, "data"))
			if err != nil {
				return nil, nil, err
			}
			return nil, map[string]any{"inlineData": map[string]any{"mimeType": "application/pdf", "data": data}}, nil
		}
	}
	return nil, nil, nil
}

func directResponsesTool(m map[string]any) bool {
	if v, ok := m["defer_loading"]; ok && v != false {
		return false
	}
	if v, ok := m["async"]; ok {
		if _, b := v.(bool); !b {
			return false
		}
	}
	if m["allowed_callers"] == nil {
		return true
	}
	names := pickList(m, "allowed_callers")
	direct := false
	for _, v := range names {
		switch v {
		case "direct":
			direct = true
		case "programmatic":
		default:
			return false
		}
	}
	return direct
}

func customFormat(raw any, chat bool) bool {
	m := asMap(raw)
	if m["type"] == "text" {
		return len(m) == 1
	}
	if m["type"] != "grammar" {
		return false
	}
	if chat {
		if len(m) != 2 {
			return false
		}
		m = pickMap(m, "grammar")
		if len(m) != 2 {
			return false
		}
	} else if len(m) != 3 {
		return false
	}
	_, ok := m["definition"].(string)
	return ok && (m["syntax"] == "regex" || m["syntax"] == "lark")
}

func validateToolSelection(raw map[string]any, chat bool) error {
	tools := pickList(raw, "tools")
	choice := pickMap(raw, "tool_choice")
	if chat && choice["type"] == "allowed_tools" {
		if nested, exists := choice["allowed_tools"]; exists {
			conf := asMap(nested)
			if _, mixed := choice["tools"]; mixed {
				return rejectCompat("tool_choice.allowed_tools", "cannot mix flat and nested allowed_tools")
			}
			if conf["mode"] != "auto" && conf["mode"] != "required" {
				return rejectCompat("tool_choice.allowed_tools.mode", "must be auto or required")
			}
			found := false
			for _, x := range pickList(conf, "tools") {
				m := asMap(x)
				if m["type"] == "function" && nonblank(pickMap(m, "function")["name"]) {
					found = true
					break
				}
			}
			if !found {
				return rejectCompat("tool_choice.allowed_tools.tools", "must include a supported function")
			}
		}
	}
	if !chat && (raw["tool_choice"] == nil || raw["tool_choice"] == "auto" || raw["tool_choice"] == "required") {
		for i, entry := range tools {
			g := asMap(entry)
			_, hasDesc := g["description"].(string)
			if g["type"] != "namespace" || !nonblank(g["name"]) || !hasDesc {
				continue
			}
			for j, child := range pickList(g, "tools") {
				m := asMap(child)
				if m["type"] != "function" || !nonblank(m["name"]) || !directResponsesTool(m) {
					continue
				}
				if v := m["strict"]; v != nil {
					if _, ok := v.(bool); !ok {
						continue
					}
				}
				if v := m["description"]; v != nil {
					if _, ok := v.(string); !ok {
						continue
					}
				}
				if v := m["parameters"]; v != nil && asMap(v) == nil {
					continue
				}
				if v := m["output_schema"]; v != nil && asMap(v) == nil {
					continue
				}
				return rejectCompat(fmt.Sprintf("tools[%d].tools[%d]", i, j), "namespaced function tools are not supported; provide distinct top-level functions")
			}
		}
	}
	if choice["type"] != "custom" || len(choice) != 2 {
		return nil
	}
	selected := choice
	path := "tool_choice.name"
	if chat {
		selected = pickMap(choice, "custom")
		path = "tool_choice.custom.name"
		if len(selected) != 1 {
			return nil
		}
	}
	if !nonblank(selected["name"]) {
		return nil
	}
	for _, entry := range tools {
		t := asMap(entry)
		if t["type"] != "custom" {
			continue
		}
		if chat {
			if len(t) != 2 {
				continue
			}
			t = pickMap(t, "custom")
		} else if !directResponsesTool(t) {
			continue
		}
		if t["name"] != selected["name"] {
			continue
		}
		ordinary := true
		for k := range t {
			switch k {
			case "name", "description", "format":
			case "type", "async", "defer_loading", "allowed_callers":
				if chat {
					ordinary = false
				}
			default:
				ordinary = false
			}
		}
		if !ordinary {
			continue
		}
		if v, exists := t["description"]; exists {
			if _, ok := v.(string); !ok {
				continue
			}
		}
		if v, exists := t["format"]; exists && !customFormat(v, chat) {
			continue
		}
		return rejectCompat(path, "this proxy cannot force a custom tool")
	}
	return nil
}

// Only names explicitly associated with one ID are evidence. A contradictory
// label on the result must not replace the declaration that owned that call.
func indexCompatCall(names map[string]string, id, name string) {
	if id == "" || name == "" {
		return
	}
	if old, seen := names[id]; !seen {
		names[id] = name
	} else if old != name {
		names[id] = ""
	}
}

func compatHistoryCall(name, id string, input any, keepRaw bool) map[string]any {
	args, rewritten := compatHistoryArgs(input, keepRaw)
	call := map[string]any{"name": name, "args": args}
	if id != "" {
		call["id"] = id
	}
	part := map[string]any{"functionCall": call}
	if rewritten {
		part["_compat_args_rewritten"] = true
	}
	return part
}

// Only Responses preserves malformed argument text. All three adapters flag
// replacements, but treat missing, null and blank arguments as an empty object.
func compatHistoryArgs(value any, keepRaw bool) (map[string]any, bool) {
	switch v := value.(type) {
	case map[string]any:
		return v, false
	case string:
		if strings.TrimSpace(v) == "" {
			return map[string]any{}, false
		}
		if args, err := decodeObject([]byte(v)); err == nil {
			return args, false
		}
		if keepRaw {
			return map[string]any{"raw_arguments": v}, true
		}
	}
	return map[string]any{}, value != nil
}

// A missing ID or an unindexed call can still use a hint. A conflicting
// ID has an empty entry in names and must never produce a function response.
func compatHistoryResult(names map[string]string, id, hint string, response map[string]any, legacy bool) (part map[string]any, transcript bool) {
	owner, seen := names[id]
	name := cmp.Or(owner, hint, "unknown")
	if legacy || (seen && owner == "") {
		return map[string]any{"text": compatTranscript("tool_result", name, id, response)}, true
	}
	result := map[string]any{"name": name, "response": response}
	if id != "" {
		result["id"] = id
	}
	part = map[string]any{"functionResponse": result}
	if owner == "" && hint == "" {
		part["_compat_name_rewritten"] = true
	}
	return part, false
}

// The Python request models also accept numeric strings for integer budgets.
func compatInteger(v any) (int, bool) {
	if s, ok := v.(string); ok {
		v = json.Number(strings.TrimSpace(s))
	}
	return asInt(v)
}

// The older Chat function_call/function pair has no stable ID. A plain JSON
// transcript retains the user's history without attaching it to a modern call.
// The same fallback handles contradictory names for one explicit call ID.
func compatTranscript(kind, name, id string, payload any) string {
	type record struct {
		Name    string  `json:"name"`
		ID      *string `json:"id"`
		Payload any     `json:"payload"`
	}
	entry := record{Name: name, Payload: payload}
	if id != "" {
		entry.ID = &id
	}
	return cmp.Or(wire.CompactJSON(map[string]record{kind: entry}), name)
}
