package history

import (
	"fmt"
	"reflect"
	"testing"
	"time"
)

func TestOptionsIncludesDistinctTailAndRunningRequests(t *testing.T) {
	store := newTestHistory(t, 7, 1000)
	check := func(models, keys []string) {
		t.Helper()
		want := map[string]any{"models": models, "keys": keys, "accounts": []string{}, "enabled": true, "history_days": 7}
		got, err := store.ModelKeyOptionsContext(t.Context())
		if err != nil || !reflect.DeepEqual(got, want) {
			t.Fatalf("dashboard options: %v, %v; want %v", got, err, want)
		}
	}
	check([]string{}, []string{})
	now := float64(time.Now().Unix())
	store.Finish(Record{RequestID: "empty", StartedAt: now, Model: "models/", Result: "error"})
	var models, keys []string
	for i := range 130 {
		suffix := fmt.Sprintf("%03d", i)
		model, key, account := "m"+suffix, "k"+suffix, "a"+suffix
		models = append(models, model)
		keys = append(keys, key)
		store.Finish(Record{RequestID: suffix, StartedAt: now, Model: model, KeyID: key, AccountID: account, Result: "success"})
	}
	// Include the running key and deduplicate its model. Never suggest historical account IDs.
	store.Begin(Record{RequestID: "active", StartedAt: now, Model: "models/m129", KeyID: "密钥", AccountID: "账号", Result: "running"})
	check(models, append(keys, "密钥"))
	if removed, err := store.ClearContext(t.Context()); err != nil || removed != 131 {
		t.Fatalf("cleared %d finished rows, want 131: %v", removed, err)
	}
	check([]string{"m129"}, []string{"密钥"})
}

func TestModelKeyOptionsUseOnePrefixAndSurfaceReadErrors(t *testing.T) {
	s := newTestHistory(t, 7, 1000)
	now := float64(time.Now().Unix())
	for i, model := range []string{"z", "models/z", "models/", "models/models/a", "models/a", "a"} {
		s.Finish(Record{RequestID: fmt.Sprint(i), StartedAt: now, Model: model, KeyID: "models/a", Result: "success"})
	}
	got, err := s.ModelKeyOptionsContext(t.Context())
	if err != nil || !reflect.DeepEqual(got["models"], []string{"a", "models/a", "z"}) ||
		!reflect.DeepEqual(got["keys"], []string{"models/a"}) {
		t.Fatalf("model / key normalization: %v, %v", got, err)
	}
	// Inject a read failure without closing the pool under the background
	// retention worker. Store.Close would instead detach the database.
	s.stopCleanup()
	if err := s.db.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := s.ModelKeyOptionsContext(t.Context()); err == nil {
		t.Fatal("closed database reported successful empty choices")
	}
}
