// Package upstreamdump persists sanitized snapshots of the actual upstream
// HTTP exchanges (URL, ordered wire headers, wire body, response sample and
// response headers), a port of the Python infrastructure/utils/upstream_dump
// module.
//
// GenerateContent snapshots are kept for both successes (ring-pruned by
// logging.upstream_snapshot_keep) and failures; auxiliary RPCs only on
// failure and never over an existing snapshot. Credential values in headers
// and the wire proof and session token are redacted before persistence.
package upstreamdump

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"aistudioapi/internal/jsonfields"
	"aistudioapi/internal/logging"
	"aistudioapi/internal/wire"
)

const (
	maxBodyParse  = 256 * 1024
	SampleBytes   = 64 << 10
	previewBytes  = 4 << 20
	modelRPCName  = "GenerateContent"
	maxTotalBytes = 256 << 20
	maxFiles      = 2000
	maxAgeDays    = 7
)

var sensitiveHeaders = map[string]bool{
	"authorization": true, "cookie": true, "x-goog-api-key": true,
	"proxy-authorization": true, "set-cookie": true, "x-api-key": true,
}

// IsValidRequestID validates that requestID is a safe single path token without traversal.
func IsValidRequestID(id string) bool {
	if len(id) == 0 || len(id) > 128 || !asciiAlphanumeric(id[0]) {
		return false
	}
	for i := 1; i < len(id); i++ {
		c := id[i]
		if !asciiAlphanumeric(c) && c != '-' && c != '_' {
			return false
		}
	}
	return true
}

func asciiAlphanumeric(c byte) bool {
	return c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z' || c >= '0' && c <= '9'
}

// Dir is the process-wide snapshot directory (empty disables persistence).
var (
	dirMu         sync.Mutex
	dumpDir       string
	inventoryMu   sync.Mutex
	successEpoch  atomic.Uint64
	errorEpoch    atomic.Uint64
	cfgMaxBytes   = 1 << 20
	cfgMaxFiles   = maxFiles
	cfgMaxAgeDays = maxAgeDays
	cfgMaxTotalB  = int64(maxTotalBytes)
)

// Configure sets the runtime retention limits sourced from config.Settings.
func Configure(dumpMaxBytes, dumpMaxFiles, dumpMaxAgeDays, dumpMaxTotalBytes int) {
	dirMu.Lock()
	defer dirMu.Unlock()
	if dumpMaxBytes > 0 {
		cfgMaxBytes = dumpMaxBytes
	}
	if dumpMaxFiles > 0 {
		cfgMaxFiles = dumpMaxFiles
	}
	if dumpMaxAgeDays > 0 {
		cfgMaxAgeDays = dumpMaxAgeDays
	}
	if dumpMaxTotalBytes > 0 {
		cfgMaxTotalB = int64(dumpMaxTotalBytes)
	}
}

func currentLimits() (int, int, int, int64) {
	dirMu.Lock()
	defer dirMu.Unlock()
	return cfgMaxBytes, cfgMaxFiles, cfgMaxAgeDays, cfgMaxTotalB
}

// SetDir binds the snapshot directory (created on demand).
func SetDir(dir string) {
	inventoryMu.Lock()
	defer inventoryMu.Unlock()
	dirMu.Lock()
	dumpDir = dir
	dirMu.Unlock()
	successEpoch.Add(1)
	errorEpoch.Add(1)
	if dir != "" {
		_ = os.MkdirAll(dir, 0o700)
	}
}

// Dir returns the bound snapshot directory.
func Dir() string {
	dirMu.Lock()
	defer dirMu.Unlock()
	return dumpDir
}

// Exchange describes one upstream exchange for persistence.
type Exchange struct {
	URL             string
	Method          string
	WireHeaders     [][2]string
	Body            string
	BodyBytes       int
	Status          int
	Failed          bool
	ResponseSample  []byte
	ResponseBytes   int64
	CapturedBody    []byte
	BodyComplete    bool
	CaptureReason   string
	Epoch           uint64
	ResponseHeaders [][2]string
	HTTPVersion     string
	ElapsedMs       float64
	ProxyURL        string
	// ModelExchange marks the model RPC ordinal ("<request>:<n>").
	ModelExchange string
	RequestID     string
	Model         string
	AccountID     string
}

// CaptureEpoch fences queued snapshots across a clear of their result group.
func CaptureEpoch(success bool) uint64 {
	if success {
		return successEpoch.Load() + 1
	}
	return errorEpoch.Load() + 1
}

