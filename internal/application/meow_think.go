package application

import (
	"strings"
	"unicode/utf8"

	"aistudioapi/internal/domain"
)

// Pure-dialogue meow wrap asks the model to open its reply with a
// <think_nya>...</think_nya> block instead of calling a tool. The block is
// split out of the visible text stream and emitted as a thought Part, so
// clients render it as reasoning (OpenAI reasoning_content, Claude thinking,
// Gemini thought parts) while the reply text still streams token by token.
// Nothing here declares or forces a tool call.
const (
	meowThinkOpenTag  = "<think_nya>"
	meowThinkCloseTag = "</think_nya>"
)

type meowThinkState int

const (
	meowThinkPrefix meowThinkState = iota // deciding whether the reply starts with the tag
	meowThinkInside                       // inside <think_nya>...</think_nya>
	meowThinkDone                         // no tag handling left: pass text through
)

// MeowThinkPiece is one emitted fragment: reasoning or visible text.
type MeowThinkPiece struct {
	Thought bool
	Text    string
}

// MeowThinkSplitter converts a leading <think_nya> block of a plain-text
// stream into thought pieces while the rest keeps streaming as visible text.
type MeowThinkSplitter struct {
	state meowThinkState
	hold  string
}

// NewMeowThinkSplitter returns a splitter that expects a leading think tag.
func NewMeowThinkSplitter() *MeowThinkSplitter { return &MeowThinkSplitter{} }

// Feed consumes one text fragment and returns the pieces ready to emit.
func (s *MeowThinkSplitter) Feed(text string) []MeowThinkPiece {
	if text == "" {
		return nil
	}
	if s.state == meowThinkDone {
		return []MeowThinkPiece{{Text: text}}
	}
	s.hold += text
	return s.drain(false)
}

// Flush releases whatever is still buffered at stream end.
func (s *MeowThinkSplitter) Flush() []MeowThinkPiece { return s.drain(true) }

func (s *MeowThinkSplitter) drain(final bool) []MeowThinkPiece {
	var out []MeowThinkPiece
	for {
		switch s.state {
		case meowThinkPrefix:
			trimmed := strings.TrimLeft(s.hold, " \t\r\n")
			if trimmed == "" {
				if final && s.hold != "" {
					out = append(out, MeowThinkPiece{Text: s.hold})
					s.hold = ""
					s.state = meowThinkDone
				}
				return out
			}
			if strings.HasPrefix(trimmed, meowThinkOpenTag) {
				s.hold = trimmed[len(meowThinkOpenTag):]
				s.state = meowThinkInside
				continue
			}
			if strings.HasPrefix(meowThinkOpenTag, trimmed) {
				if final {
					out = append(out, MeowThinkPiece{Text: s.hold})
					s.hold = ""
					s.state = meowThinkDone
				}
				return out
			}
			out = append(out, MeowThinkPiece{Text: s.hold})
			s.hold = ""
			s.state = meowThinkDone
			return out
		case meowThinkInside:
			if idx := strings.Index(s.hold, meowThinkCloseTag); idx >= 0 {
				if idx > 0 {
					out = append(out, MeowThinkPiece{Thought: true, Text: s.hold[:idx]})
				}
				rest := s.hold[idx+len(meowThinkCloseTag):]
				s.hold = ""
				s.state = meowThinkDone
				if rest != "" {
					out = append(out, MeowThinkPiece{Text: rest})
				}
				return out
			}
			if final {
				if s.hold != "" {
					out = append(out, MeowThinkPiece{Thought: true, Text: s.hold})
					s.hold = ""
				}
				s.state = meowThinkDone
				return out
			}
			keep := len(meowThinkCloseTag) - 1
			if len(s.hold) > keep {
				cut := len(s.hold) - keep
				// Never cut a multi-byte UTF-8 rune in half: the dangling
				// bytes would be JSON-encoded as U+FFFD and the next piece
				// would start with continuation bytes, showing up as "���".
				for back := 0; back < utf8.UTFMax-1 && cut > 0 && !utf8.RuneStart(s.hold[cut]); back++ {
					cut--
				}
				if cut > 0 {
					out = append(out, MeowThinkPiece{Thought: true, Text: s.hold[:cut]})
					s.hold = s.hold[cut:]
				}
			}
			return out
		default:
			if s.hold != "" {
				out = append(out, MeowThinkPiece{Text: s.hold})
				s.hold = ""
			}
			return out
		}
	}
}

