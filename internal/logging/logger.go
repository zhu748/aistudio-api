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
	"math/bits"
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

	"aistudioapi/internal/jsonfields"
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
	ring           []Entry // len is the live count, cap is the fixed limit
	head           int     // oldest row; zero until the full ring wraps
	minRank        atomic.Int32
	file           *os.File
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
	rand.Read(buf[:])
	return hex.EncodeToString(buf[:])
}

var std = newLogger(5000)

func newLogger(capacity int) *Logger {
	l := &Logger{ring: make([]Entry, 0, capacity), ringID: newRingID()}
	l.minRank.Store(levelRank["INFO"])
	return l
}

// Rank zero is reserved for ALL queries and unrecognized archive rows.
// Only canonical names are written. Legacy aliases keep their original rank.
var levelNames = [...]string{"", "DEBUG", "INFO", "WARNING", "ERROR", "CRITICAL"}
var levelRank = func() map[string]int32 {
	ranks := make(map[string]int32)
	for i := 1; i < len(levelNames); i++ {
		ranks[levelNames[i]] = int32(i)
	}
	ranks["WARN"], ranks["FATAL"] = ranks["WARNING"], ranks["CRITICAL"]
	return ranks
}()

func parseRank(level string, allowAll bool) int32 {
	upper := strings.ToUpper(strings.TrimSpace(level))
	if allowAll && upper == "ALL" {
		return 0
	}
	if rank := levelRank[upper]; rank != 0 {
		return rank
	}
	return levelRank["INFO"]
}

// CanonicalLevel returns the minimum runtime severity, defaulting to INFO.
func CanonicalLevel(level string) string {
	return levelNames[parseRank(level, false)]
}

// SetLevel updates the minimum level.
func SetLevel(level string) {
	std.minRank.Store(parseRank(level, false))
}

// Level returns the current level.
func Level() string {
	return levelNames[std.minRank.Load()]
}

func classifyCategory(name, requestID, model string, sigMeta map[string]any) string {
	if requestID != "" || model != "" || sigMeta != nil {
		return "model"
	}
	switch strings.ToLower(strings.TrimSpace(name)) {
	case "model", "requests", "gateway", "service", "thought_signature", "anti_truncation", "meow_wrap", "model-turns", "upstream-dump":
		return "model"
	default:
		return "system"
	}
}

func (l *Logger) pushLocked(e Entry) {
	if len(l.ring) < cap(l.ring) {
		l.ring = append(l.ring, e)
		return
	}
	l.ring[l.head] = e
	l.head = (l.head + 1) % len(l.ring)
}

func (l *Logger) snapshotFromLocked(offset int) []Entry {
	count := len(l.ring) - offset
	if count == 0 {
		return []Entry{}
	}
	start := (l.head + offset) % len(l.ring)
	out := make([]Entry, count)
	n := copy(out, l.ring[start:])
	copy(out[n:], l.ring)
	return out
}

func (l *Logger) snapshotSinceLocked(afterSeq int64) []Entry {
	if l.seq <= afterSeq {
		return nil
	}
	// Sequences are contiguous within the ring, including after wrap or clear.
	before := l.seq - int64(len(l.ring))
	return l.snapshotFromLocked(int(max(afterSeq, before) - before))
}

