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

type compatCallCounter func(pending []map[string]any, terminal map[string]any, limit int) int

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
	if len(stopSequences) > 0 &&
		countChatCallsBeforeStop(nil, result, 1, NewStopSequenceBuffer(stopSequences), false) <= 1 {
		return nil
	}
	return parallelToolCallError(ctx)
}

func countChatBatchCalls(pending []map[string]any, terminal map[string]any, limit int, stops *StopSequenceBuffer, stream bool) int {
	n := countCompatBatchCalls(pending, terminal, limit)
	if n <= limit {
		return n
	}
	return countChatCallsBeforeStop(pending, terminal, limit, stops, stream)
}

// Only replay stop matching for a possible conflict. The snapshot keeps the
// matcher used for real publication unchanged and avoids rendering tool args,
// reasoning, or image markdown during the check.
func countChatCallsBeforeStop(pending []map[string]any, terminal map[string]any, limit int, stops *StopSequenceBuffer, stream bool) int {
	if !stops.Active() {
		return limit + 1
	}
	preview := *stops
	n := 0
	for parts := range compatBatchParts(pending, terminal) {
		for _, entry := range parts {
			if preview.Matched() {
				return n
			}
			p := asMap(entry)
			if p == nil {
				continue
			}
			if p["thought"] == true {
				// Unary flushes on every thought part. Streaming flushes
				// only when that part emits visible reasoning.
				if text, _ := p["text"].(string); !stream || text != "" {
					preview.Flush()
				}
				continue
			}
			if text := pickString(p, "text"); text != "" {
				preview.Feed(text, false)
			}
			if preview.Matched() {
				return n
			}
			if _, data := inlineImageData(p); data != "" {
				preview.Flush()
			}
			if code := codeText(p); code != "" {
				preview.Feed(code, false)
			}
			if preview.Matched() {
				return n
			}
			if pickMap(p, "functionCall") != nil {
				n++
				if n > limit {
					return n
				}
				preview.Flush()
			}
		}
	}
	return n
}
