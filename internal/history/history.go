// Package history implements the SQLite request metadata journal with bounded
// retention and parameterized queries (a port of the Python
// infrastructure/request_history module).
package history

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	// Pure-Go SQLite driver (no cgo).
	_ "modernc.org/sqlite"

	"aistudioapi/internal/jsonfields"
	"aistudioapi/internal/logging"
	"aistudioapi/internal/requestctx"
)

// Attempt records one upstream delivery attempt.
type Attempt struct {
	ErrorCode  int     `json:"error_code,omitempty"`
	AccountID  string  `json:"account_id,omitempty"`
	Proxy      string  `json:"proxy,omitempty"`
	StatusCode int     `json:"status_code"`
	ElapsedMs  float64 `json:"elapsed_ms"`
	Error      string  `json:"error,omitempty"`
}

// Event records one stage transition during a request lifecycle.
type Event = requestctx.Event

// Record is one request history entry matching the frontend RequestRecord schema.
type Record struct {
	RequestID           string          `json:"request_id"`
	StartedAt           float64         `json:"started_at"`
	FinishedAt          *float64        `json:"finished_at,omitempty"`
	Method              string          `json:"method"`
	Path                string          `json:"path"`
	Model               string          `json:"model"`
	RequestedModel      string          `json:"requested_model,omitempty"`
	AccountID           string          `json:"account_id"`
	AccountName         string          `json:"account_name,omitempty"`
	KeyID               string          `json:"key_id"`
	Proxy               string          `json:"proxy"`
	Signer              string          `json:"signer"`
	Result              string          `json:"result"`
	Error               string          `json:"error"`
	Stage               string          `json:"stage,omitempty"`
	StatusCode          int             `json:"status_code"`
	Protocol            string          `json:"protocol"`
	ElapsedMs           *float64        `json:"elapsed_ms"`
	Payload             json.RawMessage `json:"payload,omitempty"`
	ClientBody          string          `json:"client_body,omitempty"`
	ClientHeaders       [][2]string     `json:"client_headers,omitempty"`
	ClientHTTPVersion   string          `json:"client_http_version,omitempty"`
	ClientBodyBytes     int             `json:"client_body_bytes,omitempty"`
	ClientBodyTruncated bool            `json:"client_body_truncated,omitempty"`
	IsStream            bool            `json:"is_stream"`
	// FirstByteMs is the time to the first delivered response byte.
	FirstByteMs    *float64 `json:"first_byte_ms,omitempty"`
	FirstThoughtMs *float64 `json:"first_thought_ms,omitempty"`
	FirstContentMs *float64 `json:"first_content_ms,omitempty"`
	GenerationMs   *float64 `json:"generation_ms,omitempty"`
	// DeliveryState tracks client delivery outcome (e.g., delivered, broken).
	DeliveryState  string `json:"delivery_state,omitempty"`
	ProducerResult string `json:"producer_result,omitempty"`
	// Usage carries the final token accounting (may be nil).
	Usage map[string]any `json:"usage,omitempty"`
	// FinishReason mirrors the upstream terminal reason.
	FinishReason string `json:"finish_reason"`
	// Attempts records each upstream attempt in chronological order.
	Attempts []Attempt `json:"attempts"`
	// Events records stage transitions for the request timeline.
	Events []Event `json:"events,omitempty"`
	// RequestParameters / EffectiveParameters record requested vs resolved settings.
	RequestParameters   map[string]any `json:"request_parameters,omitempty"`
	EffectiveParameters map[string]any `json:"effective_parameters,omitempty"`
	// ThoughtSignature carries the redaction-safe signature trace.
	ThoughtSignature map[string]any `json:"thought_signature,omitempty"`
}

// RequestSummary is the compact wire representation used by the live list.
// Keep optional fields present as null, including zero elapsed time while running.
type RequestSummary struct {
	AccountID      string   `json:"account_id"`
	AccountName    *string  `json:"account_name"`
	AttemptCount   int      `json:"attempt_count"`
	DeliveryState  *string  `json:"delivery_state"`
	ElapsedMs      *float64 `json:"elapsed_ms"`
	FirstByteMs    *float64 `json:"first_byte_ms"`
	IsStream       bool     `json:"is_stream"`
	KeyID          string   `json:"key_id"`
	Model          string   `json:"model"`
	Protocol       *string  `json:"protocol"`
	RequestID      string   `json:"request_id"`
	RequestedModel *string  `json:"requested_model"`
	Result         string   `json:"result"`
	Stage          *string  `json:"stage"`
	StartedAt      float64  `json:"started_at"`
	StatusCode     int      `json:"status_code"`
	TotalTokens    any      `json:"total_tokens"`
}

func summaryText(value string) *string {
	if value == "" {
		return nil
	}
	return &value
}

func (r Record) Summary() RequestSummary {
	total, _ := requestctx.UsageTotal(r.Usage)
	return r.SummaryWithUsage(len(r.Attempts), total)
}

// SummaryWithUsage uses the live counters as-is, including zero attempts
// or a yet unknown token count, instead of reading stale record counters.
func (r *Record) SummaryWithUsage(attempts int, total any) RequestSummary {
	elapsed := r.ElapsedMs
	if r.Result == "running" && elapsed != nil && *elapsed == 0 {
		elapsed = nil
	}
	return RequestSummary{
		RequestID: r.RequestID, StartedAt: r.StartedAt, Model: r.Model,
		RequestedModel: summaryText(r.RequestedModel), Protocol: summaryText(r.Protocol),
		AccountID: r.AccountID, AccountName: summaryText(r.AccountName), KeyID: r.KeyID,
		Result: r.Result, DeliveryState: summaryText(r.DeliveryState), Stage: summaryText(r.Stage),
		StatusCode: r.StatusCode, IsStream: r.IsStream, ElapsedMs: elapsed,
		FirstByteMs: r.FirstByteMs, AttemptCount: attempts, TotalTokens: total,
	}
}

// Reserve half the pool for history writes and short reads when different
// dashboard filters miss the cache at the same time.
const (
	historyOpenConns    = 4
	metricsWorkers      = 2
	historyBatchSize    = 200
	cleanupInterval     = time.Hour
	initialCleanupDelay = 20 * time.Second
	cleanupBatchPause   = 50 * time.Millisecond
)

const requestsSchema = `CREATE TABLE IF NOT EXISTS requests (request_id TEXT PRIMARY KEY, started_at REAL NOT NULL,
	model TEXT NOT NULL, account_id TEXT NOT NULL, key_id TEXT NOT NULL, result TEXT NOT NULL,
	status_code INTEGER NOT NULL, payload TEXT NOT NULL)`

