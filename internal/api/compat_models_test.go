package api

import (
	"encoding/json"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"testing"
)

type testCompatModel struct {
	ID          string `json:"id"`
	Type        string `json:"type"`
	DisplayName string `json:"display_name"`
	CreatedAt   string `json:"created_at"`
	Lifecycle   string `json:"lifecycle"`
}

type testCompatModelList struct {
	Object  string            `json:"object"`
	Type    string            `json:"type"`
	Data    []testCompatModel `json:"data"`
	First   *string           `json:"first_id"`
	Last    *string           `json:"last_id"`
	HasMore *bool             `json:"has_more"`
	Error   struct {
		Type string `json:"type"`
	} `json:"error"`
}

func fixtureCompatModelRequest(t *testing.T, s *httptest.Server, method, query string, claude, authenticated bool) (int, testCompatModelList) {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), method, s.URL+"/v1/models"+query, nil)
	if err != nil {
		t.Fatal(err)
	}
	if authenticated {
		req.Header.Set("x-api-key", "sk-test-key")
	}
	if claude {
		req.Header.Set("anthropic-version", "2023-06-01")
	}
	resp, err := s.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var body testCompatModelList
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		t.Fatalf("HTTP %d: %v", resp.StatusCode, err)
	}
	return resp.StatusCode, body
}

func TestCompatModelMetadataAndEmptyCursors(t *testing.T) {
	srv, _ := newTestServer(t, "pw")
	h := srv.Handler()
	read := func(suffix string, claude bool, dest any) {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, "/v1/models"+suffix, nil)
		req.Header.Set("x-api-key", "sk-test-key")
		if claude {
			req.Header.Set("anthropic-version", "2023-06-01")
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), dest) != nil {
			t.Fatalf("%q: HTTP %d: %s", suffix, w.Code, w.Body.String())
		}
	}
	var list struct{ Data []map[string]any }
	read("?limit=1&before_id=ignored", false, &list)
	// OpenAI keeps the original order and duplicates.
	rows := srv.listModelsWithVariants()
	if len(list.Data) == 0 || len(list.Data) != len(rows) {
		t.Fatalf("got %d models, catalog has %d", len(list.Data), len(rows))
	}
	for i, row := range list.Data {
		id := strings.TrimPrefix(rows[i]["name"].(string), "models/")
		if len(row) != 4 || row["id"] != id || row["created"] != 1735689600.0 || row["object"] != "model" || row["owned_by"] != "google" {
			t.Fatalf("row %d: %v", i, row)
		}
	}
	var single map[string]any
	read("/"+url.PathEscape(list.Data[0]["id"].(string)), false, &single)
	if !maps.Equal(single, list.Data[0]) {
		t.Fatalf("lookup %v, list %v", single, list.Data[0])
	}

	// Empty Claude pages must include both null cursors and a non-null array.
	var page map[string]json.RawMessage
	read("?lifecycle%5B%5D=retired", true, &page)
	if len(page) != 4 || string(page["data"]) != "[]" || string(page["has_more"]) != "false" ||
		string(page["first_id"]) != "null" || string(page["last_id"]) != "null" {
		t.Fatalf("empty page: %v", page)
	}
}