func sanitizeHeaders(headers [][2]string) []any {
	out := make([]any, 0, len(headers))
	for _, header := range headers {
		name, value := header[0], header[1]
		if sensitiveHeaders[strings.ToLower(strings.TrimSpace(name))] || logging.IsSensitiveKey(name) {
			out = append(out, []any{name, fmt.Sprintf("<redacted len=%d>", len(value))})
			continue
		}
		out = append(out, []any{name, logging.RedactText(value)})
	}
	return out
}

func headersListToMap(raw any) map[string]string {
	out := map[string]string{}
	switch h := raw.(type) {
	case map[string]any:
		for k, v := range h {
			out[k] = fmt.Sprint(v)
		}
	case []any:
		for _, item := range h {
			pair, ok := item.([]any)
			if !ok || len(pair) < 2 {
				continue
			}
			k := fmt.Sprint(pair[0])
			v := fmt.Sprint(pair[1])
			if prev, exists := out[k]; exists {
				out[k] = prev + ", " + v
			} else {
				out[k] = v
			}
		}
	}
	return out
}

// WireBodyLimit is the upper bound for parsing a request into a diagnostic.
const WireBodyLimit = maxBodyParse

func sanitizeWireBody(body string, size int) any {
	if size > WireBodyLimit || size != len(body) {
		return fmt.Sprintf("<wire body omitted len=%d exceeds snapshot limit>", size)
	}
	var arr []any
	dec := json.NewDecoder(strings.NewReader(body))
	dec.UseNumber()
	if err := dec.Decode(&arr); err != nil || !json.Valid([]byte(body)) {
		return fmt.Sprintf("<wire body omitted len=%d invalid JSON>", size)
	}
	for _, slot := range []int{wire.IdxSnapshot, wire.IdxSessionToken} {
		if slot < len(arr) && arr[slot] != nil {
			arr[slot] = "<redacted>"
		}
	}
	encoded, err := json.Marshal(arr)
	if err != nil {
		return nil
	}
	if sanitized := logging.RedactText(string(encoded)); json.Valid([]byte(sanitized)) {
		return json.RawMessage(sanitized)
	}
	return fmt.Sprintf("<wire body omitted len=%d for redaction>", size)
}

// IsModelRPC reports whether the URL is the model generation RPC.
func IsModelRPC(u string) bool {
	return rpcName(u) == modelRPCName
}

func rpcName(u string) string {
	path, _, _ := strings.Cut(u, "?")
	path = strings.TrimRight(path, "/")
	return path[strings.LastIndexByte(path, '/')+1:]
}

// ModelExchangeID derives the exchange id from the request context.
func ModelExchangeID(requestID string, ordinal int) string {
	return fmt.Sprintf("%s:%d", requestID, ordinal)
}

// ShouldSave reports whether an exchange of this status needs persisting.
func ShouldSave(url string, status int, failed bool, keep int) bool {
	if failed || status < 200 || status >= 300 {
		return true
	}
	if !IsModelRPC(url) {
		return false
	}
	return keep > 0
}