// Store is the SQLite-backed request history.
type Store struct {
	// writeGate serializes database mutations, lastCleanup and Close.
	// mu protects the published active requests, database pointer and metrics cache; never
	// hold it while performing SQLite I/O or waiting to become a writer.
	writeGate chan struct{}
	closeOnce sync.Once
	closeCh   chan struct{}
	cleanupCh chan struct{}
	cleanupWG sync.WaitGroup

	mu      sync.RWMutex
	db      *sql.DB
	utf8    bool
	active  map[string]Record
	maxRows int
	days    int
	enabled bool // successful initialization, even after Close; db controls writes

	lastCleanup    time.Time
	metricsRev     int
	metricsCache   map[metricsCacheKey]metricsCacheEntry
	metricsPending map[metricsCacheKey]*metricsFlight
	metricsGate    chan struct{}
}

type metricsFlight struct {
	revision int
	done     chan struct{}
	result   *MetricsReport // immutable once done closes
}

type metricsCacheKey struct {
	since, until  float64
	lookbackHours int
	model         string
	accountID     string
}

type metricsCacheEntry struct {
	expires time.Time
	value   *MetricsReport
}

func sqliteDSN(path string) string {
	abs := path
	if resolved, err := filepath.Abs(path); err == nil {
		abs = resolved
	}
	slash := filepath.ToSlash(abs)
	if !strings.HasPrefix(slash, "/") {
		slash = "/" + slash
	}
	u := &url.URL{
		Scheme: "file",
		Path:   slash,
		// Disable secure_delete so clearing large captured payloads doesn't zero-fill
		// gigabytes of overflow pages on disk (which can hang pure-Go SQLite deletes).
		RawQuery: "_pragma=journal_mode(WAL)&_pragma=busy_timeout(10000)&_pragma=synchronous(NORMAL)&_pragma=secure_delete(OFF)",
	}
	return u.String()
}

// New opens (or creates) the history database and applies retention synchronously.
func New(path string, enabled bool, days, maxRows int) *Store {
	return openStore(path, enabled, days, maxRows, false)
}

// NewDeferred opens (or creates) the history database without running retention
// cleanup synchronously on startup so large legacy databases cannot block
// health checks or native launcher probation windows.
func NewDeferred(path string, enabled bool, days, maxRows int) *Store {
	return openStore(path, enabled, days, maxRows, true)
}

func openStore(path string, enabled bool, days, maxRows int, deferCleanup bool) *Store {
	s := &Store{
		active: map[string]Record{}, maxRows: maxRows, days: days,
		writeGate:      make(chan struct{}, 1),
		closeCh:        make(chan struct{}),
		cleanupCh:      make(chan struct{}, 1),
		metricsPending: make(map[metricsCacheKey]*metricsFlight),
		metricsCache:   map[metricsCacheKey]metricsCacheEntry{},
	}
	if !enabled {
		return s
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		logging.Warning("history", "创建历史记录目录失败，已降级禁用持久化: %v", err)
		return s
	}
	if err := prepareHistoryFile(path); err != nil {
		logging.Warning("history", "无法保护请求历史数据库，已禁用持久化: %v", err)
		return s
	}
	db, err := sql.Open("sqlite", sqliteDSN(path))
	if err != nil {
		logging.Warning("history", "打开历史记录数据库失败，已降级禁用持久化: %v", err)
		return s
	}
	db.SetMaxOpenConns(historyOpenConns)
	if err := initSchema(db); err != nil {
		logging.Warning("history", "初始化历史记录表结构失败，已降级禁用持久化: %v", err)
		_ = db.Close()
		return s
	}
	// A BLOB cast yields the database's own encoding. Use it only
	// for UTF-8 databases; let SQLite transcode older UTF-16 text.
	var encoding string
	s.utf8 = db.QueryRow("PRAGMA encoding").Scan(&encoding) == nil && encoding == "UTF-8"
	s.db = db
	s.enabled = true
	s.metricsGate = make(chan struct{}, metricsWorkers)
	if err := s.RecoverInterrupted(); err != nil {
		logging.Warning("history", "恢复上次未完成的请求记录失败: %v", err)
	}
	var initialDelay time.Duration
	if deferCleanup {
		initialDelay = initialCleanupDelay
	} else if err := s.cleanupNow(); err != nil {
		logging.Warning("history", "启动时清理请求历史失败: %v", err)
	}
	s.cleanupWG.Add(1)
	go s.runPeriodicCleanup(initialDelay)
	return s
}

func (s *Store) scheduleCleanup() {
	select {
	case s.cleanupCh <- struct{}{}:
	default:
	}
}

func (s *Store) runPeriodicCleanup(initialDelay time.Duration) {
	defer s.cleanupWG.Done()
	if initialDelay > 0 {
		initial := time.NewTimer(initialDelay)
		defer initial.Stop()
		select {
		case <-s.closeCh:
			return
		case <-initial.C:
		}
		s.drainCleanup()
	}
	ticker := time.NewTicker(cleanupInterval)
	defer ticker.Stop()
	for {
		select {
		case <-s.closeCh:
			return
		case <-ticker.C:
			s.drainCleanup()
		case <-s.cleanupCh:
			s.drainCleanup()
		}
	}
}

func prepareHistoryFile(path string) error {
	// Opening an existing FIFO for writing waits for a reader. Reject it
	// before opening; keep following normal database-file symlinks.
	if info, err := os.Stat(path); err == nil && !info.Mode().IsRegular() {
		return fmt.Errorf("history file is not a regular file: %s", path)
	}
	// Prepare the file before SQLite creates WAL and SHM companions using its mode.
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	return errors.Join(f.Chmod(0o600), f.Close())
}

func initSchema(db *sql.DB) error {
	if _, err := db.Exec(requestsSchema); err != nil {
		return err
	}
	for _, column := range []string{"started_at", "model", "account_id", "key_id", "result"} {
		if _, err := db.Exec("CREATE INDEX IF NOT EXISTS requests_" + column + " ON requests(" + column + ")"); err != nil {
			return err
		}
	}
	if _, err := db.Exec("CREATE INDEX IF NOT EXISTS requests_finished_order ON requests(started_at DESC, request_id DESC) WHERE result != 'running'"); err != nil {
		return err
	}
	return initFinishedIndex(db)
}

func (s *Store) lockWrite() { s.writeGate <- struct{}{} }

func (s *Store) unlockWrite() { <-s.writeGate }

func (s *Store) stopCleanup() {
	s.closeOnce.Do(func() { close(s.closeCh) })
	s.cleanupWG.Wait()
}

