// Package requestctx carries per-request identity and diagnostics through
// context.Context, mirroring the Python request_context ContextVars.
package requestctx

import (
	"context"
	"fmt"
	"maps"
	"math"
	"slices"
	"sync"
	"time"

	"aistudioapi/internal/logging"
)

type contextKey int

const (
	keyIDKey contextKey = iota
	requestIDKey
	traceKey
	trackerKey
)

// AttemptInfo records one upstream attempt within a request.
type AttemptInfo struct {
	ErrorCode  int
	AccountID  string
	Proxy      string
	StatusCode int
	ElapsedMs  float64
	Error      string
}

// Event is one stage transition on the request timeline.
type Event struct {
	Stage     string  `json:"stage"`
	Message   string  `json:"message"`
	ElapsedMs float64 `json:"elapsed_ms"`
	AccountID string  `json:"account_id,omitempty"`
}

// Outcome contains the status needed to classify a request before the final
// timeline event. Reading it does not clone the tracker's diagnostic payload.
type Outcome struct {
	FinishReason string
	Error        string
	ErrorCode    int
}

// Progress holds the common fields used for both full and compact live rows.
type Progress struct {
	Model, RequestedModel  string
	AccountID, AccountName string
	Stage                  string
	FirstByteMs            *float64
}

// TrackerSnapshot is an immutable snapshot of request execution telemetry.
type TrackerSnapshot struct {
	Progress
	KeyID  string
	Proxy  string
	Signer string
	Outcome
	Usage               map[string]any
	FirstThoughtMs      *float64
	FirstContentMs      *float64
	Attempts            []AttemptInfo
	Events              []Event
	RequestParameters   map[string]any
	EffectiveParameters map[string]any
}

