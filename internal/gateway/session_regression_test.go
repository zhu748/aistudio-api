package gateway

import (
	"context"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"sync"
	"testing"
	"time"

	"aistudioapi/internal/accounts"
	"aistudioapi/internal/transport"
	"aistudioapi/internal/waa"
	"aistudioapi/internal/wire"
)

func TestDiscoveryStopCancelsRefreshWaitingForItsTurn(t *testing.T) {
	discovery := NewDiscovery(nil)
	discovery.refreshing <- struct{}{}
	defer func() { <-discovery.refreshing }()
	discovery.StartBackgroundRefresh(context.Background())
	done := make(chan struct{})
	go func() {
		discovery.StopBackgroundRefresh()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("stopping discovery waited for an unrelated refresh")
	}
}

func TestActivationKeepsRegistryAndSessionInSync(t *testing.T) {
	store, err := accounts.NewStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"broken", "a", "b"} {
		if err := store.Create(accounts.Meta{ID: id, Enabled: true}, map[string]string{"SAPISID": id}); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Remove(store.AuthPath("broken")); err != nil {
		t.Fatal(err)
	}
	session := NewSession(nil, nil)
	if _, err := session.ActivateAccount(store, "broken"); err == nil || store.ActiveID() != "" || session.Context().AuthFile != "" {
		t.Fatalf("failed switch changed state: err=%v active=%q", err, store.ActiveID())
	}
	var wg sync.WaitGroup
	for range 8 {
		for _, id := range []string{"a", "b"} {
			wg.Go(func() {
				if _, err := session.ActivateAccount(store, id); err != nil {
					t.Error(err)
				}
			})
		}
	}
	wg.Wait()
	active, ctx := store.ActiveID(), session.Context()
	if ctx.AuthFile != store.AuthPath(active) || ctx.Cookies["SAPISID"] != active {
		t.Fatalf("session does not match persisted active account %q", active)
	}
}

func TestCookieRotationReloadsActiveSiblingsOwnJar(t *testing.T) {
	store, err := accounts.NewStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	group := "shared"
	for _, id := range []string{"source", "active"} {
		meta := accounts.Meta{ID: id, Enabled: true, CookieID: &group}
		if err := store.Create(meta, map[string]string{"SAPISID": "shared", "SID": id, "__Secure-1PSIDTS": "old"}); err != nil {
			t.Fatal(err)
		}
	}
	session := NewSession(nil, nil)
	if _, err := session.ActivateAccount(store, "active"); err != nil {
		t.Fatal(err)
	}
	before, err := store.LoadCookies("source")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := session.CommitCookieRotation(store, "source", before, map[string]string{"__Secure-1PSIDTS": "fresh"}); err != nil {
		t.Fatal(err)
	}
	want := map[string]string{"SAPISID": "shared", "SID": "active", "__Secure-1PSIDTS": "fresh"}
	if !maps.Equal(session.Context().Cookies, want) {
		t.Fatal("active session lost its account-specific cookies during sibling rotation")
	}
}

func TestPreparedRequestUsesCapturedAccountAfterSwitch(t *testing.T) {
	store, err := accounts.NewStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	a := accounts.Meta{ID: "paid", AuthUser: "2", Enabled: true, Tier: "Pro"}
	b := accounts.Meta{ID: "free", AuthUser: "0", Enabled: true, Tier: "Free"}
	for _, meta := range []accounts.Meta{a, b} {
		if err := store.Create(meta, map[string]string{"SAPISID": meta.ID + "-cookie"}); err != nil {
			t.Fatal(err)
		}
	}
	mock := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"ok":true,"proof":"fixture"}`))
	}))
	defer mock.Close()
	manager := transport.NewManager()
	signer := waa.NewSigner(mock.URL, "")
	session := NewSession(manager, signer)
	session.SetGlobalProxy("http://previous-proxy.example:8080")
	captured, err := session.AccountContext(store.AuthPath(a.ID), &a)
	if err != nil {
		t.Fatal(err)
	}
	if err := session.TransitionToAccount(store.AuthPath(b.ID), &b); err != nil {
		t.Fatal(err)
	}
	session.SetGlobalProxy("http://new-proxy.example:8080")
	session.SetCookiesFor(store.AuthPath(a.ID), map[string]string{"SAPISID": "old-rotation"})
	session.SetTierFor(store.AuthPath(a.ID), "Pro")
	client := NewClient(session, manager, signer, nil)
	req := &wire.Request{Model: "models/gemini-3.8-flash"}
	prepared, err := client.Prepare(context.Background(), req, &GenerationOptions{Account: &captured})
	if err != nil {
		t.Fatal(err)
	}
	if prepared.AuthFile != store.AuthPath(a.ID) || prepared.AuthUser != "2" || prepared.Tier != "Pro" ||
		prepared.Cookies["SAPISID"] != "paid-cookie" || prepared.Proxy != "http://previous-proxy.example:8080" {
		t.Fatalf("prepared attempt mixed account credentials: %+v", prepared)
	}
	live := session.Context()
	if live.Cookies["SAPISID"] != "free-cookie" || live.Tier != "Free" {
		t.Fatalf("old updates modified the current account: %+v", live)
	}
}

func TestEmptySessionSnapshotDoesNotShareItsCookieMap(t *testing.T) {
	session := &Session{}
	session.SetCookies(map[string]string{})
	snapshot := session.Context()
	snapshot.Cookies["test"] = "snapshot-only"
	if len(session.Cookies()) != 0 {
		t.Fatal("editing an initially empty snapshot changed the live session")
	}
}
