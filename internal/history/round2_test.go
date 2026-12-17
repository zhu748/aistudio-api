package history

import (
	"path/filepath"
	"testing"
	"time"
)

func TestHistoryUpdateDeliveryAndOptionsNormalize(t *testing.T) {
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

	// UpdateDelivery previously failed silently due to dead json_type(payload, '$.producer_result') = 'text' predicate.
	fb := 42.5
	s.UpdateDelivery("req_deliv_1", "error", 502, &fb, "broken")

	got, ok := s.Get("req_deliv_1")
	if !ok {
		t.Fatalf("expected req_deliv_1 to exist")
	}
	if got.Result != "error" || got.StatusCode != 502 || got.DeliveryState != "broken" {
		t.Fatalf("UpdateDelivery did not persist changes: %+v", got)
	}
	if got.FirstByteMs == nil || *got.FirstByteMs != 42.5 {
		t.Fatalf("UpdateDelivery did not persist first_byte_ms: %+v", got.FirstByteMs)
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
