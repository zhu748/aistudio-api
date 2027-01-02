package aistudio

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Mag1cFall/AIStudio2API/internal/camoufoxnative"
)

type stubWorkerRuntime struct {
	headers http.Header
}

func (s *stubWorkerRuntime) Proof(context.Context, string, string) (string, error) {
	return "!proof", nil
}
func (s *stubWorkerRuntime) RunProof(context.Context, string, string) (string, error) {
	return "!proof", nil
}
func (s *stubWorkerRuntime) SubmitProof(context.Context, string, string, int) (string, error) {
	return "!proof", nil
}
func (s *stubWorkerRuntime) RerunProof(context.Context, string, int) (string, error) {
	return "!proof", nil
}
func (s *stubWorkerRuntime) ProtocolHeaders(context.Context) (http.Header, error) {
	if s.headers != nil {
		return s.headers.Clone(), nil
	}
	return http.Header{}, nil
}
func (s *stubWorkerRuntime) PageCatalog() camoufoxnative.PageCatalog {
	return camoufoxnative.PageCatalog{}
}
func (s *stubWorkerRuntime) SendProtected(context.Context, string, http.Header, []byte) (*camoufoxnative.ProtectedResponse, error) {
	return nil, nil
}
func (s *stubWorkerRuntime) StorageCookies(context.Context) ([]byte, error) { return []byte("[]"), nil }
func (s *stubWorkerRuntime) StorageState(context.Context) (StorageState, error) {
	return StorageState{}, nil
}
func (s *stubWorkerRuntime) MergeSetCookieHeaders(context.Context, []string, string) error {
	return nil
}
func (s *stubWorkerRuntime) Reload(context.Context) (workerRuntime, error) { return s, nil }
func (s *stubWorkerRuntime) Close() error                                  { return nil }

func TestArrayElementSpanSparseAndMalformed(t *testing.T) {
	invalidCases := []struct {
		name  string
		body  string
		index int
	}{
		{name: "leading empty slot", body: `[,1]`, index: 0},
		{name: "middle empty slot", body: `[1,,2]`, index: 1},
		{name: "trailing empty slot", body: `[1,]`, index: 1},
		{name: "spaced empty slot", body: `[ 1 , , 2 ]`, index: 1},
		{name: "object root", body: `{"a":1,"b":2}`, index: 0},
		{name: "negative index", body: `[1,2]`, index: -1},
		{name: "out of range", body: `[1,2]`, index: 3},
		{name: "truncated", body: `[1,2`, index: 1},
	}
	for _, tc := range invalidCases {
		t.Run(tc.name, func(t *testing.T) {
			start, end, err := arrayElementSpan([]byte(tc.body), tc.index)
			if err == nil {
				t.Fatalf("expected error for %q index %d, got span [%d:%d]", tc.body, tc.index, start, end)
			}
		})
	}

	// Verify valid extraction including nested structures and escaped strings
	body := `["models/gemini",[{"k":"a,b]\"c"}],null,null]`
	start, end, err := arrayElementSpan([]byte(body), 3)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if got := body[start:end]; got != "null" {
		t.Fatalf("got span %q, want %q", got, "null")
	}

	// Verify NativeWorker.Prepare returns an error instead of panicking on sparse array
	worker := &NativeWorker{runtime: &stubWorkerRuntime{}}
	_, err = worker.Prepare(context.Background(), ProtectedRequest{
		Body:       []byte(`[,1]`),
		ProofField: 1,
		Proof:      "!fixture-proof",
	})
	if err == nil {
		t.Fatal("expected Prepare to fail cleanly on sparse array empty slot")
	}
}

