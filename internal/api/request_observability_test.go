package api

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"aistudioapi/internal/accounts"
	"aistudioapi/internal/domain"
	"aistudioapi/internal/history"
	"aistudioapi/internal/logging"
	"aistudioapi/internal/transport"
	"aistudioapi/internal/waa"
	"aistudioapi/internal/wire"
)

func TestModelRequestObservabilityWhileRunning(t *testing.T) {
	srv, _ := newTestServer(t, "admin-fixture")
	email := "serving@example.test"
	if err := srv.Store.Create(accounts.Meta{
		ID: "fixture", Name: "Google Account (u/0)", Email: &email, Enabled: true,
	}, map[string]string{"SAPISID": "fixture-cookie"}); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	signing, allowSigning := make(chan struct{}), make(chan struct{})
	upstreamStarted, allowHeaders := make(chan struct{}), make(chan struct{})
	allowThought, allowFinish := make(chan struct{}), make(chan struct{})
	awaitGate := func(gate <-chan struct{}) bool {
		select {
		case <-ctx.Done():
			return false
		case <-gate:
			return true
		}
	}
	wait := func(gate <-chan struct{}) {
		t.Helper()
		if !awaitGate(gate) {
			t.Fatal("request did not reach its expected stage")
		}
	}
	const signature = "MDEyMzQ1Njc4OTAxMjM0NTY3ODk="
	thought, answer := "fixture thought", "fixture answer"
	chunk := func(part *wire.Part, reason int) []byte {
		candidate := make([]any, wire.CandFinishReason+1)
		candidate[0] = (&wire.Content{Role: "model", Parts: []*wire.Part{part}}).ToWire()
		candidate[wire.CandFinishReason] = reason
		encoded, err := json.Marshal([]any{[]any{candidate}})
		if err != nil {
			t.Fatal(err)
		}
		return encoded
	}
	first := chunk(&wire.Part{Text: &thought, Thought: true, ThoughtSignature: signature}, wire.FinishContinuing)
	last := chunk(&wire.Part{Text: &answer}, wire.FinishStop)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		close(upstreamStarted)
		if !awaitGate(allowHeaders) {
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		w.(http.Flusher).Flush()
		if !awaitGate(allowThought) {
			return
		}
		_, _ = fmt.Fprintf(w, "[[%s", first)
		w.(http.Flusher).Flush()
		if awaitGate(allowFinish) {
			_, _ = fmt.Fprintf(w, ",%s]]", last)
		}
	}))
	defer upstream.Close()
	signer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		close(signing)
		if awaitGate(allowSigning) {
			_, _ = w.Write([]byte(`{"ok":true,"proof":"fixture"}`))
		}
	}))
	defer signer.Close()
	srv.Client.Signer = waa.NewSigner(signer.URL, "")
	originalURL := transport.GenerateContentURL
	transport.GenerateContentURL = upstream.URL
	defer func() { transport.GenerateContentURL = originalURL }()

	h := srv.Handler()
	req := httptest.NewRequestWithContext(ctx, http.MethodPost, "/v1/chat/completions",
		strings.NewReader(`{"model":"gemini-3.8-flash","stream":true,"temperature":0.23,"reasoning_effort":"low","messages":[{"role":"user","content":"fixture input"}]}`))
	req.Header.Set("Authorization", "Bearer sk-test-key")
	response := httptest.NewRecorder()
	done := make(chan struct{})
	go func() {
		defer close(done)
		h.ServeHTTP(response, req)
	}()
	defer func() { cancel(); <-done }()

	get := func(path string, result any) {
		t.Helper()
		r := httptest.NewRequestWithContext(ctx, http.MethodGet, path, nil)
		r.Header.Set("Authorization", "Bearer admin-fixture")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if err := json.Unmarshal(w.Body.Bytes(), result); w.Code != http.StatusOK || err != nil {
			t.Fatalf("%s: status=%d err=%v body=%s", path, w.Code, err, w.Body)
		}
	}
	type activeRow struct {
		ID          string `json:"request_id"`
		Stage       string `json:"stage"`
		Attempts    int    `json:"attempt_count"`
		AccountName string `json:"account_name"`
	}
	active := func() activeRow {
		t.Helper()
		var result struct{ Items []activeRow }
		get("/api/requests/active?summary=true", &result)
		if len(result.Items) != 1 {
			t.Fatalf("active requests: %+v", result)
		}
		return result.Items[0]
	}
	wait(signing)
	initial := active()
	if initial.Stage != "signing" || initial.Attempts != 0 || initial.AccountName != email {
		t.Fatalf("stage while signer is blocked: %+v", initial)
	}
	path := "/api/requests/" + initial.ID
	detail := func() history.Record {
		var rec history.Record
		get(path, &rec)
		return rec
	}
	stages := func(rec history.Record) []string {
		var out []string
		for _, event := range rec.Events {
			out = append(out, event.Stage)
		}
		return out
	}
	rec := detail()
	if rec.Result != "running" || rec.ThoughtSignature == nil || rec.AccountName != email ||
		!slices.Equal(stages(rec), []string{"received", "configured", "signing"}) {
		t.Fatalf("initial live detail: %+v", rec)
	}
	if rec.RequestParameters["reasoning_effort"] != "low" ||
		rec.RequestParameters["temperature"] != 0.23 || rec.EffectiveParameters["temperature"] != 0.23 ||
		rec.RequestParameters["messages"] != nil || rec.FirstByteMs != nil {
		t.Fatalf("generation parameters or first-byte timing while signing: %+v", rec)
	}
	logs, _ := logging.RecentSnapshot("INFO", 20, "", "asc", "thought_signature", initial.ID, "", "")
	if len(logs) < 2 || logs[0].Stage != "received" || logs[1].Stage != "outbound" {
		t.Fatalf("thought signature logs before signer returns: %+v", logs)
	}
	close(allowSigning)
	wait(upstreamStarted)
	if row := active(); row.Stage != "upstream" || row.Attempts != 1 {
		t.Fatalf("stage while waiting for upstream response headers: %+v", row)
	}
	rec = detail()
	if len(rec.Attempts) != 1 || rec.Attempts[0].StatusCode != 0 || !slices.Contains(stages(rec), "signed") {
		t.Fatalf("live attempt before upstream response: %+v", rec)
	}
	close(allowHeaders)
	close(allowThought)
	ticker := time.NewTicker(5 * time.Millisecond)
	defer ticker.Stop()
	for {
		rec = detail()
		sig, _ := rec.ThoughtSignature["upstream_in"].(map[string]any)
		if rec.Stage == "thinking" && sig["total_sigs"] == float64(1) {
			break
		}
		select {
		case <-ctx.Done():
			t.Fatalf("no live upstream signature: %+v", rec)
		case <-ticker.C:
		}
	}
	if rec.FirstThoughtMs == nil || rec.FirstContentMs != nil || rec.Attempts[0].StatusCode != 200 {
		t.Fatalf("live thought output before completion: %+v", rec)
	}
	logs, _ = logging.RecentSnapshot("INFO", 20, "", "asc", "thought_signature", initial.ID, "", "")
	if len(logs) != 3 || logs[2].Stage != "inbound" || strings.Contains(logs[2].Message, signature) {
		t.Fatalf("first upstream signature log: %+v", logs)
	}

	close(allowFinish)
	wait(done)
	rec = detail()
	clientSignatures, _ := rec.ThoughtSignature["client_out"].(map[string]any)
	if rec.Result != "success" || rec.Stage != "finished" || rec.FirstContentMs == nil ||
		clientSignatures["total_sigs"] != float64(1) || !slices.Contains(stages(rec), "answering") ||
		response.Code != 200 || !strings.Contains(response.Body.String(), `"thought_signature":"`+signature+`"`) ||
		!strings.Contains(response.Body.String(), "data: [DONE]") {
		t.Fatalf("finished history: %+v; response=%d %s", rec, response.Code, response.Body)
	}
	stored, ok := srv.History.Get(initial.ID)
	if !ok || stored.AccountID != "fixture" || stored.AccountName != email ||
		stored.RequestParameters["reasoning_effort"] != "low" || stored.FirstByteMs == nil {
		t.Fatalf("serving account recorded in storage: %+v", stored)
	}
}

