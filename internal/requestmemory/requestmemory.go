// Package requestmemory reserves estimated request working memory, a port of
// the Python infrastructure/request_memory module: ASGI bytes, parsed JSON
// and transformed request data are accounted at a multiplier so the gateway
// rejects oversized concurrent work before the container OOMs.
package requestmemory

import (
	"context"
	"errors"
	"io"
	"math"
	"sync"
)

// ErrLimitExceeded is raised when a reservation no longer fits the budget.
var ErrLimitExceeded = errors.New("request memory limit exceeded")

// Budget is the process-wide accounting.
type Budget struct {
	mu         sync.Mutex
	limit      int
	used       int
	rejections int
}

// NewBudget creates a budget with the given byte limit (<=0 disables).
func NewBudget(limit int) *Budget {
	return &Budget{limit: limit}
}

// Request is one live request's reservation.
type Request struct {
	mu       sync.Mutex
	budget   *Budget
	body     int
	response int
	reserved int
	closed   bool
}

type contextKey int

const memoryKey contextKey = iota

// NewRequest binds a request to a budget.
func NewRequest(budget *Budget) *Request {
	return &Request{budget: budget}
}

// Context stores the request reservation on a context.
func (r *Request) Context(ctx context.Context) context.Context {
	return context.WithValue(ctx, memoryKey, r)
}

// FromContext extracts the request reservation (nil when absent).
func FromContext(ctx context.Context) *Request {
	if r, ok := ctx.Value(memoryKey).(*Request); ok {
		return r
	}
	return nil
}

// Reserve applies a delta to the process budget; false means it does not fit.
func (b *Budget) Reserve(delta int) bool {
	if b == nil || b.limit <= 0 || delta == 0 {
		return true
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if delta > 0 && delta > b.limit-b.used {
		b.rejections++
		return false
	}
	b.used += delta
	if b.used < 0 {
		b.used = 0
	}
	return true
}

// Rejections returns the count of rejected reservations.
func (b *Budget) Rejections() int {
	if b == nil {
		return 0
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.rejections
}

// Used returns the currently reserved bytes.
func (b *Budget) Used() int {
	if b == nil {
		return 0
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.used
}

// Limit returns the configured byte limit.
func (b *Budget) Limit() int {
	if b == nil {
		return 0
	}
	return b.limit
}

func (r *Request) reserveLocked(size, factor int) error {
	if size <= 0 || r.closed || r.budget == nil || r.budget.limit <= 0 {
		return nil
	}
	if size > math.MaxInt/factor || !r.budget.Reserve(size*factor) {
		return ErrLimitExceeded
	}
	r.reserved += size * factor
	return nil
}

// ReserveBody grows the request-body reservation (bytes, parsed JSON and the
// encoded upstream form coexist).
func (r *Request) ReserveBody(size int) error {
	if r == nil {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if size > r.body {
		if err := r.reserveLocked(size-r.body, 4); err != nil {
			return err
		}
		r.body = size
	}
	return nil
}

// AddRemoteMedia accounts a downloaded media buffer (download, base64 and the
// encoded upstream request).
func (r *Request) AddRemoteMedia(size int) error {
	if r == nil {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.reserveLocked(size, 4)
}

// ReserveResponse retains the high-water response reservation through
// downstream serialization.
func (r *Request) ReserveResponse(size int) error {
	if r == nil {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if size > r.response {
		if err := r.reserveLocked(size-r.response, 4); err != nil {
			return err
		}
		r.response = size
	}
	return nil
}

// AddBufferedOutput accounts deltas retained for the terminal snapshot.
func (r *Request) AddBufferedOutput(size int) error {
	if r == nil {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.reserveLocked(size, 3)
}

// ReadAll reserves the consumed size before the reader accepts another chunk.
// reserve receives the cumulative byte count, including the latest read.
func ReadAll(reader io.Reader, reserve func(int) error) ([]byte, error) {
	return io.ReadAll(&accountedReader{Reader: reader, reserve: reserve})
}

// ReadAllSized uses a known body size to avoid retaining intermediate buffers
// and copying the complete body. Any bytes past the size are still accounted
// for and returned, so the caller's reader remains responsible for limits.
func ReadAllSized(reader io.Reader, size int, reserve func(int) error) ([]byte, error) {
	if size <= 0 {
		return ReadAll(reader, reserve)
	}
	if err := reserve(size); err != nil {
		return nil, err
	}
	// Small bodies already fit in io.ReadAll's initial buffer.
	if size <= 512 {
		return ReadAll(reader, reserve)
	}
	data := make([]byte, 0, size)
	for len(data) < size {
		n, err := reader.Read(data[len(data):size])
		data = data[:len(data)+n]
		if err == io.EOF {
			return data, nil
		}
		if err != nil {
			return data, err
		}
	}
	// Most sized bodies end here. Probe for EOF without allocating io.ReadAll's
	// scratch buffer, but account and preserve any extra bytes or read error.
	var probe [1]byte
	n, err := reader.Read(probe[:])
	if n > 0 {
		if reserveErr := reserve(size + n); reserveErr != nil {
			return data, reserveErr
		}
		data = append(data, probe[0])
	}
	if err == io.EOF {
		return data, nil
	}
	if err != nil {
		return data, err
	}
	tail, err := io.ReadAll(&accountedReader{Reader: reader, read: len(data), reserve: reserve})
	return append(data, tail...), err
}

type accountedReader struct {
	io.Reader
	read    int
	reserve func(int) error
}

func (r *accountedReader) Read(p []byte) (int, error) {
	n, err := r.Reader.Read(p)
	if n > 0 {
		r.read += n
		if reserveErr := r.reserve(r.read); reserveErr != nil {
			return 0, reserveErr
		}
	}
	return n, err
}

// Close releases the request's reservations.
func (r *Request) Close() {
	if r == nil {
		return
	}
	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		return
	}
	released := r.reserved
	r.reserved = 0
	r.closed = true
	budget := r.budget
	r.mu.Unlock()
	if budget != nil && released > 0 {
		budget.Reserve(-released)
	}
}
