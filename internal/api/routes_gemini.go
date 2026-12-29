package api

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"io"
	"maps"
	"net/http"
	"net/url"
	"regexp"
	"runtime/debug"
	"strconv"
	"strings"
	"sync"
	"time"

	"aistudioapi/internal/application"
	"aistudioapi/internal/domain"
	"aistudioapi/internal/logging"
	"aistudioapi/internal/requestctx"

	"github.com/dchest/blake2s"
)

func (s *Server) handleGemini(w http.ResponseWriter, r *http.Request) {
	path := r.URL.Path
	// Model actions may also live under /v1beta/models/{model}:action —
	// the standard Gemini client path — so check the action suffix first.
	if strings.Contains(path, ":") {
		s.handleGeminiAction(w, r)
		return
	}
	if path == "/v1beta/models" || strings.HasPrefix(path, "/v1beta/models/") {
		s.handleGeminiModels(w, r)
		return
	}
	s.writeError(w, http.StatusNotFound, "Not found", "NOT_FOUND")
}

// handleGeminiAction dispatches :generateContent / :streamGenerateContent /
// :countTokens requests.
func (s *Server) handleGeminiAction(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		s.writeError(w, 405, "Method not allowed", "INVALID_ARGUMENT")
		return
	}
	modelPath, action := splitGeminiAction(r.URL.Path)
	if modelPath == "" {
		s.writeError(w, 404, "Not found", "NOT_FOUND")
		return
	}
	switch action {
	case "generateContent":
		s.handleGenerateContent(w, r, modelPath, false)
	case "streamGenerateContent":
		s.handleGenerateContent(w, r, modelPath, true)
	case "countTokens":
		s.handleCountTokens(w, r, modelPath)
	default:
		s.writeError(w, 404, "Unknown action", "NOT_FOUND")
	}
}

func splitGeminiAction(path string) (string, string) {
	path = strings.TrimPrefix(path, "/v1beta/")
	for _, action := range []string{"generateContent", "streamGenerateContent", "countTokens"} {
		if strings.HasSuffix(path, ":"+action) {
			return strings.TrimSuffix(path, ":"+action), action
		}
	}
	return path, ""
}

func isMediaModelInfo(info map[string]any) bool {
	img, _ := info["is_image_model"].(bool)
	vid, _ := info["is_video_model"].(bool)
	aud, _ := info["is_audio_model"].(bool)
	return img || vid || aud
}

func (s *Server) listModelsWithVariants() []map[string]any {
	rows, _ := s.listedModelRows()
	return rows
}

// Keep the base/variant boundary: a real catalog model can itself end in "-at".
func (s *Server) listedModelRows() ([]map[string]any, int) {
	base := s.Discovery.ListModelsResponse()
	atCfg := application.AntiTruncationSettings()
	if !atCfg.Variants || len(atCfg.Models) == 0 {
		return base, len(base)
	}
	variantSet := map[string]bool{}
	for _, m := range atCfg.Models {
		variantSet[strings.ToLower(m)] = true
	}
	out := make([]map[string]any, 0, len(base)+len(atCfg.Models)*2)
	out = append(out, base...)
	for _, m := range base {
		rawName := strings.TrimPrefix(stringValue(m["name"]), "models/")
		if !variantSet[strings.ToLower(rawName)] {
			continue
		}
		if isMediaModelInfo(s.Discovery.GetCachedModelInfo(rawName)) {
			continue
		}
		out = append(out, variantMetadata(m, rawName, false), variantMetadata(m, rawName, true))
	}
	return out, len(base)
}

func variantMetadata(base map[string]any, rawName string, buffered bool) map[string]any {
	out := maps.Clone(base)
	suffix, label, detail := application.StreamVariantSuffix, "（流式抗截断）", "（抗截断传输：流式增量还原）"
	if buffered {
		suffix, label, detail = application.BufferVariantSuffix, "（非流式抗截断）", "（抗截断传输：缓冲上游，整体还原后单条下发；请求侧亦接受 [防截断] 后缀别名）"
	}
	out["name"] = "models/" + rawName + suffix
	out["displayName"] = stringValue(base["displayName"]) + label
	out["description"] = stringValue(base["description"]) + detail
	return out
}

