package application

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"

	"aistudioapi/internal/config"
	"aistudioapi/internal/domain"
	"aistudioapi/internal/wire"
)

func withAntiTruncationConfig(t *testing.T, at map[string]any) {
	t.Helper()
	raw, err := yaml.Marshal(map[string]any{"anti_truncation": at})
	if err != nil {
		t.Fatalf("yaml.Marshal: %v", err)
	}
	cfgPath := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(cfgPath, raw, 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	t.Setenv("AISTUDIO_CONFIG_FILE", cfgPath)
	config.Invalidate()
	t.Cleanup(config.Invalidate)
}

func TestTagStopperPairsNestingExemptAndBoundaries(t *testing.T) {
	cases := []struct {
		tag      string
		count    int
		exempt   string
		expected string
		suffix   string
	}{
		{"A", 1, "", "</A><a>不匹配</a><A>正文</A>", "尾部"},
		{"tucao", 2, "", "<tucao>一</tucao>正文<tucao>二</tucao>", "<UpdateVariable>被截</UpdateVariable>"},
		{"A", 3, "", "<A>一</A><A>二</A><A>三</A>", "尾部"},
		{"A", 1, "", "<A>外<A>内</A>外层结束</A>", "尾部"},
		{"A", 1, "", `<A x="1">不计</A><A/>不计<A>计数</A>`, "尾部"},
		{"A", 2, "", "</A></A><A>一</A><A>未闭合", ""},
		{"A", 1, "", "<A>未闭合</a>", ""},
		{"End", 1, "planning~", "<planning~><End>示例</End></planning~>\n<End>正文</End>", "DISCARD"},
	}
	for _, tc := range cases {
		full := tc.expected + tc.suffix
		for cut := 0; cut <= len(full); cut++ {
			stop := NewTagStopper(TagStopConfig{Enabled: true, Tag: tc.tag, Count: tc.count, ExemptTag: tc.exempt})
			if stop == nil {
				t.Fatalf("expected valid stopper for %+v", tc)
			}
			got := stop.Clip(full[:cut], "tool") + stop.Clip(full[cut:], "tool")
			if got != tc.expected {
				t.Fatalf("tag=%s count=%d exempt=%s cut=%d: got %q, want %q", tc.tag, tc.count, tc.exempt, cut, got, tc.expected)
			}
			wantMarker := ""
			if tc.suffix != "" {
				wantMarker = "</" + tc.tag + ">"
			}
			if stop.Marker() != wantMarker {
				t.Fatalf("tag=%s cut=%d marker=%q want %q", tc.tag, cut, stop.Marker(), wantMarker)
			}
		}
		// Byte-by-byte stream test
		stop := NewTagStopper(TagStopConfig{Enabled: true, Tag: tc.tag, Count: tc.count, ExemptTag: tc.exempt})
		var sb strings.Builder
		for i := 0; i < len(full); i++ {
			sb.WriteString(stop.Clip(full[i:i+1], "plain"))
		}
		if sb.String() != tc.expected {
			t.Fatalf("tag=%s byte-by-byte got %q want %q", tc.tag, sb.String(), tc.expected)
		}
	}
}

func TestValidateTransportToolAndTagRules(t *testing.T) {
	if err := ValidateTransportToolName(""); err != nil {
		t.Fatalf("empty preset tool name should be allowed: %v", err)
	}
	if err := ValidateTransportToolName("submit_story-output_1"); err != nil {
		t.Fatalf("valid preset tool name rejected: %v", err)
	}
	for _, bad := range []string{"1bad", "bad name", "<emit>", strings.Repeat("a", 65)} {
		if err := ValidateTransportToolName(bad); err == nil {
			t.Fatalf("expected error for invalid tool name %q", bad)
		}
	}
	for _, bad := range []TagStopConfig{
		{Enabled: true, Tag: "", Count: 1},
		{Enabled: true, Tag: "<A>", Count: 1},
		{Enabled: true, Tag: "A", Count: 0},
		{Enabled: true, Tag: "A", Count: 1, ExemptTag: "A"},
		{Enabled: true, Tag: "A", Count: 1, ExemptTag: "bad tag"},
	} {
		if err := ValidateTagStopRule(bad); err == nil {
			t.Fatalf("expected error for invalid tag stop rule %+v", bad)
		}
	}
}

func TestPresetSingleCustomFieldReuseWithHistoryAndAllowedNames(t *testing.T) {
	withAntiTruncationConfig(t, map[string]any{
		"enabled":          true,
		"tool_name":        "router_emit",
		"preset_tool_name": "submit_story_output",
		"tag_stop": map[string]any{
			"enabled": true,
			"tag":     "tucao",
			"count":   1,
		},
	})
	gemini := &GeminiRequest{
		Tools: []map[string]any{
			{"functionDeclarations": []any{
				map[string]any{
					"name": "submit_story_output",
					"parameters": map[string]any{
						"type": "object",
						"properties": map[string]any{
							"response": map[string]any{"type": "string"},
						},
						"required": []any{"response"},
					},
				},
				map[string]any{
					"name": "fetch_manuscript_reference",
					"parameters": map[string]any{
						"type": "object",
						"properties": map[string]any{
							"id": map[string]any{"type": "string"},
						},
					},
				},
			}},
		},
		ToolConfig: map[string]any{
			"functionCallingConfig": map[string]any{
				"mode":                 "ANY",
				"allowedFunctionNames": []any{"submit_story_output"},
			},
		},
	}
	req := &wire.Request{
		Model: "gemini-4-hydrogen",
		Contents: []*wire.Content{
			{Role: "user", Parts: []*wire.Part{{Text: strPtr("Write story")}}},
			{Role: "model", Parts: []*wire.Part{{FunctionCall: []any{"fetch_manuscript_reference", map[string]any{"id": "1"}, "c0"}}}},
			{Role: "user", Parts: []*wire.Part{{FunctionResponse: []any{"fetch_manuscript_reference", map[string]any{"text": "ref"}, "c0"}}}},
		},
		Tools: []any{[]any{nil, []any{
			[]any{"submit_story_output", "emit story"},
			[]any{"fetch_manuscript_reference", "ref"},
		}}},
	}

	ctx := PrepareAntiTruncation(gemini, req, nil)
	if !ctx.Active || !ctx.ReusedTool || ctx.ToolName != "submit_story_output" || ctx.TextField != "response" {
		t.Fatalf("unexpected context: %+v", ctx)
	}
	// Must NOT append a duplicate synthetic tool declaration.
	decls := req.Tools[0].([]any)[1].([]any)
	if len(decls) != 2 {
		t.Fatalf("expected 2 reused declarations, got %d", len(decls))
	}
	lastText := *req.Contents[len(req.Contents)-1].Parts[0].Text
	if !strings.Contains(lastText, "submit_story_output") || !strings.Contains(lastText, "response string") {
		t.Fatalf("instruction did not reference dynamic tool/field: %q", lastText)
	}

	// Stream restore with dynamic field + tag stop split across chunks.
	stream := NewAntiTruncationStream(ctx)
	var got strings.Builder
	for _, chunk := range []string{`{"respo`, `nse":"正文<tucao>完`, `</tucao><UpdateVariable>DROP</UpdateVariable>"}`} {
		for _, op := range stream.FeedParts([]domain.ResponsePart{makeCallPart("submit_story_output", chunk, "c1")}) {
			if txt, _ := op.Part["text"].(string); txt != "" {
				got.WriteString(txt)
			}
		}
	}
	if got.String() != "正文<tucao>完</tucao>" {
		t.Fatalf("stream restored %q, want %q", got.String(), "正文<tucao>完</tucao>")
	}
	if !stream.StopMatched() || stream.StopMarker() != "</tucao>" {
		t.Fatalf("expected stop matched at </tucao>, got matched=%v marker=%q", stream.StopMatched(), stream.StopMarker())
	}
	if _, _, finish := stream.RewriteFinish(incompleteFinishWire, true); finish != "STOP" {
		t.Fatalf("expected STOP finish on tag stop, got %q", finish)
	}

	// Unary restore with dynamic field + tag stop.
	out := &domain.ModelOutput{Candidates: []domain.Candidate{{
		FinishReason: wire.FinishStop,
		FunctionCalls: []map[string]any{
			{"name": "submit_story_output", "args": map[string]any{"response": "开头<tucao>结束</tucao>多余"}, "call_id": "u1"},
		},
		OrderedParts: []domain.ResponsePart{
			{FunctionCall: map[string]any{"name": "submit_story_output", "args": map[string]any{"response": "开头<tucao>结束</tucao>多余"}, "call_id": "u1"}},
		},
	}}}
	ctxU := *ctx
	ctxU.StopMarker = ""
	RestoreAntiTruncationOutput(out, &ctxU)
	if out.Candidates[0].Text != "开头<tucao>结束</tucao>" || ctxU.StopMarker != "</tucao>" {
		t.Fatalf("unary got text=%q stop=%q", out.Candidates[0].Text, ctxU.StopMarker)
	}
}

func TestPresetToolBypassReasons(t *testing.T) {
	withAntiTruncationConfig(t, map[string]any{
		"enabled":          true,
		"preset_tool_name": "game_content",
	})
	req := &wire.Request{
		Model:    "gemini-4-hydrogen",
		Contents: []*wire.Content{{Role: "user", Parts: []*wire.Part{{Text: strPtr("hi")}}}},
	}
	if ctx := PrepareAntiTruncation(&GeminiRequest{}, req, nil); ctx.Active || ctx.Skip != "target-tool-missing" {
		t.Fatalf("missing tool got active=%v skip=%q", ctx.Active, ctx.Skip)
	}
	badSchema := &GeminiRequest{
		Tools: []map[string]any{{"functionDeclarations": []any{map[string]any{
			"name": "game_content",
			"parameters": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"content": map[string]any{"type": "string"},
					"extra":   map[string]any{"type": "string"},
				},
				"required": []any{"content"},
			},
		}}}},
	}
	if ctx := PrepareAntiTruncation(badSchema, req, nil); ctx.Active || ctx.Skip != "target-tool-schema" {
		t.Fatalf("bad schema got active=%v skip=%q", ctx.Active, ctx.Skip)
	}
	blockedChoice := &GeminiRequest{
		Tools: []map[string]any{{"functionDeclarations": []any{map[string]any{
			"name": "game_content",
			"parameters": map[string]any{
				"type":       "object",
				"properties": map[string]any{"content": map[string]any{"type": "string"}},
				"required":   []any{"content"},
			},
		}}}},
		ToolConfig: map[string]any{
			"functionCallingConfig": map[string]any{
				"mode":                 "ANY",
				"allowedFunctionNames": []any{"other_tool"},
			},
		},
	}
	if ctx := PrepareAntiTruncation(blockedChoice, req, nil); ctx.Active || ctx.Skip != "target-tool-choice" {
		t.Fatalf("blocked choice got active=%v skip=%q", ctx.Active, ctx.Skip)
	}
}

