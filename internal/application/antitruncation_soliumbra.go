package application

import (
	"encoding/json"
	"regexp"
	"strconv"
	"strings"
)

// SoliumbraToolName is the Meowssiah / SoliUmbra multi-field reply tool name.
const SoliumbraToolName = "soliumbra_reply"

const maxSoliumbraArgBytes = 8 * 1024 * 1024

var (
	soliumbraPriority = []string{
		"think_nya", "game_content", "game", "story_body", "extra", "options", "summary", "comment",
	}
	soliumbraTags = map[string]string{
		"think_nya":    "think_nya",
		"game_content": "game",
		"game":         "game",
		"options":      "options",
		"summary":      "summary",
		"comment":      "comment",
	}
	soliumbraOpenTagCache  = map[string]*regexp.Regexp{}
	soliumbraCloseTagCache = map[string]*regexp.Regexp{}
	soliumbraCustomTagOpen = regexp.MustCompile(`^<[a-zA-Z0-9_-]+>`)
	soliumbraCustomTagFull = regexp.MustCompile(`^<([a-zA-Z0-9_-]+)>[\s\S]*</([a-zA-Z0-9_-]+)>$`)
	soliumbraDetailsOpen   = regexp.MustCompile(`(?i)^<details[\s>]`)
	soliumbraFencePattern  = regexp.MustCompile("`{3,}")
)

func init() {
	for _, tag := range []string{"game", "options", "summary", "comment"} {
		soliumbraOpenTagCache[tag] = regexp.MustCompile(`(?i)<` + tag + `[\s>]`)
		soliumbraCloseTagCache[tag] = regexp.MustCompile(`(?i)</` + tag + `[\s>]`)
	}
}

// SoliumbraSchema captures a validated soliumbra_reply object schema of string fields.
type SoliumbraSchema struct {
	Raw        map[string]any
	Properties map[string]map[string]any
	PropKeys   []string
	Required   []string
}

func isSoliumbraPriority(key string) bool {
	for _, k := range soliumbraPriority {
		if k == key {
			return true
		}
	}
	return false
}

func soliumbraFieldOrder(propKeys []string) []string {
	has := make(map[string]bool, len(propKeys))
	for _, k := range propKeys {
		has[k] = true
	}
	order := make([]string, 0, len(propKeys))
	for _, k := range soliumbraPriority {
		if has[k] {
			order = append(order, k)
		}
	}
	for _, k := range propKeys {
		if !isSoliumbraPriority(k) && k != "nya_oath" {
			order = append(order, k)
		}
	}
	return order
}

type soliumbraField struct {
	raw    string
	closed bool
	style  string // "", "raw", "wrap"
}

func renderSoliumbraField(key string, f *soliumbraField) string {
	value := strings.TrimSpace(f.raw)
	if value == "" {
		return ""
	}
	tag, hasTag := soliumbraTags[key]
	if !hasTag {
		return value
	}
	if key == "think_nya" {
		if !f.closed {
			value = strings.TrimRight(value, "`")
		}
		value = soliumbraFencePattern.ReplaceAllString(value, "")
		value = strings.ReplaceAll(value, "<", "&lt;")
		value = strings.ReplaceAll(value, ">", "&gt;")
		if value == "" {
			return ""
		}
		out := "<think_nya>\n" + value
		if f.closed {
			out += "\n</think_nya><!--</think>-->"
		}
		return out
	}
	if f.style == "" {
		if !f.closed && strings.HasPrefix(value, "<") && !strings.Contains(value, ">") {
			return ""
		}
		openRe := soliumbraOpenTagCache[tag]
		closeRe := soliumbraCloseTagCache[tag]
		loc := openRe.FindStringIndex(value)
		prewrapped := loc != nil && (closeRe.MatchString(value) || (!f.closed && loc[0] == 0))
		custom := false
		if tag == "game" {
			if f.closed {
				if m := soliumbraCustomTagFull.FindStringSubmatch(value); len(m) == 3 && m[1] == m[2] {
					custom = true
				}
			} else {
				custom = soliumbraCustomTagOpen.MatchString(value)
			}
		}
		details := tag == "comment" && soliumbraDetailsOpen.MatchString(value)
		if prewrapped || custom || details {
			f.style = "raw"
		} else {
			f.style = "wrap"
		}
	}
	if f.style == "raw" {
		return value
	}
	out := "<" + tag + ">\n" + value
	if f.closed {
		out += "\n</" + tag + ">"
	}
	return out
}

