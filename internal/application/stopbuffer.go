package application

import (
	"slices"
	"strings"
)

func upstreamStoppedNormally(finish string) bool {
	return finish == "STOP"
}

// Only these explicit finish reasons map to a filter or refusal. Unknown
// reasons, like missing ones, indicate an incomplete turn.
func compatFilteredFinish(raw string) bool {
	switch raw {
	case "SAFETY", "RECITATION", "BLOCKLIST", "PROHIBITED_CONTENT", "SPII",
		"IMAGE_SAFETY", "IMAGE_PROHIBITED_CONTENT", "IMAGE_OTHER", "IMAGE_RECITATION",
		"LANGUAGE", "MALFORMED_FUNCTION_CALL", "UNEXPECTED_TOOL_CALL", "TOO_MANY_TOOL_CALLS",
		"NO_IMAGE", "MISSING_THOUGHT_SIGNATURE":
		return true
	}
	return false
}

type kmpStopPattern struct {
	seq    string
	prefix []int
}

func (p *kmpStopPattern) advance(matched int, ch byte) int {
	for matched > 0 && ch != p.seq[matched] {
		matched = p.prefix[matched-1]
	}
	if ch == p.seq[matched] {
		matched++
	}
	return matched
}

// StopSequenceBuffer enforces client stop_sequences across streaming text
// frames using KMP prefix matching so only a possibly matching suffix is held.
// Ported from Python application/stream_utils.py:StopSequenceBuffer.
type StopSequenceBuffer struct {
	sequences []string
	prefixes  []kmpStopPattern
	pending   string
	hit       string
}

// NewStopSequenceBuffer creates a StopSequenceBuffer for the given stop strings.
func NewStopSequenceBuffer(sequences []string) *StopSequenceBuffer {
	b := &StopSequenceBuffer{}
	multi := 0
	for _, seq := range sequences {
		if seq != "" {
			b.sequences = append(b.sequences, seq)
		}
		if len(seq) > 1 {
			multi++
		}
	}
	if multi == 0 {
		return b
	}
	b.prefixes = make([]kmpStopPattern, 0, multi)
	for _, seq := range b.sequences {
		if len(seq) > 1 {
			p := kmpStopPattern{seq: seq, prefix: make([]int, len(seq))}
			matched := 0
			for i := 1; i < len(seq); i++ {
				matched = p.advance(matched, seq[i])
				p.prefix[i] = matched
			}
			b.prefixes = append(b.prefixes, p)
		}
	}
	return b
}

// Active reports whether at least one stop sequence is configured.
func (b *StopSequenceBuffer) Active() bool {
	return b != nil && len(b.sequences) > 0
}

// Matched reports whether a stop sequence has been matched.
func (b *StopSequenceBuffer) Matched() bool {
	return b.Hit() != ""
}

// Hit returns the matched stop sequence ("" if none).
func (b *StopSequenceBuffer) Hit() string {
	if b == nil {
		return ""
	}
	return b.hit
}

// Flush releases the pending suffix at the end of a contiguous text segment.
func (b *StopSequenceBuffer) Flush() string {
	if b == nil {
		return ""
	}
	pending := b.pending
	b.pending = ""
	return pending
}

// Feed consumes text and returns the safe prefix ready for emission.
// Pass final=true at stream end to flush any non-matching held suffix.
func (b *StopSequenceBuffer) Feed(text string, final bool) string {
	if !b.Active() {
		return text
	}
	if b.Matched() {
		return ""
	}
	combined := b.Flush() + text
	// Search only up to the first completion. At the same end, the longer
	// match starts earlier; exact ties keep the first declared sequence.
	// Stop sequences are nonempty, so the first hit always beats "".
	end := len(combined)
	for _, seq := range b.sequences {
		if start := strings.Index(combined[:end], seq); start >= 0 {
			if stop := start + len(seq); stop < end || len(seq) > len(b.hit) {
				end, b.hit = stop, seq
			}
		}
	}
	if final || b.Matched() {
		return combined[:end-len(b.hit)]
	}
	hold := 0
	for _, p := range b.prefixes {
		// A partial match can cover at most len(seq)-1 trailing bytes.
		maxSuffix := len(p.seq) - 1
		if maxSuffix <= hold {
			continue
		}
		matched := 0
		for i := max(0, len(combined)-maxSuffix); i < len(combined); i++ {
			matched = p.advance(matched, combined[i])
		}
		hold = max(hold, matched)
	}
	if hold > 0 {
		cut := len(combined) - hold
		b.pending = combined[cut:]
		return combined[:cut]
	}
	return combined
}

// ExtractStopSequences extracts configured stop sequences from a GeminiRequest.
func ExtractStopSequences(req *GeminiRequest) []string {
	if req == nil {
		return nil
	}
	value := pick(req.GenerationConfig, "stopSequences", "stop_sequences")
	// Compatibility adapters already store []string. Keep the result independent
	// without boxing every entry into []any and unboxing it again.
	if stops, ok := value.([]string); ok && len(stops) > 0 {
		return slices.DeleteFunc(slices.Clone(stops), func(s string) bool { return s == "" })
	}
	raw := asList(value)
	if len(raw) == 0 {
		return nil
	}
	return appendStopStrings(make([]string, 0, len(raw)), raw)
}

func setCompatStopList(gc map[string]any, items []any) {
	if stops := appendStopStrings(nil, items); len(stops) > 0 {
		gc["stopSequences"] = stops
	}
}

func appendStopStrings(out []string, raw []any) []string {
	for _, item := range raw {
		if s, ok := item.(string); ok && s != "" {
			out = append(out, s)
		}
	}
	return out
}
