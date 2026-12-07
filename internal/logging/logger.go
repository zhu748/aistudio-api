// Package logging implements the in-memory and file log service.
package logging

import (
	"bufio"
	"bytes"
	"cmp"
	"container/heap"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"
)

const (
	archiveFileName     = "logs.jsonl"
	pythonArchiveName   = "runtime.jsonl"
	archiveMaxFileBytes = 5 << 20 // 5 MB per file
	archiveMaxBackups   = 5       // active + 5 rotated = 6 files (30 MB)
	archiveMaxScans     = 2

	fileLogName       = "aistudio.log"
	fileLogMaxBytes   = 10 << 20 // 10 MB per log file
	fileLogMaxBackups = 3
)

var archiveScans = make(chan struct{}, archiveMaxScans)

// Entry is one log record matching the frontend LogEntry contract.
type Entry struct {
	Time      string         `json:"time,omitempty"`
	TS        string         `json:"ts"`
	TSMs      int64          `json:"ts_ms"`
	Level     string         `json:"level"`
	Name      string         `json:"name"`
	Category  string         `json:"category"` // "model" | "system"
	Message   string         `json:"message"`
	RequestID string         `json:"request_id,omitempty"`
	Model     string         `json:"model,omitempty"`
	AccountID string         `json:"account_id,omitempty"`
	Stage     string         `json:"stage,omitempty"`
	SigMeta   map[string]any `json:"sig_meta,omitempty"`
	RingSeq   int64          `json:"ring_seq,omitempty"`
}

// Logger is a level-filtered O(1) circular ring logger with optional persistent JSONL archive.
type Logger struct {
	mu             sync.Mutex
	fileMu         sync.Mutex
	archiveMu      sync.RWMutex
	ring           []Entry
	head           int
	count          int
	capacity       int
	level          string
	minRank        atomic.Int32
	file           *os.File
	fileDir        string
	fileSize       int64
	archiveDir     string
	archiveFile    *os.File
	archiveSize    int64
	archiveDropped atomic.Int64
	ringID         string
	seq            int64
	clearedThrough int64
}

func newRingID() string {
	var buf [6]byte
	if _, err := rand.Read(buf[:]); err == nil {
		return hex.EncodeToString(buf[:])
	}
	return fmt.Sprintf("ring_%d", time.Now().UnixNano())
}

var std = func() *Logger {
	const defaultCap = 5000
	l := &Logger{
		ring:     make([]Entry, defaultCap),
		capacity: defaultCap,
		level:    "INFO",
		ringID:   newRingID(),
	}
	l.minRank.Store(20)
	return l
}()

var levelRank = map[string]int{"DEBUG": 10, "INFO": 20, "WARNING": 30, "WARN": 30, "ERROR": 40, "CRITICAL": 50, "FATAL": 50}

func normalizeLevel(level string) string {
	upper := strings.ToUpper(strings.TrimSpace(level))
	switch upper {
	case "WARN":
		return "WARNING"
	case "FATAL":
		return "CRITICAL"
	}
	if _, ok := levelRank[upper]; !ok {
		return "INFO"
	}
	return upper
}

func queryMinRank(level string) int {
	upper := strings.ToUpper(strings.TrimSpace(level))
	if upper == "ALL" {
		return 0
	}
	if rank, ok := levelRank[upper]; ok {
		return rank
	}
	return levelRank["INFO"]
}

// SetLevel updates the minimum level.
func SetLevel(level string) {
	norm := normalizeLevel(level)
	std.mu.Lock()
	std.level = norm
	std.minRank.Store(int32(levelRank[norm]))
	std.mu.Unlock()
}

// Level returns the current level.
func Level() string {
	std.mu.Lock()
	defer std.mu.Unlock()
	return std.level
}

func enabled(level string) bool {
	rank := levelRank[normalizeLevel(level)]
	return rank >= int(std.minRank.Load())
}

