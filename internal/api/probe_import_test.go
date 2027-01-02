package api

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"aistudioapi/internal/accounts"
	"aistudioapi/internal/transport"
)

func TestHandleProbeImportDoesNotSavePartialResults(t *testing.T) {
	var cancelReq atomic.Value
	var mode atomic.Value // "cancel_on_6", "hard_502_on_6", "ok_8"

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		u := r.Header.Get("X-Goog-AuthUser")
		switch r.URL.Path {
		case "/list":
			cur := mode.Load().(string)
			if u == "6" {
				if cur == "cancel_on_6" {
					if fn, ok := cancelReq.Load().(context.CancelFunc); ok && fn != nil {
						fn()
					}
					w.WriteHeader(http.StatusOK)
					return
				}
				if cur == "hard_502_on_6" {
					w.WriteHeader(http.StatusBadGateway)
					return
				}
			}
			if u == "8" {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			w.WriteHeader(http.StatusOK)
		case "/tier":
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("[]"))
		default:
			if strings.HasSuffix(r.URL.Path, "/widget/account") {
				w.Header().Set("Content-Type", "text/html")
				for i := 0; i < 8; i++ {
					fmt.Fprintf(w, `<div data-au="%d" data-email="user%d@example.com"></div>`, i, i)
				}
				return
			}
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer upstream.Close()

	origList := transport.ListModelsURL
	origTier := transport.BenefitTierURL
	origWidget := accounts.AccountWidgetURLFormat
	origChat := accounts.AIStudioNewChatURLFormat
	transport.ListModelsURL = upstream.URL + "/list"
	transport.BenefitTierURL = upstream.URL + "/tier"
	accounts.AccountWidgetURLFormat = upstream.URL + "/u/%s/widget/account"
	accounts.AIStudioNewChatURLFormat = upstream.URL + "/u/%s/prompts/new_chat"
	t.Cleanup(func() {
		transport.ListModelsURL = origList
		transport.BenefitTierURL = origTier
		accounts.AccountWidgetURLFormat = origWidget
		accounts.AIStudioNewChatURLFormat = origChat
	})

	body := `{"cookies":"SID=sid; SAPISID=sapi"}`

	// 1. Client cancels after u/0..u/5: nothing may be saved.
	srv, _ := newTestServer(t, "")
	mode.Store("cancel_on_6")
	ctx, cancel := context.WithCancel(context.Background())
	cancelReq.Store(cancel)
	req := httptest.NewRequest(http.MethodPost, "/api/accounts/probe-import", strings.NewReader(body)).WithContext(ctx)
	rec := httptest.NewRecorder()
	srv.handleProbeImport(rec, req)
	cancel()
	if rec.Code != 499 {
		t.Fatalf("expected 499 on canceled probe-import, got %d body=%s", rec.Code, rec.Body.String())
	}
	if got := len(srv.Store.List()); got != 0 {
		t.Fatalf("expected 0 saved accounts after cancel, got %d", got)
	}

	// 2. Upstream returns persistent 502 on u/6: nothing may be saved.
	srv2, _ := newTestServer(t, "")
	mode.Store("hard_502_on_6")
	req2 := httptest.NewRequest(http.MethodPost, "/api/accounts/probe-import", strings.NewReader(body))
	rec2 := httptest.NewRecorder()
	srv2.handleProbeImport(rec2, req2)
	if rec2.Code != http.StatusBadGateway {
		t.Fatalf("expected 502 on partial upstream failure, got %d body=%s", rec2.Code, rec2.Body.String())
	}
	if got := len(srv2.Store.List()); got != 0 {
		t.Fatalf("expected 0 saved accounts after partial 502, got %d", got)
	}

	// 3. Normal 8-account probe saves all 8 accounts.
	srv3, _ := newTestServer(t, "")
	mode.Store("ok_8")
	req3 := httptest.NewRequest(http.MethodPost, "/api/accounts/probe-import", strings.NewReader(body))
	rec3 := httptest.NewRecorder()
	srv3.handleProbeImport(rec3, req3)
	if rec3.Code != http.StatusOK {
		t.Fatalf("expected 200 on full 8-account import, got %d body=%s", rec3.Code, rec3.Body.String())
	}
	var resp struct {
		ImportedCount int `json:"imported_count"`
	}
	if err := json.Unmarshal(rec3.Body.Bytes(), &resp); err != nil {
		t.Fatalf("invalid json response: %v", err)
	}
	if resp.ImportedCount != 8 || len(srv3.Store.List()) != 8 {
		t.Fatalf("expected 8 imported accounts, got resp=%d store=%d", resp.ImportedCount, len(srv3.Store.List()))
	}
}
