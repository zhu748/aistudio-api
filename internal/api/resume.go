package api

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"errors"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"aistudioapi/internal/config"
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

func validRunKey(key string) bool { return runKeyRe.MatchString(key) }

type resumeIdentity [32]byte

type resumeRecord struct {
	data []byte // one complete SSE data record (with its terminator)
}

type resumeRun struct {
	mu         sync.Mutex
	cond       *sync.Cond
	owner      resumeIdentity
	key        resumeIdentity
	records    []resumeRecord
	partial    []byte
	scanOffset int
	bytes      int
	unary      []byte
	isSSE      bool
	headersSet bool
	finished   bool
	broken     bool
	retired    bool
	status     int
	headers    [][2]string
	expiresAt  time.Time
	grace      time.Duration
	attachment *resumeAttachment
	epoch      uint64
	timer      *time.Timer
	writeGate  chan struct{}
	cancel     context.CancelFunc
	requestID  string
}

type resumeAttachment struct {
	context.Context
	cancel context.CancelFunc
}

// resumeRegistry keeps bounded journals of streamed responses for reconnects.
type resumeRegistry struct {
	mu         sync.Mutex
	closed     bool
	secret     []byte
	runs       map[resumeIdentity]*resumeRun
	tombstones map[resumeIdentity]time.Time
	tombOrder  []resumeIdentity
	ownerRuns  map[resumeIdentity]int
	ownerBytes map[resumeIdentity]int
	bytes      int
}

func (reg *resumeRegistry) close() {
	reg.mu.Lock()
	defer reg.mu.Unlock()
	reg.closed = true
	for _, run := range reg.runs {
		reg.retireLocked(run, "cancelled")
	}
}

