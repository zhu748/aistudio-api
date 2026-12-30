package application

import (
	"strings"
	"testing"
	"unicode/utf8"

	"aistudioapi/internal/domain"
)

func thinkPiecesText(pieces []MeowThinkPiece) (thought, text string) {
	var tb, xb strings.Builder
	for _, p := range pieces {
		if p.Thought {
			tb.WriteString(p.Text)
		} else {
			xb.WriteString(p.Text)
		}
	}
	return tb.String(), xb.String()
}

func TestMeowThinkSplitterSplitsLeadingTagAcrossChunks(t *testing.T) {
	s := NewMeowThinkSplitter()
	var pieces []MeowThinkPiece
	pieces = append(pieces, s.Feed("<think_nya>喵~")...)
	pieces = append(pieces, s.Feed("先看看代码再回")...)
	pieces = append(pieces, s.Feed("答</think_nya>正")...)
	pieces = append(pieces, s.Feed("式正文")...)
	pieces = append(pieces, s.Flush()...)
	thought, text := thinkPiecesText(pieces)
	if thought != "喵~先看看代码再回答" {
		t.Fatalf("thought = %q", thought)
	}
	if text != "正式正文" {
		t.Fatalf("text = %q", text)
	}
}

func TestMeowThinkSplitterStreamsThoughtBeforeCloseTag(t *testing.T) {
	s := NewMeowThinkSplitter()
	var out []MeowThinkPiece
	out = append(out, s.Feed("<think_nya>")...)
	out = append(out, s.Feed("一二三四五六七八九十十一十二十三")...)
	// The long fragment must stream as thought before the closing tag arrives.
	thought, text := thinkPiecesText(out)
	if thought == "" || text != "" {
		t.Fatalf("expected streamed thought, got thought=%q text=%q", thought, text)
	}
}

func TestMeowThinkSplitterKeepsMultiByteRunesIntact(t *testing.T) {
	s := NewMeowThinkSplitter()
	var pieces []MeowThinkPiece
	pieces = append(pieces, s.Feed("<think_nya>")...)
	// Every chunk below used to land the hold-back cut (len(hold)-11) inside a
	// 3-byte rune, so JSON encoders turned the dangling bytes into U+FFFD.
	for _, chunk := range []string{"电力电子技术", "移相范围", "晶闸管导通角", "功率因数"} {
		pieces = append(pieces, s.Feed(chunk)...)
	}
	pieces = append(pieces, s.Feed("</think_nya>正文")...)
	pieces = append(pieces, s.Flush()...)
	var thought, text strings.Builder
	for _, p := range pieces {
		if !utf8.ValidString(p.Text) {
			t.Fatalf("splitter emitted invalid UTF-8 piece: %q", p.Text)
		}
		if p.Thought {
			thought.WriteString(p.Text)
		} else {
			text.WriteString(p.Text)
		}
	}
	if thought.String() != "电力电子技术移相范围晶闸管导通角功率因数" || text.String() != "正文" {
		t.Fatalf("thought=%q text=%q", thought.String(), text.String())
	}
}

func TestMeowThinkSplitterPassesPlainTextThrough(t *testing.T) {
	s := NewMeowThinkSplitter()
	var pieces []MeowThinkPiece
	pieces = append(pieces, s.Feed("你好呀")...)
	pieces = append(pieces, s.Feed("，主人")...)
	pieces = append(pieces, s.Flush()...)
	thought, text := thinkPiecesText(pieces)
	if thought != "" || text != "你好呀，主人" {
		t.Fatalf("thought=%q text=%q", thought, text)
	}
}

