package api

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"aistudioapi/internal/accounts"
	"aistudioapi/internal/requestctx"
	"aistudioapi/internal/transport"
	"aistudioapi/internal/waa"
	"aistudioapi/internal/wire"
)

type failedResponseWriter struct{ *httptest.ResponseRecorder }

func (w failedResponseWriter) Write(p []byte) (int, error) { return 0, io.ErrClosedPipe }

func TestFailedUnaryDeliveryRecorded(t *testing.T) {
	s, _ := newTestServer(t, "")
	h := s.middleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.serveUnary(w, r, func(ctx context.Context) (map[string]any, error) {
			requestctx.GetTracker(ctx).SetFinishReason("STOP")
			return map[string]any{"response": "fixture answer"}, nil
		}, func(m map[string]any) any { return m })
	}))
	w := failedResponseWriter{httptest.NewRecorder()}
	r := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"m","messages":[]}`))
	r.Header.Set("Authorization", "Bearer sk-test-key")
	h.ServeHTTP(w, r)
	rec, ok := s.History.Get(w.Header().Get("x-request-id"))
	if !ok {
		t.Fatal("no history")
	}
	if rec.Result != "cancelled" || rec.DeliveryState != "broken" || rec.ProducerResult != "success" || rec.FirstByteMs != nil {
		t.Errorf("write returned 0 and ErrClosedPipe but stored result=%s status=%d, firstByte=%v", rec.Result, rec.StatusCode, rec.FirstByteMs)
	}
}

func TestBundleGroupEscapedPath(t *testing.T) {
	s, _ := newTestServer(t, "fixture")
	h := s.Handler()
	login := httptest.NewRecorder()
	h.ServeHTTP(login, httptest.NewRequest("POST", "/auth/session", strings.NewReader(`{"password":"fixture"}`)))
	var result struct{ Token string }
	if json.Unmarshal(login.Body.Bytes(), &result) != nil || result.Token == "" {
		t.Fatal("login failed")
	}
	rec := httptest.NewRecorder()
	req := httptest.NewRequest("POST", "/api/accounts/import-bundle", strings.NewReader(`{"accounts":[{"id":"env_manual","cookie_id":"ops/eu","cookies":{"SID":"fake"}}]}`))
	req.Header.Set("Authorization", "Bearer "+result.Token)
	h.ServeHTTP(rec, req)
	if rec.Code != 200 {
		t.Fatalf("import failed %d %s", rec.Code, rec.Body.String())
	}
	w := httptest.NewRecorder()
	req = httptest.NewRequest("GET", "/api/accounts/group/ops%2Feu/members", nil)
	req.Header.Set("Authorization", "Bearer "+result.Token)
	h.ServeHTTP(w, req)
	if w.Code != 200 {
		t.Errorf("group preview=%d %s", w.Code, w.Body.String())
	}
	var preview struct{ Revision string }
	if err := json.Unmarshal(w.Body.Bytes(), &preview); err != nil || preview.Revision == "" {
		t.Fatal("missing revision")
	}
	req = httptest.NewRequest("DELETE", "/api/accounts/group/ops%2Feu/members?expected_revision="+preview.Revision, nil)
	req.Header.Set("Authorization", "Bearer "+result.Token)
	w = httptest.NewRecorder()
	h.ServeHTTP(w, req)
	if w.Code != 200 || len(s.Store.List()) != 0 {
		t.Errorf("delete group: %d %s", w.Code, w.Body.String())
	}
}

func TestReadinessRequiresReadableAccount(t *testing.T) {
	s, _ := newTestServer(t, "")
	signer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(200) }))
	defer signer.Close()
	s.Signer = waa.NewSigner(signer.URL, "")
	if err := s.Store.Create(accounts.Meta{ID: "a", Enabled: true}, map[string]string{"SID": "fixture"}); err != nil {
		t.Fatal(err)
	}
	path := s.Store.AuthPath("a")
	check := func(want int) {
		t.Helper()
		w := httptest.NewRecorder()
		req := httptest.NewRequest("GET", "/api/ready", nil)
		req.Header.Set("Authorization", "Bearer sk-test-key")
		s.Handler().ServeHTTP(w, req)
		if w.Code != want {
			t.Errorf("readiness status=%d want=%d body=%s", w.Code, want, w.Body.String())
		}
	}
	check(200)
	if err := os.Rename(path, path+".bak"); err != nil {
		t.Fatal(err)
	}
	check(503)
	if err := os.WriteFile(path, []byte("{"), 0600); err != nil {
		t.Fatal(err)
	}
	check(503)
	if err := os.Rename(path+".bak", path); err != nil {
		t.Fatal(err)
	}
	check(200)
}

func TestClaudeFirstContentCarriesUsage(t *testing.T) {
	s, _ := newTestServer(t, "")
	if err := s.Store.Create(accounts.Meta{ID: "a", Enabled: true}, map[string]string{"SAPISID": "fixture"}); err != nil {
		t.Fatal(err)
	}
	message := "hello"
	candidate := make([]any, wire.CandFinishReason+1)
	candidate[0] = (&wire.Content{Role: "model", Parts: []*wire.Part{{Text: &message}}}).ToWire()
	candidate[wire.CandFinishReason] = wire.FinishStop
	row := make([]any, wire.ChunkUsage+1)
	row[wire.ChunkCandidates] = []any{candidate}
	usage := make([]any, wire.UsageCachedTokens+1)
	usage[wire.UsagePromptTokens] = 17
	usage[wire.UsageVisibleTokens] = 2
	usage[wire.UsageTotalTokens] = 19
	usage[wire.UsageCachedTokens] = 5
	row[wire.ChunkUsage] = usage
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode([]any{[]any{row}})
	}))
	defer upstream.Close()
	signer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`{"ok":true,"proof":"fixture"}`))
	}))
	defer signer.Close()
	s.Client.Signer = waa.NewSigner(signer.URL, "")
	previous := transport.GenerateContentURL
	transport.GenerateContentURL = upstream.URL
	defer func() { transport.GenerateContentURL = previous }()
	w := modelRequest(s.Handler(), "/v1/messages", strings.NewReader(`{"model":"gemini-3.8-flash","stream":true,"max_tokens":50,"messages":[{"role":"user","content":"test"}]}`))
	if w.Code != 200 || !strings.Contains(w.Body.String(), "message_stop") {
		t.Fatalf("bad response %d %s", w.Code, w.Body.String())
	}
	for line := range strings.SplitSeq(w.Body.String(), "\n") {
		data, ok := strings.CutPrefix(line, "data: ")
		if !ok {
			continue
		}
		var event struct {
			Type    string
			Message struct{ Usage map[string]int }
		}
		if err := json.Unmarshal([]byte(data), &event); err != nil {
			t.Fatal(err)
		}
		if event.Type == "message_start" {
			if event.Message.Usage["input_tokens"] != 12 || event.Message.Usage["cache_read_input_tokens"] != 5 {
				t.Errorf("incorrect start usage: %v", event.Message.Usage)
			}
			return
		}
	}
	t.Fatal("missing start event")
}

func TestServerShutdownDrainsProbes(t *testing.T) {
	s, _ := newTestServer(t, "")
	done := make(chan struct{})
	s.startProbe(func(ctx context.Context) { <-ctx.Done(); close(done) })
	s.StartShutdown()
	select {
	case <-done:
	default:
		t.Fatal("shutdown returned before the probe finished")
	}
	s.startProbe(func(context.Context) { t.Error("started a probe after shutdown") })
	s.probes.Wait()
}

// A direct, non-resumable JSON response can fit in the server's write
// buffer. Completing the model call is not proof the flush succeeded.
func TestDirectUnaryRequiresFinalFlush(t *testing.T) {
	s, _ := newTestServer(t, "")
	defer s.StartShutdown()
	w := failedJSONFlush{httptest.NewRecorder(), make(chan struct{}, 1)}
	h := s.middleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.serveUnary(w, r, func(ctx context.Context) (map[string]any, error) {
			requestctx.GetTracker(ctx).SetFinishReason("STOP")
			return map[string]any{"text": "<ok>&"}, nil
		}, func(m map[string]any) any { return m })
	}))
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader("{}"))
	req.Header.Set("Authorization", "Bearer sk-test-key")
	h.ServeHTTP(w, req)
	rec, ok := s.History.Get(w.Header().Get("x-request-id"))
	if !ok || rec.Result != "cancelled" || rec.ProducerResult != "success" || rec.DeliveryState != "broken" {
		t.Errorf("failed flush: found=%t result=%q producer=%q delivery=%q", ok, rec.Result, rec.ProducerResult, rec.DeliveryState)
	}
	if w.Body.String() != "{\"text\":\"<ok>&\"}\n" {
		t.Errorf("expected exactly one JSON body, got %q", w.Body)
	}
}
