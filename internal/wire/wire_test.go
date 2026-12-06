package wire

import (
	"os"
	"testing"
)

func TestPartToWireText(t *testing.T) {
	text := "hello"
	got := (&Part{Text: &text}).ToWire()
	if CompactJSON(got) != `[null,"hello"]` {
		t.Fatalf("unexpected text wire: %s", CompactJSON(got))
	}
}

func TestPartToWireThoughtAndSignature(t *testing.T) {
	text := "thinking"
	got := (&Part{Text: &text, Thought: true, ThoughtSignature: SkipThoughtSignature}).ToWire()
	want := `[null,"thinking",null,null,null,null,null,null,null,null,null,null,1,null,"skip_thought_signature_validator"]`
	if CompactJSON(got) != want {
		t.Fatalf("got %s want %s", CompactJSON(got), want)
	}
}

func TestPartToWireFunctionCall(t *testing.T) {
	got := (&Part{FunctionCall: []any{"do_thing", map[string]any{"x": 1}, "call_1"}}).ToWire()
	decoded := CompactJSON(got)
	if decoded != `[null,null,null,null,null,null,null,null,null,null,["do_thing",[[["x",[null,1]]]],"call_1"]]` {
		t.Fatalf("unexpected call wire: %s", decoded)
	}
}

func TestBuildRequestMatchesPython(t *testing.T) {
	temp, topP, topK, maxTokens := 0.7, 0.9, 10, 100
	req, err := BuildRequest(BuildRequestParams{
		Model: "gemini-3.7-flash", Prompt: strp("hello world"),
		Temperature: &temp, TopP: &topP, TopK: &topK, MaxTokens: &maxTokens,
		Tools:          []any{[]any{[]any{}}},
		SafetySettings: []any{[]any{nil, nil, 7, 1}},
		GenerationConfigOverrides: map[string]any{
			"stop_sequences":  []any{"STOP"},
			"thinking_config": []any{1, nil, nil, 2},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	got := Encode(req)
	want := `["models/gemini-3.7-flash",[[[[null,"hello world"]],"user"]],[[null,null,7,1]],[null,["STOP"],null,100,0.7,0.9,10,null,null,null,null,null,null,1,null,null,[1,null,null,2]],null,null,[[[]]]]`
	if got != want {
		t.Fatalf("wire mismatch\n got=%s\nwant=%s", got, want)
	}
}

func TestParseTextOutputFixture(t *testing.T) {
	data, err := os.ReadFile("testdata/test_output.json")
	if err != nil {
		t.Fatal(err)
	}
	out, err := ParseTextOutput(string(data))
	if err != nil {
		t.Fatal(err)
	}
	if out.Text() != "你好！有什么我可以帮你的吗？" {
		t.Fatalf("unexpected text: %q", out.Text())
	}
	if len(out.Candidates) != 1 || len(out.Candidates[0].OrderedParts) != 10 {
		t.Fatalf("unexpected candidates/parts: %d/%d", len(out.Candidates), len(out.Candidates[0].OrderedParts))
	}
	if out.Usage["prompt_tokens"] != 5 || out.Usage["completion_tokens"] != 161 {
		t.Fatalf("unexpected usage: %#v", out.Usage)
	}
}

func TestNormalizeInlineBase64(t *testing.T) {
	if got := NormalizeInlineBase64("-_//"); got != "-_//" {
		t.Fatalf("urlsafe translation failed: %q", got)
	}
}

func strp(s string) *string { return &s }