// SoliumbraReply orders and incrementally renders structured Meowssiah reply fields.
type SoliumbraReply struct {
	schema       *SoliumbraSchema
	stop         *TagStopper
	fields       map[string]*soliumbraField
	order        []string
	dynamicOrder bool
	size         int
	position     int
	offset       int
	hasText      bool
	pending      strings.Builder
	invalid      bool
}

func newSoliumbraReply(schema *SoliumbraSchema, stop *TagStopper, dynamicOrder bool) *SoliumbraReply {
	order := soliumbraFieldOrder(schema.PropKeys)
	if dynamicOrder {
		filtered := make([]string, 0, len(order))
		for _, k := range order {
			if isSoliumbraPriority(k) {
				filtered = append(filtered, k)
			}
		}
		order = filtered
	}
	return &SoliumbraReply{
		schema:       schema,
		stop:         stop,
		fields:       map[string]*soliumbraField{},
		order:        order,
		dynamicOrder: dynamicOrder,
	}
}

func (r *SoliumbraReply) appendFragment(key, fragment string, closed, allowEarlyStory bool) bool {
	if r.stop.Marker() != "" {
		return true
	}
	if _, ok := r.schema.Properties[key]; !ok {
		r.invalid = true
		return false
	}
	r.size += len(fragment)
	if r.size > maxSoliumbraArgBytes {
		r.invalid = true
		return false
	}
	f := r.fields[key]
	if f != nil && f.closed {
		r.invalid = true
		return false
	}
	if f == nil {
		f = &soliumbraField{}
		r.fields[key] = f
		if r.dynamicOrder && key != "nya_oath" && !isSoliumbraPriority(key) {
			r.order = append(r.order, key)
		}
	}
	f.raw += fragment
	f.closed = closed
	// If the story field starts streaming before planning arrives (and meow_compat
	// is not enforcing preset order), emit story immediately and let planning trail.
	if allowEarlyStory && r.position == 0 && len(r.order) >= 2 &&
		r.order[0] == "think_nya" && r.order[1] == key &&
		(key == "game_content" || key == "game" || key == "story_body") &&
		(r.fields["think_nya"] == nil || strings.TrimSpace(r.fields["think_nya"].raw) == "") &&
		strings.TrimSpace(f.raw) != "" {
		r.order[0], r.order[1] = key, "think_nya"
	}
	r.flush(false)
	return true
}

func (r *SoliumbraReply) flush(final bool) {
	for r.position < len(r.order) && r.stop.Marker() == "" {
		key := r.order[r.position]
		f := r.fields[key]
		if f == nil && !final {
			break
		}
		if f != nil {
			rendered := renderSoliumbraField(key, f)
			if len(rendered) > r.offset {
				delta := rendered[r.offset:]
				if r.offset == 0 && r.hasText {
					delta = "\n" + delta
				}
				if r.stop != nil {
					delta = r.stop.Clip(delta, "tool")
				}
				r.pending.WriteString(delta)
				r.hasText = true
				r.offset = len(rendered)
			}
			if !f.closed {
				break
			}
		}
		r.position++
		r.offset = 0
	}
}

func (r *SoliumbraReply) take() string {
	out := r.pending.String()
	r.pending.Reset()
	return out
}

func (r *SoliumbraReply) requiredComplete() bool {
	if r.invalid {
		return false
	}
	if r.stop.Marker() != "" {
		return true
	}
	for _, key := range r.schema.Required {
		f := r.fields[key]
		if f == nil || !f.closed || strings.TrimSpace(f.raw) == "" {
			return false
		}
	}
	return true
}

