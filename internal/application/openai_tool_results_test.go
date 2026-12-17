package application

import (
	"encoding/json"
	"reflect"
	"strconv"
	"testing"
)

func TestChatToolResultTurnBoundaries(t *testing.T) {
	req, _, err := (&Service{}).OpenAIRequestFromObject(t.Context(), mustCompatObject(t, []byte(`{"model":"fixture","messages":[
		{"role":"assistant","function_call":{"name":"old","arguments":"{}"},"tool_calls":[
			{"id":"a","function":{"name":"first","arguments":"{}"}},
			{"id":"b","function":{"name":"second","arguments":"{}"}},
			{"id":"c","function":{"name":"third","arguments":"{}"}}
		]},
		{"role":"tool","tool_call_id":"a","content":" {\"value\":9007199254740993} "},
		{"role":"developer","content":"system note"},
		{"role":"function","name":"old","content":"legacy"},
		{"role":"tool","tool_call_id":"b","content":"{unfinished"},
		{"role":"assistant","content":null},
		{"role":"tool","tool_call_id":"c","content":"third result"},
		{"role":"user","content":""},
		{"role":"tool","tool_call_id":"missing","content":"last"}
	]}`)))
	if err != nil {
		t.Fatal(err)
	}
	turns := req.Contents
	if len(turns) != 5 || len(turns[1].Parts) != 2 || len(turns[2].Parts) != 2 ||
		len(turns[3].Parts) != 1 || len(turns[4].Parts) != 1 {
		t.Fatalf("unexpected tool result groups: %#v", turns)
	}
	first := pickMap(turns[1].Parts[0], "functionResponse")
	second := pickMap(turns[2].Parts[0], "functionResponse")
	if first["id"] != "a" || pickMap(first, "response")["value"] != json.Number("9007199254740993") ||
		turns[1].Parts[1]["text"] != `{"tool_result":{"name":"old","id":null,"payload":{"result":"legacy"}}}` ||
		second["id"] != "b" || pickMap(second, "response")["result"] != "{unfinished" ||
		pickMap(turns[2].Parts[1], "functionResponse")["id"] != "c" ||
		turns[3].Parts[0]["text"] != "" || turns[4].Parts[0]["_compat_name_rewritten"] != true {
		t.Fatalf("tool result lost its owner, payload or fallback: %#v", turns)
	}
}

func TestResponsesToolTranscriptClosesTurnAfterAttachments(t *testing.T) {
	req, _, err := (&Service{}).ResponsesRequestFromObject(t.Context(), mustCompatObject(t, []byte(`{"model":"fixture","input":[
		{"type":"function_call","call_id":"a","name":"first"},
		{"type":"function_call","call_id":"dup","name":"left"},
		{"type":"function_call","call_id":"dup","name":"right"},
		{"type":"function_call","call_id":"b","name":"second"},
		{"type":"function_call_output","call_id":"a","output":"one"},
		{"type":"function_call_output","call_id":"b","status":"in_progress","output":"draft"},
		{"type":"function_call_output","call_id":"dup","output":[
			{"type":"input_text","text":"uncertain"},
			{"type":"input_image","image_url":"data:image/png;base64,QUJD"}
		]},
		{"type":"function_call_output","call_id":"b","output":"two"}
	]}`)))
	if err != nil {
		t.Fatal(err)
	}
	turns := req.Contents
	if len(turns) != 3 || len(turns[1].Parts) != 3 || len(turns[2].Parts) != 1 {
		t.Fatalf("unexpected tool result groups: %#v", turns)
	}
	p := turns[1].Parts
	if pickMap(p[0], "functionResponse")["id"] != "a" || p[1]["functionResponse"] != nil ||
		p[1]["text"] != `{"tool_result":{"name":"unknown","id":"dup","payload":{"result":"uncertain"}}}` ||
		pickMap(p[2], "inlineData")["data"] != "QUJD" ||
		pickMap(turns[2].Parts[0], "functionResponse")["id"] != "b" {
		t.Fatalf("ambiguous output changed attachment or owner: %#v", turns)
	}
}

// Convert an already decoded batch of n tool calls and n corresponding results.
func BenchmarkToolBatchConversion(b *testing.B) {
	s := &Service{}
	for _, n := range []int{1, 8, 64, 512, 2048} {
		var chat, input, calls []any
		for i := range n {
			id := "call_" + strconv.Itoa(i)
			calls = append(calls, map[string]any{"type": "function", "id": id, "function": map[string]any{"name": "lookup", "arguments": "{}"}})
			input = append(input, map[string]any{"type": "function_call", "call_id": id, "name": "lookup", "arguments": "{}"})
		}
		chat = append(chat, map[string]any{"role": "assistant", "tool_calls": calls})
		for i := range n {
			id := "call_" + strconv.Itoa(i)
			chat = append(chat, map[string]any{"role": "tool", "tool_call_id": id, "content": "OK"})
			input = append(input, map[string]any{"type": "function_call_output", "call_id": id, "output": "OK"})
		}
		for _, kind := range []string{"Chat", "Responses"} {
			raw := map[string]any{"model": "fixture"}
			convert := s.ResponsesRequestFromObject
			if kind == "Chat" {
				raw["messages"] = chat
				convert = s.OpenAIRequestFromObject
			} else {
				raw["input"] = input
			}
			b.Run(kind+"/"+strconv.Itoa(n), func(b *testing.B) {
				b.ReportAllocs()
				for b.Loop() {
					req, _, err := convert(b.Context(), raw)
					if err != nil || len(req.Contents) != 2 || len(req.Contents[0].Parts) != n || len(req.Contents[1].Parts) != n {
						b.Fatalf("unexpected tool history: %v", err)
					}
				}
			})
		}
	}
}