func TestLateUnaryRateLimitKeepsActualHTTPStatusAndFirstByte(t *testing.T) {
	srv, _ := newTestServer(t, "")
	srv.Settings.NonstreamKeepalive = true
	srv.Settings.StreamHeartbeatInterval = 0.005
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	release := make(chan struct{})
	handler := srv.middleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		srv.serveUnary(w, r, func(ctx context.Context) (map[string]any, error) {
			select {
			case <-release:
				return nil, domain.RequestError(http.StatusTooManyRequests, "fixture rate limit")
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}, func(data map[string]any) any { return data })
	}))
	req := httptest.NewRequestWithContext(ctx, http.MethodPost, "/v1/chat/completions", strings.NewReader(`{}`))
	req.Header.Set("Authorization", "Bearer sk-test-key")
	w := &flushNotice{ResponseRecorder: httptest.NewRecorder(), flushed: make(chan struct{}, 1)}
	done := make(chan struct{})
	go func() {
		defer close(done)
		handler.ServeHTTP(w, req)
	}()
	defer func() { cancel(); <-done }()
	select {
	case <-w.flushed:
	case <-ctx.Done():
		t.Fatal("no downstream keepalive")
	}
	active := srv.History.Active()
	if len(active) != 1 {
		t.Fatalf("expected a single active request: %+v", active)
	}
	srv.applyLiveProgress(&active[0], time.Now().UnixMilli())
	if active[0].FirstByteMs == nil || active[0].FirstContentMs != nil {
		t.Fatalf("keepalive counted as model content or missed on the wire: %+v", active[0])
	}
	close(release)
	<-done
	rec, ok := srv.History.Get(active[0].RequestID)
	if !ok || w.Code != http.StatusOK || rec.StatusCode != http.StatusOK ||
		rec.Result != "rate_limited" || rec.FirstByteMs == nil || !strings.Contains(w.Body.String(), "429") {
		t.Fatalf("wrong late rate limit: response=%d %s, record=%+v", w.Code, w.Body, rec)
	}
}

