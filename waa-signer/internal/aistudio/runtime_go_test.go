package aistudio

import (
	"context"
	"crypto/tls"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Mag1cFall/AIStudio2API/internal/camoufoxnative"
	"github.com/Mag1cFall/AIStudio2API/internal/waa"
	"github.com/Mag1cFall/fhttp/http2"
)

func newTestClientNoRedirect(srv *httptest.Server) *http.Client {
	client := srv.Client()
	client.CheckRedirect = func(_ *http.Request, _ []*http.Request) error {
		return http.ErrUseLastResponse
	}
	return client
}

func TestLoadPageDiagnostics(t *testing.T) {
	t.Run("servicerestricted redirect", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, "https://myaccount.google.com/restrictions/200?hl=en", http.StatusFound)
		}))
		defer srv.Close()

		rt := &goWAARuntime{client: newTestClientNoRedirect(srv), pageURL: srv.URL + "/prompts/new_chat"}
		_, err := rt.loadPage(context.Background())
		if err == nil || !strings.Contains(err.Error(), "servicerestricted") {
			t.Fatalf("expected servicerestricted error, got %v", err)
		}
	})

	t.Run("available regions redirect", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, "https://aistudio.google.com/docs/available-regions", http.StatusFound)
		}))
		defer srv.Close()

		rt := &goWAARuntime{client: newTestClientNoRedirect(srv), pageURL: srv.URL + "/prompts/new_chat"}
		_, err := rt.loadPage(context.Background())
		if !errors.Is(err, camoufoxnative.ErrRegionNotSupported) {
			t.Fatalf("expected ErrRegionNotSupported, got %v", err)
		}
	})

	t.Run("missing WIu0Nc includes title", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("<html><head><title>Account Restricted</title></head><body>no key</body></html>"))
		}))
		defer srv.Close()

		rt := &goWAARuntime{client: srv.Client(), pageURL: srv.URL + "/prompts/new_chat"}
		_, err := rt.loadPage(context.Background())
		if err == nil || !strings.Contains(err.Error(), "Account Restricted") {
			t.Fatalf("expected title in error, got %v", err)
		}
	})
}

