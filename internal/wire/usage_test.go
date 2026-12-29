package wire

import (
	"math"
	"testing"
)

func TestPartialUsageSnapshotKeepsReasoning(t *testing.T) {
	first := make([]any, UsageReasoningTokens+1)
	first[UsagePromptTokens] = 100
	first[UsageCachedTokens] = 50
	first[UsageReasoningTokens] = 6
	second := make([]any, UsageTotalTokens+1)
	second[UsagePromptTokens] = 100
	second[UsageVisibleTokens] = 4
	second[UsageTotalTokens] = 110
	last := ParseUsageMetadata(second, ParseUsageMetadata(first, nil))
	if last["completion_tokens"] != 10 || last["cached_tokens"] != 50 {
		t.Errorf("partial snapshot: %v", last)
	}
}

func TestUsageExplicitZeroAndInvalidCounters(t *testing.T) {
	first := make([]any, UsageReasoningTokens+1)
	first[UsagePromptTokens], first[UsageVisibleTokens], first[UsageReasoningTokens], first[UsageCachedTokens] = 12, 3, 5, 4
	prev := ParseUsageMetadata(first, nil)
	second := make([]any, len(first))
	second[UsageCachedTokens], second[UsageReasoningTokens] = 0, 0
	got := ParseUsageMetadata(second, prev)
	if got["cached_tokens"] != 0 || got["completion_tokens"] != 3 || got["total_tokens"] != 15 {
		t.Fatalf("explicit zero ignored: %v", got)
	}
	for _, raw := range []any{-1, -1.0, "-3", math.Inf(1), "18446744073709551619", 1.5} {
		if got := ParseUsageMetadata([]any{raw}, nil); len(got) != 0 {
			t.Errorf("invalid counter %v accepted: %v", raw, got)
		}
	}
}

func TestPartialUsagePreservesReportedTotalAndDetails(t *testing.T) {
	first := make([]any, UsageTotalTokens+1)
	first[UsageTotalTokens] = 100
	cached := make([]any, UsageCachedTokens+1)
	cached[UsageCachedTokens] = 25
	usage := ParseUsageMetadata(cached, ParseUsageMetadata(first, nil))
	if usage["total_tokens"] != 100 || usage["cached_tokens"] != 25 {
		t.Fatalf("partial counters lost reported usage: %v", usage)
	}
	details := make([]any, UsagePromptDetails+1)
	details[UsagePromptDetails] = []any{[]any{1, 75}}
	usage = ParseUsageMetadata(details, usage)
	if usage["total_tokens"] != 100 || usage["cached_tokens"] != 25 ||
		CompactJSON(usage["prompt_tokens_details"]) != "[[1,75]]" {
		t.Fatalf("detail-only snapshot lost usage: %v", usage)
	}
	first[UsageTotalTokens] = 0
	if usage = ParseUsageMetadata(first, usage); usage["total_tokens"] != 0 {
		t.Fatalf("explicit zero total did not override previous usage: %v", usage)
	}
}
