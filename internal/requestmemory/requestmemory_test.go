package requestmemory

import (
	"bytes"
	"context"
	"errors"
	"testing"
)

func TestBudgetReserveReleaseAndReject(t *testing.T) {
	b := NewBudget(1000)
	req := NewRequest(b)
	if err := req.ReserveBody(100); err != nil { // 400 bytes reserved
		t.Fatalf("ReserveBody: %v", err)
	}
	if b.Used() != 400 {
		t.Fatalf("Used() = %d, want 400", b.Used())
	}
	// Smaller or equal ReserveBody is a no-op.
	if err := req.ReserveBody(80); err != nil {
		t.Fatalf("smaller ReserveBody: %v", err)
	}
	if b.Used() != 400 {
		t.Fatalf("Used() after smaller ReserveBody = %d, want 400", b.Used())
	}
	// Exceeding limit fails and increments Rejections.
	if err := req.AddRemoteMedia(200); !errors.Is(err, ErrLimitExceeded) {
		t.Fatalf("expected ErrLimitExceeded, got %v", err)
	}
	if b.Rejections() != 1 || b.Used() != 400 {
		t.Fatalf("unexpected budget state: used=%d rejections=%d", b.Used(), b.Rejections())
	}
	req.Close()
	req.Close() // idempotent
	if b.Used() != 0 {
		t.Fatalf("expected Used() == 0 after Close, got %d", b.Used())
	}
}

func TestReadAllAndContextRoundTrip(t *testing.T) {
	b := NewBudget(400)
	req := NewRequest(b)
	defer req.Close()
	ctx := req.Context(context.Background())
	if FromContext(ctx) != req {
		t.Fatal("FromContext did not return attached Request")
	}
	data, err := ReadAll(bytes.NewReader([]byte("hello world")), req.ReserveBody)
	if err != nil || string(data) != "hello world" {
		t.Fatalf("ReadAll = (%q, %v)", data, err)
	}
	big := bytes.Repeat([]byte("x"), 200) // 200 * 4 = 800 > 400
	if _, err := ReadAll(bytes.NewReader(big), req.ReserveBody); !errors.Is(err, ErrLimitExceeded) {
		t.Fatalf("expected ErrLimitExceeded on oversized ReadAll, got %v", err)
	}
}
