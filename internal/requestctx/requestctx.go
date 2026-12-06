// Package requestctx carries per-request identity and diagnostics through
// context.Context, mirroring the Python request_context ContextVars.
package requestctx

import (
	"context"
	"sync"
	"time"
)

type contextKey int

const (
	keyIDKey contextKey = iota
	requestIDKey
	protocolKey
	traceKey
	trackerKey
)

// AttemptInfo records one upstream attempt within a request.
type AttemptInfo struct {
	ErrorCode  int
	AccountID  string
	Proxy      string
	StatusCode int
	ElapsedMs  int64
	Error      string
}

// TrackerSnapshot is an immutable snapshot of request execution telemetry.
type TrackerSnapshot struct {
	KeyID          string
	Model          string
	RequestedModel string
	AccountID      string
	AccountName    string
	Proxy          string
	Signer         string
	FinishReason   string
	Error          string
	Stage          string
	Usage          map[string]any
	FirstByteMs    *float64
	Attempts       []AttemptInfo
}

// Tracker collects live request execution metadata across layers.
type Tracker struct {
	mu             sync.Mutex
	startedAt      time.Time
	keyID          string
	model          string
	requestedModel string
	accountID      string
	accountName    string
	proxy          string
	signer         string
	finishReason   string
	errMsg         string
	stage          string
	usage          map[string]any
	firstByteMs    *float64
	attempts       []AttemptInfo
}

// NewTracker constructs a request telemetry tracker anchored to startedAt.
func NewTracker(startedAt time.Time) *Tracker {
	if startedAt.IsZero() {
		startedAt = time.Now()
	}
	return &Tracker{startedAt: startedAt}
}

func (t *Tracker) SetKeyID(keyID string) {
	if t == nil {
		return
	}
	t.mu.Lock()
	t.keyID = keyID
	t.mu.Unlock()
}

func (t *Tracker) SetModel(model, requestedModel string) {
	if t == nil {
		return
	}
	t.mu.Lock()
	if model != "" {
		t.model = model
	}
	if requestedModel != "" && t.requestedModel == "" {
		t.requestedModel = requestedModel
	}
	t.mu.Unlock()
}

func (t *Tracker) SetAccount(id, name, proxy string) {
	if t == nil {
		return
	}
	t.mu.Lock()
	if id != "" {
		t.accountID = id
		t.accountName = name
		t.proxy = proxy
	} else {
		if name != "" {
			t.accountName = name
		}
		if proxy != "" {
			t.proxy = proxy
		}
	}
	t.mu.Unlock()
}

func (t *Tracker) SetSigner(signer string) {
	if t == nil {
		return
	}
	t.mu.Lock()
	t.signer = signer
	t.mu.Unlock()
}

func (t *Tracker) SetStage(stage string) {
	if t == nil {
		return
	}
	t.mu.Lock()
	t.stage = stage
	t.mu.Unlock()
}

func (t *Tracker) SetUsage(usage map[string]any) {
	if t == nil || len(usage) == 0 {
		return
	}
	copied := make(map[string]any, len(usage))
	for k, v := range usage {
		copied[k] = v
	}
	t.mu.Lock()
	t.usage = copied
	t.mu.Unlock()
}

func (t *Tracker) SetFinishReason(reason string) {
	if t == nil || reason == "" {
		return
	}
	t.mu.Lock()
	t.finishReason = reason
	t.mu.Unlock()
}

func (t *Tracker) SetError(msg string) {
	if t == nil {
		return
	}
	t.mu.Lock()
	t.errMsg = msg
	t.mu.Unlock()
}

func (t *Tracker) MarkFirstByte() {
	if t == nil {
		return
	}
	t.mu.Lock()
	if t.firstByteMs == nil {
		ms := float64(time.Since(t.startedAt).Microseconds()) / 1000.0
		t.firstByteMs = &ms
	}
	t.mu.Unlock()
}

func (t *Tracker) AddAttempt(a AttemptInfo) {
	if t == nil {
		return
	}
	t.mu.Lock()
	t.attempts = append(t.attempts, a)
	t.mu.Unlock()
}

func (t *Tracker) KeyIDValue() string {
	if t == nil {
		return ""
	}
	t.mu.Lock()
	id := t.keyID
	t.mu.Unlock()
	return id
}

func (t *Tracker) Snapshot() TrackerSnapshot {
	if t == nil {
		return TrackerSnapshot{}
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	var usageCopy map[string]any
	if len(t.usage) > 0 {
		usageCopy = make(map[string]any, len(t.usage))
		for k, v := range t.usage {
			usageCopy[k] = v
		}
	}
	var fbCopy *float64
	if t.firstByteMs != nil {
		v := *t.firstByteMs
		fbCopy = &v
	}
	return TrackerSnapshot{
		KeyID:          t.keyID,
		Model:          t.model,
		RequestedModel: t.requestedModel,
		AccountID:      t.accountID,
		AccountName:    t.accountName,
		Proxy:          t.proxy,
		Signer:         t.signer,
		FinishReason:   t.finishReason,
		Error:          t.errMsg,
		Stage:          t.stage,
		Usage:          usageCopy,
		FirstByteMs:    fbCopy,
		Attempts:       append([]AttemptInfo(nil), t.attempts...),
	}
}

// WithTracker attaches a request telemetry tracker to ctx.
func WithTracker(ctx context.Context, t *Tracker) context.Context {
	return context.WithValue(ctx, trackerKey, t)
}

// GetTracker returns the request telemetry tracker (nil when absent).
func GetTracker(ctx context.Context) *Tracker {
	if t, ok := ctx.Value(trackerKey).(*Tracker); ok {
		return t
	}
	return nil
}

// WithKeyID attaches the authenticated API key identity.
func WithKeyID(ctx context.Context, keyID string) context.Context {
	return context.WithValue(ctx, keyIDKey, keyID)
}

// KeyID returns the authenticated API key identity ("" when anonymous).
func KeyID(ctx context.Context) string {
	if v, ok := ctx.Value(keyIDKey).(string); ok && v != "" {
		return v
	}
	if t := GetTracker(ctx); t != nil {
		return t.KeyIDValue()
	}
	return ""
}

// WithRequestID attaches the gateway request id.
func WithRequestID(ctx context.Context, id string) context.Context {
	return context.WithValue(ctx, requestIDKey, id)
}

// RequestID returns the gateway request id ("" when absent).
func RequestID(ctx context.Context) string {
	if v, ok := ctx.Value(requestIDKey).(string); ok {
		return v
	}
	return ""
}

// WithProtocol attaches the wire protocol label (gemini/openai/claude/responses).
func WithProtocol(ctx context.Context, protocol string) context.Context {
	return context.WithValue(ctx, protocolKey, protocol)
}

// Protocol returns the wire protocol label (defaults to "").
func Protocol(ctx context.Context) string {
	if v, ok := ctx.Value(protocolKey).(string); ok {
		return v
	}
	return ""
}

// WithTrace attaches the signature trace.
func WithTrace(ctx context.Context, value any) context.Context {
	return context.WithValue(ctx, traceKey, value)
}

// Trace returns the signature trace value (nil when absent).
func Trace(ctx context.Context) any {
	return ctx.Value(traceKey)
}