func (s *Server) getModelWithVariants(id string) (map[string]any, bool) {
	if model, ok := s.Discovery.GetModel(id); ok {
		return model, true
	}
	variant, ok := application.ResolveModelVariant(id)
	if !ok || !variant.AntiTruncation {
		return nil, false
	}
	info := s.Discovery.GetCachedModelInfo(variant.ModelPath)
	if isMediaModelInfo(info) {
		return nil, false
	}
	base, ok := s.Discovery.GetModel(variant.ModelPath)
	if !ok {
		return nil, false
	}
	name := stringValue(info["id"])
	if name == "" {
		name = stringValue(base["name"])
	}
	return variantMetadata(base, strings.TrimPrefix(name, "models/"), variant.Buffered), true
}

var structuredPageTokenPattern = regexp.MustCompile(`^v1\.([1-9][0-9]{0,3})\.([1-9][0-9]{0,18})\.([0-9a-f]{32})$`)

func writeCatalogIdentity(h hash.Hash, kind byte, name string) {
	var prefix [9]byte
	prefix[0] = kind
	binary.BigEndian.PutUint64(prefix[1:], uint64(len(name)))
	h.Write(prefix[:])
	h.Write([]byte(name))
}

func catalogFingerprint(models []map[string]any, baseCount int) string {
	// Match hashlib.blake2s(digest_size=16), not a truncated 256-bit digest.
	h, _ := blake2s.New(&blake2s.Config{Size: 16}) // constant valid config
	for i, m := range models {
		name := strings.TrimPrefix(stringValue(m["name"]), "models/")
		kind := byte('B')
		if i >= baseCount {
			if base, ok := strings.CutSuffix(name, application.StreamVariantSuffix); ok {
				kind, name = 'S', base
			} else if base, ok := strings.CutSuffix(name, application.BufferVariantSuffix); ok {
				kind, name = 'N', base
			}
		}
		writeCatalogIdentity(h, kind, name)
	}
	return hex.EncodeToString(h.Sum(nil))
}

// Accept structured cursors issued by the pre-parity Go server on their
// original catalog. Never issue new cursors using this legacy encoding.
func legacyCatalogFingerprint(models []map[string]any) string {
	h := sha256.New()
	for _, m := range models {
		name := strings.TrimPrefix(stringValue(m["name"]), "models/")
		kind := byte('B')
		if strings.HasSuffix(name, application.BufferVariantSuffix) {
			kind = 'N'
		} else if strings.HasSuffix(name, application.StreamVariantSuffix) {
			kind = 'S'
		}
		writeCatalogIdentity(h, kind, name)
	}
	return hex.EncodeToString(h.Sum(nil)[:16])
}

// A zero size requests an unlimited page; positive sizes saturate at 1000.
// Accumulating into a capped integer also handles arbitrarily many leading zeros.
func modelPageSize(raw string) (int, bool) {
	if raw == "" {
		return 0, false
	}
	n := 0
	for i := 0; i < len(raw); i++ {
		b := raw[i]
		if b < '0' || b > '9' {
			return 0, false
		}
		n = min(1000, n*10+int(b-'0'))
	}
	return n, true
}

