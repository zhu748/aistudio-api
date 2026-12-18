package gateway

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"aistudioapi/internal/config"
	"aistudioapi/internal/requestctx"
	"aistudioapi/internal/transport"
	"aistudioapi/internal/waa"
	"aistudioapi/internal/wire"
)

func TestPrepareOmitsWireContentsAndRecordsSignedTiming(t *testing.T) {
	var gotPayload map[string]any
	signerSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := json.NewDecoder(r.Body).Decode(&gotPayload); err != nil {
			t.Errorf("decode signer payload: %v", err)
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"ok":        true,
			"proof":     "!test-proof",
			"poolState": "cold",
			"acquireMs": 1234,
			"mintMs":    12,
			"recreated": true,
			"headers":   map[string]string{"x-test": "1"},
		})
	}))
	defer signerSrv.Close()

	mgr := transport.NewManager()
	signer := waa.NewSigner(signerSrv.URL, "")
	sess := NewSession(mgr, signer)
	client := NewClient(sess, mgr, signer, &config.Settings{})
	defer client.Close()

	tracker := requestctx.NewTracker(time.Now())
	ctx := requestctx.WithTracker(context.Background(), tracker)

	txt := "hello signed timing"
	acc := SessionContext{
		AuthUser: "0",
		Tier:     "Pro_Trial",
		Cookies:  map[string]string{"SAPISID": "sapisid-val"},
	}
	prep, err := client.Prepare(ctx, &wire.Request{
		Model:    "gemini-2.5-flash",
		Contents: []*wire.Content{{Role: "user", Parts: []*wire.Part{{Text: &txt}}}},
	}, &GenerationOptions{Account: &acc})
	if err != nil {
		t.Fatalf("Prepare error: %v", err)
	}
	if _, hasWire := gotPayload["wireContents"]; hasWire {
		t.Fatalf("expected wireContents omitted when digest is sent, payload=%v", gotPayload)
	}
	if got := gotPayload["g1Tier"]; got != "TIER1" {
		t.Fatalf("g1Tier = %v, want TIER1", got)
	}
	if got := gotPayload["pagePrompt"]; got != txt {
		t.Fatalf("pagePrompt = %v, want %q", got, txt)
	}
	if prep.pagePrompt != txt {
		t.Fatalf("Prepared.pagePrompt = %q, want %q", prep.pagePrompt, txt)
	}

	var signedMsg string
	for _, ev := range tracker.Snapshot().Events {
		if ev.Stage == "signed" {
			signedMsg = ev.Message
		}
	}
	want := "请求签名完成 · cold · 重建 (acquire=1234ms, mint=12ms)"
	if signedMsg != want {
		t.Fatalf("signed event message = %q, want %q", signedMsg, want)
	}
}
