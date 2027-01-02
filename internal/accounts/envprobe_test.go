package accounts

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"aistudioapi/internal/transport"
)

func TestProbeGoogleAccountsSkips403AndTripsBreaker(t *testing.T) {
	var tierCalls atomic.Int32
	var listHandler atomic.Value
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/list":
			fn := listHandler.Load().(func(string) int)
			w.WriteHeader(fn(r.Header.Get("X-Goog-AuthUser")))
		case "/tier":
			tierCalls.Add(1)
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("[]"))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	origList, origTier, origEmails := transport.ListModelsURL, transport.BenefitTierURL, probeEmailsFn
	transport.ListModelsURL = srv.URL + "/list"
	transport.BenefitTierURL = srv.URL + "/tier"
	probeEmailsFn = func(context.Context, map[string]string, string, string) map[string]string {
		return map[string]string{"1": "u1@example.com"}
	}
	t.Cleanup(func() {
		transport.ListModelsURL = origList
		transport.BenefitTierURL = origTier
		probeEmailsFn = origEmails
	})

	cookies := map[string]string{"SID": "sid", "SAPISID": "sapi"}

	// u/0=403 (skipped, no tier probe), u/1=200 (kept), u/2=401 (stops).
	listHandler.Store(func(u string) int {
		switch u {
		case "0":
			return http.StatusForbidden
		case "1":
			return http.StatusOK
		default:
			return http.StatusUnauthorized
		}
	})
	got := ProbeGoogleAccountsInfinite(context.Background(), cookies, "")
	if len(got) != 1 || got[0].AuthUser != "1" || got[0].Email != "u1@example.com" {
		t.Fatalf("expected only u/1 after skipping 403 u/0, got %+v", got)
	}
	if tierCalls.Load() != 1 {
		t.Fatalf("expected tier probe called only for u/1, got %d", tierCalls.Load())
	}

	// Three consecutive 403s trip the breaker without collecting any forbidden slot.
	tierCalls.Store(0)
	listHandler.Store(func(u string) int {
		if u == "3" {
			return http.StatusOK
		}
		return http.StatusForbidden
	})
	got2 := ProbeGoogleAccountsInfinite(context.Background(), cookies, "")
	if len(got2) != 0 {
		t.Fatalf("expected empty result after 3 consecutive 403s, got %+v", got2)
	}
	if tierCalls.Load() != 0 {
		t.Fatalf("expected zero tier probes on 403 breaker trip, got %d", tierCalls.Load())
	}
}