// Close releases the database handles.
func (s *Store) Close() {
	s.stopCleanup()
	s.lockWrite()
	defer s.unlockWrite()

	s.mu.Lock()
	db := s.db
	s.db = nil
	s.resetMetricsLocked()
	s.mu.Unlock()
	if db != nil {
		_ = db.Close()
	}
}

// safeHeaders uses copy-on-write so observers never mutate caller-owned data.
func safeHeaders(pairs [][2]string) [][2]string {
	out := pairs
	changed := false
	for i, header := range pairs {
		val := logging.DiagnosticHeaderValue(header[0], header[1])
		if val == header[1] {
			continue
		}
		if !changed {
			out = slices.Clone(pairs)
			changed = true
		}
		out[i][1] = val
	}
	return out
}

// Scan into reusable storage before the SQLite driver reclaims the row.
// SQL NULL stops the export. An empty document is not NULL: skip it and
// keep looking for valid records, including in legacy databases.
type exportRow struct {
	bytes.Buffer
	limit int
	stop  bool
}

func (row *exportRow) Scan(src any) error {
	row.Reset()
	row.stop = false
	switch v := src.(type) {
	case []byte:
		row.Write(v)
	case string:
		// SQLite text can grow on conversion to UTF-8. Check before
		// copying or redacting even if the protected row would be smaller.
		if len(v) > row.limit {
			row.stop = true
			break
		}
		row.WriteString(v)
	case nil:
		row.stop = true
	default:
		return fmt.Errorf("invalid request history document type %T", src)
	}
	return nil
}

// JSON null unmarshals into a struct without error. It is not a record,
// either in a detail response or in a download.
func decodeDocument(payload []byte, dst any) bool {
	return !bytes.Equal(bytes.TrimSpace(payload), []byte("null")) && json.Unmarshal(payload, dst) == nil
}

// Keep unknown legacy fields (including exact JSON numbers) while masking
// known diagnostic fields. Preserve unchanged rows verbatim, including their
// original byte count; re-encode when duplicate keys could conceal a secret.
func (row *exportRow) protect(buf *bytes.Buffer) []byte {
	raw := row.Bytes()
	fields, duplicate := jsonfields.ParseWithDuplicates(raw)
	if fields == nil {
		return nil
	}
	changed, present, ok := protectTextFields(fields, "proxy", "signer", "error")
	if !ok {
		return nil
	}
	for key, value := range fields {
		switch {
		case strings.EqualFold(key, "client_headers"):
			var headers [][2]string
			if err := json.Unmarshal(value, &headers); err != nil {
				return nil
			}
			present = true
			// Already protected canonical headers need no rewrite. Comparing
			// raw bytes also detects malformed tuples with ignored extra fields.
			encoded, _ := json.Marshal(safeHeaders(headers))
			if !bytes.Equal(encoded, value) {
				fields[key] = encoded
				changed = true
			}
		case strings.EqualFold(key, "attempts"), strings.EqualFold(key, "events"):
			present = true
			names := []string{"message"}
			if strings.EqualFold(key, "attempts") {
				names = []string{"proxy", "error"}
			}
			var rows []json.RawMessage
			if err := json.Unmarshal(value, &rows); err != nil {
				return nil
			}
			dirty := false
			for i, entry := range rows {
				if bytes.Equal(bytes.TrimSpace(entry), []byte("null")) {
					continue
				}
				diagnostics, dup := jsonfields.ParseWithDuplicates(entry)
				if diagnostics == nil {
					return nil
				}
				modified, hasText, valid := protectTextFields(diagnostics, names...)
				if !valid {
					return nil
				}
				if modified || hasText && dup {
					rows[i], _ = json.Marshal(diagnostics)
					dirty = true
				}
			}
			if dirty {
				fields[key], _ = json.Marshal(rows)
				changed = true
			}
		}
	}
	if !changed && !(present && duplicate) {
		return raw
	}
	buf.Reset()
	if err := json.NewEncoder(buf).Encode(fields); err != nil {
		return nil
	}
	return buf.Bytes()[:buf.Len()-1]
}

func protectTextFields(fields map[string]json.RawMessage, names ...string) (changed, present, ok bool) {
	for key, raw := range fields {
		if !slices.ContainsFunc(names, func(name string) bool { return strings.EqualFold(name, key) }) {
			continue
		}
		var value string
		if err := json.Unmarshal(raw, &value); err != nil {
			return false, false, false
		}
		present = true
		if masked := logging.RedactText(value); masked != value {
			fields[key], _ = json.Marshal(masked)
			changed = true
		}
	}
	return changed, present, true
}

// Input records borrow caller slices. Decoded records already own their
// diagnostic arrays, so they can be sanitized directly.
func (r *Record) prepareBorrowedRecord() {
	r.Attempts = slices.Clone(r.Attempts)
	r.Events = slices.Clone(r.Events)
	r.prepareRecord()
}

func (r *Record) prepareRecord() {
	r.ClientHeaders = safeHeaders(r.ClientHeaders)
	r.Proxy, r.Signer, r.Error = logging.RedactText(r.Proxy), logging.RedactText(r.Signer), logging.RedactText(r.Error)
	if r.Attempts == nil {
		r.Attempts = []Attempt{}
	} else {
		for i := range r.Attempts {
			a := &r.Attempts[i]
			a.Proxy, a.Error = logging.RedactText(a.Proxy), logging.RedactText(a.Error)
		}
	}
	for i := range r.Events {
		r.Events[i].Message = logging.RedactText(r.Events[i].Message)
	}
}

func (r *Record) ensureUsage() {
	// Callers expect a map, but empty usage is omitted on disk.
	if r.Usage == nil {
		r.Usage = map[string]any{}
	}
}

// encodePayload expects a record with its diagnostic fields already masked.
func (r Record) encodePayload() string {
	// Encode directly into the string passed to SQLite. Marshal followed
	// by a string conversion would copy the entire captured body again.
	var data strings.Builder
	err := json.NewEncoder(&data).Encode(r)
	if err != nil && len(r.Payload) > 0 && !json.Valid(r.Payload) {
		// Keep the metadata even if a captured RawMessage was incomplete.
		r.Payload = nil
		data.Reset()
		err = json.NewEncoder(&data).Encode(r)
	}
	if err != nil {
		return "{}"
	}
	return strings.TrimSuffix(data.String(), "\n")
}

func (s *Store) insert(r *Record) error {
	if s.db == nil {
		return nil
	}
	_, err := s.db.Exec(
		"INSERT OR REPLACE INTO requests VALUES (?, ?, ?, ?, ?, ?, ?, ?)",
		r.RequestID, r.StartedAt, r.Model, r.AccountID, r.KeyID, r.Result,
		r.StatusCode, r.encodePayload(),
	)
	return err
}

