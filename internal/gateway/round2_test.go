package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"aistudioapi/internal/config"
	"aistudioapi/internal/domain"
	"aistudioapi/internal/transport"
	"aistudioapi/internal/waa"
	"aistudioapi/internal/wire"
)

func TestUpstreamFailureKeepsPhysicalTimeoutSeparateFromRequestDeadline(t *testing.T) {
	err := upstreamResponseError(t.Context(), context.DeadlineExceeded, 40*time.Millisecond)
	if code, message, _ := domain.ClassifyPayload(err); code != 502 || !strings.Contains(message, "upstream response timed out") || !domain.IsRetryableUpstreamError(err) {
		t.Fatalf("upstream timeout was classified as a request deadline: %v", err)
	}
	ctx, cancel := context.WithDeadline(t.Context(), time.Now().Add(-time.Second))
	defer cancel()
	err = upstreamResponseError(ctx, context.DeadlineExceeded, 40*time.Millisecond)
	if code, _, _ := domain.ClassifyPayload(err); code != 504 || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("request deadline was classified as an upstream failure: %v", err)
	}
	err = upstreamResponseError(t.Context(), errors.New("lookup fixture.invalid: no such host"), 0)
	if code, _, _ := domain.ClassifyPayload(err); code != 502 || !domain.IsRetryableUpstreamError(err) {
		t.Fatalf("DNS outage did not qualify for upstream retry: %v", err)
	}
}

func TestDiscoveryPaidModelRulesMapAndList(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.yaml")
	if err := os.WriteFile(cfgPath, []byte(`
paid_model_rules:
  ultra_required:
    models:
      - custom-ultra-exact
    prefixes:
      - custom-ultra-
  pro_required:
    models:
      - custom-pro-exact
    prefixes:
      - custom-pro-
`), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}
	t.Setenv("AISTUDIO_CONFIG_FILE", cfgPath)
	config.Invalidate()
	t.Cleanup(config.Invalidate)

	d := NewDiscovery(nil)
	ultraTiers := d.GetRequiredTiers("custom-ultra-v2")
	if len(ultraTiers) != 2 || ultraTiers[0] != "Ultra" || ultraTiers[1] != "Ultra_20X" {
		t.Fatalf("expected Ultra tiers for prefix match, got %v", ultraTiers)
	}
	if !d.IsPaidModel("custom-ultra-exact") {
		t.Fatalf("expected custom-ultra-exact to be marked paid")
	}
	proTiers := d.GetRequiredTiers("custom-pro-exp")
	if len(proTiers) != 3 || proTiers[0] != "Pro" {
		t.Fatalf("expected Pro/Ultra tiers for pro_required prefix, got %v", proTiers)
	}
	if d.IsModelAllowedForTier("custom-ultra-v2", "Pro") {
		t.Fatalf("Pro tier should not be allowed for ultra_required model")
	}
	if !d.IsModelAllowedForTier("custom-pro-exp", "Pro") {
		t.Fatalf("Pro tier should be allowed for pro_required model")
	}

	// Verify list form still works as well.
	if err := os.WriteFile(cfgPath, []byte(`
paid_model_rules:
  - pattern: "list-pro-*"
    required_tiers: ["Pro", "Ultra"]
`), 0o600); err != nil {
		t.Fatalf("write list config: %v", err)
	}
	config.Invalidate()
	if tiers := d.GetRequiredTiers("list-pro-1"); len(tiers) != 2 || tiers[0] != "Pro" {
		t.Fatalf("expected list-form paid_model_rules match, got %v", tiers)
	}
}

func TestDiscoveryGetModelAliasAndDefensiveCopy(t *testing.T) {
	d := NewDiscovery(nil)

	// Extra models must be present in static fallback.
	if info := d.GetCachedModelInfo("gemini-4-hydrogen"); info == nil {
		t.Fatalf("expected extra model gemini-4-hydrogen in static catalog")
	}

	// Mutating returned maps must NOT pollute internal cache.
	info := d.GetCachedModelInfo("gemini-4-hydrogen")
	info["displayName"] = "MUTATED"
	fresh := d.GetCachedModelInfo("gemini-4-hydrogen")
	if fresh["displayName"] == "MUTATED" {
		t.Fatalf("GetCachedModelInfo leaked mutable reference")
	}

	models := d.Models()
	if len(models) == 0 {
		t.Fatalf("expected non-empty models")
	}
	origID := models[0]["id"]
	models[0]["id"] = "MUTATED"
	if d.Models()[0]["id"] != origID {
		t.Fatalf("Models() leaked mutable reference")
	}

	// Inject an alias on a cached model and verify GetModel preserves requested alias name.
	d.mu.Lock()
	d.models = append(d.models, map[string]any{
		"id":          "gemini-canonical-9",
		"displayName": "Gemini Canonical 9",
		"aliases":     []string{"gemini-alias-9"},
	})
	d.reindexLocked()
	d.mu.Unlock()

	got, ok := d.GetModel("gemini-alias-9")
	if !ok {
		t.Fatalf("expected GetModel to resolve alias gemini-alias-9")
	}
	if got["name"] != "models/gemini-alias-9" {
		t.Fatalf("expected GetModel to preserve requested alias name, got %v", got["name"])
	}
}

