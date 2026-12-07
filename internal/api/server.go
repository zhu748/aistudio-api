// Package api implements the HTTP surface of the gateway.
package api

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"runtime/debug"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"aistudioapi/internal/accounts"
	"aistudioapi/internal/application"
	"aistudioapi/internal/config"
	"aistudioapi/internal/domain"
	"aistudioapi/internal/gateway"
	"aistudioapi/internal/history"
	"aistudioapi/internal/logging"
	"aistudioapi/internal/requestctx"
	"aistudioapi/internal/requestmemory"
	"aistudioapi/internal/rotator"
	"aistudioapi/internal/signatures"
	"aistudioapi/internal/transport"
	"aistudioapi/internal/waa"
)

// Server is the HTTP application.
type Server struct {
	Settings          *config.Settings
	Store             *accounts.Store
	Rotator           *rotator.Rotator
	Client            *gateway.Client
	Discovery         *gateway.Discovery
	Service           *application.Service
	Signer            *waa.Signer
	Manager           *transport.Manager
	Stats             *application.Stats
	History           *history.Store
	Memory            *requestmemory.Budget
	StaticDir         string
	OnKeepaliveChange func(url string, interval int, allowPrivate bool)

	mu                sync.Mutex
	configApplyMu     sync.Mutex
	sessionSaveMu     sync.Mutex
	sessions          map[string]time.Time
	sessionFP         string
	tickets           map[string]time.Time
	authFailures      map[string][]time.Time
	cachedCfgKeys     [][sha256.Size]byte
	cachedKeysRev     string
	activeTrackers    map[string]requestObservation
	active            int
	keepaliveOverride bool
	startedAt         time.Time
	sessionPath       string
	exporting         atomic.Bool
	resumes           *resumeRegistry
	closing           chan struct{}
	shutdownOnce      sync.Once
	signerID          string
	signerStarting    atomic.Bool
}

// SetSignerStarting publishes the initial local signer startup state.
func (s *Server) SetSignerStarting(starting bool) { s.signerStarting.Store(starting) }

// NewServer wires the HTTP application.
func NewServer(settings *config.Settings, store *accounts.Store, rot *rotator.Rotator, client *gateway.Client, discovery *gateway.Discovery, svc *application.Service, signer *waa.Signer, manager *transport.Manager, stats *application.Stats, hist *history.Store) *Server {
	s := &Server{
		Settings: settings, Store: store, Rotator: rot, Client: client, Discovery: discovery,
		Service: svc, Signer: signer, Manager: manager, Stats: stats, History: hist,
		Memory:         requestmemory.NewBudget(settings.InflightMemoryBytes),
		StaticDir:      "static",
		sessions:       map[string]time.Time{},
		tickets:        map[string]time.Time{},
		authFailures:   map[string][]time.Time{},
		activeTrackers: map[string]requestObservation{},
		startedAt:      time.Now(),
		sessionPath:    filepath.Join(settings.DataDir, "web_sessions.json"),
		resumes:        newResumeRegistry(),
		closing:        make(chan struct{}),
		signerID:       config.ActiveWAAServer().ID,
	}
	s.resumes.history = hist
	if client != nil && client.Session != nil && store != nil {
		client.Session.BindStore(store)
	}
	s.loadSessions()
	return s
}

// StartShutdown closes long-lived streams before the HTTP server drains requests.
func (s *Server) StartShutdown() {
	s.shutdownOnce.Do(func() {
		close(s.closing)
		s.resumes.close()
		if s.Client != nil {
			s.Client.Close()
		}
	})
}

func (s *Server) staticDir() string {
	if custom := strings.TrimSpace(s.StaticDir); custom != "" && custom != "static" {
		return custom
	}
	if envDir := strings.TrimSpace(os.Getenv("AISTUDIO_STATIC_DIR")); envDir != "" {
		return envDir
	}
	if info, err := os.Stat("static"); err == nil && info.IsDir() {
		return "static"
	}
	if exe, err := os.Executable(); err == nil {
		cand := filepath.Join(filepath.Dir(exe), "static")
		if info, err := os.Stat(cand); err == nil && info.IsDir() {
			return cand
		}
	}
	return "static"
}

