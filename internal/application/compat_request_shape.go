// Validation of public, typed request envelopes happens before protocol
// conversion. Unknown extensions and objects inside tools/content remain opaque.
package application

import (
	"encoding/json"
	"fmt"
	"math"
	"regexp"
	"strconv"
	"strings"
)

type GenerationShape uint8

const (
	ChatCompletionShape GenerationShape = iota
	ResponseShape
	ClaudeMessageShape
)

type fieldKind uint8

const (
	stringField fieldKind = iota
	requiredString
	integerField
	floatField
	boolField
	streamField
	storeField
	objectField
	objectsField
	stringsField
	textOrStrings
	textOrObjects
	requiredTextOrObjects
	textOrObject
	chatMessages
	claudeMessages
)

type shapeField struct {
	name string
	kind fieldKind
}

// Ordered like the baseline schemas so simultaneous failures are deterministic.
var chatFields = []shapeField{
	{"model", requiredString}, {"messages", chatMessages}, {"temperature", floatField}, {"top_p", floatField},
	{"max_tokens", integerField}, {"max_completion_tokens", integerField}, {"stop", textOrStrings},
	{"frequency_penalty", floatField}, {"presence_penalty", floatField}, {"seed", integerField},
	{"logprobs", boolField}, {"top_logprobs", integerField}, {"response_format", objectField},
	{"stream", streamField}, {"stream_options", objectField}, {"tools", objectsField}, {"tool_choice", textOrObject},
	{"parallel_tool_calls", boolField}, {"n", integerField}, {"user", stringField}, {"reasoning_effort", stringField},
	{"reasoning", objectField}, {"thinking", objectField}, {"enable_thinking", boolField}, {"chat_template_kwargs", objectField},
}
var responseFields = []shapeField{
	{"model", requiredString}, {"input", textOrObjects}, {"instructions", stringField}, {"max_output_tokens", integerField},
	{"temperature", floatField}, {"top_p", floatField}, {"stream", streamField}, {"tools", objectsField},
	{"tool_choice", textOrObject}, {"parallel_tool_calls", boolField}, {"reasoning", objectField}, {"text", objectField},
	{"metadata", objectField}, {"store", storeField}, {"previous_response_id", stringField},
	{"truncation", stringField}, {"user", stringField}, {"include", stringsField},
}
var claudeFields = []shapeField{
	{"model", requiredString}, {"messages", claudeMessages}, {"max_tokens", integerField}, {"system", textOrObjects},
	{"temperature", floatField}, {"top_p", floatField}, {"top_k", integerField}, {"stop_sequences", stringsField},
	{"stream", streamField}, {"tools", objectsField}, {"tool_choice", objectField}, {"thinking", objectField},
	{"output_config", objectField}, {"metadata", objectField},
}
var chatTurnFields = []shapeField{
	{"role", requiredString}, {"content", textOrObjects}, {"name", stringField}, {"tool_calls", objectsField},
	{"tool_call_id", stringField}, {"reasoning_content", stringField}, {"reasoning", textOrObject},
	{"extra_content", objectField}, {"thought_signature", stringField}, {"thoughtSignature", stringField},
	{"provider_specific_fields", objectField}, {"reasoning_details", objectsField},
}
var claudeTurnFields = []shapeField{{"role", requiredString}, {"content", requiredTextOrObjects}}

var shapeInteger = regexp.MustCompile(`^[+-]?[0-9](?:_?[0-9])*(?:\.0+)?$`)
var shapeFloat = regexp.MustCompile(`^[+-]?(?:[0-9]+(?:\.[0-9]*)?|\.[0-9]+)(?:[eE][+-]?[0-9]+)?$`)

type shapeCheck struct {
	count     int
	first     [3]string
	countOnly bool
}

// Carry a message field's location without formatting a separate path for
// every valid item. Only the first three errors need printable locations.
type shapePath struct {
	list  string
	index int
	field string
}

func (c *shapeCheck) add(path shapePath, suffix, detail string) {
	c.addAt(path, suffix, -1, detail)
}

// A negative index locates the field itself rather than a list element.
func (c *shapeCheck) addAt(path shapePath, suffix string, index int, detail string) {
	if c.count < len(c.first) {
		name := path.field
		if path.list != "" {
			name = path.list + "." + strconv.Itoa(path.index) + "." + name
		}
		var dot, item string
		if index >= 0 {
			dot, item = ".", strconv.Itoa(index)
		}
		c.first[c.count] = name + suffix + dot + item + ": " + detail
	}
	c.count++
}