// Save persists one exchange and returns its path if retained (empty otherwise).
func Save(ex Exchange, keep int) string {
	if !ShouldSave(ex.URL, ex.Status, ex.Failed, keep) {
		return ""
	}
	requestID := ex.RequestID
	if requestID == "" {
		requestID = fmt.Sprintf("req_bg_%d", time.Now().UnixNano())
	}
	if !IsValidRequestID(requestID) {
		return ""
	}

	success := !ex.Failed && ex.Status >= 200 && ex.Status < 300
	sampleLimit, maxFiles, ageDays, totalLimit := currentLimits()
	sampleSize := min(len(ex.ResponseSample), SampleBytes, sampleLimit)
	if ex.BodyBytes == 0 {
		ex.BodyBytes = len(ex.Body)
	}
	if ex.ResponseBytes == 0 {
		ex.ResponseBytes = int64(len(ex.ResponseSample))
	}
	response := map[string]any{
		"status": ex.Status, "http_version": ex.HTTPVersion,
		"headers":    sanitizeHeaders(ex.ResponseHeaders),
		"body":       logging.RedactText(strings.ToValidUTF8(string(ex.ResponseSample[:sampleSize]), "�")),
		"body_bytes": ex.ResponseBytes, "body_complete": false,
	}
	if ex.CaptureReason != "" {
		response["body_capture_reason"] = ex.CaptureReason
	}
	snapshot := map[string]any{
		"captured_at": time.Now().Format(time.RFC3339), "request_id": requestID,
		"kind": "upstream_exchange", "rpc": rpcName(ex.URL), "success": success,
		"model": ex.Model, "account_id": ex.AccountID, "proxy": proxyHost(ex.ProxyURL),
		"elapsed_ms": round1(ex.ElapsedMs), "response": response,
		"upstream": map[string]any{
			"url": logging.RedactText(ex.URL), "method": ex.Method,
			"headers": sanitizeHeaders(ex.WireHeaders), "body_bytes": ex.BodyBytes,
			"wire_body": sanitizeWireBody(ex.Body, ex.BodyBytes),
		},
	}
	if ex.ModelExchange != "" {
		snapshot["model_exchange"] = ex.ModelExchange
	}

	// Sanitize and redact large captured bodies before taking inventoryMu so
	// concurrent Clear/Save calls are never blocked behind multi-MB regex scans.
	var body string
	if len(ex.CapturedBody) > 0 {
		body = logging.RedactText(strings.ToValidUTF8(string(ex.CapturedBody), "\uFFFD"))
		if int64(base64.StdEncoding.EncodedLen(len(body))) < totalLimit {
			response["body_complete"] = ex.BodyComplete
			response["body_encoding"] = "base64"
		} else {
			body = ""
			response["body_capture_reason"] = "storage_limit"
		}
	}
	header, err := json.Marshal(snapshot)
	if err != nil || len(header) >= previewBytes || int64(len(header)+1) > totalLimit {
		return ""
	}
	const bodyField = ",\n" + responseBodyPrefix
	if body != "" && int64(len(header)+len(bodyField)+base64.StdEncoding.EncodedLen(len(body))+3) > totalLimit {
		body = ""
		response["body_complete"] = false
		delete(response, "body_encoding")
		response["body_capture_reason"] = "storage_limit"
		header, err = json.Marshal(snapshot)
		if err != nil || len(header) >= previewBytes || int64(len(header)+1) > totalLimit {
			return ""
		}
	}

	// All queued writes take this lock once. Retention and clear observe only
	// complete snapshots, and concurrent attempts cannot both pass the cap.
	inventoryMu.Lock()
	defer inventoryMu.Unlock()
	if ex.Epoch != 0 && ex.Epoch != CaptureEpoch(success) {
		return ""
	}
	dir := Dir()
	if dir == "" {
		return ""
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return ""
	}
	target := filepath.Join(dir, requestID+".upstream.json")
	if success {
		target = filepath.Join(dir, requestID+".upstream.ok.json")
	} else if !IsModelRPC(ex.URL) {
		if _, err := os.Stat(target); err == nil {
			return ""
		}
	}

	file, err := os.CreateTemp(dir, ".upstream-*.tmp")
	if err != nil {
		return ""
	}
	defer os.Remove(file.Name())
	defer file.Close()
	if body == "" {
		_, err = file.Write(append(header, '\n'))
	} else {
		_, err = file.Write(header[:len(header)-1])
		if err == nil {
			_, err = io.WriteString(file, bodyField)
		}
		if err == nil {
			enc := base64.NewEncoder(base64.StdEncoding, file)
			_, err = io.Copy(enc, strings.NewReader(body))
			closeErr := enc.Close()
			if err == nil {
				err = closeErr
			}
		}
		if err == nil {
			_, err = io.WriteString(file, "\"}\n")
		}
	}
	if err != nil || file.Close() != nil || os.Rename(file.Name(), target) != nil {
		return ""
	}
	pruneSnapshots(dir, keep, maxFiles, ageDays, totalLimit)
	if _, err := os.Stat(target); err != nil {
		return ""
	}
	return target
}

func proxyHost(proxyURL string) any {
	if proxyURL == "" {
		return nil
	}
	u, err := url.Parse(proxyURL)
	if err != nil {
		return nil
	}
	if host := u.Hostname(); host != "" {
		return u.Host
	}
	return nil
}

func round1(v float64) any {
	if v == 0 {
		return nil
	}
	return float64(int(v*10)) / 10
}

const (
	responseBodyPrefix = "\"response_body_base64\":\""
	successSuffix      = ".upstream.ok.json"
	errorSuffix        = ".upstream.json"
)

// snapshotEntries visits both kinds in one directory pass. Retention orders
// files by time, so sorting directory entries by name would duplicate work.
func snapshotEntries(dir string, visit func(os.DirEntry, bool)) {
	if dir == "" {
		return
	}
	f, err := os.Open(dir)
	if err != nil {
		return
	}
	defer f.Close()
	entries, err := f.ReadDir(-1)
	if err != nil {
		return
	}
	for _, entry := range entries {
		if success, ok := snapshotKind(entry); ok {
			visit(entry, success)
		}
	}
}