func TestProbeGoogleAccountsDetailedCancellationAndErrors(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var u6Attempts atomic.Int32
	var mode atomic.Value // "cancel_on_6", "cancel_on_email_5", "flaky_502_on_6", "hard_502_on_6"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		u := r.Header.Get("X-Goog-AuthUser")
		switch r.URL.Path {
		case "/list":
			cur := mode.Load().(string)
			if u == "6" {
				if cur == "cancel_on_6" {
					cancel()
					w.WriteHeader(http.StatusOK)
					return
				}
				attempt := u6Attempts.Add(1)
				if cur == "flaky_502_on_6" && attempt == 1 {
					w.WriteHeader(http.StatusBadGateway)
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
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	origList, origTier, origEmails := transport.ListModelsURL, transport.BenefitTierURL, probeEmailsFn
	transport.ListModelsURL = srv.URL + "/list"
	transport.BenefitTierURL = srv.URL + "/tier"
	probeEmailsFn = func(_ context.Context, _ map[string]string, authUser, _ string) map[string]string {
		if mode.Load().(string) == "cancel_on_email_5" && authUser == "5" {
			cancel()
			return nil
		}
		return map[string]string{authUser: fmt.Sprintf("u%s@example.com", authUser)}
	}
	t.Cleanup(func() {
		transport.ListModelsURL = origList
		transport.BenefitTierURL = origTier
		probeEmailsFn = origEmails
	})

	cookies := map[string]string{"SID": "sid", "SAPISID": "sapi"}

	// 1. Cancellation during u/6 returns context.Canceled (not nil).
	mode.Store("cancel_on_6")
	got, err := ProbeGoogleAccountsDetailed(ctx, cookies, "")
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got err=%v (accounts=%d)", err, len(got))
	}
	if len(got) != 6 {
		t.Fatalf("expected 6 accounts collected before cancel, got %d", len(got))
	}

	// 2. Cancellation during u/5 email lookup must not append half-probed u/5.
	ctx, cancel = context.WithCancel(context.Background())
	defer cancel()
	mode.Store("cancel_on_email_5")
	got, err = ProbeGoogleAccountsDetailed(ctx, cookies, "")
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled during email lookup, got err=%v", err)
	}
	if len(got) != 5 {
		t.Fatalf("expected 5 complete accounts (u/5 excluded), got %d", len(got))
	}

	// 3. Single transient 502 on u/6 retries once and imports all 8 accounts.
	u6Attempts.Store(0)
	mode.Store("flaky_502_on_6")
	got, err = ProbeGoogleAccountsDetailed(context.Background(), cookies, "")
	if err != nil {
		t.Fatalf("expected flaky 502 to recover on retry, got err=%v", err)
	}
	if len(got) != 8 {
		t.Fatalf("expected all 8 accounts after retry, got %d", len(got))
	}
	if u6Attempts.Load() != 2 {
		t.Fatalf("expected 2 attempts for u/6, got %d", u6Attempts.Load())
	}

	// 4. Persistent 502 on u/6 returns HTTPStatusError instead of silently truncating to 6.
	u6Attempts.Store(0)
	mode.Store("hard_502_on_6")
	got, err = ProbeGoogleAccountsDetailed(context.Background(), cookies, "")
	var statusErr *HTTPStatusError
	if !errors.As(err, &statusErr) || statusErr.Status != http.StatusBadGateway {
		t.Fatalf("expected HTTPStatusError 502, got err=%v (accounts=%d)", err, len(got))
	}
	if len(got) != 6 {
		t.Fatalf("expected 6 accounts before hard 502, got %d", len(got))
	}
}

func TestProbeGoogleAccountsCachesMultiAccountEmailWidget(t *testing.T) {
	var emailHits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/list":
			u := r.Header.Get("X-Goog-AuthUser")
			if u == "8" {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			w.WriteHeader(http.StatusOK)
		case "/tier":
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("[]"))
		case "/u/0/widget/account":
			emailHits.Add(1)
			w.Header().Set("Content-Type", "text/html")
			for i := 0; i < 8; i++ {
				fmt.Fprintf(w, `<div data-au="%d" data-email="user%d@example.com"></div>`, i, i)
			}
		default:
			if r.URL.Path != "" {
				emailHits.Add(1)
			}
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	origList, origTier, origWidget, origChat, origEmails := transport.ListModelsURL, transport.BenefitTierURL, AccountWidgetURLFormat, AIStudioNewChatURLFormat, probeEmailsFn
	transport.ListModelsURL = srv.URL + "/list"
	transport.BenefitTierURL = srv.URL + "/tier"
	AccountWidgetURLFormat = srv.URL + "/u/%s/widget/account"
	AIStudioNewChatURLFormat = srv.URL + "/u/%s/prompts/new_chat"
	probeEmailsFn = nil
	t.Cleanup(func() {
		transport.ListModelsURL = origList
		transport.BenefitTierURL = origTier
		AccountWidgetURLFormat = origWidget
		AIStudioNewChatURLFormat = origChat
		probeEmailsFn = origEmails
	})

	got, err := ProbeGoogleAccountsDetailed(context.Background(), map[string]string{"SID": "sid", "SAPISID": "sapi"}, "")
	if err != nil {
		t.Fatalf("unexpected probe error: %v", err)
	}
	if len(got) != 8 {
		t.Fatalf("expected 8 accounts, got %d", len(got))
	}
	for i, acct := range got {
		want := fmt.Sprintf("user%d@example.com", i)
		if acct.Email != want {
			t.Fatalf("account %d email = %q, want %q", i, acct.Email, want)
		}
	}
	if emailHits.Load() != 1 {
		t.Fatalf("expected 1 widget fetch for all 8 accounts, got %d", emailHits.Load())
	}
}