// SplitMeowThinkText splits a complete text into reasoning and visible text.
func SplitMeowThinkText(text string) (thought, rest string) {
	s := NewMeowThinkSplitter()
	pieces := append(s.Feed(text), s.Flush()...)
	var thoughtBuf, textBuf strings.Builder
	for _, piece := range pieces {
		if piece.Thought {
			thoughtBuf.WriteString(piece.Text)
		} else {
			textBuf.WriteString(piece.Text)
		}
	}
	return thoughtBuf.String(), textBuf.String()
}

func meowThinkOutPart(piece MeowThinkPiece) OutPart {
	part := map[string]any{"text": piece.Text}
	if piece.Thought {
		part["thought"] = true
	}
	return OutPart{Part: part}
}

// SplitOutParts routes plain text OutParts through the splitter. Parts that
// carry a signature, a thought, a call or media are never rewritten.
func (s *MeowThinkSplitter) SplitOutParts(parts []OutPart) []OutPart {
	var out []OutPart
	for _, p := range parts {
		text, ok := p.Part["text"].(string)
		if !ok || len(p.Part) != 1 || p.ThoughtSignature != "" {
			out = append(out, s.FlushOutParts()...)
			out = append(out, p)
			continue
		}
		for _, piece := range s.Feed(text) {
			out = append(out, meowThinkOutPart(piece))
		}
	}
	return out
}

// FlushOutParts emits whatever the splitter still holds.
func (s *MeowThinkSplitter) FlushOutParts() []OutPart {
	var out []OutPart
	for _, piece := range s.Flush() {
		out = append(out, meowThinkOutPart(piece))
	}
	return out
}

func meowThinkTextPart(p domain.ResponsePart) bool {
	return !p.Thought && p.TextPresent && p.Text != "" &&
		p.FunctionCall == nil && p.FunctionResponse == nil &&
		p.InlineData == nil && p.FileData == nil && p.Image == nil &&
		p.ExecutableCode == nil && p.CodeExecutionResult == nil &&
		p.VideoMetadata == nil && p.ThoughtSignature == ""
}

func meowThinkResponsePart(piece MeowThinkPiece) domain.ResponsePart {
	return domain.ResponsePart{
		Text:        piece.Text,
		TextPresent: true,
		Thought:     piece.Thought,
	}
}

// ApplyMeowThinkOutput splits a leading <think_nya> block out of buffered
// text parts into thought parts (non-streaming responses).
func ApplyMeowThinkOutput(output *domain.ModelOutput) {
	if output == nil {
		return
	}
	for ci := range output.Candidates {
		cand := &output.Candidates[ci]
		splitter := NewMeowThinkSplitter()
		parts := make([]domain.ResponsePart, 0, len(cand.OrderedParts)+2)
		changed := false
		for _, p := range cand.OrderedParts {
			if !meowThinkTextPart(p) {
				if pieces := splitter.Flush(); len(pieces) > 0 {
					for _, piece := range pieces {
						parts = append(parts, meowThinkResponsePart(piece))
					}
					changed = true
				}
				parts = append(parts, p)
				continue
			}
			pieces := splitter.Feed(p.Text)
			if len(pieces) != 1 || pieces[0].Thought || pieces[0].Text != p.Text {
				changed = true
			}
			for _, piece := range pieces {
				parts = append(parts, meowThinkResponsePart(piece))
			}
		}
		if pieces := splitter.Flush(); len(pieces) > 0 {
			for _, piece := range pieces {
				parts = append(parts, meowThinkResponsePart(piece))
			}
			changed = true
		}
		if !changed {
			continue
		}
		cand.OrderedParts = parts
		var thoughtBuf, textBuf strings.Builder
		for _, p := range parts {
			if p.Thought {
				thoughtBuf.WriteString(p.Text)
			} else if meowThinkTextPart(p) || (p.Text != "" && p.FunctionCall == nil) {
				textBuf.WriteString(p.Text)
			}
		}
		cand.Thinking = thoughtBuf.String()
		cand.Text = textBuf.String()
	}
}
