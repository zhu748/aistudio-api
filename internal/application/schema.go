// Package application implements request normalization and the Gemini lifecycle.
package application

import (
	"encoding/json"
	"sort"
	"strconv"
	"strings"

	"aistudioapi/internal/domain"
	"aistudioapi/internal/wire"
)

var schemaTypeCodes = map[string]int{
	"string": 1, "number": 2, "float": 2, "integer": 3, "int": 3,
	"boolean": 4, "bool": 4, "array": 5, "object": 6, "null": 7,
}

var supportedWireFormats = map[string]bool{
	"enum": true, "date-time": true,
	"float": true, "double": true, "int32": true, "int64": true,
}

// EncodeSchemaToWire encodes a JSON Schema into the AI Studio wire form.
func EncodeSchemaToWire(schema map[string]any) []any {
	return encodeSchema(schema, schema, map[string]bool{}, 0)
}

func unescapeJSONPointer(token string) string {
	return strings.NewReplacer("~1", "/", "~0", "~").Replace(token)
}

func lookupJSONPointer(root map[string]any, ref string) (map[string]any, bool) {
	if root == nil || !strings.HasPrefix(ref, "#/") {
		return nil, false
	}
	parts := strings.Split(strings.TrimPrefix(ref, "#/"), "/")
	var cur any = root
	for _, raw := range parts {
		token := unescapeJSONPointer(raw)
		switch node := cur.(type) {
		case map[string]any:
			v, ok := node[token]
			if !ok {
				return nil, false
			}
			cur = v
		case []any:
			idx, err := strconv.Atoi(token)
			if err != nil || idx < 0 || idx >= len(node) {
				return nil, false
			}
			cur = node[idx]
		default:
			return nil, false
		}
	}
	m, ok := cur.(map[string]any)
	return m, ok
}

func resolveSchemaRef(schema, root map[string]any, visiting map[string]bool) (map[string]any, []string) {
	var refs []string
	cur := schema
	for depth := 0; depth < 32; depth++ {
		ref, ok := firstString(cur["$ref"])
		if !ok {
			ref, ok = firstString(cur["ref"])
		}
		if !ok || !strings.HasPrefix(ref, "#/") || visiting[ref] {
			break
		}
		target, found := lookupJSONPointer(root, ref)
		if !found {
			break
		}
		visiting[ref] = true
		refs = append(refs, ref)
		merged := make(map[string]any, len(target)+len(cur))
		for k, v := range target {
			merged[k] = v
		}
		for k, v := range cur {
			if k == "$ref" || k == "ref" || k == "$defs" || k == "definitions" || k == "defs" {
				continue
			}
			if k == "description" {
				if s, ok := v.(string); ok && strings.TrimSpace(s) != "" {
					merged[k] = v
				}
				continue
			}
			merged[k] = v
		}
		cur = merged
	}
	return cur, refs
}

func isNullBranch(m map[string]any) bool {
	if t, ok := firstString(m["type"]); ok && strings.EqualFold(t, "null") {
		return true
	}
	if list, ok := m["type"].([]any); ok && len(list) == 1 {
		if s, ok := list[0].(string); ok && strings.EqualFold(s, "null") {
			return true
		}
	}
	return false
}

func collapseNullableCombiner(schema map[string]any) (map[string]any, bool) {
	for _, key := range []string{"anyOf", "any_of", "oneOf", "one_of"} {
		list, ok := schema[key].([]any)
		if !ok || len(list) < 2 {
			continue
		}
		hasNull := false
		var nonNull []map[string]any
		for _, item := range list {
			m, ok := item.(map[string]any)
			if !ok {
				continue
			}
			if isNullBranch(m) {
				hasNull = true
				continue
			}
			nonNull = append(nonNull, m)
		}
		if !hasNull {
			continue
		}
		if len(nonNull) == 1 {
			merged := make(map[string]any, len(nonNull[0])+len(schema))
			for k, v := range nonNull[0] {
				merged[k] = v
			}
			for k, v := range schema {
				if k == key {
					continue
				}
				if _, exists := merged[k]; !exists || k == "description" || k == "default" {
					merged[k] = v
				}
			}
			merged["nullable"] = true
			return merged, true
		}
		if len(nonNull) > 1 {
			cp := make(map[string]any, len(schema)+1)
			for k, v := range schema {
				cp[k] = v
			}
			kept := make([]any, len(nonNull))
			for i, b := range nonNull {
				kept[i] = b
			}
			cp[key] = kept
			cp["nullable"] = true
			return cp, true
		}
	}
	return schema, false
}