func TestMergeSetCookieHeadersRFC6265AndPrefixes(t *testing.T) {
	now := time.Now()
	state := StorageState{
		Cookies: []StateCookie{
			{
				Name:    "SAPISID",
				Value:   "orig-sapisid",
				Domain:  ".google.com",
				Path:    "/",
				Expires: -1,
				Secure:  true,
			},
			{
				Name:    "SEC_EXISTING",
				Value:   "keep-me",
				Domain:  "aistudio.google.com",
				Path:    "/",
				Expires: -1,
				Secure:  true,
			},
		},
	}

	// 1. Cross-domain poisoning from evil.com targeting .google.com MUST be rejected
	if err := state.MergeSetCookieHeaders(
		[]string{"SAPISID=poisoned; Domain=.google.com; Path=/; Secure"},
		"https://evil.com/page",
		now,
	); err == nil {
		t.Fatal("expected cross-domain Set-Cookie to be rejected")
	}
	if val, ok := state.CookieValue("SAPISID", "https://aistudio.google.com/", now); !ok || val != "orig-sapisid" {
		t.Fatalf("SAPISID was poisoned: ok=%v val=%q", ok, val)
	}

	// 2. Suffix spoofing (evilgoogle.com targeting google.com) MUST be rejected
	if err := state.MergeSetCookieHeaders(
		[]string{"NID=bad; Domain=google.com; Path=/"},
		"https://evilgoogle.com/",
		now,
	); err == nil {
		t.Fatal("expected suffix-spoofing Set-Cookie to be rejected")
	}

	// 3. Public suffix domain (.com / co.uk) MUST be rejected
	if err := state.MergeSetCookieHeaders(
		[]string{"SID=bad; Domain=.com; Path=/"},
		"https://aistudio.google.com/",
		now,
	); err == nil {
		t.Fatal("expected TLD Set-Cookie to be rejected")
	}
	if err := state.MergeSetCookieHeaders(
		[]string{"SID=bad; Domain=co.uk; Path=/"},
		"https://example.co.uk/",
		now,
	); err == nil {
		t.Fatal("expected multi-label public suffix Set-Cookie to be rejected")
	}

	// 4. __Secure- requires HTTPS + Secure attribute
	if err := state.MergeSetCookieHeaders(
		[]string{"__Secure-1PSID=bad; Domain=.google.com; Path=/"},
		"https://aistudio.google.com/",
		now,
	); err == nil {
		t.Fatal("expected __Secure- cookie without Secure flag to be rejected")
	}
	if err := state.MergeSetCookieHeaders(
		[]string{"__Secure-1PSID=bad; Domain=.google.com; Path=/; Secure"},
		"http://aistudio.google.com/",
		now,
	); err == nil {
		t.Fatal("expected __Secure- cookie over HTTP to be rejected")
	}

	// 5. __Host- requires HTTPS + Secure + Path=/ + NO Domain attribute
	if err := state.MergeSetCookieHeaders(
		[]string{"__Host-X=bad; Domain=aistudio.google.com; Path=/; Secure"},
		"https://aistudio.google.com/",
		now,
	); err == nil {
		t.Fatal("expected __Host- cookie with Domain attribute to be rejected")
	}
	if err := state.MergeSetCookieHeaders(
		[]string{"__Host-X=bad; Path=/prompts; Secure"},
		"https://aistudio.google.com/prompts",
		now,
	); err == nil {
		t.Fatal("expected __Host- cookie with non-root Path to be rejected")
	}
	if err := state.MergeSetCookieHeaders(
		[]string{"__Host-OK=good; Path=/; Secure; HttpOnly"},
		"https://aistudio.google.com/prompts/new_chat",
		now,
	); err != nil {
		t.Fatalf("expected valid __Host- cookie to succeed, got %v", err)
	}
	if val, ok := state.CookieValue("__Host-OK", "https://aistudio.google.com/", now); !ok || val != "good" {
		t.Fatalf("valid __Host- cookie missing: ok=%v val=%q", ok, val)
	}

	// 6. Non-HTTPS origin cannot overwrite existing Secure cookie
	if err := state.MergeSetCookieHeaders(
		[]string{"SEC_EXISTING=downgraded; Path=/"},
		"http://aistudio.google.com/",
		now,
	); err == nil {
		t.Fatal("expected HTTP overwrite of Secure cookie to be rejected")
	}
	if val, ok := state.CookieValue("SEC_EXISTING", "https://aistudio.google.com/", now); !ok || val != "keep-me" {
		t.Fatalf("Secure cookie was overwritten over HTTP: ok=%v val=%q", ok, val)
	}

	// 7. Mixed batch rejects bad entry while preserving valid sibling entries
	err := state.MergeSetCookieHeaders([]string{
		"EVIL=1; Domain=.other.com; Path=/",
		"__Secure-GOOD=ok; Domain=.google.com; Path=/; Secure; HttpOnly",
	}, "https://alkalimakersuite-pa.clients6.google.com/$rpc/test", now)
	if err == nil {
		t.Fatal("expected error reported for invalid header in mixed batch")
	}
	if val, ok := state.CookieValue("__Secure-GOOD", "https://aistudio.google.com/", now); !ok || val != "ok" {
		t.Fatalf("valid sibling cookie in mixed batch was not merged: ok=%v val=%q", ok, val)
	}
}

