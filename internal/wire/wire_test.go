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
	if len(out.Candidates) != 1 {
		t.Fatalf("unexpected candidate count: %d", len(out.Candidates))
	}
	candidate := &out.Candidates[0]
	if candidate.Text != "你好！有什么我可以帮你的吗？" {
		t.Fatalf("unexpected text: %q", candidate.Text)
	}
	if len(candidate.OrderedParts) != 10 {
		t.Fatalf("unexpected part count: %d", len(candidate.OrderedParts))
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

func TestBuildRequestGenerationAliasesAndUnknownKeys(t *testing.T) {
	for _, key := range []string{"image_output_mode", "response_modalities"} {
		req, err := BuildRequest(BuildRequestParams{
			Model: "gemini-test", SafetySettings: []any{[]any{nil, nil, 7, 1}},
			GenerationConfigOverrides: map[string]any{
				key: []any{2, 1}, "thinking_config": []any{1, 0},
				"safety_settings": []any{"ignored"}, "thinkingConfig": []any{0},
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		gc := req.GenerationConfig
		if gc.Get(0) != nil || gc.GetAttr("safety_settings") != nil || gc.GetAttr("thinkingConfig") != nil ||
			CompactJSON(req.SafetySettings) != "[[null,null,7,1]]" {
			t.Fatalf("unknown generation key changed request: %s", Encode(req))
		}
		if CompactJSON(gc.Get(GCThinkingConfig)) != "[1,0]" ||
			CompactJSON(gc.GetAttr("image_output_mode")) != "[2,1]" ||
			CompactJSON(gc.GetAttr("response_modalities")) != "[2,1]" {
			t.Fatalf("lost generation settings for %s: %s", key, Encode(req))
		}
		gc.SetAttr("image_output_mode", []any(nil))
		if gc.GetAttr("response_modalities") != nil || gc.Get(GCThinkingConfig) == nil {
			t.Fatalf("cleared wrong slot: %#v", gc.Values)
		}
	}
}

func TestDecodePartStandaloneRows(t *testing.T) {
	for _, row := range [][]any{
		{nil, ""},
		{nil, "正文\n🙂"},
		{nil, nil, []any{"text/plain", "YWJj", nil, nil, nil, "资料.txt"}},
		{nil, nil, nil, nil, nil, []any{"files/example"}},
	} {
		part := DecodePart(row)
		if got, want := CompactJSON(part.ToWire()), CompactJSON(row); got != want {
			t.Errorf("standalone part round trip: got %s, want %s", got, want)
		}
	}
}

func TestEncodePreservesRawExtensionWithoutMutatingInput(t *testing.T) {
	raw := make([]any, IdxRequestContext+2)
	raw[IdxModel] = "old"
	raw[IdxTools] = "stale"
	raw[IdxRequestContext+1] = []any{"extension", 0}
	req := &Request{Model: "fixture", RawBody: raw}
	before := CompactJSON(raw)
	want := `["models/fixture",[],null,null,null,null,null,null,null,null,null,null,null,null,["extension",0]]`
	if got := Encode(req); got != want {
		t.Fatalf("encoded request: got %s, want %s", got, want)
	}
	if CompactJSON(raw) != before {
		t.Fatal("Encode modified the caller's raw slots")
	}
}
