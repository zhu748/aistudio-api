package main

import (
	"context"
	"encoding/json"
	"math"
	"net/http"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Mag1cFall/AIStudio2API/internal/aistudio"
	"github.com/Mag1cFall/AIStudio2API/internal/camoufoxnative"
)

type fakePoolWorker struct {
	phase  aistudio.WorkerPhase
	state  aistudio.StorageState
	closed atomic.Bool
}

func (w *fakePoolWorker) State() aistudio.WorkerState {
	return aistudio.WorkerState{Phase: w.phase}
}

func (w *fakePoolWorker) ProofByDigest(context.Context, string, string) (string, http.Header, error) {
	return "!proof", http.Header{}, nil
}

func (w *fakePoolWorker) ProtocolHeaders(context.Context, string) (http.Header, error) {
	return http.Header{}, nil
}

func (w *fakePoolWorker) SendProtected(context.Context, aistudio.ProtectedRequest) (*aistudio.RPCResponse, error) {
	return &aistudio.RPCResponse{StatusCode: http.StatusOK}, nil
}

func (w *fakePoolWorker) BrowserStorageState(context.Context) (aistudio.StorageState, error) {
	return w.state, nil
}

func (w *fakePoolWorker) Close() error {
	w.closed.Store(true)
	return nil
}

func TestWorkerPoolSingleflightAgeAndCookieReuse(t *testing.T) {
	var created atomic.Int32
	gate := make(chan struct{})
	pool := NewWorkerPool(t.TempDir(), "", "en-US", "America/Los_Angeles", 4, 30*time.Minute)
	defer pool.CloseAll()
	pool.factory = func(_ context.Context, _ string, _ camoufoxnative.Options, st aistudio.StorageState) (poolWorker, error) {
		if created.Add(1) == 1 {
			<-gate
		}
		return &fakePoolWorker{phase: aistudio.WorkerReady, state: st}, nil
	}

	cookies1 := "SID=sid1; SAPISID=sapi1; SIDCC=cc1"
	var wg sync.WaitGroup
	states := make([]string, 2)
	errs := make([]error, 2)
	for i := range 2 {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			_, st, err := pool.AcquireWorker(context.Background(), cookies1, 0, "gemini-3.7-flash", "", false)
			states[idx], errs[idx] = st, err
		}(i)
	}
	time.Sleep(30 * time.Millisecond)
	close(gate)
	wg.Wait()
	if errs[0] != nil || errs[1] != nil {
		t.Fatalf("unexpected concurrent acquire errors: %v %v", errs[0], errs[1])
	}
	if created.Load() != 1 {
		t.Fatalf("expected singleflight to initialize 1 worker, got %d", created.Load())
	}

	// Rotating cookie update (SIDCC) must reuse the hot worker without cold start.
	cookiesRotated := "SID=sid1; SAPISID=sapi1; SIDCC=cc2"
	w, poolState, err := pool.AcquireWorker(context.Background(), cookiesRotated, 0, "gemini-3.7-flash", "", false)
	if err != nil || poolState != "hot" || created.Load() != 1 {
		t.Fatalf("expected hot reuse on rotating SIDCC, got state=%q created=%d err=%v", poolState, created.Load(), err)
	}

	// Aging beyond maxWorkerAge must recycle the hot worker.
	pool.mu.Lock()
	for _, e := range pool.entries {
		e.mu.Lock()
		e.createdAt = time.Now().Add(-maxWorkerAge - time.Minute)
		e.mu.Unlock()
	}
	pool.mu.Unlock()

	w2, poolState2, err := pool.AcquireWorker(context.Background(), cookiesRotated, 0, "gemini-3.7-flash", "", false)
	if err != nil || poolState2 != "cold" || created.Load() != 2 || w2 == w {
		t.Fatalf("expected aged worker to recreate, got state=%q created=%d err=%v", poolState2, created.Load(), err)
	}
	if !w.(*fakePoolWorker).closed.Load() {
		t.Fatal("expected old aged worker to be closed")
	}
}