// Handler builds the middleware-wrapped root handler.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/health", s.handleHealth)
	mux.HandleFunc("/healthz", s.handleHealth)
	mux.HandleFunc("/auth/check", s.handleAuthCheck)
	mux.HandleFunc("/auth/verify", s.handleAuthVerify)
	mux.HandleFunc("/auth/session", s.handleAuthSession)
	mux.HandleFunc("/v1beta/", s.requireAPIKey(s.handleGemini))
	mux.HandleFunc("/v1/", s.requireAPIKey(s.handleCompat))
	mux.HandleFunc("/api/", s.handleAPI)
	mux.HandleFunc("/accounts", s.handleAccountsOrSPA)
	mux.HandleFunc("/accounts/", s.handleAccountsOrSPA)
	mux.HandleFunc("/config", s.requireWebAuth(s.handleConfig))
	mux.HandleFunc("/config/", s.requireWebAuth(s.handleConfig))
	mux.HandleFunc("/api-keys", s.requireWebAuth(s.handleAPIKeys))
	mux.HandleFunc("/api-keys/", s.requireWebAuth(s.handleAPIKeys))
	mux.HandleFunc("/rotation", s.requireWebAuth(s.handleRotation))
	mux.HandleFunc("/rotation/", s.requireWebAuth(s.handleRotation))
	mux.HandleFunc("/stats", s.requireWebAuth(s.handleStats))
	mux.HandleFunc("/memory", s.requireWebAuth(s.handleMemory))
	mux.HandleFunc("/", s.handleRoot)
	return s.middleware(mux)
}

func (s *Server) handleAccountsOrSPA(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodGet &&
		strings.Contains(r.Header.Get("Accept"), "text/html") &&
		!strings.Contains(r.Header.Get("Accept"), "application/json") {
		s.serveSPA(w, r, "index.html")
		return
	}
	s.requireWebAuth(s.handleAccounts)(w, r)
}

func isLongLivedPath(path string) bool {
	return path == "/api/logs/stream" || path == "/v1/request-resume"
}

func isImportPath(path string) bool {
	switch path {
	case "/api/accounts/import-bundle", "/accounts/import-bundle",
		"/api/accounts/import-cookies", "/accounts/import-cookies",
		"/api/accounts/probe-import", "/accounts/probe-import":
		return true
	}
	return false
}

func truncateUTF8(b []byte, limit int) string {
	if len(b) <= limit {
		return string(b)
	}
	cut := limit
	for cut > 0 && !utf8.RuneStart(b[cut]) {
		cut--
	}
	return string(b[:cut])
}

func classifyHistoryResult(statusCode int, snap requestctx.TrackerSnapshot, ctxErr error, panicked bool) string {
	if panicked {
		return "error"
	}
	if statusCode < 400 && snap.ErrorCode >= 400 {
		statusCode = snap.ErrorCode
	}
	if statusCode == 429 {
		return "rate_limited"
	}
	if statusCode == 504 || (snap.FinishReason == "" && errors.Is(ctxErr, context.DeadlineExceeded)) {
		return "timeout"
	}
	if statusCode == 499 || (snap.FinishReason == "" && errors.Is(ctxErr, context.Canceled)) {
		return "cancelled"
	}
	if statusCode >= 400 || snap.Error != "" {
		return "error"
	}
	return "success"
}