func (r *SoliumbraReply) finish(cutShort bool) (string, bool) {
	r.flush(true)
	ok := true
	if !cutShort && !r.requiredComplete() {
		ok = false
	}
	return r.take(), ok
}

// SoliumbraDecoder incrementally decodes a JSON object of string arguments
// (for soliumbra_reply) and emits formatted display deltas.
type SoliumbraDecoder struct {
	reply       *SoliumbraReply
	aliases     map[string]string
	mode        string // "object","firstKey","nextKey","key","colon","startValue","value","separator","done"
	key         string
	escape      bool
	inHex       bool
	hex         string
	high        rune
	size        int
	seen        map[string]bool
	invalid     bool
	dictApplied bool
}

func newSoliumbraDecoder(schema *SoliumbraSchema, stop *TagStopper, aliases map[string]string) *SoliumbraDecoder {
	return &SoliumbraDecoder{
		reply:   newSoliumbraReply(schema, stop, len(aliases) > 0),
		aliases: aliases,
		mode:    "object",
		seen:    map[string]bool{},
	}
}

func (d *SoliumbraDecoder) originalKey(k string) string {
	if d.aliases != nil {
		if orig, ok := d.aliases[k]; ok {
			return orig
		}
		return ""
	}
	return k
}

func (d *SoliumbraDecoder) writeRune(r rune, buf *strings.Builder) {
	code := int(r)
	if d.high != 0 {
		highCode := int(d.high)
		d.high = 0
		if code >= 0xDC00 && code <= 0xDFFF {
			buf.WriteRune(rune(0x10000 + ((highCode - 0xD800) << 10) + (code - 0xDC00)))
			return
		}
		buf.WriteRune(rune(highCode))
	}
	if code >= 0xD800 && code <= 0xDBFF {
		d.high = r
		return
	}
	buf.WriteRune(r)
}

func (d *SoliumbraDecoder) flushStringBuf(buf *strings.Builder, allowEarlyStory bool) bool {
	if buf.Len() == 0 {
		return true
	}
	s := buf.String()
	buf.Reset()
	if d.mode == "key" {
		d.key += s
		return true
	}
	if !d.reply.appendFragment(d.key, s, false, allowEarlyStory) {
		d.invalid = true
		return false
	}
	return true
}

// FeedMap consumes a decoded object argument (unary or complete wire call).
func (d *SoliumbraDecoder) FeedMap(args map[string]any) (string, bool) {
	if d.invalid {
		return "", false
	}
	if d.dictApplied {
		return "", d.Valid()
	}
	d.dictApplied = true
	// Emit known priority keys in deterministic order, then any remaining keys.
	ordered := make([]string, 0, len(args))
	seen := map[string]bool{}
	for _, k := range d.reply.order {
		if _, ok := args[k]; ok {
			ordered = append(ordered, k)
			seen[k] = true
		} else if d.aliases != nil {
			for wk, okKey := range d.aliases {
				if okKey == k {
					if _, exists := args[wk]; exists {
						ordered = append(ordered, wk)
						seen[wk] = true
						break
					}
				}
			}
		}
	}
	for _, k := range d.reply.schema.PropKeys {
		if !seen[k] {
			if _, ok := args[k]; ok {
				ordered = append(ordered, k)
				seen[k] = true
			}
		}
	}
	for k := range args {
		if !seen[k] {
			ordered = append(ordered, k)
		}
	}
	for _, rawKey := range ordered {
		val, ok := args[rawKey].(string)
		if !ok {
			d.invalid = true
			return "", false
		}
		key := d.originalKey(rawKey)
		if key == "" {
			d.invalid = true
			return "", false
		}
		if !d.reply.appendFragment(key, val, true, false) {
			d.invalid = true
			return "", false
		}
	}
	d.mode = "done"
	d.reply.flush(true)
	return d.reply.take(), !d.invalid
}

