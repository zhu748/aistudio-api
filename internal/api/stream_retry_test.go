package api

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"

	"aistudioapi/internal/accounts"
	"aistudioapi/internal/config"
	"aistudioapi/internal/transport"
	"aistudioapi/internal/waa"
	"aistudioapi/internal/wire"
)

func TestGenerationRetriesAlternateAccountsWithinOneBudget(t *testing.T) {
	for _, tt := range []struct {
		name         string
		stream       bool
		maxAttempts  int
		statuses     []int
		accountIDs   []string
		wantAccounts []string
		wantStatus   int
		partial      bool
	}{
		{"unary uses fresh backup", false, 5, []int{503, 200}, []string{"a", "b"}, []string{"a", "b"}, 200, false},
		{"single account retries itself", true, 5, []int{503, 200}, []string{"a"}, []string{"a", "a"}, 200, false},
		{"alternating does not reset budget", true, 5, []int{503, 502, 504}, []string{"a", "b"}, []string{"a", "b", "a"}, 504, false},
		{"configured budget", true, 2, []int{503, 503}, []string{"a", "b"}, []string{"a", "b"}, 503, false},
		{"content prevents replay", true, 5, []int{200}, []string{"a", "b"}, []string{"a"}, 200, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			srv, _ := newTestServer(t, "")
			if err := config.Update(func(doc map[string]any) error {
				doc["rotator"] = map[string]any{"max_retries": tt.maxAttempts}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			for _, id := range tt.accountIDs {
				if err := srv.Store.Create(accounts.Meta{ID: id, Enabled: true}, map[string]string{"SAPISID": "cookie-" + id}); err != nil {
					t.Fatal(err)
				}
			}
			text, reason := "fixture answer", wire.FinishStop
			if tt.partial {
				reason = wire.FinishContinuing
			}
			candidate := make([]any, wire.CandFinishReason+1)
			candidate[0] = (&wire.Content{Role: "model", Parts: []*wire.Part{{Text: &text}}}).ToWire()
			candidate[wire.CandFinishReason] = reason
			encoded, err := json.Marshal([]any{[]any{candidate}})
			if err != nil {
				t.Fatal(err)
			}
			var mu sync.Mutex
			var usedCookies, signedCookies []string
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				attempt := len(usedCookies)
				usedCookies = append(usedCookies, r.Header.Get("Cookie"))
				mu.Unlock()
				if attempt >= len(tt.statuses) {
					http.Error(w, "unexpected attempt", http.StatusInternalServerError)
					return
				}
				if status := tt.statuses[attempt]; status != http.StatusOK {
					http.Error(w, "temporary upstream response", status)
					return
				}
				w.Header().Set("Content-Type", "application/json")
				if tt.partial {
					w.Header().Set("Content-Length", strconv.Itoa(len(encoded)+25))
					_, _ = fmt.Fprintf(w, "[[%s,", encoded)
					return
				}
				_, _ = fmt.Fprintf(w, "[[%s]]", encoded)
			}))
			defer upstream.Close()
			signer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var request struct{ Cookies string }
				_ = json.NewDecoder(r.Body).Decode(&request)
				mu.Lock()
				signedCookies = append(signedCookies, request.Cookies)
				mu.Unlock()
				_, _ = w.Write([]byte(`{"ok":true,"proof":"fixture"}`))
			}))
			defer signer.Close()
			srv.Client.Signer = waa.NewSigner(signer.URL, "")
			previous := transport.GenerateContentURL
			transport.GenerateContentURL = upstream.URL
			defer func() { transport.GenerateContentURL = previous }()

			body := fmt.Sprintf(`{"model":"gemini-3.8-flash","stream":%t,"messages":[{"role":"user","content":"test"}]}`, tt.stream)
			res := modelRequest(srv.Handler(), "/v1/chat/completions", strings.NewReader(body))
			row, ok := srv.History.Get(res.Header().Get("X-Request-ID"))
			if res.Code != tt.wantStatus || !ok {
				t.Fatalf("expected HTTP %d and request history, got %d %q", tt.wantStatus, res.Code, res.Body.String())
			}
			if tt.wantStatus == 200 && !strings.Contains(res.Body.String(), text) {
				t.Fatalf("expected visible upstream text, got %q", res.Body.String())
			}
			if tt.partial && (!strings.Contains(res.Body.String(), `"code":502`) || strings.Contains(res.Body.String(), "data: [DONE]")) {
				t.Fatalf("cut stream was not reported as an error: %q", res.Body.String())
			}
			var accounts []string
			for _, attempt := range row.Attempts {
				accounts = append(accounts, attempt.AccountID)
			}
			mu.Lock()
			defer mu.Unlock()
			if !slices.Equal(accounts, tt.wantAccounts) || len(usedCookies) != len(tt.wantAccounts) {
				t.Fatalf("attempt history=%v, upstream calls=%d, want %v", accounts, len(usedCookies), tt.wantAccounts)
			}
			for i, id := range tt.wantAccounts {
				if !strings.Contains(usedCookies[i], "SAPISID=cookie-"+id) {
					t.Fatalf("attempt %d used cookies from the wrong account", i+1)
				}
			}
			for _, id := range tt.wantAccounts {
				if !slices.ContainsFunc(signedCookies, func(cookies string) bool { return strings.Contains(cookies, "SAPISID=cookie-"+id) }) {
					t.Fatalf("signer never used credentials from account %s", id)
				}
			}
		})
	}
}
