package requestmemory

import (
	"bytes"
	"context"
	"errors"
	"io"
	"testing"
	"testing/iotest"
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

func TestIndependentPeaksAndAdditiveReservations(t *testing.T) {
	b := NewBudget(44)
	req, other := NewRequest(b), NewRequest(b)
	check := func(err, want error, used int) {
		t.Helper()
		if err != want || b.Used() != used {
			t.Fatalf("got %v, used=%d; want %v, used=%d", err, b.Used(), want, used)
		}
	}
	check(other.ReserveBody(2), nil, 8)
	check(req.ReserveBody(3), nil, 20)
	check(req.ReserveResponse(2), nil, 28)
	check(req.ReserveResponse(1), nil, 28)
	check(req.ReserveResponse(7), ErrLimitExceeded, 28)
	check(req.ReserveResponse(3), nil, 32)
	for i := 1; i <= 2; i++ {
		check(req.AddBufferedOutput(2), nil, 32+3*2*i)
	}
	req.Close()
	check(req.AddRemoteMedia(1), nil, 8)
	req.Close()
	check(other.ReserveResponse(9), nil, 44)
	other.Close()
	if b.Used() != 0 || b.Rejections() != 1 {
		t.Fatalf("used=%d rejections=%d", b.Used(), b.Rejections())
	}
}

func TestReadAllSizedPreservesReadErrorsAndAccountsForExtraBytes(t *testing.T) {
	prefix := bytes.Repeat([]byte("x"), 1024)
	reject := errors.New("budget exhausted")
	for _, tt := range []struct {
		name   string
		reader io.Reader
		limit  int
		size   int
		err    error
	}{
		{"EOF with final data", iotest.DataErrReader(bytes.NewReader(prefix)), 1024, 1024, nil},
		{"short valid reader", bytes.NewReader(prefix[:900]), 1024, 900, nil},
		{"short interrupted reader", io.MultiReader(bytes.NewReader(prefix[:900]), iotest.ErrReader(io.ErrUnexpectedEOF)), 1024, 900, io.ErrUnexpectedEOF},
		{"extra byte", io.MultiReader(bytes.NewReader(prefix), bytes.NewBufferString("y")), 1025, 1025, nil},
		{"error after exact body", io.MultiReader(bytes.NewReader(prefix), iotest.ErrReader(io.ErrUnexpectedEOF)), 1024, 1024, io.ErrUnexpectedEOF},
		{"extra data before EOF", iotest.DataErrReader(io.MultiReader(bytes.NewReader(prefix), bytes.NewBufferString("yz"))), 1026, 1026, nil},
		{"reject extra byte", io.MultiReader(bytes.NewReader(prefix), bytes.NewBufferString("y")), 1024, 1024, reject},
	} {
		t.Run(tt.name, func(t *testing.T) {
			data, err := ReadAllSized(tt.reader, 1024, func(size int) error {
				if size > tt.limit {
					return reject
				}
				return nil
			})
			if len(data) != tt.size || !errors.Is(err, tt.err) {
				t.Fatalf("got %d bytes, err=%v; want %d bytes, err=%v", len(data), err, tt.size, tt.err)
			}
		})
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

func BenchmarkReadAllSizedExact(b *testing.B) {
	payload := bytes.Repeat([]byte("x"), 64<<10)
	b.SetBytes(int64(len(payload)))
	b.ReportAllocs()
	for b.Loop() {
		data, err := ReadAllSized(bytes.NewReader(payload), len(payload), func(int) error { return nil })
		if err != nil || len(data) != len(payload) {
			b.Fatalf("body returned %d bytes: %v", len(data), err)
		}
	}
}