func hasSchemaCombiner(schema map[string]any) bool {
	for _, key := range []string{"anyOf", "any_of", "oneOf", "one_of", "allOf", "all_of"} {
		if len(pickList(schema, key)) > 0 {
			return true
		}
	}
	return false
}

func inferTypeCode(schema map[string]any) (int, bool, bool) {
	nullable := false
	rawType := schema["type"]
	switch t := rawType.(type) {
	case string:
		low := strings.ToLower(strings.TrimSpace(t))
		if low == "null" {
			nullable = true
		} else if code, ok := schemaTypeCodes[low]; ok {
			return code, false, true
		}
	case []any:
		var chosen string
		for _, item := range t {
			if s, ok := item.(string); ok {
				low := strings.ToLower(strings.TrimSpace(s))
				if low == "null" {
					nullable = true
				} else if chosen == "" {
					chosen = low
				}
			}
		}
		if code, ok := schemaTypeCodes[chosen]; ok && code != 7 {
			return code, nullable, true
		}
	case []string:
		var chosen string
		for _, s := range t {
			low := strings.ToLower(strings.TrimSpace(s))
			if low == "null" {
				nullable = true
			} else if chosen == "" {
				chosen = low
			}
		}
		if code, ok := schemaTypeCodes[chosen]; ok && code != 7 {
			return code, nullable, true
		}
	}
	if _, ok := schema["properties"]; ok {
		return 6, nullable, true
	}
	if _, ok := schema["items"]; ok {
		return 5, nullable, true
	}
	if _, ok := schema["prefixItems"]; ok {
		return 5, nullable, true
	}
	if cv, ok := schema["const"]; ok && cv != nil {
		switch cv.(type) {
		case string:
			return 1, nullable, true
		case bool:
			return 4, nullable, true
		case int, int64:
			return 3, nullable, true
		case float64:
			return 2, nullable, true
		case json.Number:
			if strings.ContainsAny(cv.(json.Number).String(), ".eE") {
				return 2, nullable, true
			}
			return 3, nullable, true
		case []any:
			return 5, nullable, true
		case map[string]any:
			return 6, nullable, true
		}
	}
	if enum, ok := schema["enum"].([]any); ok && len(enum) > 0 {
		allStr, allBool, allInt, allNum := true, true, true, true
		nonNullCount := 0
		for _, v := range enum {
			if v == nil {
				nullable = true
				continue
			}
			nonNullCount++
			switch x := v.(type) {
			case string:
				allBool, allInt, allNum = false, false, false
			case bool:
				allStr, allInt, allNum = false, false, false
			case int, int64:
				allStr, allBool = false, false
			case float64:
				allStr, allBool, allInt = false, false, false
			case json.Number:
				allStr, allBool = false, false
				if strings.ContainsAny(x.String(), ".eE") {
					allInt = false
				}
			default:
				allStr, allBool, allInt, allNum = false, false, false, false
			}
		}
		if nonNullCount > 0 {
			switch {
			case allStr:
				return 1, nullable, true
			case allBool:
				return 4, nullable, true
			case allInt:
				return 3, nullable, true
			case allNum:
				return 2, nullable, true
			}
		}
	}
	if hasSchemaCombiner(schema) {
		return 0, nullable, false
	}
	return 6, nullable, true
}