func TestMeowThinkSplitterAllowsLeadingWhitespaceAndPartialPrefix(t *testing.T) {
	s := NewMeowThinkSplitter()
	var pieces []MeowThinkPiece
	pieces = append(pieces, s.Feed("\n  <thi")...)
	if len(pieces) != 0 {
		t.Fatalf("expected hold while prefix may still match, got %#v", pieces)
	}
	pieces = append(pieces, s.Feed("nk_nya>想好了</think_nya>正文")...)
	thought, text := thinkPiecesText(pieces)
	if thought != "想好了" || text != "正文" {
		t.Fatalf("thought=%q text=%q", thought, text)
	}

	mismatch := NewMeowThinkSplitter()
	var out []MeowThinkPiece
	out = append(out, mismatch.Feed("<thi")...)
	out = append(out, mismatch.Feed("s is not a tag")...)
	thought, text = thinkPiecesText(out)
	if thought != "" || text != "<this is not a tag" {
		t.Fatalf("mismatch thought=%q text=%q", thought, text)
	}
}

func TestMeowThinkSplitterFlushesUnclosedTagAsThought(t *testing.T) {
	s := NewMeowThinkSplitter()
	var pieces []MeowThinkPiece
	pieces = append(pieces, s.Feed("<think_nya>想到一半")...)
	pieces = append(pieces, s.Flush()...)
	thought, text := thinkPiecesText(pieces)
	if thought != "想到一半" || text != "" {
		t.Fatalf("thought=%q text=%q", thought, text)
	}
}

func TestSplitMeowThinkText(t *testing.T) {
	thought, rest := SplitMeowThinkText("<think_nya>喵~</think_nya>你好")
	if thought != "喵~" || rest != "你好" {
		t.Fatalf("thought=%q rest=%q", thought, rest)
	}
	thought, rest = SplitMeowThinkText("没有标签")
	if thought != "" || rest != "没有标签" {
		t.Fatalf("thought=%q rest=%q", thought, rest)
	}
}

func TestMeowThinkSplitOutPartsKeepsSignaturesAndCalls(t *testing.T) {
	s := NewMeowThinkSplitter()
	out := s.SplitOutParts([]OutPart{{Part: map[string]any{"text": "<think_nya>想</think_nya>答"}}})
	if len(out) != 2 || out[0].Part["thought"] != true || out[0].Part["text"] != "想" || out[1].Part["text"] != "答" {
		t.Fatalf("unexpected out parts: %#v", out)
	}
	signed := OutPart{Part: map[string]any{"text": "<think_nya>x</think_nya>"}, ThoughtSignature: "sig"}
	kept := NewMeowThinkSplitter().SplitOutParts([]OutPart{signed})
	if len(kept) != 1 || kept[0].Part["text"] != "<think_nya>x</think_nya>" {
		t.Fatalf("signed part must pass through: %#v", kept)
	}
}

func TestApplyMeowThinkOutputSplitsBufferedText(t *testing.T) {
	output := &domain.ModelOutput{Candidates: []domain.Candidate{{
		OrderedParts: []domain.ResponsePart{
			{Text: "<think_nya>猫神思考</think_nya>", TextPresent: true},
			{Text: "正式正文", TextPresent: true},
		},
	}}}
	ApplyMeowThinkOutput(output)
	parts := output.Candidates[0].OrderedParts
	if len(parts) != 2 || !parts[0].Thought || parts[0].Text != "猫神思考" || parts[1].Thought || parts[1].Text != "正式正文" {
		t.Fatalf("unexpected parts: %#v", parts)
	}
	if output.Candidates[0].Thinking != "猫神思考" || output.Candidates[0].Text != "正式正文" {
		t.Fatalf("aggregates: thinking=%q text=%q", output.Candidates[0].Thinking, output.Candidates[0].Text)
	}
}

func TestMeowWrapAnchorCarriesThinkTagInstruction(t *testing.T) {
	anchor := buildMeowTrailingAnchor(false, false)
	text, _ := anchor.Parts[0]["text"].(string)
	if !strings.Contains(text, "<think_nya>") || !strings.Contains(text, "</think_nya>") {
		t.Fatalf("anchor must request the think tag: %q", text)
	}
	if strings.Contains(text, "soliumbra_reply") {
		t.Fatalf("anchor must not mention the tool protocol: %q", text)
	}
}