// Tracker collects live request execution metadata across layers.
type Tracker struct {
	mu                  sync.Mutex
	startedAt           time.Time
	keyID               string
	model               string
	requestedModel      string
	accountID           string
	accountName         string
	proxy               string
	signer              string
	outcome             Outcome
	stage               string
	usage               map[string]any
	firstByteMs         *float64
	firstThoughtMs      *float64
	firstContentMs      *float64
	attempts            []AttemptInfo
	upstreamStart       time.Time
	events              []Event
	sealed              bool
	requestParameters   map[string]any
	effectiveParameters map[string]any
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

// RecordEvent publishes a stage to the live tracker and the runtime log.
func RecordEvent(ctx context.Context, stage, message string) {
	recordEvent(ctx, stage, message, false)
}

// Finish seals the timeline against further events from a cancelled producer.
func Finish(ctx context.Context, message string) {
	recordEvent(ctx, "finished", message, true)
}

func recordEvent(ctx context.Context, stage, message string, seal bool) {
	t := GetTracker(ctx)
	if t == nil {
		return
	}
	t.mu.Lock()
	if t.sealed {
		t.mu.Unlock()
		return
	}
	t.sealed = seal
	if seal && !t.upstreamStart.IsZero() {
		t.attempts[len(t.attempts)-1].ElapsedMs = float64(time.Since(t.upstreamStart).Microseconds()) / 1000
		t.upstreamStart = time.Time{}
	}
	event := t.appendEvent(stage, logging.RedactText(message), t.accountID)
	model := t.model
	t.mu.Unlock()
	logEvent(ctx, model, event)
}

func (t *Tracker) appendEvent(stage, message, accountID string) Event {
	t.stage = stage
	event := Event{
		Stage: stage, Message: logging.TextPrefix(message, 500),
		ElapsedMs: float64(time.Since(t.startedAt).Microseconds()) / 1000, AccountID: accountID,
	}
	if len(t.events) < 100 {
		t.events = append(t.events, event)
	} else if t.sealed {
		t.events[len(t.events)-1] = event
	}
	return event
}

func logEvent(ctx context.Context, model string, event Event) {
	level := "INFO"
	if event.Stage == "attempt_error" {
		level = "WARNING"
	}
	logging.WithMeta(level, "requests", RequestID(ctx), model, event.AccountID, event.Stage, nil, "%s", event.Message)
}

// RecordOutput timestamps the first actual thinking and visible content separately.
func RecordOutput(ctx context.Context, thinking, answering bool) {
	t := GetTracker(ctx)
	if t == nil || (!thinking && !answering) {
		return
	}
	var events [2]Event
	n := 0
	t.mu.Lock()
	if !t.sealed {
		if thinking && t.firstThoughtMs == nil {
			ms := float64(time.Since(t.startedAt).Microseconds()) / 1000
			t.firstThoughtMs = &ms
			events[n] = t.appendEvent("thinking", "首次收到思考输出", t.accountID)
			n++
		}
		if answering && t.firstContentMs == nil {
			ms := float64(time.Since(t.startedAt).Microseconds()) / 1000
			t.firstContentMs = &ms
			events[n] = t.appendEvent("answering", "首次收到回复内容", t.accountID)
			n++
		}
	}
	model := t.model
	t.mu.Unlock()
	for _, event := range events[:n] {
		logEvent(ctx, model, event)
	}
}

func (t *Tracker) SetUsage(usage map[string]any) {
	if t == nil || len(usage) == 0 {
		return
	}
	copied := cloneDiagnosticMap(usage)
	t.mu.Lock()
	t.usage = copied
	t.mu.Unlock()
}

func (t *Tracker) SetFinishReason(reason string) {
	if t == nil || reason == "" {
		return
	}
	t.mu.Lock()
	t.outcome.FinishReason = reason
	t.mu.Unlock()
}

func (t *Tracker) SetError(msg string) {
	if t == nil {
		return
	}
	t.mu.Lock()
	t.outcome.Error = msg
	t.mu.Unlock()
}

// SetFailure captures the protocol status even after HTTP headers were sent.
func (t *Tracker) SetFailure(status int, msg string) {
	if t == nil {
		return
	}
	t.mu.Lock()
	if !t.sealed {
		t.outcome.Error, t.outcome.ErrorCode = msg, status
	}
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

// BeginUpstream publishes the active attempt before waiting on upstream.
func BeginUpstream(ctx context.Context) {
	t := GetTracker(ctx)
	if t == nil {
		return
	}
	t.mu.Lock()
	if t.sealed {
		t.mu.Unlock()
		return
	}
	t.upstreamStart = time.Now()
	t.attempts = append(t.attempts, AttemptInfo{AccountID: t.accountID, Proxy: t.proxy})
	event := t.appendEvent("upstream", "向上游发送请求", t.accountID)
	model := t.model
	t.mu.Unlock()
	logEvent(ctx, model, event)
}

// MarkUpstreamStatus records the actual upstream HTTP status as soon as headers arrive.
func (t *Tracker) MarkUpstreamStatus(status int) {
	if t == nil {
		return
	}
	t.mu.Lock()
	if !t.sealed && !t.upstreamStart.IsZero() {
		t.attempts[len(t.attempts)-1].StatusCode = status
	}
	t.mu.Unlock()
}

// EndAttempt updates the in-flight entry, or records a preparation failure.
func EndAttempt(ctx context.Context, elapsed time.Duration, errorCode int, message string) {
	t := GetTracker(ctx)
	if t == nil {
		return
	}
	message = logging.TextPrefix(logging.RedactText(message), 500)
	t.mu.Lock()
	if t.sealed {
		t.mu.Unlock()
		return
	}
	a := AttemptInfo{AccountID: t.accountID, Proxy: t.proxy, ElapsedMs: float64(elapsed.Microseconds()) / 1000, ErrorCode: errorCode, Error: message}
	if t.upstreamStart.IsZero() {
		t.attempts = append(t.attempts, a)
	} else {
		i := len(t.attempts) - 1
		started := t.attempts[i]
		a.AccountID, a.Proxy, a.StatusCode = started.AccountID, started.Proxy, started.StatusCode
		t.attempts[i] = a
		t.upstreamStart = time.Time{}
	}
	stage := "upstream_end"
	text := fmt.Sprintf("上游尝试结束 · HTTP %d", a.StatusCode)
	if a.StatusCode == 0 {
		text = "尝试结束 · 未取得上游响应"
	}
	if errorCode != 0 {
		stage = "attempt_error"
		text += fmt.Sprintf(" · %d %s", errorCode, message)
	}
	event := t.appendEvent(stage, text, a.AccountID)
	model := t.model
	t.mu.Unlock()
	logEvent(ctx, model, event)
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

func (t *Tracker) Outcome() Outcome {
	if t == nil {
		return Outcome{}
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.outcome
}

func (t *Tracker) progressLocked() Progress {
	return Progress{
		Model: t.model, RequestedModel: t.requestedModel, AccountID: t.accountID,
		AccountName: t.accountName, Stage: t.stage, FirstByteMs: copyTiming(t.firstByteMs),
	}
}

// UsageTotal reports whether a display total was inferred. Prefer a nonzero
// meter; otherwise count only prompt and completion, not their subcategories.
// Keep nil distinct from a known zero when neither counter was reported.
func UsageTotal(usage map[string]any) (total any, inferred bool) {
	total = usage["total_tokens"]
	switch total {
	case nil, 0, int64(0), float64(0):
	default:
		return total, false
	}
	count := func(v any) (int, bool) {
		switch n := v.(type) {
		case int:
			if n >= 0 {
				return n, true
			}
		case int64:
			if n >= 0 && n <= math.MaxInt {
				return int(n), true
			}
		case float64: // JSON history
			if n >= 0 && float64(int(n)) == n {
				return int(n), true
			}
		}
		return 0, false
	}
	prompt, hasPrompt := count(usage["prompt_tokens"])
	completion, hasCompletion := count(usage["completion_tokens"])
	if (!hasPrompt && !hasCompletion) || prompt > math.MaxInt-completion {
		return total, false
	}
	return prompt + completion, true
}

// LiveSummary reads one consistent view without copying diagnostic details.
func (t *Tracker) LiveSummary() (progress Progress, attempts int, totalTokens any) {
	t.mu.Lock()
	defer t.mu.Unlock()
	totalTokens, _ = UsageTotal(t.usage)
	return t.progressLocked(), len(t.attempts), totalTokens
}

func (t *Tracker) Snapshot() TrackerSnapshot {
	if t == nil {
		return TrackerSnapshot{}
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	attempts := slices.Clone(t.attempts)
	if !t.upstreamStart.IsZero() {
		attempts[len(attempts)-1].ElapsedMs = float64(time.Since(t.upstreamStart).Microseconds()) / 1000
	}
	return TrackerSnapshot{
		Progress:            t.progressLocked(),
		KeyID:               t.keyID,
		Proxy:               t.proxy,
		Signer:              t.signer,
		Outcome:             t.outcome,
		Usage:               cloneDiagnosticMap(t.usage),
		FirstThoughtMs:      copyTiming(t.firstThoughtMs),
		FirstContentMs:      copyTiming(t.firstContentMs),
		Attempts:            attempts,
		Events:              slices.Clone(t.events),
		RequestParameters:   cloneDiagnosticMap(t.requestParameters),
		EffectiveParameters: cloneDiagnosticMap(t.effectiveParameters),
	}
}

// Clone JSON-shaped diagnostics so no snapshot can mutate the tracker's
// published data. Scalar values (including json.Number) need no copy.
func cloneDiagnosticMap(values map[string]any) map[string]any {
	result := maps.Clone(values)
	for key, value := range result {
		result[key] = cloneDiagnosticValue(value)
	}
	return result
}

func cloneDiagnosticValue(value any) any {
	switch v := value.(type) {
	case map[string]any:
		return cloneDiagnosticMap(v)
	case []any:
		result := slices.Clone(v)
		for i, item := range result {
			result[i] = cloneDiagnosticValue(item)
		}
		return result
	case []string:
		return slices.Clone(v)
	default:
		return v
	}
}

func copyTiming(ms *float64) *float64 {
	if ms == nil {
		return nil
	}
	value := *ms
	return &value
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

// WithTrace attaches the signature trace.
func WithTrace(ctx context.Context, value any) context.Context {
	return context.WithValue(ctx, traceKey, value)
}

// Trace returns the signature trace value (nil when absent).
func Trace(ctx context.Context) any {
	return ctx.Value(traceKey)
}
