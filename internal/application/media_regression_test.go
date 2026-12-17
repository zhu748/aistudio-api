package application

import (
	"context"
	"errors"
	"testing"

	"aistudioapi/internal/domain"
)

func TestMalformedInlineMediaFailsBeforeUpstream(t *testing.T) {
	svc := &Service{}
	ctx := context.Background()
	tests := []struct {
		name string
		run  func(*testing.T) error
	}{
		{"Gemini inline data", func(t *testing.T) error {
			_, err := ParseGeminiRequest("gemini-fixture", []byte(`{"contents":[{"parts":[{"inlineData":{"mimeType":"image/png","data":"not!base64"}}]}]}`))
			return err
		}},
		{"Gemini inline data type", func(t *testing.T) error {
			_, err := ParseGeminiRequest("gemini-fixture", []byte(`{"contents":[{"parts":[{"inlineData":{"mimeType":"image/png","data":1234}}]}]}`))
			return err
		}},
		{"OpenAI image data URL", func(t *testing.T) error {
			_, _, err := svc.OpenAIRequestFromObject(ctx, mustCompatObject(t, []byte(`{"model":"gemini-fixture","messages":[{"role":"user","content":[{"type":"image_url","image_url":{"url":"data:image/png;base64,not!base64"}}]}]}`)))
			return err
		}},
		{"Claude image without data", func(t *testing.T) error {
			_, _, err := svc.ClaudeRequestFromObject(ctx, mustCompatObject(t, []byte(`{"model":"gemini-fixture","messages":[{"role":"user","content":[{"type":"image","source":{"type":"base64","media_type":"image/png"}}]}]}`)))
			return err
		}},
		{"Responses file without data", func(t *testing.T) error {
			_, _, err := svc.ResponsesRequestFromObject(ctx, mustCompatObject(t, []byte(`{"model":"gemini-fixture","input":[{"role":"user","content":[{"type":"input_file","filename":"fixture.pdf"}]}]}`)))
			return err
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := tt.run(t)
			var typed *domain.Error
			if !errors.As(err, &typed) || typed.Status != 400 {
				t.Fatalf("expected a client request error, got %v", err)
			}
		})
	}
}

func TestMediaCanonicalizationAndMIME(t *testing.T) {
	mimeType, data, err := ParseDataURL("DATA:image/png;name=fixture;base64, _w ")
	if err != nil || mimeType != "image/png" || data != "/w==" {
		t.Fatalf("canonical data URL = %q %q, err=%v", mimeType, data, err)
	}
	mimeType, data, err = inlineFileDataToMedia("JVBERi0xLjQ", "")
	if err != nil || mimeType != "application/pdf" || data != "JVBERi0xLjQ=" {
		t.Fatalf("sniffed file = %q %q, err=%v", mimeType, data, err)
	}
	part, err := audioInputPart(map[string]any{"format": "MP3", "data": "QUJD"})
	if err != nil || pickString(pickMap(part, "inlineData"), "mimeType") != "audio/mpeg" {
		t.Fatalf("MP3 part = %#v, err=%v", part, err)
	}
}

func TestResponsesReplaysCompletedToolsAndTheirInlineAttachments(t *testing.T) {
	body := []byte(`{"model":"gemini-fixture","input":[
		{"type":"function_call","call_id":"draft","name":"unfinished","status":"in_progress","arguments":"{}"},
		{"type":"function_call_output","call_id":"draft","output":"not part of the history"},
		{"type":"function_call","call_id":"real","name":"lookup","status":"incomplete","arguments":"{"},
		{"type":"function_call","call_id":"real","name":"lookup","status":"completed","arguments":"{}"},
		{"type":"function_call","call_id":"second","name":"other","arguments":"{}"},
		{"type":"function_call_output","call_id":"real","status":"in_progress","output":"temporary"},
		{"type":"function_call_output","call_id":"real","output":[
			{"type":"input_text","text":"found"},
			{"type":"input_image","image_url":"data:image/png;base64,QUJD"}
		]},
		{"type":"function_call_output","call_id":"second","output":"also found"}
	]}`)
	req, _, err := (&Service{}).ResponsesRequestFromObject(context.Background(), mustCompatObject(t, body))
	if err != nil {
		t.Fatal(err)
	}
	if len(req.Contents) != 2 || len(req.Contents[0].Parts) != 2 || len(req.Contents[1].Parts) != 3 {
		t.Fatalf("expected one tool call turn and one result turn, got %#v", req.Contents)
	}
	parts := req.Contents[1].Parts
	if pickString(pickMap(parts[0], "functionResponse"), "id") != "real" ||
		pickString(pickMap(parts[0], "functionResponse"), "name") != "lookup" ||
		pickString(pickMap(parts[1], "inlineData"), "data") != "QUJD" ||
		pickString(pickMap(parts[2], "functionResponse"), "id") != "second" {
		t.Fatalf("tool media or call ownership changed: %#v", parts)
	}
	if got := pickString(pickMap(pickMap(parts[0], "functionResponse"), "response"), "result"); got != "found" {
		t.Fatalf("expected the completed tool output, got %q", got)
	}
}