func (s *Server) handleGeminiModels(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		s.writeError(w, 405, "Method not allowed", "INVALID_ARGUMENT")
		return
	}
	rest := strings.TrimPrefix(r.URL.Path, "/v1beta/models")
	rest = strings.TrimPrefix(rest, "/")
	if rest == "" {
		q, err := url.ParseQuery(r.URL.RawQuery)
		if err != nil {
			s.writeError(w, http.StatusBadRequest, "Invalid model catalog query", "INVALID_ARGUMENT")
			return
		}
		rawRefresh := strings.ToLower(strings.TrimSpace(q.Get("force_refresh")))
		if rawRefresh == "true" || rawRefresh == "1" {
			if !s.isManagementSession(r) {
				s.writeError(w, 403, "force_refresh requires management privileges", "PERMISSION_DENIED")
				return
			}
			if s.Discovery != nil {
				s.Discovery.InvalidateCache()
				s.Discovery.Refresh(r.Context())
			}
			// A management refresh returns a fresh, complete snapshot.
			s.writeJSON(w, 200, map[string]any{"models": s.listModelsWithVariants()})
			return
		}
		models, baseCount := s.listedModelRows()
		pageSize := 0
		if q.Has("pageSize") {
			var ok bool
			pageSize, ok = modelPageSize(q.Get("pageSize"))
			if !ok {
				s.writeError(w, 400, "pageSize must be a nonnegative integer", "INVALID_ARGUMENT")
				return
			}
		}
		offset := 0
		expectedFP := ""
		// New clients always receive a catalog-scoped cursor. Clients already
		// walking an older numeric cursor may finish that same legacy walk.
		structured := true
		if rawTok := q.Get("pageToken"); rawTok != "" {
			if m := structuredPageTokenPattern.FindStringSubmatch(rawTok); m != nil {
				tokSize, _ := strconv.Atoi(m[1])
				tokOffset, err := strconv.Atoi(m[2])
				if err != nil || tokSize != pageSize || pageSize == 0 || tokOffset%pageSize != 0 {
					s.writeError(w, 400, "Invalid pageToken or mismatched pageSize", "INVALID_ARGUMENT")
					return
				}
				offset = tokOffset
				expectedFP = m[3]
			} else {
				n, err := strconv.Atoi(rawTok)
				if err != nil || n < 0 {
					s.writeError(w, 400, "invalid pageToken", "INVALID_ARGUMENT")
					return
				}
				offset = n
				structured = false
			}
			if offset >= len(models) && (offset != 0 || expectedFP != "") {
				s.writeError(w, 400, "Catalog or pageToken changed; restart pagination", "INVALID_ARGUMENT")
				return
			}
		}
		fp := ""
		if expectedFP != "" || structured && pageSize > 0 && pageSize < len(models)-offset {
			fp = catalogFingerprint(models, baseCount)
			if expectedFP != "" && expectedFP != fp && expectedFP != legacyCatalogFingerprint(models) {
				s.writeError(w, 400, "Catalog or pageToken changed; restart pagination", "INVALID_ARGUMENT")
				return
			}
		}
		resp := map[string]any{}
		if pageSize > 0 {
			end := offset + min(pageSize, len(models)-offset)
			resp["models"] = models[offset:end]
			if end < len(models) {
				if structured {
					resp["nextPageToken"] = fmt.Sprintf("v1.%d.%d.%s", pageSize, end, fp)
				} else {
					resp["nextPageToken"] = strconv.Itoa(end)
				}
			}
		} else {
			resp["models"] = models[offset:]
		}
		s.writeJSON(w, 200, resp)
		return
	}
	model, ok := s.getModelWithVariants(rest)
	if !ok {
		s.writeError(w, 404, "Model not found", "NOT_FOUND")
		return
	}
	s.writeJSON(w, 200, model)
}

func (s *Server) parseGeminiBody(w http.ResponseWriter, r *http.Request, modelPath string) *application.GeminiRequest {
	body, err := readBody(r)
	if err != nil {
		if errors.Is(err, ErrBodyTooLarge) {
			s.writeError(w, 413, "Request body exceeds configured limit", "INVALID_ARGUMENT")
			return nil
		}
		s.writeError(w, 400, "Unable to read request body", "INVALID_ARGUMENT")
		return nil
	}
	req, err := application.ParseGeminiRequest(modelPath, body)
	if err != nil {
		s.writeError(w, 400, err.Error(), "INVALID_ARGUMENT")
		return nil
	}
	req.MigrateHistory = true
	requestctx.RecordRequestedParameters(r.Context(), req.Raw)
	return req
}

func (s *Server) handleGenerateContent(w http.ResponseWriter, r *http.Request, modelPath string, stream bool) {
	req := s.parseGeminiBody(w, r, modelPath)
	if req == nil {
		rejectResume(r.Context())
		return
	}
	activateResume(r.Context())
	anti := parseAntiTruncationHeader(r)
	r = s.maybeAttachCacheReplay(r, "gemini", modelPath, stream, req.Raw, anti, nil)
	if stream {
		s.serveModelStream(w, r, req, anti, req.Model, false)
		return
	}
	s.serveUnary(w, r, func(ctx context.Context) (map[string]any, error) {
		return s.Service.GenerateContent(ctx, req.Model, req, anti)
	}, func(resp map[string]any) any {
		return application.NativeResponse(r.Context(), resp)
	})
}