func TestHelpersTierAuthUserProxyAndSSRF(t *testing.T) {
	for _, tc := range []string{"Pro", "Pro_Trial", "pro-trial", "protrial", "trial_pro", "TIER1"} {
		if got := normalizeTierHeader(tc); got != "TIER1" {
			t.Fatalf("normalizeTierHeader(%q) = %q, want TIER1", tc, got)
		}
	}
	if got := parseAuthUser(float64(-2)); got != 0 {
		t.Fatalf("parseAuthUser(-2) = %d, want 0", got)
	}
	if got := parseAuthUser(math.NaN()); got != 0 {
		t.Fatalf("parseAuthUser(NaN) = %d, want 0", got)
	}
	if got := parseAuthUser(math.Inf(1)); got != 0 {
		t.Fatalf("parseAuthUser(+Inf) = %d, want 0", got)
	}
	if got := parseAuthUser(1.5); got != 0 {
		t.Fatalf("parseAuthUser(1.5) = %d, want 0", got)
	}
	if got := parseAuthUser(json.Number("2")); got != 2 {
		t.Fatalf("parseAuthUser(json.Number(2)) = %d, want 2", got)
	}
	if got := parseAuthUser("3"); got != 3 {
		t.Fatalf("parseAuthUser(\"3\") = %d, want 3", got)
	}
	if got := normalizeProxySetting("direct"); got != "" {
		t.Fatalf("normalizeProxySetting(direct) = %q, want empty", got)
	}
	if got := redactProxyURL("socks5://user:supersecret@proxy.example:1080"); got == "socks5://user:supersecret@proxy.example:1080" {
		t.Fatalf("expected proxy password redacted, got %q", got)
	}
	if err := validateGoogleURL("https://alkalimakersuite-pa.clients6.google.com/test"); err != nil {
		t.Fatalf("expected google.com allowed, got %v", err)
	}
	if err := validateGoogleURL("http://alkalimakersuite-pa.clients6.google.com/test"); err == nil {
		t.Fatal("expected http:// Google URL rejected")
	}
	if err := validateGoogleURL("https://user:pass@aistudio.google.com/test"); err == nil {
		t.Fatal("expected userinfo Google URL rejected")
	}
	if err := validateGoogleURL("http://127.0.0.1:8080/internal"); err == nil {
		t.Fatal("expected loopback URL rejected by SSRF guard")
	}
}

