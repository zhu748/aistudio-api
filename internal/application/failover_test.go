package application

import (
	"net/http"
	"os"
	"testing"

	"aistudioapi/internal/accounts"
	"aistudioapi/internal/gateway"
	"aistudioapi/internal/rotator"
)

func newFailoverPool(t *testing.T, ids ...string) *accounts.Store {
	store, err := accounts.NewStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range ids {
		err := store.Create(accounts.Meta{ID: id, Enabled: true}, map[string]string{"SID": id, "SIDCC": "initial"})
		if err != nil {
			t.Fatal(err)
		}
	}
	return store
}

func TestDelayedSetCookieAfterRotation(t *testing.T) {
	store := newFailoverPool(t, "a")
	session := gateway.NewSession(nil, nil)
	session.BindStore(store)
	if _, err := session.ActivateAccount(store, "a"); err != nil {
		t.Fatal(err)
	}
	old := session.Context()
	if _, err := session.CommitCookieRotation(store, "a", old.Cookies, map[string]string{"SIDCC": "fresh"}); err != nil {
		t.Fatal(err)
	}
	if session.Context().Cookies["SIDCC"] != "fresh" {
		t.Fatal("rotation failed")
	}
	session.ObserveSetCookies(old.AuthFile, old.Cookies, http.Header{"Set-Cookie": {"SIDCC=late; Path=/"}})
	session.Close()
	saved, err := store.LoadCookies("a")
	if err != nil {
		t.Fatal(err)
	}
	if saved["SIDCC"] != "fresh" || session.Context().Cookies["SIDCC"] != "fresh" {
		t.Errorf("late reply overwrote rotation: live=%s disk=%s", session.Context().Cookies["SIDCC"], saved["SIDCC"])
	}
}

func TestFailoverSkipsUnreadableCandidate(t *testing.T) {
	store := newFailoverPool(t, "a", "b", "c")
	rot := rotator.New(store, "", false)
	session := gateway.NewSession(nil, nil)
	service := NewService(store, rot, &gateway.Client{Session: session}, nil, nil)
	if _, err := session.ActivateAccount(store, "a"); err != nil {
		t.Fatal(err)
	}
	rot.RecordRateLimited("a", "m")
	if err := os.Rename(store.AuthPath("b"), store.AuthPath("b")+".bak"); err != nil {
		t.Fatal(err)
	}
	got, _, err := service.captureAccount("m", retryAccount{})
	if err != nil || got.ID != "c" {
		t.Errorf("c available=%t, selected=%q err=%v", rot.IsAccountAvailable("c", "m"), got.ID, err)
	}
}

func TestSharedQuotaCooldownReportAndReset(t *testing.T) {
	store := newFailoverPool(t, "a")
	rot := rotator.New(store, "", false)
	rot.SetQuotaSiblingsProvider(func(string) []string { return []string{"m", "n"} })
	rot.RecordOutcome("a", "m", true, nil)
	rot.RecordRateLimited("a", "n")
	before := rot.AllStats()["a"]["today_models"].(map[string]any)["m"].(map[string]any)
	if before["is_available"] != false || before["cooldown_remaining"].(int) <= 0 {
		t.Errorf("missing shared cooldown: %v", before)
	}
	touched := rot.ClearCooldown("a", "m")
	row := rot.AllStats()["a"]["today_models"].(map[string]any)["m"].(map[string]any)
	if !rot.IsAccountAvailable("a", "m") {
		t.Errorf("touched=%v available=%v remaining=%v", touched, row["is_available"], row["cooldown_remaining"])
	}
}

func TestRetryKeepsSelectedAccountAfterConcurrentSwitch(t *testing.T) {
	store := newFailoverPool(t, "a", "b", "c")
	session := gateway.NewSession(nil, nil)
	service := NewService(store, rotator.New(store, "", false), &gateway.Client{Session: session}, nil, nil)
	if _, err := session.ActivateAccount(store, "a"); err != nil {
		t.Fatal(err)
	}
	var next retryAccount
	if !service.switchForRetry(&next, "m", "a", nil, true, false) {
		t.Fatal("switch failed")
	}
	selected := next.id
	other := "c"
	if selected == "c" {
		other = "b"
	}
	if _, err := session.ActivateAccount(store, other); err != nil {
		t.Fatal(err)
	}
	serving, sess, err := service.captureAccount("m", next)
	if err != nil || serving.ID != selected || sess.Cookies["SID"] != selected {
		t.Fatalf("selected %s got %s err=%v", selected, serving.ID, err)
	}
}
