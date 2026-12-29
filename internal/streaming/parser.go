// Package streaming implements the incremental AI Studio JSON stream parser.
package streaming

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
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
	for ; p.pos < len(p.buf); p.pos++ {
		c := p.buf[p.pos]
		// Bound each continuous run of framing bytes independently of how
		// the network split it. A row's opening '[' belongs to the row.
		if p.chunkStart < 0 && p.pos-p.emitFrom >= p.maxChunk &&
			(p.inString || c != '[' || len(p.stack) != 2) {
			return out, ErrChunkTooLarge
		}
		// Count the closing byte of a row, including across multiple reads.
		if p.chunkStart >= 0 && p.pos-p.chunkStart >= p.maxChunk {
			return out, ErrChunkTooLarge
		}
		if p.inString {
			start := p.chunkStart
			if start < 0 {
				start = p.emitFrom
			}
			// Scan a whole string span with one size check rather than doing
			// framing and nesting bookkeeping for every ordinary text byte.
			end := p.pos + min(len(p.buf)-p.pos, p.maxChunk-(p.pos-start))
			n, escaped, closed := scanString(p.buf[p.pos:end], p.escaped)
			p.pos += n - 1
			p.escaped, p.inString = escaped, !closed
			continue
		}
		switch c {
		case '"':
			p.inString = true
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
		case ']', '}':
			if len(p.stack) == 0 || p.stack[len(p.stack)-1] != c {
				return out, fmt.Errorf("upstream JSON stream is unbalanced")
			}
			p.stack = p.stack[:len(p.stack)-1]
			if c == ']' && len(p.stack) == 2 && p.chunkStart >= 0 {
				raw := p.buf[p.chunkStart : p.pos+1]
				p.emitFrom = p.pos + 1
				p.chunkStart = -1
				if !utf8.Valid(raw) {
					return out, fmt.Errorf("invalid UTF-8 in upstream JSON chunk")
				}
				if err := wire.ValidateJSONSurrogates(raw, false); err != nil {
					p.pos++
					return out, err
				}
				var chunk any
				if err := decodeChunk(raw, &chunk); err != nil {
					// Some providers send an actual LF/TAB inside a string. This is
					// a structurally closed row: escape controls, but never salvage
					// by dropping elements (that is only safe at physical EOF).
					const maxControlRepair = 1 << 20
					var syntaxErr *json.SyntaxError
					if len(raw) > maxControlRepair || !errors.As(err, &syntaxErr) ||
						syntaxErr.Offset <= 0 || raw[syntaxErr.Offset-1] >= 0x20 {
						return out, fmt.Errorf("invalid upstream JSON chunk: %w", err)
					}
					fixed := closeJSONFragment(raw)
					if err2 := decodeChunk(fixed, &chunk); err2 != nil {
						return out, fmt.Errorf("invalid upstream JSON chunk: %w", err)
					}
				}
				out = append(out, chunk)
			}
		}
	}
	p.compact()
	return out, nil
}

// scanString consumes a string span up through its closing quote, carrying
// the escape state into the next span when the read or chunk limit cuts it.
func scanString(data []byte, escaped bool) (int, bool, bool) {
	for i, c := range data {
		switch {
		case escaped:
			escaped = false
		case c == '\\':
			escaped = true
		case c == '"':
			return i + 1, false, true
		}
	}
	return len(data), escaped, false
}