func classifyCategory(name, requestID, model string, sigMeta map[string]any) string {
	if requestID != "" || model != "" || sigMeta != nil {
		return "model"
	}
	switch strings.ToLower(strings.TrimSpace(name)) {
	case "model", "requests", "gateway", "service", "thought_signature", "anti_truncation", "model-turns", "upstream-dump":
		return "model"
	default:
		return "system"
	}
}

func (l *Logger) pushLocked(e Entry) {
	if len(l.ring) != l.capacity {
		l.ring = make([]Entry, l.capacity)
		l.head = 0
		l.count = 0
	}
	if l.count < l.capacity {
		idx := (l.head + l.count) % l.capacity
		l.ring[idx] = e
		l.count++
		return
	}
	l.ring[l.head] = e
	l.head = (l.head + 1) % l.capacity
}

func (l *Logger) snapshotLocked() []Entry {
	return l.snapshotFromLocked(0)
}

func (l *Logger) snapshotFromLocked(offset int) []Entry {
	count := l.count - offset
	if count <= 0 {
		return nil
	}
	start := (l.head + offset) % l.capacity
	out := make([]Entry, count)
	first := min(count, l.capacity-start)
	copy(out, l.ring[start:start+first])
	if first < count {
		copy(out[first:], l.ring[:count-first])
	}
	return out
}

func (l *Logger) snapshotSinceLocked(afterSeq int64) []Entry {
	if l.count == 0 || l.seq <= afterSeq {
		return nil
	}
	// Sequences are contiguous within the ring, including after wrap or clear.
	oldest := l.seq - int64(l.count) + 1
	return l.snapshotFromLocked(int(max(afterSeq, oldest-1) - (oldest - 1)))
}

func emit(level, name, requestID, model, accountID, stage string, sigMeta map[string]any, message string, args ...any) {
	normLevel := normalizeLevel(level)
	if !enabled(normLevel) {
		return
	}
	if len(args) > 0 {
		message = fmt.Sprintf(message, args...)
	}
	message = RedactText(message)
	now := time.Now()
	ts := now.Format("2006-01-02 15:04:05")
	cat := classifyCategory(name, requestID, model, sigMeta)
	if name == "" {
		name = cat
	}
	e := Entry{
		Time:      ts,
		TS:        ts,
		TSMs:      now.UnixMilli(),
		Level:     normLevel,
		Name:      name,
		Category:  cat,
		Message:   message,
		RequestID: requestID,
		Model:     model,
		AccountID: accountID,
		Stage:     stage,
		SigMeta:   sigMeta,
	}
	ringEntry := e
	ringEntry.Message = TextPrefix(message, 2048)
	if len(ringEntry.Message) < len(message) {
		ringEntry.Message += fmt.Sprintf("\n...[已截断，原长 %d 字符]", utf8.RuneCountInString(message))
	}
	std.mu.Lock()
	std.seq++
	ringEntry.RingSeq = std.seq
	std.pushLocked(ringEntry)
	std.mu.Unlock()

	e.RingSeq = ringEntry.RingSeq
	e.Message = TextPrefix(message, 8192)
	std.writeFileLog(e)
	std.appendArchive(e)

	if normLevel == "ERROR" || normLevel == "CRITICAL" || normLevel == "WARNING" {
		fmt.Fprintf(os.Stderr, "%s [%s] %s: %s\n", e.TS, e.Level, e.Name, e.Message)
	} else {
		fmt.Fprintf(os.Stdout, "%s [%s] %s: %s\n", e.TS, e.Level, e.Name, e.Message)
	}
}

// Critical logs at CRITICAL level.
func Critical(name, format string, args ...any) {
	emit("CRITICAL", name, "", "", "", "", nil, format, args...)
}

func (l *Logger) writeFileLog(e Entry) {
	l.fileMu.Lock()
	defer l.fileMu.Unlock()
	if l.file == nil {
		return
	}
	line := fmt.Sprintf("%s [%s] %s: %s\n", e.TS, e.Level, e.Name, e.Message)
	if l.fileSize+int64(len(line)) > fileLogMaxBytes {
		l.rotateFileLogLocked()
		if l.file == nil {
			return
		}
	}
	if n, err := io.WriteString(l.file, line); err == nil {
		l.fileSize += int64(n)
	}
}