func encodeSchema(schema, root map[string]any, visiting map[string]bool, depth int) []any {
	if depth > 64 || schema == nil {
		return []any{6}
	}
	resolved, refs := resolveSchemaRef(schema, root, visiting)
	for _, ref := range refs {
		defer delete(visiting, ref)
	}
	schema = resolved
	if collapsed, ok := collapseNullableCombiner(schema); ok {
		schema = collapsed
		resolved2, refs2 := resolveSchemaRef(schema, root, visiting)
		for _, ref := range refs2 {
			defer delete(visiting, ref)
		}
		schema = resolved2
	}

	out := make([]any, 0, 23)
	typeCode, inferredNullable, hasType := inferTypeCode(schema)
	if hasType {
		if typeCode < 1 || typeCode > 6 {
			typeCode = 6
		}
		wire.SetAt(&out, wire.SchemaType, typeCode)
	}
	desc := ""
	if v, ok := firstString(schema["description"]); ok {
		desc = v
	}
	if v, ok := firstString(schema["format"]); ok {
		if supportedWireFormats[strings.ToLower(strings.TrimSpace(v))] {
			wire.SetAt(&out, wire.SchemaFormat, v)
		} else {
			if desc == "" {
				desc = "(format: " + v + ")"
			} else {
				desc += " (format: " + v + ")"
			}
		}
	}
	if def, ok := schema["default"]; ok && def != nil {
		if desc == "" {
			desc = "(default: " + compactValue(def) + ")"
		} else {
			desc += " (default: " + compactValue(def) + ")"
		}
	}
	if desc != "" {
		wire.SetAt(&out, wire.SchemaDescription, desc)
	}
	enumHasNull := false
	if enum, ok := schema["enum"].([]any); ok && len(enum) > 0 {
		vals := make([]any, 0, len(enum))
		for _, v := range enum {
			if v == nil {
				enumHasNull = true
				continue
			}
			sv := stringOrValue(v)
			if s, ok := sv.(string); ok && s == "" {
				continue
			}
			vals = append(vals, sv)
		}
		if len(vals) > 0 {
			wire.SetAt(&out, wire.SchemaEnum, vals)
		}
	} else if cv, ok := schema["const"]; ok && cv != nil {
		sv := stringOrValue(cv)
		if s, ok := sv.(string); !ok || s != "" {
			wire.SetAt(&out, wire.SchemaEnum, []any{sv})
		}
	}
	if nullable, ok := schema["nullable"].(bool); (ok && nullable) || inferredNullable || enumHasNull {
		wire.SetAt(&out, wire.SchemaNullable, true)
	}
	if items, ok := schema["items"].(map[string]any); ok {
		wire.SetAt(&out, wire.SchemaItems, encodeSchema(items, root, visiting, depth+1))
	} else if items, ok := schema["items"].(bool); ok && items {
		wire.SetAt(&out, wire.SchemaItems, []any{6})
	} else if prefixItems := asList(schema["prefixItems"]); len(prefixItems) > 0 {
		var itemSchemas []map[string]any
		for _, item := range prefixItems {
			if m, ok := item.(map[string]any); ok {
				itemSchemas = append(itemSchemas, m)
			}
		}
		if len(itemSchemas) == 1 {
			wire.SetAt(&out, wire.SchemaItems, encodeSchema(itemSchemas[0], root, visiting, depth+1))
		} else if len(itemSchemas) > 1 {
			anyList := make([]any, len(itemSchemas))
			for i, s := range itemSchemas {
				anyList[i] = s
			}
			wire.SetAt(&out, wire.SchemaItems, encodeSchema(map[string]any{"anyOf": anyList}, root, visiting, depth+1))
		}
	}
	if props, ok := schema["properties"].(map[string]any); ok {
		keys := sortedKeys(props)
		encoded := make([]any, 0, len(keys))
		for _, k := range keys {
			if pm, ok := props[k].(map[string]any); ok {
				encoded = append(encoded, []any{k, encodeSchema(pm, root, visiting, depth+1)})
			} else {
				encoded = append(encoded, []any{k, []any{6}})
			}
		}
		wire.SetAt(&out, wire.SchemaProperties, encoded)
		if explicitOrder := asList(pick(schema, "propertyOrdering", "property_ordering")); len(explicitOrder) > 0 {
			order := make([]any, 0, len(explicitOrder))
			for _, item := range explicitOrder {
				if s, ok := item.(string); ok && s != "" {
					order = append(order, s)
				}
			}
			if len(order) > 0 {
				wire.SetAt(&out, wire.SchemaPropertyOrdering, order)
			}
		} else {
			order := make([]any, 0, len(keys))
			for _, k := range keys {
				order = append(order, k)
			}
			wire.SetAt(&out, wire.SchemaPropertyOrdering, order)
		}
	}
	if required := asList(schema["required"]); len(required) > 0 {
		vals := make([]any, 0, len(required))
		for _, v := range required {
			vals = append(vals, stringOrValue(v))
		}
		wire.SetAt(&out, wire.SchemaRequired, vals)
	}
	setNumeric := func(idx int, keys ...string) {
		for _, k := range keys {
			if v, ok := schema[k]; ok {
				if n, ok := numberValue(v); ok {
					wire.SetAt(&out, idx, n)
					return
				}
			}
		}
	}
	setNumeric(wire.SchemaMinProperties, "minProperties", "min_properties")
	setNumeric(wire.SchemaMaxProperties, "maxProperties", "max_properties")
	setNumeric(wire.SchemaMinimum, "minimum", "min")
	setNumeric(wire.SchemaMaximum, "maximum", "max")
	setNumeric(wire.SchemaMinLength, "minLength", "min_length")
	setNumeric(wire.SchemaMaxLength, "maxLength", "max_length")
	setNumeric(wire.SchemaMaxItems, "maxItems", "max_items")
	setNumeric(wire.SchemaMinItems, "minItems", "min_items")
	if v, ok := firstString(schema["pattern"]); ok {
		wire.SetAt(&out, wire.SchemaPattern, v)
	}
	if v, ok := schema["example"]; ok {
		wire.SetAt(&out, wire.SchemaExample, stringOrValue(v))
	}
	for _, pair := range []struct {
		idx  int
		keys []string
	}{
		{wire.SchemaOneOf, []string{"oneOf", "one_of"}},
		{wire.SchemaAnyOf, []string{"anyOf", "any_of"}},
		{wire.SchemaAllOf, []string{"allOf", "all_of"}},
	} {
		if list := pickList(schema, pair.keys...); len(list) > 0 {
			encoded := make([]any, 0, len(list))
			for _, item := range list {
				if m, ok := item.(map[string]any); ok {
					encoded = append(encoded, encodeSchema(m, root, visiting, depth+1))
				}
			}
			if len(encoded) > 0 {
				wire.SetAt(&out, pair.idx, encoded)
			}
		}
	}
	if not, ok := schema["not"].(map[string]any); ok {
		wire.SetAt(&out, wire.SchemaNot, encodeSchema(not, root, visiting, depth+1))
	}
	return wire.Compact(out, wire.SchemaPropertyOrdering)
}

