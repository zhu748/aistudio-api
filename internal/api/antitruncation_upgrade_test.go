package api

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"aistudioapi/internal/config"
)

func TestAntiTruncationPresetAndTagStopConfigAPI(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.yaml")
	if err := os.WriteFile(cfgPath, []byte("anti_truncation:\n  enabled: false\n  tool_name: router_emit\n"), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}
	t.Setenv("AISTUDIO_CONFIG_FILE", cfgPath)
	config.Invalidate()
	t.Cleanup(config.Invalidate)

	srv := NewServer(&config.Settings{
		DataDir:         dir,
		AllowNoAuth:     true,
		MaxRequestBytes: 1 << 20,
	}, nil, nil, nil, nil, nil, nil, nil, nil, nil)
	h := srv.Handler()
	put := func(body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPut, "/config/anti-truncation", bytes.NewBufferString(body))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}

	// Valid preset_tool_name, meow_compat, and tag_stop persist and return in GET/PUT.
	rec := put(`{"enabled":true,"preset_tool_name":"submit_story_output","meow_compat":true,"tag_stop":{"enabled":true,"tag":"tucao","count":2,"exempt_tag":"planning~"}}`)
	if rec.Code != 200 {
		t.Fatalf("PUT valid = %d %s", rec.Code, rec.Body.String())
	}
	var resp map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode resp: %v", err)
	}
	ts, _ := resp["tag_stop"].(map[string]any)
	if resp["preset_tool_name"] != "submit_story_output" || resp["meow_compat"] != true ||
		ts == nil || ts["enabled"] != true || ts["tag"] != "tucao" || ts["exempt_tag"] != "planning~" {
		t.Fatalf("unexpected response: %#v", resp)
	}

	// Invalid preset tool name rejected with 400.
	if r := put(`{"preset_tool_name":"1bad"}`); r.Code != 400 {
		t.Fatalf("expected 400 for invalid preset_tool_name, got %d %s", r.Code, r.Body.String())
	}
	// Invalid tag_stop count or identical exempt tag rejected with 400.
	if r := put(`{"tag_stop":{"enabled":true,"tag":"A","count":0}}`); r.Code != 400 {
		t.Fatalf("expected 400 for count=0, got %d %s", r.Code, r.Body.String())
	}
	if r := put(`{"tag_stop":{"enabled":true,"tag":"A","count":1,"exempt_tag":"A"}}`); r.Code != 400 {
		t.Fatalf("expected 400 for exempt_tag==tag, got %d %s", r.Code, r.Body.String())
	}
}