var nativeNodeRuntime = regexp.MustCompile(`^gl-node/v[0-9]+\.[0-9]+\.[0-9]+(?:[-+].+)?$`)

func needsNativeSDKTerminal(r *http.Request) bool {
	for _, header := range []string{"X-Goog-Api-Client", "User-Agent"} {
		for _, value := range r.Header.Values(header) {
			var sdk, runtime bool
			for _, label := range strings.Fields(strings.ToLower(value)) {
				sdk = sdk || strings.HasPrefix(label, "google-genai-sdk/")
				runtime = runtime || strings.HasPrefix(label, "gl-python/") || label == "gl-node/web" || nativeNodeRuntime.MatchString(label)
			}
			if sdk && runtime {
				return true
			}
		}
	}
	return false
}

func parseAntiTruncationHeader(r *http.Request) *bool {
	raw := strings.ToLower(strings.TrimSpace(r.Header.Get("x-anti-truncation")))
	if raw == "" {
		return nil
	}
	switch raw {
	case "1", "true", "yes", "on", "y", "t":
		v := true
		return &v
	case "0", "false", "no", "off", "n", "f":
		v := false
		return &v
	}
	return nil
}

func (s *Server) heartbeatInterval() time.Duration {
	if s.Settings != nil {
		if duration := time.Duration(s.Settings.StreamHeartbeatInterval * float64(time.Second)); duration > 0 {
			return duration
		}
	}
	return 15 * time.Second
}

func (s *Server) streamSendTimeout() time.Duration {
	if s.Settings != nil {
		return time.Duration(s.Settings.StreamSendTimeout * float64(time.Second))
	}
	return 0
}

type sseWriter struct {
	// Encoding uses separate scratch space and a lock so a heartbeat can
	// still write while a large event is being serialized.
	eventMu    sync.Mutex
	frame      bytes.Buffer
	lineWriter sseJSONLine

	mu              sync.Mutex
	w               http.ResponseWriter
	sendTimeout     time.Duration
	managedDeadline func(bool) error // Replaces sendTimeout for shutdown-aware log streams.
	closed          bool
}

func (sw *sseWriter) applyDeadlineLocked() {
	if sw.sendTimeout <= 0 {
		return
	}
	_ = http.NewResponseController(sw.w).SetWriteDeadline(time.Now().Add(sw.sendTimeout))
}

func (sw *sseWriter) write(data string) error {
	return sw.writeBytes([]byte(data))
}

func (sw *sseWriter) writeBytes(data []byte) error {
	return sw.writeFrame(unknownSSEFrame, data)
}

// A resumable event must be a single immutable record. A direct write
// may use multiple slices without joining them into another copy.
func (sw *sseWriter) writeFrame(kind sseFrameKind, parts ...[]byte) error {
	sw.mu.Lock()
	defer sw.mu.Unlock()
	if sw.closed {
		return errors.New("stream closed")
	}
	if sw.managedDeadline != nil {
		if err := sw.managedDeadline(true); err != nil {
			return err
		}
	} else {
		sw.applyDeadlineLocked()
	}
	for _, data := range parts {
		if len(data) == 0 {
			continue
		}
		var n int
		var err error
		if resume, ok := sw.w.(*resumeWriter); ok && kind != unknownSSEFrame {
			n, err = resume.writeFrame(data, kind)
		} else {
			n, err = sw.w.Write(data)
		}
		if err == nil && n != len(data) {
			err = io.ErrShortWrite
		}
		if err != nil {
			sw.closed = true
			return err
		}
	}
	return sw.flushLocked()
}

func (sw *sseWriter) flushLocked() error {
	controller := http.NewResponseController(sw.w)
	err := controller.Flush()
	if err != nil && !errors.Is(err, http.ErrNotSupported) {
		sw.closed = true
		return err
	}
	// An armed deadline also fires during an idle HTTP/2 stream. Only
	// the write and its flush are timed, not the wait for the next frame.
	if sw.managedDeadline != nil {
		return sw.managedDeadline(false)
	}
	if sw.sendTimeout > 0 {
		_ = controller.SetWriteDeadline(time.Time{})
	}
	return nil
}

