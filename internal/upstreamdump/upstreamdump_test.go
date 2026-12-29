package upstreamdump

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"os"
	"regexp"
	"strings"
	"testing"
)

// Tests own the global directory only for their lifetime.
func useSnapshotDir(t testing.TB) string {
	t.Helper()
	oldDir := Dir()
	dir := t.TempDir()
	SetDir(dir)
	t.Cleanup(func() { SetDir(oldDir) })
	return dir
}

func TestUpstreamDumpRejectsTraversalAndFormatsPreview(t *testing.T) {
	useSnapshotDir(t)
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

func TestRequestIDValidationKeepsASCIIPathGrammar(t *testing.T) {
	grammar := regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{0,127}$`)
	check := func(id string) {
		t.Helper()
		if want := grammar.MatchString(id); IsValidRequestID(id) != want {
			t.Fatalf("request ID %q: want valid=%v", id, want)
		}
	}
	for i := range 256 {
		c := string([]byte{byte(i)})
		check(c + "a")
		check("a" + c)
	}
	for n := range 130 {
		check(strings.Repeat("a", n))
	}
	check("req-Alpha_9")
}

func TestPreviewPreservesWireNumbers(t *testing.T) {
	useSnapshotDir(t)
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
	useSnapshotDir(t)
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
	useSnapshotDir(t)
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

func TestPreviewRejectsGarbageAfterMetadata(t *testing.T) {
	useSnapshotDir(t)
	id := "req_invalid"
	path := Save(Exchange{RequestID: id, Status: 500, Body: "[]"}, 0)
	if path == "" {
		t.Fatal("snapshot not saved")
	}
	for _, fixture := range []struct {
		content string
		want    bool
	}{
		{"{\"upstream\":{}}\n \n{}", false},
		{"{\"upstream\":{},\nnot-json", false},
		{"{\"upstream\":{},\n\"response_body_base64\":\"not-closed", false},
		{"{\"upstream\":{}}\n \t", true},
		{"{\"upstream\":{},\n\"legacy\":true}", true},
	} {
		if err := os.WriteFile(path, []byte(fixture.content), 0600); err != nil {
			t.Fatal(err)
		}
		if _, ok := ReadPreview(id); ok != fixture.want {
			t.Fatalf("preview(%q) available = %v, want %v", fixture.content, ok, fixture.want)
		}
	}
}

func TestSaveReportsWhenRetentionEvictsCurrentSnapshot(t *testing.T) {
	useSnapshotDir(t)
	_, _, _, originalTotal := currentLimits()
	t.Cleanup(func() { Configure(0, 0, 0, int(originalTotal)) })
	Configure(0, 0, 0, 1<<20)
	const rpc = "https://example.test/GenerateContent"
	success := Exchange{RequestID: "req_kept", URL: rpc, Status: 200, ResponseSample: []byte(strings.Repeat("x", 1024))}
	info, err := os.Stat(Save(success, 1))
	if err != nil {
		t.Fatal(err)
	}
	// The failure fits the configured cap on its own, but the retained
	// success gets first claim on the bytes and leaves only 64 bytes.
	Configure(0, 0, 0, int(info.Size())+64)
	failure := Exchange{RequestID: "req_evicted", URL: rpc, Status: 500}
	if path := Save(failure, 1); path != "" {
		t.Fatalf("Save reported an evicted archive: %q", path)
	}
	if file, err := OpenFile(failure.RequestID); !os.IsNotExist(err) {
		if file != nil {
			file.Close()
		}
		t.Fatalf("evicted failure remains: %v", err)
	}
}