func (c *shapeCheck) err() error {
	if c.count == 0 {
		return nil
	}
	unit := "validation error"
	if c.count != 1 {
		unit += "s"
	}
	return fmt.Errorf("%d %s: %s", c.count, unit, strings.Join(c.first[:min(c.count, len(c.first))], "; "))
}

// NormalizeGenerationShape validates the given HTTP request's own decoded map
// and replaces coercible scalar fields with their typed values. It never echoes
// supplied values (which may include private prompts or credentials).
func NormalizeGenerationShape(raw map[string]any, shape GenerationShape) error {
	var fields []shapeField
	switch shape {
	case ChatCompletionShape:
		fields = chatFields
	case ResponseShape:
		fields = responseFields
	case ClaudeMessageShape:
		fields = claudeFields
	default:
		return fmt.Errorf("unknown generation shape")
	}
	c := shapeCheck{}
	c.fields(raw, fields, "", 0)
	return c.err()
}

// NormalizeClaudeCountShape uses the same schema; the local estimator does not
// convert optional integer fields into machine-sized generation options.
func NormalizeClaudeCountShape(raw map[string]any) error {
	c := shapeCheck{countOnly: true}
	c.fields(raw, claudeFields, "", 0)
	return c.err()
}

func (c *shapeCheck) fields(row map[string]any, fields []shapeField, list string, index int) {
	for _, f := range fields {
		v, exists := row[f.name]
		path := shapePath{list: list, index: index, field: f.name}
		required := f.kind == requiredString || f.kind == chatMessages || f.kind == claudeMessages || f.kind == requiredTextOrObjects
		if !exists || v == nil && !required && f.kind != streamField {
			if !exists && required {
				c.add(path, "", "Field required")
			}
			continue
		}
		switch f.kind {
		case requiredString, stringField:
			if _, ok := v.(string); !ok {
				c.add(path, "", "Input should be a valid string")
			}
		case integerField:
			n, err := shapeInt(v, c.countOnly)
			if err != "" {
				c.add(path, "", err)
			} else {
				row[f.name] = n
			}
		case floatField:
			n, err := shapeNumber(v)
			if err != "" {
				c.add(path, "", err)
			} else {
				row[f.name] = n
			}
		case boolField, streamField, storeField:
			b, ok := CompatStreamFlag(v)
			if !ok {
				msg := "Input should be a valid boolean"
				switch v.(type) {
				case string, json.Number:
					msg += ", unable to interpret input"
				}
				c.add(path, "", msg)
			} else if f.kind != storeField {
				row[f.name] = b
			}
			// Responses refuses only literal JSON true (not 1 or "yes").
		case objectField:
			if _, ok := v.(map[string]any); !ok {
				c.add(path, "", "Input should be a valid dictionary")
			}
		case textOrObject, textOrStrings, textOrObjects, requiredTextOrObjects:
			if _, ok := v.(string); ok {
				continue
			}
			if f.kind == textOrObject {
				if _, ok := v.(map[string]any); !ok {
					c.add(path, ".str", "Input should be a valid string")
					c.add(path, ".dict[str,any]", "Input should be a valid dictionary")
				}
				continue
			}
			fallthrough
		case stringsField, objectsField, chatMessages, claudeMessages:
			c.list(v, path, f.kind)
		}
	}
}

func (c *shapeCheck) list(v any, path shapePath, kind fieldKind) {
	var suffix string
	switch kind {
	case textOrStrings:
		suffix = ".list[str]"
	case textOrObjects, requiredTextOrObjects:
		suffix = ".list[dict[str,any]]"
	}
	// A union reports its string error only if the list branch also fails.
	start := c.count
	add := func(i int, detail string) {
		if suffix != "" && c.count == start {
			c.add(path, ".str", "Input should be a valid string")
		}
		c.addAt(path, suffix, i, detail)
	}
	items, ok := v.([]any)
	if !ok {
		add(-1, "Input should be a valid list")
		return
	}
	switch kind {
	case stringsField, textOrStrings:
		for i, item := range items {
			if _, ok := item.(string); !ok {
				add(i, "Input should be a valid string")
			}
		}
	case chatMessages, claudeMessages:
		turn := chatTurnFields
		if kind == claudeMessages {
			turn = claudeTurnFields
		}
		for i, item := range items {
			msg, ok := item.(map[string]any)
			if !ok {
				add(i, "Input should be a valid dictionary or object to extract fields from")
				continue
			}
			c.fields(msg, turn, path.field, i)
		}
	default:
		for i, item := range items {
			if _, ok := item.(map[string]any); !ok {
				add(i, "Input should be a valid dictionary")
			}
		}
	}
}