func (sw *sseWriter) event(name string, data any) error {
	return sw.eventWithKind(name, data, unknownSSEFrame)
}

// Reuse ordinary event buffers, but don't pin a large single event for the
// lifetime of a stream (or long-lived dashboard log connection).
const maxRetainedSSEFrame = 16 << 10

func (sw *sseWriter) eventWithKind(name string, data any, kind sseFrameKind) error {
	sw.eventMu.Lock()
	defer sw.eventMu.Unlock()

	frame := &sw.frame
	frame.Reset()
	defer func() {
		if frame.Cap() > maxRetainedSSEFrame {
			*frame = bytes.Buffer{}
		}
	}()
	if name != "" {
		frame.WriteString("event: ")
		frame.WriteString(name)
		frame.WriteByte('\n')
	}
	frame.WriteString("data: ")
	sw.lineWriter = sseJSONLine{sw, kind}
	enc := json.NewEncoder(&sw.lineWriter)
	enc.SetEscapeHTML(false)
	return enc.Encode(data)
}

// json.Encoder supplies an entire JSON line in one Write. Keep one flush
// and deadline per event, with no heartbeat between the three pieces.
type sseJSONLine struct {
	stream *sseWriter
	kind   sseFrameKind
}

func (e *sseJSONLine) Write(line []byte) (int, error) {
	sw := e.stream
	frame := &sw.frame
	size := frame.Len() + len(line) + 1
	var err error
	if _, replay := sw.w.(*resumeWriter); replay && e.kind != unknownSSEFrame {
		// The journal owns this exact-size record; never reuse it as scratch.
		data := make([]byte, 0, size)
		data = append(data, frame.Bytes()...)
		data = append(data, line...)
		err = sw.writeFrame(e.kind, append(data, '\n'))
	} else if !replay && size > maxRetainedSSEFrame {
		err = sw.writeFrame(e.kind, frame.Bytes(), line, []byte("\n"))
	} else {
		frame.Write(line)
		frame.WriteByte('\n')
		err = sw.writeFrame(e.kind, frame.Bytes())
	}
	if err != nil {
		return 0, err
	}
	return len(line), nil
}

const sseCommentHeartbeat = ": keepalive\n\n"

func modelHeartbeat(protocol string) string {
	switch protocol {
	case "gemini":
		// Native Gemini SDK line readers skip empty lines, but may treat
		// SSE comments as a JSON fragment.
		return "\n\n"
	case "claude":
		return "event: ping\ndata: {\"type\":\"ping\"}\n\n"
	default:
		return sseCommentHeartbeat
	}
}

func startHeartbeat(sw *sseWriter, interval time.Duration, heartbeat string, onFailure func()) func() {
	if interval <= 0 {
		interval = 15 * time.Second
	}
	stop := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer func() {
			if rec := recover(); rec != nil {
				logging.Error("server", "panic in SSE heartbeat goroutine: %v\n%s", rec, debug.Stack())
				if onFailure != nil {
					onFailure()
				}
			}
		}()
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-ticker.C:
				if err := sw.write(heartbeat); err != nil {
					if onFailure != nil {
						onFailure()
					}
					return
				}
			case <-stop:
				return
			}
		}
	}()
	return sync.OnceFunc(func() {
		close(stop)
		<-done
	})
}

func extractFrameError(frame map[string]any) (int, string, string, bool) {
	errObj, ok := frame["error"].(map[string]any)
	if !ok {
		return 0, "", "", false
	}
	code := 500
	if n, ok := application.AsInt(errObj["code"]); ok && n >= 400 && n < 600 {
		code = n
	}
	msg := stringValue(errObj["message"])
	if msg == "" {
		msg = "upstream error"
	}
	statusStr := stringValue(errObj["status"])
	if statusStr == "" {
		statusStr = domain.GeminiStatus(code)
	}
	return code, msg, statusStr, true
}

type streamStart struct {
	code            int
	message, status string
}

