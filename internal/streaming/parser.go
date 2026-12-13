// Package streaming implements the incremental AI Studio JSON stream parser.
package streaming

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"unicode/utf8"

	"aistudioapi/internal/domain"
	"aistudioapi/internal/wire"
)

const maxNestingDepth = 128

var (
	ErrChunkTooLarge  = errors.New("upstream JSON chunk exceeds configured size limit")
	ErrNestingTooDeep = errors.New("upstream JSON nesting exceeds 128 levels")
)

// RecoveryResult holds structured salvage state from FinishRecovery at EOF.
type RecoveryResult struct {
	Chunk []any
	Parts []domain.ResponsePart
	Err   error
}

// Parser incrementally splits a streamed JSON array-of-arrays into chunk rows.
type Parser struct {
	buf        []byte
	pos        int
	chunkStart int
	emitFrom   int
	inString   bool
	escaped    bool
	stack      []byte
	started    bool
	maxChunk   int
}

// New creates a parser with a maximum chunk byte size.
func New(maxChunk int) *Parser {
	if maxChunk <= 0 {
		maxChunk = 64 << 20
	}
	return &Parser{chunkStart: -1, maxChunk: maxChunk}
}

// BufferedBytes is the undecoded data retained from previous reads.
func (p *Parser) BufferedBytes() int { return len(p.buf) }

// Feed consumes bytes and returns complete chunk rows.
func (p *Parser) Feed(data []byte) ([]any, error) {
	p.buf = append(p.buf, data...)
	if !p.started {
		p.buf = bytes.TrimLeft(p.buf, " \t\r\n")
		const prefix = ")]}'"
		if len(p.buf) < len(prefix) && bytes.HasPrefix([]byte(prefix), p.buf) {
			return nil, nil
		}
		p.started = true
		p.buf = bytes.TrimPrefix(p.buf, []byte(prefix))
	}
	var out []any
	for p.pos < len(p.buf) {
		if p.chunkStart >= 0 && p.pos-p.chunkStart+1 > p.maxChunk {
			return out, ErrChunkTooLarge
		}
		c := p.buf[p.pos]
		if p.inString {
			if p.escaped {
				p.escaped = false
			} else if c == '\\' {
				p.escaped = true
			} else if c == '"' {
				p.inString = false
			}
			p.pos++
			continue
		}
		switch c {
		case '"':
			p.inString = true
			p.pos++
		case '[', '{':
			closer := byte(']')
			if c == '{' {
				closer = '}'
			}
			p.stack = append(p.stack, closer)
			if len(p.stack) > maxNestingDepth {
				return out, ErrNestingTooDeep
			}
			if c == '[' && len(p.stack) == 3 {
				p.chunkStart = p.pos
			}
			p.pos++
		case ']', '}':
			if len(p.stack) == 0 || p.stack[len(p.stack)-1] != c {
				return out, fmt.Errorf("upstream JSON stream is unbalanced")
			}
			p.stack = p.stack[:len(p.stack)-1]
			if c == ']' && len(p.stack) == 2 && p.chunkStart >= 0 {
				raw := p.buf[p.chunkStart : p.pos+1]
				if len(raw) > p.maxChunk {
					return out, ErrChunkTooLarge
				}
				p.emitFrom = p.pos + 1
				p.chunkStart = -1
				if !utf8.Valid(raw) {
					return out, fmt.Errorf("invalid UTF-8 in upstream JSON chunk")
				}
				// Only escapes can contain surrogates. Start at the first
				// backslash of this row, before compact can reuse its bytes.
				if i := bytes.IndexByte(raw, '\\'); i >= 0 {
					if err := wire.ValidateJSONSurrogates(raw[i:], false); err != nil {
						p.pos++
						return out, err
					}
				}
				var chunk any
				dec := json.NewDecoder(bytes.NewReader(raw))
				dec.UseNumber()
				if err := dec.Decode(&chunk); err != nil {
					// Some providers send an actual LF/TAB inside a string. This is
					// a structurally closed row: escape controls, but never salvage
					// by dropping elements (that is only safe at physical EOF).
					const maxControlRepair = 1 << 20
					var syntaxErr *json.SyntaxError
					if len(raw) > maxControlRepair || !errors.As(err, &syntaxErr) ||
						syntaxErr.Offset <= 0 || raw[syntaxErr.Offset-1] >= 0x20 {
						return out, fmt.Errorf("invalid upstream JSON chunk: %w", err)
					}
					fixed := closeJSONFragment(string(raw))
					repaired := json.NewDecoder(strings.NewReader(fixed))
					repaired.UseNumber()
					if err2 := repaired.Decode(&chunk); err2 != nil {
						return out, fmt.Errorf("invalid upstream JSON chunk: %w", err)
					}
				}
				out = append(out, chunk)
			}
			p.pos++
		default:
			p.pos++
		}
	}
	p.compact()
	if p.chunkStart >= 0 && len(p.buf)-p.chunkStart > p.maxChunk {
		return out, ErrChunkTooLarge
	}
	if p.chunkStart < 0 && len(p.buf) > p.maxChunk {
		return out, ErrChunkTooLarge
	}
	return out, nil
}