func TestCompatHistoryArguments(t *testing.T) {
	s := &Service{}
	empty := map[string]any{}
	large := map[string]any{"n": json.Number("9007199254740993")}
	for _, tc := range []struct {
		input           string
		chat, responses map[string]any
		rewritten       bool
	}{
		{`null`, empty, empty, false},
		{`"  "`, empty, empty, false},
		{`{"n":9007199254740993}`, large, large, false},
		{`"{\"n\":9007199254740993}"`, large, large, false},
		{`[]`, empty, empty, true},
		{`" {} {} "`, empty, map[string]any{"raw_arguments": " {} {} "}, true},
	} {
		check := func(want map[string]any, req *GeminiRequest, err error) {
			t.Helper()
			if err != nil || len(req.Contents) != 1 || len(req.Contents[0].Parts) != 1 {
				t.Fatalf("arguments %s: %#v, %v", tc.input, req, err)
			}
			part := req.Contents[0].Parts[0]
			call := pickMap(part, "functionCall")
			if call["id"] != "c" || call["name"] != "f" || !reflect.DeepEqual(call["args"], want) || (part["_compat_args_rewritten"] == true) != tc.rewritten {
				t.Fatalf("arguments %s: want %#v, got %#v", tc.input, want, part)
			}
		}
		chat, _, err := s.OpenAIRequestFromObject(t.Context(), mustCompatObject(t, []byte(`{"model":"fixture","messages":[{"role":"assistant","tool_calls":[{"id":"c","function":{"name":"f","arguments":`+tc.input+`}}]}]}`)))
		check(tc.chat, chat, err)
		resp, _, err := s.ResponsesRequestFromObject(t.Context(), mustCompatObject(t, []byte(`{"model":"fixture","input":[{"type":"function_call","name":"f","call_id":"c","id":"ignored","arguments":`+tc.input+`}]}`)))
		check(tc.responses, resp, err)
		claude, _, err := s.ClaudeRequestFromObject(t.Context(), mustCompatObject(t, []byte(`{"model":"fixture","messages":[{"role":"assistant","content":[{"type":"tool_use","name":"f","id":"c","input":`+tc.input+`}]}]}`)))
		check(tc.chat, claude, err)
	}
}

func TestClaudeToolResultOwnership(t *testing.T) {
	req, _, err := (&Service{}).ClaudeRequestFromObject(t.Context(), mustCompatObject(t, []byte(`{"model":"fixture","messages":[
		{"role":"assistant","content":[
			{"type":"tool_use","id":"a","name":"first"},
			{"type":"tool_use","id":"dup","name":"left"},
			{"type":"tool_use","id":"dup","name":"right"},
			{"type":"tool_use","id":"","name":"unbound"}
		]},
		{"role":"user","content":[
			{"type":"tool_result","tool_use_id":"a","tool_name":"wrong","content":""},
			{"type":"tool_result","tool_use_id":"dup","tool_name":"hint","is_error":true,"content":"err"},
			{"type":"tool_result","tool_name":"unknown","content":[{"type":"text","text":""}]},
			{"type":"tool_result","tool_use_id":"missing","content":"{}"}
		]}
	]}`)))
	if err != nil || len(req.Contents) != 2 || len(req.Contents[1].Parts) != 4 {
		t.Fatalf("unexpected history: %#v, %v", req, err)
	}
	p := req.Contents[1].Parts
	first, hinted, missing := pickMap(p[0], "functionResponse"), pickMap(p[2], "functionResponse"), pickMap(p[3], "functionResponse")
	if first["name"] != "first" || first["id"] != "a" || pickMap(first, "response")["result"] != "" ||
		p[1]["functionResponse"] != nil || p[1]["text"] != `{"tool_result":{"name":"hint","id":"dup","payload":{"is_error":true,"result":"err"}}}` ||
		hinted["name"] != "unknown" || hinted["id"] != nil || pickMap(hinted, "response")["result"] != nil || p[2]["_compat_name_rewritten"] != nil ||
		missing["name"] != "unknown" || p[3]["_compat_name_rewritten"] != true || pickMap(missing, "response")["result"] != "{}" {
		t.Fatalf("tool result lost ownership or payload: %#v", p)
	}
}