func TestClientCaptureDownloadsValidEnvelopeAndBoundsPreview(t *testing.T) {
	srv, _ := newTestServer(t, "admin-fixture")
	body := strings.Repeat("中文", 8500)
	srv.History.Finish(history.Record{
		RequestID: "req_capture", StartedAt: float64(time.Now().Unix()), Result: "success",
		ClientBody: body, ClientBodyBytes: len(body) + 10, ClientBodyTruncated: true, ClientHTTPVersion: "HTTP/2.0",
	})
	type capture struct {
		Body             string `json:"body"`
		HTTPVersion      string `json:"http_version"`
		Truncated        bool   `json:"truncated"`
		PreviewTruncated bool   `json:"preview_truncated"`
	}
	get := func(query string, dest any) *httptest.ResponseRecorder {
		t.Helper()
		r := httptest.NewRequest(http.MethodGet, "/api/requests/req_capture/payload?"+query, nil)
		r.Header.Set("Authorization", "Bearer admin-fixture")
		w := httptest.NewRecorder()
		srv.Handler().ServeHTTP(w, r)
		if err := json.Unmarshal(w.Body.Bytes(), dest); w.Code != 200 || err != nil {
			t.Fatalf("capture %s: %d %v", query, w.Code, err)
		}
		return w
	}
	var preview struct {
		Payload struct {
			Client capture `json:"client_request"`
		}
	}
	get("preview=1", &preview)
	p := preview.Payload.Client
	if !p.PreviewTruncated || !p.Truncated || p.HTTPVersion != "HTTP/2.0" ||
		len(p.Body) > 32<<10 || !strings.HasPrefix(body, p.Body) {
		t.Fatalf("wrong capture preview: %d bytes, %+v", len(p.Body), p.HTTPVersion)
	}
	var download capture
	w := get("download=1", &download)
	if download.Body != body || !download.Truncated || download.PreviewTruncated ||
		w.Header().Get("Content-Disposition") != `attachment; filename="req_capture.client.json"` {
		t.Fatalf("wrong downloaded capture: %d bytes, %s", len(download.Body), w.Header())
	}
}