func firstString(v any) (string, bool) {
	s, ok := v.(string)
	return s, ok && s != ""
}

func stringOrValue(v any) any {
	if s, ok := v.(string); ok {
		return s
	}
	return compactValue(v)
}

func compactValue(v any) string {
	return wire.CompactJSON(v)
}

func numberValue(v any) (float64, bool) {
	switch n := v.(type) {
	case int:
		return float64(n), true
	case int64:
		return float64(n), true
	case float64:
		return n, true
	case json.Number:
		if f, err := n.Float64(); err == nil {
			return f, true
		}
	}
	return 0, false
}

func sortedKeys(m map[string]any) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

const (
	toolArgumentsSchemaNote = "Arguments must follow this JSON Schema: "
	responseSchemaNote      = "The response must follow this JSON Schema: "
	maxSchemaExpansionDepth = 64
	maxSchemaExpansionNodes = 10000
)

var declarationLossyKeys = map[string]bool{
	"additionalProperties":  true,
	"additional_properties": true,
	"prefixItems":           true,
	"prefix_items":          true,
	"propertyNames":         true,
	"property_names":        true,
	"exclusiveMinimum":      true,
	"exclusive_minimum":     true,
	"exclusiveMaximum":      true,
	"exclusive_maximum":     true,
	"uniqueItems":           true,
	"unique_items":          true,
	"multipleOf":            true,
	"multiple_of":           true,
	"patternProperties":     true,
	"pattern_properties":    true,
	"dependentSchemas":      true,
	"dependent_schemas":     true,
	"dependentRequired":     true,
	"dependent_required":    true,
	"contains":              true,
	"minContains":           true,
	"min_contains":          true,
	"maxContains":           true,
	"max_contains":          true,
	"$ref":                  true,
}

var responseLossyKeys = map[string]bool{
	"prefixItems":        true,
	"prefix_items":       true,
	"propertyNames":      true,
	"property_names":     true,
	"exclusiveMinimum":   true,
	"exclusive_minimum":  true,
	"exclusiveMaximum":   true,
	"exclusive_maximum":  true,
	"uniqueItems":        true,
	"unique_items":       true,
	"multipleOf":         true,
	"multiple_of":        true,
	"patternProperties":  true,
	"pattern_properties": true,
	"dependentSchemas":   true,
	"dependent_schemas":  true,
	"dependentRequired":  true,
	"dependent_required": true,
	"contains":           true,
	"minContains":        true,
	"min_contains":       true,
	"maxContains":        true,
	"max_contains":       true,
}