func emit(e Entry, message string, args ...any) {
	rank := parseRank(e.Level, false)
	if rank < std.minRank.Load() {
		return
	}
	e.Level = levelNames[rank]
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
	e.SigMeta = jsonfields.CloneMap(e.SigMeta)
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

func (l *Logger) writeFileLog(e Entry) {
	l.fileMu.Lock()
	defer l.fileMu.Unlock()
	if l.file == nil {
		return
	}
	line := fmt.Sprintf("%s [%s] %s: %s\n", e.TS, e.Level, e.Name, e.Message)
	if l.fileSize+int64(len(line)) > fileLogMaxBytes {
		var rotated bool
		l.file, rotated = rotateLog(l.file, fileLogMaxBackups)
		if !rotated {
			return
		}
		l.fileSize = 0
	}
	n, _ := io.WriteString(l.file, line)
	l.fileSize += int64(n)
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
	f, rotated := rotateLog(l.archiveFile, archiveMaxBackups)
	if f != l.archiveFile {
		l.archiveOpen++
		l.archiveFile = f
	}
	if rotated {
		l.archiveSize = 0
		l.archivePartial = false
	}
	return rotated
}

// Move only as far as the first free slot. A retry after a failed rename
// must not keep aging out older backups across a new gap.
func rotateLog(f *os.File, backups int) (*os.File, bool) {
	base := f.Name()
	path := func(i int) string {
		if i == 0 {
			return base
		}
		return base + "." + strconv.Itoa(i)
	}
	used := 0
	for used <= backups {
		info, err := os.Lstat(path(used))
		if errors.Is(err, os.ErrNotExist) {
			break
		}
		if err != nil || !info.Mode().IsRegular() {
			return f, false
		}
		used++
	}
	for i := min(used, backups); i > 1; i-- {
		if err := os.Rename(path(i-1), path(i)); err != nil {
			return f, false
		}
	}
	_ = f.Close()
	if used > 0 {
		if err := os.Rename(base, path(1)); err != nil {
			f, _ = os.OpenFile(base, os.O_APPEND|os.O_WRONLY, 0)
			return f, false
		}
	}
	f, err := os.OpenFile(base, os.O_CREATE|os.O_EXCL|os.O_APPEND|os.O_WRONLY, 0o600)
	return f, err == nil
}

// Resolve the directory once: rotation and archive readers reopen files by name.
func openLogDir(dir string) (*os.Root, error) {
	if strings.TrimSpace(dir) == "" {
		return nil, nil // file logging is disabled
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	// Resolve symlink/.. with filesystem semantics before Abs cleans the path.
	dir, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return nil, err
	}
	dir, err = filepath.Abs(dir)
	if err != nil {
		return nil, err
	}
	return os.OpenRoot(dir)
}

// StartArchive enables persistent rotating JSONL log archiving under dir.
func StartArchive(dir string) error {
	root, err := openLogDir(dir)
	if root == nil {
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
	std.archiveMu.Lock()
	f, size, err := openPrivateLog(root, name)
	if err != nil {
		std.archiveMu.Unlock()
		return err
	}
	old := std.archiveFile
	std.archiveDir = root.Name()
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

// OpenFile's creation mode does not protect logs left by older versions.
func openPrivateLog(root *os.Root, name string) (*os.File, int64, error) {
	if st, err := root.Lstat(name); err == nil && !st.Mode().IsRegular() {
		return nil, 0, fmt.Errorf("log is not a regular file: %s", name)
	}
	f, err := root.OpenFile(name, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return nil, 0, err
	}
	if err := f.Chmod(0o600); err != nil {
		_ = f.Close()
		return nil, 0, err
	}
	size, err := separateLogTail(root, name, f)
	if err != nil {
		_ = f.Close()
		return nil, 0, fmt.Errorf("prepare %s tail: %w", name, err)
	}
	return f, size, nil
}

// A legacy or interrupted writer can leave a final row without a delimiter.
// Keep that row intact and ensure it cannot consume the next appended record.
func separateLogTail(root *os.Root, name string, f *os.File) (int64, error) {
	info, err := f.Stat()
	if err != nil {
		return 0, err
	}
	size := info.Size()
	if size == 0 {
		return size, nil
	}
	// A legacy log can be write-only. Open for reading after chmod
	// and check that the reader points at the writer's file.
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
		return 0, errors.New("log changed during open")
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

// ArchivePage identifies the store used for this page, including empty results.
// Dropped counts failed writes for that archive session, before any filters.
// Partial means a file was unavailable when pinning this particular snapshot.
type ArchivePage struct {
	Entries         []Entry // Always non-nil on success, including empty or out-of-range pages.
	Total, Capacity int
	Source          string
	Dropped         int64
	Partial         bool
	Positions       []string
}

// QueryArchivePageWithPositions reads a filtered page from the rotating JSONL
// archive, or from the live ring when archiving is disabled. Optional positions
// on shallow pages of the open writer are opaque hints, never query parameters.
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
	if pageSize <= 0 {
		pageSize = 100
	}
	start := archivePageOffset(max(1, page), pageSize)
	end := start + min(pageSize, math.MaxInt-start)
	asc := strings.ToLower(strings.TrimSpace(order)) == "asc"
	filter := archiveFilter{newEntryFilter(level, search, category, requestID, model, accountID), asc}
	var writerSeed archiveIndex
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
			writerSeed = cachedArchiveIndex(files[writerSlot].info, filter)
		}
	}
	std.archiveMu.RUnlock()

	if dir == "" {
		entries, cursor := querySnapshot(filter.entryFilter, 0, asc)
		total := len(entries) // Count all matches before paging, not the ring size.
		if start > 0 || end < total {
			entries = slices.Clone(entries[min(start, total):min(end, total)])
		}
		return ArchivePage{Entries: detachMetadata(entries), Total: total, Capacity: cursor.Capacity, Source: "memory"}, nil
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
		if f.info.Size() == 0 {
			continue // No rows or position markers in this pinned snapshot.
		}
		var seed *archiveIndex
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
		if err := ctx.Err(); err != nil {
			return err
		}
		if len(longLine) != 0 {
			line = append(longLine, line...)
			longLine = line[:0]
		}
		if len(line) != 0 {
			fn(line, offset)
			offset += int64(len(line))
		}
		if err != nil {
			if errors.Is(err, io.EOF) {
				return ctx.Err()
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
	minRank                                                      int32
	asciiRequired                                                uint32
	search, category, categoryExact, requestID, model, accountID string
	hasModel                                                     bool
}

// A lowercase ASCII letter must have an ASCII source byte, except where
// Unicode maps another rune to that letter (e.g. İ → i or K → k). Derive
// these exceptions from Go's casing table, not from a fixed Unicode version.
var nonASCIILowercaseLetters = func() (mask uint32) {
	for _, r := range unicode.CaseRanges {
		for c := max(r.Lo, utf8.RuneSelf); c <= r.Hi; c++ {
			if lower := unicode.ToLower(rune(c)); lower >= 'a' && lower <= 'z' {
				mask |= 1 << (lower - 'a')
			}
		}
	}
	return
}()

func newEntryFilter(level, search, category, requestID, model, accountID string) entryFilter {
	f := entryFilter{
		minRank: parseRank(level, true), search: strings.ToLower(strings.TrimSpace(search)),
		requestID: requestID, model: strings.TrimPrefix(model, "models/"), hasModel: model != "", accountID: accountID,
	}
	for i := range len(f.search) {
		if c := f.search[i]; c >= 'a' && c <= 'z' {
			f.asciiRequired |= 1 << (c - 'a')
		}
	}
	f.asciiRequired &^= nonASCIILowercaseLetters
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
	// A missing required letter rules out a lowercase substring before the
	// expensive conversion. IndexByte is SIMD-accelerated on common hosts.
	for required := f.asciiRequired; required != 0; required &= required - 1 {
		c := byte('a' + bits.TrailingZeros32(required))
		if strings.IndexByte(text, c) < 0 && strings.IndexByte(text, c-'a'+'A') < 0 {
			return false
		}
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
	return f.containsLower([]byte(text), i)
}

// Reuse the same scratch space for raw archive lines and decoded fields.
// Bytes before start are already lowercase and valid UTF-8.
func (f *entryMatcher) containsLower(line []byte, start int) bool {
	lower := slices.Grow(f.lower[:0], len(line))
	lower = append(lower, line[:start]...)
	for i := start; i < len(line); {
		if c := line[i]; c < utf8.RuneSelf {
			if 'A' <= c && c <= 'Z' {
				c += 'a' - 'A'
			}
			lower = append(lower, c)
			i++
		} else {
			r, n := utf8.DecodeRune(line[i:])
			lower = utf8.AppendRune(lower, unicode.ToLower(r))
			i += n
		}
	}
	f.lower = lower
	return bytes.Contains(lower, []byte(f.search))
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
	return std.ringID, std.seq, len(std.ring), cap(std.ring)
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
	return RingCursor{ID: l.ringID, Seq: l.seq, Size: len(l.ring), Capacity: cap(l.ring), ClearedThrough: l.clearedThrough}
}

// RecentSnapshot supplies the live view. Its total is the ring size, not a
// match count, so a limited query may stop at the last row it needs.
func RecentSnapshot(level string, limit int, search, order, category, requestID, model, accountID string) ([]Entry, RingCursor) {
	filter := newEntryFilter(level, search, category, requestID, model, accountID)
	entries, cursor := querySnapshot(filter, limit, strings.ToLower(strings.TrimSpace(order)) == "asc")
	return detachMetadata(entries), cursor
}

func querySnapshot(filter entryFilter, limit int, asc bool) ([]Entry, RingCursor) {
	std.mu.Lock()
	cursor := std.cursorLocked()
	if limit <= 0 || limit > cursor.Size {
		limit = cursor.Size
	}
	var out []Entry
	switch {
	case filter.all():
		out = std.snapshotFromLocked(cursor.Size - limit)
		std.mu.Unlock()
	case filter.search == "" && limit < cursor.Size:
		// Cheap bounded queries need not copy the whole ring.
		out = recentMatches(std.ring, std.head, make([]Entry, limit), filter, !asc)
		std.mu.Unlock()
		return out, cursor
	default:
		// Keep text search outside the writer lock.
		entries := std.snapshotFromLocked(0)
		std.mu.Unlock()
		out = recentMatches(entries, 0, entries[cursor.Size-limit:], filter, false)
		if limit < len(entries) || len(out) == 0 {
			out = slices.Clone(out)
		} else {
			clear(entries[:len(entries)-len(out)]) // Release excluded log data.
		}
	}
	if !asc {
		slices.Reverse(out)
	}
	return out, cursor
}

// Scan newest first. A separate dst can be filled directly in either order.
// When reusing a chronological snapshot's suffix, fill backwards (asc) so
// no copy overwrites an unread row.
func recentMatches(rows []Entry, head int, dst []Entry, filter entryFilter, desc bool) []Entry {
	matcher := entryMatcher{entryFilter: filter}
	n := 0
	i := head
	for range rows {
		if i == 0 {
			i = len(rows)
		}
		i--
		if !matcher.matches(&rows[i]) {
			continue
		}
		j := len(dst) - 1 - n
		if desc {
			j = n
		}
		dst[j] = rows[i]
		n++
		if n == len(dst) {
			break
		}
	}
	if desc {
		return dst[:n]
	}
	return dst[len(dst)-n:]
}

// QuerySinceSeq returns matching entries in ascending order and the cursor of
// the same snapshot, including any clear that affected those entries.
func QuerySinceSeq(afterSeq int64, level, search, category, requestID, model, accountID string) ([]Entry, RingCursor) {
	std.mu.Lock()
	cursor := std.cursorLocked()
	entries := std.snapshotSinceLocked(afterSeq)
	std.mu.Unlock()

	// Idle streams still need the unfiltered cursor (including clears), but
	// needn't normalize a potentially large search string every half second.
	if len(entries) == 0 {
		return nil, cursor
	}
	matcher := entryMatcher{entryFilter: newEntryFilter(level, search, category, requestID, model, accountID)}
	if !matcher.all() {
		entries = slices.DeleteFunc(entries, func(e Entry) bool { return !matcher.matches(&e) })
	}
	if len(entries) == 0 {
		return nil, cursor
	}
	return detachMetadata(entries), cursor
}

// Snapshot row storage is already private. Detach only metadata on the
// selected rows, after filtering and outside the ring lock.
func detachMetadata(entries []Entry) []Entry {
	for i := range entries {
		entries[i].SigMeta = jsonfields.CloneMap(entries[i].SigMeta)
	}
	return entries[:len(entries):len(entries)]
}

// Clear removes all entries.
func Clear() {
	ClearWithCursor()
}

// ClearWithCursor removes all entries and captures the resulting ring state.
func ClearWithCursor() (int, RingCursor) {
	std.mu.Lock()
	removed := len(std.ring)
	clear(std.ring)
	std.ring = std.ring[:0]
	std.head = 0
	std.clearedThrough = std.seq
	cursor := std.cursorLocked()
	std.mu.Unlock()
	return removed, cursor
}

// StartFileLogging opens a rotating log file with 0600 permissions, closing any previously open handle.
func StartFileLogging(dir string) error {
	root, err := openLogDir(dir)
	if root == nil {
		return err
	}
	defer root.Close()
	std.fileMu.Lock()
	defer std.fileMu.Unlock()
	f, size, err := openPrivateLog(root, fileLogName)
	if err != nil {
		return err
	}
	if std.file != nil {
		_ = std.file.Close()
	}
	std.file = f
	std.fileSize = size
	return nil
}

// StopFileLogging closes the log file.
func StopFileLogging() {
	std.fileMu.Lock()
	f := std.file
	std.file = nil
	std.fileSize = 0
	std.fileMu.Unlock()
	if f != nil {
		_ = f.Close()
	}
}