func newResumeRegistry() *resumeRegistry {
	secret := make([]byte, 32)
	_, _ = rand.Read(secret)
	r := &resumeRegistry{
		secret:     secret,
		runs:       map[resumeIdentity]*resumeRun{},
		tombstones: map[resumeIdentity]time.Time{},
		ownerRuns:  map[resumeIdentity]int{},
		ownerBytes: map[resumeIdentity]int{},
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
	if ok {
		run.mu.Lock()
		expired := run.attachment == nil && !run.expiresAt.IsZero() && now.After(run.expiresAt)
		run.mu.Unlock()
		if expired {
			reg.retireLocked(run, "expired")
			return nil, false, true
		}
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
	run.mu.Lock()
	run.retired = true
	run.stopTimerLocked()
	if run.attachment != nil {
		run.attachment.cancel()
		run.attachment = nil
	}
	run.epoch++
	run.cond.Broadcast()
	run.mu.Unlock()
	if reason == "cancelled" && run.cancel != nil {
		run.cancel()
	}
	reg.tombstones[id] = time.Now().Add(resumeTombstoneTTL)
	reg.tombOrder = append(reg.tombOrder, id)
	for len(reg.tombOrder) > resumeTombstoneMax {
		delete(reg.tombstones, reg.tombOrder[0])
		reg.tombOrder = reg.tombOrder[1:]
	}
}

// discardJournalLocked releases replay storage while leaving the producer
// and its run key available for explicit cancellation.
func (reg *resumeRegistry) discardJournalLocked(run *resumeRun) {
	run.mu.Lock()
	size := run.bytes
	run.bytes = 0
	run.partial = nil
	run.scanOffset = 0
	run.records = nil
	run.unary = nil
	run.broken = true
	run.cond.Broadcast()
	run.mu.Unlock()
	reg.reserve(run.owner, -size)
}

func (r *resumeRun) stopTimerLocked() {
	if r.timer != nil {
		r.timer.Stop()
		r.timer = nil
	}
}

// whenIdle schedules retirement for the current attachment generation. An
// older timer cannot cancel the producer after a new attachment has taken over.
func (r *resumeRun) whenIdleLocked(reg *resumeRegistry, delay time.Duration, reason string) {
	r.stopTimerLocked()
	if r.retired {
		return
	}
	r.epoch++
	epoch := r.epoch
	r.timer = time.AfterFunc(max(0, delay), func() {
		reg.mu.Lock()
		defer reg.mu.Unlock()
		r.mu.Lock()
		idle := !r.retired && r.epoch == epoch && r.attachment == nil
		r.mu.Unlock()
		if idle {
			reg.retireLocked(r, reason)
		}
	})
}

func (r *resumeRun) detach(reg *resumeRegistry, attachment *resumeAttachment) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.attachment != attachment {
		return
	}
	r.attachment = nil
	r.epoch++
	attachment.cancel()
	if !r.retired {
		if r.finished {
			r.whenIdleLocked(reg, time.Until(r.expiresAt), "expired")
		} else {
			grace := r.grace
			if r.broken {
				grace = 0
			}
			r.whenIdleLocked(reg, grace, "cancelled")
		}
	}
	r.cond.Broadcast()
}

// create registers a live run; returns (nil, true) when an active run with the
// same (owner, key) already exists, or (nil, false) when budgets are exhausted.
func (reg *resumeRegistry) create(owner, key resumeIdentity, requestID string, cancel context.CancelFunc, grace time.Duration, original *resumeAttachment) (*resumeRun, bool) {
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
		existing.mu.Lock()
		expired := existing.attachment == nil && !existing.expiresAt.IsZero() && time.Now().After(existing.expiresAt)
		existing.mu.Unlock()
		if expired {
			reg.retireLocked(existing, "expired")
			return nil, true
		} else {
			return nil, true
		}
	}
	if len(reg.runs) >= resumeMaxRuns || reg.ownerRuns[owner] >= resumeOwnerRuns {
		// Sweep any expired runs before rejecting.
		now := time.Now()
		for _, r := range reg.runs {
			r.mu.Lock()
			expired := r.attachment == nil && !r.expiresAt.IsZero() && now.After(r.expiresAt)
			r.mu.Unlock()
			if expired {
				reg.retireLocked(r, "expired")
			}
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
		grace: grace, attachment: original, writeGate: make(chan struct{}, 1),
	}
	run.cond = sync.NewCond(&run.mu)
	reg.runs[id] = run
	reg.ownerRuns[owner]++
	return run, false
}

// recordWrite feeds response bytes into the run's journal (SSE record split).
// Lock ordering is always reg.mu -> r.mu.
func (r *resumeRun) recordWrite(reg *resumeRegistry, data []byte) bool {
	if len(data) == 0 {
		return true
	}
	reg.mu.Lock()
	defer reg.mu.Unlock()
	r.mu.Lock()
	if r.broken || r.retired {
		r.mu.Unlock()
		return false
	}
	stored := false
	if r.isSSE {
		stored = r.recordSSELocked(reg, data)
	} else if reg.reserve(r.owner, len(data)) {
		r.unary = append(r.unary, data...)
		r.bytes += len(data)
		stored = true
	}
	if stored {
		r.cond.Broadcast()
	}
	r.mu.Unlock()
	if !stored {
		reg.discardJournalLocked(r)
	}
	return stored
}

// recordSSELocked charges only complete data records and the unfinished suffix.
func (r *resumeRun) recordSSELocked(reg *resumeRegistry, data []byte) bool {
	searchStart := r.scanOffset
	if searchStart >= 3 {
		searchStart -= 3
	} else {
		searchStart = 0
	}
	hadPartial := len(r.partial) > 0
	consumed := false
	pending := data
	if hadPartial {
		reg.reserve(r.owner, -len(r.partial))
		r.bytes -= len(r.partial)
		pending = append(r.partial, data...)
	}
	r.partial = nil
	for {
		sub := pending[searchStart:]
		lfIdx := bytes.Index(sub, []byte("\n\n"))
		crlfIdx := bytes.Index(sub, []byte("\r\n\r\n"))
		relEnd := -1
		switch {
		case lfIdx >= 0 && crlfIdx >= 0:
			if lfIdx < crlfIdx {
				relEnd = lfIdx + 2
			} else {
				relEnd = crlfIdx + 4
			}
		case lfIdx >= 0:
			relEnd = lfIdx + 2
		case crlfIdx >= 0:
			relEnd = crlfIdx + 4
		}
		if relEnd < 0 {
			break
		}
		end := searchStart + relEnd
		record := pending[:end]
		if isDataRecord(record) {
			if len(r.records) >= maxResumeRecords || !reg.reserve(r.owner, len(record)) {
				return false
			}
			r.records = append(r.records, resumeRecord{data: bytes.Clone(record)})
			r.bytes += len(record)
		}
		pending = pending[end:]
		consumed = true
		searchStart = 0
	}
	// Retain only the unfinished suffix, never the caller's write buffer or
	// an allocation that also held already counted or discarded records.
	if len(pending) > 0 {
		if !reg.reserve(r.owner, len(pending)) {
			return false
		}
		r.bytes += len(pending)
		if hadPartial && !consumed {
			r.partial = pending
		} else {
			r.partial = bytes.Clone(pending)
		}
	}
	r.scanOffset = len(r.partial)
	return true
}

func isDataRecord(record []byte) bool {
	for line := range bytes.SplitSeq(record, []byte("\n")) {
		if bytes.HasPrefix(line, []byte("data:")) || bytes.Equal(bytes.TrimSuffix(line, []byte("\r")), []byte("data")) {
			return true
		}
	}
	return false
}

// finish seals the journal after the producer exits.
func (r *resumeRun) finish(reg *resumeRegistry, grace time.Duration) {
	reg.mu.Lock()
	defer reg.mu.Unlock()
	r.mu.Lock()
	defer r.mu.Unlock()
	reg.reserve(r.owner, -len(r.partial))
	r.bytes -= len(r.partial)
	r.partial = nil
	r.scanOffset = 0
	if !r.headersSet {
		r.broken = true
		if r.status == 0 || r.status == http.StatusOK {
			r.status = http.StatusInternalServerError
		}
	}
	r.finished = true
	if grace < 0 {
		grace = defaultGrace
	}
	r.expiresAt = time.Now().Add(grace)
	r.stopTimerLocked()
	if !r.retired && r.attachment == nil && reg.runs[combinedID(r.owner, r.key)] == r {
		r.whenIdleLocked(reg, grace, "expired")
	}
	r.cond.Broadcast()
}

// write allows the new subscriber to wait for an in-flight write without
// holding the journal lock. The old attachment cannot start another write.
func (r *resumeRun) write(attachment *resumeAttachment, send func() error) error {
	select {
	case r.writeGate <- struct{}{}:
		defer func() { <-r.writeGate }()
		if err := attachment.Err(); err != nil {
			return err
		}
		return send()
	case <-attachment.Done():
		return attachment.Err()
	}
}

// resumeWriter journals the producer's response and sends it to the original
// connection while it owns the attachment.
type resumeWriter struct {
	http.ResponseWriter
	run        *resumeRun
	reg        *resumeRegistry
	attachment *resumeAttachment
	stop       func() bool
	cancel     context.CancelFunc
	headersSet bool
}

func (w *resumeWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

func (w *resumeWriter) WriteHeader(status int) {
	if w.headersSet {
		return
	}
	w.headersSet = true
	run := w.run
	run.mu.Lock()
	run.status = status
	run.headersSet = true
	for name, values := range w.Header() {
		switch strings.ToLower(name) {
		case "content-type", "x-request-id", "retry-after", "cache-control":
			for _, value := range values {
				run.headers = append(run.headers, [2]string{name, value})
			}
		}
	}
	run.isSSE = strings.Contains(strings.ToLower(w.Header().Get("Content-Type")), "text/event-stream")
	run.cond.Broadcast()
	run.mu.Unlock()
	_ = run.write(w.attachment, func() error {
		w.ResponseWriter.WriteHeader(status)
		return nil
	})
}

func (w *resumeWriter) Write(b []byte) (int, error) {
	if !w.headersSet {
		w.WriteHeader(http.StatusOK)
	}
	w.run.recordWrite(w.reg, b)
	var n int
	err := w.run.write(w.attachment, func() error {
		var err error
		n, err = w.ResponseWriter.Write(b)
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
	err := w.run.write(w.attachment, func() error {
		return http.NewResponseController(w.ResponseWriter).Flush()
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

func (w *resumeWriter) deliveryState() string {
	if w.headersSet && w.attachment.Err() == nil {
		return "delivered"
	}
	w.run.mu.Lock()
	defer w.run.mu.Unlock()
	if w.run.broken || !w.headersSet {
		return "broken"
	}
	return "awaiting_delivery"
}

// handleResume serves reattachment requests: GET (follow live), DELETE
// (cancel), POST is handled by the generation routes through the run header.
func (s *Server) handleResume(w http.ResponseWriter, r *http.Request) {
	key := r.Header.Get("x-aistudio-run-key")
	if key == "" {
		key = r.URL.Query().Get("run_key")
	}
	credential := s.extractToken(r, true)
	if credential == "" {
		s.writeCompatError(w, r, 403, "resume requires authentication", "")
		return
	}
	if !validRunKey(key) {
		s.writeCompatError(w, r, 400, "invalid run key", "")
		return
	}
	owner := s.resumes.ownerMAC(credential)
	runKey := s.resumes.runMAC(key)
	run, found, tombstoned := s.resumes.lookup(owner, runKey)
	switch r.Method {
	case http.MethodDelete:
		if tombstoned || (!found && run == nil) {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		if run == nil {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		s.resumes.mu.Lock()
		s.resumes.retireLocked(run, "cancelled")
		s.resumes.mu.Unlock()
		w.WriteHeader(http.StatusNoContent)
		return
	case http.MethodGet:
	default:
		s.writeCompatError(w, r, 405, "method not allowed", "")
		return
	}
	if tombstoned {
		s.writeCompatError(w, r, 410, "run expired", "")
		return
	}
	if run == nil || !found {
		s.writeCompatError(w, r, 404, "run not found", "")
		return
	}
	query := r.URL.Query()
	after := 0
	if values := query["after"]; len(values) > 0 {
		n, err := strconv.Atoi(values[0])
		if len(values) != 1 || err != nil || n < 0 {
			s.writeCompatError(w, r, 400, "invalid cursor", "")
			return
		}
		after = n
	}
	replacement := query["replace"]
	if len(replacement) > 1 || (len(replacement) == 1 && replacement[0] != "1") {
		s.writeCompatError(w, r, 400, "invalid_replace", "")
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
	attachment := &resumeAttachment{Context: ctx, cancel: cancel}
	defer cancel()

	run.mu.Lock()
	switch {
	case run.broken || run.retired:
		run.mu.Unlock()
		s.writeCompatError(w, r, 410, "run cancelled or expired", "")
		return
	case after > len(run.records):
		run.mu.Unlock()
		s.writeCompatError(w, r, 400, "cursor is beyond the recorded response", "")
		return
	case run.attachment != nil && run.attachment.Err() == nil && !replace:
		run.mu.Unlock()
		s.writeCompatError(w, r, 409, "still_attached", "")
		return
	}
	if run.attachment != nil {
		run.attachment.cancel()
	}
	run.epoch++
	run.stopTimerLocked()
	run.attachment = attachment
	run.cond.Broadcast()
	run.mu.Unlock()
	defer run.detach(s.resumes, attachment)

	sw := &sseWriter{w: w, sendTimeout: s.streamSendTimeout()}
	write := func(data []byte) error {
		return run.write(attachment, func() error { return sw.writeBytes(data) })
	}
	start := func(status int, data []byte) error {
		return run.write(attachment, func() error {
			sw.applyDeadlineLocked()
			w.WriteHeader(status)
			return sw.writeBytes(data)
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
			s.writeCompatError(w, r, 410, "run cancelled or expired", "")
			return
		}
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			s.writeCompatError(w, r, 504, "resume wait timed out", "")
			return
		}
		s.writeCompatError(w, r, 409, "attachment replaced", "")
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
		s.writeCompatError(w, r, 410, "run cancelled or expired", "")
		return
	}
	isSSE := run.isSSE
	if after > len(run.records) {
		run.mu.Unlock()
		s.writeCompatError(w, r, 400, "cursor is beyond the recorded response", "")
		return
	}
	status := run.status
	headers := append([][2]string{}, run.headers...)
	run.mu.Unlock()

	if !isSSE {
		// Wait for unary producer completion before emitting body.
		if !waitRunCond(ctx, run, func() bool {
			return !run.finished && !run.broken && !run.retired
		}) {
			writePreHeaderAbort()
			return
		}
		run.mu.Lock()
		if run.broken || run.retired {
			run.mu.Unlock()
			s.writeCompatError(w, r, 410, "run cancelled or expired", "")
			return
		}
		status = run.status
		headers = append([][2]string{}, run.headers...)
		body := run.unary
		run.mu.Unlock()
		header := w.Header()
		for _, h := range headers {
			if strings.EqualFold(h[0], "cache-control") {
				continue
			}
			header.Add(h[0], h[1])
		}
		header.Set("Cache-Control", "no-store, no-transform")
		if err := start(status, body); err == nil {
			s.recordDeliveryReceipt(run)
		}
		return
	}

	header := w.Header()
	for _, h := range headers {
		if strings.EqualFold(h[0], "cache-control") {
			continue
		}
		header.Add(h[0], h[1])
	}
	if header.Get("Content-Type") == "" {
		header.Set("Content-Type", "text/event-stream")
	}
	header.Set("Cache-Control", "no-store, no-transform")
	header.Set("X-Accel-Buffering", "no")
	if err := start(status, nil); err != nil {
		return
	}

	cursor := after
	for {
		// Emit all records past the cursor.
		run.mu.Lock()
		for cursor < len(run.records) {
			record := run.records[cursor].data
			run.mu.Unlock()
			if err := write(record); err != nil {
				return
			}
			cursor++
			run.mu.Lock()
		}
		broken, finished := run.broken || run.retired, run.finished
		run.mu.Unlock()
		if broken {
			return
		}
		if finished {
			if ctx.Err() == nil {
				s.recordDeliveryReceipt(run)
			}
			return
		}

		heartbeat, stopHeartbeat := context.WithTimeout(ctx, s.heartbeatInterval())
		ready := waitRunCond(heartbeat, run, func() bool {
			return !run.finished && !run.broken && !run.retired && cursor >= len(run.records)
		})
		stopHeartbeat()
		if !ready {
			if ctx.Err() != nil || write([]byte(": keepalive\n\n")) != nil {
				return
			}
		}
	}
}

// recordDeliveryReceipt updates delivery independently of generation outcome.
func (s *Server) recordDeliveryReceipt(run *resumeRun) {
	if s.History != nil && run.requestID != "" {
		s.History.MarkDelivered(run.requestID)
	}
}

func (s *Server) resumeGrace() time.Duration {
	seconds, _ := config.DisconnectGrace(config.NetworkSettings())
	return time.Duration(seconds) * time.Second
}

// beginResumeRun admits resumable generation after model authentication.
func (s *Server) beginResumeRun(w http.ResponseWriter, r *http.Request, clientCtx context.Context, requestID string) (*resumeWriter, context.Context, int) {
	key := strings.TrimSpace(r.Header.Get("x-aistudio-run-key"))
	if key == "" {
		return nil, nil, 0
	}
	if !validRunKey(key) {
		return nil, nil, http.StatusBadRequest
	}
	credential := s.extractToken(r, true)
	if credential == "" {
		return nil, nil, http.StatusForbidden
	}
	grace := s.resumeGrace()
	baseCtx := context.WithoutCancel(r.Context())
	var prodCtx context.Context
	var prodCancel context.CancelFunc
	if dl, ok := r.Context().Deadline(); ok {
		prodCtx, prodCancel = context.WithDeadline(baseCtx, dl)
	} else {
		prodCtx, prodCancel = context.WithCancel(baseCtx)
	}
	attachedCtx, detach := context.WithCancel(clientCtx)
	attachment := &resumeAttachment{Context: attachedCtx, cancel: detach}
	reg := s.resumes
	owner := reg.ownerMAC(credential)
	runKey := reg.runMAC(key)
	run, duplicate := reg.create(owner, runKey, requestID, prodCancel, grace, attachment)
	if run == nil {
		detach()
		prodCancel()
		if duplicate {
			return nil, nil, http.StatusConflict
		}
		select {
		case <-s.closing:
			return nil, nil, http.StatusServiceUnavailable
		default:
		}
		return nil, nil, http.StatusTooManyRequests
	}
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
}