var shapeKeyAliases = map[string]string{
	"minLength":        "min_length",
	"maxLength":        "max_length",
	"minItems":         "min_items",
	"maxItems":         "max_items",
	"minProperties":    "min_properties",
	"maxProperties":    "max_properties",
	"propertyOrdering": "property_ordering",
}

func deepCopyJSONValue(v any) any {
	switch x := v.(type) {
	case map[string]any:
		cp := make(map[string]any, len(x))
		for k, val := range x {
			cp[k] = deepCopyJSONValue(val)
		}
		return cp
	case []any:
		cp := make([]any, len(x))
		for i, item := range x {
			cp[i] = deepCopyJSONValue(item)
		}
		return cp
	default:
		return v
	}
}

func deepCopySchemaMap(m map[string]any) map[string]any {
	if m == nil {
		return nil
	}
	cp, _ := deepCopyJSONValue(m).(map[string]any)
	return cp
}

func completeRequiredAtNode(schema map[string]any) {
	reqList := asList(schema["required"])
	if len(reqList) == 0 {
		return
	}
	props, _ := schema["properties"].(map[string]any)
	for _, item := range reqList {
		name, ok := item.(string)
		if !ok || name == "" {
			continue
		}
		if props != nil {
			if _, exists := props[name]; exists {
				continue
			}
		}
		if props == nil {
			props = map[string]any{}
			schema["properties"] = props
		}
		props[name] = map[string]any{}
	}
}

func defineRequiredProperties(schema map[string]any) {
	if schema == nil {
		return
	}
	completeRequiredAtNode(schema)
	for key, child := range schema {
		switch key {
		case "properties", "$defs", "definitions":
			if m, ok := child.(map[string]any); ok {
				for _, nested := range m {
					if nm, ok := nested.(map[string]any); ok {
						defineRequiredProperties(nm)
					}
				}
			}
		case "items", "additionalProperties", "additional_properties", "not", "not_":
			if nm, ok := child.(map[string]any); ok {
				defineRequiredProperties(nm)
			}
		case "anyOf", "any_of", "oneOf", "one_of", "allOf", "all_of", "prefixItems", "prefix_items":
			if list, ok := child.([]any); ok {
				for _, item := range list {
					if nm, ok := item.(map[string]any); ok {
						defineRequiredProperties(nm)
					}
				}
			}
		}
	}
}

func schemaHasLossyKeys(node any, response bool) bool {
	switch x := node.(type) {
	case map[string]any:
		for key, val := range x {
			if response {
				if responseLossyKeys[key] {
					return true
				}
				if key == "additionalProperties" || key == "additional_properties" {
					if b, ok := val.(bool); !ok || b {
						return true
					}
				}
			} else if declarationLossyKeys[key] {
				if key == "additionalProperties" || key == "additional_properties" {
					if b, ok := val.(bool); !ok || b {
						return true
					}
				} else {
					return true
				}
			}
			if schemaHasLossyKeys(val, response) {
				return true
			}
		}
		return false
	case []any:
		for _, item := range x {
			if schemaHasLossyKeys(item, response) {
				return true
			}
		}
		return false
	default:
		return false
	}
}

func schemaHasEmptyEnum(node any) bool {
	switch x := node.(type) {
	case map[string]any:
		switch enum := x["enum"].(type) {
		case []any:
			for _, v := range enum {
				if s, ok := v.(string); ok && s == "" {
					return true
				}
			}
		case []string:
			for _, s := range enum {
				if s == "" {
					return true
				}
			}
		}
		for _, val := range x {
			if schemaHasEmptyEnum(val) {
				return true
			}
		}
		return false
	case []any:
		for _, item := range x {
			if schemaHasEmptyEnum(item) {
				return true
			}
		}
		return false
	default:
		return false
	}
}

type schemaExpandStatus struct {
	cyclicOrUnresolved bool
	exceededBudget     bool
}