func TestClaudeModelCursorWalk(t *testing.T) {
	srv, _ := newTestServer(t, "pw")
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)

	// OpenAI still returns the entire catalog without consuming Claude parameters.
	status, openAI := fixtureCompatModelRequest(t, ts, http.MethodGet, "", false, true)
	queriedStatus, queried := fixtureCompatModelRequest(t, ts, http.MethodGet, "?limit=1&after_id=unknown", false, true)
	if status != 200 || queriedStatus != 200 || openAI.Object != "list" || queried.Object != "list" ||
		openAI.HasMore != nil || queried.HasMore != nil || !slices.Equal(queried.Data, openAI.Data) {
		t.Fatalf("OpenAI model list changed: HTTP %d/%d, %d/%d models", status, queriedStatus, len(openAI.Data), len(queried.Data))
	}
	var ids []string
	seen := map[string]bool{}
	for _, model := range openAI.Data {
		if !seen[model.ID] {
			seen[model.ID] = true
			ids = append(ids, model.ID)
		}
	}

	if len(ids) <= 20 {
		t.Fatalf("pagination test requires more than 20 fixture models, got %d", len(ids))
	}
	page := func(query string, want []string, more bool) testCompatModelList {
		t.Helper()
		status, body := fixtureCompatModelRequest(t, ts, http.MethodGet, query, true, true)
		if status != 200 || body.Object != "" || body.Data == nil || body.HasMore == nil || *body.HasMore != more {
			t.Fatalf("%q: HTTP %d, want has_more=%t and a Claude array; got %d models, more flag present=%t, list object=%q",
				query, status, more, len(body.Data), body.HasMore != nil, body.Object)
		}
		got := make([]string, 0, len(body.Data))
		for _, row := range body.Data {
			if row.Type != "model" || row.ID == "" || row.DisplayName == "" || row.CreatedAt == "" || row.Lifecycle != "active" {
				t.Fatalf("%q: invalid model row %#v", query, row)
			}
			got = append(got, row.ID)
		}
		if !slices.Equal(got, want) {
			t.Fatalf("%q: got %v, want %v", query, got, want)
		}
		if len(want) == 0 {
			if body.First != nil || body.Last != nil {
				t.Fatalf("%q: empty page has cursors", query)
			}
		} else if body.First == nil || *body.First != want[0] || body.Last == nil || *body.Last != want[len(want)-1] {
			t.Fatalf("%q: cursors don't match page", query)
		}
		return body
	}

	page("", ids[:20], true)
	page("?limit=1000", ids, false)
	page("?limit=2&before_id="+url.QueryEscape(ids[4]), ids[2:4], true)
	page("?limit=2&before_id="+url.QueryEscape(ids[1]), ids[:1], false)
	page("?limit=2&before_id="+url.QueryEscape(ids[2]), ids[:2], false)
	page("?limit=2&after_id="+url.QueryEscape(ids[len(ids)-3]), ids[len(ids)-2:], false)
	page("?before_id="+url.QueryEscape(ids[0]), nil, false)
	page("?after_id="+url.QueryEscape(ids[len(ids)-1]), nil, false)
	query := "?limit=1"
	for i := range ids {
		current := page(query, ids[i:i+1], i+1 < len(ids))
		query = "?limit=1&after_id=" + url.QueryEscape(*current.Last)
	}
}

func TestClaudeModelCursorValidation(t *testing.T) {
	srv, _ := newTestServer(t, "pw")
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)
	invalid := []string{
		"?limit=", "?limit=0", "?limit=-1", "?limit=1.5", "?limit=1001",
		"?limit=" + strconv.FormatUint(^uint64(0), 10) + "0", "?limit=1&limit=2",
		"?before_id=", "?after_id=", "?after_id=not-in-catalog", "?before_id=not-in-catalog",
		"?after_id=x&before_id=y", "?after_id=x&after_id=y", "?limit=%XX",
	}
	for _, query := range invalid {
		t.Run(query, func(t *testing.T) {
			status, body := fixtureCompatModelRequest(t, ts, http.MethodGet, query, true, true)
			if status != 400 || body.Type != "error" || body.Error.Type != "invalid_request_error" {
				t.Fatalf("HTTP %d, want Claude invalid_request_error; got type=%q error=%q", status, body.Type, body.Error.Type)
			}
		})
	}
	for _, tc := range []struct {
		method        string
		authenticated bool
		status        int
	}{
		{http.MethodGet, false, http.StatusUnauthorized},
		{http.MethodPost, true, http.StatusMethodNotAllowed},
	} {
		status, body := fixtureCompatModelRequest(t, ts, tc.method, "?limit=0", true, tc.authenticated)
		if status != tc.status || body.Type != "error" {
			t.Errorf("%s with authentication=%t: HTTP %d, want %d and a Claude error", tc.method, tc.authenticated, status, tc.status)
		}
	}
}

