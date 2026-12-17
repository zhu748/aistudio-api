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
		{RequestID: "stored", AccountID: "deleted", AccountName: keyword, Protocol: "openai", Attempts: []history.Attempt{{}, {}}},
		{RequestID: "key", KeyID: "id-team!_%", Protocol: "openai"},
		{RequestID: "not-literal", AccountName: "Team!abc", Protocol: "openai"},
		{RequestID: "underscore", AccountName: "Team!x%", Protocol: "openai"},
		{RequestID: "percent", AccountName: "Team!_x", Protocol: "openai"},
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
		target := "/api/requests" + path + "protocol=openai&search=" + url.QueryEscape(keyword)
		w := historyV2Request(h, target, "dashboard")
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
		all := historyV2Request(h, target+"&retried=true&retried=off", "dashboard")
		if all.Code != 200 || all.Body.String() != w.Body.String() {
			t.Fatalf("%s: disabling the retry filter changed the unfiltered response", path)
		}
		retried := historyV2Request(h, target+"&retried=true", "dashboard")
		page.Items = nil
		if err := json.Unmarshal(retried.Body.Bytes(), &page); err != nil || retried.Code != 200 ||
			page.Total != 1 || len(page.Items) != 1 || page.Items[0].RequestID != "stored" {
			t.Fatalf("%s: retried: %d %s", path, retried.Code, retried.Body)
		}
	}
}

func TestRequestLabelsAreStableWithinOnePage(t *testing.T) {
	s, _ := newTestServer(t, "dashboard")
	account := accounts.Meta{ID: "one", Name: "before"}
	if err := s.Store.Create(account, nil); err != nil {
		t.Fatal(err)
	}
	page := requestLabels{store: s.Store, seen: make(map[string]accountNames)}
	check := func(labels requestLabels, id, recorded, want string) {
		t.Helper()
		rec := history.Record{AccountID: id, AccountName: recorded}
		summary := rec.Summary()
		labels.prepareSummary(&summary)
		labels.prepareDetail(&rec)
		if summary.AccountName == nil || *summary.AccountName != want || rec.AccountName != want {
			t.Fatalf("%q / %q: summary=%v detail=%q, want %q", id, recorded, summary.AccountName, rec.AccountName, want)
		}
	}
	check(page, "one", "", "before")
	check(page, "missing", "missing", "missing")

	account.Name = "after"
	if err := s.Store.Update(account); err != nil {
		t.Fatal(err)
	}
	if err := s.Store.Create(accounts.Meta{ID: "missing", Name: "new"}, nil); err != nil {
		t.Fatal(err)
	}
	check(page, "one", "Google Account (u/0)", "before")
	check(page, "one", "old@example.test", "old@example.test")
	check(page, "one", "historical name", "historical name")
	check(page, "missing", "missing", "missing")
	next := requestLabels{store: s.Store, seen: make(map[string]accountNames)}
	check(next, "one", "one", "after")
	check(next, "missing", "missing", "new")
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

func BenchmarkRequestSummaryPage(b *testing.B) {
	b.Setenv("AISTUDIO_CONFIG_FILE", "../config/defaults.yaml")
	b.Cleanup(config.Invalidate)
	level := logging.Level()
	logging.SetLevel("ERROR")
	b.Cleanup(func() { logging.SetLevel(level) })
	for _, kind := range []string{"unassigned", "normal", "legacy"} {
		b.Run(kind, func(b *testing.B) {
			dir := b.TempDir()
			store, err := accounts.NewStore(filepath.Join(dir, "accounts"))
			if err != nil {
				b.Fatal(err)
			}
			email := "fixture@example.test"
			if err := store.Create(accounts.Meta{ID: "fixture", Email: &email}, nil); err != nil {
				b.Fatal(err)
			}
			hist := history.New(filepath.Join(dir, "history.sqlite3"), true, 7, 1000)
			b.Cleanup(hist.Close)
			now := float64(time.Now().Unix())
			first := 22.51
			for i := range 200 {
				row := history.Record{
					RequestID: fmt.Sprintf("req_%032d", i), StartedAt: now - float64(i),
					Result: "error", StatusCode: 400, Protocol: "openai",
					Stage: "finished", ElapsedMs: new(88.25), KeyID: "client",
				}
				if kind != "unassigned" {
					row.AccountID, row.AccountName, row.Model = "fixture", email, "fixture"
					row.Result, row.StatusCode, row.FirstByteMs = "success", 200, &first
					row.Usage = map[string]any{"prompt_tokens": 17, "completion_tokens": 5, "total_tokens": 22}
					row.Attempts = []history.Attempt{{StatusCode: 200}}
					if kind == "legacy" {
						row.AccountName = "Google Account (u/0)"
						delete(row.Usage, "total_tokens")
					}
				}
				hist.Finish(row)
			}
			s := NewServer(&config.Settings{DataDir: dir, WebPassword: "dashboard"}, store, nil, nil, nil, nil, nil, nil, nil, hist)
			b.Cleanup(s.StartShutdown)
			h := s.Handler()
			b.ReportAllocs()
			for b.Loop() {
				w := historyV2Request(h, "/api/requests?summary=true&page_size=50", "dashboard")
				if w.Code != 200 || w.Body.Len() < 10000 {
					b.Fatal(w.Code, w.Body.Len())
				}
			}
		})
	}
}