func (p *Parser) compact() {
	if p.emitFrom == 0 {
		return
	}
	keep := p.buf[p.emitFrom:]
	if cap(p.buf) > 256<<10 && len(keep) < cap(p.buf)/4 {
		p.buf = bytes.Clone(keep)
	} else {
		copy(p.buf, keep)
		p.buf = p.buf[:len(keep)]
	}
	p.pos -= p.emitFrom
	if p.chunkStart >= 0 {
		p.chunkStart -= p.emitFrom
	}
	p.emitFrom = 0
}

// FinishRecovery salvages the final truncated chunk at physical EOF with
// structured diagnostics while resetting internal parser buffers.
func (p *Parser) FinishRecovery() RecoveryResult {
	var fragment string
	if p.chunkStart >= 0 && p.chunkStart < len(p.buf) {
		fragment = string(p.buf[p.chunkStart:])
	}
	p.buf = nil
	p.pos = 0
	p.chunkStart = -1
	p.emitFrom = 0
	p.inString = false
	p.escaped = false
	p.stack = nil
	p.started = false
	if strings.TrimSpace(fragment) == "" {
		return RecoveryResult{}
	}
	// Validate the physical cut before repair: a high surrogate can be
	// completed by a partial low-surrogate escape, not an arbitrary one.
	if err := wire.ValidateJSONSurrogates(fragment, true); err != nil {
		return RecoveryResult{Err: err}
	}
	fragment = trimIncompleteTextSuffix(fragment)
	if !utf8.ValidString(fragment) {
		return RecoveryResult{Err: fmt.Errorf("invalid UTF-8 in upstream JSON fragment")}
	}
	if err := wire.ValidateJSONSurrogates(fragment, false); err != nil {
		return RecoveryResult{Err: err}
	}
	chunk, err := repairTruncatedJSON(fragment)
	if err != nil {
		return RecoveryResult{}
	}
	row, _ := chunk.([]any)
	parts := wire.RecoveredResponseText(row)
	hasUsable := len(parts) > 0 || len(wire.ParseChunkUsage(row, nil)) > 0 || wire.ResponseChunkID(row) != ""
	if !hasUsable {
		row = nil
	}
	return RecoveryResult{Chunk: row, Parts: parts}
}

// Finish salvages visible text at physical EOF. Recovered data carries no
// finish reason, tool calls, signatures, media, usage, or response ID.
func (p *Parser) Finish() ([]domain.ResponsePart, error) {
	res := p.FinishRecovery()
	return res.Parts, res.Err
}

func trimIncompleteTextSuffix(fragment string) string {
	end := len(fragment)
	start := end - 1
	for start >= 0 && fragment[start]&0xc0 == 0x80 {
		start--
	}
	if start >= 0 && !utf8.FullRuneInString(fragment[start:]) {
		fragment = fragment[:start]
	}
	// Strip a dangling unescaped trailing backslash (e.g. truncated "\uD83D\")
	// before checking for trailing \uXXXX or unpaired high surrogate.
	if len(fragment) > 0 && fragment[len(fragment)-1] == '\\' && !isEscaped(fragment, len(fragment)-1) {
		fragment = fragment[:len(fragment)-1]
	}
	i := strings.LastIndex(fragment, "\\u")
	if i >= 0 && len(fragment)-i < 6 && !isEscaped(fragment, i) {
		digits := fragment[i+2:]
		if _, err := strconv.ParseUint(digits, 16, 16); digits == "" || err == nil {
			fragment = fragment[:i]
		}
	}
	// A complete high surrogate followed by a sliced or missing low one.
	i = len(fragment) - 6
	if i >= 0 && fragment[i:i+2] == "\\u" && !isEscaped(fragment, i) {
		if code, err := strconv.ParseUint(fragment[i+2:], 16, 16); err == nil && code >= 0xd800 && code <= 0xdbff {
			fragment = fragment[:i]
		}
	}
	return fragment
}