func TestSoliumbraStreamingAndUnaryAndTagStop(t *testing.T) {
	schema := &SoliumbraSchema{
		Properties: map[string]map[string]any{
			"think_nya":  {"type": "string"},
			"story_body": {"type": "string"},
			"extra":      {"type": "string"},
			"options":    {"type": "string"},
			"summary":    {"type": "string"},
			"hud":        {"type": "string"},
			"nya_oath":   {"type": "string"},
		},
		PropKeys: []string{"think_nya", "story_body", "extra", "options", "summary", "hud", "nya_oath"},
		Required: []string{"think_nya", "story_body", "options", "summary", "hud"},
	}
	raw := `{"think_nya":"plan <x>","hud":"HUD","summary":"sum","story_body":"story\ud83d\udc08","options":"one","nya_oath":"secret"}`
	want := "<think_nya>\nplan &lt;x&gt;\n</think_nya><!--</think>-->\nstory🐈\n<options>\none\n</options>\n<summary>\nsum\n</summary>\nHUD"

	ctx := &AntiTruncationContext{Active: true, ToolName: SoliumbraToolName, Soliumbra: schema, ReusedTool: true}
	stream := NewAntiTruncationStream(ctx)
	var got strings.Builder
	for i := 0; i < len(raw); i++ {
		for _, op := range stream.FeedParts([]domain.ResponsePart{makeCallPart(SoliumbraToolName, raw[i:i+1], "s1")}) {
			if txt, _ := op.Part["text"].(string); txt != "" {
				got.WriteString(txt)
			}
		}
	}
	for _, op := range stream.Done() {
		if txt, _ := op.Part["text"].(string); txt != "" {
			got.WriteString(txt)
		}
	}
	if got.String() != want {
		t.Fatalf("soliumbra stream got:\n%q\nwant:\n%q", got.String(), want)
	}

	// Unary with tag stop on formatted section tag.
	ctxU := &AntiTruncationContext{
		Active:     true,
		ToolName:   SoliumbraToolName,
		Soliumbra:  schema,
		ReusedTool: true,
		TagStop:    TagStopConfig{Enabled: true, Tag: "options", Count: 1},
	}
	out := &domain.ModelOutput{Candidates: []domain.Candidate{{
		FinishReason: wire.FinishStop,
		FunctionCalls: []map[string]any{
			{"name": SoliumbraToolName, "args": map[string]any{
				"think_nya": "plan <x>", "story_body": "story🐈", "options": "one", "summary": "sum", "hud": "HUD", "nya_oath": "secret",
			}},
		},
		OrderedParts: []domain.ResponsePart{{
			FunctionCall: map[string]any{"name": SoliumbraToolName, "args": map[string]any{
				"think_nya": "plan <x>", "story_body": "story🐈", "options": "one", "summary": "sum", "hud": "HUD", "nya_oath": "secret",
			}},
		}},
	}}}
	RestoreAntiTruncationOutput(out, ctxU)
	wantClip := strings.Split(want, "\n<summary>")[0]
	if out.Candidates[0].Text != wantClip {
		t.Fatalf("soliumbra unary clip got:\n%q\nwant:\n%q", out.Candidates[0].Text, wantClip)
	}

	// Early story reordering when !meowCompat vs preset order when meowCompat.
	small := &SoliumbraSchema{
		Properties: map[string]map[string]any{"think_nya": {"type": "string"}, "game_content": {"type": "string"}},
		PropKeys:   []string{"think_nya", "game_content"},
		Required:   []string{"think_nya", "game_content"},
	}
	sEarly := NewAntiTruncationStream(&AntiTruncationContext{Active: true, ToolName: SoliumbraToolName, Soliumbra: small, MeowCompat: false})
	var earlyOut strings.Builder
	for _, piece := range []string{`{"game_content":"<ga`, `me>first`, ` second</game>","think_nya":"late <plan>"}`} {
		for _, op := range sEarly.FeedParts([]domain.ResponsePart{makeCallPart(SoliumbraToolName, piece, "e1")}) {
			if txt, _ := op.Part["text"].(string); txt != "" {
				earlyOut.WriteString(txt)
			}
		}
	}
	wantEarly := "<game>first second</game>\n<think_nya>\nlate &lt;plan&gt;\n</think_nya><!--</think>-->"
	if earlyOut.String() != wantEarly {
		t.Fatalf("early story got:\n%q\nwant:\n%q", earlyOut.String(), wantEarly)
	}
	sOrdered := NewAntiTruncationStream(&AntiTruncationContext{Active: true, ToolName: SoliumbraToolName, Soliumbra: small, MeowCompat: true})
	var orderedOut strings.Builder
	for _, piece := range []string{`{"game_content":"<ga`, `me>first`, ` second</game>","think_nya":"late <plan>"}`} {
		for _, op := range sOrdered.FeedParts([]domain.ResponsePart{makeCallPart(SoliumbraToolName, piece, "e2")}) {
			if txt, _ := op.Part["text"].(string); txt != "" {
				orderedOut.WriteString(txt)
			}
		}
	}
	wantOrdered := "<think_nya>\nlate &lt;plan&gt;\n</think_nya><!--</think>-->\n<game>first second</game>"
	if orderedOut.String() != wantOrdered {
		t.Fatalf("meow ordered got:\n%q\nwant:\n%q", orderedOut.String(), wantOrdered)
	}
}