func (l *Logger) rotateFileLogLocked() {
	if l.file != nil {
		_ = l.file.Close()
		l.file = nil
	}
	if l.fileDir == "" {
		return
	}
	base := filepath.Join(l.fileDir, fileLogName)
	for i := fileLogMaxBackups; i >= 1; i-- {
		dst := fmt.Sprintf("%s.%d", base, i)
		if i == fileLogMaxBackups {
			_ = os.Remove(dst)
		}
		src := base
		if i > 1 {
			src = fmt.Sprintf("%s.%d", base, i-1)
		}
		if _, err := os.Stat(src); err == nil {
			_ = os.Rename(src, dst)
		}
	}
	f, err := os.OpenFile(base, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		l.fileSize = 0
		return
	}
	l.file = f
	l.fileSize = 0
}

func (l *Logger) appendArchive(e Entry) {
	l.archiveMu.Lock()
	defer l.archiveMu.Unlock()
	if l.archiveFile == nil {
		if l.archiveDir != "" {
			l.archiveDropped.Add(1)
		}
		return
	}
	line, err := json.Marshal(e)
	if err != nil {
		l.archiveDropped.Add(1)
		return
	}
	line = append(line, '\n')
	if l.archiveSize+int64(len(line)) > archiveMaxFileBytes {
		l.rotateArchiveLocked()
		if l.archiveFile == nil {
			l.archiveDropped.Add(1)
			return
		}
	}
	n, err := l.archiveFile.Write(line)
	l.archiveSize += int64(n)
	if err != nil || n != len(line) {
		l.archiveDropped.Add(1)
	}
}

func (l *Logger) rotateArchiveLocked() {
	base := filepath.Join(l.archiveDir, archiveFileName)
	if l.archiveFile != nil {
		base = l.archiveFile.Name()
		_ = l.archiveFile.Close()
		l.archiveFile = nil
	}
	for i := archiveMaxBackups; i >= 1; i-- {
		dst := fmt.Sprintf("%s.%d", base, i)
		if i == archiveMaxBackups {
			_ = os.Remove(dst)
		}
		src := base
		if i > 1 {
			src = fmt.Sprintf("%s.%d", base, i-1)
		}
		if _, err := os.Stat(src); err == nil {
			_ = os.Rename(src, dst)
		}
	}
	f, err := os.OpenFile(base, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		l.archiveSize = 0
		return
	}
	l.archiveFile = f
	l.archiveSize = 0
}