func TestClaudeModelLifecycle(t *testing.T) {
	srv, _ := newTestServer(t, "pw")
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)
	status, all := fixtureCompatModelRequest(t, ts, http.MethodGet, "?limit=2", true, true)
	if status != http.StatusOK || len(all.Data) != 2 || all.HasMore == nil || !*all.HasMore {
		t.Fatalf("default page: HTTP %d, body %#v", status, all)
	}
	status, active := fixtureCompatModelRequest(t, ts, http.MethodGet, "?limit=2&lifecycle%5B%5D=deprecated&lifecycle%5B%5D=active", true, true)
	if status != http.StatusOK || !slices.Equal(active.Data, all.Data) || active.HasMore == nil || !*active.HasMore {
		t.Fatalf("active and deprecated page: HTTP %d, body %#v", status, active)
	}
	model := active.Data[0]
	if model.Lifecycle != "active" {
		t.Fatalf("active gateway catalog returned lifecycle %q", model.Lifecycle)
	}
	status, next := fixtureCompatModelRequest(t, ts, http.MethodGet, "?limit=1&lifecycle%5B%5D=active&after_id="+url.QueryEscape(model.ID), true, true)
	if status != http.StatusOK || len(next.Data) != 1 || next.Data[0] != active.Data[1] {
		t.Fatalf("filtered cursor: HTTP %d, body %#v", status, next)
	}
	status, empty := fixtureCompatModelRequest(t, ts, http.MethodGet, "?lifecycle%5B%5D=deprecated&lifecycle%5B%5D=retired", true, true)
	if status != http.StatusOK || empty.Data == nil || len(empty.Data) != 0 || empty.First != nil || empty.Last != nil || empty.HasMore == nil || *empty.HasMore {
		t.Fatalf("deprecated and retired page: HTTP %d, body %#v", status, empty)
	}
	for _, query := range []string{
		"?lifecycle%5B%5D=",
		"?lifecycle%5B%5D=active&lifecycle%5B%5D=staging",
		"?lifecycle%5B%5D=active&lifecycle%5B%5D=deprecated&lifecycle%5B%5D=retired&lifecycle%5B%5D=active",
	} {
		status, invalid := fixtureCompatModelRequest(t, ts, http.MethodGet, query, true, true)
		if status != http.StatusBadRequest || invalid.Type != "error" || invalid.Error.Type != "invalid_request_error" {
			t.Errorf("%q: HTTP %d, body %#v", query, status, invalid)
		}
	}

	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, ts.URL+"/v1/models/"+url.PathEscape(model.ID), nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("anthropic-version", "2026-10-21")
	req.Header.Set("x-api-key", "sk-test-key")
	resp, err := ts.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var lookup testCompatModel
	if err := json.NewDecoder(resp.Body).Decode(&lookup); err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusOK || model != lookup {
		t.Fatalf("list/retrieve mismatch: list %#v, retrieve HTTP %d %#v", model, resp.StatusCode, lookup)
	}
}

func TestGeminiCatalogRejectsMalformedCursorInsteadOfServingFirstPage(t *testing.T) {
	s, _ := newTestServer(t, "")
	for path, want := range map[string]int{
		"/v1beta/models?pageSize=1&pageToken=%zz": http.StatusBadRequest,
		"/v1beta/modelsgemini-4-argon":            http.StatusNotFound,
	} {
		r := httptest.NewRequest(http.MethodGet, path, nil)
		r.Header.Set("x-goog-api-key", "sk-test-key")
		rec := httptest.NewRecorder()
		s.Handler().ServeHTTP(rec, r)
		if rec.Code != want {
			t.Errorf("%s: status %d, want %d", path, rec.Code, want)
		}
	}
}
