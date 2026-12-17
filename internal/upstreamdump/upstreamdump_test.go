package upstreamdump

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"os"
	"strings"
	"testing"
)

func TestUpstreamDumpRejectsTraversalAndFormatsPreview(t *testing.T) {
	SetDir(t.TempDir())
	if IsValidRequestID("../escape") || IsValidRequestID("req_a/b") || IsValidRequestID("") {
		t.Fatalf("traversal request IDs must be rejected")
	}
	if !IsValidRequestID("req_abc123") {
		t.Fatalf("valid request ID rejected")
	}

	savedPath := Save(Exchange{
		RequestID:      "req_preview_1",
		Status:         200,
		Method:         "POST",
		URL:            "https://alkalimakersuite-pa.clients6.google.com/$rpc/google.internal.alkali.applications.makersuite.v1.MakerSuiteService/GenerateContent",
		WireHeaders:    [][2]string{{"Content-Type", "application/json+protobuf"}},
		Body:           `[]`,
		ResponseSample: []byte(`{"ok":true}`),
	}, 10)
	if savedPath == "" {
		t.Fatalf("expected snapshot saved")
	}

	preview, ok := ReadPreview("req_preview_1")
	if !ok {
		t.Fatalf("expected preview found")
	}
	if preview["available"] != true {
		t.Fatalf("expected available=true in preview, got %#v", preview)
	}
	up, _ := preview["upstream"].(map[string]any)
	if hdrs, ok := up["headers"].(map[string]string); !ok || hdrs["Content-Type"] != "application/json+protobuf" {
		t.Fatalf("expected upstream.headers map[string]string, got %T %#v", up["headers"], up["headers"])
	}
	if _, ok := ReadPreview("../req_preview_1"); ok {
		t.Fatalf("traversal preview read must fail")
	}
}

func TestPreviewPreservesWireNumbers(t *testing.T) {
	SetDir(t.TempDir())
	const wire = `[{"ids":[9007199254740993,-9007199254740995,"9007199254740993"],"n":1.2300e-2}]`
	const id = "req_numbers"
	path := Save(Exchange{RequestID: id, Status: 500, Body: wire, CapturedBody: []byte("sample")}, 0)
	if path == "" {
		t.Fatal("snapshot not saved")
	}
	check := func() {
		t.Helper()
		preview, ok := ReadPreview(id)
		up, _ := preview["upstream"].(map[string]any)
		got, err := json.Marshal(up["wire_body"])
		if !ok || err != nil || string(got) != wire || preview["response_body_base64"] != nil {
			t.Fatalf("wire preview: %s, %v", got, err)
		}
	}
	check()
	// Legacy multi-line files take the bounded whole-file path.
	legacy := "{\n" + `"upstream":{"wire_body":` + wire + `}}`
	if err := os.WriteFile(path, []byte(legacy), 0o600); err != nil {
		t.Fatal(err)
	}
	check()
	if err := os.WriteFile(path, []byte(legacy+" {}"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, ok := ReadPreview(id); ok {
		t.Fatal("accepted trailing JSON")
	}
}

func TestExtendedCaptureMasksCredentialsAndKeepsFailureWithHTTP200(t *testing.T) {
	SetDir(t.TempDir())
	_, _, _, oldTotal := currentLimits()
	t.Cleanup(func() { Configure(0, 0, 0, int(oldTotal)) })
	Configure(0, 0, 0, 4<<20)
	const requestID = "req_extended"
	payload := []byte(`{"password":"fixture-password","text":"` + strings.Repeat("a", SampleBytes) + `TAIL"}`)
	sample := payload[:SampleBytes]
	snapshot := Exchange{
		RequestID: requestID, Status: 200, Failed: true, URL: "https://example.test/GenerateContent",
		WireHeaders:    [][2]string{{"X-API-Key", "fixture-api-key"}},
		Body:           `["models/example",null,null,null,"fixture-proof",null,null,null,null,null,null,"fixture-session"]`,
		ResponseSample: sample, CapturedBody: payload, BodyComplete: true, ResponseBytes: int64(len(payload)),
	}
	if path := Save(snapshot, 0); !strings.HasSuffix(path, ".upstream.json") {
		t.Fatalf("failed HTTP 200 must be retained even when success capture is disabled: %q", path)
	}
	preview, ok := ReadPreview(requestID)
	if !ok || preview["success"] != false || preview["response_body_base64"] != nil {
		t.Fatalf("invalid metadata preview for extended snapshot")
	}
	file, err := OpenFile(requestID)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	var result struct {
		Upstream     json.RawMessage `json:"upstream"`
		Response     json.RawMessage `json:"response"`
		ResponseBody string          `json:"response_body_base64"`
	}
	if err := json.NewDecoder(file).Decode(&result); err != nil {
		t.Fatal(err)
	}
	decoded, err := base64.StdEncoding.DecodeString(result.ResponseBody)
	if err != nil || !bytes.Contains(decoded, []byte("TAIL")) || bytes.Contains(decoded, []byte("fixture-password")) {
		t.Fatalf("extended download failed to capture the tail or redact credentials (length %d): %v", len(decoded), err)
	}
	for _, value := range []string{"fixture-proof", "fixture-session", "fixture-api-key", "fixture-password"} {
		if bytes.Contains(result.Upstream, []byte(value)) || bytes.Contains(result.Response, []byte(value)) {
			t.Fatalf("snapshot metadata exposed %s", value)
		}
	}
}

func TestSnapshotClearFencesQueuedSuccessWrites(t *testing.T) {
	SetDir(t.TempDir())
	success := Exchange{RequestID: "req_queued", Status: 200, URL: "https://example.test/GenerateContent", Epoch: CaptureEpoch(true)}
	failure := Exchange{RequestID: "req_failed", Status: 500, URL: success.URL, Epoch: CaptureEpoch(false)}
	Clear("success")
	if saved := Save(success, 10); saved != "" {
		t.Fatalf("cleared snapshot reappeared: %s", saved)
	}
	if saved := Save(failure, 10); saved == "" {
		t.Fatal("clearing success snapshots prevented a failure snapshot")
	}
}
