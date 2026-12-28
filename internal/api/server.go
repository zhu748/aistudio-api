// Package api implements the HTTP surface of the gateway.
package api

import (
	"container/list"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"runtime/debug"
	"sort"
	"strconv"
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
	Keepalive         *accounts.KeepaliveManager
	StaticDir         string
	OnKeepaliveChange func(url string, interval int, allowPrivate bool)

	mu                   sync.Mutex
	native               nativeControl
	nativeStarting       atomic.Pointer[string]
	updateOnce           sync.Once
	updates              *updateManager
	updateGuard          updateGuard // shares mu with model request admission
	configApplyMu        sync.Mutex
	sessionSaveMu        sync.Mutex
	sessionLoadFailed    bool // protected by sessionSaveMu; never overwrite an unreadable store
	sessions             map[string]time.Time
	sessionFP            string
	tickets              map[string]time.Time
	authFailures         map[string]*list.Element
	authOrder            list.List
	cachedCfgKeys        [][sha256.Size]byte
	cachedKeysRev        string
	activeTrackers       map[string]requestObservation
	active               int
	keepaliveOverride    bool
	startedAt            time.Time
	sessionPath          string
	readingLegacyCapture atomic.Bool
	exporting            atomic.Bool
	resumes              *resumeRegistry
	cacheReplay          *cacheReplayRegistry
	shutdownOnce         sync.Once
	probeMu              sync.Mutex
	lifetime             context.Context
	stopLifetime         context.CancelFunc
	probes               sync.WaitGroup
	signerID             string
	signerStarting       atomic.Bool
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
		authFailures:   map[string]*list.Element{},
		activeTrackers: map[string]requestObservation{},
		startedAt:      time.Now(),
		sessionPath:    filepath.Join(settings.DataDir, "web_sessions.json"),
		resumes:        newResumeRegistry(),
		cacheReplay:    newCacheReplayRegistry(),
		signerID:       config.ActiveWAAServer().ID,
	}
	s.lifetime, s.stopLifetime = context.WithCancel(context.Background())
	s.resumes.history = hist
	if client != nil && client.Session != nil && store != nil {
		client.Session.BindStore(store)
	}
	s.loadSessions()
	return s
}

// Serialize admission with cancellation so shutdown cannot miss a new worker.
func (s *Server) startProbe(run func(context.Context)) {
	s.probeMu.Lock()
	defer s.probeMu.Unlock()
	if s.lifetime.Err() == nil {
		s.probes.Go(func() { run(s.lifetime) })
	}
}

