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
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"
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
	archiveOpen    uint64
	archiveSize    int64
	archivePartial bool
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

func emit(e Entry, message string, args ...any) {
	e.Level = normalizeLevel(e.Level)
	if levelRank[e.Level] < int(std.minRank.Load()) {
		return
	}
	if len(args) > 0 {
		message = fmt.Sprintf(message, args...)
	}
	message = RedactText(message)
	now := time.Now()
	e.TS = now.Format("2006-01-02 15:04:05")
	e.Time = e.TS
	e.TSMs = now.UnixMilli()
	if e.Category == "" {
		e.Category = classifyCategory(e.Name, e.RequestID, e.Model, e.SigMeta)
	}
	if e.Name == "" {
		e.Name = e.Category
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

	if e.Level == "ERROR" || e.Level == "CRITICAL" || e.Level == "WARNING" {
		fmt.Fprintf(os.Stderr, "%s [%s] %s: %s\n", e.TS, e.Level, e.Name, e.Message)
	} else {
		fmt.Fprintf(os.Stdout, "%s [%s] %s: %s\n", e.TS, e.Level, e.Name, e.Message)
	}
}

// Critical logs at CRITICAL level.
func Critical(name, format string, args ...any) {
	Log("CRITICAL", name, format, args...)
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
	size := l.archiveSize + int64(len(line))
	if l.archivePartial {
		size++ // Leave room to separate the previous short write.
	}
	if size > archiveMaxFileBytes && !l.rotateArchiveLocked() {
		l.archiveDropped.Add(1)
		return
	}
	// Never replay or truncate a failed record. Separate it only when
	// appending to the same file, not after a successful rotation.
	if l.archivePartial && !l.writeArchiveLocked([]byte{'\n'}) {
		return
	}
	l.writeArchiveLocked(line)
}

func (l *Logger) writeArchiveLocked(line []byte) bool {
	n, err := l.archiveFile.Write(line)
	l.archiveSize += int64(n)
	if n > 0 {
		// No progress leaves the previous tail (if any) unchanged.
		l.archivePartial = line[n-1] != '\n'
	}
	if err != nil || n != len(line) {
		l.archiveDropped.Add(1)
		return false
	}
	return true
}

func (l *Logger) rotateArchiveLocked() bool {
	// Move only as far as the first free slot. A retry after a failed
	// rename must not keep aging out older backups across a new gap.
	paths := [archiveMaxBackups + 1]string{l.archiveFile.Name()}
	used := 0
	for i := range paths {
		if i > 0 {
			paths[i] = fmt.Sprintf("%s.%d", paths[0], i)
		}
		info, err := os.Lstat(paths[i])
		if errors.Is(err, os.ErrNotExist) {
			break
		}
		if err != nil || !info.Mode().IsRegular() {
			return false
		}
		used++
	}
	// Only a full set replaces the oldest backup.
	for i := min(used, archiveMaxBackups); i > 1; i-- {
		if err := os.Rename(paths[i-1], paths[i]); err != nil {
			return false
		}
	}
	l.archiveOpen++ // A failed rename may also reopen the file.
	_ = l.archiveFile.Close()
	if used > 0 {
		if err := os.Rename(paths[0], paths[1]); err != nil {
			// Reopen without resetting size or tail state so rotation can retry.
			l.archiveFile, _ = os.OpenFile(paths[0], os.O_APPEND|os.O_WRONLY, 0)
			return false
		}
	}
	f, err := os.OpenFile(paths[0], os.O_CREATE|os.O_EXCL|os.O_APPEND|os.O_WRONLY, 0o600)
	l.archiveFile = f
	l.archiveSize = 0
	l.archivePartial = false
	return err == nil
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
	std.archiveMu.Lock()
	size, err := separateArchiveTail(root, name, f)
	if err != nil {
		std.archiveMu.Unlock()
		_ = f.Close()
		return fmt.Errorf("prepare archive tail: %w", err)
	}
	old := std.archiveFile
	std.archiveDir = dir
	std.archiveFile = f
	std.archiveOpen++
	std.archiveDropped.Store(0)
	std.archiveSize = size
	std.archivePartial = false
	std.archiveMu.Unlock()
	if old != nil {
		_ = old.Close()
	}
	return nil
}

// A legacy or interrupted writer can leave a final row without a delimiter.
// Keep that row intact and ensure it cannot consume the next appended record.
func separateArchiveTail(root *os.Root, name string, f *os.File) (int64, error) {
	info, err := f.Stat()
	if err != nil {
		return 0, err
	}
	size := info.Size()
	if size == 0 {
		return size, nil
	}
	// StartArchive also accepts owner-write-only files and restores mode
	// 0600. Open for reading only after that, and check the same file.
	reader, err := root.Open(name)
	if err != nil {
		return 0, err
	}
	defer reader.Close()
	target, err := reader.Stat()
	if err != nil {
		return 0, err
	}
	if !os.SameFile(info, target) {
		return 0, errors.New("archive changed during open")
	}
	var last [1]byte
	if _, err := reader.ReadAt(last[:], size-1); err != nil {
		return 0, err
	}
	if last[0] == '\n' {
		return size, nil
	}
	n, err := f.WriteString("\n")
	return size + int64(n), err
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
	std.archivePartial = false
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
	result, err := QueryArchivePage(ctx, level, search, order, category, requestID, model, accountID, page, pageSize)
	return result.Entries, result.Total, result.Capacity, err
}

// ArchivePage identifies the store used for this page, including empty results.
// Dropped counts failed writes for that archive session, before any filters.
// Partial means a file was unavailable when pinning this particular snapshot.
type ArchivePage struct {
	Entries         []Entry
	Total, Capacity int
	Source          string
	Dropped         int64
	Partial         bool
	Positions       []string
}

// QueryArchivePage reports the source and read/write status of the returned snapshot.
func QueryArchivePage(ctx context.Context, level, search, order, category, requestID, model, accountID string, page, pageSize int) (ArchivePage, error) {
	return QueryArchivePageWithPositions(ctx, level, search, order, category, requestID, model, accountID, page, pageSize, false)
}

// QueryArchivePageWithPositions optionally identifies rows on a shallow page
// of the open writer. Positions are opaque hints, never query parameters.
func QueryArchivePageWithPositions(ctx context.Context, level, search, order, category, requestID, model, accountID string, page, pageSize int, withPositions bool) (ArchivePage, error) {
	select {
	case archiveScans <- struct{}{}:
		defer func() { <-archiveScans }()
	case <-ctx.Done():
		return ArchivePage{}, ctx.Err()
	}
	if err := ctx.Err(); err != nil {
		return ArchivePage{}, err
	}
	if page <= 0 {
		page = 1
	}
	if pageSize <= 0 {
		pageSize = 100
	}
	start := archivePageOffset(page, pageSize)
	end := start + min(pageSize, math.MaxInt-start)
	asc := strings.ToLower(strings.TrimSpace(order)) == "asc"
	filter := archiveFilter{newEntryFilter(level, search, category, requestID, model, accountID), asc}
	var writerSeed archiveSeed
	// Pin both the files and their lengths under the archive lock so concurrent
	// appends and rotation cannot change the contents seen by this query.
	type archiveSnapshot struct {
		file   *os.File
		info   os.FileInfo
		active bool
	}
	std.archiveMu.RLock()
	dir := std.archiveDir
	open, writerSlot := std.archiveOpen, -1
	// A restart or failed write during the scan belongs to a later snapshot.
	dropped := std.archiveDropped.Load()
	names := [...]string{pythonArchiveName, archiveFileName}
	files := make([]archiveSnapshot, 0, len(names)*(archiveMaxBackups+1))
	partial := false
	if dir != "" {
		root, err := os.OpenRoot(dir)
		if err != nil {
			std.archiveMu.RUnlock()
			return ArchivePage{}, err
		}
		// Backup slots are optional, but the writer must be among the files
		// we actually read. A new file at the old path is not the writer.
		var writer os.FileInfo
		writerSeen := false
		if std.archiveFile != nil {
			writer, err = std.archiveFile.Stat()
			partial = err != nil
		}
		for _, name := range names {
			for i := archiveMaxBackups; i >= 0; i-- {
				rel := name
				if i > 0 {
					rel = name + "." + strconv.Itoa(i)
				}
				st, err := root.Lstat(rel)
				if errors.Is(err, os.ErrNotExist) {
					continue
				}
				if err != nil || !st.Mode().IsRegular() {
					partial = true
					continue
				}
				f, err := root.Open(rel)
				if err != nil {
					// A slot can disappear between Lstat and Open.
					if !errors.Is(err, os.ErrNotExist) {
						partial = true
					}
					continue
				}
				info, err := f.Stat()
				if err != nil || !info.Mode().IsRegular() {
					_ = f.Close()
					partial = true
					continue
				}
				if writer != nil && os.SameFile(info, writer) {
					// An external rename can expose the writer in two slots.
					if writerSeen {
						_ = f.Close()
						continue
					}
					writerSeen = true
					// Only the active writer has a known open lifetime. Bound
					// optional hashing even on oversized legacy archives.
					if withPositions && filter.cacheable(end) && i == 0 && name == filepath.Base(std.archiveFile.Name()) &&
						info.Size() == std.archiveSize && info.Size() <= archiveMaxFileBytes && !std.archivePartial {
						writerSlot = len(files)
					}
				}
				files = append(files, archiveSnapshot{f, info, i == 0})
			}
		}
		partial = partial || (writer != nil && !writerSeen)
		_ = root.Close()
		if writerSlot >= 0 {
			// Choose the index while the writer length is still pinned. A
			// newer append and read could otherwise replace our prefix with
			// a longer one. All scanning and verification stay outside the lock.
			writerSeed.index, writerSeed.hit = cachedArchiveIndex(files[writerSlot].info, filter, end, true)
		}
	}
	std.archiveMu.RUnlock()

	if dir == "" {
		entries, total, cursor := querySnapshot(filter.entryFilter, 0, order, true)
		return ArchivePage{
			Entries: paginateEntries(entries, page, pageSize), Total: total, Capacity: cursor.Capacity,
			Source: "memory",
		}, nil
	}
	defer func() {
		for _, f := range files {
			_ = f.file.Close()
		}
	}()

	// Concurrent producers can write timestamps out of order across rotations.
	// Keep only small ranked locators, not all matched messages, and reread the
	// requested page from the same pinned files and lengths.
	best := archiveLocators{asc: asc}
	var lineage uint64
	total := 0
	for i, f := range files {
		if err := ctx.Err(); err != nil {
			return ArchivePage{}, err
		}
		var seed *archiveSeed
		if i == writerSlot {
			seed = &writerSeed
		}
		n, generation, err := best.addFile(ctx, f.file, f.info, i, filter, end, f.active, seed)
		if err != nil {
			return ArchivePage{}, err
		}
		total += n
		if i == writerSlot {
			lineage = generation
		}
	}
	out := make([]Entry, max(0, len(best.items)-start))
	var positions []string
	var marker *archiveMarker
	var line []byte
	for i := len(out) - 1; i >= 0; i-- {
		if err := ctx.Err(); err != nil {
			return ArchivePage{}, err
		}
		loc := heap.Pop(&best).(archiveLocator)
		if cap(line) < loc.size {
			line = make([]byte, loc.size)
		} else {
			line = line[:loc.size]
		}
		if _, err := files[loc.file].file.ReadAt(line, loc.offset); err != nil {
			return ArchivePage{}, err
		}
		if !decodeArchiveLine(line, &out[i]) {
			return ArchivePage{}, errors.New("archive entry changed while reading")
		}
		if lineage != 0 && loc.file == writerSlot && !partial && dropped == 0 {
			if positions == nil {
				positions = make([]string, len(out))
				marker = newArchiveMarker(open, lineage)
			}
			positions[i] = marker.row(loc.offset, line)
		}
	}
	_, _, _, capacity := RingState()
	return ArchivePage{
		Entries: out, Total: total, Capacity: capacity,
		Source: "archive", Dropped: dropped, Partial: partial, Positions: positions,
	}, nil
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

func scanArchiveLines(ctx context.Context, r io.Reader, fn func([]byte, int64)) error {
	br := bufio.NewReaderSize(r, 64*1024)
	var longLine []byte
	var offset int64
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		line, err := br.ReadSlice('\n')
		if errors.Is(err, bufio.ErrBufferFull) {
			// Reuse one scratch buffer across legacy rows that span blocks.
			longLine = append(longLine, line...)
			continue
		}
		if len(longLine) != 0 {
			if err := ctx.Err(); err != nil {
				return err
			}
			longLine = append(longLine, line...)
			line = longLine
		}
		fn(line, offset)
		offset += int64(len(line))
		longLine = longLine[:0]
		if err != nil {
			if errors.Is(err, io.EOF) {
				return nil
			}
			return err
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
	emit(Entry{Level: level, Name: name}, message, args...)
}

// Debug logs at debug level.
func Debug(name, message string, args ...any) { Log("DEBUG", name, message, args...) }

// Info logs at info level.
func Info(name, message string, args ...any) { Log("INFO", name, message, args...) }

// Warning logs at warning level.
func Warning(name, message string, args ...any) { Log("WARNING", name, message, args...) }

// Error logs at error level.
func Error(name, message string, args ...any) { Log("ERROR", name, message, args...) }

// HTTPRequest keeps the correlation ID for all routes, including console
// requests and health checks where an ID does not imply a model call.
func HTTPRequest(level, name, requestID string, modelAPI bool, message string, args ...any) {
	category := "system"
	if modelAPI {
		category = "model"
	}
	emit(Entry{Level: level, Name: name, RequestID: requestID, Category: category}, message, args...)
}

// WithContext logs with request metadata.
func WithContext(level, name, requestID, model, accountID, message string, args ...any) {
	WithMeta(level, name, requestID, model, accountID, "", nil, message, args...)
}

// WithMeta logs with request metadata, stage, and optional thought_signature metadata.
func WithMeta(level, name, requestID, model, accountID, stage string, sigMeta map[string]any, message string, args ...any) {
	emit(Entry{
		Level: level, Name: name, RequestID: requestID, Model: model,
		AccountID: accountID, Stage: stage, SigMeta: sigMeta,
	}, message, args...)
}

type entryFilter struct {
	minRank                                                      int
	search, category, categoryExact, requestID, model, accountID string
	hasModel                                                     bool
}

func newEntryFilter(level, search, category, requestID, model, accountID string) entryFilter {
	f := entryFilter{
		minRank: queryMinRank(level), search: strings.ToLower(strings.TrimSpace(search)),
		requestID: requestID, model: strings.TrimPrefix(model, "models/"), hasModel: model != "", accountID: accountID,
	}
	switch normalized := strings.ToLower(strings.TrimSpace(category)); normalized {
	case "", "all":
	case "model", "system", "thought_signature":
		f.category = normalized
	default:
		// Custom categories and names are compared exactly as supplied.
		f.categoryExact = category
	}
	return f
}

func (f entryFilter) all() bool {
	return f == (entryFilter{})
}

// The archive index keys remain comparable and immutable. Keep one scratch
// buffer per scan, never attached to the cached filter or shared by readers.
type entryMatcher struct {
	entryFilter
	lower []byte
}

// Match strings.ToLower(text) without allocating a copy of every field.
// EqualFold is not equivalent (e.g. Greek final sigma vs. regular sigma).
func (f *entryMatcher) contains(text string) bool {
	if text == "" {
		return false
	}
	if strings.Contains(text, f.search) {
		return true
	}
	// Skip the unchanged prefix and leave all-lowercase fields alone.
	i := 0
	for ; i < len(text); i++ {
		c := text[i]
		if c >= utf8.RuneSelf {
			n := strings.IndexFunc(text[i:], func(r rune) bool { return r == utf8.RuneError || unicode.ToLower(r) != r })
			if n == -1 {
				return false
			}
			i += n
			break
		}
		if 'A' <= c && c <= 'Z' {
			break
		}
	}
	if i == len(text) {
		return false
	}
	buf := slices.Grow(f.lower[:0], len(text))
	buf = append(buf, text[:i]...)
	for _, r := range text[i:] {
		if r < utf8.RuneSelf {
			if 'A' <= r && r <= 'Z' {
				r += 'a' - 'A'
			}
			buf = append(buf, byte(r))
		} else {
			buf = utf8.AppendRune(buf, unicode.ToLower(r))
		}
	}
	f.lower = buf
	return bytes.Contains(buf, []byte(f.search))
}

func (f *entryMatcher) matches(e *Entry) bool {
	if levelRank[e.Level] < f.minRank {
		return false
	}
	switch f.category {
	case "model", "system":
		if e.Category != f.category {
			return false
		}
	case "thought_signature":
		if e.Name != "thought_signature" && e.Name != "aistudio.thought_signature" && e.SigMeta == nil {
			return false
		}
	}
	if f.categoryExact != "" && e.Category != f.categoryExact && e.Name != f.categoryExact {
		return false
	}
	if f.requestID != "" && e.RequestID != f.requestID {
		return false
	}
	if f.hasModel && strings.TrimPrefix(e.Model, "models/") != f.model {
		return false
	}
	if f.accountID != "" && e.AccountID != f.accountID {
		return false
	}
	if f.search != "" {
		return f.contains(e.Message) ||
			f.contains(e.Name) ||
			f.contains(e.Level) ||
			f.contains(e.Stage) ||
			f.contains(e.TS) ||
			f.contains(e.Category) ||
			f.contains(e.RequestID) ||
			f.contains(e.Model) ||
			f.contains(e.AccountID)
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
	entries, total, cursor := QuerySnapshot(level, limit, search, order, category, requestID, model, accountID)
	return entries, total, cursor.Capacity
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

// RecentSnapshot supplies the live view. Its total is the ring size, not a
// match count, so a limited query may stop at the last row it needs.
func RecentSnapshot(level string, limit int, search, order, category, requestID, model, accountID string) ([]Entry, RingCursor) {
	filter := newEntryFilter(level, search, category, requestID, model, accountID)
	entries, _, cursor := querySnapshot(filter, limit, order, false)
	return entries, cursor
}

// QuerySnapshot additionally counts every match, including those outside limit.
func QuerySnapshot(level string, limit int, search, order, category, requestID, model, accountID string) ([]Entry, int, RingCursor) {
	filter := newEntryFilter(level, search, category, requestID, model, accountID)
	return querySnapshot(filter, limit, order, true)
}

func querySnapshot(filter entryFilter, limit int, order string, countAll bool) ([]Entry, int, RingCursor) {
	asc := strings.ToLower(strings.TrimSpace(order)) == "asc"
	std.mu.Lock()
	cursor := std.cursorLocked()
	if filter.all() {
		offset := 0
		if limit > 0 {
			offset = max(0, cursor.Size-limit)
		}
		out := std.snapshotFromLocked(offset)
		std.mu.Unlock()
		if !asc {
			slices.Reverse(out)
		}
		if out == nil {
			out = []Entry{}
		}
		return out, cursor.Size, cursor
	}
	if filter.search == "" && limit > 0 && limit < cursor.Size {
		// A bounded query with cheap filters need not copy the whole ring.
		// A text search may lower-case thousands of messages; keep it outside mu.
		out, total := std.recentLocked(filter, limit, countAll)
		std.mu.Unlock()
		if asc {
			slices.Reverse(out)
		}
		return out, total, cursor
	}
	entries := std.snapshotLocked()
	std.mu.Unlock()

	// Text matching can be expensive. Work from newest to oldest outside the
	// writer lock, and for a bounded live view stop once the page is full.
	// Compact into the suffix: the destination never precedes an unread row.
	matcher := entryMatcher{entryFilter: filter}
	start, total := len(entries), 0
	for i := len(entries) - 1; i >= 0; i-- {
		if !matcher.matches(&entries[i]) {
			continue
		}
		total++
		if limit <= 0 || total <= limit {
			start--
			entries[start] = entries[i]
		}
		if !countAll && limit > 0 && total == limit {
			break
		}
	}
	out := entries[start:]
	if !asc {
		slices.Reverse(out)
	}
	if out == nil {
		out = []Entry{}
	}
	return out, total, cursor
}

// recentLocked copies at most limit newest entries.
func (l *Logger) recentLocked(filter entryFilter, limit int, countAll bool) ([]Entry, int) {
	matcher := entryMatcher{entryFilter: filter}
	out := make([]Entry, 0, limit)
	total := 0
	index := (l.head + l.count - 1) % l.capacity
	for range l.count {
		entry := &l.ring[index]
		if matcher.matches(entry) {
			total++
			if len(out) < limit {
				out = append(out, *entry)
				if !countAll && len(out) == limit {
					break
				}
			}
		}
		index--
		if index < 0 {
			index = l.capacity - 1
		}
	}
	return out, total
}

// QuerySinceSeq returns matching entries in ascending order and the cursor of
// the same snapshot, including any clear that affected those entries.
func QuerySinceSeq(afterSeq int64, level, search, category, requestID, model, accountID string) ([]Entry, RingCursor) {
	std.mu.Lock()
	cursor := std.cursorLocked()
	entries := std.snapshotSinceLocked(afterSeq)
	std.mu.Unlock()

	filter := newEntryFilter(level, search, category, requestID, model, accountID)
	matcher := entryMatcher{entryFilter: filter}
	out := entries[:0]
	for i := range entries {
		if matcher.matches(&entries[i]) {
			out = append(out, entries[i])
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