// CompatBoolString accepts the same exact words in query and body fields.
// Only callers whose field permits surrounding spaces should trim them.
func CompatBoolString(s string) (bool, bool) {
	// EqualFold alone also accepts non-ASCII equivalents such as "yeſ".
	is := func(word string) bool { return len(s) == len(word) && strings.EqualFold(s, word) }
	switch {
	case s == "1", is("true"), is("t"), is("yes"), is("y"), is("on"):
		return true, true
	case s == "0", is("false"), is("f"), is("no"), is("n"), is("off"):
		return false, true
	}
	return false, false
}

// CompatStreamFlag also accepts literal booleans and numeric zero or one.
func CompatStreamFlag(v any) (bool, bool) {
	switch x := v.(type) {
	case bool:
		return x, true
	case string:
		return CompatBoolString(x)
	case json.Number:
		n, err := x.Float64()
		return n == 1, err == nil && (n == 0 || n == 1)
	case int:
		return x == 1, x == 0 || x == 1
	case int64:
		return x == 1, x == 0 || x == 1
	case float64:
		return x == 1, x == 0 || x == 1
	}
	return false, false
}

func shapeNumber(v any) (float64, string) {
	const number = "Input should be a valid number"
	var n float64
	switch x := v.(type) {
	case bool:
		if x {
			return 1, ""
		}
		return 0, ""
	case int:
		return float64(x), ""
	case int64:
		return float64(x), ""
	case float64:
		n = x
	case json.Number:
		n, _ = x.Float64() // range overflows become +/-Inf
	case string:
		s := strings.TrimSpace(x)
		switch strings.ToLower(strings.TrimLeft(s, "+-")) {
		case "nan", "inf", "infinity":
			return 0, "Input should be a finite number"
		}
		// Pydantic allows isolated separators in numeric strings, but never
		// leading/trailing/doubled underscores. Unlike ParseFloat with base
		// detection, hex floats are not public JSON decimal notation.
		if strings.Contains(s, "_") {
			if strings.HasPrefix(s, "_") || strings.HasSuffix(s, "_") || strings.Contains(s, "__") {
				return 0, number + ", unable to parse string as a number"
			}
			s = strings.ReplaceAll(s, "_", "")
		}
		if !shapeFloat.MatchString(s) {
			return 0, number + ", unable to parse string as a number"
		}
		n, _ = strconv.ParseFloat(s, 64)
	default:
		return 0, number
	}
	if math.IsNaN(n) || math.IsInf(n, 0) {
		return 0, "Input should be a finite number"
	}
	return n, ""
}

// CompatIntegerDigits normalizes signed decimal text or returns "" for
// invalid syntax. Callers apply their own range and overflow rules.
func CompatIntegerDigits(raw string) string {
	s := strings.TrimSpace(raw)
	if !shapeInteger.MatchString(s) {
		return ""
	}
	digits, _, _ := strings.Cut(s, ".")
	return strings.ReplaceAll(digits, "_", "")
}

func shapeInt(v any, countOnly bool) (any, string) {
	const integer = "Input should be a valid integer"
	var digits string
	var fromFloat float64
	switch x := v.(type) {
	case bool:
		if x {
			return 1, ""
		}
		return 0, ""
	case int:
		return x, ""
	case int64:
		digits = strconv.FormatInt(x, 10)
	case string:
		digits = CompatIntegerDigits(x)
		if digits == "" {
			return nil, integer + ", unable to parse string as an integer"
		}
	case json.Number:
		if !strings.ContainsAny(x.String(), ".eE") {
			digits = x.String()
		} else {
			fromFloat, _ = x.Float64()
		}
	case float64:
		fromFloat = x
	default:
		return nil, integer
	}
	if digits != "" {
		n, err := strconv.Atoi(digits)
		if err == nil {
			return n, ""
		}
		if countOnly {
			return v, ""
		}
		return nil, "Integer exceeds the supported range"
	}
	if math.IsNaN(fromFloat) || math.IsInf(fromFloat, 0) {
		return nil, "Input should be a finite number"
	}
	if math.Trunc(fromFloat) != fromFloat {
		return nil, integer + ", got a number with a fractional part"
	}
	upper := math.Ldexp(1, strconv.IntSize-1)
	if fromFloat >= upper || fromFloat < -upper {
		if countOnly {
			return v, ""
		}
		return nil, "Integer exceeds the supported range"
	}
	return int(fromFloat), ""
}