func snapshotKind(entry os.DirEntry) (success, valid bool) {
	if kind := entry.Type(); !kind.IsRegular() && kind&os.ModeSymlink == 0 {
		return false, false
	}
	id, ok := strings.CutSuffix(entry.Name(), successSuffix)
	if ok {
		return true, IsValidRequestID(id)
	}
	id, ok = strings.CutSuffix(entry.Name(), errorSuffix)
	return false, ok && IsValidRequestID(id)
}

// For symlink entries, resolve metadata within the same root as downloads.
// Ordinary files can reuse the information from directory enumeration.
func snapshotInfo(dir string, entry os.DirEntry) (os.FileInfo, error) {
	if entry.Type()&os.ModeSymlink != 0 {
		root, err := os.OpenRoot(dir)
		if err != nil {
			return nil, err
		}
		defer root.Close()
		return root.Stat(entry.Name())
	}
	return entry.Info()
}

type snapshotTier struct {
	files []os.FileInfo
	bytes int64
}

func (t *snapshotTier) add(info os.FileInfo) {
	t.files = append(t.files, info)
	t.bytes += info.Size()
}

func (t snapshotTier) prune(dir string, countLimit int, byteLimit int64) int64 {
	if len(t.files) <= countLimit && t.bytes <= byteLimit {
		return byteLimit - t.bytes
	}
	slices.SortFunc(t.files, func(a, b os.FileInfo) int {
		if cmp := b.ModTime().Compare(a.ModTime()); cmp != 0 {
			return cmp
		}
		return strings.Compare(b.Name(), a.Name())
	})
	kept := 0
	for _, info := range t.files {
		if kept < countLimit && info.Size() <= byteLimit {
			kept++
			byteLimit -= info.Size()
		} else {
			_ = os.Remove(filepath.Join(dir, info.Name()))
		}
	}
	return byteLimit
}

func pruneSnapshots(dir string, keep, maxErrors, ageDays int, totalLimit int64) {
	var successes, failures snapshotTier
	cutoff := time.Now().AddDate(0, 0, -ageDays)
	snapshotEntries(dir, func(entry os.DirEntry, success bool) {
		info, err := snapshotInfo(dir, entry)
		if err != nil || !info.Mode().IsRegular() {
			return
		}
		if success {
			successes.add(info)
		} else if info.ModTime().Before(cutoff) {
			_ = os.Remove(filepath.Join(dir, entry.Name()))
		} else {
			failures.add(info)
		}
	})
	// Successes get first claim on the shared byte allowance so an error
	// storm cannot immediately crowd out a newly saved success.
	remaining := successes.prune(dir, keep, totalLimit)
	failures.prune(dir, maxErrors, remaining)
}

// Prune enforces the current retention cap on already-saved snapshots.
func Prune(keep int) {
	inventoryMu.Lock()
	defer inventoryMu.Unlock()
	dir := Dir()
	if dir == "" {
		return
	}
	_, maxFiles, ageDays, totalLimit := currentLimits()
	pruneSnapshots(dir, keep, maxFiles, ageDays, totalLimit)
}

type Inventory struct {
	Bytes   int64 `json:"bytes"`
	Errors  int   `json:"error"`
	Success int   `json:"success"`
}

// Stats scans the current directory without holding the retention lock. It
// is not a point-in-time snapshot: a regular entry removed during the read is
// skipped, but persistent metadata or directory errors fail the whole read.
func Stats(ctx context.Context) (Inventory, error) {
	if err := ctx.Err(); err != nil {
		return Inventory{}, err
	}
	dir := Dir()
	if dir == "" {
		return Inventory{}, nil
	}
	f, err := os.Open(dir)
	if err != nil {
		return Inventory{}, err
	}
	defer f.Close()
	return readInventory(ctx, dir, f.ReadDir)
}

const inventoryBatchSize = 128

func readInventory(ctx context.Context, dir string, readDir func(int) ([]os.DirEntry, error)) (Inventory, error) {
	var inventory Inventory
	for {
		if err := ctx.Err(); err != nil {
			return Inventory{}, err
		}
		entries, readErr := readDir(inventoryBatchSize)
		if readErr != nil && readErr != io.EOF {
			return Inventory{}, readErr
		}
		for _, entry := range entries {
			if err := ctx.Err(); err != nil {
				return Inventory{}, err
			}
			success, ok := snapshotKind(entry)
			if !ok {
				continue
			}
			info, err := snapshotInfo(dir, entry)
			if err != nil {
				// A concurrent prune may remove an enumerated file.
				// A dangling symlink is not evidence of that race.
				if entry.Type()&os.ModeSymlink == 0 && os.IsNotExist(err) {
					continue
				}
				return Inventory{}, err
			}
			if !info.Mode().IsRegular() {
				continue
			}
			if success {
				inventory.Success++
			} else {
				inventory.Errors++
			}
			inventory.Bytes += info.Size()
		}
		if readErr == io.EOF {
			if err := ctx.Err(); err != nil {
				return Inventory{}, err
			}
			return inventory, nil
		}
	}
}