// beginSSEStream waits up to one heartbeat interval for the first frame so
// pre-first-byte upstream errors (400/401/403/429/500/503) return their real
// HTTP status code instead of HTTP 200 OK. If generation takes longer than one
// heartbeat interval (e.g. slow thinking TTFT), HTTP 200 SSE headers and a
// keepalive comment/ping are committed immediately to prevent proxy timeouts.
func (s *Server) beginSSEStream(
	w http.ResponseWriter,
	ctx context.Context,
	ready <-chan streamStart,
	heartbeat string,
	onWriteFailure func(),
	writeErr func(status int, message, statusStr string),
) (*sseWriter, func(), bool) {
	interval := s.heartbeatInterval()
	timer := time.NewTimer(interval)
	defer timer.Stop()

	commit := func(sendKeepalive bool) (*sseWriter, func()) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("Cache-Control", "no-cache, no-transform")
		w.Header().Set("X-Accel-Buffering", "no")
		w.WriteHeader(http.StatusOK)
		sw := &sseWriter{w: w, sendTimeout: s.streamSendTimeout()}
		if sendKeepalive {
			if err := sw.write(heartbeat); err != nil && onWriteFailure != nil {
				onWriteFailure()
			}
		}
		stop := startHeartbeat(sw, interval, heartbeat, onWriteFailure)
		return sw, stop
	}

	select {
	case <-ctx.Done():
		return nil, nil, false
	case first, ok := <-ready:
		if !ok {
			writeErr(502, "upstream stream closed without response", "UNAVAILABLE")
			return nil, nil, false
		}
		if first.code != 0 {
			writeErr(first.code, first.message, first.status)
			return nil, nil, false
		}
		sw, stop := commit(false)
		return sw, stop, true
	case <-timer.C:
		sw, stop := commit(true)
		return sw, stop, true
	}
}

// json.Encoder supplies the complete JSON (including the newline) in one
// Write. Start the send deadline only after encoding, and end it at the
// final flush, not after request history and other handler cleanup.
type unaryJSONWriter struct {
	stream    *sseWriter
	status    int
	committed bool
}

func (out *unaryJSONWriter) Write(data []byte) (int, error) {
	if !out.committed {
		w := out.stream.w
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(out.status)
		out.committed = true
	}
	if err := out.stream.writeBytes(data); err != nil {
		return 0, err
	}
	return len(data), nil
}

// Render the same success/error envelope for fresh and replayed requests,
// including late failures after a keepalive has committed HTTP 200.
func (sw *sseWriter) writeUnaryResult(r *http.Request, result map[string]any, err error, committed bool, formatOK func(map[string]any) any) {
	out := &unaryJSONWriter{stream: sw, status: http.StatusOK, committed: committed}
	failure := func(status int, message, statusStr string) any {
		out.status = status
		requestctx.GetTracker(r.Context()).SetFailure(status, message)
		if committed && r.URL.Path == "/v1/responses" {
			return application.ResponsesUnaryFailure(r.Context(), status, message)
		}
		return modelErrorBody(r, status, message, statusStr)
	}
	var body any
	if err != nil {
		body = failure(domain.ClassifyPayload(err))
	} else {
		body = formatOK(result)
	}
	enc := json.NewEncoder(out)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(body); err != nil && !sw.closed {
		// Encoding failed before Write. Never append a second body after
		// a partial write or a failed flush.
		_ = enc.Encode(failure(http.StatusInternalServerError, "Unable to encode model response", "INTERNAL"))
	}
}

// serveUnary writes one JSON response. Whitespace heartbeats can commit the
// status early, in which case a late error is written as the JSON body.
func (s *Server) serveUnary(
	w http.ResponseWriter,
	r *http.Request,
	run func(ctx context.Context) (map[string]any, error),
	formatOK func(resp map[string]any) any,
) {
	if s.cacheReplay != nil {
		if spec, ok := getCacheReplaySpec(r.Context()); ok {
			s.serveUnaryWithCacheReplay(w, r, spec, run, formatOK)
			return
		}
	}
	s.serveUnaryRaw(w, r, run, formatOK)
}