func TestGeminiToolAttachmentsRemainInTheirResultTurn(t *testing.T) {
	req, err := ParseGeminiRequest("gemini-fixture", []byte(`{"contents":[{"role":"user","parts":[{
		"thoughtSignature":"SGVsbG8sIHNpZ25hdHVyZQ==",
		"functionResponse":{"id":"result_1","name":"lookup","response":{"result":"found"},"parts":[
			{"inlineData":{"mimeType":"image/png","data":"QUJD"}},{"text":"caption"}
		]}
	}]}]}`))
	if err != nil {
		t.Fatal(err)
	}
	parts := req.Contents[0].Parts
	if len(parts) != 3 || pickString(pickMap(parts[0], "functionResponse"), "id") != "result_1" ||
		pickString(parts[0], "thoughtSignature") != "" || pickString(pickMap(parts[1], "inlineData"), "data") != "QUJD" ||
		pickString(parts[2], "text") != "caption" {
		t.Fatalf("malformed flattened tool result: %#v", parts)
	}
}

func TestClaudeToolResultImageFollowsItsResult(t *testing.T) {
	ctx := context.Background()
	body := []byte(`{"model":"gemini-fixture","messages":[
		{"role":"assistant","content":[{"type":"tool_use","id":"lookup_1","name":"lookup","input":{}}]},
		{"role":"user","content":[{"type":"tool_result","tool_use_id":"lookup_1","content":[
			{"type":"image","source":{"type":"base64","media_type":"image/png","data":"QUJD"}}
		]}]}
	]}`)
	request, _, err := (&Service{}).ClaudeRequestFromObject(ctx, mustCompatObject(t, body))
	if err != nil {
		t.Fatal(err)
	}
	parts := request.Contents[1].Parts
	if len(parts) != 2 || pickString(pickMap(parts[0], "functionResponse"), "id") != "lookup_1" ||
		pickString(pickMap(parts[1], "inlineData"), "data") != "QUJD" {
		t.Fatalf("tool result lost its attachment or order: %#v", parts)
	}
}

func TestResponsesUsagePreservesUpstreamTotal(t *testing.T) {
	usage := responsesUsageFromGemini(map[string]any{
		"promptTokenCount": 10, "candidatesTokenCount": 3, "thoughtsTokenCount": 4, "totalTokenCount": 23,
	})
	if usage["input_tokens"] != 10 || usage["output_tokens"] != 7 || usage["total_tokens"] != 23 {
		t.Fatalf("unexpected usage: %v", usage)
	}
}

func TestResponsesToolResultAcceptsInlineFileData(t *testing.T) {
	body := []byte(`{"model":"gemini-fixture","input":[
		{"type":"function_call","call_id":"lookup","name":"lookup","arguments":"{}"},
		{"type":"function_call_output","call_id":"lookup","output":[
			{"type":"input_file","filename":"fixture.pdf","file_data":"JVBERi0xLjQ"},
			{"type":"input_file","file_id":"file_fixture"},
			{"type":"input_image","image_url":"https://fixture.invalid/remote.png"}
		]}
	]}`)
	req, _, err := (&Service{}).ResponsesRequestFromObject(t.Context(), mustCompatObject(t, body))
	if err != nil {
		t.Fatal(err)
	}
	if len(req.Contents) != 2 || req.Contents[1].Role != "user" {
		t.Fatalf("expected one call turn and one result turn, got %#v", req.Contents)
	}
	parts := req.Contents[1].Parts
	if len(parts) != 2 {
		t.Fatalf("expected tool output and one inline attachment, got %#v", parts)
	}
	response := pickMap(pickMap(parts[0], "functionResponse"), "response")
	if got := pickString(response, "result"); got != "[file omitted]\n[image omitted]" {
		t.Fatalf("references must stay as placeholder text, got %q", got)
	}
	file := pickMap(parts[1], "inlineData")
	if file["filename"] != "fixture.pdf" || file["mimeType"] != "application/pdf" || file["data"] != "JVBERi0xLjQ=" {
		t.Fatalf("unexpected inline attachment: %#v", file)
	}
}