func checkSchemaExpandable(schema map[string]any) schemaExpandStatus {
	remaining := maxSchemaExpansionNodes
	var status schemaExpandStatus
	var walk func(node any, active map[string]bool, depth int)
	walk = func(node any, active map[string]bool, depth int) {
		if status.exceededBudget {
			return
		}
		remaining--
		if depth > maxSchemaExpansionDepth || remaining < 0 {
			status.exceededBudget = true
			return
		}
		switch x := node.(type) {
		case []any:
			for _, item := range x {
				walk(item, active, depth+1)
				if status.exceededBudget {
					return
				}
			}
		case map[string]any:
			if ref, ok := x["$ref"].(string); ok && ref != "" {
				if !strings.HasPrefix(ref, "#/") {
					status.cyclicOrUnresolved = true
					return
				}
				if active[ref] {
					status.cyclicOrUnresolved = true
					return
				}
				target, found := lookupJSONPointer(schema, ref)
				if !found {
					status.cyclicOrUnresolved = true
					return
				}
				active[ref] = true
				walk(target, active, depth+1)
				delete(active, ref)
				for k, v := range x {
					if k == "$ref" {
						continue
					}
					walk(v, active, depth+1)
					if status.exceededBudget {
						return
					}
				}
				return
			}
			for key, val := range x {
				if key == "$defs" || key == "definitions" {
					continue
				}
				switch key {
				case "properties", "patternProperties", "dependentSchemas":
					if m, ok := val.(map[string]any); ok {
						for _, child := range m {
							walk(child, active, depth+1)
						}
					}
				case "items", "prefixItems", "prefix_items", "anyOf", "any_of", "oneOf", "one_of",
					"allOf", "all_of", "not", "not_", "additionalProperties", "propertyNames",
					"contains", "if", "then", "else":
					walk(val, active, depth+1)
				}
				if status.exceededBudget {
					return
				}
			}
		}
	}
	walk(schema, map[string]bool{}, 0)
	return status
}

func toolSchemaShape(v any) map[string]any {
	res := map[string]any{}
	m, ok := v.(map[string]any)
	if !ok || m == nil {
		return res
	}
	for _, key := range []string{
		"type", "format", "nullable", "description", "required",
		"minimum", "maximum", "minLength", "maxLength", "pattern",
		"minItems", "maxItems", "minProperties", "maxProperties", "propertyOrdering",
	} {
		if val, exists := m[key]; exists {
			res[key] = val
		} else if alias, ok := shapeKeyAliases[key]; ok {
			if val, exists := m[alias]; exists {
				res[key] = val
			}
		}
	}
	if constant, hasConst := m["const"]; hasConst && constant != nil {
		prevDesc, _ := res["description"].(string)
		res["description"] = prevDesc + "\nThe value must be: " + compactValue(constant)
		switch cv := constant.(type) {
		case bool:
			res["type"] = "boolean"
		case int, int64:
			res["type"] = "integer"
			res["minimum"] = cv
			res["maximum"] = cv
		case float64:
			if cv == float64(int64(cv)) {
				res["type"] = "integer"
			} else {
				res["type"] = "number"
			}
			res["minimum"] = cv
			res["maximum"] = cv
		case json.Number:
			if n, err := cv.Float64(); err == nil {
				if n == float64(int64(n)) && !strings.ContainsAny(cv.String(), ".eE") {
					res["type"] = "integer"
				} else {
					res["type"] = "number"
				}
				res["minimum"] = cv
				res["maximum"] = cv
			}
		case string:
			res["type"] = "string"
			res["enum"] = []any{cv}
		case []any:
			res["type"] = "array"
		case map[string]any:
			res["type"] = "object"
		}
	}
	if enumList := asList(m["enum"]); len(enumList) > 0 {
		allStr := true
		for _, item := range enumList {
			if _, ok := item.(string); !ok {
				allStr = false
				break
			}
		}
		if allStr {
			res["enum"] = enumList
		}
	}
	isNullOnly := false
	switch t := res["type"].(type) {
	case string:
		isNullOnly = strings.EqualFold(strings.TrimSpace(t), "null")
	case []any:
		if len(t) > 0 {
			isNullOnly = true
			for _, item := range t {
				if s, ok := item.(string); !ok || !strings.EqualFold(strings.TrimSpace(s), "null") {
					isNullOnly = false
					break
				}
			}
		}
	}
	if constant, hasConst := m["const"]; isNullOnly || (hasConst && constant == nil) {
		res["type"] = "string"
		res["nullable"] = true
		res["description"] = "The value must be JSON null"
	}
	if props, ok := m["properties"].(map[string]any); ok {
		cp := make(map[string]any, len(props))
		for name, child := range props {
			cp[name] = toolSchemaShape(child)
		}
		res["properties"] = cp
	}
	if items, exists := m["items"]; exists {
		res["items"] = toolSchemaShape(items)
	}
	for _, key := range []string{"anyOf", "oneOf", "allOf"} {
		if branches := asList(m[key]); branches != nil {
			cp := make([]any, len(branches))
			for i, b := range branches {
				cp[i] = toolSchemaShape(b)
			}
			res[key] = cp
		}
	}
	return res
}

