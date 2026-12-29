// Package application implements request normalization and the Gemini lifecycle.
package application

import (
	"encoding/json"
	"maps"
	"net/url"
	"slices"
	"sort"
	"strconv"
	"strings"

	"aistudioapi/internal/domain"
	"aistudioapi/internal/wire"
)

var schemaTypeCodes = map[string]int{
	"string": 1, "number": 2, "float": 2, "integer": 3, "int": 3,
	"boolean": 4, "bool": 4, "array": 5, "object": 6,
}

var supportedWireFormats = map[string]bool{
	"enum": true, "date-time": true,
	"float": true, "double": true, "int32": true, "int64": true,
}

// EncodeSchemaToWire encodes a JSON Schema into the AI Studio wire form.
func EncodeSchemaToWire(schema map[string]any) []any {
	return encodeSchema(schema, schema, map[string]bool{}, 0)
}

func lookupJSONPointer(root map[string]any, ref string, active map[string]bool) (map[string]any, bool) {
	fragment, local := strings.CutPrefix(ref, "#")
	if !local || active[ref] {
		return nil, false
	}
	// JSON Pointer references in schemas are URI fragments. Decode percent
	// escapes before splitting the pointer; plus signs remain literal.
	decoded, err := url.PathUnescape(fragment)
	path, pointer := strings.CutPrefix(decoded, "/")
	if err != nil || !pointer {
		return nil, false
	}
	var cur any = root
	for token := range strings.SplitSeq(path, "/") {
		// Split before unescaping, and decode ~1 first so ~01 stays a literal ~1.
		token = strings.ReplaceAll(strings.ReplaceAll(token, "~1", "/"), "~0", "~")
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
		if !ok {
			break
		}
		target, found := lookupJSONPointer(root, ref, visiting)
		if !found {
			break
		}
		visiting[ref] = true
		refs = append(refs, ref)
		merged := make(map[string]any, len(target)+len(cur))
		maps.Copy(merged, target)
		for k, v := range cur {
			switch k {
			case "$ref", "ref", "$defs", "definitions", "defs":
				continue
			case "description":
				if s, _ := v.(string); strings.TrimSpace(s) == "" {
					continue
				}
			}
			merged[k] = v
		}
		cur = merged
	}
	return cur, refs
}

func isNullBranch(item any) bool {
	typ := asMap(item)["type"]
	if list, ok := typ.([]any); ok && len(list) == 1 {
		typ = list[0]
	}
	name, _ := typ.(string)
	return strings.EqualFold(name, "null")
}

// Keep schema objects in order. Only a nullable combiner lifts null to the parent.
func schemaBranches(list []any, omitNull bool) []any {
	keep := func(item any) bool {
		_, ok := item.(map[string]any)
		return ok && (!omitNull || !isNullBranch(item))
	}
	count, last := 0, 0
	for i, item := range list {
		if keep(item) {
			count++
			last = i
		}
	}
	switch count {
	case 0:
		return nil
	case len(list):
		return list
	case 1:
		return list[last : last+1]
	}
	branches := make([]any, 0, count)
	for _, item := range list {
		if keep(item) {
			branches = append(branches, item)
		}
	}
	return branches
}

func collapseNullableCombiner(schema map[string]any) map[string]any {
	for _, key := range []string{"anyOf", "any_of", "oneOf", "one_of"} {
		list, _ := schema[key].([]any)
		if len(list) < 2 || !slices.ContainsFunc(list, isNullBranch) {
			continue
		}
		nonNull := schemaBranches(list, true)
		switch len(nonNull) {
		case 0:
			continue
		case 1:
			branch := asMap(nonNull[0])
			merged := make(map[string]any, len(branch)+len(schema))
			maps.Copy(merged, branch)
			for k, v := range schema {
				if k == key {
					continue
				}
				if _, exists := merged[k]; !exists || k == "description" || k == "default" {
					merged[k] = v
				}
			}
			merged["nullable"] = true
			return merged
		}
		cp := make(map[string]any, len(schema)+1)
		maps.Copy(cp, schema)
		cp[key] = nonNull
		cp["nullable"] = true
		return cp
	}
	return nil
}

func hasSchemaCombiner(schema map[string]any) bool {
	for _, key := range []string{"anyOf", "any_of", "oneOf", "one_of", "allOf", "all_of"} {
		if len(pickList(schema, key)) > 0 {
			return true
		}
	}
	return false
}