func TestAllowedGoogleURLs(t *testing.T) {
	allowedRPC := []string{
		"https://alkalimakersuite-pa.clients6.google.com/$rpc/google.internal.alkali.applications.makersuite.v1.MakerSuiteService/GenerateContent",
		"https://waa-pa.clients6.google.com/$rpc/google.internal.waa.v1.Waa/Create",
		"https://aistudio.google.com/prompts/new_chat",
		"https://accounts.google.com/RotateCookies",
	}
	for _, u := range allowedRPC {
		if !IsAllowedGoogleRPCURL(u) {
			t.Fatalf("expected RPC URL to be allowed: %s", u)
		}
	}
	disallowedRPC := []string{
		"http://alkalimakersuite-pa.clients6.google.com/$rpc/test",
		"https://evil.com/steal",
		"https://evilgoogle.com/",
		"https://clients6.google.com.evil.com/",
		"https://user:pass@aistudio.google.com/",
		"https://127.0.0.1:8080/",
		"",
	}
	for _, u := range disallowedRPC {
		if IsAllowedGoogleRPCURL(u) {
			t.Fatalf("expected RPC URL to be rejected: %s", u)
		}
	}

	if !IsAllowedGoogleResourceURL("https://www.gstatic.com/images/logo.png") ||
		!IsAllowedGoogleResourceURL("https://lh3.googleusercontent.com/a/avatar") ||
		!IsAllowedGoogleResourceURL("https://aistudio.google.com/frame") {
		t.Fatal("expected Google resource domains to be allowed")
	}
	if IsAllowedGoogleResourceURL("http://www.gstatic.com/logo.png") ||
		IsAllowedGoogleResourceURL("https://gstatic.com.evil.com/x.png") ||
		IsAllowedGoogleResourceURL("https://169.254.169.254/latest/meta-data/") {
		t.Fatal("expected non-Google or HTTP resource URLs to be rejected")
	}
}

func TestLoadPageRejectsOversizedBodyAndResourceAllowlist(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		chunk := bytes.Repeat([]byte("A"), 1<<20)
		for range (maxPageBodyBytes >> 20) + 1 {
			if _, err := w.Write(chunk); err != nil {
				return
			}
		}
	}))
	defer srv.Close()

	rt := &goWAARuntime{client: srv.Client(), pageURL: srv.URL + "/prompts/new_chat"}
	_, err := rt.loadPage(context.Background())
	if err == nil || !strings.Contains(err.Error(), "大小限制") {
		t.Fatalf("expected oversized page body error, got %v", err)
	}

	// loadImage and loadFrame must reject non-Google HTTP/HTTPS hosts immediately
	if rt.loadImage(srv.URL + "/img.png") {
		t.Fatal("loadImage must reject non-Google URL")
	}
	if rt.loadFrame(srv.URL + "/frame") {
		t.Fatal("loadFrame must reject non-Google URL")
	}

	// Cancelled lifecycleCtx must prevent loadImage/loadFrame
	lctx, lcancel := context.WithCancel(context.Background())
	lcancel()
	rt.lifecycleCtx = lctx
	if rt.loadImage("https://www.gstatic.com/x.png") {
		t.Fatal("loadImage must return false when lifecycleCtx is cancelled")
	}
}
