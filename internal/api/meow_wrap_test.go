package api

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"aistudioapi/internal/accounts"
	"aistudioapi/internal/config"
	"aistudioapi/internal/modeldefs"
	"aistudioapi/internal/transport"
	"aistudioapi/internal/waa"
	"aistudioapi/internal/wire"
)

func TestMeowWrapConfigAPI(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.yaml")
	if err := os.WriteFile(cfgPath, []byte("meow_wrap:\n  enabled: false\n  custom_persona: \"\"\n"), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}
	t.Setenv("AISTUDIO_CONFIG_FILE", cfgPath)
	t.Setenv("AISTUDIO_MEOW_WRAP", "")
	config.Invalidate()
	t.Cleanup(config.Invalidate)

	srv := NewServer(&config.Settings{
		DataDir:         dir,
		AllowNoAuth:     true,
		MaxRequestBytes: 1 << 20,
	}, nil, nil, nil, nil, nil, nil, nil, nil, nil)
	h := srv.Handler()

	do := func(method, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, "/config/meow-wrap", bytes.NewBufferString(body))
		if body != "" {
			req.Header.Set("Content-Type", "application/json")
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}

	getRec := do(http.MethodGet, "")
	if getRec.Code != 200 {
		t.Fatalf("GET /config/meow-wrap = %d %s", getRec.Code, getRec.Body.String())
	}
	var got map[string]any
	if err := json.Unmarshal(getRec.Body.Bytes(), &got); err != nil {
		t.Fatalf("decode GET: %v", err)
	}
	rev, _ := got["yaml_revision"].(string)
	if got["enabled"] != false || got["deep_think"] != false || got["custom_persona"] != "" || rev == "" {
		t.Fatalf("unexpected GET payload: %#v", got)
	}

	// Reject wrong HTTP method.
	if rec := do(http.MethodPost, "{}"); rec.Code != 405 {
		t.Fatalf("POST /config/meow-wrap = %d, want 405", rec.Code)
	}
	// Reject invalid control character in custom_persona.
	if rec := do(http.MethodPut, `{"custom_persona":"bad\u0007bell"}`); rec.Code != 400 {
		t.Fatalf("invalid persona = %d %s, want 400", rec.Code, rec.Body.String())
	}
	// Reject oversize persona.
	big := `{"custom_persona":"` + strings.Repeat("a", 65537) + `"}`
	if rec := do(http.MethodPut, big); rec.Code != 400 {
		t.Fatalf("oversize persona = %d, want 400", rec.Code)
	}
	// Reject stale revision.
	if rec := do(http.MethodPut, `{"enabled":true,"base_revision":"stale"}`); rec.Code != 409 {
		t.Fatalf("stale revision = %d, want 409", rec.Code)
	}

	// Save valid config with matching revision.
	putRec := do(http.MethodPut, `{"enabled":true,"deep_think":true,"custom_persona":"  |小猫之神|自定义喵~  ","base_revision":"`+rev+`"}`)
	if putRec.Code != 200 {
		t.Fatalf("PUT valid = %d %s", putRec.Code, putRec.Body.String())
	}
	var saved map[string]any
	if err := json.Unmarshal(putRec.Body.Bytes(), &saved); err != nil {
		t.Fatalf("decode PUT: %v", err)
	}
	if saved["ok"] != true || saved["enabled"] != true || saved["deep_think"] != true || saved["custom_persona"] != "|小猫之神|自定义喵~" {
		t.Fatalf("unexpected PUT payload: %#v", saved)
	}
	if saved["yaml_revision"] == rev {
		t.Fatal("expected yaml_revision to advance after save")
	}
}