func (s *Server) middleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		clientCtx := r.Context()
		requestID := "req_" + randomHex(16)
		r = r.WithContext(requestctx.WithRequestID(r.Context(), requestID))
		w.Header().Set("x-request-id", requestID)
		w.Header().Set("Vary", "Accept")

		// Trailing-slash normalization before CORS & route classification.
		if len(r.URL.Path) > 1 && strings.HasSuffix(r.URL.Path, "/") {
			r.URL.Path = strings.TrimRight(r.URL.Path, "/")
			if r.URL.Path == "" {
				r.URL.Path = "/"
			}
		}
		if strings.HasPrefix(r.URL.Path, "/v1/") || strings.HasPrefix(r.URL.Path, "/v1beta/") {
			w.Header().Add("Vary", "Origin")
			s.corsHeaders(w, r)
			if r.Method == http.MethodOptions {
				w.Header().Add("Vary", "Access-Control-Request-Headers")
				w.WriteHeader(http.StatusNoContent)
				return
			}
		}

		isModel := isModelCall(r)
		isModelRequest := isModel || isCountTokensCall(r)
		// Authenticate model calls before reserving concurrency slots, resume
		// journals, in-flight memory, or request history rows.
		verifiedKeyID := ""
		if isModelRequest {
			keyID, ok := s.authenticateAPIRequest(w, r)
			if !ok {
				return
			}
			verifiedKeyID = keyID
			r = r.WithContext(context.WithValue(r.Context(), apiAuthenticated{}, struct{}{}))
		}
		if isModel && !s.checkResumePost(w, r, verifiedKeyID) {
			return
		}
		if isModel && s.signerStarting.Load() {
			w.Header().Set("Retry-After", "1")
			s.writeModelError(w, r, http.StatusServiceUnavailable, "Local signer is starting", "UNAVAILABLE")
			return
		}
		// Concurrency limiter for model calls.
		if isModelRequest {
			s.mu.Lock()
			if s.active >= s.Settings.MaxConcurrentRequests {
				s.mu.Unlock()
				s.writeModelError(w, r, 429, "Concurrent request limit reached", "RESOURCE_EXHAUSTED")
				return
			}
			s.active++
			s.mu.Unlock()
			defer func() {
				s.mu.Lock()
				s.active--
				s.mu.Unlock()
			}()
		}
		if s.Settings.RequestTimeout > 0 && !isLongLivedPath(r.URL.Path) {
			ctx, cancel := context.WithTimeout(r.Context(), time.Duration(s.Settings.RequestTimeout*float64(time.Second)))
			defer cancel()
			r = r.WithContext(ctx)
		}
		if isModelRequest {
			mem := requestmemory.NewRequest(s.Memory)
			defer mem.Close()
			r = r.WithContext(mem.Context(r.Context()))
			r = r.WithContext(requestctx.WithKeyID(r.Context(), verifiedKeyID))
		}
		recorder := &statusRecorder{ResponseWriter: w, status: 200}
		w = recorder
		var resumeW *resumeWriter
		var tracker *requestctx.Tracker
		var trace *signatures.Trace
		var payload []byte
		isStream := false
		initialModel := ""
		panicked := false
		captureClientPayload := false
		if isModel {
			captureClientPayload = s.dumpToFileEnabled()
			// Per-request identity for model-turn scoping and traces.
			proto := protocolFromPath(r.URL.Path)
			trace = signatures.NewTrace(proto)
			tracker = requestctx.NewTracker(start)
			recorder.tracker = tracker
			tracker.SetKeyID(verifiedKeyID)
			initialModel, isStream = requestHistoryMetadata(r, nil)
			tracker.SetModel(initialModel, initialModel)
			trace.SetContext(requestID, initialModel, "")
			ctx := requestctx.WithRequestID(r.Context(), requestID)
			ctx = requestctx.WithProtocol(ctx, proto)
			ctx = requestctx.WithTrace(ctx, trace)
			ctx = requestctx.WithTracker(ctx, tracker)
			r = r.WithContext(ctx)
			s.mu.Lock()
			s.activeTrackers[requestID] = requestObservation{tracker, trace}
			s.mu.Unlock()
			defer func() {
				s.mu.Lock()
				delete(s.activeTrackers, requestID)
				s.mu.Unlock()
			}()

			requestctx.RecordEvent(ctx, "received", "收到模型调用")
			trace.EmitReceivedLog()
			if s.History != nil {
				s.History.Begin(history.Record{
					RequestID:      requestID,
					StartedAt:      float64(start.UnixMilli()) / 1000.0,
					Method:         r.Method,
					Path:           r.URL.Path,
					Model:          initialModel,
					RequestedModel: initialModel,
					KeyID:          verifiedKeyID,
					Protocol:       proto,
					IsStream:       isStream,
					Result:         "running",
					Stage:          "received",
					StatusCode:     0,
				})
			}
			defer func() {
				if resumeW != nil {
					s.endResumeRun(resumeW)
				}
			}()
			defer func() {
				if s.History != nil && tracker != nil {
					snap := tracker.Snapshot()
					statusCode := recorder.status
					headersWritten := recorder.wroteHeader
					if resumeW != nil {
						resumeW.run.mu.Lock()
						headersWritten = resumeW.run.headersSet
						if headersWritten {
							statusCode = resumeW.run.status
						}
						resumeW.run.mu.Unlock()
					}
					ctxErr := r.Context().Err()
					if !headersWritten {
						switch {
						case panicked:
							statusCode = 500
						case errors.Is(ctxErr, context.DeadlineExceeded):
							statusCode = 504
						case errors.Is(ctxErr, context.Canceled), errors.Is(clientCtx.Err(), context.Canceled):
							statusCode = 499
						default:
							statusCode = 500
						}
					}
					result := classifyHistoryResult(statusCode, snap, ctxErr, panicked)
					var receipt resumeReceipt
					var reason string
					message := fmt.Sprintf("调用结束 · %s %s %s · HTTP %d · %s", r.Method, r.URL.Path, time.Since(start), statusCode, result)
					if resumeW != nil {
						run := resumeW.run
						run.mu.Lock()
						receipt, reason = run.receiptLocked(), run.retireReason
						run.storedReceipt = receipt
						run.mu.Unlock()
						physical := "HTTP 未发送"
						if receipt.status > 0 {
							physical = fmt.Sprintf("HTTP %d", receipt.status)
						}
						message = fmt.Sprintf("生成结束 · %s %s %s · 生成结果=%s · 交付状态=%s · %s",
							r.Method, r.URL.Path, time.Since(start), result, receipt.state, physical)
					}
					requestctx.Finish(r.Context(), message)
					snap = tracker.Snapshot()
					now := float64(time.Now().UnixMilli()) / 1000.0
					const maxStoredPayload = 256 << 10
					var storedRaw json.RawMessage
					var clientBody string
					var clientHeaders [][2]string
					var clientHTTPVersion string
					var clientBodyBytes int
					truncated := false
					if captureClientPayload && len(payload) > 0 {
						clientHeaders = captureClientHeaders(r)
						clientHTTPVersion = r.Proto
						clientBodyBytes = len(payload)
						if len(payload) <= maxStoredPayload && json.Valid(payload) {
							if masked, ok := logging.MaskJSONBytes(payload); ok && len(masked) <= maxStoredPayload {
								storedRaw = json.RawMessage(masked)
							} else if ok {
								clientBody = truncateUTF8(masked, maxStoredPayload)
								truncated = true
							} else {
								storedRaw = json.RawMessage(logging.RedactText(string(payload)))
								if !json.Valid(storedRaw) {
									clientBody = string(storedRaw)
									storedRaw = nil
								}
							}
						} else if len(payload) > maxStoredPayload {
							clientBody = logging.RedactText(truncateUTF8(payload, maxStoredPayload))
							truncated = true
						} else {
							clientBody = logging.RedactText(string(payload))
						}
					}
					rec := history.Record{
						RequestID:           requestID,
						StartedAt:           float64(start.UnixMilli()) / 1000.0,
						FinishedAt:          &now,
						Method:              r.Method,
						Path:                r.URL.Path,
						Model:               initialModel,
						RequestedModel:      initialModel,
						KeyID:               verifiedKeyID,
						Protocol:            protocolFromPath(r.URL.Path),
						IsStream:            isStream,
						Result:              result,
						StatusCode:          statusCode,
						ElapsedMs:           time.Since(start).Milliseconds(),
						Payload:             storedRaw,
						ClientBody:          clientBody,
						ClientHeaders:       clientHeaders,
						ClientHTTPVersion:   clientHTTPVersion,
						ClientBodyBytes:     clientBodyBytes,
						ClientBodyTruncated: truncated,
					}
					applyRequestProgress(&rec, snap)
					rec.AccountName = s.requestAccountLabel(rec.AccountID, rec.AccountName)
					if rec.FirstContentMs != nil {
						ms := max(0, float64(rec.ElapsedMs)-*rec.FirstContentMs)
						rec.GenerationMs = &ms
					}
					if resumeW != nil {
						rec.ProducerResult = rec.Result
						rec.DeliveryState = receipt.state
						rec.StatusCode = receipt.status
						rec.FirstByteMs = receipt.firstByte
						if receipt.state == "expired" && rec.Result == "success" {
							rec.Result = "cancelled"
						}
						if rec.Result == "cancelled" {
							switch reason {
							case "grace_elapsed":
								rec.Error = "Reconnect grace period elapsed"
							case "client_cancelled":
								rec.Error = "Cancelled by client"
							case "shutdown":
								rec.Error = "Service shutting down"
							}
						}
					}
					if tr, ok := requestctx.Trace(r.Context()).(*signatures.Trace); ok && tr.HasData() {
						rec.ThoughtSignature = tr.ToDict()
					}
					s.History.Finish(rec)
				} else {
					requestctx.Finish(r.Context(), fmt.Sprintf("调用结束 · %s %s %s", r.Method, r.URL.Path, time.Since(start)))
				}
			}()
		} else {
			defer func() {
				logging.WithContext("INFO", "requests", requestID, "", "", "%s %s %s", r.Method, r.URL.Path, time.Since(start))
			}()
		}

		defer func() {
			if rec := recover(); rec != nil {
				panicked = true
				logging.WithContext("ERROR", "server", requestID, "", "", "panic serving %s %s: %v\n%s", r.Method, r.URL.Path, rec, debug.Stack())
				if tracker != nil {
					tracker.SetError("internal server error")
				}
				headersWritten := recorder.wroteHeader
				if resumeW != nil {
					resumeW.run.mu.Lock()
					headersWritten = resumeW.run.headersSet
					resumeW.run.mu.Unlock()
				}
				if !headersWritten {
					if isModelRequest {
						s.writeModelError(w, r, 500, "Internal server error", "INTERNAL")
					} else {
						s.writeJSON(w, 500, map[string]any{"detail": "Internal server error"})
					}
				}
			}
		}()

		// Body limits.
		if r.Method == http.MethodPost || r.Method == http.MethodPut || r.Method == http.MethodPatch || r.Method == http.MethodDelete {
			limit := int64(s.Settings.MaxRequestBytes)
			if !isModelRequest {
				if isImportPath(r.URL.Path) {
					limit = int64(s.importBundleLimit())
				} else {
					limit = 1 << 20
				}
			} else if r.ContentLength > limit {
				msg := "Request body exceeds configured limit"
				if tracker != nil {
					tracker.SetError(msg)
				}
				s.writeModelError(w, r, 413, msg, "INVALID_ARGUMENT")
				return
			}
			r.Body = http.MaxBytesReader(w, r.Body, limit)
		}
		if isModelRequest {
			controller := http.NewResponseController(w)
			deadline, hasDeadline := r.Context().Deadline()
			if hasDeadline {
				_ = controller.SetReadDeadline(deadline)
			}
			var err error
			payload, err = readBody(r)
			if hasDeadline {
				_ = controller.SetReadDeadline(time.Time{})
			}
			switch {
			case errors.Is(err, os.ErrDeadlineExceeded), errors.Is(r.Context().Err(), context.DeadlineExceeded):
				msg := "Request exceeded total timeout"
				if tracker != nil {
					tracker.SetError(msg)
				}
				s.writeModelError(w, r, 504, msg, "DEADLINE_EXCEEDED")
				return
			case errors.Is(err, ErrBodyTooLarge):
				msg := "Request body exceeds configured limit"
				if tracker != nil {
					tracker.SetError(msg)
				}
				s.writeModelError(w, r, 413, msg, "INVALID_ARGUMENT")
				return
			case errors.Is(err, requestmemory.ErrLimitExceeded):
				msg := "Gateway in-flight memory budget exhausted"
				if tracker != nil {
					tracker.SetError(msg)
				}
				s.writeModelError(w, r, 503, msg, "RESOURCE_EXHAUSTED")
				return
			case err != nil:
				msg := "Unable to read request body"
				if tracker != nil {
					tracker.SetError(msg)
				}
				s.writeModelError(w, r, 400, msg, "INVALID_ARGUMENT")
				return
			}
			r = withRequestBody(r, payload)
			if tracker != nil {
				parsedModel, parsedStream := requestHistoryMetadata(r, payload)
				if parsedModel != "" || parsedStream != isStream {
					initialModel, isStream = parsedModel, parsedStream
					tracker.SetModel(initialModel, initialModel)
					if trace != nil {
						trace.SetContext(requestID, initialModel, "")
					}
					if s.History != nil {
						s.History.Begin(history.Record{
							RequestID:      requestID,
							StartedAt:      float64(start.UnixMilli()) / 1000.0,
							Method:         r.Method,
							Path:           r.URL.Path,
							Model:          initialModel,
							RequestedModel: initialModel,
							KeyID:          verifiedKeyID,
							Protocol:       protocolFromPath(r.URL.Path),
							IsStream:       isStream,
							Result:         "running",
							Stage:          "received",
							StatusCode:     0,
						})
					}
				}
			}
		}
		if isModel {
			rw, prodCtx, status := s.beginResumeRun(w, r, clientCtx, requestID, start)
			if status != 0 {
				code := "invalid_run_key"
				switch status {
				case http.StatusForbidden:
					code = "resume_requires_authentication"
				case http.StatusConflict:
					code = "use_attach"
				case http.StatusGone:
					code = "run_expired"
				case http.StatusTooManyRequests:
					code = "resume_limit"
				case http.StatusServiceUnavailable:
					code = "service_stopping"
				}
				if tracker != nil {
					tracker.SetError(code)
				}
				s.writeResumeError(w, status, code)
				return
			}
			if rw != nil {
				resumeW = rw
				w = rw
				r = r.WithContext(prodCtx)
				resumeW.run.mu.Lock()
				resumeW.run.tracker = tracker
				resumeW.run.mu.Unlock()
			}
		}

		next.ServeHTTP(w, r)
	})
}

