package application

import "strings"

func upstreamStoppedNormally(finish string) bool {
	return finish == "" || finish == "STOP"
}

type kmpStopPattern struct {
	seq    string
	prefix []int
}

// StopSequenceBuffer enforces client stop_sequences across streaming text
// frames using KMP prefix matching so only a possibly matching suffix is held.
// Ported from Python application/stream_utils.py:StopSequenceBuffer.
type StopSequenceBuffer struct {
	sequences []string
	prefixes  []kmpStopPattern
	pending   string
	hit       string
	matched   bool
}

// NewStopSequenceBuffer creates a StopSequenceBuffer for the given stop strings.
func NewStopSequenceBuffer(sequences []string) *StopSequenceBuffer {
	b := &StopSequenceBuffer{}
	for _, seq := range sequences {
		if seq == "" {
			continue
		}
		b.sequences = append(b.sequences, seq)
		if len(seq) <= 1 {
			continue
		}
		prefix := make([]int, len(seq))
		matched := 0
		for i := 1; i < len(seq); i++ {
			for matched > 0 && seq[i] != seq[matched] {
				matched = prefix[matched-1]
			}
			if seq[i] == seq[matched] {
				matched++
			}
			prefix[i] = matched
		}
		b.prefixes = append(b.prefixes, kmpStopPattern{seq: seq, prefix: prefix})
	}
	return b
}

// Active reports whether at least one stop sequence is configured.
func (b *StopSequenceBuffer) Active() bool {
	return b != nil && len(b.sequences) > 0
}

// Matched reports whether a stop sequence has been matched.
func (b *StopSequenceBuffer) Matched() bool {
	return b != nil && b.matched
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
	if b == nil || len(b.sequences) == 0 {
		return text
	}
	if b.matched {
		return ""
	}
	combined := b.pending + text
	bestEnd := -1
	bestStart := -1
	bestSeq := ""
	for _, seq := range b.sequences {
		start := strings.Index(combined, seq)
		if start >= 0 {
			end := start + len(seq)
			// First completion wins even inside one frame: compare exclusive
			// end, then start; exact ties keep the first declared sequence.
			if bestEnd < 0 || end < bestEnd || (end == bestEnd && start < bestStart) {
				bestEnd = end
				bestStart = start
				bestSeq = seq
			}
		}
	}
	if bestEnd >= 0 {
		b.pending = ""
		b.hit = bestSeq
		b.matched = true
		return combined[:bestStart]
	}
	hold := 0
	if !final && len(combined) > 0 {
		for _, pat := range b.prefixes {
			maxSuffix := len(pat.seq) - 1
			if maxSuffix <= hold {
				continue
			}
			start := len(combined) - maxSuffix
			if start < 0 {
				start = 0
			}
			matched := 0
			for i := start; i < len(combined); i++ {
				ch := combined[i]
				for matched > 0 && ch != pat.seq[matched] {
					matched = pat.prefix[matched-1]
				}
				if ch == pat.seq[matched] {
					matched++
				}
			}
			if matched > hold {
				hold = matched
			}
		}
	}
	if hold > 0 {
		cut := len(combined) - hold
		b.pending = combined[cut:]
		return combined[:cut]
	}
	b.pending = ""
	return combined
}

// ApplyStopSequences trims text at the earliest completed stop sequence and
// returns (trimmedText, matchedSequence).
func ApplyStopSequences(text string, sequences []string) (string, string) {
	if len(sequences) == 0 || text == "" {
		return text, ""
	}
	buf := NewStopSequenceBuffer(sequences)
	trimmed := buf.Feed(text, true)
	return trimmed, buf.Hit()
}

// ExtractStopSequences extracts configured stop sequences from a GeminiRequest.
func ExtractStopSequences(req *GeminiRequest) []string {
	if req == nil || req.GenerationConfig == nil {
		return nil
	}
	raw := pickList(req.GenerationConfig, "stopSequences", "stop_sequences")
	if len(raw) == 0 {
		return nil
	}
	out := make([]string, 0, len(raw))
	for _, item := range raw {
		if s, ok := item.(string); ok && s != "" {
			out = append(out, s)
		}
	}
	return out
}