func (s *Store) deleteExpiredBatchLocked(cutoff float64) (int64, error) {
	return s.deleteRetentionBatchLocked(`DELETE FROM requests WHERE request_id IN (
		SELECT request_id FROM finished_requests WHERE started_at < ? ORDER BY started_at, request_id LIMIT ?
	)`, cutoff, historyBatchSize)
}

func (s *Store) deleteExcessBatchLocked() (int64, error) {
	if s.db == nil || s.maxRows <= 0 {
		return 0, nil
	}
	// For small limits, find the last retained key in the ordering index.
	// Avoid recounting a large legacy database after every 200 deletions.
	if s.maxRows <= historyBatchSize {
		return s.deleteRetentionBatchLocked(`DELETE FROM requests WHERE request_id IN (
			SELECT request_id FROM finished_requests WHERE (started_at, request_id) < (
				SELECT started_at, request_id FROM finished_requests
				ORDER BY started_at DESC, request_id DESC LIMIT 1 OFFSET ?
			) ORDER BY started_at, request_id LIMIT ?
		)`, s.maxRows-1, historyBatchSize)
	}
	return s.deleteRetentionBatchLocked(`DELETE FROM requests WHERE request_id IN (
		SELECT request_id FROM finished_requests ORDER BY started_at, request_id
		LIMIT (SELECT min(?, max(0, count(*) - ?)) FROM finished_requests)
	)`, historyBatchSize, s.maxRows)
}

func (s *Store) deleteRetentionBatchLocked(query string, args ...any) (int64, error) {
	if s.db == nil {
		return 0, nil
	}
	res, err := s.db.Exec(query, args...)
	if err != nil {
		return 0, err
	}
	n, err := res.RowsAffected()
	// A dashboard scan can start between Finish and background retention,
	// or between two batches. Invalidate each committed change immediately.
	if n > 0 || err != nil {
		s.invalidateMetrics()
	}
	return n, err
}

// cleanupNow synchronously applies both age and row retention under the
// writer gate. Startup requires this before exposing the store; callers do
// not need to adjust lastCleanup or acquire the gate themselves.
func (s *Store) cleanupNow() error {
	s.lockWrite()
	defer s.unlockWrite()
	if s.db == nil {
		return nil
	}
	removed := int64(0)
	now := time.Now()
	s.lastCleanup = now
	cutoff := float64(now.Unix()) - float64(s.days)*86400
	for {
		n, err := s.deleteExpiredBatchLocked(cutoff)
		if err != nil {
			return err
		}
		removed += n
		if n < historyBatchSize {
			break
		}
	}
	if s.maxRows > 0 {
		// Count the finished projection and delete only excess oldest rows in batches.
		for {
			n, err := s.deleteExcessBatchLocked()
			if err != nil {
				return err
			}
			removed += n
			if n < historyBatchSize {
				break
			}
		}
	}
	if removed > 0 {
		_, _ = s.db.Exec("PRAGMA wal_checkpoint(PASSIVE)")
	}
	return nil
}

func (s *Store) pauseCleanupBatch() bool {
	timer := time.NewTimer(cleanupBatchPause)
	defer timer.Stop()
	select {
	case <-s.closeCh:
		return false
	case <-timer.C:
		return true
	}
}

// drainCleanup trims expired and excess finished rows one batch at a time,
// releasing writeGate between batches so live requests and Close stay responsive.
func (s *Store) drainCleanup() {
	removed := int64(0)
	now := time.Now()
	runExpired := false
	cutoff := float64(now.Unix()) - float64(s.days)*86400

	s.lockWrite()
	if s.db != nil && now.Sub(s.lastCleanup) > 60*time.Second {
		s.lastCleanup = now
		runExpired = true
	}
	s.unlockWrite()

	if runExpired {
		for {
			s.lockWrite()
			n, err := s.deleteExpiredBatchLocked(cutoff)
			s.unlockWrite()
			if err != nil {
				logging.Warning("history", "定时清理过期请求历史失败: %v", err)
				return
			}
			removed += n
			if n < historyBatchSize {
				break
			}
			if !s.pauseCleanupBatch() {
				return
			}
		}
	}
	if s.maxRows > 0 {
		for {
			s.lockWrite()
			n, err := s.deleteExcessBatchLocked()
			s.unlockWrite()
			if err != nil {
				logging.Warning("history", "定时清理超量请求历史失败: %v", err)
				return
			}
			removed += n
			if n < historyBatchSize {
				break
			}
			if !s.pauseCleanupBatch() {
				return
			}
		}
	}
	// Leave small routine trims to SQLite's automatic WAL checkpoint.
	if removed >= historyBatchSize {
		select {
		case <-s.closeCh:
			return
		default:
		}
		s.lockWrite()
		if s.db != nil {
			_, _ = s.db.Exec("PRAGMA wal_checkpoint(PASSIVE)")
		}
		s.unlockWrite()
	}
}

// Begin records a running request.
func (s *Store) Begin(r Record) {
	r.prepareBorrowedRecord()
	r.ensureUsage()
	s.lockWrite()
	defer s.unlockWrite()
	err := s.insert(&r)
	s.mu.Lock()
	s.active[r.RequestID] = r
	s.mu.Unlock()
	if err != nil {
		logging.Warning("history", "保存进行中的请求历史失败: %v", err)
	}
}

// Finish records the final result.
func (s *Store) Finish(r Record) {
	s.lockWrite()
	defer s.unlockWrite()
	var insertErr error
	if s.db != nil {
		r.prepareBorrowedRecord()
		insertErr = s.insert(&r)
	}
	s.mu.Lock()
	delete(s.active, r.RequestID)
	if s.enabled {
		s.invalidateMetricsLocked()
	}
	s.mu.Unlock()
	if insertErr != nil {
		logging.Warning("history", "保存已完成的请求历史失败: %v", insertErr)
	}
	s.scheduleCleanup()
}

