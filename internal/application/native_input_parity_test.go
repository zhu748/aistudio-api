package application

import (
	"reflect"
	"strings"
	"testing"

	"aistudioapi/internal/config"
	"aistudioapi/internal/wire"
)

func TestNativeInputOptionPrecedence(t *testing.T) {
	const prompt = `"contents":[{"parts":[{"text":"ok","videoMetadata":{},"media_resolution":{"level":"MEDIA_RESOLUTION_UNSPECIFIED"},"toolCall":{"id":"","toolType":"TOOL_TYPE_UNSPECIFIED"}}]}]`
	for _, tt := range []struct{ fields, err string }{
		{`"generationConfig":{"candidateCount":1,"candidate_count":2,"responseJsonSchema":null,"response_json_schema":{}}`, ""},
		{`"generationConfig":{"candidate_count":2.0,"response_json_schema":[]}`, ""},
		{`"cachedContent":null,"cached_content":"privateFixture"`, ""},
		{`"cachedContent":"  "`, ""},
		{`"generationConfig":{"responseSchema":[3],"responseJsonSchema":{}}`, ""},
		{`"generationConfig":{"responseSchema":{},"responseJsonSchema":false}`, ""},
		{`"generationConfig":{"candidateCount":3}`, "candidateCount"},
		{`"generationConfig":{"response_json_schema":false}`, "responseJsonSchema"},
		{`"system_instruction":{"parts":[{"video_metadata":{"end_offset":"2s"}}]}`, "system_instruction.parts[0].video_metadata.end_offset"},
		{`"cached_content":"privateFixture"`, "cached_content"},
		{`"toolConfig":{"includeServerSideToolInvocations":false,"include_server_side_tool_invocations":true}`, ""},
	} {
		r, err := ParseGeminiRequest("local", []byte("{"+prompt+","+tt.fields+"}"))
		if tt.err == "" && err != nil || tt.err != "" && (err == nil || !strings.Contains(err.Error(), tt.err) || strings.Contains(err.Error(), "privateFixture")) {
			t.Errorf("%s: wrong error %v", tt.fields, err)
		}
		if strings.Contains(tt.fields, "[3]") && err == nil {
			if got := wire.CompactJSON(generationOverrides(r)["response_schema"]); got != "[3]" {
				t.Errorf("pre-encoded Gemini schema lost: %s", got)
			}
		}
	}
	_, err := ParseGeminiRequest("local", []byte(`{"generateContentRequest":{`+prompt+`}}`))
	if err == nil {
		t.Fatal("count-only envelope accepted for generation")
	}
}

func TestNativeResultAttachmentFilenameAliases(t *testing.T) {
	const body = `{"contents":[{"parts":[{"inlineData":{"mimeType":"image/png","data":"eA==","displayName":"ignore.png"}},{"functionResponse":{"name":"f","response":{},"parts":[{"inlineData":{"mimeType":"image/png","data":"eA==","displayName":"first.png"}},{"inline_data":{"mime_type":"image/png","data":"eQ==","file_name":"chosen.png","display_name":"ignored.png"}}]}}]}]}`
	req, err := ParseGeminiRequest("local", []byte(body))
	if err != nil {
		t.Fatal(err)
	}
	parts := req.Contents[0].Parts
	for _, entry := range []struct {
		idx  int
		name string
	}{{0, ""}, {2, "first.png"}, {3, "chosen.png"}} {
		p := convertPart(parts[entry.idx])
		var actual string
		if p.InlineFilename != nil {
			actual = *p.InlineFilename
		}
		if entry.name != actual {
			t.Errorf("part %d: filename %q; want %q", entry.idx, actual, entry.name)
		}
	}
}

func TestNativeVariantsRequireExplicitOptIn(t *testing.T) {
	data := map[string]any{"anti_truncation": map[string]any{"model_variants": map[string]any{"models": []any{"local"}}}}
	settings := AntiTruncationSettingsFrom(config.Snapshot{Document: data})
	if settings.Variants || len(selectedVariantModels(&settings)) != 0 {
		t.Fatal("listing a model implicitly enabled anti-truncation")
	}
	t.Setenv("AISTUDIO_ANTI_TRUNCATION", "typo")
	data["anti_truncation"].(map[string]any)["enabled"] = true
	if AntiTruncationSettingsFrom(config.Snapshot{Document: data}).Enabled {
		t.Fatal("invalid environment override enabled anti-truncation")
	}
}

