package api

import (
	"encoding/json"
	"fmt"
	"net/url"
	"path/filepath"
	"reflect"
	"slices"
	"testing"
	"time"

	"aistudioapi/internal/accounts"
	"aistudioapi/internal/config"
	"aistudioapi/internal/history"
	"aistudioapi/internal/logging"
)

func TestHistorySearchCombinesCurrentAndStoredLabelsWithKeys(t *testing.T) {
	s, _ := newTestServer(t, "dashboard")
	const keyword = "Team!_%"
	email := keyword + "@example.test"
	for _, account := range []accounts.Meta{
		{ID: "one", Name: "ignored", Email: &email, Notes: "not a label"},
		{ID: "two", Name: " 名称 "},
	} {
		if err := s.Store.Create(account, nil); err != nil {
			t.Fatal(err)
		}
	}
	now := float64(time.Now().Unix())
	for _, row := range []history.Record{
		{RequestID: "current", AccountID: "one", Protocol: "openai"},
		{RequestID: "stored", AccountID: "deleted", AccountName: keyword, Protocol: "openai"},
		{RequestID: "key", KeyID: "id-team!_%", Protocol: "openai"},
		{RequestID: "not-literal", AccountName: "Team!abc", Protocol: "openai"},
		{RequestID: "other", AccountID: "one", Protocol: "claude"},
	} {
		row.StartedAt, row.Result = now, "success"
		s.History.Finish(row)
	}

	h := s.Handler()
	w := historyV2Request(h, "/api/requests/options", "dashboard")
	var options struct{ Accounts []map[string]string }
	want := []map[string]string{{"id": "one", "name": email}, {"id": "two", "name": "名称"}}
	if err := json.Unmarshal(w.Body.Bytes(), &options); w.Code != 200 || err != nil || !reflect.DeepEqual(options.Accounts, want) {
		t.Fatalf("account choices: %d %v %v", w.Code, options, err)
	}
	for _, path := range []string{"?", "?summary=true&", "/export?"} {
		w := historyV2Request(h, "/api/requests"+path+"protocol=openai&search="+url.QueryEscape(keyword), "dashboard")
		var page struct {
			Items []history.Record
			Total int
		}
		if err := json.Unmarshal(w.Body.Bytes(), &page); w.Code != 200 || err != nil || page.Total != 3 {
			t.Fatalf("%s: %d total=%d err=%v", path, w.Code, page.Total, err)
		}
		var ids []string
		for _, item := range page.Items {
			ids = append(ids, item.RequestID)
		}
		if !slices.Equal(ids, []string{"stored", "key", "current"}) {
			t.Fatalf("%s: %v", path, ids)
		}
	}
}

func BenchmarkHistoryFilterOptions(b *testing.B) {
	b.Setenv("AISTUDIO_CONFIG_FILE", "../config/defaults.yaml")
	b.Cleanup(config.Invalidate)
	level := logging.Level()
	logging.SetLevel("ERROR")
	b.Cleanup(func() { logging.SetLevel(level) })
	for _, n := range []int{1, 128} {
		b.Run(fmt.Sprint(n), func(b *testing.B) {
			dir := b.TempDir()
			store, err := accounts.NewStore(filepath.Join(dir, "accounts"))
			if err != nil {
				b.Fatal(err)
			}
			hist := history.New(filepath.Join(dir, "requests.sqlite3"), true, 7, 1000)
			b.Cleanup(hist.Close)
			now := float64(time.Now().Unix())
			for i := range n {
				id := fmt.Sprintf("account-%03d", i)
				email := id + "@example.test"
				if err := store.Create(accounts.Meta{ID: id, Email: &email}, nil); err != nil {
					b.Fatal(err)
				}
				hist.Finish(history.Record{RequestID: "req_" + id, StartedAt: now, Model: "fixture", AccountID: id, KeyID: "key", Result: "success"})
			}
			s := NewServer(&config.Settings{DataDir: dir, WebPassword: "dashboard"}, store, nil, nil, nil, nil, nil, nil, nil, hist)
			b.Cleanup(s.StartShutdown)
			h := s.Handler()
			b.ReportAllocs()
			for b.Loop() {
				w := historyV2Request(h, "/api/requests/options", "dashboard")
				if w.Code != 200 || w.Body.Len() == 0 {
					b.Fatal(w.Code)
				}
			}
		})
	}
}