func (s *Server) serveUnaryRaw(
	w http.ResponseWriter,
	r *http.Request,
	run func(ctx context.Context) (map[string]any, error),
	formatOK func(resp map[string]any) any,
) {
	sw := &sseWriter{w: w, sendTimeout: s.streamSendTimeout()}
	if s.Settings == nil || !s.Settings.NonstreamKeepalive {
		resp, err := run(r.Context())
		if err == nil && r.Context().Err() != nil {
			err = r.Context().Err()
		}
		sw.writeUnaryResult(r, resp, err, false, formatOK)
		return
	}
	type unaryOutcome struct {
		resp map[string]any
		err  error
	}
	ctx, cancel := context.WithCancel(r.Context())
	ch := make(chan unaryOutcome, 1)
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer func() {
			if rec := recover(); rec != nil {
				logging.Error("server", "panic in unary request worker: %v\n%s", rec, debug.Stack())
				ch <- unaryOutcome{err: domain.RequestError(500, "internal server error")}
			}
		}()
		resp, err := run(ctx)
		ch <- unaryOutcome{resp: resp, err: err}
	}()
	defer func() {
		cancel()
		<-done
	}()

	interval := s.heartbeatInterval()
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	committed := false
	for {
		select {
		case out := <-ch:
			if out.err == nil && ctx.Err() != nil {
				out.err = ctx.Err()
			}
			sw.writeUnaryResult(r, out.resp, out.err, committed, formatOK)
			return
		case <-ticker.C:
			if !committed {
				w.Header().Set("Content-Type", "application/json")
				w.Header().Set("Cache-Control", "no-cache, no-transform")
				w.Header().Set("X-Accel-Buffering", "no")
				sw.applyDeadlineLocked()
				w.WriteHeader(http.StatusOK)
				committed = true
			}
			if err := sw.write(" \n"); err != nil {
				return
			}
		case <-ctx.Done():
			sw.writeUnaryResult(r, nil, ctx.Err(), committed, formatOK)
			return
		}
	}
}

// forwardModelFrames lets the last error reach a writable downstream when
// the producer deadline expires, even though the upstream context is done.
func forwardModelFrames(ctx, delivery context.Context, source <-chan map[string]any) (<-chan map[string]any, <-chan streamStart) {
	out := make(chan map[string]any)
	// Announce just the initial HTTP status without consuming the first
	// data frame. A heartbeat may have committed the stream already, so
	// reporting the status must never wait for a reader.
	ready := make(chan streamStart, 1)
	go func() {
		defer close(ready)
		defer close(out)
		defer func() {
			if rec := recover(); rec != nil {
				logging.Error("server", "panic in forwardModelFrames: %v\n%s", rec, debug.Stack())
			}
		}()
		started, terminalSent := false, false
		relay := func(frame map[string]any) bool {
			code, message, status, terminalError := extractFrameError(frame)
			if terminalError {
				if terminalSent {
					return false
				}
				requestctx.GetTracker(ctx).SetFailure(code, message)
			} else if !terminalSent {
				terminalSent = hasFinishReason(frame)
			}
			if !started {
				ready <- streamStart{code, message, status}
				started = true
			}
			select {
			case out <- frame:
				return !terminalError
			case <-delivery.Done():
				return false
			}
		}
	forward:
		for {
			select {
			case <-delivery.Done():
				return
			case <-ctx.Done():
				if errors.Is(ctx.Err(), context.DeadlineExceeded) {
					// Drain only the frames already queued at the deadline.
					// A queued finish or error owns the terminal outcome.
					for range len(source) {
						select {
						case frame, ok := <-source:
							if !ok {
								break forward
							}
							if !relay(frame) {
								return
							}
						default:
							break forward
						}
					}
				}
				break forward
			case frame, ok := <-source:
				if !ok {
					break forward
				}
				if !relay(frame) {
					return
				}
			}
		}
		if !terminalSent {
			err := ctx.Err()
			if err == nil {
				err = domain.TransportErrorf("upstream stream closed without a terminal response")
			}
			relay(application.StreamFailureFrame(err))
		}
	}()
	return out, ready
}

func hasFinishReason(frame map[string]any) bool {
	candidates, _ := frame["candidates"].([]any)
	for _, candidate := range candidates {
		data, _ := candidate.(map[string]any)
		if stringValue(data["finishReason"]) != "" {
			return true
		}
	}
	return false
}

func (s *Server) serveModelStream(w http.ResponseWriter, r *http.Request, req *application.GeminiRequest, anti *bool, model string, includeUsage bool) {
	if s.cacheReplay != nil {
		if spec, ok := getCacheReplaySpec(r.Context()); ok {
			s.serveModelStreamWithCacheReplay(w, r, spec, req, anti, model, includeUsage)
			return
		}
	}
	s.serveModelStreamRaw(w, r, req, anti, model, includeUsage)
}