// Zero leaves the type slot unset for a combiner. Null only sets nullable;
// the first nonempty, non-null type wins, even if it is unrecognized.
func inferTypeCode(schema map[string]any) (int, bool) {
	var chosen string
	nullable := false
	consider := func(s string) {
		name := strings.ToLower(strings.TrimSpace(s))
		if name == "null" {
			nullable = true
		} else if chosen == "" {
			chosen = name
		}
	}
	switch t := schema["type"].(type) {
	case string:
		consider(t)
	case []any:
		for _, item := range t {
			if s, ok := item.(string); ok {
				consider(s)
			}
		}
	case []string:
		for _, s := range t {
			consider(s)
		}
	}
	if code := schemaTypeCodes[chosen]; code != 0 {
		return code, nullable
	}
	if _, ok := schema["properties"]; ok {
		return 6, nullable
	}
	if _, ok := schema["items"]; ok {
		return 5, nullable
	}
	if _, ok := schema["prefixItems"]; ok {
		return 5, nullable
	}
	switch cv := schema["const"].(type) {
	case string:
		return 1, nullable
	case bool:
		return 4, nullable
	case int, int64:
		return 3, nullable
	case float64:
		return 2, nullable
	case json.Number:
		if strings.ContainsAny(cv.String(), ".eE") {
			return 2, nullable
		}
		return 3, nullable
	case []any:
		return 5, nullable
	case map[string]any:
		return 6, nullable
	}
	if enum, ok := schema["enum"].([]any); ok && len(enum) > 0 {
		allStr, allBool, allInt, allNum := true, true, true, true
		nonNullCount := 0
		for _, v := range enum {
			if v == nil {
				continue // encodeSchema handles null for every enum, even with an explicit type.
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
				return 1, nullable
			case allBool:
				return 4, nullable
			case allInt:
				return 3, nullable
			case allNum:
				return 2, nullable
			}
		}
	}
	if hasSchemaCombiner(schema) {
		return 0, nullable
	}
	return 6, nullable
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
	if collapsed := collapseNullableCombiner(schema); collapsed != nil {
		resolved2, refs2 := resolveSchemaRef(collapsed, root, visiting)
		for _, ref := range refs2 {
			defer delete(visiting, ref)
		}
		schema = resolved2
	}

	// The final field is propertyOrdering. Copy only the occupied prefix
	// so small nested schemas don't retain a full row.
	var out [wire.SchemaPropertyOrdering + 1]any
	encodeSchemaFields(schema, &out)
	if items, ok := schema["items"].(map[string]any); ok {
		out[wire.SchemaItems] = encodeSchema(items, root, visiting, depth+1)
	} else if items, ok := schema["items"].(bool); ok && items {
		out[wire.SchemaItems] = []any{6}
	} else if prefix := schemaBranches(asList(schema["prefixItems"]), false); len(prefix) == 1 {
		out[wire.SchemaItems] = encodeSchema(asMap(prefix[0]), root, visiting, depth+1)
	} else if len(prefix) > 1 {
		out[wire.SchemaItems] = encodeSchema(map[string]any{"anyOf": prefix}, root, visiting, depth+1)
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
		out[wire.SchemaProperties] = encoded
		if explicitOrder := asList(pick(schema, "propertyOrdering", "property_ordering")); len(explicitOrder) > 0 {
			order := make([]any, 0, len(explicitOrder))
			for _, item := range explicitOrder {
				if s, ok := item.(string); ok && s != "" {
					order = append(order, s)
				}
			}
			if len(order) > 0 {
				out[wire.SchemaPropertyOrdering] = order
			}
		} else {
			order := make([]any, 0, len(keys))
			for _, k := range keys {
				order = append(order, k)
			}
			out[wire.SchemaPropertyOrdering] = order
		}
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
				out[pair.idx] = encoded
			}
		}
	}
	if not, ok := schema["not"].(map[string]any); ok {
		out[wire.SchemaNot] = encodeSchema(not, root, visiting, depth+1)
	}
	return slices.Clone(wire.TrimTrailingNil(out[:]))
}