// SyncResumeReceipt records downstream status and delivery without re-inserting
// a request deleted by retention or by the administrator.
func (s *Store) SyncResumeReceipt(requestID string, status int, firstByteMs *float64, state string) error {
	s.lockWrite()
	defer s.unlockWrite()
	if s.db == nil {
		return nil
	}
	_, err := s.db.Exec(`WITH receipt AS (
		SELECT CASE
			WHEN ?1 = 'expired' AND (result = 'awaiting_delivery' OR json_extract(payload, '$.producer_result') = 'success') THEN 'cancelled'
			WHEN ?1 = 'delivered' AND result = 'awaiting_delivery' THEN COALESCE(json_extract(payload, '$.producer_result'), result)
			ELSE result END AS final_result
		FROM requests WHERE request_id = ?4 AND result != 'running' AND json_valid(payload)
	) UPDATE requests SET result = receipt.final_result, status_code = ?2,
		payload = json_set(payload, '$.result', receipt.final_result, '$.status_code', ?2,
			'$.first_byte_ms', COALESCE(json_extract(payload, '$.first_byte_ms'), json(?3)), '$.delivery_state', ?1)
		FROM receipt WHERE request_id = ?4`, state, status, firstByteJSON(firstByteMs), requestID)
	if err == nil {
		s.invalidateMetrics()
	}
	return err
}

func (s *Store) invalidateMetrics() {
	s.mu.Lock()
	s.invalidateMetricsLocked()
	s.mu.Unlock()
}

// After clear or close, don't join or publish pre-reset reads. Each leader
// still owns its channel and will release its original waiters.
func (s *Store) resetMetricsLocked() {
	s.invalidateMetricsLocked()
	clear(s.metricsPending)
}

// invalidateMetricsLocked discards results that can no longer serve a hit.
func (s *Store) invalidateMetricsLocked() {
	s.metricsRev++
	clear(s.metricsCache)
}

func firstByteJSON(v *float64) string {
	if v == nil || math.IsNaN(*v) || math.IsInf(*v, 0) {
		return "null"
	}
	return fmt.Sprintf("%g", *v)
}

// IsActive tests only the in-memory running set. A miss does not imply
// a finished record exists (it may be unknown or no longer retained).
func (s *Store) IsActive(requestID string) bool {
	s.mu.RLock()
	_, active := s.active[requestID]
	s.mu.RUnlock()
	return active
}

// Active returns running requests.
func (s *Store) Active() []Record {
	s.mu.RLock()
	out := make([]Record, 0, len(s.active))
	for _, r := range s.active {
		out = append(out, r)
	}
	s.mu.RUnlock()
	// Requests arriving in the same millisecond should not change places
	// on each poll. Match the finished list's secondary order.
	sort.Slice(out, func(i, j int) bool {
		if out[i].StartedAt == out[j].StartedAt {
			return out[i].RequestID > out[j].RequestID
		}
		return out[i].StartedAt > out[j].StartedAt
	})
	return out
}

// QueryFilters selects finished requests for listings and downloads.
type QueryFilters struct {
	Model, AccountID, KeyID, Result, Search, Protocol string
	SearchAccountIDs                                  []string
	Retried                                           bool // true requires multiple attempts; false leaves them unrestricted
	MinElapsed                                        float64
	Since, Until                                      float64
}

// ExportResult describes the number of rows in the download and matching snapshot.
type ExportResult struct {
	Count     int
	Total     int
	Truncated bool
}

const maxExportRows = 5000

// Export writes a bounded JSON download from one SQLite read snapshot. Its
// destination should be prepared before sending HTTP headers.
func (s *Store) Export(ctx context.Context, dst io.Writer, opts QueryFilters, itemsOnly bool, maxBytes int) (ExportResult, error) {
	if err := ctx.Err(); err != nil {
		return ExportResult{}, err
	}
	prefix := "["
	if !itemsOnly {
		prefix = `{"items":[`
	}
	result := ExportResult{}
	if maxBytes <= 0 {
		maxBytes = 64 << 20
	}
	s.mu.RLock()
	db := s.db
	s.mu.RUnlock()
	used, err := io.WriteString(dst, prefix)
	if err != nil {
		return result, err
	}
	if db != nil {
		tx, err := db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
		if err != nil {
			return result, err
		}
		defer tx.Rollback()
		narrow, err := opts.narrowWindow(ctx, tx)
		if err != nil {
			return result, err
		}
		where, params := opts.conditions(narrow)
		result.Total, err = opts.countMatches(ctx, tx, where, params)
		if err != nil {
			return result, err
		}
		// octet_length can reject large rows without reading their bodies.
		// In UTF-16, JSON can take twice its UTF-8 size on disk. For the
		// additional candidates, compare a byte-limited UTF-8 %s against
		// the original; never return the formatted (possibly clipped) text.
		args := append([]any{maxBytes}, params...)
		column := `CASE
			WHEN octet_length(detail) <= ?1 THEN detail
			WHEN octet_length(detail) <= 2 * ?1 AND printf('%.*s', ?1, detail) = detail COLLATE BINARY THEN detail
			END`
		if s.utf8 {
			column = "CASE WHEN octet_length(detail) <= ? THEN CAST(detail AS BLOB) END"
		}
		rows, err := tx.QueryContext(ctx, opts.detailPage(column, where, 0, maxExportRows), append(args, maxExportRows, 0)...)
		if err != nil {
			return result, err
		}
		defer rows.Close()
		tailSize := len(exportSuffix(itemsOnly, result)) // false occupies the most bytes
		record := exportRow{limit: maxBytes}
		// The field slices can point into record; encode into separate,
		// reusable storage without holding the SQLite row during redaction.
		var protected bytes.Buffer
		for ctx.Err() == nil && rows.Next() {
			if err := rows.Scan(&record); err != nil {
				return result, err
			}
			if record.stop {
				break
			}
			if err := ctx.Err(); err != nil {
				return result, err
			}
			payload := record.protect(&protected)
			if payload == nil {
				continue
			}
			remaining := maxBytes - used - tailSize
			if result.Count > 0 {
				remaining-- // comma
			}
			if !itemsOnly && result.Count+1 < result.Total {
				// A partial prefix ends in true, one byte shorter than false.
				remaining++
			}
			if len(payload) > remaining || ctx.Err() != nil {
				break
			}
			if result.Count > 0 {
				if _, err := io.WriteString(dst, ","); err != nil {
					return result, err
				}
				used++
				if err := ctx.Err(); err != nil {
					return result, err
				}
			}
			n, err := dst.Write(payload)
			if err != nil {
				return result, err
			}
			used += n
			result.Count++
		}
		if err := rows.Err(); err != nil {
			return result, err
		}
		result.Truncated = result.Count < result.Total
	}
	if err := ctx.Err(); err != nil {
		return result, err
	}
	suffix := exportSuffix(itemsOnly, result)
	if len(suffix) > maxBytes-used {
		return result, fmt.Errorf("history export limit is too small for the JSON envelope")
	}
	_, err = io.WriteString(dst, suffix)
	return result, err
}