func (s *Server) serveModelStreamRaw(w http.ResponseWriter, r *http.Request, req *application.GeminiRequest, anti *bool, model string, includeUsage bool) {
	producer, cancel := context.WithCancel(r.Context())
	defer cancel()
	protocol := protocolFromPath(r.URL.Path)
	original, err := s.Service.StreamGenerateContent(producer, req.Model, req, anti, protocol == "claude")
	if err != nil {
		status, message, statusStr := domain.ClassifyPayload(err)
		requestctx.GetTracker(r.Context()).SetFailure(status, message)
		s.writeModelError(w, r, status, message, statusStr)
		return
	}
	defer func() {
		cancel()
		for range original {
		}
	}()
	delivery, stopDelivery := context.WithCancel(context.WithoutCancel(r.Context()))
	defer stopDelivery()
	streamFrames, ready := forwardModelFrames(producer, delivery, original)
	onWriteFailure := func() {
		cancel()
		stopDelivery()
	}
	sw, stop, ok := s.beginSSEStream(w, delivery, ready, modelHeartbeat(protocol), onWriteFailure, func(status int, message, statusStr string) {
		s.writeModelError(w, r, status, message, statusStr)
	})
	if !ok {
		return
	}
	defer stop()

	stopSeqs := application.ExtractStopSequences(req)
	var events <-chan application.StreamEvent
	switch protocol {
	case "openai":
		events = application.OpenAIStreamWithContext(delivery, streamFrames, model, includeUsage, stopSeqs...)
	case "claude":
		events = application.ClaudeStreamWithContext(delivery, streamFrames, model, stopSeqs...)
	case "responses":
		events = application.ResponsesStreamWithContext(delivery, streamFrames, model)
	default:
		defer application.FinishNativeSignatureTrace(r.Context())
		for frame := range application.NativeStreamFrames(delivery, streamFrames, needsNativeSDKTerminal(r)) {
			kind := contentSSEFrame
			if _, _, _, isErr := extractFrameError(frame); isErr || hasFinishReason(frame) {
				kind = terminalSSEFrame
				stop()
				if isErr {
					frame = map[string]any{"error": frame["error"]}
				}
			}
			if err := sw.eventWithKind("", frame, kind); err != nil {
				return
			}
			application.RecordNativeStreamSignatures(r.Context(), frame)
		}
		return
	}

	hadError := false
	for event := range events {
		kind := contentSSEFrame
		var payload any = event.Data
		if code, message, statusStr, isErr := extractFrameError(event.Data); protocol == "openai" && isErr {
			payload = modelErrorBody(r, code, message, statusStr)
			hadError = true
			kind = terminalSSEFrame
		}
		switch event.Event {
		case "message_stop", "error", "response.completed", "response.incomplete", "response.failed":
			kind = terminalSSEFrame
		}
		if kind == terminalSSEFrame {
			stop()
		}
		if err := sw.eventWithKind(event.Event, payload, kind); err != nil {
			return
		}
	}
	if protocol == "openai" && !hadError && !errors.Is(producer.Err(), context.Canceled) {
		stop()
		_ = sw.write("data: [DONE]\n\n")
	}
}

func (s *Server) handleCountTokens(w http.ResponseWriter, r *http.Request, modelPath string) {
	body, err := readBody(r)
	if err != nil {
		if errors.Is(err, ErrBodyTooLarge) {
			s.writeError(w, 413, "Request body exceeds configured limit", "INVALID_ARGUMENT")
			return
		}
		s.writeError(w, 400, "Unable to read request body", "INVALID_ARGUMENT")
		return
	}
	req, err := application.ParseGeminiCountRequest(modelPath, body)
	if err != nil {
		s.writeError(w, 400, err.Error(), "INVALID_ARGUMENT")
		return
	}
	resp, err := s.Service.CountTokens(r.Context(), req.Model, req)
	if err != nil {
		status, message, statusStr := domain.ClassifyPayload(err)
		s.writeError(w, status, message, statusStr)
		return
	}
	s.writeJSON(w, 200, resp)
}

func stringValue(v any) string {
	s, _ := v.(string)
	return s
}
