package gateway

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"aistudioapi/internal/accounts"
	"aistudioapi/internal/config"
	"aistudioapi/internal/signatures"
	"aistudioapi/internal/transport"
	"aistudioapi/internal/upstreamdump"
	"aistudioapi/internal/waa"
	"aistudioapi/internal/wire"
)

func TestWave2QuotaFamiliesConfigureDumpDirAndPrune(t *testing.T) {
	raw := []byte(")]}'\n" + `[
  [
    ["quota_bucket_pro", null, null, null, [
      ["models/gemini-2.5-pro"],
      ["models/gemini-2.5-pro-preview"]
    ]],
    ["quota_bucket_flash", null, null, null, [
      ["models/gemini-2.5-flash"]
    ]]
  ]
]`)
	familyMap, membersMap := parseQuotaModelsResponse(raw)
	if familyMap["gemini-2.5-pro"] != "quota_bucket_pro" || familyMap["gemini-2.5-pro-preview"] != "quota_bucket_pro" {
		t.Fatalf("unexpected familyMap: %#v", familyMap)
	}
	if !slices.Equal(membersMap["quota_bucket_pro"], []string{"gemini-2.5-pro", "gemini-2.5-pro-preview"}) {
		t.Fatalf("unexpected membersMap: %#v", membersMap)
	}

	d := NewDiscovery(nil)
	d.mu.Lock()
	d.quotaFamilies = familyMap
	d.quotaMembers = membersMap
	d.mu.Unlock()
	if got := d.QuotaFamilySiblings("models/gemini-2.5-pro"); !slices.Equal(got, []string{"gemini-2.5-pro", "gemini-2.5-pro-preview"}) {
		t.Fatalf("QuotaFamilySiblings = %#v", got)
	}

	baseDir := t.TempDir()
	customDump := filepath.Join(baseDir, "custom-dumps")
	ConfigureDumpDir(filepath.Join(baseDir, "data"), customDump)
	if err := os.MkdirAll(customDump, 0o755); err != nil {
		t.Fatalf("mkdir customDump: %v", err)
	}
	t.Cleanup(func() { upstreamdump.SetDir("") })

	base := time.Now().Add(-time.Hour)
	for i, name := range []string{"a.upstream.ok.json", "b.upstream.ok.json", "c.upstream.ok.json"} {
		p := filepath.Join(customDump, name)
		if err := os.WriteFile(p, []byte("{}\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		ts := base.Add(time.Duration(i) * time.Minute)
		if err := os.Chtimes(p, ts, ts); err != nil {
			t.Fatal(err)
		}
	}
	upstreamdump.Prune(2)
	entries, err := os.ReadDir(customDump)
	if err != nil {
		t.Fatal(err)
	}
	var remaining []string
	for _, entry := range entries {
		remaining = append(remaining, entry.Name())
	}
	if !slices.Equal(remaining, []string{"b.upstream.ok.json", "c.upstream.ok.json"}) {
		t.Fatalf("Prune(2) left %#v, want [b.upstream.ok.json c.upstream.ok.json]", remaining)
	}
}

func TestWave3DiscoveryPaidCapabilityPrepareHeadersAndSetCookieCapture(t *testing.T) {
	// 1. Discovery parses capabilityCodes and explicit paid=false short-circuits paid_model_rules.
	tmpCfg := t.TempDir()
	t.Setenv("AISTUDIO_CONFIG_FILE", filepath.Join(tmpCfg, "config.yaml"))
	if err := config.Update(func(doc map[string]any) error {
		doc["paid_model_rules"] = map[string]any{
			"pro_match": map[string]any{
				"contains":       []any{"free-pro"},
				"required_tiers": []any{"Pro"},
			},
		}
		doc["waa"] = map[string]any{
			"active_server": "custom",
			"servers": []any{
				map[string]any{
					"id":         "custom",
					"url":        "http://127.0.0.1:0",
					"user_agent": "CustomWAA-Agent/9.0",
					"headers": map[string]any{
						"X-WAA-Custom": "from-config",
					},
				},
			},
		}
		return nil
	}); err != nil {
		t.Fatalf("config.Update: %v", err)
	}

	// Row with 78+ elements: slot[7]="generateContent", slot[64]=[1,25], slot[77]=nil -> paid:false!
	row := make([]any, 88)
	row[0] = "models/free-pro-test"
	row[7] = []any{"generateContent"}
	row[64] = []any{1, 25}
	videoRow := make([]any, 88)
	videoRow[0] = "models/video-cap-test"
	videoRow[7] = []any{"generateContent"}
	videoRow[64] = []any{20}
	rawModels, _ := json.Marshal([]any{[]any{row, videoRow}})
	parsed := parseListModelResponse(rawModels)
	d := NewDiscovery(nil)
	d.mu.Lock()
	d.models = parsed
	d.reindexLocked()
	d.mu.Unlock()

	info := d.GetCachedModelInfo("free-pro-test")
	if info == nil || info["paid"] != false {
		t.Fatalf("expected explicit paid=false on upstream free model, got %#v", info)
	}
	if codes := intSliceAny(info["capabilityCodes"]); !slices.Equal(codes, []int{1, 25}) {
		t.Fatalf("capabilityCodes = %#v, want [1 25]", codes)
	}
	if d.IsPaidModel("free-pro-test") {
		t.Fatal("expected paid==false upstream model to short-circuit before paid_model_rules")
	}
	if reqTiers := d.GetRequiredTiers("free-pro-test"); len(reqTiers) != 0 {
		t.Fatalf("expected empty required tiers for paid==false model, got %#v", reqTiers)
	}
	if !d.IsPaidModel("video-cap-test") {
		t.Fatal("expected capabilityCodes containing 20 to mark model paid")
	}

	// 2. Prepare preserves ActiveWAAServer UserAgent/Headers and injects X-AIStudio-Visit-Id.
	signerSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true,"proof":"waa-proof","headers":{"X-Dynamic-Header":"dyn"}}`))
	}))
	defer signerSrv.Close()

	store, err := accounts.NewStore(filepath.Join(tmpCfg, "accounts"))
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Create(accounts.Meta{
		ID:       "acc1",
		Name:     "A1",
		AuthUser: "3",
		Tier:     "Free",
		Enabled:  true,
	}, map[string]string{"SID": "s1", "SIDCC": "old_sidcc"}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Activate("acc1", nil); err != nil {
		t.Fatal(err)
	}

	mgr := transport.NewManager()
	signer := waa.NewSigner(signerSrv.URL, "")
	sess := NewSession(mgr, signer)
	sess.BindStore(store)
	if err := sess.SyncActiveAccount(store, ""); err != nil {
		t.Fatal(err)
	}
	client := NewClient(sess, mgr, signer, &config.Settings{})
	defer client.Close()

	txt := "hello"
	prep, err := client.Prepare(context.Background(), &wire.Request{
		Model:    "gemini-2.5-flash",
		Contents: []*wire.Content{{Role: "user", Parts: []*wire.Part{{Text: &txt}}}},
	}, nil)
	if err != nil {
		t.Fatalf("Prepare: %v", err)
	}
	if prep.Headers["User-Agent"] != "CustomWAA-Agent/9.0" || prep.Headers["X-WAA-Custom"] != "from-config" {
		t.Fatalf("expected ActiveWAAServer UserAgent/Headers preserved, got %#v", prep.Headers)
	}
	if prep.Headers["X-Goog-AuthUser"] != "3" || !strings.HasPrefix(prep.Headers["X-AIStudio-Visit-Id"], "v1_") {
		t.Fatalf("expected AuthUser=3 and Visit-Id, got %#v", prep.Headers)
	}

	// 3. ObserveSetCookies updates live Session and persists to disk via Client.Close() drain.
	hdr := http.Header{}
	hdr.Add("Set-Cookie", "SIDCC=fresh_sidcc; Path=/")
	sess.ObserveSetCookies(store.AuthPath("acc1"), sess.Cookies(), hdr)
	if live := sess.Cookies()["SIDCC"]; live != "fresh_sidcc" {
		t.Fatalf("expected live session cookie updated, got %q", live)
	}
	client.Close()
	persisted, err := store.LoadCookies("acc1")
	if err != nil {
		t.Fatal(err)
	}
	if persisted["SIDCC"] != "fresh_sidcc" {
		t.Fatalf("expected Set-Cookie persisted to Store, got %#v", persisted)
	}
}

func TestWave3DSignedOwnersFlattenAndRuneOffsets(t *testing.T) {
	sig := base64.StdEncoding.EncodeToString([]byte("sig-owner-rune-check"))
	prefix := "中文😀" // 3 runes, 10 UTF-8 bytes
	textBody := "signed-body"
	thoughtPrefix := "思考中" // 3 runes, 9 UTF-8 bytes
	thoughtBody := "signed-thought"

	wires := [][]any{
		{nil, nil, prefix},
		{nil, nil, textBody, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, sig},
	}
	parsed := []wire.ParsedPart{
		{Text: prefix},
		{Text: textBody, ThoughtSignature: sig},
	}
	got := signedOwners(wires, parsed)
	if len(got) != 1 {
		t.Fatalf("signedOwners len = %d, want 1", len(got))
	}
	flat := make([]any, 0, 12)
	flat = append(flat, strings.TrimRight(sig, "="), 0, 3) // rune offset = 3 (not 10 bytes)
	flat = append(flat, carrierPayload(wires[1], parsed[1])...)
	if want := signatures.Hash(flat); got[0] != want {
		t.Fatalf("text signedOwners[0] = %q, want flattened rune-offset hash %q", got[0], want)
	}

	thoughtWires := [][]any{
		{nil, nil, thoughtPrefix},
		{nil, nil, thoughtBody, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, sig},
	}
	thoughtParsed := []wire.ParsedPart{
		{Text: thoughtPrefix, Thought: true},
		{Text: thoughtBody, Thought: true, ThoughtSignature: sig},
	}
	gotThought := signedOwners(thoughtWires, thoughtParsed)
	if len(gotThought) != 1 {
		t.Fatalf("thought signedOwners len = %d, want 1", len(gotThought))
	}
	flatThought := make([]any, 0, 12)
	flatThought = append(flatThought, strings.TrimRight(sig, "="), 0, 3) // rune offset = 3 (not 9 bytes)
	flatThought = append(flatThought, carrierPayload(thoughtWires[1], thoughtParsed[1])...)
	if want := signatures.Hash(flatThought); gotThought[0] != want {
		t.Fatalf("thought signedOwners[0] = %q, want flattened rune-offset hash %q", gotThought[0], want)
	}
}