// Keep non-recursive fields out of the stack frame retained by each nested schema.
func encodeSchemaFields(schema map[string]any, out *[wire.SchemaPropertyOrdering + 1]any) {
	typeCode, nullable := inferTypeCode(schema)
	if typeCode != 0 {
		out[wire.SchemaType] = typeCode
	}
	desc, _ := schema["description"].(string)
	if v, ok := firstString(schema["format"]); ok {
		if supportedWireFormats[strings.ToLower(strings.TrimSpace(v))] {
			out[wire.SchemaFormat] = v
		} else {
			if desc == "" {
				desc = "(format: " + v + ")"
			} else {
				desc += " (format: " + v + ")"
			}
		}
	}
	if def := schema["default"]; def != nil {
		if desc == "" {
			desc = "(default: " + wire.CompactJSON(def) + ")"
		} else {
			desc += " (default: " + wire.CompactJSON(def) + ")"
		}
	}
	if desc != "" {
		out[wire.SchemaDescription] = desc
	}
	if enum, ok := schema["enum"].([]any); ok && len(enum) > 0 {
		vals := make([]any, 0, len(enum))
		for _, v := range enum {
			if v == nil {
				nullable = true
				continue
			}
			if sv := schemaValueText(v); sv != "" {
				vals = append(vals, sv)
			}
		}
		if len(vals) > 0 {
			out[wire.SchemaEnum] = vals
		}
	} else if cv := schema["const"]; cv != nil {
		if sv := schemaValueText(cv); sv != "" {
			out[wire.SchemaEnum] = []any{sv}
		}
	}
	if nullable || asBool(schema["nullable"]) {
		out[wire.SchemaNullable] = true
	}
	if required := asList(schema["required"]); len(required) > 0 {
		vals := make([]any, 0, len(required))
		for _, v := range required {
			vals = append(vals, schemaValueText(v))
		}
		out[wire.SchemaRequired] = vals
	}
	setNumeric := func(idx int, keys ...string) {
		for _, k := range keys {
			if v, ok := schema[k]; ok {
				if n, ok := numberValue(v); ok {
					out[idx] = n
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
		out[wire.SchemaPattern] = v
	}
	if v, ok := schema["example"]; ok {
		out[wire.SchemaExample] = schemaValueText(v)
	}
}

func firstString(v any) (string, bool) {
	s, ok := v.(string)
	return s, ok && s != ""
}

func schemaValueText(v any) string {
	if s, ok := v.(string); ok {
		return s
	}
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

// Both encoders drop the same constraints and empty enum strings. A
// resolved $ref alone only warrants a note for a function declaration.
func schemaNeedsNote(schema map[string]any, response bool) bool {
	for key, val := range schema {
		switch key {
		case "prefixItems", "prefix_items", "propertyNames", "property_names",
			"exclusiveMinimum", "exclusive_minimum", "exclusiveMaximum", "exclusive_maximum",
			"uniqueItems", "unique_items", "multipleOf", "multiple_of",
			"patternProperties", "pattern_properties", "dependentSchemas", "dependent_schemas",
			"dependentRequired", "dependent_required", "contains",
			"minContains", "min_contains", "maxContains", "max_contains":
			return true
		case "$ref":
			if !response {
				return true
			}
		case "additionalProperties", "additional_properties":
			if b, ok := val.(bool); !ok || b {
				return true
			}
		}
		if schemaValueNeedsNote(key, val, response) {
			return true
		}
	}
	return false
}

// Only direct enum entries count as empty strings. Nested arrays and
// objects may still contain independent constraints or enums.
func schemaValueNeedsNote(key string, val any, response bool) bool {
	switch x := val.(type) {
	case map[string]any:
		return schemaNeedsNote(x, response)
	case []string:
		return key == "enum" && slices.Contains(x, "")
	case []any:
		for _, item := range x {
			if s, ok := item.(string); ok {
				if s == "" && key == "enum" {
					return true
				}
			} else if schemaValueNeedsNote("", item, response) {
				return true
			}
		}
	}
	return false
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
				target, found := lookupJSONPointer(schema, ref, active)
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
		res["description"] = prevDesc + "\nThe value must be: " + wire.CompactJSON(constant)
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
	if status.exceededBudget {
		shape := toolSchemaShape(schema)
		if shapeStatus := checkSchemaExpandable(shape); !shapeStatus.exceededBudget && !shapeStatus.cyclicOrUnresolved {
			return EncodeSchemaToWire(shape), true
		}
		return []any{6}, true
	}
	return EncodeSchemaToWire(schema), status.cyclicOrUnresolved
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
		needsNote := encFailed || strict || schemaNeedsNote(normalized, false)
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
	return wire.TrimTrailingNil(out), nil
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
	needsNote := encFailed || schemaNeedsNote(schema, true)
	if needsNote || effectiveNote != "" {
		existing, _ := wire.GetAt(encoded, wire.SchemaDescription).(string)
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
			// The encoder returns an owned, already trimmed row.
			wire.SetAt(&encoded, wire.SchemaDescription, desc)
		}
	}
	return encoded
}
