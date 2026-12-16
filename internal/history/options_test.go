package history

import (
	"fmt"
	"path/filepath"
	"reflect"
	"testing"
	"time"
)

func TestOptionsIncludesDistinctTailAndRunningRequests(t *testing.T) {
	store := New(filepath.Join(t.TempDir(), "history.sqlite3"), true, 7, 1000)
	defer store.Close()
	check := func(models, keys, accounts []string) {
		t.Helper()
		want := map[string]any{"models": models, "keys": keys, "accounts": accounts, "enabled": true, "history_days": 7}
		got, err := store.OptionsContext(t.Context())
		if err != nil || !reflect.DeepEqual(got, want) {
			t.Fatalf("options: %v, %v; want %v", got, err, want)
		}
		want["accounts"] = []string{}
		got, err = store.ModelKeyOptionsContext(t.Context())
		if err != nil || !reflect.DeepEqual(got, want) {
			t.Fatalf("dashboard options: %v, %v; want %v", got, err, want)
		}
	}
	check([]string{}, []string{}, []string{})
	now := float64(time.Now().Unix())
	store.Finish(Record{RequestID: "empty", StartedAt: now, Model: "models/", Result: "error"})
	var models, keys, accounts []string
	for i := range 130 {
		suffix := fmt.Sprintf("%03d", i)
		model, key, account := "m"+suffix, "k"+suffix, "a"+suffix
		models = append(models, model)
		keys = append(keys, key)
		accounts = append(accounts, account)
		store.Finish(Record{RequestID: suffix, StartedAt: now, Model: model, KeyID: key, AccountID: account, Result: "success"})
	}
	// Duplicate the last model with a prefix, but keep the running key and account.
	store.Begin(Record{RequestID: "active", StartedAt: now, Model: "models/m129", KeyID: "密钥", AccountID: "账号", Result: "running"})
	check(models, append(keys, "密钥"), append(accounts, "账号"))
	if removed, err := store.ClearContext(t.Context()); err != nil || removed != 131 {
		t.Fatalf("cleared %d finished rows, want 131: %v", removed, err)
	}
	check([]string{"m129"}, []string{"密钥"}, []string{"账号"})
}
