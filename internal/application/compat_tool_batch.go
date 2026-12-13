package application

import (
	"context"
	"iter"

	"aistudioapi/internal/domain"
	"aistudioapi/internal/requestctx"
)

type chatSingleToolCallKey struct{}

// WithSingleChatToolCall limits a Chat Completions stream to zero or one tool call.
func WithSingleChatToolCall(ctx context.Context) context.Context {
	return context.WithValue(ctx, chatSingleToolCallKey{}, true)
}

func chatSingleToolCallRequested(ctx context.Context) bool {
	return ctx.Value(chatSingleToolCallKey{}) == true
}

func parallelToolCallError(ctx context.Context) *domain.Error {
	err := domain.TransportErrorf("Model returned multiple function calls with parallel_tool_calls=false; cannot deliver this batch")
	requestctx.GetTracker(ctx).SetFailure(err.Status, err.Message)
	return err
}

func firstCompatCandidate(frame map[string]any) map[string]any {
	candidates := pickList(frame, "candidates")
	if len(candidates) == 0 {
		return nil
	}
	return asMap(candidates[0])
}

func compatBatchParts(pending []map[string]any, terminal map[string]any) iter.Seq[[]any] {
	parts := func(frame map[string]any) []any {
		return pickList(pickMap(firstCompatCandidate(frame), "content"), "parts")
	}
	return func(yield func([]any) bool) {
		for _, frame := range pending {
			if !yield(parts(frame)) {
				return
			}
		}
		yield(parts(terminal))
	}
}

type compatBatchCheck func(pending []map[string]any, terminal map[string]any) error
type compatCallCounter func(pending []map[string]any, terminal map[string]any, limit int) int

func singleOpenAICallCheck(ctx context.Context, count compatCallCounter) compatBatchCheck {
	confirmed := 0
	return func(pending []map[string]any, terminal map[string]any) error {
		confirmed += count(pending, terminal, 1-confirmed)
		if confirmed > 1 {
			return parallelToolCallError(ctx)
		}
		return nil
	}
}

type claudeToolRule struct{ kind, name string }
type claudeToolRuleKey struct{}

// WithClaudeToolChoice retains only the requested delivery constraint, not the request body.
func WithClaudeToolChoice(ctx context.Context, raw map[string]any) context.Context {
	choice := pickMap(raw, "tool_choice")
	if choice["disable_parallel_tool_use"] != true {
		return ctx
	}
	return context.WithValue(ctx, claudeToolRuleKey{}, claudeToolRule{pickString(choice, "type"), pickString(choice, "name")})
}

// ValidateClaudeToolBatch runs before committing successful unary headers.
// Truncation and refusal are not completed tool turns.
func ValidateClaudeToolBatch(ctx context.Context, result map[string]any, stops []string) error {
	rule, _ := ctx.Value(claudeToolRuleKey{}).(claudeToolRule)
	if rule.kind == "" || !upstreamStoppedNormally(pickString(firstCompatCandidate(result), "finishReason")) {
		return nil
	}
	return rule.check(ctx, NewStopSequenceBuffer(stops))(nil, result)
}

func (rule claudeToolRule) check(ctx context.Context, stops *StopSequenceBuffer) compatBatchCheck {
	if rule.kind == "" {
		return nil
	}
	confirmed := 0
	return func(pending []map[string]any, terminal map[string]any) error {
		n, name := previewToolCalls(pending, terminal, 1-confirmed, stops, claudeMessage)
		confirmed += n
		var reason string
		switch {
		case confirmed > 1:
			reason = "multiple tool calls"
		case rule.kind != "auto" && confirmed == 0:
			reason = "no required tool call"
		case rule.kind == "tool" && n == 1 && name != rule.name:
			reason = "a different tool"
		default:
			return nil
		}
		err := domain.TransportErrorf("Model returned %s with tool_choice.disable_parallel_tool_use=true; cannot deliver this batch", reason)
		requestctx.GetTracker(ctx).SetFailure(err.Status, err.Message)
		return err
	}
}

// Count assembled calls from the first candidate, stopping as soon as the
// limit is exceeded. Draft calls never reach this check.
func countCompatBatchCalls(pending []map[string]any, terminal map[string]any, limit int) int {
	n := 0
	for parts := range compatBatchParts(pending, terminal) {
		for _, entry := range parts {
			p := asMap(entry)
			if p["thought"] != true && pickMap(p, "functionCall") != nil {
				n++
				if n > limit {
					return n
				}
			}
		}
	}
	return n
}

// ValidateSingleChatToolCall rejects an undeliverable unary batch before
// serializing a successful Chat Completions response.
func ValidateSingleChatToolCall(ctx context.Context, result map[string]any, stopSequences []string) error {
	if !upstreamStoppedNormally(pickString(firstCompatCandidate(result), "finishReason")) ||
		countCompatBatchCalls(nil, result, 1) <= 1 {
		return nil
	}
	if len(stopSequences) > 0 {
		if n, _ := previewToolCalls(nil, result, 1, NewStopSequenceBuffer(stopSequences), chatUnary); n <= 1 {
			return nil
		}
	}
	return parallelToolCallError(ctx)
}

func countChatBatchCalls(pending []map[string]any, terminal map[string]any, limit int, stops *StopSequenceBuffer) int {
	n := countCompatBatchCalls(pending, terminal, limit)
	if n <= limit || !stops.Active() {
		return n
	}
	n, _ = previewToolCalls(pending, terminal, limit, stops, chatStream)
	return n
}

type previewFormat uint8

const (
	chatUnary previewFormat = iota
	chatStream
	claudeMessage
)

// Use a snapshot of the live stop matcher; no extra frames or rendered
// arguments are retained. Each format has different text-block boundaries.
func previewToolCalls(pending []map[string]any, terminal map[string]any, limit int, stops *StopSequenceBuffer, format previewFormat) (count int, name string) {
	preview := *stops
	for parts := range compatBatchParts(pending, terminal) {
		for _, entry := range parts {
			if preview.Matched() {
				return count, name
			}
			p := asMap(entry)
			if p["thought"] == true {
				// Chat streams separate on visible reasoning only. Chat JSON
				// and Claude also keep signed thoughts without text.
				text, _ := p["text"].(string)
				boundary := text != "" || (format == chatUnary && ownedThoughtSignature(p) != "")
				if format == claudeMessage {
					boundary = pickString(p, "text") != "" || ownedThoughtSignature(p) != ""
				}
				if boundary {
					preview.Flush()
				}
				continue
			}
			if preview.Active() {
				if text := pickString(p, "text"); text != "" {
					preview.Feed(text, false)
				}
				if preview.Matched() {
					return count, name
				}
				if format == claudeMessage {
					if claudeMediaNotice(p) != "" {
						preview.Flush()
					}
				} else if _, data := inlineImageData(p); data != "" {
					preview.Flush()
				}
				if code := codeText(p); code != "" {
					preview.Feed(code, false)
				}
				if preview.Matched() {
					return count, name
				}
			}
			if call := pickMap(p, "functionCall"); call != nil {
				count++
				name = pickString(call, "name")
				if count > limit {
					return count, name
				}
				preview.Flush()
			}
		}
	}
	return count, name
}