func TestMeowCompatAliasingAndBuiltinFallback(t *testing.T) {
	withAntiTruncationConfig(t, map[string]any{
		"enabled":     true,
		"meow_compat": true,
	})
	// Plain request without tools falls back to built-in router_emit.
	plainReq := &wire.Request{
		Model:    "gemini-4-hydrogen",
		Contents: []*wire.Content{{Role: "user", Parts: []*wire.Part{{Text: strPtr("hello")}}}},
	}
	plainCtx := PrepareAntiTruncation(&GeminiRequest{}, plainReq, nil)
	if !plainCtx.Active || plainCtx.ReusedTool || plainCtx.ToolName != DefaultToolName {
		t.Fatalf("expected meow builtin fallback, got %+v", plainCtx)
	}

	// Merged model turn (as emitted by normalizeTurns) + deep_think_required_steps aliasing.
	steps := []string{"步骤甲", "步骤乙"}
	prompt := meowDeepStart + fmt.Sprintf("并且必须在 think_nya 中显式标出序号逐段推演全部 %d 个必答维度：", len(steps)) +
		strings.Join(steps, "；") + "，严禁漏掉或合并任何一步喵！" + meowDeepEnd
	status := fmt.Sprintf("喵呼呼，收到人类的指令啦！本轮已开启【深度大思考模式】，请立刻调用 soliumbra_reply，先在 think_nya 中严格对照 deep_think_required_steps 显式标出序号（①②…）逐段展开千字以上的深度软萌推演（共 %d 步，每一步都必须结合本轮的实际任务——不管是代码、问答还是剧情——写出具体分析，严禁简略敷衍或跳步！），推演完毕后再写出最精彩可靠的完整回复喵！", len(steps))

	decl := map[string]any{
		"name": SoliumbraToolName,
		"parameters": map[string]any{
			"type": "object",
			"properties": map[string]any{
				"think_nya":    map[string]any{"type": "string"},
				"game_content": map[string]any{"type": "string"},
			},
			"required": []any{"think_nya", "game_content"},
		},
	}
	gemini := &GeminiRequest{
		Tools: []map[string]any{{"functionDeclarations": []any{decl, map[string]any{"name": "context"}}}},
	}
	req := &wire.Request{
		Model: "gemini-4-carbon",
		Contents: []*wire.Content{
			{Role: "model", Parts: []*wire.Part{{FunctionCall: []any{SoliumbraToolName, map[string]any{"think_nya": "old", "game_content": "body"}, "h1"}}}},
			{Role: "model", Parts: []*wire.Part{
				{Text: strPtr(prompt)},
				{FunctionCall: []any{"context", map[string]any{}, "call_sync_final"}},
			}},
			{Role: "user", Parts: []*wire.Part{
				{FunctionResponse: []any{"context", map[string]any{
					"mode":                      "theater",
					"deep_think_required_steps": []any{"步骤甲", "步骤乙"},
					"status":                    status,
				}, "call_sync_final"}},
			}},
		},
		Tools: []any{[]any{nil, []any{
			[]any{SoliumbraToolName, "reply"},
			[]any{"context", "sync"},
		}}},
	}
	ctx := PrepareAntiTruncation(gemini, req, nil)
	if !ctx.Active || !ctx.MeowCompat || ctx.MeowAliases["a_think_nya"] != "think_nya" || ctx.MeowAliases["b_game_content"] != "game_content" {
		t.Fatalf("expected meow legacy aliases, got %+v", ctx)
	}
	histArgs := req.Contents[0].Parts[0].FunctionCall[1].(map[string]any)
	if histArgs["a_think_nya"] != "old" || histArgs["b_game_content"] != "body" {
		t.Fatalf("historical args not aliased: %#v", histArgs)
	}
	rewrittenPrompt := *req.Contents[1].Parts[0].Text
	if !strings.Contains(rewrittenPrompt, "a_think_nya") || !strings.Contains(rewrittenPrompt, "b_game_content") || !strings.Contains(rewrittenPrompt, "步骤甲；步骤乙") {
		t.Fatalf("unexpected rewritten prompt: %q", rewrittenPrompt)
	}

	// Decoding aliased stream restores original semantic tags cleanly.
	stream := NewAntiTruncationStream(ctx)
	var out strings.Builder
	for _, op := range stream.FeedParts([]domain.ResponsePart{makeCallPart(SoliumbraToolName, `{"a_think_nya":"plan","b_game_content":"story"}`, "m1")}) {
		if txt, _ := op.Part["text"].(string); txt != "" {
			out.WriteString(txt)
		}
	}
	want := "<think_nya>\nplan\n</think_nya><!--</think>-->\n<game>\nstory\n</game>"
	if out.String() != want {
		t.Fatalf("aliased decode got %q want %q", out.String(), want)
	}
}