func exportSuffix(itemsOnly bool, result ExportResult) string {
	if itemsOnly {
		return "]\n"
	}
	return fmt.Sprintf("],\"total\":%d,\"page\":1,\"page_size\":%d,\"truncated\":%t}\n", result.Total, maxExportRows, result.Truncated)
}

var escapeLike = strings.NewReplacer("!", "!!", "%", "!%", "_", "!_")

func (f QueryFilters) conditions(preferTime bool) (string, []any) {
	var clauses []string
	var params []any
	addColumn := func(name, value, emptyValue string) {
		if value == "" {
			return
		}
		if value == emptyValue {
			value = ""
		} else if name == "model" {
			clean := strings.TrimPrefix(value, "models/")
			clauses = append(clauses, "(model = ? OR model = ?)")
			params = append(params, clean, "models/"+clean)
			return
		}
		term := name + " = ?"
		if name != "model" && f.Result != "" && f.Result != "success" && f.Result != "failed" {
			// An individual failure can be much rarer than the key or account.
			// Let SQLite prefer the result index over scanning the entire time
			// range for that identity. likely() does not change the predicate.
			term = "likely(" + term + ")"
		}
		clauses = append(clauses, term)
		params = append(params, value)
	}
	addColumn("model", f.Model, "__unknown__")
	addColumn("account_id", f.AccountID, "__unassigned__")
	addColumn("key_id", f.KeyID, "__anonymous__")
	if f.Result != "" {
		if f.Result == "failed" {
			clauses = append(clauses, "result != 'success'")
		} else {
			clauses = append(clauses, "result = ?")
			params = append(params, f.Result)
		}
	}
	// On a proven small range, make one bound competitive with an
	// equality lookup even without ANALYZE. This is a planner hint,
	// not an estimate used for counts or a required index.
	addTime := func(term string, value float64) {
		if preferTime {
			term = "likelihood(" + term + ", 0.000001)"
			preferTime = false
		}
		clauses = append(clauses, term)
		params = append(params, value)
	}
	if f.Since > 0 {
		addTime("started_at >= ?", f.Since)
	}
	if f.Until > 0 {
		addTime("started_at <= ?", f.Until)
	}
	if f.Search != "" {
		text, like := f.Search, "LIKE ?"
		if strings.ContainsAny(text, "%_") {
			text = escapeLike.Replace(text)
			like = "LIKE ? ESCAPE '!'"
		}
		term := "%" + text + "%"
		// Let SQLite short-circuit on direct columns or current account
		// labels before decoding the historical label from JSON.
		search := "request_id " + like + " OR model " + like + " OR account_id " + like + " OR key_id " + like
		params = append(params, term, term, term, term)
		if len(f.SearchAccountIDs) > 0 {
			ids, _ := json.Marshal(f.SearchAccountIDs)
			search += " OR account_id IN (SELECT value FROM json_each(?))"
			params = append(params, string(ids))
		}
		search += " OR json_extract(payload, '$.account_name') " + like
		params = append(params, term)
		clauses = append(clauses, "("+search+")")
	}
	if f.Protocol != "" {
		clauses = append(clauses, "json_extract(payload, '$.protocol') = ?")
		params = append(params, f.Protocol)
	}
	if f.Retried {
		clauses = append(clauses, "COALESCE(json_extract(payload, '$.attempt_count'), 0) > 1")
	}
	if f.MinElapsed > 0 {
		// SQLite sorts TEXT (including JSON objects and arrays) above every
		// number. A finite upper bound excludes those and overflow without
		// coercing legacy strings or extracting the value twice.
		clauses = append(clauses, "json_extract(payload, '$.elapsed_ms') BETWEEN ? AND ?")
		params = append(params, f.MinElapsed, math.MaxFloat64)
	}
	// Running requests never enter the finished projection. Without a filter,
	// SQLite can count its index pages rather than test every row.
	if len(clauses) == 0 {
		return "", nil
	}
	return " WHERE " + strings.Join(clauses, " AND "), params
}

// A journal can contain optional timings of the wrong type. Skip only those
// values, without decoding a legacy array/object into an interface tree or
// turning an unknown sample into a measured zero. JSON already validated raw.
type storedMillis struct{ value *float64 }

func (m *storedMillis) UnmarshalJSON(raw []byte) error {
	m.value = nil
	if raw[0] == '-' || raw[0] >= '0' && raw[0] <= '9' {
		if n, err := strconv.ParseFloat(string(raw), 64); err == nil {
			m.value = &n
		}
	}
	return nil
}

func decodeRecord(payload []byte) (Record, bool) {
	// Shadow optional timings and exact usage counters on read. Keep the rest of Record
	// strict, and leave the persisted document and raw export alone.
	var row struct {
		Record
		Usage          map[string]storedCounter `json:"usage"`
		ElapsedMs      storedMillis             `json:"elapsed_ms"`
		FirstByteMs    storedMillis             `json:"first_byte_ms"`
		FirstThoughtMs storedMillis             `json:"first_thought_ms"`
		FirstContentMs storedMillis             `json:"first_content_ms"`
		GenerationMs   storedMillis             `json:"generation_ms"`
	}
	if !decodeDocument(payload, &row) {
		return Record{}, false
	}
	record := row.Record
	record.ElapsedMs, record.FirstByteMs = row.ElapsedMs.value, row.FirstByteMs.value
	record.FirstThoughtMs, record.FirstContentMs = row.FirstThoughtMs.value, row.FirstContentMs.value
	record.GenerationMs = row.GenerationMs.value
	if row.Usage != nil {
		record.Usage = make(map[string]any, len(row.Usage))
		for k, v := range row.Usage {
			record.Usage[k] = v.value
		}
	}
	record.prepareRecord()
	record.ensureUsage()
	return record, true
}

// QueryPage reads full records and the matching total from the same SQLite snapshot.
func (s *Store) QueryPage(ctx context.Context, page, pageSize int, filters QueryFilters) ([]Record, int, error) {
	var record Record
	var valid bool
	read := pageJSON(func(payload []byte) { record, valid = decodeRecord(payload) })
	return queryPage(ctx, s, page, pageSize, filters, pageDetails, func(rows *sql.Rows) (Record, bool, error) {
		err := rows.Scan(read)
		return record, valid, err
	})
}

// The compact SQLite projection uses integer flags and flattened token fields.
// Keep those storage details separate from the wire format shared with live rows.
type summaryData struct {
	RequestedModel string        `json:"requested_model"`
	Protocol       string        `json:"protocol"`
	AccountName    string        `json:"account_name"`
	Stage          string        `json:"stage"`
	DeliveryState  string        `json:"delivery_state"`
	IsStream       float64       `json:"is_stream"`
	ElapsedMs      storedMillis  `json:"elapsed_ms"`
	FirstByteMs    storedMillis  `json:"first_byte_ms"`
	AttemptCount   int           `json:"attempt_count"`
	Prompt         storedCounter `json:"prompt_tokens"`
	Completion     storedCounter `json:"completion_tokens"`
	Total          storedCounter `json:"total_tokens"`
}