// StartArchive enables persistent rotating JSONL log archiving under dir.
func StartArchive(dir string) error {
	if strings.TrimSpace(dir) == "" {
		return nil
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return err
	}
	defer root.Close()
	name := archiveFileName
	// An upgrade directly from Python can keep rotating its original family
	// of six files. Never rename or delete archives merely to adopt a name.
	if _, err := root.Lstat(name); errors.Is(err, os.ErrNotExist) {
		if st, err := root.Lstat(pythonArchiveName); err == nil && st.Mode().IsRegular() {
			name = pythonArchiveName
		}
	}
	if st, err := root.Lstat(name); err == nil && !st.Mode().IsRegular() {
		return fmt.Errorf("archive is not a regular file: %s", name)
	}
	f, err := root.OpenFile(name, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	if err := f.Chmod(0o600); err != nil {
		_ = f.Close()
		return err
	}
	var size int64
	if st, err := f.Stat(); err == nil {
		size = st.Size()
	}
	std.archiveMu.Lock()
	old := std.archiveFile
	std.archiveDir = dir
	std.archiveFile = f
	std.archiveDropped.Store(0)
	std.archiveSize = size
	std.archiveMu.Unlock()
	if old != nil {
		_ = old.Close()
	}
	return nil
}

// ArchiveDropped counts records the active archive writer could not persist.
func ArchiveDropped() int64 { return std.archiveDropped.Load() }

// StopArchive closes the persistent JSONL archive writer.
func StopArchive() {
	std.archiveMu.Lock()
	f := std.archiveFile
	std.archiveFile = nil
	std.archiveDir = ""
	std.archiveDropped.Store(0)
	std.archiveSize = 0
	std.archiveMu.Unlock()
	if f != nil {
		_ = f.Close()
	}
}

// QueryArchive reads the persistent rotating JSONL log archive (or falls back
// to the in-memory ring when archiving is not enabled) with filtering & paging.
func QueryArchive(level, search, order, category, requestID, model, accountID string, page, pageSize int) ([]Entry, int, int) {
	entries, total, capacity, _ := QueryArchiveContext(context.Background(), level, search, order, category, requestID, model, accountID, page, pageSize)
	return entries, total, capacity
}

// QueryArchiveContext stops waiting or scanning when the caller disconnects.
func QueryArchiveContext(ctx context.Context, level, search, order, category, requestID, model, accountID string, page, pageSize int) ([]Entry, int, int, error) {
	select {
	case archiveScans <- struct{}{}:
		defer func() { <-archiveScans }()
	case <-ctx.Done():
		return nil, 0, 0, ctx.Err()
	}
	if err := ctx.Err(); err != nil {
		return nil, 0, 0, err
	}
	if page <= 0 {
		page = 1
	}
	if pageSize <= 0 {
		pageSize = 100
	}
	// Pin both the files and their lengths under the archive lock so concurrent
	// appends and rotation cannot change the contents seen by this query.
	type archiveSnapshot struct {
		file *os.File
		size int64
	}
	std.archiveMu.RLock()
	dir := std.archiveDir
	var files []archiveSnapshot
	if dir != "" {
		root, err := os.OpenRoot(dir)
		if err != nil {
			std.archiveMu.RUnlock()
			return nil, 0, 0, err
		}
		for _, name := range []string{pythonArchiveName, archiveFileName} {
			for i := archiveMaxBackups; i >= 0; i-- {
				rel := name
				if i > 0 {
					rel = fmt.Sprintf("%s.%d", name, i)
				}
				if st, err := root.Lstat(rel); err != nil || !st.Mode().IsRegular() {
					continue
				}
				if f, err := root.Open(rel); err == nil {
					if info, err := f.Stat(); err == nil && info.Mode().IsRegular() {
						files = append(files, archiveSnapshot{f, info.Size()})
					} else {
						_ = f.Close()
					}
				}
			}
		}
		_ = root.Close()
	}
	std.archiveMu.RUnlock()

	if dir == "" {
		entries, total, capacity := Query(level, 0, search, order, category, requestID, model, accountID)
		return paginateEntries(entries, page, pageSize), total, capacity, nil
	}
	defer func() {
		for _, f := range files {
			_ = f.file.Close()
		}
	}()

	minRank := queryMinRank(level)
	searchLower := strings.ToLower(strings.TrimSpace(search))
	asc := strings.ToLower(strings.TrimSpace(order)) == "asc"

	start := archivePageOffset(page, pageSize)
	end := start + min(pageSize, math.MaxInt-start)
	// Concurrent producers can write timestamps out of order across rotations.
	// Keep only small ranked locators, not all matched messages, and reread the
	// requested page from the same pinned files and lengths.
	best := archiveLocators{asc: asc}
	total := 0
	for i, f := range files {
		reader := io.NewSectionReader(f.file, 0, f.size)
		err := scanArchiveLines(ctx, reader, func(line []byte, offset int64) {
			var entry Entry
			if !decodeArchiveLine(line, &entry) || !matchesEntry(entry, minRank, searchLower, category, requestID, model, accountID) {
				return
			}
			total++
			loc := archiveLocator{stamp: entry.TSMs, file: i, offset: offset, size: len(line)}
			if len(best.items) < end {
				heap.Push(&best, loc)
			} else if end > 0 && best.compare(loc, best.items[0]) < 0 {
				best.items[0] = loc
				heap.Fix(&best, 0)
			}
		})
		if err != nil {
			return nil, 0, 0, err
		}
	}
	out := make([]Entry, max(0, len(best.items)-start))
	var line []byte
	for i := len(out) - 1; i >= 0; i-- {
		if err := ctx.Err(); err != nil {
			return nil, 0, 0, err
		}
		loc := heap.Pop(&best).(archiveLocator)
		if cap(line) < loc.size {
			line = make([]byte, loc.size)
		} else {
			line = line[:loc.size]
		}
		if _, err := files[loc.file].file.ReadAt(line, loc.offset); err != nil {
			return nil, 0, 0, err
		}
		if !decodeArchiveLine(line, &out[i]) {
			return nil, 0, 0, errors.New("archive entry changed while reading")
		}
	}
	_, _, _, capacity := RingState()
	return out, total, capacity, nil
}

type archiveLocator struct {
	stamp, offset int64
	file, size    int
}
type archiveLocators struct {
	asc   bool
	items []archiveLocator
}

func (h *archiveLocators) compare(a, b archiveLocator) int {
	n := cmp.Or(cmp.Compare(a.stamp, b.stamp), cmp.Compare(a.file, b.file), cmp.Compare(a.offset, b.offset))
	if !h.asc {
		return -n
	}
	return n
}
func (h *archiveLocators) Len() int           { return len(h.items) }
func (h *archiveLocators) Less(i, j int) bool { return h.compare(h.items[i], h.items[j]) > 0 }
func (h *archiveLocators) Swap(i, j int)      { h.items[i], h.items[j] = h.items[j], h.items[i] }
func (h *archiveLocators) Push(v any)         { h.items = append(h.items, v.(archiveLocator)) }
func (h *archiveLocators) Pop() any {
	i := len(h.items) - 1
	last := h.items[i]
	h.items = h.items[:i]
	return last
}

func decodeArchiveLine(line []byte, e *Entry) bool {
	trimmed := bytes.TrimSpace(line)
	return len(trimmed) > 0 && trimmed[0] == '{' && json.Unmarshal(trimmed, e) == nil
}

func scanJSONLFile(ctx context.Context, r io.Reader, fn func(Entry)) error {
	return scanArchiveLines(ctx, r, func(line []byte, _ int64) { visitArchiveLine(line, fn) })
}

func scanArchiveLines(ctx context.Context, r io.Reader, fn func([]byte, int64)) error {
	br := bufio.NewReaderSize(r, 64*1024)
	var offset int64
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		line, err := br.ReadSlice('\n')
		if errors.Is(err, bufio.ErrBufferFull) {
			prefix := bytes.Clone(line)
			line, err = br.ReadBytes('\n')
			line = append(prefix, line...)
		}
		fn(line, offset)
		offset += int64(len(line))
		if err != nil {
			if errors.Is(err, io.EOF) {
				return nil
			}
			return err
		}
	}
}