func TestNativeToolSelectionParity(t *testing.T) {
	long := "calendar_" + strings.Repeat("meeting_reminder_", 5)
	short := wire.WireFunctionName(long)
	const base = `"contents":[{"parts":[{"text":"ok"}]}]`
	type row struct {
		tools, mode, allow string
		wantErr, wantDecl  string
	}
	for _, tt := range []row{
		{`[{"functionDeclaration":{"name":"f","response":{"type":"OBJECT"}}}]`, "AUTO", "[]", "functionDeclarations[0].response", ""},
		{`[{"function_declarations":[{"name":"f","response_json_schema":false}]}]`, "AUTO", "[]", "response_json_schema", ""},
		{`[{"functionDeclarations":[{"name":"f","response":{"other":true}}]}]`, "AUTO", "[]", "", "f"},
		{`[{"functionDeclarations":{"name":"f"},"function_declaration":{"name":"ignore"}}]`, "AUTO", "[]", "", "f"},
		{`[{"functionDeclarations":[{"name":"` + long + `"}]}]`, "AUTO", `["` + short + `"]`, "", ""},
		{`[{"functionDeclarations":[{"name":"` + long + `"},{"name":"f","responseJsonSchema":false}]}]`, "AUTO", `["` + long + `"]`, "", short},
		{`[{"functionDeclarations":[{"name":"` + long + `"},{"name":"` + short + `"}]}]`, "AUTO", `["` + long + `","` + short + `"]`, "same wire name", ""},
		{`[{"fileSearch":{"fileSearchStoreNames":["privateFixture"]}}]`, "AUTO", "[]", "tools[0].fileSearch.fileSearchStoreNames", ""},
		{`[{"fileSearch":{}},{"functionDeclaration":{"name":"f"}}]`, "AUTO", "[]", "", "f"},
		{`[{"fileSearch":{"fileSearchStoreNames":["privateFixture"]}},{"functionDeclarations":[{"name":"f","responseJsonSchema":false}]}]`, " none ", "[]", "", ""},
	} {
		body := "{" + base + `,"tools":` + tt.tools + `,"toolConfig":{"functionCallingConfig":{"mode":"` + tt.mode + `","allowedFunctionNames":` + tt.allow + `}}}`
		req, err := ParseGeminiRequest("local", []byte(body))
		var declNames []string
		if err == nil {
			var w *wire.Request
			w, _, _, err = BuildWireRequest(req)
			if err == nil {
				for _, item := range w.Tools {
					for _, decl := range asList(wire.GetAt(asList(item), 1)) {
						declNames = append(declNames, asString(wire.GetAt(asList(decl), 0)))
					}
				}
			}
		}
		if tt.wantErr != "" {
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) || strings.Contains(err.Error(), "privateFixture") {
				t.Errorf("%s: wrong error %v", tt.tools, err)
			}
		} else if err != nil || strings.Join(declNames, ",") != tt.wantDecl {
			t.Errorf("%s: got %v, %v; want %q", tt.tools, declNames, err, tt.wantDecl)
		}
	}
}