// StartShutdown closes long-lived streams before the HTTP server drains requests.
func (s *Server) StartShutdown() {
	s.shutdownOnce.Do(func() {
		s.probeMu.Lock()
		s.stopLifetime()
		s.probeMu.Unlock()
		s.resumes.close()
		if s.cacheReplay != nil {
			s.cacheReplay.close()
		}
		if s.Client != nil {
			s.Client.Close()
		}
		s.probes.Wait()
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
	registerPublicDocs(mux)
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

func browserNavigation(r *http.Request) bool {
	accept := r.Header.Get("Accept")
	return r.Method == http.MethodGet && strings.Contains(accept, "text/html") && !strings.Contains(accept, "application/json")
}

// Unlike readOnly, these console routes match one method exactly and return JSON.
func (s *Server) requireJSONMethod(w http.ResponseWriter, r *http.Request, want string) bool {
	if r.Method == want {
		return true
	}
	s.writeJSON(w, http.StatusMethodNotAllowed, struct {
		Detail string `json:"detail"`
	}{"Method not allowed"})
	return false
}

func readOnly(w http.ResponseWriter, r *http.Request) bool {
	if r.Method == http.MethodGet || r.Method == http.MethodHead {
		return true
	}
	w.Header().Set("Allow", "GET, HEAD")
	http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
	return false
}

func (s *Server) handleAccountsOrSPA(w http.ResponseWriter, r *http.Request) {
	// Python serves this namespace as SPA navigation only for browser HTML;
	// JSON and mixed Accept requests always use the authenticated API.
	w.Header().Set("Cache-Control", "no-store")
	if browserNavigation(r) && s.serveSPA(w, r, "index.html") {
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

// checkAdminCSRF rejects cross-origin browser mutations on management routes
// while permitting non-browser CLI/API clients that omit Origin and Sec-Fetch-Site.
func checkAdminCSRF(r *http.Request) bool {
	switch r.Method {
	case http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete:
	default:
		return true
	}
	if r.URL.Path == "/health" || r.URL.Path == "/healthz" {
		return true
	}
	if site := strings.ToLower(strings.TrimSpace(r.Header.Get("Sec-Fetch-Site"))); site != "" && site != "same-origin" && site != "none" {
		return false
	}
	origins := r.Header.Values("Origin")
	if len(origins) == 0 {
		return true
	}
	if len(origins) != 1 {
		return false
	}
	raw := strings.TrimSpace(origins[0])
	u, err := url.Parse(raw)
	if err != nil || u.User != nil || u.Host == "" || raw != u.Scheme+"://"+u.Host {
		return false
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return false
	}
	return strings.EqualFold(u.Host, r.Host)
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

func classifyHistoryResult(statusCode int, snap requestctx.Outcome, ctxErr error, panicked bool) string {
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

// net/http.Shutdown waits for a body Read even when the client has stopped
// uploading. Watch only until EOF: after that, a socket read deadline would
// cancel the HTTP/1 background reader and interrupt an already running handler.
type pendingUpload struct {
	io.ReadCloser
	stop        func() bool
	interrupted chan struct{}
	deadline    time.Time
}

func (body *pendingUpload) Read(p []byte) (int, error) {
	n, err := body.ReadCloser.Read(p)
	if err != nil {
		body.detach()
	}
	return n, err
}

// detach reports whether this call stopped the shutdown watcher before it fired.
func (body *pendingUpload) detach() bool {
	if body.stop == nil {
		return false
	}
	// ResponseController must not be used after ServeHTTP returns.
	stopped := body.stop()
	if !stopped {
		<-body.interrupted
	}
	body.stop = nil
	return stopped
}

func (s *Server) middleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// A reverse proxy can resume traffic after just one successful health
		// probe. Do not admit it while the launcher can still roll us back.
		inProbation := s.nativeStarting.Load() != nil && r.URL.Path != "/healthz"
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
		if s.Settings.RequestTimeout > 0 && !isLongLivedPath(r.URL.Path) {
			ctx, cancel := context.WithTimeout(r.Context(), time.Duration(s.Settings.RequestTimeout*float64(time.Second)))
			defer cancel()
			r = r.WithContext(ctx)
		}
		recorder := &statusRecorder{ResponseWriter: w, status: 200}
		if r.ContentLength != 0 {
			controller := http.NewResponseController(w)
			deadline, ok := r.Context().Deadline()
			if ok {
				_ = controller.SetReadDeadline(deadline)
			}
			body := &pendingUpload{ReadCloser: r.Body, interrupted: make(chan struct{}), deadline: deadline}
			body.stop = context.AfterFunc(s.lifetime, func() {
				defer close(body.interrupted)
				_ = controller.SetReadDeadline(time.Now())
			})
			if r.ProtoMajor == 1 {
				recorder.upload = body
				defer recorder.finishUpload() // Includes implicit responses (e.g. HEAD).
			} else {
				defer body.detach()
			}
			r.Body = body
		}
		w = recorder
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("X-Frame-Options", "DENY")
		w.Header().Set("Referrer-Policy", "same-origin")
		// Even this early rejection needs the HTTP/1 unread-body drain limit.
		if inProbation {
			w.Header().Set("Retry-After", "1")
			w.Header().Set("Cache-Control", "no-store")
			s.writeJSON(w, http.StatusServiceUnavailable, map[string]string{"detail": "正在验证启动状态，请稍后重试。"})
			return
		}
		modelAPI := strings.HasPrefix(r.URL.Path, "/v1/") || strings.HasPrefix(r.URL.Path, "/v1beta/")
		if modelAPI {
			w.Header().Add("Vary", "Origin")
			s.corsHeaders(w, r)
			if r.Method == http.MethodOptions {
				w.Header().Add("Vary", "Access-Control-Request-Headers")
				w.WriteHeader(http.StatusNoContent)
				return
			}
		} else if !checkAdminCSRF(r) {
			s.writeJSON(w, http.StatusForbidden, map[string]string{"message": "拒绝跨站管理请求（CSRF Origin/Sec-Fetch-Site 校验未通过）"})
			return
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
			if s.updateGuard.submitting {
				s.mu.Unlock()
				w.Header().Set("Retry-After", "1")
				s.writeModelError(w, r, http.StatusServiceUnavailable, "Deployment submission in progress", "UNAVAILABLE")
				return
			}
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

			mem := requestmemory.NewRequest(s.Memory)
			defer mem.Close()
			r = r.WithContext(requestctx.WithKeyID(mem.Context(r.Context()), verifiedKeyID))
		}
		var resumeW *resumeWriter
		var tracker *requestctx.Tracker
		var onCompatParsed func(map[string]any)
		var payload []byte
		isStream := false
		initialModel := ""
		panicked := false
		captureClientPayload := false
		if isModel {
			captureClientPayload = s.dumpToFileEnabled()
			// Per-request identity for model-turn scoping and traces.
			proto := protocolFromPath(r.URL.Path)
			trace := signatures.NewTrace(proto)
			tracker = requestctx.NewTracker(start)
			recorder.tracker = tracker
			recorder.modelDeadline, _ = r.Context().Deadline()
			tracker.SetKeyID(verifiedKeyID)
			if proto == "gemini" {
				model, action := splitGeminiAction(r.URL.Path)
				initialModel, isStream = strings.TrimPrefix(model, "models/"), action == "streamGenerateContent"
			}
			tracker.SetModel(initialModel, initialModel)
			trace.SetContext(requestID, initialModel, "")
			ctx := requestctx.WithTrace(r.Context(), trace)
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
			method, path := r.Method, r.URL.Path
			recordArrival := func() {
				if s.History != nil {
					s.History.Begin(history.Record{
						RequestID:      requestID,
						StartedAt:      float64(start.UnixMilli()) / 1000.0,
						Method:         method,
						Path:           path,
						Protocol:       proto,
						KeyID:          verifiedKeyID,
						Model:          initialModel,
						RequestedModel: initialModel,
						IsStream:       isStream,
						Result:         "running",
						Stage:          "received",
					})
				}
			}
			recordArrival()
			if proto != "gemini" {
				// Observe the adapter's case-sensitive JSON object before validation.
				// Do not parse the entire prompt a second time just for history.
				onCompatParsed = func(raw map[string]any) {
					model, _ := raw["model"].(string)
					stream, _ := application.CompatStreamFlag(raw["stream"])
					initialModel, isStream = strings.TrimPrefix(model, "models/"), stream
					if initialModel == "" && !isStream {
						return
					}
					tracker.SetModel(initialModel, initialModel)
					trace.SetContext(requestID, initialModel, "")
					recordArrival()
				}
			}
			defer func() {
				if resumeW != nil {
					s.endResumeRun(resumeW)
				}
			}()
			defer func() {
				if s.History != nil && tracker != nil {
					outcome := tracker.Outcome()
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
					result := classifyHistoryResult(statusCode, outcome, ctxErr, panicked)
					producerResult := result
					if resumeW == nil && recorder.deliveryErr != nil && result == "success" {
						result = "error"
						if errors.Is(clientCtx.Err(), context.Canceled) || errors.Is(recorder.deliveryErr, io.ErrClosedPipe) {
							result = "cancelled"
						}
						tracker.SetError("Response delivery failed")
					}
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
					snap := tracker.Snapshot()
					now := float64(time.Now().UnixMilli()) / 1000.0
					var storedRaw json.RawMessage
					var clientBody string
					var clientHeaders [][2]string
					var clientHTTPVersion string
					var clientBodyBytes int
					var truncated bool
					if captureClientPayload && len(payload) > 0 {
						clientHeaders = captureClientHeaders(r)
						clientHTTPVersion = r.Proto
						clientBodyBytes = len(payload)
						storedRaw, clientBody, truncated = safeHistoryBody(payload)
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
						Protocol:            proto,
						IsStream:            isStream,
						Result:              result,
						StatusCode:          statusCode,
						ElapsedMs:           new(float64(time.Since(start).Microseconds()) / 1000),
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
						ms := max(0, *rec.ElapsedMs-*rec.FirstContentMs)
						rec.GenerationMs = &ms
					}
					if resumeW == nil && recorder.deliveryErr != nil {
						rec.ProducerResult = producerResult
						rec.DeliveryState = "broken"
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
				logging.HTTPRequest("INFO", "requests", requestID, modelAPI, "%s %s %s", r.Method, r.URL.Path, time.Since(start))
			}()
		}

		defer func() {
			if rec := recover(); rec != nil {
				if rec == http.ErrAbortHandler {
					panic(rec)
				}
				panicked = true
				logging.HTTPRequest("ERROR", "server", requestID, modelAPI, "panic serving %s %s: %v\n%s", r.Method, r.URL.Path, rec, debug.Stack())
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
				} else if isModel && strings.HasPrefix(w.Header().Get("Content-Type"), "text/event-stream") {
					// Do not terminate a partially produced SSE response with a
					// clean HTTP EOF, or leave its prefix replayable as a result.
					if resumeW != nil {
						resumeW.invalidateJournal()
					}
					panic(http.ErrAbortHandler)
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
			var err error
			payload, err = readBody(r)
			switch {
			case err != nil && s.lifetime.Err() != nil:
				const msg = "Service shutting down"
				if tracker != nil {
					tracker.SetError(msg)
				}
				s.writeModelError(w, r, http.StatusServiceUnavailable, msg, "UNAVAILABLE")
				return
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
			r = withRequestBody(r, payload, onCompatParsed)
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
		v := strings.Join(r.Header[k], ", ")
		out = append(out, [2]string{k, logging.DiagnosticHeaderValue(k, v)})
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
	w.Header().Set("Access-Control-Expose-Headers", "X-Request-ID, X-Cache-Replay")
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
		if !readOnly(w, r) {
			return
		}
		// Python serves its index at the exact root regardless of Accept,
		// and falls back to the API message if static files are not installed.
		if s.serveSPA(w, r, "index.html") {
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
		strings.HasPrefix(p, "/docs") || p == "/openapi.json" || strings.HasPrefix(p, "/redoc") || !browserNavigation(r) {
		http.NotFound(w, r)
		return
	}
	if !s.serveSPA(w, r, "index.html") {
		http.NotFound(w, r)
	}
}

// serveSPA returns false without modifying the response if no index exists.
func (s *Server) serveSPA(w http.ResponseWriter, r *http.Request, name string) bool {
	var data []byte
	var err error
	if s.native != nil {
		data, err = fs.ReadFile(nativeUI, "static/"+name)
	} else {
		root, errOpen := os.OpenRoot(s.staticDir())
		if errOpen != nil {
			return false
		}
		defer root.Close()
		data, err = root.ReadFile(name)
	}
	if err != nil {
		return false
	}
	w.Header().Set("Cache-Control", "no-store, no-cache, must-revalidate, max-age=0")
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Content-Length", strconv.Itoa(len(data)))
	if r.Method != http.MethodHead {
		_, _ = w.Write(data)
	}
	return true
}

func (s *Server) serveStatic(w http.ResponseWriter, r *http.Request) {
	if !readOnly(w, r) {
		return
	}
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
	var f fs.File
	var err error
	if s.native != nil {
		f, err = nativeUI.Open("static/" + rel)
	} else {
		root, errOpen := os.OpenRoot(s.staticDir())
		if errOpen != nil {
			http.NotFound(w, r)
			return
		}
		defer root.Close()
		f, err = root.Open(rel)
	}
	if err != nil {
		http.NotFound(w, r)
		return
	}
	defer f.Close()
	fi, err := f.Stat()
	reader, ok := f.(io.ReadSeeker)
	if err != nil || fi.IsDir() || !ok {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", contentType(rel))
	if strings.EqualFold(filepath.Ext(rel), ".html") {
		w.Header().Set("Cache-Control", "no-cache")
	} else {
		w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
	}
	http.ServeContent(w, r, fi.Name(), fi.ModTime(), reader)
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
	if !readOnly(w, r) {
		return
	}
	s.writeJSON(w, 200, map[string]any{"status": "ok"})
}

func (s *Server) writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		if recorder, ok := w.(*statusRecorder); ok && recorder.deliveryErr == nil {
			recorder.deliveryErr = err
		}
	} else if rw, ok := w.(*resumeWriter); ok {
		// A small JSON response can still be buffered in net/http. Flush it
		// before recording the receipt, just like the keepalive and SSE paths.
		_ = rw.FlushError()
	}
}

func (s *Server) writeError(w http.ResponseWriter, status int, message, statusStr string) {
	s.writeJSON(w, status, application.GeminiErrorBody(status, message, statusStr))
}

func (s *Server) writeCompatError(w http.ResponseWriter, r *http.Request, status int, message, _ string) {
	s.writeJSON(w, status, modelErrorBody(r, status, message, ""))
}

func modelErrorBody(r *http.Request, status int, message, statusStr string) map[string]any {
	if strings.HasPrefix(r.URL.Path, "/v1beta/") {
		return application.GeminiErrorBody(status, message, statusStr)
	}
	if isClaudeRequest(r) {
		return application.ClaudeErrorBody(status, message)
	}
	return map[string]any{
		"error": map[string]any{
			"message": message, "type": domain.OpenAIErrorType(status), "param": nil, "code": status,
		},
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
	chars := []rune(strings.TrimSpace(key))
	switch {
	case len(chars) == 0:
		return ""
	case len(chars) < 12:
		return "***"
	case len(chars) < 16:
		return string(chars[:2]) + "***" + string(chars[len(chars)-2:])
	default:
		return string(chars[:6]) + "***" + string(chars[len(chars)-4:])
	}
}

func (s *Server) sessionFingerprint() string {
	sum := sha256.Sum256([]byte(s.Settings.WebPassword))
	return hex.EncodeToString(sum[:8])
}

type persistedSessionsDoc struct {
	Fingerprint string             `json:"fingerprint"`
	Tokens      map[string]float64 `json:"tokens"`
}

// readSessionFile accepts live password-bound Python v1 sessions and the Go
// store, returning only token digests. A read/parse failure is distinct from
// an empty store so a new login cannot destroy sessions during a transient I/O error.
func readSessionFile(path, fp string, now time.Time) (tokens map[string]time.Time, migrate bool, err error) {
	out := map[string]time.Time{}
	b, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return out, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(b, &fields); err != nil {
		return nil, false, err
	}
	if fields == nil {
		return nil, false, errors.New("invalid session store")
	}
	accept := func(digest string, exp float64) {
		expiry := time.Unix(int64(exp), int64((exp-float64(int64(exp)))*1e9))
		if expiry.After(now) {
			out[digest] = expiry
		}
	}
	if _, ok := fields["tokens"]; ok {
		var env persistedSessionsDoc
		if err := json.Unmarshal(b, &env); err != nil {
			return nil, false, err
		}
		if env.Fingerprint == fp {
			for digest, exp := range env.Tokens {
				if decoded, err := hex.DecodeString(digest); err == nil && len(decoded) == sha256.Size {
					accept(digest, exp)
				}
			}
		}
		return out, false, nil
	}
	if raw, ok := fields["sessions"]; ok {
		var version int
		if err := json.Unmarshal(fields["version"], &version); err != nil || version != 1 {
			return nil, false, errors.New("unsupported session store version")
		}
		var items map[string]json.RawMessage
		if err := json.Unmarshal(raw, &items); err != nil {
			return nil, false, err
		}
		for token, entry := range items {
			var meta struct {
				Fingerprint string  `json:"fingerprint"`
				Expiry      float64 `json:"expires_at"`
			}
			if token != "" && json.Unmarshal(entry, &meta) == nil && meta.Fingerprint == fp {
				accept(sessionTokenHash(token), meta.Expiry)
			}
		}
		return out, true, nil
	}
	if _, reserved := fields["version"]; reserved {
		return nil, false, errors.New("unsupported session store version")
	}
	// Older Go port compatibility: a flat map of plaintext token to expiry.
	var legacy map[string]float64
	if err := json.Unmarshal(b, &legacy); err != nil {
		return nil, false, err
	}
	for tok, exp := range legacy {
		if tok != "" {
			accept(sessionTokenHash(tok), exp)
		}
	}
	return out, true, nil
}

func sessionSnapshot(sessions map[string]time.Time) map[string]float64 {
	out := make(map[string]float64, len(sessions))
	for digest, exp := range sessions {
		out[digest] = float64(exp.Unix()) + float64(exp.Nanosecond())/1e9
	}
	return out
}

func trimSessions(sessions map[string]time.Time, now time.Time, maxCount int) {
	for k, exp := range sessions {
		if !exp.After(now) {
			delete(sessions, k)
		}
	}
	for len(sessions) > maxCount {
		var oldestKey string
		var oldestExp time.Time
		for k, exp := range sessions {
			if oldestKey == "" || exp.Before(oldestExp) {
				oldestKey, oldestExp = k, exp
			}
		}
		delete(sessions, oldestKey)
	}
}

// reloadSessions runs under sessionSaveMu. Preserve memory-only sessions if a
// previously unreadable disk store recovered, but never cross password epochs.
func (s *Server) reloadSessions(fp string) {
	now := time.Now()
	loaded, migrate, err := readSessionFile(s.sessionPath, fp, now)
	if err != nil {
		s.sessionLoadFailed = true
		return
	}
	s.mu.Lock()
	if s.sessionLoadFailed && s.sessionFP == fp {
		for k, exp := range s.sessions {
			loaded[k] = exp
		}
	}
	trimSessions(loaded, now, 64)
	s.sessions = loaded
	s.sessionFP = fp
	s.sessionLoadFailed = false
	var snapshot map[string]float64
	if migrate {
		snapshot = sessionSnapshot(loaded)
	}
	s.mu.Unlock()
	if migrate {
		_ = s.persistSessionsLocked(fp, snapshot)
	}
}

func (s *Server) loadSessions() {
	if strings.TrimSpace(s.Settings.WebPassword) == "" {
		return
	}
	s.sessionSaveMu.Lock()
	defer s.sessionSaveMu.Unlock()
	s.reloadSessions(s.sessionFingerprint())
}

func (s *Server) persistSessionsLocked(fp string, tokens map[string]float64) error {
	if s.sessionLoadFailed {
		return errors.New("saved sessions could not be read")
	}
	return accounts.AtomicWriteJSON(s.sessionPath, persistedSessionsDoc{Fingerprint: fp, Tokens: tokens}, true)
}

func (s *Server) issueSession() (string, float64) {
	token := randomHex(32)
	fp := s.sessionFingerprint()
	now := time.Now()
	expires := now.Add(30 * 24 * time.Hour)
	s.sessionSaveMu.Lock()
	defer s.sessionSaveMu.Unlock()
	if s.sessionLoadFailed {
		s.reloadSessions(fp)
	}
	s.mu.Lock()
	if s.sessionFP != "" && s.sessionFP != fp {
		clear(s.sessions)
	}
	s.sessionFP = fp
	trimSessions(s.sessions, now, 63)
	s.sessions[sessionTokenHash(token)] = expires
	tokens := sessionSnapshot(s.sessions)
	s.mu.Unlock()
	// A temporary disk issue must not block login or overwrite unknown old sessions.
	_ = s.persistSessionsLocked(fp, tokens)
	return token, float64(expires.Unix())
}

func (s *Server) revokeSession(token string) error {
	digest := sessionTokenHash(token)
	fp := s.sessionFingerprint()
	s.sessionSaveMu.Lock()
	defer s.sessionSaveMu.Unlock()
	if s.sessionLoadFailed {
		s.reloadSessions(fp)
	}
	s.mu.Lock()
	if s.sessionFP != "" && s.sessionFP != fp {
		clear(s.sessions)
		s.sessionFP = fp
	}
	_, existed := s.sessions[digest]
	if !existed {
		s.mu.Unlock()
		if s.sessionLoadFailed {
			return errors.New("saved sessions could not be read")
		}
		return nil
	}
	tokens := sessionSnapshot(s.sessions)
	delete(tokens, digest)
	s.mu.Unlock()
	// A logout that fails to persist must not confirm revocation. Serialize
	// with other store mutations without holding the general server lock during I/O.
	if err := s.persistSessionsLocked(fp, tokens); err != nil {
		return err
	}
	s.mu.Lock()
	delete(s.sessions, digest)
	s.mu.Unlock()
	return nil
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

type statusRecorder struct {
	http.ResponseWriter
	upload        *pendingUpload
	status        int
	wroteHeader   bool
	deliveryErr   error
	modelDeadline time.Time
	tracker       *requestctx.Tracker
}

func (r *statusRecorder) Unwrap() http.ResponseWriter {
	return r.ResponseWriter
}

// Limit an in-progress generation write by both the send timeout and
// the original request deadline. Do not arm a timer between frames or
// prevent an already timed-out producer from sending its final error.
func (r *statusRecorder) SetWriteDeadline(deadline time.Time) error {
	if total := r.modelDeadline; !total.IsZero() && total.Before(deadline) && time.Now().Before(total) {
		deadline = total
	}
	return http.NewResponseController(r.ResponseWriter).SetWriteDeadline(deadline)
}

// net/http may drain an unread HTTP/1 body before flushing even a rejection.
// Let bytes already in transit arrive so normal clients can reuse the socket,
// but don't wait indefinitely, extend a shorter timeout, or undo shutdown.
func (r *statusRecorder) finishUpload() {
	if r.upload == nil || !r.upload.detach() {
		return
	}
	drain := time.Now().Add(100 * time.Millisecond)
	if deadline := r.upload.deadline; deadline.IsZero() || drain.Before(deadline) {
		_ = http.NewResponseController(r.ResponseWriter).SetReadDeadline(drain)
	}
}

func (r *statusRecorder) WriteHeader(code int) {
	if !r.wroteHeader && code >= 200 {
		r.finishUpload()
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
	if err == nil && n != len(data) {
		err = io.ErrShortWrite
	}
	if err != nil && r.deliveryErr == nil {
		r.deliveryErr = err
	}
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
	err := http.NewResponseController(r.ResponseWriter).Flush()
	if err != nil && !errors.Is(err, http.ErrNotSupported) && r.deliveryErr == nil {
		r.deliveryErr = err
	}
	return err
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
