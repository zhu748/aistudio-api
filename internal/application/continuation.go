package application

import (
	"strings"

	"aistudioapi/internal/domain"
	"aistudioapi/internal/wire"
)

// continuationPrompt is folded into the system instruction when a trailing
// assistant (model) turn is rewritten for models without native prefill. It
// asks the model to continue verbatim after the prefix without repeating it.
const continuationPrompt = "Continue the assistant response after the following prefix. " +
	"Return only the continuation, without repeating the prefix."

// isHollowPart reports whether a part carries no payload at all (empty text,
// no signature, call, response, media or code).
func isHollowPart(p *wire.Part) bool {
	if p == nil {
		return true
	}
	if p.ThoughtSignature != "" || p.RawWire != nil {
		// A bare signature envelope is a real payload and must survive.
		return false
	}
	if len(p.FunctionCall) > 0 || len(p.FunctionResponse) > 0 || p.InlineData != nil ||
		p.FileID != nil || len(p.ExecutableCode) > 0 || len(p.CodeExecutionResult) > 0 {
		return false
	}
	return p.Text == nil || *p.Text == ""
}

func isHollowContent(c *wire.Content) bool {
	if c == nil || len(c.Parts) == 0 {
		return true
	}
	for _, p := range c.Parts {
		if !isHollowPart(p) {
			return false
		}
	}
	return true
}

// dropHollowAndMergeSameRole drops payload-free turns and merges adjacent
// turns of the same role. Upstream rejects both shapes (WAA 403 on empty
// turns, RPC 400 on hollow trailing model turns) while the AI Studio
// frontend never produces them. Merging keeps the flat part order, so
// model-turn proofs are unaffected. Input contents are not mutated.
func dropHollowAndMergeSameRole(contents []*wire.Content) []*wire.Content {
	cleaned := make([]*wire.Content, 0, len(contents))
	for _, c := range contents {
		if isHollowContent(c) {
			continue
		}
		if n := len(cleaned); n > 0 && cleaned[n-1].Role == c.Role {
			last := cleaned[n-1]
			merged := &wire.Content{Role: last.Role, Parts: make([]*wire.Part, 0, len(last.Parts)+len(c.Parts))}
			merged.Parts = append(merged.Parts, last.Parts...)
			merged.Parts = append(merged.Parts, c.Parts...)
			cleaned[n-1] = merged
			continue
		}
		cleaned = append(cleaned, c)
	}
	return cleaned
}

func executableLanguageName(lang any) string {
	switch v := lang.(type) {
	case string:
		return strings.ToLower(v)
	case int:
		if v == 1 {
			return "python"
		}
	case int64:
		if v == 1 {
			return "python"
		}
	case float64:
		if v == 1 {
			return "python"
		}
	}
	return ""
}

// assistantPrefix concatenates the visible output of trailing model turns.
// Text is joined verbatim; executable code and results become fenced
// Markdown blocks; thoughts, calls, responses and media are skipped.
func assistantPrefix(contents []*wire.Content) string {
	var b strings.Builder
	block := func(text string) {
		if s := b.String(); s != "" && !strings.HasSuffix(s, "\n") {
			b.WriteString("\n")
		}
		b.WriteString(text)
		b.WriteString("\n")
	}
	for _, c := range contents {
		for _, p := range c.Parts {
			if p == nil || p.Thought {
				continue
			}
			switch {
			case p.Text != nil && *p.Text != "":
				b.WriteString(*p.Text)
			case len(p.ExecutableCode) > 0:
				var lang any
				code := ""
				lang = p.ExecutableCode[0]
				if len(p.ExecutableCode) > 1 {
					code, _ = p.ExecutableCode[1].(string)
				}
				block("```" + executableLanguageName(lang) + "\n" + strings.TrimSuffix(code, "\n") + "\n```")
			case len(p.CodeExecutionResult) > 0:
				if len(p.CodeExecutionResult) > 1 {
					if output, ok := p.CodeExecutionResult[1].(string); ok {
						block("```text\n" + strings.TrimSuffix(output, "\n") + "\n```")
					}
				}
			}
		}
	}
	return b.String()
}

// appendSystemText appends text as a new part (never merged into an existing
// part, since system parts may carry signatures bound to their exact text).
func appendSystemText(system *wire.Content, text string) *wire.Content {
	t := text
	if system == nil {
		return &wire.Content{Role: "user", Parts: []*wire.Part{{Text: &t}}}
	}
	parts := make([]*wire.Part, 0, len(system.Parts)+1)
	parts = append(parts, system.Parts...)
	parts = append(parts, &wire.Part{Text: &t})
	return &wire.Content{Role: system.Role, Parts: parts}
}

// rewriteModelTailForContinuation ports AIStudio2API normalizeTurns. When
// rewrite is set (models without native prefill), trailing model turns are
// stripped and their visible prefix is folded into the system instruction
// together with prompt (or appended as a user turn when prompt is empty), so
// the conversation never ends with a model turn. Empty conversations fall
// back to the system instruction as a user turn, or fail.
func rewriteModelTailForContinuation(contents []*wire.Content, system *wire.Content, rewrite bool, prompt string) ([]*wire.Content, *wire.Content, error) {
	if rewrite {
		tail := len(contents)
		for tail > 0 && contents[tail-1].Role == "model" {
			tail--
		}
		prefix := assistantPrefix(contents[tail:])
		contents = contents[:tail:tail]
		if strings.TrimSpace(prefix) != "" {
			if prompt != "" {
				instruction := prompt + "\n" + prefix
				if system != nil && len(system.Parts) > 0 {
					instruction = "\n" + instruction
				}
				system = appendSystemText(system, instruction)
			} else {
				p := prefix
				contents = append(contents, &wire.Content{Role: "user", Parts: []*wire.Part{{Text: &p}}})
			}
		}
	}
	if len(contents) == 0 {
		if system != nil && !isHollowContent(system) {
			parts := append([]*wire.Part(nil), system.Parts...)
			return []*wire.Content{{Role: "user", Parts: parts}}, nil, nil
		}
		return nil, nil, domain.RequestError(400, "request has no system instruction or conversation contents")
	}
	return contents, system, nil
}