func TestWorkerPoolSingleflightCancelAndReplaceDedup(t *testing.T) {
	var created atomic.Int32
	started := make(chan struct{})
	release := make(chan struct{})
	pool := NewWorkerPool(t.TempDir(), "", "en-US", "America/Los_Angeles", 4, 30*time.Minute)
	defer pool.CloseAll()
	pool.factory = func(ctx context.Context, _ string, _ camoufoxnative.Options, st aistudio.StorageState) (poolWorker, error) {
		if created.Add(1) == 1 {
			close(started)
			select {
			case <-release:
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
		return &fakePoolWorker{phase: aistudio.WorkerReady, state: st}, nil
	}

	cookies := "SID=sidA; SAPISID=sapiA; SIDCC=ccA"
	ctx1, cancel1 := context.WithCancel(context.Background())
	err1 := make(chan error, 1)
	go func() {
		_, _, err := pool.AcquireWorker(ctx1, cookies, 0, "gemini-3.7-flash", "", false)
		err1 <- err
	}()
	<-started

	// Waiter #2 joins the same singleflight init.
	w2Ch := make(chan poolWorker, 1)
	err2 := make(chan error, 1)
	go func() {
		w, _, err := pool.AcquireWorker(context.Background(), cookies, 0, "gemini-3.7-flash", "", false)
		w2Ch <- w
		err2 <- err
	}()
	time.Sleep(20 * time.Millisecond)

	// Canceling waiter #1 must NOT abort waiter #2's shared cold start.
	cancel1()
	if err := <-err1; err != context.Canceled {
		t.Fatalf("expected waiter #1 canceled, got %v", err)
	}
	close(release)
	if err := <-err2; err != nil {
		t.Fatalf("expected waiter #2 to succeed after waiter #1 canceled, got %v", err)
	}
	wFresh := <-w2Ch
	if created.Load() != 1 {
		t.Fatalf("expected 1 worker created, got %d", created.Load())
	}

	// AcquireWorkerReplacing with an already-superseded worker must reuse wFresh.
	oldFailed := &fakePoolWorker{phase: aistudio.WorkerFailed}
	wReused, state, err := pool.AcquireWorkerReplacing(context.Background(), cookies, 0, "gemini-3.7-flash", "", oldFailed)
	if err != nil || state != "hot" || wReused != wFresh || created.Load() != 1 {
		t.Fatalf("expected fresh worker reused without recreating, got state=%q same=%v created=%d err=%v", state, wReused == wFresh, created.Load(), err)
	}
	// AcquireWorkerReplacing matching the active worker must recreate it.
	wNext, state2, err := pool.AcquireWorkerReplacing(context.Background(), cookies, 0, "gemini-3.7-flash", "", wFresh)
	if err != nil || state2 != "cold" || wNext == wFresh || created.Load() != 2 {
		t.Fatalf("expected matching failed worker replaced, got state=%q same=%v created=%d err=%v", state2, wNext == wFresh, created.Load(), err)
	}
}

func TestWorkerPoolDoesNotEvictInitializingEntry(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	pool := NewWorkerPool(t.TempDir(), "", "en-US", "America/Los_Angeles", 1, 30*time.Minute)
	defer pool.CloseAll()
	pool.factory = func(ctx context.Context, _ string, _ camoufoxnative.Options, st aistudio.StorageState) (poolWorker, error) {
		close(started)
		select {
		case <-release:
			return &fakePoolWorker{phase: aistudio.WorkerReady, state: st}, nil
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}

	done1 := make(chan error, 1)
	go func() {
		_, _, err := pool.AcquireWorker(context.Background(), "SID=sid1; SAPISID=sapi1", 0, "gemini-3.7-flash", "", false)
		done1 <- err
	}()
	<-started

	// Pool capacity is 1 and the sole entry is initializing; a second account must fail rather than evict it.
	if _, _, err := pool.AcquireWorker(context.Background(), "SID=sid2; SAPISID=sapi2", 0, "gemini-3.7-flash", "", false); err == nil {
		close(release)
		t.Fatal("expected pool full error instead of evicting initializing entry")
	}
	close(release)
	if err := <-done1; err != nil {
		t.Fatalf("expected initializing entry to complete cleanly, got %v", err)
	}
}

func TestWorkerPoolSoleWaiterCancelAbortsBuild(t *testing.T) {
	started := make(chan struct{})
	buildCanceled := make(chan struct{})
	pool := NewWorkerPool(t.TempDir(), "", "en-US", "America/Los_Angeles", 2, 30*time.Minute)
	defer pool.CloseAll()
	pool.factory = func(ctx context.Context, _ string, _ camoufoxnative.Options, st aistudio.StorageState) (poolWorker, error) {
		close(started)
		<-ctx.Done()
		close(buildCanceled)
		return nil, ctx.Err()
	}

	ctx, cancel := context.WithCancel(context.Background())
	errCh := make(chan error, 1)
	go func() {
		_, _, err := pool.AcquireWorker(ctx, "SID=sidSolo; SAPISID=sapiSolo", 0, "gemini-3.7-flash", "", false)
		errCh <- err
	}()
	<-started
	cancel()

	select {
	case err := <-errCh:
		if err != context.Canceled {
			t.Fatalf("expected context.Canceled, got %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("AcquireWorker did not return promptly after sole waiter canceled")
	}
	select {
	case <-buildCanceled:
	case <-time.After(time.Second):
		t.Fatal("orphaned singleflight build was not canceled after sole waiter left")
	}
}