func TestNativeModelGenerationLimitsNotAppliedToCount(t *testing.T) {
	const prompt = `"contents":[{"parts":[{"text":"ok"}]}]`
	for _, tt := range []struct{ cfg, reason string }{
		{`{"maxOutputTokens":0}`, "maxOutputTokens"},
		{`{"max_output_tokens":65537}`, "maxOutputTokens"},
		{`{"thinkingConfig":{"thinkingLevel":"MINIMAL"}}`, "MINIMAL"},
		{`{"thinking_config":{"thinking_level":"off"}}`, "disabled"},
		{`{"thinking_config":{"thinking_budget":0}}`, "thinkingBudget"},
		{`{"thinkingConfig":[0,null,null,3]}`, "mode"},
		{`{"maxOutputTokens":65536,"thinking_config":{"thinking_level":"3","includeThoughts":false}}`, ""},
	} {
		body := "{" + prompt + `,"generationConfig":` + tt.cfg + "}"
		req, err := ParseGeminiRequest("models/gemini-4-local", []byte(body))
		if tt.reason == "" && err != nil || tt.reason != "" && (err == nil || !strings.Contains(err.Error(), tt.reason)) {
			t.Errorf("%s: %v", tt.cfg, err)
		}
		if tt.reason == "" && err == nil {
			if got := wire.CompactJSON(generationOverrides(req)["thinking_config"]); got != "[1,null,null,3]" {
				t.Errorf("valid explicit level changed mode: %s", got)
			}
		}
		if _, err := ParseGeminiCountRequest("models/gemini-4-local", []byte(`{"generateContentRequest":`+body+`}`)); err != nil {
			t.Fatalf("count validated unused settings %s: %v", tt.cfg, err)
		}
	}
}

func TestNativeHistoryRunsForGenerationAndCount(t *testing.T) {
	const body = `{
		"systemInstruction":{"parts":[{"text":"system"}]},
		"contents":[
			{"parts":[{"text":"one"}]},
			{"role":"user","parts":[{"text":""}]},
			{"role":"model","parts":[{"text":""}]},
			{"role":"user","parts":[{"text":""},{"text":"two"}]},
			{"parts":[{"text":"three"}]},
			{"role":"model","parts":[{"text":"look up"}]},
			{"role":"model","parts":[{"functionCall":{"name":"lookup","args":{},"id":"a"}}]},
			{"parts":[{"functionResponse":{"name":"lookup","response":{"ok":true},"id":"a"}}]},
			{"parts":[{"text":"continue"}]},
			{"role":"model","parts":[{"text":"start "}]},
			{"role":"model","parts":[{"text":"here"}]}
		]}`
	for _, model := range []string{"gemini-3.1-pro-preview", "gemini-2.5-flash"} {
		t.Run(model, func(t *testing.T) {
			req, err := ParseGeminiRequest(model, []byte(body))
			if err != nil {
				t.Fatal(err)
			}
			before := wire.CompactJSON(req)
			generated, _, _, err := BuildWireRequest(req)
			if err != nil {
				t.Fatal(err)
			}
			countReq, err := ParseGeminiCountRequest(model, []byte(`{"generateContentRequest":`+body+`}`))
			if err != nil {
				t.Fatal(err)
			}
			beforeCount := wire.CompactJSON(countReq)
			counted, err := countContents(model, countReq)
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(counted, append([]*wire.Content{generated.SystemInstruction}, generated.Contents...)) {
				t.Fatal("counted turns differ from the system instruction and generation history")
			}
			if before != wire.CompactJSON(req) || beforeCount != wire.CompactJSON(countReq) {
				t.Fatal("conversion changed the input history")
			}
			txt := func(text string) *wire.Part { return &wire.Part{Text: &text} }
			want := []*wire.Content{
				{Role: "user", Parts: []*wire.Part{txt("system")}},
				{Role: "user", Parts: []*wire.Part{txt("one"), txt(""), txt("two"), txt("three")}},
				{Role: "model", Parts: []*wire.Part{txt("look up"), {FunctionCall: []any{"lookup", map[string]any{}, "a"}}}},
				{Role: "user", Parts: []*wire.Part{{FunctionResponse: []any{"lookup", map[string]any{"ok": true}, "a"}}, txt("continue")}},
			}
			if model == "gemini-3.1-pro-preview" {
				want = append(want, &wire.Content{Role: "model", Parts: []*wire.Part{txt("start "), txt("here")}})
			} else {
				want[0].Parts = append(want[0].Parts, txt("\n"+continuationPrompt+"\nstart here"))
			}
			if !reflect.DeepEqual(counted, want) {
				t.Fatalf("history order or boundaries changed: %s", wire.CompactJSON(counted))
			}
		})
	}
}
