package application

import (
	"strings"
	"testing"

	"aistudioapi/internal/wire"
)

func TestUnaryChatPrefixByteLimits(t *testing.T) {
	const firstSig, secondSig, second = "AQ==", "Ag==", "末"
	frame := func(first string) string {
		tail := second
		content := (&wire.Content{Role: "model", Parts: []*wire.Part{
			{Text: &first, Thought: true, ThoughtSignature: firstSig},
			{Text: &tail, Thought: true, ThoughtSignature: secondSig},
		}}).ToWire()
		candidate := make([]any, wire.CandFinishReason+1)
		candidate[wire.CandContent], candidate[wire.CandFinishReason] = content, wire.FinishStop
		row := make([]any, wire.ChunkCandidates+1)
		row[wire.ChunkCandidates] = []any{candidate}
		return wire.CompactJSON(row)
	}
	first := strings.Repeat("a", prefixMaxOwnerBytes-len(firstSig+secondSig+second))
	raw := frame(first)
	padded := raw + strings.Repeat(" ", prefixMaxDocumentBytes-len(raw))
	if owners := readVerifiedPrefixOwners(padded); len(owners) != 2 || owners[0].Text != first || owners[1].Signature != secondSig {
		t.Fatal("expected both owners at the exact document and owner byte limits")
	}
	for name, doc := range map[string]string{"document": padded + " ", "owners": frame(first + "b")} {
		if owners := readVerifiedPrefixOwners(doc); len(owners) != 0 {
			t.Errorf("%s: accepted one extra byte", name)
		}
	}
}