func compactSchemaJSON(schema map[string]any) string {
	if _, hasDialect := schema["$schema"]; hasDialect {
		cp := make(map[string]any, len(schema))
		for k, v := range schema {
			if k != "$schema" {
				cp[k] = v
			}
		}
		schema = cp
	}
	return wire.CompactJSON(schema)
}

func encodeSchemaWithFallback(schema map[string]any) ([]any, bool) {
	status := checkSchemaExpandable(schema)
	failed := status.cyclicOrUnresolved || status.exceededBudget
	if status.exceededBudget {
		shape := toolSchemaShape(schema)
		if shapeStatus := checkSchemaExpandable(shape); !shapeStatus.exceededBudget && !shapeStatus.cyclicOrUnresolved {
			return EncodeSchemaToWire(shape), true
		}
		return []any{6}, true
	}
	return EncodeSchemaToWire(schema), failed
}

// EncodeFunctionDeclaration encodes one function declaration.
func EncodeFunctionDeclaration(decl map[string]any) ([]any, error) {
	if nested, ok := decl["function"].(map[string]any); ok {
		decl = nested
	}
	name, _ := firstString(decl["name"])
	if name == "" {
		return nil, domain.RequestError(400, "functionDeclarations[].name is required")
	}
	description, _ := firstString(decl["description"])
	strict, _ := decl["strict"].(bool)

	var rawParams any
	for _, key := range []string{"parameters", "parametersJsonSchema", "parameters_json_schema", "input_schema", "parameters_schema"} {
		if v, exists := decl[key]; exists && v != nil {
			if m, ok := v.(map[string]any); ok && len(m) == 0 {
				continue
			}
			rawParams = v
			break
		}
	}

	out := []any{wire.WireFunctionName(name), nil}
	if paramsMap, ok := rawParams.(map[string]any); ok && len(paramsMap) > 0 {
		normalized := deepCopySchemaMap(paramsMap)
		defineRequiredProperties(normalized)
		paramsWire, encFailed := encodeSchemaWithFallback(normalized)
		needsNote := encFailed || strict || schemaHasLossyKeys(normalized, false) || schemaHasEmptyEnum(normalized)
		if needsNote && !strings.Contains(description, toolArgumentsSchemaNote) {
			note := toolArgumentsSchemaNote + compactSchemaJSON(normalized)
			if description != "" {
				description += "\n" + note
			} else {
				description = note
			}
		}
		out = append(out, paramsWire)
	} else if paramsList, ok := rawParams.([]any); ok {
		out = append(out, paramsList)
	}
	if description != "" {
		out[1] = description
	}
	return wire.Compact(out, -1), nil
}

// EncodeResponseSchema encodes a response schema with an optional description note
// without mutating the caller's map.
func EncodeResponseSchema(schema map[string]any, note string) []any {
	if schema == nil {
		return EncodeSchemaToWire(nil)
	}
	encoded, encFailed := encodeSchemaWithFallback(schema)
	effectiveNote := note
	if effectiveNote != "" {
		if desc, _ := firstString(schema["description"]); strings.TrimSpace(desc) != "" {
			effectiveNote = ""
		}
	}
	needsNote := encFailed || schemaHasLossyKeys(schema, true) || schemaHasEmptyEnum(schema)
	if needsNote || effectiveNote != "" {
		var existing string
		if len(encoded) > wire.SchemaDescription {
			existing, _ = encoded[wire.SchemaDescription].(string)
		}
		desc := existing
		if needsNote && !strings.Contains(desc, responseSchemaNote) {
			suffix := responseSchemaNote + compactSchemaJSON(schema)
			if desc != "" {
				desc = strings.TrimSpace(desc + "\n" + suffix)
			} else {
				desc = suffix
			}
		}
		if effectiveNote != "" {
			if strings.TrimSpace(desc) != "" {
				desc = effectiveNote + "\n" + desc
			} else {
				desc = effectiveNote
			}
		}
		if desc != existing {
			cp := append([]any{}, encoded...)
			wire.SetAt(&cp, wire.SchemaDescription, desc)
			encoded = wire.Compact(cp, wire.SchemaPropertyOrdering)
		}
	}
	return encoded
}
