package accounts

import (
	"context"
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