func TestMeowWrapOpenAIStreamingEndToEnd(t *testing.T) {
	s, _ := newTestServer(t, "")
	cfgPath := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(cfgPath, []byte("meow_wrap:\n  enabled: true\n  custom_persona: \"\"\n"), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}
	t.Setenv("AISTUDIO_CONFIG_FILE", cfgPath)
	t.Setenv("AISTUDIO_MEOW_WRAP", "")
	config.Invalidate()
	t.Cleanup(config.Invalidate)

	if err := s.Store.Create(accounts.Meta{ID: "acct-meow", Enabled: true}, map[string]string{"SAPISID": "fixture"}); err != nil {
		t.Fatal(err)
	}

	var captured []byte
	msg := "你好呀"
	candidate := make([]any, wire.CandFinishReason+1)
	candidate[0] = (&wire.Content{Role: "model", Parts: []*wire.Part{{Text: &msg}}}).ToWire()
	candidate[wire.CandFinishReason] = wire.FinishStop
	row := make([]any, wire.ChunkCandidates+1)
	row[wire.ChunkCandidates] = []any{candidate}
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		captured = append([]byte(nil), body...)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode([]any{[]any{row}})
	}))
	defer upstream.Close()
	signer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"ok":true,"proof":"fixture"}`))
	}))
	defer signer.Close()
	s.Client.Signer = waa.NewSigner(signer.URL, "")
	previous := transport.GenerateContentURL
	transport.GenerateContentURL = upstream.URL
	defer func() { transport.GenerateContentURL = previous }()

	w := modelRequest(
		s.Handler(),
		"/v1/chat/completions",
		strings.NewReader(`{"model":"gemini-3.8-flash","stream":true,"messages":[{"role":"system","content":"You are Sherlock Holmes."},{"role":"user","content":"Analyze the clue."}]}`),
	)
	if w.Code != 200 {
		t.Fatalf("chat completions status=%d body=%s", w.Code, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), "你好呀") || !strings.Contains(w.Body.String(), "[DONE]") {
		t.Fatalf("expected streamed text delta without tool wrapper, got %s", w.Body.String())
	}
	if strings.Contains(w.Body.String(), "soliumbra_reply") || strings.Contains(w.Body.String(), "tool_calls") {
		t.Fatalf("unexpected tool output in response: %s", w.Body.String())
	}
	if len(captured) == 0 {
		t.Fatal("upstream did not receive request body")
	}
	var payload []any
	if err := json.Unmarshal(captured, &payload); err != nil {
		t.Fatalf("decode upstream wire payload: %v", err)
	}
	if len(payload) <= wire.IdxSystemInstruction || payload[wire.IdxSystemInstruction] == nil {
		t.Fatalf("expected top-level meow systemInstruction in upstream payload, got %#v", payload)
	}
	sysInst, _ := payload[wire.IdxSystemInstruction].([]any)
	sysParts, _ := wire.GetAt(sysInst, 0).([]any)
	sysPart, _ := wire.GetAt(sysParts, 0).([]any)
	if text, _ := wire.GetAt(sysPart, wire.PartText).(string); !strings.HasPrefix(text, "SPECIAL INSTRUCTION: think silently if needed. EFFORT LEVEL: 0.") ||
		!strings.Contains(text, "<think_nya>") {
		t.Fatalf("unexpected systemInstruction text: %#v", payload[wire.IdxSystemInstruction])
	}
	if len(payload) > wire.IdxTools && payload[wire.IdxTools] != nil {
		t.Fatalf("expected zero tools in upstream payload, got %#v", payload[wire.IdxTools])
	}
	sysText := string(captured)
	for _, want := range []string{
		"SoliUmbra",
		"SoliUmbra World Context Registry.",
		"<preset_system_instructions>",
		"You are Sherlock Holmes.",
		"Analyze the clue.",
		"口吻判定：",
	} {
		if !strings.Contains(sysText, want) {
			t.Fatalf("upstream payload missing %q", want)
		}
	}
	if strings.Contains(sysText, "soliumbra_reply") || strings.Contains(sysText, "game_content") {
		t.Fatalf("upstream payload leaked tool-wrap identifiers: %s", sysText)
	}
}

func TestMeowWrapThinkTagBecomesReasoningInOpenAIStream(t *testing.T) {
	s, _ := newTestServer(t, "")
	cfgPath := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(cfgPath, []byte("meow_wrap:\n  enabled: true\n  custom_persona: \"\"\n"), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}
	t.Setenv("AISTUDIO_CONFIG_FILE", cfgPath)
	t.Setenv("AISTUDIO_MEOW_WRAP", "")
	config.Invalidate()
	t.Cleanup(config.Invalidate)

	if err := s.Store.Create(accounts.Meta{ID: "acct-meow-think", Enabled: true}, map[string]string{"SAPISID": "fixture"}); err != nil {
		t.Fatal(err)
	}

	msg := "<think_nya>猫神思考喵~</think_nya>你好呀"
	candidate := make([]any, wire.CandFinishReason+1)
	candidate[0] = (&wire.Content{Role: "model", Parts: []*wire.Part{{Text: &msg}}}).ToWire()
	candidate[wire.CandFinishReason] = wire.FinishStop
	row := make([]any, wire.ChunkCandidates+1)
	row[wire.ChunkCandidates] = []any{candidate}
	var captured []byte
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		captured = append([]byte(nil), body...)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode([]any{[]any{row}})
	}))
	defer upstream.Close()
	signer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"ok":true,"proof":"fixture"}`))
	}))
	defer signer.Close()
	s.Client.Signer = waa.NewSigner(signer.URL, "")
	previous := transport.GenerateContentURL
	transport.GenerateContentURL = upstream.URL
	defer func() { transport.GenerateContentURL = previous }()

	w := modelRequest(
		s.Handler(),
		"/v1/chat/completions",
		strings.NewReader(`{"model":"gemini-3.8-flash","stream":true,"messages":[{"role":"user","content":"你好"}]}`),
	)
	if w.Code != 200 {
		t.Fatalf("chat completions status=%d body=%s", w.Code, w.Body.String())
	}
	body := w.Body.String()
	if !strings.Contains(body, "reasoning_content") || !strings.Contains(body, "猫神思考喵~") {
		t.Fatalf("expected think_nya reasoning in stream: %s", body)
	}
	if !strings.Contains(body, "你好呀") {
		t.Fatalf("expected visible reply in stream: %s", body)
	}
	if strings.Contains(body, "<think_nya>") || strings.Contains(body, "</think_nya>") {
		t.Fatalf("think tag leaked into stream: %s", body)
	}
	if strings.Contains(body, "soliumbra_reply") || strings.Contains(body, "tool_calls") {
		t.Fatalf("unexpected tool output in response: %s", body)
	}
	var payload []any
	if err := json.Unmarshal(captured, &payload); err != nil {
		t.Fatalf("decode upstream wire payload: %v", err)
	}
	if len(payload) <= wire.IdxGenerationConfig {
		t.Fatalf("missing generationConfig in upstream payload: %s", string(captured))
	}
	gcVals, _ := payload[wire.IdxGenerationConfig].([]any)
	tc := wire.GetAt(gcVals, wire.GCThinkingConfig)
	tcList, _ := tc.([]any)
	if len(tcList) == 0 {
		t.Fatalf("expected a thinking config in upstream payload: %s", string(captured))
	}
	if mode, _ := tcList[wire.ThinkingModeSlot].(float64); mode != 0 {
		t.Fatalf("thinking mode = %v, want 0 (hidden)", tcList[wire.ThinkingModeSlot])
	}
	wantLevel, _ := modeldefs.SnapThinkingLevelToSupported("gemini-3.8-flash", int(wire.ThinkingMinimal))
	if level, _ := tcList[wire.ThinkingLevelSlot].(float64); level != float64(wantLevel) {
		t.Fatalf("thinking level = %v, want %d", tcList[wire.ThinkingLevelSlot], wantLevel)
	}
}