func decodeChunk(raw []byte, chunk *any) error {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	return dec.Decode(chunk)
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
	// A pending row starts at '['. Detach it and keep it read-only:
	// failed repairs must leave the original intact for shorter candidates.
	var fragment []byte
	if p.chunkStart >= 0 && p.chunkStart < len(p.buf) {
		fragment = p.buf[p.chunkStart:]
	}
	*p = Parser{chunkStart: -1, maxChunk: p.maxChunk}
	if len(fragment) == 0 {
		return RecoveryResult{}
	}
	// Validate the physical cut before repair: a high surrogate can be
	// completed by a partial low-surrogate escape, not an arbitrary one.
	if err := wire.ValidateJSONSurrogates(fragment, true); err != nil {
		return RecoveryResult{Err: err}
	}
	fragment = trimIncompleteTextSuffix(fragment)
	if !utf8.Valid(fragment) {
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

func trimIncompleteTextSuffix(fragment []byte) []byte {
	end := len(fragment)
	start := end - 1
	for start >= 0 && fragment[start]&0xc0 == 0x80 {
		start--
	}
	if start >= 0 && !utf8.FullRune(fragment[start:]) {
		fragment = fragment[:start]
	}
	// Strip a dangling unescaped trailing backslash (e.g. truncated "\uD83D\")
	// before checking for trailing \uXXXX or unpaired high surrogate.
	if len(fragment) > 0 && fragment[len(fragment)-1] == '\\' && !isEscaped(fragment, len(fragment)-1) {
		fragment = fragment[:len(fragment)-1]
	}
	tailStart := max(0, len(fragment)-5)
	i := bytes.LastIndex(fragment[tailStart:], []byte("\\u"))
	if i >= 0 && !isEscaped(fragment, tailStart+i) {
		i += tailStart
		digits := fragment[i+2:]
		if _, err := strconv.ParseUint(string(digits), 16, 16); len(digits) == 0 || err == nil {
			fragment = fragment[:i]
		}
	}
	// A complete high surrogate followed by a sliced or missing low one.
	i = len(fragment) - 6
	if i >= 0 && string(fragment[i:i+2]) == "\\u" && !isEscaped(fragment, i) {
		if code, err := strconv.ParseUint(string(fragment[i+2:]), 16, 16); err == nil && code >= 0xd800 && code <= 0xdbff {
			fragment = fragment[:i]
		}
	}
	return fragment
}

func isEscaped(text []byte, index int) bool {
	start := index
	for start > 0 && text[start-1] == '\\' {
		start--
	}
	return (index-start)%2 != 0
}

// Feed already emits complete rows, so the pending row and all its
// comma-delimited prefixes need closing before validation.
func repairTruncatedJSON(fragment []byte) (any, error) {
	var chunk any
	try := func(prefix []byte) bool {
		closed := closeJSONFragment(prefix)
		if !json.Valid(closed) {
			return false
		}
		return decodeChunk(closed, &chunk) == nil
	}
	if try(fragment) {
		return chunk, nil
	}
	for _, cut := range recoveryCuts(fragment) {
		if cut > 0 && try(fragment[:cut]) {
			return chunk, nil
		}
	}
	return nil, fmt.Errorf("truncated JSON chunk could not be repaired")
}

func closeJSONFragment(fragment []byte) []byte {
	b := make([]byte, 0, len(fragment)+8)
	var stackBuf [maxNestingDepth]byte
	stack := stackBuf[:0]
	inString, escaped := false, false
	copied := 0
	for i, c := range fragment {
		if inString {
			if escaped {
				escaped = false
				continue
			}
			switch c {
			case '\\':
				escaped = true
			case '"':
				inString = false
			default:
				if c >= 0x20 {
					continue
				}
				// Copy unchanged spans in bulk. Only literal controls
				// inside the string need an escape.
				b = append(b, fragment[copied:i]...)
				copied = i + 1
				switch c {
				case '\n':
					b = append(b, "\\n"...)
				case '\r':
					b = append(b, "\\r"...)
				case '\t':
					b = append(b, "\\t"...)
				case '\b':
					b = append(b, "\\b"...)
				case '\f':
					b = append(b, "\\f"...)
				default:
					const hex = "0123456789abcdef"
					b = append(b, '\\', 'u', '0', '0', hex[c>>4], hex[c&15])
				}
			}
			continue
		}
		switch c {
		case '"':
			inString = true
		case '[':
			stack = append(stack, ']')
		case '{':
			stack = append(stack, '}')
		case ']', '}':
			if len(stack) > 0 && stack[len(stack)-1] == c {
				stack = stack[:len(stack)-1]
			}
		}
	}
	b = append(b, fragment[copied:]...)
	if inString {
		if escaped {
			b = b[:len(b)-1]
		}
		b = append(b, '"')
	} else {
		b = bytes.TrimRight(b, " \t\r\n,")
	}
	for i := len(stack) - 1; i >= 0; i-- {
		b = append(b, stack[i])
	}
	return b
}

// Find the last unquoted comma at depths 5, 3, 1, then any depth.
// Skip the final fallback if it repeats an earlier cut.
func recoveryCuts(fragment []byte) [4]int {
	var cuts [6]int
	depth := 0
	for i := 0; i < len(fragment); i++ {
		switch fragment[i] {
		case '"':
			n, _, _ := scanString(fragment[i+1:], false)
			i += n
		case '[', '{':
			depth++
		case ']', '}':
			depth--
		case ',':
			switch depth {
			case 5, 3, 1:
				cuts[depth], cuts[0] = i, 0
			default:
				cuts[0] = i
			}
		}
	}
	return [4]int{cuts[5], cuts[3], cuts[1], cuts[0]}
}