func TestClassifyHTTP200SampleAndPrepareClone(t *testing.T) {
	// Login redirect / HTML / standalone error classification on HTTP 200 bodies.
	if err := classifyHTTP200Sample("<html><head><title>Sign in - Google Accounts</title></head><body>accounts.google.com/ServiceLogin</body></html>", "text/html"); err == nil {
		t.Fatalf("expected login HTML to classify as error")
	} else {
		var appErr *domain.Error
		if !errors.As(err, &appErr) || appErr.Status != 401 {
			t.Fatalf("expected 401 auth error for login HTML, got %#v", err)
		}
	}

	if err := classifyHTTP200Sample("<!DOCTYPE html><html><body>502 Bad Gateway</body></html>", "text/html"); err == nil {
		t.Fatalf("expected generic HTML on HTTP 200 to classify as error")
	} else {
		var appErr *domain.Error
		if !errors.As(err, &appErr) || appErr.Status != 502 {
			t.Fatalf("expected 502 upstream error for HTML page, got %#v", err)
		}
	}

	if err := classifyHTTP200Sample(`[null,[8,"Resource exhausted"]]`, "application/json"); err == nil {
		t.Fatalf("expected standalone wire error [null, [8, ...]] to classify as error")
	}

	// Prepare must clone *wire.Request and Contents so callers are not mutated across retries,
	// and fail cleanly if Signer is nil.
	mgr := transport.NewManager()
	t.Cleanup(mgr.CloseIdleConnections)
	sess := NewSession(mgr, nil)
	sess.SetCookies(map[string]string{"SAPISID": "test_sapisid"})
	text := "hi"
	origToken := "stale-session-token"
	origContents := []*wire.Content{{Role: "user", Parts: []*wire.Part{{Text: &text}}}}
	origReq := &wire.Request{
		Model:        "models/gemini-3.8-flash",
		Contents:     origContents,
		SessionToken: &origToken,
	}
	nilSignerClient := NewClient(sess, mgr, nil, nil)
	if _, err := nilSignerClient.Prepare(context.Background(), origReq, nil); err == nil {
		t.Fatalf("expected error when Signer is nil")
	}

	mockSigner := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true,"proof":"mock-proof-value","headers":{"X-Mock":"1"}}`))
	}))
	defer mockSigner.Close()
	signer := waa.NewSigner(mockSigner.URL, "")
	client := NewClient(sess, mgr, signer, nil)

	prepared, err := client.Prepare(context.Background(), origReq, nil)
	if err != nil {
		t.Fatalf("Prepare failed: %v", err)
	}
	if prepared == nil || len(prepared.Body) == 0 {
		t.Fatalf("expected non-empty Prepared body")
	}
	// Prepare clears SessionToken and injects Snapshot on its internal clone without mutating caller's origReq.
	if origReq.SessionToken == nil || *origReq.SessionToken != "stale-session-token" {
		t.Fatalf("Prepare mutated caller's SessionToken: %v", origReq.SessionToken)
	}
	if origReq.Snapshot != nil {
		t.Fatalf("Prepare mutated caller's Snapshot: %v", *origReq.Snapshot)
	}
	if len(origReq.Contents) != 1 || origReq.Contents[0].Role != "user" {
		t.Fatalf("Prepare mutated caller's Contents: %+v", origReq.Contents)
	}
}

func TestRPCLoginRedirectPreservesSessionExpiredClassification(t *testing.T) {
	headers := http.Header{"Location": {"https://accounts.google.com/v3/signin"}}
	result := domain.AsError(classifyStatus(http.StatusTemporaryRedirect, "", headers))
	if result.Kind != domain.KindSessionExpired {
		t.Fatalf("Google sign-in redirect classified as %v", result.Kind)
	}
	headers.Set("Location", "https://example.invalid/other")
	result = domain.AsError(classifyStatus(http.StatusTemporaryRedirect, "", headers))
	if result.Kind != domain.KindTransport {
		t.Fatalf("unexpected redirect classified as %v", result.Kind)
	}
}

func TestDiscovery202612CatalogThinkingAndProTrialGating(t *testing.T) {
	makeRow := func(id string, paid any, acc82, acc87, levels []any, defTL int, aliases []any, flag95 any) []any {
		row := make([]any, 96)
		row[0] = "models/" + id
		row[7] = []any{"generateContent", "countTokens"}
		if aliases != nil {
			row[56] = aliases
		}
		row[64] = []any{1, 25, 52}
		row[71] = []any{nil, nil, nil, 0, nil, defTL, levels}
		row[77] = paid
		row[82] = acc82
		row[83] = 1
		row[85] = 1048576
		row[87] = acc87
		row[95] = flag95
		return row
	}
	raw, err := json.Marshal([]any{[]any{
		makeRow("gemini-4-neon", 2, []any{1, 3}, []any{1, 3, 4}, []any{1, 2, 3, 5}, 3, []any{[]any{"models/gemini-4-argon", 1}}, 1),
		makeRow("gemini-3.1-pro-preview", 2, []any{1, 3}, nil, []any{1, 2, 3}, 3, nil, nil),
		makeRow("gemini-helium", nil, nil, nil, []any{4, 1, 2, 3, 5}, 3, []any{[]any{"models/featured-helium", 3}}, nil),
		makeRow("gemini-4-carbon", 2, []any{1, 4}, []any{1, 4}, []any{1, 2, 3}, 2, nil, 1),
		makeRow("gemini-3.1-flash-lite", nil, nil, []any{1, 3}, []any{4, 1, 2, 3}, 4, nil, nil),
		makeRow("gemini-3.1-flash-lite-image", 1, nil, nil, []any{4, 3}, 4, nil, nil),
	}})
	if err != nil {
		t.Fatal(err)
	}
	parsed := parseListModelResponse(raw)
	d := NewDiscovery(nil)
	d.mu.Lock()
	d.models = parsed
	d.reindexLocked()
	d.mu.Unlock()

	neon := d.GetCachedModelInfo("gemini-4-neon")
	if neon == nil || !slices.Equal(intSliceAny(neon["thinkingLevels"]), []int{1, 2, 3, 6}) {
		t.Fatalf("neon thinkingLevels = %#v, want [1 2 3 6] (display 5 -> wire 6)", neon["thinkingLevels"])
	}
	helium := d.GetCachedModelInfo("gemini-helium")
	if helium == nil || !slices.Equal(intSliceAny(helium["thinkingLevels"]), []int{4, 1, 2, 3, 6}) {
		t.Fatalf("helium thinkingLevels = %#v, want [4 1 2 3 6] (display 5 -> wire 6)", helium["thinkingLevels"])
	}
	// Idempotent and preserves Live [6,4,1,2,3].
	liveCheck := []map[string]any{
		{"id": "gemini-live-1", "thinkingLevels": []any{6, 4, 1, 2, 3}, "defaultThinkingLevel": 4},
		{"id": "gemini-already-wire", "thinkingLevels": []any{1, 2, 3, 6}, "defaultThinkingLevel": 5},
	}
	translateDisplayThinkingLevelsToWire(liveCheck)
	if !slices.Equal(intSliceAny(liveCheck[0]["thinkingLevels"]), []int{6, 4, 1, 2, 3}) {
		t.Fatalf("live thinkingLevels altered: %#v", liveCheck[0]["thinkingLevels"])
	}
	if !slices.Equal(intSliceAny(liveCheck[1]["thinkingLevels"]), []int{1, 2, 3, 6}) || liveCheck[1]["defaultThinkingLevel"] != 6 {
		t.Fatalf("already-wire/default translation mismatch: %#v", liveCheck[1])
	}
	if neon["restrictedPaidFlag"] != 1 || !slices.Equal(intSliceAny(neon["altAccessModes"]), []int{1, 3, 4}) {
		t.Fatalf("neon metadata = %#v", neon)
	}
	if d.GetCachedModelInfo("gemini-4-argon")["id"] != "gemini-4-neon" {
		t.Fatalf("expected gemini-4-argon alias to resolve to gemini-4-neon")
	}
	if d.IsPaidModel("gemini-3.1-flash-lite") {
		t.Fatal("gemini-3.1-flash-lite (paid=nil, row[82]=nil, row[87]=[1,3]) must not be gated as paid")
	}
	imgLite := d.GetCachedModelInfo("gemini-3.1-flash-lite-image")
	if imgLite["paidCode"] != 1 || imgLite["paid"] != false {
		t.Fatalf("flash-lite-image paidCode/paid = %#v/%#v, want 1/false", imgLite["paidCode"], imgLite["paid"])
	}

	if d.IsModelAllowedForTier("gemini-4-neon", "Pro_Trial") || !d.IsModelAllowedForTier("gemini-4-neon", "Pro") {
		t.Fatal("expected neon (row[95]=1) allowed for Pro and blocked for Pro_Trial")
	}
	if d.IsModelAllowedForTier("gemini-3.1-pro-preview", "Free") || !d.IsModelAllowedForTier("gemini-3.1-pro-preview", "Pro_Trial") || !d.IsModelAllowedForTier("gemini-3.1-pro-preview", "Pro") {
		t.Fatal("expected gemini-3.1-pro-preview ([1,3], row[95]=nil) allowed for Pro_Trial and Pro, blocked for Free")
	}
	if d.IsModelAllowedForTier("gemini-4-carbon", "Pro") || !d.IsModelAllowedForTier("gemini-4-carbon", "Ultra") {
		t.Fatal("expected carbon Ultra-only")
	}
	if !d.IsModelAllowedForTier("gemini-helium", "Free") || !d.IsModelAllowedForTier("gemini-helium", "Pro_Trial") {
		t.Fatal("expected helium free for all tiers")
	}
}

func TestDiscoveryRejectedThinkingAndDegradedInvalidation(t *testing.T) {
	d := NewDiscovery(nil)
	// Initially static fallback: degraded invalidation allowed once no recent attempt.
	if !d.InvalidateCacheIfDegraded() {
		t.Fatal("expected fallback catalog to allow degraded invalidation")
	}
	// Mark catalog healthy from upstream.
	d.mu.Lock()
	d.models = []map[string]any{
		{"id": "gemini-4-neon", "paid": true, "accessModes": []any{1, 3}, "thinkingLevels": []any{1, 2, 3, 6}},
		{"id": "gemini-3.8-flash", "paid": false, "thinkingLevels": []any{1, 2, 3}},
	}
	d.isFallback = false
	d.lastFetchFailed = false
	d.fetchedAt = time.Now()
	d.reindexLocked()
	d.mu.Unlock()
	if d.InvalidateCacheIfDegraded() {
		t.Fatal("healthy catalog must not be invalidated on routine account switch")
	}

	// Merge preserves missing paid model during non-forced partial refresh.
	merged := mergeMissingPaidModels(d.models, []map[string]any{
		{"id": "gemini-3.8-flash", "paid": false, "thinkingLevels": []any{1, 2, 3}},
	})
	foundPaid := false
	for _, m := range merged {
		if m["id"] == "gemini-4-neon" {
			foundPaid = true
		}
	}
	if !foundPaid {
		t.Fatalf("mergeMissingPaidModels dropped paid model: %#v", merged)
	}

	// Passive rejected thinking level cache (6h TTL) + closest fallback tie-break.
	d.RecordRejectedThinkingLevel("models/gemini-4-neon", 6)
	if !d.RejectedThinkingLevels("gemini-4-neon")[6] {
		t.Fatal("expected wire level 6 recorded as rejected")
	}
	filtered := d.FilterThinkingLevels("gemini-4-neon", []int{1, 2, 3, 6})
	if !slices.Equal(filtered, []int{1, 2, 3}) {
		t.Fatalf("filtered levels = %v, want [1 2 3]", filtered)
	}
	if fb, ok := d.SuggestFallbackThinkingLevel("gemini-4-neon", 6); !ok || fb != 3 {
		t.Fatalf("fallback for 6 = (%d, %v), want (3, true)", fb, ok)
	}
	// Live leading 6 ("off") is filtered out when exposing selectable levels.
	if live := d.FilterThinkingLevels("gemini-live-1", []int{6, 4, 1, 2, 3}); !slices.Equal(live, []int{4, 1, 2, 3}) {
		t.Fatalf("live filtered levels = %v, want [4 1 2 3]", live)
	}
	// Expired entries are evicted automatically.
	d.mu.Lock()
	d.rejectedThinking["gemini-4-neon"][6] = time.Now().Add(-7 * time.Hour)
	d.mu.Unlock()
	if len(d.RejectedThinkingLevels("gemini-4-neon")) != 0 {
		t.Fatal("expected expired rejected thinking level to be pruned")
	}
}