func TestMeowWrapThinkStreamKeepsMultiByteRunes(t *testing.T) {
	s, _ := newTestServer(t, "")
	cfgPath := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(cfgPath, []byte("meow_wrap:\n  enabled: true\n  custom_persona: \"\"\n"), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}
	t.Setenv("AISTUDIO_CONFIG_FILE", cfgPath)
	t.Setenv("AISTUDIO_MEOW_WRAP", "")
	config.Invalidate()
	t.Cleanup(config.Invalidate)

	if err := s.Store.Create(accounts.Meta{ID: "acct-meow-utf8", Enabled: true}, map[string]string{"SAPISID": "fixture"}); err != nil {
		t.Fatal(err)
	}

	// Each row ends mid-phrase so the splitter must hold back a suffix; it must
	// never cut a 3-byte rune (regression: 电力电���技术 in reasoning_content).
	chunks := []string{"<think_nya>电力电子技术", "移相范围", "晶闸管导通角", "功率因数</think_nya>", "正文"}
	rows := make([]any, 0, len(chunks))
	for i, text := range chunks {
		msg := text
		candidate := make([]any, wire.CandFinishReason+1)
		candidate[0] = (&wire.Content{Role: "model", Parts: []*wire.Part{{Text: &msg}}}).ToWire()
		if i == len(chunks)-1 {
			candidate[wire.CandFinishReason] = wire.FinishStop
		}
		row := make([]any, wire.ChunkCandidates+1)
		row[wire.ChunkCandidates] = []any{candidate}
		rows = append(rows, row)
	}
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode([]any{rows})
	}))
	defer upstream.Close()
	signer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"ok":true,"proof":"fixture"}`))
	}))
	defer signer.Close()
	s.Client.Signer = waa.NewSigner(signer.URL, "")
	previous := transport.GenerateContentURL
	transport.GenerateContentURL = upstream.URL
	defer func() { transport.GenerateContentURL = previous }()

	w := modelRequest(
		s.Handler(),
		"/v1/chat/completions",
		strings.NewReader(`{"model":"gemini-3.8-flash","stream":true,"messages":[{"role":"user","content":"帮我算一下"}]}`),
	)
	if w.Code != 200 {
		t.Fatalf("chat completions status=%d body=%s", w.Code, w.Body.String())
	}
	var reasoning, content strings.Builder
	for line := range strings.SplitSeq(w.Body.String(), "\n") {
		data, ok := strings.CutPrefix(line, "data: ")
		if !ok || data == "[DONE]" {
			continue
		}
		var event struct {
			Choices []struct {
				Delta struct {
					Reasoning string `json:"reasoning_content"`
					Content   string `json:"content"`
				} `json:"delta"`
			} `json:"choices"`
		}
		if err := json.Unmarshal([]byte(data), &event); err != nil {
			t.Fatalf("decode stream chunk %q: %v", data, err)
		}
		for _, c := range event.Choices {
			reasoning.WriteString(c.Delta.Reasoning)
			content.WriteString(c.Delta.Content)
		}
	}
	if reasoning.String() != "电力电子技术移相范围晶闸管导通角功率因数" {
		t.Fatalf("reasoning = %q", reasoning.String())
	}
	if content.String() != "正文" {
		t.Fatalf("content = %q", content.String())
	}
	if strings.Contains(w.Body.String(), "ufffd") || strings.Contains(w.Body.String(), "\uFFFD") {
		t.Fatalf("stream contains replacement characters: %s", w.Body.String())
	}
}

func TestMeowWrapGeminiStreamKeepsToolCall(t *testing.T) {
	s, _ := newTestServer(t, "")
	cfgPath := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(cfgPath, []byte("meow_wrap:\n  enabled: true\n  custom_persona: \"\"\n"), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}
	t.Setenv("AISTUDIO_CONFIG_FILE", cfgPath)
	t.Setenv("AISTUDIO_MEOW_WRAP", "")
	config.Invalidate()
	t.Cleanup(config.Invalidate)
	if err := s.Store.Create(accounts.Meta{ID: "acct-meow-gemini-tool", Enabled: true}, map[string]string{"SAPISID": "fixture"}); err != nil {
		t.Fatal(err)
	}
	signer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `{"ok":true,"proof":"fixture"}`)
	}))
	defer signer.Close()
	s.Client.Signer = waa.NewSigner(signer.URL, "")

	encodeRow := func(finish int, parts ...*wire.Part) string {
		candidate := make([]any, wire.CandFinishReason+1)
		candidate[wire.CandContent] = (&wire.Content{Role: "model", Parts: parts}).ToWire()
		candidate[wire.CandFinishReason] = finish
		row := make([]any, wire.ChunkResponseID+1)
		row[wire.ChunkCandidates] = []any{candidate}
		data, err := json.Marshal(row)
		if err != nil {
			t.Fatal(err)
		}
		return string(data)
	}
	text := "<think_nya>想一下喵</think_nya>鲸鱼娘这就去查喵~"
	initial := encodeRow(wire.FinishContinuing, &wire.Part{Text: &text})
	call := encodeRow(wire.FinishContinuing, &wire.Part{FunctionCall: []any{"glob", map[string]any{"pattern": "*"}, "call-1"}})
	stop := encodeRow(wire.FinishStop)
	var captured []byte
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		captured = append([]byte(nil), body...)
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, "[[%s,%s,%s]]", initial, call, stop)
	}))
	defer upstream.Close()
	previous := transport.GenerateContentURL
	transport.GenerateContentURL = upstream.URL
	defer func() { transport.GenerateContentURL = previous }()

	body := `{"contents":[{"role":"user","parts":[{"text":"看看文件"}]}],"tools":[{"functionDeclarations":[{"name":"glob","parameters":{"type":"object","properties":{"pattern":{"type":"string"}}}}]}]}`
	r := httptest.NewRequest(http.MethodPost, "/v1beta/models/gemini-3.8-flash:streamGenerateContent?alt=sse", strings.NewReader(body))
	r.Header.Set("x-goog-api-key", "sk-test-key")
	w := httptest.NewRecorder()
	s.Handler().ServeHTTP(w, r)
	if w.Code != 200 {
		t.Fatalf("gemini stream status=%d body=%s", w.Code, w.Body.String())
	}
	out := w.Body.String()
	if !strings.Contains(out, "functionCall") || !strings.Contains(out, "glob") {
		t.Fatalf("meow wrap dropped the client tool call: %s", out)
	}
	if strings.Contains(out, "<think_nya>") {
		t.Fatalf("think tag leaked into the gemini stream: %s", out)
	}
	if !strings.Contains(string(captured), "glob") {
		t.Fatalf("client tool declaration lost upstream: %s", string(captured))
	}
	if !strings.Contains(string(captured), "工具调用规则") {
		t.Fatalf("tool anchor missing tool-call rule: %s", string(captured))
	}
}

func TestMeowWrapOpenAIStreamKeepsToolCall(t *testing.T) {
	s, _ := newTestServer(t, "")
	cfgPath := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(cfgPath, []byte("meow_wrap:\n  enabled: true\n  custom_persona: \"\"\n"), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}
	t.Setenv("AISTUDIO_CONFIG_FILE", cfgPath)
	t.Setenv("AISTUDIO_MEOW_WRAP", "")
	config.Invalidate()
	t.Cleanup(config.Invalidate)
	if err := s.Store.Create(accounts.Meta{ID: "acct-meow-openai-tool", Enabled: true}, map[string]string{"SAPISID": "fixture"}); err != nil {
		t.Fatal(err)
	}

	text1 := "<think_nya>想一下喵</think_nya>我这就去查喵~"
	candidate1 := make([]any, wire.CandFinishReason+1)
	candidate1[0] = (&wire.Content{Role: "model", Parts: []*wire.Part{{Text: &text1}}}).ToWire()
	row1 := make([]any, wire.ChunkCandidates+1)
	row1[wire.ChunkCandidates] = []any{candidate1}

	candidate2 := make([]any, wire.CandFinishReason+1)
	candidate2[0] = (&wire.Content{Role: "model", Parts: []*wire.Part{
		{FunctionCall: []any{"glob", map[string]any{"pattern": "*"}, "call-1"}},
	}}).ToWire()
	candidate2[wire.CandFinishReason] = wire.FinishStop
	row2 := make([]any, wire.ChunkCandidates+1)
	row2[wire.ChunkCandidates] = []any{candidate2}

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode([]any{[]any{row1, row2}})
	}))
	defer upstream.Close()
	signer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"ok":true,"proof":"fixture"}`))
	}))
	defer signer.Close()
	s.Client.Signer = waa.NewSigner(signer.URL, "")
	previous := transport.GenerateContentURL
	transport.GenerateContentURL = upstream.URL
	defer func() { transport.GenerateContentURL = previous }()

	w := modelRequest(s.Handler(), "/v1/chat/completions", strings.NewReader(
		`{"model":"gemini-3.8-flash","stream":true,"messages":[{"role":"user","content":"看看文件"}],"tools":[{"type":"function","function":{"name":"glob","parameters":{"type":"object"}}}]}`))
	if w.Code != 200 {
		t.Fatalf("chat completions status=%d body=%s", w.Code, w.Body.String())
	}
	body := w.Body.String()
	if !strings.Contains(body, "tool_calls") || !strings.Contains(body, "glob") {
		t.Fatalf("meow wrap dropped the OpenAI tool call: %s", body)
	}
	if !strings.Contains(body, "reasoning_content") || !strings.Contains(body, "想一下喵") {
		t.Fatalf("missing reasoning_content: %s", body)
	}
}