// Avoid rounding SQLite integers through float64. Keep null distinct from
// a known zero and let UsageTotal handle legacy non-integer counters.
type storedCounter struct{ value any }

func (c *storedCounter) UnmarshalJSON(raw []byte) error {
	if n, err := strconv.ParseInt(string(raw), 10, 64); err == nil {
		c.value = n
		return nil
	}
	if raw[0] == '{' || raw[0] == '[' {
		d := json.NewDecoder(bytes.NewReader(raw))
		d.UseNumber()
		return d.Decode(&c.value)
	}
	return json.Unmarshal(raw, &c.value)
}

const maxSummaryPageSize = 200

// QuerySummaryPage reads the compact projection, not any captured bodies.
// The API can resolve labels before encoding the entire page once.
func (s *Store) QuerySummaryPage(ctx context.Context, page, pageSize int, filters QueryFilters) ([]RequestSummary, int, error) {
	var row RequestSummary
	var data summaryData
	var payload sql.RawBytes
	return queryPage(ctx, s, page, min(pageSize, maxSummaryPageSize), filters, pageSummaries, func(rows *sql.Rows) (RequestSummary, bool, error) {
		if err := rows.Scan(&row.RequestID, &row.StartedAt, &row.Model, &row.AccountID,
			&row.KeyID, &row.Result, &row.StatusCode, &payload); err != nil {
			return RequestSummary{}, false, err
		}
		data = summaryData{}
		if err := json.Unmarshal(payload, &data); err != nil {
			// Older journals can have a wrong type in one optional field. The
			// decoder skips that field; don't lose the other rows on the page.
			var mismatch *json.UnmarshalTypeError
			if !errors.As(err, &mismatch) {
				return RequestSummary{}, false, err
			}
		}
		row.RequestedModel = summaryText(data.RequestedModel)
		row.Protocol = summaryText(data.Protocol)
		row.AccountName = summaryText(data.AccountName)
		row.Stage = summaryText(data.Stage)
		row.DeliveryState = summaryText(data.DeliveryState)
		row.IsStream = data.IsStream == 1
		row.ElapsedMs = data.ElapsedMs.value
		row.FirstByteMs = data.FirstByteMs.value
		row.AttemptCount = data.AttemptCount
		row.TotalTokens, _ = requestctx.UsageTotal(map[string]any{
			"total_tokens":      data.Total.value,
			"prompt_tokens":     data.Prompt.value,
			"completion_tokens": data.Completion.value,
		})
		return row, true, nil
	})
}

// Decode before Scan returns so the SQLite driver can lend us the bytes.
// Unlike RawBytes, this still distinguishes a missing document (SQL NULL)
// from an empty or malformed legacy document, which just skips one item.
type pageJSON func([]byte)

func (read pageJSON) Scan(src any) error {
	switch v := src.(type) {
	case []byte:
		read(v)
	case string:
		read([]byte(v))
	default:
		return errors.New("missing request history document")
	}
	return nil
}

func queryPage[T any](ctx context.Context, s *Store, page, pageSize int, filters QueryFilters, kind pageKind, scan func(*sql.Rows) (T, bool, error)) ([]T, int, error) {
	if err := ctx.Err(); err != nil {
		return nil, 0, err
	}
	s.mu.RLock()
	db := s.db
	s.mu.RUnlock()
	if db == nil {
		return []T{}, 0, nil
	}
	tx, err := db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, 0, err
	}
	defer tx.Rollback()
	narrow, err := filters.narrowWindow(ctx, tx)
	if err != nil {
		return nil, 0, err
	}
	where, args := filters.conditions(narrow)
	total, err := filters.countMatches(ctx, tx, where, args)
	if err != nil {
		return nil, 0, err
	}
	if err := ctx.Err(); err != nil {
		return nil, 0, err
	}
	pageSize = max(1, pageSize)
	pageIndex := max(page, 1) - 1
	if total == 0 || pageIndex > (total-1)/pageSize {
		return []T{}, total, nil
	}
	offset := pageIndex * pageSize
	args = append(args, pageSize, offset)
	// Cap preallocation for callers outside the paginated API.
	items := make([]T, 0, min(total-offset, pageSize, 200))
	scanned := 0
	read := func(query string, params []any) error {
		rows, err := tx.QueryContext(ctx, query, params...)
		if err != nil {
			return err
		}
		defer rows.Close()
		items = items[:0]
		scanned = 0
		for rows.Next() {
			scanned++
			item, ok, err := scan(rows)
			if err != nil {
				return err
			}
			if ok {
				items = append(items, item)
			}
		}
		if err := rows.Err(); err != nil {
			return err
		}
		// EOF can win the race with database/sql observing cancellation
		// during the last row. Don't report that page as successful.
		return ctx.Err()
	}

	var query, recent string
	var params []any
	if kind == pageSummaries {
		const fields = "SELECT request_id, started_at, model, account_id, key_id, result, status_code, "
		projection := fields + "payload"
		if s.utf8 {
			projection = fields + "CAST(payload AS BLOB)"
		}
		if !narrow {
			recent, params = filters.recentPage(projection, where, args, total, offset, pageSize, 1024)
		}
		query = filters.summaryPage(projection, where, offset, pageSize)
	} else {
		column := "detail"
		if s.utf8 {
			column = "CAST(detail AS BLOB)"
		}
		if !narrow {
			recent, params, err = filters.recentDetails(ctx, tx, column, where, args, total, offset, pageSize)
			if err != nil {
				return nil, 0, err
			}
		}
		query = filters.detailPage(column, where, offset, pageSize)
	}
	if recent != "" {
		if err := read(recent, params); err != nil {
			return nil, 0, err
		}
		// Only a full SQL page from the prefix is final. Malformed legacy
		// documents still occupy their slots, even if none decode.
		if scanned == pageSize {
			return items, total, nil
		}
	}
	if err := read(query, args); err != nil {
		return nil, 0, err
	}
	return items, total, nil
}

// Get returns one stored record by request id.
func (s *Store) Get(requestID string) (Record, bool) {
	record, found, _ := s.GetContext(context.Background(), requestID)
	return record, found
}

