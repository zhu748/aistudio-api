package api

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"aistudioapi/internal/config"
	"aistudioapi/internal/history"
	"aistudioapi/internal/logging"
	"aistudioapi/internal/requestctx"
)

// Bounded process-local response journal for opted-in model calls, a port of
// the Python request_replay/request_resume pair: one logical producer, one
// physical subscriber, SSE-record cursors, HMAC owner isolation, bounded
// tombstones, per-owner budgets and a disconnect grace window.

const (
	resumeMaxRuns      = 32
	resumeOwnerRuns    = 8
	resumeMaxBytes     = 32 << 20
	resumeOwnerBytes   = 8 << 20
	resumeTombstoneTTL = 120 * time.Second
	resumeTombstoneMax = 256
	maxResumeRecords   = 4096
	defaultGrace       = 30 * time.Second
)

var runKeyRe = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`)
var resumeCursorRe = regexp.MustCompile(`^(0|[1-9][0-9]{0,8})$`)

func validRunKey(key string) bool { return runKeyRe.MatchString(key) }

type resumeIdentity [32]byte

type sseFrameKind uint8

const (
	unknownSSEFrame sseFrameKind = iota
	contentSSEFrame
	terminalSSEFrame
)

type resumeRecord struct {
	data []byte // one complete SSE data record (with its terminator)
	kind sseFrameKind
}

type resumeReceipt struct {
	status    int
	firstByte *float64
	state     string
}

type resumeRun struct {
	mu             sync.Mutex
	cond           *sync.Cond
	owner          resumeIdentity
	key            resumeIdentity
	records        []resumeRecord
	partial        []byte
	sseLineHasText bool
	ssePendingCR   bool
	bytes          int
	unary          []byte
	isSSE          bool
	headersSet     bool
	activated      bool
	finished       bool
	broken         bool
	aborted        bool
	retired        bool
	status         int
	headers        [][2]string
	expiresAt      time.Time
	grace          time.Duration
	attachment     *resumeAttachment
	timer          *time.Timer
	cancel         context.CancelFunc
	requestID      string
	protocol       string
	startedAt      time.Time
	firstByte      *float64
	physicalStatus int
	delivered      bool
	retireReason   string
	tracker        *requestctx.Tracker
	storedReceipt  resumeReceipt
	receiptMu      sync.Mutex
}

type resumeCtxKey struct{}

func activateResume(ctx context.Context) {
	if run, ok := ctx.Value(resumeCtxKey{}).(*resumeRun); ok && run != nil {
		run.mu.Lock()
		run.activated = true
		run.mu.Unlock()
	}
}

func rejectResume(ctx context.Context) {
	if run, ok := ctx.Value(resumeCtxKey{}).(*resumeRun); ok && run != nil {
		run.mu.Lock()
		run.activated = false
		run.mu.Unlock()
	}
}

type resumeAttachment struct {
	context.Context
	clientDone <-chan struct{}
	cancel     context.CancelFunc
	controller *http.ResponseController
	mu         sync.Mutex
	writing    bool
	deadline   time.Time
}

// interruptWrite releases a blocked write on a replaced or disconnected
// attachment. A writer can set its regular deadline only before this fence.
func (a *resumeAttachment) interruptWrite() {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.writing && a.controller != nil {
		_ = a.controller.SetWriteDeadline(time.Now().Add(-time.Millisecond))
	}
}

func (a *resumeAttachment) write(deadline time.Time, send func() error) error {
	a.mu.Lock()
	if err := a.Err(); err != nil {
		a.mu.Unlock()
		return err
	}
	// The HTTP request can be canceled before cancellation propagates to
	// our child context. Don't start another write (or a terminal flush)
	// on that connection in the gap. In-flight writes keep their semantics.
	select {
	case <-a.clientDone:
		a.mu.Unlock()
		return context.Canceled
	default:
	}
	if a.controller != nil && deadline != a.deadline {
		_ = a.controller.SetWriteDeadline(deadline)
		a.deadline = deadline
	}
	a.writing = true
	a.mu.Unlock()
	defer func() {
		a.mu.Lock()
		a.writing = false
		a.mu.Unlock()
	}()
	return send()
}

// Only a successful flush ends the timed write. Keep the physical
// deadline through a buffered Write, and never undo a takeover interrupt.
func (a *resumeAttachment) flush(deadline time.Time, send func() error) error {
	err := a.write(deadline, send)
	if err == nil && !deadline.IsZero() {
		a.mu.Lock()
		if a.controller != nil && a.Err() == nil {
			_ = a.controller.SetWriteDeadline(time.Time{})
			a.deadline = time.Time{}
		}
		a.mu.Unlock()
	}
	return err
}

// resumeRegistry keeps bounded journals of streamed responses for reconnects.
type resumeRegistry struct {
	mu          sync.Mutex
	closed      bool
	secret      []byte
	runs        map[resumeIdentity]*resumeRun
	tombstones  map[resumeIdentity]time.Time
	tombOrder   []resumeIdentity
	ownerRuns   map[resumeIdentity]int
	ownerBytes  map[resumeIdentity]int
	checksTotal int
	ownerChecks map[resumeIdentity]int
	bytes       int
	history     *history.Store
	receipts    sync.WaitGroup
}

func (reg *resumeRegistry) close() {
	reg.mu.Lock()
	reg.closed = true
	for _, run := range reg.runs {
		reg.retireLocked(run, "shutdown")
	}
	reg.mu.Unlock()
	reg.receipts.Wait()
}

func newResumeRegistry() *resumeRegistry {
	secret := make([]byte, 32)
	_, _ = rand.Read(secret)
	r := &resumeRegistry{
		secret:      secret,
		runs:        map[resumeIdentity]*resumeRun{},
		tombstones:  map[resumeIdentity]time.Time{},
		ownerRuns:   map[resumeIdentity]int{},
		ownerBytes:  map[resumeIdentity]int{},
		ownerChecks: map[resumeIdentity]int{},
	}
	return r
}

func (reg *resumeRegistry) ownerMAC(credential string) resumeIdentity {
	mac := hmac.New(sha256.New, reg.secret)
	mac.Write([]byte("owner:" + credential))
	var out resumeIdentity
	copy(out[:], mac.Sum(nil))
	return out
}

func (reg *resumeRegistry) runMAC(key string) resumeIdentity {
	mac := hmac.New(sha256.New, reg.secret)
	mac.Write([]byte("run:" + key))
	var out resumeIdentity
	copy(out[:], mac.Sum(nil))
	return out
}

func (reg *resumeRegistry) reserve(owner resumeIdentity, delta int) bool {
	if delta > 0 && (reg.bytes+delta > resumeMaxBytes || reg.ownerBytes[owner]+delta > resumeOwnerBytes) {
		return false
	}
	reg.bytes += delta
	if reg.bytes < 0 {
		reg.bytes = 0
	}
	reg.ownerBytes[owner] += delta
	if reg.ownerBytes[owner] <= 0 {
		delete(reg.ownerBytes, owner)
	}
	return true
}

func (reg *resumeRegistry) beginAttachCheck(owner resumeIdentity) bool {
	reg.mu.Lock()
	defer reg.mu.Unlock()
	if reg.checksTotal >= resumeMaxRuns || reg.ownerChecks[owner] >= resumeOwnerRuns {
		return false
	}
	reg.checksTotal++
	reg.ownerChecks[owner]++
	return true
}

func (reg *resumeRegistry) endAttachCheck(owner resumeIdentity) {
	reg.mu.Lock()
	defer reg.mu.Unlock()
	if reg.checksTotal > 0 {
		reg.checksTotal--
	}
	reg.ownerChecks[owner]--
	if reg.ownerChecks[owner] <= 0 {
		delete(reg.ownerChecks, owner)
	}
}

func (reg *resumeRegistry) lookup(owner, key resumeIdentity) (*resumeRun, bool, bool) {
	reg.mu.Lock()
	defer reg.mu.Unlock()
	now := time.Now()
	for len(reg.tombOrder) > 0 {
		oldest := reg.tombOrder[0]
		expiry, ok := reg.tombstones[oldest]
		if !ok {
			reg.tombOrder = reg.tombOrder[1:]
			continue
		}
		if now.After(expiry) {
			delete(reg.tombstones, oldest)
			reg.tombOrder = reg.tombOrder[1:]
			continue
		}
		break
	}
	id := combinedID(owner, key)
	if expiry, tombstoned := reg.tombstones[id]; tombstoned {
		if now.After(expiry) {
			delete(reg.tombstones, id)
		} else {
			return nil, false, true
		}
	}
	run, ok := reg.runs[id]
	if ok && reg.retireExpiredLocked(run, now) {
		return nil, false, true
	}
	return run, ok, false
}

func combinedID(owner, key resumeIdentity) resumeIdentity {
	var out resumeIdentity
	for i := range owner {
		out[i] = owner[i] ^ key[i]
	}
	return out
}

func (reg *resumeRegistry) retireLocked(run *resumeRun, reason string) {
	run.mu.Lock()
	defer run.mu.Unlock()
	reg.retireRunLocked(run, reason)
}

func (reg *resumeRegistry) retireExpiredLocked(run *resumeRun, now time.Time) bool {
	run.mu.Lock()
	defer run.mu.Unlock()
	if !run.expiredLocked(now) {
		return false
	}
	reg.retireRunLocked(run, expiryReason(run))
	return true
}

func (r *resumeRun) expiredLocked(now time.Time) bool {
	return !r.expiresAt.IsZero() && !now.Before(r.expiresAt) && (r.attachment == nil || r.finished)
}

func expiryReason(run *resumeRun) string {
	if run.finished {
		return "expired"
	}
	return "grace_elapsed"
}

// retireRunLocked requires both the registry and run locks. In particular,
// a new attachment cannot slip between checking that a run is idle and retiring it.
func (reg *resumeRegistry) retireRunLocked(run *resumeRun, reason string) {
	id := combinedID(run.owner, run.key)
	if reg.runs[id] != run {
		return
	}
	delete(reg.runs, id)
	reg.ownerRuns[run.owner]--
	if reg.ownerRuns[run.owner] <= 0 {
		delete(reg.ownerRuns, run.owner)
	}
	reg.discardJournalLocked(run)
	run.retired = true
	run.retireReason = reason
	run.stopTimerLocked()
	if run.attachment != nil {
		attachment := run.attachment
		attachment.cancel()
		run.attachment = nil
		go attachment.interruptWrite()
	}
	if !run.finished && run.cancel != nil {
		run.cancel()
	}
	if run.finished && reg.history != nil {
		reg.receipts.Go(func() { run.syncReceipt(reg.history) })
	}
	reg.tombstones[id] = time.Now().Add(resumeTombstoneTTL)
	reg.tombOrder = append(reg.tombOrder, id)
	for len(reg.tombOrder) > resumeTombstoneMax {
		delete(reg.tombstones, reg.tombOrder[0])
		reg.tombOrder = reg.tombOrder[1:]
	}
}

// discardJournalLocked releases replay storage under both locks.
func (reg *resumeRegistry) discardJournalLocked(run *resumeRun) {
	reg.reserve(run.owner, -run.bytes)
	run.bytes = 0
	run.partial = nil
	run.records = nil
	run.unary = nil
	run.broken = true
	run.cond.Broadcast()
}

func (r *resumeRun) stopTimerLocked() {
	if r.timer != nil {
		r.timer.Stop()
		r.timer = nil
	}
}

// expireAtLocked fences obsolete timers. Finished responses retain a fixed
// expiry even while a subscriber reads the saved result.
func (r *resumeRun) expireAtLocked(reg *resumeRegistry, deadline time.Time) {
	r.stopTimerLocked()
	if r.retired {
		return
	}
	r.expiresAt = deadline
	r.timer = time.AfterFunc(max(0, time.Until(deadline)), func() {
		reg.mu.Lock()
		defer reg.mu.Unlock()
		r.mu.Lock()
		defer r.mu.Unlock()
		if !r.retired && r.expiresAt.Equal(deadline) && r.expiredLocked(time.Now()) {
			reg.retireRunLocked(r, expiryReason(r))
		}
	})
}

func (r *resumeRun) detach(reg *resumeRegistry, attachment *resumeAttachment) {
	r.mu.Lock()
	if r.attachment != attachment {
		r.mu.Unlock()
		return
	}
	r.attachment = nil
	attachment.cancel()
	if !r.retired && !r.finished && !r.aborted {
		grace := r.grace
		if r.broken {
			grace = 0
		}
		r.expireAtLocked(reg, time.Now().Add(grace))
	}
	r.cond.Broadcast()
	r.mu.Unlock()
	attachment.interruptWrite()
}

// create registers a live run; returns (nil, true) when an active run with the
// same (owner, key) already exists, or (nil, false) when budgets are exhausted.
func (reg *resumeRegistry) create(owner, key resumeIdentity, requestID string, cancel context.CancelFunc, grace time.Duration, original *resumeAttachment) (*resumeRun, bool) {
	return reg.createRun(owner, key, requestID, cancel, grace, original, true)
}

func (reg *resumeRegistry) createRun(owner, key resumeIdentity, requestID string, cancel context.CancelFunc, grace time.Duration, original *resumeAttachment, activated bool) (*resumeRun, bool) {
	reg.mu.Lock()
	defer reg.mu.Unlock()
	if reg.closed {
		return nil, false
	}
	id := combinedID(owner, key)
	if time.Now().Before(reg.tombstones[id]) {
		return nil, true
	}
	if existing, exists := reg.runs[id]; exists {
		reg.retireExpiredLocked(existing, time.Now())
		return nil, true
	}
	if len(reg.runs) >= resumeMaxRuns || reg.ownerRuns[owner] >= resumeOwnerRuns {
		// Sweep any expired runs before rejecting.
		now := time.Now()
		for _, r := range reg.runs {
			reg.retireExpiredLocked(r, now)
		}
	}
	if len(reg.runs) >= resumeMaxRuns || reg.ownerRuns[owner] >= resumeOwnerRuns {
		return nil, false
	}
	delete(reg.tombstones, id)
	reg.tombOrder = slices.DeleteFunc(reg.tombOrder, func(other resumeIdentity) bool { return other == id })
	run := &resumeRun{
		owner: owner, key: key,
		requestID: requestID, status: 200, cancel: cancel,
		grace: grace, attachment: original, activated: activated,
	}
	run.cond = sync.NewCond(&run.mu)
	reg.runs[id] = run
	reg.ownerRuns[owner]++
	return run, false
}

// recordWrite feeds response bytes into the run's journal (SSE record split).
// Lock ordering is always reg.mu -> r.mu.
func (r *resumeRun) recordWrite(reg *resumeRegistry, data []byte) bool {
	return r.recordFrame(reg, data, unknownSSEFrame)
}

func (r *resumeRun) recordFrame(reg *resumeRegistry, data []byte, kind sseFrameKind) bool {
	if len(data) == 0 {
		return true
	}
	reg.mu.Lock()
	defer reg.mu.Unlock()
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.broken || r.retired {
		return false
	}
	stored := false
	if r.isSSE && kind != unknownSSEFrame && len(r.partial) == 0 {
		// The model encoder supplied an exact single frame and its kind.
		stored = r.appendRecordLocked(reg, data, kind)
	} else if r.isSSE {
		stored = r.recordSSELocked(reg, data)
	} else if reg.reserve(r.owner, len(data)) {
		r.unary = append(r.unary, data...)
		r.bytes += len(data)
		stored = true
	}
	if stored {
		r.cond.Broadcast()
	} else {
		reg.discardJournalLocked(r)
	}
	return stored
}

func (r *resumeRun) appendRecordLocked(reg *resumeRegistry, data []byte, kind sseFrameKind) bool {
	if len(r.records) >= maxResumeRecords || !reg.reserve(r.owner, len(data)) {
		return false
	}
	// Model encoders transfer an immutable, exact-size frame. Generic
	// writes (including multi-event batches) may reuse the input buffer.
	if kind == unknownSSEFrame {
		data = bytes.Clone(data)
	}
	r.records = append(r.records, resumeRecord{data: data, kind: kind})
	r.bytes += len(data)
	return true
}

// feedSSELocked handles the EventSource line endings (LF, CRLF or bare CR)
// independently of Write boundaries. Delay only an ambiguous trailing CR;
// keep original wire bytes and reserve any incomplete suffix before copying.
func (r *resumeRun) recordSSELocked(reg *resumeRegistry, data []byte) bool {
	return r.feedSSELocked(reg, data, false)
}

func (r *resumeRun) feedSSELocked(reg *resumeRegistry, data []byte, final bool) bool {
	start, pos := 0, 0
	emit := func(end int) bool {
		part := data[start:end]
		start = end
		if len(r.partial) == 0 {
			dataField, control := sseFields(part)
			if dataField {
				return r.appendRecordLocked(reg, part, unknownSSEFrame)
			}
			return !control // An id/retry-only event cannot be silently discarded.
		}
		if !reg.reserve(r.owner, len(part)) {
			return false
		}
		r.bytes += len(part)
		record := append(r.partial, part...)
		r.partial = nil
		dataField, control := sseFields(record)
		if dataField {
			if len(r.records) >= maxResumeRecords {
				return false
			}
			r.records = append(r.records, resumeRecord{data: record, kind: unknownSSEFrame})
			return true
		}
		reg.reserve(r.owner, -len(record))
		r.bytes -= len(record)
		return !control
	}
	endLine := func(end int) bool {
		blank := !r.sseLineHasText
		r.sseLineHasText = false
		return !blank || emit(end)
	}
	if r.ssePendingCR && (len(data) > 0 || final) {
		r.ssePendingCR = false
		if len(data) > 0 && data[0] == '\n' {
			pos++
		}
		if !endLine(pos) {
			return false
		}
	}
	for pos < len(data) {
		i := bytes.IndexAny(data[pos:], "\r\n")
		if i < 0 {
			r.sseLineHasText = true
			break
		}
		if i > 0 {
			r.sseLineHasText = true
		}
		pos += i + 1
		if data[pos-1] == '\r' {
			if pos == len(data) && !final {
				r.ssePendingCR = true
				break
			}
			if pos < len(data) && data[pos] == '\n' {
				pos++
			}
		}
		if !endLine(pos) {
			return false
		}
	}
	if rest := data[start:]; len(rest) > 0 {
		if !reg.reserve(r.owner, len(rest)) {
			return false
		}
		r.partial = append(r.partial, rest...)
		r.bytes += len(rest)
	}
	return !final || len(r.partial) == 0
}

func sseFields(record []byte) (data, control bool) {
	for len(record) > 0 {
		line := record
		end := bytes.IndexAny(record, "\r\n")
		if end >= 0 {
			line, record = record[:end], record[end+1:]
		} else {
			record = nil
		}
		field, _, _ := bytes.Cut(line, []byte(":"))
		switch string(field) {
		case "data":
			return true, control
		case "id", "retry":
			control = true
		}
	}
	return false, control
}

// finish seals the journal after the producer exits.
func (r *resumeRun) finish(reg *resumeRegistry, grace time.Duration) {
	reg.mu.Lock()
	defer reg.mu.Unlock()
	r.mu.Lock()
	defer r.mu.Unlock()
	// The cancel closure holds the producer's parent context, including the
	// original upload. Only the response belongs in the sealed replay journal.
	r.cancel = nil
	r.tracker = nil
	// A partial final event is not a successful EOF. A following GET must
	// report that the journal is unavailable, not replay a truncated 200.
	if r.isSSE && !r.broken && !r.feedSSELocked(reg, nil, true) {
		reg.discardJournalLocked(r)
	}
	if !r.activated {
		id := combinedID(r.owner, r.key)
		if reg.runs[id] == r {
			delete(reg.runs, id)
			reg.ownerRuns[r.owner]--
			if reg.ownerRuns[r.owner] <= 0 {
				delete(reg.ownerRuns, r.owner)
			}
		}
		reg.discardJournalLocked(r)
		r.retired = true
		r.retireReason = "validation_rejected"
		r.finished = true
		r.stopTimerLocked()
		r.cond.Broadcast()
		return
	}
	if !r.headersSet {
		reg.discardJournalLocked(r)
		if r.status == 0 || r.status == http.StatusOK {
			r.status = http.StatusInternalServerError
		}
	}
	r.finished = true
	if grace < 0 {
		grace = defaultGrace
	}
	if !r.retired {
		deadline := r.expiresAt
		if deadline.IsZero() {
			deadline = time.Now().Add(grace)
		}
		r.expireAtLocked(reg, deadline)
	}
	r.cond.Broadcast()
}

func (r *resumeRun) recordPhysicalStatus(attachment *resumeAttachment, status int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.attachment == attachment && !r.retired && r.physicalStatus == 0 {
		r.physicalStatus = status
	}
}

// recordAcceptedData is called only after the current connection accepts data.
func (r *resumeRun) recordAcceptedData(attachment *resumeAttachment, delivered bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.attachment != attachment || r.retired {
		return
	}
	if r.firstByte == nil && !r.startedAt.IsZero() {
		ms := float64(time.Since(r.startedAt).Microseconds()) / 1000
		r.firstByte = &ms
		r.tracker.MarkFirstByte()
	}
	r.delivered = r.delivered || delivered
}

func (r *resumeRun) receiptLocked() resumeReceipt {
	receipt := resumeReceipt{status: r.physicalStatus, firstByte: r.firstByte, state: "awaiting_delivery"}
	switch {
	case r.delivered:
		receipt.state = "delivered"
	case r.retired:
		receipt.state = "expired"
	case r.broken || !r.headersSet:
		receipt.state = "broken"
	}
	return receipt
}

// syncReceipt only updates the existing history row after production has
// persisted it. Serialize updates without holding the journal locks across SQL.
func (r *resumeRun) syncReceipt(store *history.Store) {
	if store == nil || r.requestID == "" {
		return
	}
	r.receiptMu.Lock()
	defer r.receiptMu.Unlock()
	r.mu.Lock()
	receipt := r.receiptLocked()
	if !r.finished || receipt == r.storedReceipt {
		r.mu.Unlock()
		return
	}
	r.mu.Unlock()
	if err := store.SyncResumeReceipt(r.requestID, receipt.status, receipt.firstByte, receipt.state); err != nil {
		logging.Warning("history", "更新续接交付记录失败: %v", err)
		return
	}
	r.mu.Lock()
	r.storedReceipt = receipt
	r.mu.Unlock()
}

func isResumeTerminal(protocol string, isSSE bool, frame []byte) bool {
	if !isSSE {
		// Unary handlers write the complete JSON in one call. Keepalives
		// use whitespace writes before that JSON.
		return len(bytes.TrimSpace(frame)) > 0
	}
	// A dispatched SSE event ends in two line endings. Count CRLF as one
	// even when the previous event was journalled from separate writes.
	end := len(frame)
	for range 2 {
		if end == 0 {
			return false
		}
		switch frame[end-1] {
		case '\n':
			end--
			if end > 0 && frame[end-1] == '\r' {
				end--
			}
		case '\r':
			end--
		default:
			return false
		}
	}
	line := frame[:bytes.IndexAny(frame, "\r\n")]
	switch string(line) {
	case "data: [DONE]", "event: message_stop", "event: error", "event: response.completed", "event: response.incomplete", "event: response.failed":
		return true
	}
	if bytes.HasPrefix(line, []byte(`data: {"error":`)) {
		return true
	}
	if protocol != "gemini" || !bytes.Contains(line, []byte(`"finishReason":`)) {
		return false
	}
	var payload struct {
		Candidates []struct{ FinishReason string }
	}
	return bytes.HasPrefix(line, []byte("data: ")) && json.Unmarshal(line[len("data: "):], &payload) == nil &&
		len(payload.Candidates) > 0 && payload.Candidates[0].FinishReason != ""
}

// resumeWriter journals the producer's response and sends it to the original
// connection while it owns the attachment.
type resumeWriter struct {
	http.ResponseWriter
	run             *resumeRun
	reg             *resumeRegistry
	attachment      *resumeAttachment
	stop            func() bool
	cancel          context.CancelFunc
	headersSet      bool
	isSSE           bool
	deadline        time.Time
	pendingTerminal bool
}

func (w *resumeWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

func (w *resumeWriter) SetWriteDeadline(deadline time.Time) error {
	w.deadline = deadline
	return nil
}

func (w *resumeWriter) WriteHeader(status int) {
	if w.headersSet {
		return
	}
	w.headersSet = true
	run := w.run
	run.mu.Lock()
	run.status = status
	run.headersSet = true
	if status < http.StatusBadRequest {
		run.activated = true
	}
	for name, values := range w.Header() {
		switch strings.ToLower(name) {
		case "content-type", "x-request-id", "retry-after", "cache-control":
			for _, value := range values {
				run.headers = append(run.headers, [2]string{name, value})
			}
		}
	}
	w.isSSE = strings.Contains(strings.ToLower(w.Header().Get("Content-Type")), "text/event-stream")
	run.isSSE = w.isSSE
	run.cond.Broadcast()
	run.mu.Unlock()
	_ = w.attachment.write(w.deadline, func() error {
		w.ResponseWriter.WriteHeader(status)
		return nil
	})
}

func (w *resumeWriter) Write(b []byte) (int, error) {
	return w.writeFrame(b, unknownSSEFrame)
}

// A known kind transfers ownership of a complete event to the journal.
// Ordinary Write callers retain ownership of their buffers.
func (w *resumeWriter) writeFrame(b []byte, kind sseFrameKind) (int, error) {
	if !w.headersSet {
		w.WriteHeader(http.StatusOK)
	}
	w.run.recordFrame(w.reg, b, kind)
	var n int
	err := w.attachment.write(w.deadline, func() error {
		var err error
		n, err = w.ResponseWriter.Write(b)
		if n > 0 {
			if !w.isSSE {
				w.run.recordPhysicalStatus(w.attachment, w.run.status)
			}
			terminal := err == nil && n == len(b) && (kind == terminalSSEFrame ||
				kind == unknownSSEFrame && isResumeTerminal(w.run.protocol, w.isSSE, b))
			w.pendingTerminal = terminal
			w.run.recordAcceptedData(w.attachment, false)
		}
		return err
	})
	if err != nil {
		if err := w.handleDisconnect(err); err != nil {
			return n, err
		}
		return len(b), nil
	}
	return n, nil
}

func (w *resumeWriter) Flush() { _ = w.FlushError() }

func (w *resumeWriter) FlushError() error {
	if !w.headersSet {
		w.WriteHeader(http.StatusOK)
	}
	err := w.attachment.flush(w.deadline, func() error {
		err := http.NewResponseController(w.ResponseWriter).Flush()
		if err == nil || errors.Is(err, http.ErrNotSupported) {
			w.run.recordPhysicalStatus(w.attachment, w.run.status)
			if w.pendingTerminal {
				w.run.recordAcceptedData(w.attachment, true)
			}
		}
		w.pendingTerminal = false
		return err
	})
	if err != nil && !errors.Is(err, http.ErrNotSupported) {
		return w.handleDisconnect(err)
	}
	return nil
}

func (w *resumeWriter) handleDisconnect(err error) error {
	w.run.detach(w.reg, w.attachment)
	w.run.mu.Lock()
	canResume := !w.run.broken && !w.run.retired && (w.run.attachment != nil || w.run.grace > 0)
	w.run.mu.Unlock()
	if canResume {
		return nil
	}
	w.cancel()
	return err
}

// invalidateJournal wakes attached readers and releases buffered frames after
// a producer abort. Keep the run so later reattachments get replay_unavailable.
func (w *resumeWriter) invalidateJournal() {
	w.reg.mu.Lock()
	defer w.reg.mu.Unlock()
	w.run.mu.Lock()
	defer w.run.mu.Unlock()
	// The producer is already unwinding. A live subscriber can detach
	// before finish seals the journal; do not turn this failure into a
	// zero-grace expiry in that gap.
	w.run.aborted = true
	w.reg.discardJournalLocked(w.run)
}

func (w *resumeWriter) deliveryState() string {
	w.run.mu.Lock()
	defer w.run.mu.Unlock()
	return w.run.receiptLocked().state
}

func (s *Server) writeResumeError(w http.ResponseWriter, status int, code string) {
	w.Header().Set("Cache-Control", "no-store")
	s.writeJSON(w, status, map[string]any{
		"error": map[string]string{"code": code, "message": strings.ReplaceAll(code, "_", " ")},
	})
}

// handleResume serves reattachment requests: GET (follow live), DELETE
// (cancel), POST is handled by the generation routes through the run header.
func (s *Server) handleResume(w http.ResponseWriter, r *http.Request) {
	key := r.Header.Get("x-aistudio-run-key")
	if key == "" {
		key = r.URL.Query().Get("run_key")
	}
	credential := s.extractToken(r, true)
	if credential == "" || requestctx.KeyID(r.Context()) == "" {
		s.writeResumeError(w, 403, "resume_requires_authentication")
		return
	}
	if !validRunKey(key) {
		s.writeResumeError(w, 400, "invalid_run_key")
		return
	}
	if r.Method != http.MethodDelete && r.Method != http.MethodGet {
		s.writeResumeError(w, 405, "method_not_allowed")
		return
	}
	owner := s.resumes.ownerMAC(credential)
	runKey := s.resumes.runMAC(key)
	run, found, tombstoned := s.resumes.lookup(owner, runKey)
	if r.Method == http.MethodDelete {
		if tombstoned {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		if run == nil || !found {
			s.writeResumeError(w, 404, "run_not_found")
			return
		}
	} else {
		if tombstoned {
			s.writeResumeError(w, 410, "run_expired")
			return
		}
		if run == nil || !found {
			s.writeResumeError(w, 404, "run_not_found")
			return
		}
	}
	query := r.URL.Query()
	after := 0
	var replacement []string
	if r.Method == http.MethodGet {
		if values := query["after"]; len(values) > 0 {
			if len(values) != 1 || !resumeCursorRe.MatchString(values[0]) {
				s.writeResumeError(w, 400, "invalid_cursor")
				return
			}
			after, _ = strconv.Atoi(values[0])
		}
		replacement = query["replace"]
		if len(replacement) > 1 || (len(replacement) == 1 && replacement[0] != "1") {
			s.writeResumeError(w, 400, "invalid_replace")
			return
		}
	}
	if r.ContentLength > 0 || len(r.TransferEncoding) > 0 {
		s.writeResumeError(w, 400, "attach_has_body")
		return
	}
	if !s.resumes.beginAttachCheck(owner) {
		s.writeResumeError(w, 429, "attach_limit")
		return
	}
	var buf [1]byte
	var bodyErr error
	var bodyBytes int
	if r.Body != nil && r.Body != http.NoBody {
		bodyBytes, bodyErr = io.ReadFull(io.LimitReader(r.Body, 1), buf[:])
	}
	s.resumes.endAttachCheck(owner)
	if bodyBytes > 0 {
		s.writeResumeError(w, 400, "attach_has_body")
		return
	}
	if bodyErr != nil && !errors.Is(bodyErr, io.EOF) && !errors.Is(bodyErr, io.ErrUnexpectedEOF) {
		s.writeResumeError(w, 408, "attach_timed_out")
		return
	}
	run, found, tombstoned = s.resumes.lookup(owner, runKey)
	if r.Method == http.MethodDelete {
		if tombstoned {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		if run == nil || !found {
			s.writeResumeError(w, 404, "run_not_found")
			return
		}
		s.resumes.mu.Lock()
		s.resumes.retireLocked(run, "client_cancelled")
		s.resumes.mu.Unlock()
		w.WriteHeader(http.StatusNoContent)
		return
	}
	if tombstoned {
		s.writeResumeError(w, 410, "run_expired")
		return
	}
	if run == nil || !found {
		s.writeResumeError(w, 404, "run_not_found")
		return
	}
	s.serveResume(w, r, run, after, len(replacement) == 1)
}

func waitRunCond(ctx context.Context, run *resumeRun, shouldWait func() bool) bool {
	stop := context.AfterFunc(ctx, func() {
		run.mu.Lock()
		run.cond.Broadcast()
		run.mu.Unlock()
	})
	defer stop()
	run.mu.Lock()
	defer run.mu.Unlock()
	for ctx.Err() == nil && shouldWait() {
		run.cond.Wait()
	}
	return ctx.Err() == nil
}

// serveResume writes the requested record suffix then follows the live run.
func (s *Server) serveResume(w http.ResponseWriter, r *http.Request, run *resumeRun, after int, replace bool) {
	ctx, cancel := context.WithCancel(r.Context())
	attachment := &resumeAttachment{
		Context: ctx, cancel: cancel, clientDone: r.Context().Done(), controller: http.NewResponseController(w),
	}
	defer cancel()

	run.mu.Lock()
	switch {
	case run.broken || run.retired || run.expiredLocked(time.Now()):
		run.mu.Unlock()
		s.writeResumeError(w, 410, "replay_unavailable")
		return
	case !run.activated && !run.headersSet && !run.finished:
		run.mu.Unlock()
		s.writeResumeError(w, 409, "run_pending")
		return
	case !run.activated:
		run.mu.Unlock()
		s.writeResumeError(w, 404, "run_not_found")
		return
	case after > len(run.records):
		run.mu.Unlock()
		s.writeResumeError(w, 400, "invalid_cursor")
		return
	case run.attachment != nil && run.attachment.Err() == nil && !replace:
		run.mu.Unlock()
		s.writeResumeError(w, 409, "still_attached")
		return
	}
	previous := run.attachment
	if previous != nil {
		previous.cancel()
	}
	if !run.finished {
		run.stopTimerLocked()
		run.expiresAt = time.Time{}
	}
	run.attachment = attachment
	run.cond.Broadcast()
	run.mu.Unlock()
	if previous != nil {
		// The new connection has an independent response writer and can replay
		// the journal while an in-progress write on the old socket unwinds.
		go previous.interruptWrite()
	}
	stopDetach := context.AfterFunc(ctx, func() { run.detach(s.resumes, attachment) })
	defer stopDetach()
	defer run.syncReceipt(s.History)
	defer run.detach(s.resumes, attachment)

	sw := &sseWriter{w: w}
	writeDeadline := func() time.Time {
		if timeout := s.streamSendTimeout(); timeout > 0 {
			return time.Now().Add(timeout)
		}
		return time.Time{}
	}
	write := func(data []byte, terminal bool) error {
		return attachment.flush(writeDeadline(), func() error {
			err := sw.writeBytes(data)
			if err == nil && len(data) > 0 {
				run.recordAcceptedData(attachment, terminal)
			}
			return err
		})
	}
	start := func(status int, data []byte) error {
		return attachment.flush(writeDeadline(), func() error {
			w.WriteHeader(status)
			err := sw.writeBytes(data)
			if err == nil {
				run.recordPhysicalStatus(attachment, status)
				if len(data) > 0 {
					run.recordAcceptedData(attachment, isResumeTerminal("", false, data))
				}
			}
			return err
		})
	}
	writePreHeaderAbort := func() {
		if r.Context().Err() != nil {
			return
		}
		run.mu.Lock()
		gone := run.broken || run.retired
		run.mu.Unlock()
		if gone {
			s.writeResumeError(w, 410, "replay_unavailable")
			return
		}
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			s.writeResumeError(w, 504, "resume_wait_timed_out")
			return
		}
		s.writeResumeError(w, 409, "attachment_replaced")
	}

	// Wait for response headers if producer has not written headers yet.
	if !waitRunCond(ctx, run, func() bool {
		return !run.headersSet && !run.finished && !run.broken && !run.retired
	}) {
		writePreHeaderAbort()
		return
	}

	run.mu.Lock()
	if run.broken || run.retired || !run.headersSet {
		run.mu.Unlock()
		s.writeResumeError(w, 410, "replay_unavailable")
		return
	}
	isSSE := run.isSSE
	protocol := run.protocol
	if after > len(run.records) {
		run.mu.Unlock()
		s.writeResumeError(w, 400, "invalid_cursor")
		return
	}
	status := run.status
	headers := append([][2]string{}, run.headers...)
	run.mu.Unlock()

	header := w.Header()
	for _, h := range headers {
		if !strings.EqualFold(h[0], "cache-control") {
			header.Set(h[0], h[1])
		}
	}
	header.Set("Cache-Control", "no-store, no-transform")

	if !isSSE {
		waiting := func() bool {
			return !run.finished && !run.broken && !run.retired
		}
		committed := false
		for {
			waitCtx := ctx
			var stop context.CancelFunc
			if s.Settings != nil && s.Settings.NonstreamKeepalive {
				waitCtx, stop = context.WithTimeout(ctx, s.heartbeatInterval())
			}
			ready := waitRunCond(waitCtx, run, waiting)
			if stop != nil {
				stop()
			}
			if ready {
				break
			}
			if ctx.Err() != nil {
				if !committed {
					writePreHeaderAbort()
				}
				return
			}
			if committed {
				if write([]byte("\n"), false) != nil {
					return
				}
			} else {
				if start(status, []byte("\n")) != nil {
					return
				}
				committed = true
			}
		}
		run.mu.Lock()
		if run.broken || run.retired {
			retired := run.retired
			run.mu.Unlock()
			if !committed {
				s.writeResumeError(w, 410, "replay_unavailable")
			} else if !retired {
				// A keepalive committed the status. As for SSE, signal lost
				// replay data instead of completing a whitespace-only response.
				panic(http.ErrAbortHandler)
			}
			return
		}
		body := run.unary
		run.mu.Unlock()
		if committed {
			_ = write(body, isResumeTerminal(protocol, false, body))
		} else {
			_ = start(status, body)
		}
		return
	}

	if header.Get("Content-Type") == "" {
		header.Set("Content-Type", "text/event-stream")
	}
	header.Set("X-Accel-Buffering", "no")
	if err := start(status, nil); err != nil {
		return
	}

	cursor := after
	heartbeatFrame := sseCommentHeartbeat
	if protocol == "gemini" {
		heartbeatFrame = modelHeartbeat(protocol)
	}
	for {
		// Emit all records past the cursor.
		run.mu.Lock()
		for cursor < len(run.records) {
			record := run.records[cursor]
			run.mu.Unlock()
			terminal := record.kind == terminalSSEFrame || record.kind == unknownSSEFrame && isResumeTerminal(protocol, true, record.data)
			if err := write(record.data, terminal); err != nil {
				return
			}
			cursor++
			run.mu.Lock()
		}
		invalidJournal, retired, finished := run.broken, run.retired, run.finished
		run.mu.Unlock()
		if invalidJournal && !retired {
			// A 200 stream is already committed. Closing it cleanly would turn
			// missing frames into a successful replay; abort it as net/http intends.
			panic(http.ErrAbortHandler)
		}
		if retired || finished {
			return
		}

		heartbeat, stopHeartbeat := context.WithTimeout(ctx, s.heartbeatInterval())
		ready := waitRunCond(heartbeat, run, func() bool {
			return !run.finished && !run.broken && !run.retired && cursor >= len(run.records)
		})
		stopHeartbeat()
		if !ready {
			if ctx.Err() != nil || write([]byte(heartbeatFrame), false) != nil {
				return
			}
		}
	}
}

func (s *Server) resumeGrace() time.Duration {
	seconds, _ := config.DisconnectGrace(config.NetworkSettings())
	return time.Duration(seconds) * time.Second
}

// checkResumePost rejects duplicates before they consume an upload or compete
// with their own producer for a generation slot.
func (s *Server) checkResumePost(w http.ResponseWriter, r *http.Request, verifiedKeyID string) bool {
	key := strings.TrimSpace(r.Header.Get("x-aistudio-run-key"))
	if key == "" {
		return true
	}
	grace := s.resumeGrace()
	credential := s.extractToken(r, true)
	if credential == "" || verifiedKeyID == "" {
		if grace == 0 {
			return true
		}
		s.writeResumeError(w, 403, "resume_requires_authentication")
		return false
	}
	if !validRunKey(key) {
		if grace == 0 {
			return true
		}
		s.writeResumeError(w, 400, "invalid_run_key")
		return false
	}
	_, found, expired := s.resumes.lookup(s.resumes.ownerMAC(credential), s.resumes.runMAC(key))
	if expired {
		s.writeResumeError(w, 410, "run_expired")
		return false
	}
	if found {
		s.writeResumeError(w, 409, "use_attach")
		return false
	}
	return true
}

// beginResumeRun admits resumable generation after model authentication.
func (s *Server) beginResumeRun(w http.ResponseWriter, r *http.Request, clientCtx context.Context, requestID string, startedAt time.Time) (*resumeWriter, context.Context, int) {
	key := strings.TrimSpace(r.Header.Get("x-aistudio-run-key"))
	if key == "" {
		return nil, nil, 0
	}
	grace := s.resumeGrace()
	if !validRunKey(key) {
		if grace == 0 {
			return nil, nil, 0
		}
		return nil, nil, http.StatusBadRequest
	}
	credential := s.extractToken(r, true)
	if credential == "" {
		if grace == 0 {
			return nil, nil, 0
		}
		return nil, nil, http.StatusForbidden
	}
	baseCtx := context.WithoutCancel(r.Context())
	var prodCtx context.Context
	var prodCancel context.CancelFunc
	if dl, ok := r.Context().Deadline(); ok {
		prodCtx, prodCancel = context.WithDeadline(baseCtx, dl)
	} else {
		prodCtx, prodCancel = context.WithCancel(baseCtx)
	}
	attachedCtx, detach := context.WithCancel(clientCtx)
	attachment := &resumeAttachment{
		Context: attachedCtx, cancel: detach, clientDone: clientCtx.Done(), controller: http.NewResponseController(w),
	}
	reg := s.resumes
	owner := reg.ownerMAC(credential)
	runKey := reg.runMAC(key)
	run, duplicate := reg.createRun(owner, runKey, requestID, prodCancel, grace, attachment, false)
	if run == nil {
		detach()
		prodCancel()
		if duplicate {
			if _, _, expired := reg.lookup(owner, runKey); expired {
				return nil, nil, http.StatusGone
			}
			return nil, nil, http.StatusConflict
		}
		select {
		case <-s.lifetime.Done():
			return nil, nil, http.StatusServiceUnavailable
		default:
		}
		return nil, nil, http.StatusTooManyRequests
	}
	run.mu.Lock()
	run.protocol = protocolFromPath(r.URL.Path)
	run.startedAt = startedAt
	run.mu.Unlock()
	prodCtx = context.WithValue(prodCtx, resumeCtxKey{}, run)
	stop := context.AfterFunc(attachedCtx, func() { run.detach(reg, attachment) })
	return &resumeWriter{
		ResponseWriter: w, run: run, reg: reg, attachment: attachment, stop: stop, cancel: prodCancel,
	}, prodCtx, 0
}

// endResumeRun seals the journal after the producer response completes.
func (s *Server) endResumeRun(rw *resumeWriter) {
	rw.stop()
	rw.cancel()
	rw.run.finish(rw.reg, rw.run.grace)
	rw.run.detach(rw.reg, rw.attachment)
	rw.run.syncReceipt(s.History)
}