func TestHistoryDisplaysEmailForLegacyAccountLabels(t *testing.T) {
	srv, _ := newTestServer(t, "admin-fixture")
	email := "serving@example.test"
	if err := srv.Store.Create(accounts.Meta{ID: "fixture", Name: "historical@example.test", Email: &email}, nil); err != nil {
		t.Fatal(err)
	}
	generic := "Google Account (u/0)"
	rows := []history.Record{
		{RequestID: "req_legacy", AccountID: "fixture", AccountName: generic},
		{RequestID: "req_old_email", AccountID: "fixture", AccountName: "historical@example.test"},
		{RequestID: "req_deleted", AccountID: "deleted", AccountName: generic},
	}
	for _, row := range rows {
		row.StartedAt, row.Result = float64(time.Now().Unix()), "success"
		srv.History.Finish(row)
	}
	want := map[string]string{"req_legacy": email, "req_old_email": "historical@example.test", "req_deleted": generic}
	handler := srv.Handler()
	get := func(path string, target any) {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, path, nil)
		req.Header.Set("Authorization", "Bearer admin-fixture")
		res := httptest.NewRecorder()
		handler.ServeHTTP(res, req)
		if err := json.Unmarshal(res.Body.Bytes(), target); res.Code != http.StatusOK || err != nil {
			t.Fatalf("%s: status=%d err=%v body=%s", path, res.Code, err, res.Body)
		}
	}
	for _, query := range []string{"", "?summary=true"} {
		var page struct{ Items []history.Record }
		get("/api/requests"+query, &page)
		if len(page.Items) != len(want) {
			t.Fatalf("history page %s: %+v", query, page)
		}
		for _, row := range page.Items {
			if row.AccountName != want[row.RequestID] {
				t.Fatalf("history page %s: %+v", query, row)
			}
		}
	}
	for id, name := range want {
		var row history.Record
		get("/api/requests/"+id, &row)
		if row.AccountName != name {
			t.Fatalf("history detail: %+v", row)
		}
	}
	for _, query := range []string{"?summary=true&search=SERVING@example.test", "/export?search=SERVING@example.test"} {
		var result struct{ Items []history.Record }
		get("/api/requests"+query, &result)
		var ids []string
		for _, row := range result.Items {
			ids = append(ids, row.RequestID)
		}
		slices.Sort(ids)
		if !slices.Equal(ids, []string{"req_legacy", "req_old_email"}) {
			t.Fatalf("search by current email missed old account records: %v", ids)
		}
	}
	var options struct{ Accounts []struct{ Name string } }
	get("/api/requests/options", &options)
	if len(options.Accounts) != 1 || options.Accounts[0].Name != email {
		t.Fatalf("history account options: %+v", options)
	}
	stored, ok := srv.History.Get("req_legacy")
	if !ok || stored.AccountName != generic {
		t.Fatalf("legacy history snapshot changed on read: %+v", stored)
	}
}

func TestCapturePreviewMasksBeforeCutting(t *testing.T) {
	srv, _ := newTestServer(t, "admin-fixture")
	const prefix = `{"id":9007199254740993,"password":"***","text":"`
	text := strings.Repeat("x", (32<<10)-len(prefix)-1)
	raw := `{"id":9007199254740993,"password":"fixture","text":"` + text + `中"}`
	rec := history.Record{RequestID: "req_preview", Payload: json.RawMessage(raw)}
	for _, preview := range []bool{false, true} {
		req := httptest.NewRequest(http.MethodGet, fmt.Sprintf("/api/requests/req_preview/payload?preview=%t", preview), nil)
		w := httptest.NewRecorder()
		srv.handleRequestPayload(w, req, rec)
		var out struct {
			Payload struct {
				Client struct {
					Body    string `json:"body"`
					Bytes   int    `json:"body_bytes"`
					Preview bool   `json:"preview_truncated"`
				} `json:"client_request"`
				Body json.RawMessage `json:"body"`
			} `json:"payload"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil || w.Code != 200 {
			t.Fatalf("preview=%t: %d %v", preview, w.Code, err)
		}
		full := prefix + text + `中"}`
		want, parsed := full, full
		if preview {
			want, parsed = prefix+text, "null"
		}
		client := out.Payload.Client
		if client.Body != want || client.Bytes != len(full) || client.Preview != preview || string(out.Payload.Body) != parsed || string(rec.Payload) != raw {
			t.Fatalf("preview=%t: body %d, count %d, raw %d", preview, len(client.Body), client.Bytes, len(out.Payload.Body))
		}
	}
}