// Feed consumes a JSON string fragment and returns newly rendered display text.
func (d *SoliumbraDecoder) Feed(chunk string, allowEarlyStory bool) string {
	if d.invalid || chunk == "" || d.reply.stop.Marker() != "" {
		return ""
	}
	d.size += len(chunk)
	if d.size > maxSoliumbraArgBytes {
		d.invalid = true
		return ""
	}
	var buf strings.Builder
	for _, r := range chunk {
		if d.invalid || d.reply.stop.Marker() != "" {
			break
		}
		if d.mode == "key" || d.mode == "value" {
			if d.inHex {
				if !isHexRune(r) {
					d.invalid = true
					break
				}
				d.hex += string(r)
				if len(d.hex) == 4 {
					v, _ := strconv.ParseUint(d.hex, 16, 32)
					d.writeRune(rune(v), &buf)
					d.hex = ""
					d.inHex = false
				}
				continue
			}
			if d.escape {
				d.escape = false
				if r == 'u' {
					d.inHex = true
					d.hex = ""
					continue
				}
				if v, ok := runeEscape(r); ok {
					d.writeRune(v, &buf)
					continue
				}
				d.invalid = true
				break
			}
			if r == '\\' {
				d.escape = true
				continue
			}
			if r == '"' {
				if d.high != 0 {
					buf.WriteRune(d.high)
					d.high = 0
				}
				if !d.flushStringBuf(&buf, allowEarlyStory) {
					break
				}
				if d.mode == "key" {
					mapped := d.originalKey(d.key)
					if mapped == "" || d.seen[mapped] {
						d.invalid = true
						break
					}
					d.seen[mapped] = true
					d.key = mapped
					d.mode = "colon"
				} else {
					if !d.reply.appendFragment(d.key, "", true, allowEarlyStory) {
						d.invalid = true
						break
					}
					d.mode = "separator"
				}
				continue
			}
			if r < 32 {
				d.invalid = true
				break
			}
			d.writeRune(r, &buf)
			continue
		}
		if r == ' ' || r == '\t' || r == '\r' || r == '\n' {
			continue
		}
		switch d.mode {
		case "object":
			if r == '{' {
				d.mode = "firstKey"
			} else {
				d.invalid = true
			}
		case "firstKey":
			if r == '}' {
				d.mode = "done"
			} else if r == '"' {
				d.key = ""
				d.mode = "key"
			} else {
				d.invalid = true
			}
		case "nextKey":
			if r == '"' {
				d.key = ""
				d.mode = "key"
			} else {
				d.invalid = true
			}
		case "colon":
			if r == ':' {
				d.mode = "startValue"
			} else {
				d.invalid = true
			}
		case "startValue":
			if r == '"' {
				d.mode = "value"
			} else {
				d.invalid = true
			}
		case "separator":
			if r == ',' {
				d.mode = "nextKey"
			} else if r == '}' {
				d.mode = "done"
			} else {
				d.invalid = true
			}
		default:
			d.invalid = true
		}
	}
	if !d.invalid && (d.mode == "key" || d.mode == "value") {
		d.flushStringBuf(&buf, allowEarlyStory)
	}
	return d.reply.take()
}

// Finish flushes remaining ordered fields and reports whether required fields completed.
func (d *SoliumbraDecoder) Finish(cutShort bool) (string, bool) {
	if d.invalid {
		return "", false
	}
	text, ok := d.reply.finish(cutShort)
	if d.mode != "done" && !cutShort && d.reply.stop.Marker() == "" {
		ok = false
	}
	return text, ok
}

// Valid reports a complete, closed object whose required fields all hold non-empty text.
func (d *SoliumbraDecoder) Valid() bool {
	return !d.invalid && d.mode == "done" && d.reply.requiredComplete()
}

// decodeJSONObjectString parses a JSON object string into a map safely.
func decodeJSONObjectString(raw string) (map[string]any, bool) {
	var out map[string]any
	if err := json.Unmarshal([]byte(raw), &out); err != nil || out == nil {
		return nil, false
	}
	return out, true
}
