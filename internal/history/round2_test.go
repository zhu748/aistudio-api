package history

import (
	"path/filepath"
	"testing"
	"time"
)

func TestHistorySyncReceiptAndOptionsNormalize(t *testing.T) {
	path := filepath.Join(t.TempDir(), "requests.sqlite3")
	s := New(path, true, 7, 1000)
	defer s.Close()

	now := float64(time.Now().Unix())
	s.Finish(Record{
		RequestID:  "req_deliv_1",
		StartedAt:  now,
		Model:      "models/gemini-3.8-flash",
		AccountID:  "acc1",
		KeyID:      "k1",
		Result:     "success",
		StatusCode: 200,
		Protocol:   "gemini",
	})
	s.Finish(Record{
		RequestID:  "req_deliv_2",
		StartedAt:  now + 1,
		Model:      "gemini-3.8-flash",
		AccountID:  "acc1",
		KeyID:      "k1",
		Result:     "success",
		StatusCode: 200,
		Protocol:   "openai",
	})

	// Legacy rows without producer_result still get delivery metadata.
	// A broken delivery must not overwrite the recorded producer outcome.
	if err := s.SyncResumeReceipt("req_deliv_1", 502, new(42.5), "broken"); err != nil {
		t.Fatal(err)
	}
	got, ok, err := s.GetContext(t.Context(), "req_deliv_1")
	if err != nil || !ok || got.Result != "success" || got.StatusCode != 502 || got.DeliveryState != "broken" {
		t.Fatalf("receipt: %+v, found=%v err=%v", got, ok, err)
	}
	if got.FirstByteMs == nil || *got.FirstByteMs != 42.5 {
		t.Fatalf("missing or incorrect first_byte_ms: %v", got.FirstByteMs)
	}

	// ModelKeyOptionsContext should normalize and deduplicate "models/gemini-3.8-flash" and "gemini-3.8-flash".
	opts, err := s.ModelKeyOptionsContext(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	models, _ := opts["models"].([]string)
	if len(models) != 1 || models[0] != "gemini-3.8-flash" {
		t.Fatalf("expected deduplicated models [gemini-3.8-flash], got %#v", opts["models"])
	}
}
