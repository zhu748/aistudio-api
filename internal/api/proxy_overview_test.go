package api

import (
	"encoding/json"
	"net/http"
	"reflect"
	"strings"
	"testing"

	"aistudioapi/internal/accounts"
)

func TestProxyOverviewKeepsMaskedDefaultsAndAccountOverrides(t *testing.T) {
	srv, _ := newTestServer(t, "fixture-pass")
	h := srv.Handler()
	read := func(global string, want []map[string]any) {
		t.Helper()
		r := profileRequest(h, http.MethodGet, "/api/proxies", "fixture-pass", "")
		requireProfileStatus(t, r, http.StatusOK)
		var got struct {
			Global   string           `json:"global_proxy"`
			Accounts []map[string]any `json:"accounts"`
		}
		if err := json.Unmarshal(r.Body.Bytes(), &got); err != nil {
			t.Fatal(err)
		}
		if got.Global != global || !reflect.DeepEqual(got.Accounts, want) || strings.Contains(r.Body.String(), "private-") {
			t.Fatalf("unexpected proxy overview: %s", r.Body)
		}
	}
	read("", []map[string]any{})
	blank := "  "
	local := " https://example:private-local@local.invalid:8888 "
	for _, m := range []accounts.Meta{
		{ID: "z", Name: "first", Enabled: true},
		{ID: "a", Name: "second", ProxyURL: &local},
		{ID: "b", Name: "third", ProxyURL: &blank},
	} {
		if err := srv.Store.Create(m, nil); err != nil {
			t.Fatal(err)
		}
	}
	rows := func(source, proxy string) []map[string]any {
		return []map[string]any{
			{"account_id": "a", "enabled": false, "name": "second", "source": "account", "proxy": "https://***@local.invalid:8888"},
			{"account_id": "b", "enabled": false, "name": "third", "source": source, "proxy": proxy},
			{"account_id": "z", "enabled": true, "name": "first", "source": source, "proxy": proxy},
		}
	}
	read("", rows("direct", ""))
	srv.Settings.ProxyURL = " http://example:private-group@shared.invalid:8888 "
	const shared = "http://***@shared.invalid:8888"
	read(shared, rows("global", shared))
	srv.Settings.ProxyURL = ""
	read("", rows("direct", ""))
}