func (s *Server) dumpToFileEnabled() bool {
	return config.Logging().DumpToFile || (s.Settings != nil && s.Settings.DumpToFile)
}

func captureClientHeaders(r *http.Request) [][2]string {
	keys := make([]string, 0, len(r.Header))
	for k := range r.Header {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	out := make([][2]string, 0, len(keys))
	for _, k := range keys {
		lower := strings.ToLower(k)
		v := strings.Join(r.Header[k], ", ")
		switch lower {
		case "authorization", "proxy-authorization", "x-api-key", "x-goog-api-key", "cookie", "x-aistudio-run-key":
			v = "[REDACTED]"
		default:
			v = logging.RedactText(v)
		}
		out = append(out, [2]string{k, v})
	}
	return out
}

func isModelCall(r *http.Request) bool {
	if r.Method != http.MethodPost {
		return false
	}
	p := r.URL.Path
	if strings.HasPrefix(p, "/v1beta/") {
		model, action := splitGeminiAction(p)
		return model != "" && (action == "generateContent" || action == "streamGenerateContent")
	}
	return p == "/v1/messages" || p == "/v1/chat/completions" || p == "/v1/responses"
}

func isCountTokensCall(r *http.Request) bool {
	p := r.URL.Path
	return r.Method == http.MethodPost && (p == "/v1/messages/count_tokens" ||
		(strings.HasPrefix(p, "/v1beta/") && strings.HasSuffix(p, ":countTokens")))
}

var allowedCORSHeaders = map[string]bool{
	"accept":         true,
	"anthropic-beta": true,
	"anthropic-dangerous-direct-browser-access": true,
	"anthropic-version":                         true,
	"authorization":                             true,
	"cache-control":                             true,
	"content-type":                              true,
	"pragma":                                    true,
	"x-aistudio-run-key":                        true,
	"x-anti-truncation":                         true,
	"x-api-key":                                 true,
	"x-goog-api-client":                         true,
	"x-goog-api-key":                            true,
	"x-requested-with":                          true,
}

func filterCORSRequestHeaders(raw string) string {
	const defaultHeaders = "Authorization, Content-Type, x-api-key, anthropic-version, x-goog-api-key, x-anti-truncation, x-aistudio-run-key"
	if strings.TrimSpace(raw) == "" {
		return defaultHeaders
	}
	var allowed []string
	seen := map[string]bool{}
	for _, item := range strings.Split(raw, ",") {
		h := strings.TrimSpace(item)
		lower := strings.ToLower(h)
		if lower == "" || seen[lower] {
			continue
		}
		if allowedCORSHeaders[lower] || strings.HasPrefix(lower, "x-stainless-") {
			seen[lower] = true
			allowed = append(allowed, h)
		}
	}
	if len(allowed) == 0 {
		return defaultHeaders
	}
	return strings.Join(allowed, ", ")
}

func (s *Server) corsHeaders(w http.ResponseWriter, r *http.Request) {
	origin := r.Header.Get("Origin")
	if origin == "" || !s.originAllowed(origin) {
		return
	}
	w.Header().Set("Access-Control-Allow-Origin", origin)
	w.Header().Set("Access-Control-Allow-Credentials", "true")
	w.Header().Set("Access-Control-Expose-Headers", "X-Request-ID")
	if r.URL.Path == "/v1/request-resume" {
		w.Header().Set("Access-Control-Allow-Methods", "GET, DELETE, OPTIONS")
	} else {
		w.Header().Set("Access-Control-Allow-Methods", "GET, POST, OPTIONS")
	}
	w.Header().Set("Access-Control-Allow-Headers", filterCORSRequestHeaders(r.Header.Get("Access-Control-Request-Headers")))
	w.Header().Set("Access-Control-Max-Age", "86400")
}

func (s *Server) originAllowed(origin string) bool {
	raw := strings.TrimSpace(os.Getenv("AISTUDIO_CORS_ALLOWED_ORIGINS"))
	if raw == "" {
		return false
	}
	for _, item := range strings.Split(raw, ",") {
		if strings.TrimSpace(item) == origin {
			return true
		}
	}
	return false
}

func (s *Server) handleRoot(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path == "/" {
		accept := r.Header.Get("Accept")
		if strings.Contains(accept, "text/html") {
			s.serveSPA(w, r, "index.html")
			return
		}
		s.writeJSON(w, 200, map[string]any{"message": "AI Studio API Web UI"})
		return
	}
	if strings.HasPrefix(r.URL.Path, "/static/") || strings.HasPrefix(r.URL.Path, "/assets/") {
		s.serveStatic(w, r)
		return
	}
	p := r.URL.Path
	if p == "/api" || p == "/v1" || p == "/v1beta" || p == "/auth" ||
		strings.HasPrefix(p, "/api/") || strings.HasPrefix(p, "/v1/") ||
		strings.HasPrefix(p, "/v1beta/") || strings.HasPrefix(p, "/auth/") ||
		strings.HasPrefix(p, "/health") || strings.HasPrefix(p, "/stats") ||
		strings.HasPrefix(p, "/rotation") || strings.HasPrefix(p, "/config") ||
		strings.HasPrefix(p, "/api-keys") || strings.HasPrefix(p, "/memory") ||
		strings.HasPrefix(p, "/docs") {
		http.NotFound(w, r)
		return
	}
	s.serveSPA(w, r, "index.html")
}

func (s *Server) serveSPA(w http.ResponseWriter, r *http.Request, name string) {
	root, err := os.OpenRoot(s.staticDir())
	if err != nil {
		http.NotFound(w, r)
		return
	}
	defer root.Close()
	data, err := root.ReadFile(name)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Cache-Control", "no-store, no-cache, must-revalidate, max-age=0")
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_, _ = w.Write(data)
}

func (s *Server) serveStatic(w http.ResponseWriter, r *http.Request) {
	clean := filepath.Clean("/" + strings.TrimPrefix(r.URL.Path, "/"))
	if strings.Contains(clean, "..") {
		http.NotFound(w, r)
		return
	}
	var rel string
	if strings.HasPrefix(clean, "/assets/") {
		rel = filepath.Join("assets", strings.TrimPrefix(clean, "/assets/"))
	} else {
		rel = strings.TrimPrefix(clean, "/static/")
	}
	rel = strings.TrimPrefix(filepath.ToSlash(rel), "/")
	if rel == "" || rel == "." || strings.HasPrefix(rel, "..") {
		http.NotFound(w, r)
		return
	}
	root, err := os.OpenRoot(s.staticDir())
	if err != nil {
		http.NotFound(w, r)
		return
	}
	defer root.Close()
	f, err := root.Open(rel)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil || fi.IsDir() {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", contentType(rel))
	if strings.EqualFold(filepath.Ext(rel), ".html") {
		w.Header().Set("Cache-Control", "no-cache")
	} else {
		w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
	}
	http.ServeContent(w, r, fi.Name(), fi.ModTime(), f)
}

func contentType(path string) string {
	switch strings.ToLower(filepath.Ext(path)) {
	case ".html":
		return "text/html; charset=utf-8"
	case ".js":
		return "application/javascript; charset=utf-8"
	case ".css":
		return "text/css; charset=utf-8"
	case ".json":
		return "application/json"
	case ".svg":
		return "image/svg+xml"
	case ".png":
		return "image/png"
	case ".jpg", ".jpeg":
		return "image/jpeg"
	case ".gif":
		return "image/gif"
	case ".ico":
		return "image/x-icon"
	case ".woff", ".woff2":
		return "font/woff2"
	default:
		return "application/octet-stream"
	}
}

func (s *Server) handleHealth(w http.ResponseWriter, r *http.Request) {
	s.writeJSON(w, 200, map[string]any{"status": "ok"})
}

func (s *Server) writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(v)
}

func (s *Server) writeError(w http.ResponseWriter, status int, message, statusStr string) {
	if statusStr == "" {
		statusStr = domain.GeminiStatus(status)
	}
	s.writeJSON(w, status, map[string]any{"error": map[string]any{
		"code": status, "message": message, "status": statusStr,
	}})
}

func (s *Server) writeCompatError(w http.ResponseWriter, r *http.Request, status int, message, _ string) {
	s.writeJSON(w, status, modelErrorBody(r, status, message, ""))
}

func modelErrorBody(r *http.Request, status int, message, statusStr string) map[string]any {
	if strings.HasPrefix(r.URL.Path, "/v1beta/") {
		if statusStr == "" {
			statusStr = domain.GeminiStatus(status)
		}
		return map[string]any{"error": map[string]any{"code": status, "message": message, "status": statusStr}}
	}
	if isClaudeRequest(r) {
		return map[string]any{
			"type":  "error",
			"error": map[string]any{"type": claudeErrorType(status), "message": message},
		}
	}
	return map[string]any{
		"error": map[string]any{
			"message": message, "type": openAIErrorType(status), "param": nil, "code": status,
		},
	}
}

func openAIErrorType(status int) string {
	switch status {
	case 400, 413:
		return "invalid_request_error"
	case 401:
		return "authentication_error"
	case 403:
		return "permission_error"
	case 404:
		return "not_found_error"
	case 429:
		return "rate_limit_error"
	case 500:
		return "internal_error"
	case 502, 503, 529:
		return "api_error"
	default:
		return "api_error"
	}
}

func claudeErrorType(status int) string {
	switch status {
	case 400:
		return "invalid_request_error"
	case 401:
		return "authentication_error"
	case 403:
		return "permission_error"
	case 404:
		return "not_found_error"
	case 413:
		return "request_too_large"
	case 429:
		return "rate_limit_error"
	case 503, 529:
		return "overloaded_error"
	default:
		return "api_error"
	}
}

func isClaudeRequest(r *http.Request) bool {
	if strings.HasPrefix(r.URL.Path, "/v1/messages") {
		return true
	}
	return strings.HasPrefix(r.URL.Path, "/v1/models") && r.Header.Get("anthropic-version") != ""
}

func randomHex(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

func hashKey(v string) string {
	sum := sha256.Sum256([]byte(v))
	return hex.EncodeToString(sum[:])[:12]
}

func sessionTokenHash(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

func maskAPIKey(key string) string {
	if key == "" {
		return ""
	}
	if len(key) <= 8 {
		if len(key) > 4 {
			return key[:2] + "***" + key[len(key)-2:]
		}
		return key[:1] + "***"
	}
	return key[:6] + "***" + key[len(key)-4:]
}

func (s *Server) sessionFingerprint() string {
	sum := sha256.Sum256([]byte(s.Settings.WebPassword))
	return hex.EncodeToString(sum[:8])
}

type persistedSessionsDoc struct {
	Fingerprint string             `json:"fingerprint"`
	Tokens      map[string]float64 `json:"tokens"`
}

func (s *Server) loadSessions() {
	if strings.TrimSpace(s.Settings.WebPassword) == "" {
		return
	}
	b, err := os.ReadFile(s.sessionPath)
	if err != nil {
		return
	}
	now := time.Now()
	fp := s.sessionFingerprint()
	var env persistedSessionsDoc
	if json.Unmarshal(b, &env) == nil && env.Tokens != nil {
		if env.Fingerprint != "" && env.Fingerprint != fp {
			// Web password changed: discard stale persisted sessions.
			return
		}
		s.mu.Lock()
		s.sessionFP = fp
		for digest, exp := range env.Tokens {
			if t := time.Unix(int64(exp), 0); t.After(now) {
				s.sessions[digest] = t
			}
		}
		s.mu.Unlock()
		return
	}
	// Legacy flat map[plaintextToken]expUnix compatibility.
	var legacy map[string]float64
	if json.Unmarshal(b, &legacy) == nil {
		s.mu.Lock()
		s.sessionFP = fp
		for token, exp := range legacy {
			if t := time.Unix(int64(exp), 0); t.After(now) {
				s.sessions[sessionTokenHash(token)] = t
			}
		}
		s.mu.Unlock()
	}
}

func (s *Server) persistSessionsLocked(fp string, tokens map[string]float64) {
	doc := persistedSessionsDoc{
		Fingerprint: fp,
		Tokens:      tokens,
	}
	_ = accounts.AtomicWriteJSON(s.sessionPath, doc, true)
}

func (s *Server) issueSession() (string, float64) {
	token := randomHex(32)
	digest := sessionTokenHash(token)
	fp := s.sessionFingerprint()
	now := time.Now()
	expires := now.Add(30 * 24 * time.Hour)
	s.sessionSaveMu.Lock()
	defer s.sessionSaveMu.Unlock()
	s.mu.Lock()
	if s.sessionFP != "" && s.sessionFP != fp {
		clear(s.sessions)
	}
	s.sessionFP = fp
	for k, exp := range s.sessions {
		if !exp.After(now) {
			delete(s.sessions, k)
		}
	}
	for len(s.sessions) >= 64 {
		oldestKey := ""
		var oldestExp time.Time
		for k, exp := range s.sessions {
			if oldestKey == "" || exp.Before(oldestExp) {
				oldestKey = k
				oldestExp = exp
			}
		}
		if oldestKey == "" {
			break
		}
		delete(s.sessions, oldestKey)
	}
	s.sessions[digest] = expires
	tokens := make(map[string]float64, len(s.sessions))
	for t, exp := range s.sessions {
		tokens[t] = float64(exp.Unix())
	}
	s.mu.Unlock()
	s.persistSessionsLocked(fp, tokens)
	return token, float64(expires.Unix())
}

func (s *Server) revokeSession(token string) {
	digest := sessionTokenHash(token)
	fp := s.sessionFingerprint()
	s.sessionSaveMu.Lock()
	defer s.sessionSaveMu.Unlock()
	s.mu.Lock()
	if _, existed := s.sessions[digest]; !existed {
		s.mu.Unlock()
		return
	}
	delete(s.sessions, digest)
	tokens := make(map[string]float64, len(s.sessions))
	for t, exp := range s.sessions {
		tokens[t] = float64(exp.Unix())
	}
	s.mu.Unlock()
	s.persistSessionsLocked(fp, tokens)
}

func (s *Server) validSession(token string) bool {
	digest := sessionTokenHash(token)
	fp := s.sessionFingerprint()
	s.mu.Lock()
	if s.sessionFP != "" && s.sessionFP != fp {
		clear(s.sessions)
		s.sessionFP = fp
		s.mu.Unlock()
		return false
	}
	exp, ok := s.sessions[digest]
	s.mu.Unlock()
	return ok && time.Now().Before(exp)
}

var _ = fmt.Sprintf

type statusRecorder struct {
	http.ResponseWriter
	status      int
	wroteHeader bool
	tracker     *requestctx.Tracker
}

func (r *statusRecorder) Unwrap() http.ResponseWriter {
	return r.ResponseWriter
}

func (r *statusRecorder) WriteHeader(code int) {
	if !r.wroteHeader && code >= 200 {
		r.status = code
		r.wroteHeader = true
	}
	r.ResponseWriter.WriteHeader(code)
}

func (r *statusRecorder) Write(data []byte) (int, error) {
	if !r.wroteHeader {
		r.WriteHeader(http.StatusOK)
	}
	n, err := r.ResponseWriter.Write(data)
	if n > 0 {
		r.tracker.MarkFirstByte()
	}
	return n, err
}

func (r *statusRecorder) Flush() {
	_ = r.FlushError()
}

func (r *statusRecorder) FlushError() error {
	if !r.wroteHeader {
		r.WriteHeader(http.StatusOK)
	}
	return http.NewResponseController(r.ResponseWriter).Flush()
}

func requestHistoryMetadata(r *http.Request, payload []byte) (model string, stream bool) {
	if strings.HasPrefix(r.URL.Path, "/v1beta/") {
		model, action := splitGeminiAction(r.URL.Path)
		return strings.TrimPrefix(model, "models/"), action == "streamGenerateContent"
	}
	var body struct {
		Model  string `json:"model"`
		Stream bool   `json:"stream"`
	}
	// A field type error still leaves other compatible fields available for history.
	_ = json.Unmarshal(payload, &body)
	return strings.TrimPrefix(body.Model, "models/"), body.Stream
}

func protocolFromPath(path string) string {
	switch {
	case strings.HasPrefix(path, "/v1beta/"):
		return "gemini"
	case strings.HasPrefix(path, "/v1/messages"):
		return "claude"
	case strings.HasPrefix(path, "/v1/responses"):
		return "responses"
	case strings.HasPrefix(path, "/v1/chat/completions"):
		return "openai"
	}
	return ""
}