func TestBrowserRoundTripperConcurrentHTTP2Streams(t *testing.T) {
	req1Entered := make(chan struct{})
	releaseReq1 := make(chan struct{})
	var req1Once sync.Once

	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/slow" {
			req1Once.Do(func() { close(req1Entered) })
			select {
			case <-releaseReq1:
			case <-r.Context().Done():
				return
			}
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("slow-ok"))
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("fast-ok"))
	}))
	srv.EnableHTTP2 = true
	srv.StartTLS()
	defer srv.Close()

	pool := &firefoxConnPool{
		dial: func(ctx context.Context, address string, _ bool, _ *connectionTiming) (net.Conn, error) {
			d := &tls.Dialer{
				Config: &tls.Config{
					InsecureSkipVerify: true,
					NextProtos:         []string{http2.NextProtoTLS},
				},
			}
			return d.DialContext(ctx, "tcp", address)
		},
		conns:       map[string][]*http2.ClientConn{},
		experienced: map[*http2.ClientConn]bool{},
		dialing:     map[string]int{},
		added:       make(chan struct{}),
	}
	pool.transport = &http2.Transport{
		ConnPool:                   pool,
		ConnectionFlow:             firefoxConnectionWindowUpdate,
		IdleConnTimeout:            browserIdleConnTimeout,
		InitialStreamID:            firefoxInitialStreamID,
		PingTimeout:                firefoxPingTimeout,
		PseudoHeaderOrder:          firefoxPseudoHeaderOrder,
		PushHandler:                &http2.DefaultPushHandler{},
		ReadIdleTimeout:            firefoxPingThreshold,
		Settings:                   firefoxHTTP2Settings,
		SettingsOrder:              firefoxHTTP2SettingsOrder,
		StrictMaxConcurrentStreams: true,
		StreamWindowUpdate:         firefoxStreamWindowUpdate,
		WindowUpdateThreshold:      firefoxWindowUpdateThreshold,
	}
	rt := &browserRoundTripper{
		preflights: map[string]preflightGrant{},
		transport:  pool.transport,
		pool:       pool,
	}
	defer rt.CloseIdleConnections()

	client := &http.Client{Transport: rt}
	req1Err := make(chan error, 1)
	go func() {
		resp, err := client.Post(srv.URL+"/slow", "application/json", strings.NewReader(`["slow"]`))
		if err != nil {
			req1Err <- err
			return
		}
		body, readErr := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if readErr != nil {
			req1Err <- readErr
			return
		}
		if string(body) != "slow-ok" {
			req1Err <- errors.New("unexpected slow body: " + string(body))
			return
		}
		req1Err <- nil
	}()

	select {
	case <-req1Entered:
	case <-time.After(3 * time.Second):
		t.Fatal("slow H2 request never reached test server")
	}

	// While slow request #1 is still blocked before response headers, fast request #2 must succeed concurrently!
	fastDone := make(chan error, 1)
	go func() {
		resp, err := client.Post(srv.URL+"/fast", "application/json", strings.NewReader(`["fast"]`))
		if err != nil {
			fastDone <- err
			return
		}
		body, readErr := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if readErr != nil {
			fastDone <- readErr
			return
		}
		if string(body) != "fast-ok" {
			fastDone <- errors.New("unexpected fast body: " + string(body))
			return
		}
		fastDone <- nil
	}()

	select {
	case err := <-fastDone:
		if err != nil {
			t.Fatalf("concurrent fast H2 request failed: %v", err)
		}
	case <-time.After(3 * time.Second):
		close(releaseReq1)
		t.Fatal("fast H2 request blocked waiting for slow H2 request on browserRoundTripper!")
	}

	close(releaseReq1)
	select {
	case err := <-req1Err:
		if err != nil {
			t.Fatalf("slow H2 request failed: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("slow H2 request did not finish after release")
	}
}

func TestRuntimeAuditRegressions(t *testing.T) {
	t.Run("StorageState preserves and clones Origins", func(t *testing.T) {
		rt := &goWAARuntime{
			storage: StorageState{
				Cookies: []StateCookie{{Name: "SAPISID", Value: "v", Domain: ".google.com", Path: "/", Expires: -1}},
				Origins: []StorageOrigin{{Origin: aiStudioOrigin, LocalStorage: []StorageItem{{Name: "k", Value: "v1"}}}},
			},
		}
		got, err := rt.StorageState(context.Background())
		if err != nil {
			t.Fatalf("StorageState error: %v", err)
		}
		if len(got.Origins) != 1 || len(got.Origins[0].LocalStorage) != 1 || got.Origins[0].LocalStorage[0].Value != "v1" {
			t.Fatalf("expected Origins preserved, got %+v", got.Origins)
		}
		got.Origins[0].LocalStorage[0].Value = "mutated"
		again, _ := rt.StorageState(context.Background())
		if again.Origins[0].LocalStorage[0].Value != "v1" {
			t.Fatal("StorageState did not deep-clone Origins")
		}
	})

	t.Run("Interpreter cache LRU bounds and allowlist", func(t *testing.T) {
		interpreterCacheMu.Lock()
		prevCache, prevOrd := interpreterCache, interpreterCacheOrd
		interpreterCache, interpreterCacheOrd = map[string]string{}, nil
		interpreterCacheMu.Unlock()
		defer func() {
			interpreterCacheMu.Lock()
			interpreterCache, interpreterCacheOrd = prevCache, prevOrd
			interpreterCacheMu.Unlock()
		}()

		for _, h := range []string{"h1", "h2", "h3", "h4", "h5"} {
			putCachedInterpreter(h, "js-"+h)
		}
		if _, ok := getCachedInterpreter("h1"); ok {
			t.Fatal("expected h1 evicted after inserting 5 items with cap 4")
		}
		if v, ok := getCachedInterpreter("h5"); !ok || v != "js-h5" {
			t.Fatalf("expected h5 cached, got ok=%v v=%q", ok, v)
		}

		// loadInterpreter must refuse non-Google InterpreterURL before making network calls.
		rt := &goWAARuntime{cacheDirectory: t.TempDir()}
		_, err := rt.loadInterpreter(context.Background(), waa.Challenge{
			InterpreterHash: "missinghash",
			InterpreterURL:  "https://127.0.0.1:9999/evil.js",
		})
		if err == nil || !strings.Contains(err.Error(), "白名单") {
			t.Fatalf("expected allowlist error for untrusted InterpreterURL, got %v", err)
		}
	})

	t.Run("corsRequestHeaders handles empty Content-Type slice", func(t *testing.T) {
		headers := http.Header{"Content-Type": {}}
		names := corsRequestHeaders(headers)
		if len(names) != 1 || names[0] != "content-type" {
			t.Fatalf("unexpected corsRequestHeaders output: %v", names)
		}
	})

	t.Run("MergeSetCookieHeaders avoids Max-Age overflow", func(t *testing.T) {
		now := time.Now()
		state := StorageState{}
		err := state.MergeSetCookieHeaders(
			[]string{"LONG=ok; Domain=.google.com; Path=/; Secure; Max-Age=99999999999"},
			"https://aistudio.google.com/",
			now,
		)
		if err != nil {
			t.Fatalf("MergeSetCookieHeaders error: %v", err)
		}
		if val, ok := state.CookieValue("LONG", "https://aistudio.google.com/", now); !ok || val != "ok" {
			t.Fatalf("expected huge Max-Age cookie valid, got ok=%v val=%q", ok, val)
		}
	})
}