// GetContext reads a running or persisted record, distinguishing absence from
// a database or decoding error.
func (s *Store) GetContext(ctx context.Context, requestID string) (Record, bool, error) {
	if err := ctx.Err(); err != nil {
		return Record{}, false, err
	}
	s.mu.RLock()
	active, found := s.active[requestID]
	db := s.db
	s.mu.RUnlock()
	if found {
		return active, true, nil
	}
	if db == nil {
		return Record{}, false, nil
	}
	const byID = " FROM requests WHERE request_id = ?"
	query := "SELECT payload" + byID
	if s.utf8 {
		query = "SELECT CAST(payload AS BLOB)" + byID
	}
	row := db.QueryRowContext(ctx, query, requestID)
	var record Record
	var ok bool
	read := pageJSON(func(payload []byte) { record, ok = decodeRecord(payload) })
	if err := row.Scan(read); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return Record{}, false, nil
		}
		return Record{}, false, err
	}
	if !ok {
		return Record{}, false, errors.New("invalid request history payload")
	}
	return record, true, nil
}

// ClearContext removes finished history and reports the number of rows deleted.
func (s *Store) ClearContext(ctx context.Context) (int, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	select {
	case s.writeGate <- struct{}{}:
		defer s.unlockWrite()
	case <-ctx.Done():
		return 0, ctx.Err()
	}
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	if s.db == nil {
		return 0, nil
	}
	removed := int64(0)
	defer func() {
		if removed > 0 {
			s.mu.Lock()
			s.resetMetricsLocked()
			s.mu.Unlock()
			_, _ = s.db.Exec("PRAGMA wal_checkpoint(PASSIVE)")
		}
	}()
	// Delete in small batches via the covering finished_requests index so clearing
	// thousands of large payloads stays responsive and honors ctx cancellation.
	for {
		if err := ctx.Err(); err != nil {
			return int(removed), err
		}
		res, err := s.db.ExecContext(ctx, `DELETE FROM requests WHERE request_id IN (
			SELECT request_id FROM finished_requests LIMIT ?
		)`, historyBatchSize)
		if err != nil {
			return int(removed), err
		}
		n, err := res.RowsAffected()
		if err != nil {
			return int(removed), err
		}
		removed += n
		if n < historyBatchSize {
			break
		}
	}
	// Safety sweep for any legacy non-running row absent from finished_requests.
	if err := ctx.Err(); err != nil {
		return int(removed), err
	}
	res, err := s.db.ExecContext(ctx, "DELETE FROM requests WHERE result != 'running'")
	if err != nil {
		return int(removed), err
	}
	extra, err := res.RowsAffected()
	if err != nil {
		return int(removed), err
	}
	removed += extra
	return int(removed), nil
}

// Both Go and Python use indexed BINARY TEXT columns: nonempty values
// sort after the empty string. Seek past up to 128 runs, then use a
// sequential DISTINCT on the tail. The seek limit never truncates results.
// Keep the constant label outside DISTINCT so SQLite can deduplicate in
// index order without building a second tree. Only schema constants are used.
const optionValuesSQL = `SELECT '%[1]s', value FROM (
	WITH RECURSIVE first_values(value) AS (
		SELECT min(%[2]s) FROM requests WHERE %[2]s > ''
		UNION ALL
		SELECT (SELECT min(%[2]s) FROM requests WHERE %[2]s > first_values.value)
		FROM first_values WHERE value IS NOT NULL LIMIT 128
	)
	SELECT value FROM first_values WHERE value IS NOT NULL
	UNION ALL
	SELECT DISTINCT %[2]s FROM requests WHERE %[2]s > (SELECT max(value) FROM first_values)
)`

var modelKeyOptionsSQL = fmt.Sprintf(optionValuesSQL, "models", "model") + " UNION ALL " +
	fmt.Sprintf(optionValuesSQL, "keys", "key_id")

// ModelKeyOptionsContext leaves accounts empty for the dashboard, which
// uses the live registry instead of the historical account IDs.
func (s *Store) ModelKeyOptionsContext(ctx context.Context) (map[string]any, error) {
	s.mu.RLock()
	db := s.db
	empty := any([]string{}) // Empty choices must encode as [] rather than null.
	out := map[string]any{
		"models": empty, "keys": empty, "accounts": empty,
		"history_days": s.days, "enabled": s.enabled,
	}
	s.mu.RUnlock()
	if err := ctx.Err(); err != nil || db == nil {
		return out, err
	}
	rows, err := db.QueryContext(ctx, modelKeyOptionsSQL)
	if err != nil {
		return out, err
	}
	defer rows.Close()
	values := map[string][]string{"models": {}, "keys": {}}
	var field, value string
	for rows.Next() {
		if err := rows.Scan(&field, &value); err != nil {
			return out, err
		}
		if field == "models" {
			value = strings.TrimPrefix(value, "models/")
			if value == "" {
				continue
			}
		}
		values[field] = append(values[field], value)
	}
	if err := rows.Err(); err != nil {
		return out, err
	}
	for field, items := range values {
		slices.Sort(items)
		out[field] = slices.Compact(items)
	}
	return out, nil
}

// RecoverInterrupted marks stale running rows as interrupted and expires
// un-delivered replay rows whose in-memory journal was lost on restart.
func (s *Store) RecoverInterrupted() error {
	s.lockWrite()
	defer s.unlockWrite()
	if s.db == nil {
		return nil
	}
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.Exec(
		`UPDATE requests SET result = 'interrupted', status_code = 0, payload = json_set(
            CASE WHEN (CASE WHEN json_valid(payload) THEN json_type(payload) END) = 'object'
                THEN payload ELSE json_object('request_id', request_id, 'started_at', started_at,
                    'model', model, 'account_id', account_id, 'key_id', key_id) END,
            '$.result', 'interrupted', '$.stage', 'finished', '$.error', '服务重启前调用未完成',
            '$.status_code', 0, '$.elapsed_ms', NULL, '$.first_byte_ms', NULL) WHERE result = 'running'`,
	); err != nil {
		return err
	}
	if _, err := tx.Exec(
		`UPDATE requests SET result = CASE WHEN result = 'awaiting_delivery' OR json_extract(payload, '$.producer_result') = 'success' THEN 'cancelled' ELSE result END,
			payload = json_set(payload, '$.result', CASE WHEN result = 'awaiting_delivery' OR json_extract(payload, '$.producer_result') = 'success' THEN 'cancelled' ELSE result END, '$.delivery_state', 'expired')
			WHERE request_id IN (SELECT request_id FROM finished_requests WHERE json_extract(payload, '$.delivery_state') = 'awaiting_delivery')`,
	); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	s.mu.Lock()
	s.active = map[string]Record{}
	s.invalidateMetricsLocked()
	s.mu.Unlock()
	return nil
}
