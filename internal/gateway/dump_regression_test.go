package gateway

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"strings"
	"testing"
	"time"

	"aistudioapi/internal/config"
	"aistudioapi/internal/upstreamdump"
)

func TestStreamCaptureKeepsBoundedPrefixOnParseFailure(t *testing.T) {
	t.Setenv("AISTUDIO_DUMP_FILE", "1")
	t.Setenv("AISTUDIO_UPSTREAM_SNAPSHOT_KEEP", "0")
	upstreamdump.SetDir(t.TempDir())
	t.Cleanup(func() { upstreamdump.SetDir("") })
	text := strings.Repeat("x", upstreamdump.SampleBytes+1024) + "TAIL"
	content := []any{[]any{[]any{nil, text}}, "model"}
	row := []any{[]any{[]any{content, 1}}}
	valid, err := json.Marshal([]any{[]any{row}})
	if err != nil {
		t.Fatal(err)
	}
	// One read can include the end of a valid row and a corrupt next row.
	raw := string(valid[:len(valid)-2]) + ",[bad]]]"
	prepared := &Prepared{URL: "https://example.test/GenerateContent", requestID: "req_stream_capture", attempt: 2}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	events := startMockStream(t, ctx, io.NopCloser(strings.NewReader(raw)), &config.Settings{
		UpstreamCaptureMaxBytes: upstreamdump.SampleBytes + 2048,
		MaxStreamChunkBytes:     128 << 10,
	}, prepared)
	var visible string
	var failed bool
	for event := range events {
		switch event.Type {
		case "ordered_parts":
			visible += event.Parts[0].Text
		case "error":
			failed = event.Err != nil
		case "done":
			t.Fatal("malformed stream reported a successful terminal event")
		}
	}
	if visible != text || !failed {
		t.Fatalf("expected valid prefix and a typed error, visible bytes=%d failed=%t", len(visible), failed)
	}
	if err := FlushExchangeSnapshots(ctx); err != nil {
		t.Fatal(err)
	}
	file, err := upstreamdump.OpenFile(prepared.requestID)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	var snapshot struct {
		Success       bool   `json:"success"`
		ModelExchange string `json:"model_exchange"`
		Body          string `json:"response_body_base64"`
	}
	if err := json.NewDecoder(file).Decode(&snapshot); err != nil {
		t.Fatal(err)
	}
	body, err := base64.StdEncoding.DecodeString(snapshot.Body)
	if err != nil || snapshot.Success || snapshot.ModelExchange != prepared.requestID+":2" ||
		!strings.Contains(string(body), "TAIL") {
		t.Fatalf("failed stream capture: bytes=%d success=%t ordinal=%s err=%v", len(body), snapshot.Success, snapshot.ModelExchange, err)
	}
}

func TestConfigureDumpDirPreservesPendingWritesAndCanDisable(t *testing.T) {
	dir := t.TempDir()
	t.Cleanup(func() { upstreamdump.SetDir("") })
	ConfigureDumpDir("", dir)
	epoch := upstreamdump.CaptureEpoch(false)
	ConfigureDumpDir("", dir)
	ex := upstreamdump.Exchange{URL: "https://example.test/GenerateContent", Status: 500, RequestID: "req_configure", Epoch: epoch}
	if path := upstreamdump.Save(ex, 0); path == "" {
		t.Error("reapplying the same directory discarded a pending snapshot")
	}
	ConfigureDumpDir("")
	if got := upstreamdump.Dir(); got != "" {
		t.Errorf("empty configuration retained old snapshot directory %q", got)
	}
}