func isEscaped(text string, index int) bool {
	start := index
	for start > 0 && text[start-1] == '\\' {
		start--
	}
	return (index-start)%2 != 0
}

func repairTruncatedJSON(fragment string) (any, error) {
	if v, ok := decodeRepairedCandidate(fragment); ok {
		return v, nil
	}
	for _, targetDepth := range []int{5, 3, 1, 0} {
		cut := cutAtLastCommaAtDepth(fragment, targetDepth)
		if cut == "" || cut == fragment {
			continue
		}
		if v, ok := decodeRepairedCandidate(cut); ok {
			return v, nil
		}
	}
	return nil, fmt.Errorf("truncated JSON chunk could not be repaired")
}

// Decode candidates in recovery order, building a repaired copy only when
// the original fails. Large fragments commonly need only their closing delimiters.
func decodeRepairedCandidate(fragment string) (any, bool) {
	if !json.Valid([]byte(fragment)) {
		closed := closeJSONFragment(fragment)
		if closed == fragment || !json.Valid([]byte(closed)) {
			return nil, false
		}
		fragment = closed
	}
	var value any
	dec := json.NewDecoder(strings.NewReader(fragment))
	dec.UseNumber()
	err := dec.Decode(&value)
	return value, err == nil
}

func closeJSONFragment(fragment string) string {
	var b strings.Builder
	b.Grow(len(fragment) + 8)
	var stack []byte
	inString := false
	escaped := false
	for i := 0; i < len(fragment); i++ {
		c := fragment[i]
		if inString {
			if escaped {
				escaped = false
				b.WriteByte(c)
				continue
			}
			switch c {
			case '\\':
				escaped = true
				b.WriteByte(c)
			case '"':
				inString = false
				b.WriteByte(c)
			case '\n':
				b.WriteString("\\n")
			case '\r':
				b.WriteString("\\r")
			case '\t':
				b.WriteString("\\t")
			case '\b':
				b.WriteString("\\b")
			case '\f':
				b.WriteString("\\f")
			default:
				if c < 0x20 {
					b.WriteString(fmt.Sprintf("\\u%04x", c))
				} else {
					b.WriteByte(c)
				}
			}
			continue
		}
		switch c {
		case '"':
			inString = true
			b.WriteByte(c)
		case '[':
			stack = append(stack, ']')
			b.WriteByte(c)
		case '{':
			stack = append(stack, '}')
			b.WriteByte(c)
		case ']', '}':
			if len(stack) > 0 && stack[len(stack)-1] == c {
				stack = stack[:len(stack)-1]
			}
			b.WriteByte(c)
		default:
			b.WriteByte(c)
		}
	}
	s := b.String()
	suffix := make([]byte, 0, len(stack)+1)
	if inString {
		if escaped && strings.HasSuffix(s, "\\") {
			s = s[:len(s)-1]
		}
		suffix = append(suffix, '"')
	} else {
		s = strings.TrimRight(s, " \t\r\n,")
	}
	for i := len(stack) - 1; i >= 0; i-- {
		suffix = append(suffix, stack[i])
	}
	return s + string(suffix)
}

// cutAtLastCommaAtDepth truncates fragment before the last comma at targetDepth
// (or at any depth when targetDepth == 0).
func cutAtLastCommaAtDepth(fragment string, targetDepth int) string {
	depth := 0
	inString := false
	escaped := false
	last := -1
	for i := 0; i < len(fragment); i++ {
		c := fragment[i]
		if inString {
			if escaped {
				escaped = false
			} else if c == '\\' {
				escaped = true
			} else if c == '"' {
				inString = false
			}
			continue
		}
		switch c {
		case '"':
			inString = true
		case '[', '{':
			depth++
		case ']', '}':
			depth--
		case ',':
			if targetDepth == 0 || depth == targetDepth {
				last = i
			}
		}
	}
	if last > 0 {
		return fragment[:last]
	}
	return ""
}