// scanJSONLReverse visits newest lines first using one block and space for a
// line that spans blocks. The carry is kept in reverse order while it grows.
func scanJSONLReverse(ctx context.Context, r io.ReaderAt, size int64, fn func(Entry)) error {
	var block [64 << 10]byte
	var carry []byte
	for end := size; end > 0; {
		length := min(int64(len(block)), end)
		end -= length
		chunk := block[:length]
		if _, err := r.ReadAt(chunk, end); err != nil {
			return err
		}
		for len(chunk) > 0 {
			if err := ctx.Err(); err != nil {
				return err
			}
			newline := bytes.LastIndexByte(chunk, '\n')
			line := chunk[newline+1:]
			if newline < 0 || len(carry) > 0 {
				slices.Reverse(line)
				carry = append(carry, line...)
				if newline < 0 {
					break
				}
				slices.Reverse(carry)
				line = carry
			}
			visitArchiveLine(line, fn)
			carry = carry[:0]
			chunk = chunk[:newline]
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	slices.Reverse(carry)
	visitArchiveLine(carry, fn)
	return nil
}

func visitArchiveLine(line []byte, fn func(Entry)) {
	if trimmed := bytes.TrimSpace(line); len(trimmed) > 0 {
		var e Entry
		if json.Unmarshal(trimmed, &e) == nil {
			fn(e)
		}
	}
}

func archivePageOffset(page, pageSize int) int {
	if page-1 > math.MaxInt/pageSize {
		return math.MaxInt
	}
	return (page - 1) * pageSize
}

func paginateEntries(entries []Entry, page, pageSize int) []Entry {
	start := archivePageOffset(page, pageSize)
	if start >= len(entries) {
		return []Entry{}
	}
	end := start + min(pageSize, len(entries)-start)
	return entries[start:end]
}

// Log writes a record.
func Log(level, name, message string, args ...any) {
	emit(level, name, "", "", "", "", nil, message, args...)
}

// Debug logs at debug level.
func Debug(name, message string, args ...any) { Log("DEBUG", name, message, args...) }

// Info logs at info level.
func Info(name, message string, args ...any) { Log("INFO", name, message, args...) }

// Warning logs at warning level.
func Warning(name, message string, args ...any) { Log("WARNING", name, message, args...) }

// Error logs at error level.
func Error(name, message string, args ...any) { Log("ERROR", name, message, args...) }

// WithContext logs with request metadata.
func WithContext(level, name, requestID, model, accountID, message string, args ...any) {
	emit(level, name, requestID, model, accountID, "", nil, message, args...)
}

// WithMeta logs with request metadata, stage, and optional thought_signature metadata.
func WithMeta(level, name, requestID, model, accountID, stage string, sigMeta map[string]any, message string, args ...any) {
	emit(level, name, requestID, model, accountID, stage, sigMeta, message, args...)
}

func matchesEntry(e Entry, minRank int, searchLower, category, requestID, model, accountID string) bool {
	if levelRank[e.Level] < minRank {
		return false
	}
	switch strings.ToLower(strings.TrimSpace(category)) {
	case "", "all":
	case "model":
		if e.Category != "model" {
			return false
		}
	case "system":
		if e.Category != "system" {
			return false
		}
	case "thought_signature":
		if e.Name != "thought_signature" && e.Name != "aistudio.thought_signature" && e.SigMeta == nil {
			return false
		}
	default:
		if e.Category != category && e.Name != category {
			return false
		}
	}
	if requestID != "" && e.RequestID != requestID {
		return false
	}
	if model != "" && strings.TrimPrefix(e.Model, "models/") != strings.TrimPrefix(model, "models/") {
		return false
	}
	if accountID != "" && e.AccountID != accountID {
		return false
	}
	if searchLower != "" {
		if !strings.Contains(strings.ToLower(e.Message), searchLower) &&
			!strings.Contains(strings.ToLower(e.Name), searchLower) &&
			!strings.Contains(strings.ToLower(e.Level), searchLower) &&
			!strings.Contains(strings.ToLower(e.Stage), searchLower) &&
			!strings.Contains(strings.ToLower(e.TS), searchLower) &&
			!strings.Contains(strings.ToLower(e.Category), searchLower) &&
			!strings.Contains(strings.ToLower(e.RequestID), searchLower) &&
			!strings.Contains(strings.ToLower(e.Model), searchLower) &&
			!strings.Contains(strings.ToLower(e.AccountID), searchLower) {
			return false
		}
	}
	return true
}

// RingState returns the current ring ID, monotonic sequence, size, and capacity.
func RingState() (ringID string, seq int64, size int, capacity int) {
	std.mu.Lock()
	defer std.mu.Unlock()
	return std.ringID, std.seq, std.count, std.capacity
}

// Query filters the log ring. Entries are stored chronologically (oldest -> newest).
// When order is "asc", returns the most recent `limit` matching entries in ascending
// chronological order; when order is "desc" (default), returns the most recent
// `limit` matching entries newest-first.
func Query(level string, limit int, search, order, category, requestID, model, accountID string) ([]Entry, int, int) {
	entries, total, capacity, _, _ := QueryWithCursor(level, limit, search, order, category, requestID, model, accountID)
	return entries, total, capacity
}

// RingCursor describes the ring state at the instant a snapshot was taken.
type RingCursor struct {
	ID             string
	Seq            int64
	Size           int
	Capacity       int
	ClearedThrough int64
}

func (l *Logger) cursorLocked() RingCursor {
	return RingCursor{ID: l.ringID, Seq: l.seq, Size: l.count, Capacity: l.capacity, ClearedThrough: l.clearedThrough}
}

// QueryWithCursor filters the log ring and also returns ring_id and current ring_seq.
func QueryWithCursor(level string, limit int, search, order, category, requestID, model, accountID string) ([]Entry, int, int, string, int64) {
	entries, total, cursor := QuerySnapshot(level, limit, search, order, category, requestID, model, accountID)
	return entries, total, cursor.Capacity, cursor.ID, cursor.Seq
}

// QuerySnapshot captures rows and their clear watermark under the same lock.
func QuerySnapshot(level string, limit int, search, order, category, requestID, model, accountID string) ([]Entry, int, RingCursor) {
	std.mu.Lock()
	entries := std.snapshotLocked()
	cursor := std.cursorLocked()
	std.mu.Unlock()

	minRank := queryMinRank(level)
	searchLower := strings.ToLower(strings.TrimSpace(search))
	out := entries[:0]
	if out == nil {
		out = []Entry{}
	}
	for _, e := range entries {
		if matchesEntry(e, minRank, searchLower, category, requestID, model, accountID) {
			out = append(out, e)
		}
	}
	total := len(out)
	// out is already in ascending chronological (ring_seq) order.
	// Always keep the newest `limit` entries before ordering!
	if limit > 0 && len(out) > limit {
		out = out[len(out)-limit:]
	}
	if strings.ToLower(strings.TrimSpace(order)) != "asc" {
		slices.Reverse(out)
	}
	return out, total, cursor
}

// QuerySinceSeq returns matching entries in ascending order and the cursor of
// the same snapshot, including any clear that affected those entries.
func QuerySinceSeq(afterSeq int64, level, search, category, requestID, model, accountID string) ([]Entry, RingCursor) {
	std.mu.Lock()
	cursor := std.cursorLocked()
	entries := std.snapshotSinceLocked(afterSeq)
	std.mu.Unlock()

	minRank := queryMinRank(level)
	searchLower := strings.ToLower(strings.TrimSpace(search))
	out := entries[:0]
	for _, e := range entries {
		if matchesEntry(e, minRank, searchLower, category, requestID, model, accountID) {
			out = append(out, e)
		}
	}
	if len(out) == 0 {
		return nil, cursor
	}
	return out, cursor
}

// Clear removes all entries.
func Clear() {
	ClearWithCursor()
}

// ClearWithCursor removes all entries and captures the resulting ring state.
func ClearWithCursor() (int, RingCursor) {
	std.mu.Lock()
	removed := std.count
	for i := 0; i < std.count; i++ {
		std.ring[(std.head+i)%std.capacity] = Entry{}
	}
	std.head = 0
	std.count = 0
	std.clearedThrough = std.seq
	cursor := std.cursorLocked()
	std.mu.Unlock()
	return removed, cursor
}

// StartFileLogging opens a rotating log file with 0600 permissions, closing any previously open handle.
func StartFileLogging(dir string) error {
	if strings.TrimSpace(dir) == "" {
		return nil
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	path := filepath.Join(dir, fileLogName)
	f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	var size int64
	if st, err := f.Stat(); err == nil {
		size = st.Size()
	}
	std.fileMu.Lock()
	old := std.file
	std.file = f
	std.fileDir = dir
	std.fileSize = size
	std.fileMu.Unlock()
	if old != nil {
		_ = old.Close()
	}
	return nil
}

// StopFileLogging closes the log file.
func StopFileLogging() {
	std.fileMu.Lock()
	f := std.file
	std.file = nil
	std.fileDir = ""
	std.fileSize = 0
	std.fileMu.Unlock()
	if f != nil {
		_ = f.Close()
	}
}

// Snapshot returns all entries in chronological order.
func Snapshot() []Entry {
	std.mu.Lock()
	defer std.mu.Unlock()
	return std.snapshotLocked()
}