// Clear removes snapshots; scope=success keeps the error scenes.
func Clear(scope string) map[string]int {
	inventoryMu.Lock()
	defer inventoryMu.Unlock()
	successEpoch.Add(1)
	if scope != "success" {
		errorEpoch.Add(1)
	}
	removed := map[string]int{"success": 0, "error": 0}
	dir := Dir()
	snapshotEntries(dir, func(entry os.DirEntry, success bool) {
		if !success && scope == "success" {
			return
		}
		if err := os.Remove(filepath.Join(dir, entry.Name())); err == nil {
			if success {
				removed["success"]++
			} else {
				removed["error"]++
			}
		}
	})
	return removed
}

// Leave one field as JSON so the already sanitized wire body can be
// forwarded without building a second tree or rounding integers to float64.
func previewFields(data []byte, keep string) map[string]any {
	fields := jsonfields.Parse(data)
	if fields == nil {
		return nil
	}
	out := make(map[string]any, len(fields))
	for name, field := range fields {
		var value any
		if name == keep {
			value = field
		} else if json.Unmarshal(field, &value) != nil {
			return nil
		}
		out[name] = value
	}
	return out
}

// ReadPreview loads the bounded metadata of a snapshot for the detail drawer.
func ReadPreview(requestID string) (map[string]any, bool) {
	file, err := OpenFile(requestID)
	if err != nil {
		return nil, false
	}
	defer file.Close()
	// A generated extended snapshot has a comma-terminated metadata line
	// followed by the declared Base64 body field. Never mistake an arbitrary
	// prefix of malformed JSON (or a legacy pretty-printed object) for it.
	r := bufio.NewReader(io.LimitReader(file, int64(previewBytes+1+len(responseBodyPrefix))))
	header, _ := r.ReadBytes('\n')
	if len(header) > previewBytes {
		return nil, false
	}
	header = bytes.TrimRight(header, "\r\n")
	var snapshot map[string]any
	if bytes.HasPrefix(header, []byte("{")) && bytes.HasSuffix(header, []byte(",")) {
		if next, _ := r.Peek(len(responseBodyPrefix)); string(next) == responseBodyPrefix {
			header[len(header)-1] = '}'
			candidate := previewFields(header, "upstream")
			if resp, _ := candidate["response"].(map[string]any); resp["body_encoding"] == "base64" {
				snapshot = candidate
			}
		}
	} else if _, err := r.Peek(1); err == io.EOF {
		snapshot = previewFields(header, "upstream")
	}
	if snapshot == nil {
		if _, err := file.Seek(0, io.SeekStart); err != nil {
			return nil, false
		}
		data, err := io.ReadAll(io.LimitReader(file, previewBytes+1))
		if err != nil || len(data) > previewBytes {
			return nil, false
		}
		snapshot = previewFields(data, "upstream")
		if snapshot == nil {
			return nil, false
		}
	}
	delete(snapshot, "response_body_base64")
	snapshot["available"] = true
	if raw, ok := snapshot["upstream"].(json.RawMessage); ok && raw[0] == '{' {
		up := previewFields(raw, "wire_body")
		if up == nil {
			return nil, false
		}
		up["headers"] = headersListToMap(up["headers"])
		snapshot["upstream"] = up
	}
	if resp, ok := snapshot["response"].(map[string]any); ok {
		resp["headers"] = headersListToMap(resp["headers"])
	}
	return snapshot, true
}

// OpenFile opens a snapshot for a bounded-memory download.
func OpenFile(requestID string) (*os.File, error) {
	if !IsValidRequestID(requestID) {
		return nil, os.ErrNotExist
	}
	dir := Dir()
	if dir == "" {
		return nil, os.ErrNotExist
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	for _, name := range []string{requestID + successSuffix, requestID + errorSuffix} {
		// Reject directories, named pipes and devices before opening them:
		// opening a pipe for reading can block indefinitely before Stat.
		if info, err := root.Stat(name); err != nil || !info.Mode().IsRegular() {
			continue
		}
		file, err := root.Open(name)
		if err != nil {
			continue
		}
		if info, err := file.Stat(); err == nil && info.Mode().IsRegular() {
			return file, nil
		}
		_ = file.Close()
	}
	return nil, os.ErrNotExist
}
