package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"math"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"aistudioapi/internal/accounts"
	"aistudioapi/internal/config"
	"aistudioapi/internal/history"
	"aistudioapi/internal/logging"
	"aistudioapi/internal/proxybridge"
	"aistudioapi/internal/requestctx"
	"aistudioapi/internal/signatures"
	"aistudioapi/internal/transport"
	"aistudioapi/internal/upstreamdump"
)

type requestObservation struct {
	tracker *requestctx.Tracker
	trace   *signatures.Trace
}

func applyProgress(rec *history.Record, snap requestctx.Progress) {
	if snap.Model != "" {
		rec.Model = snap.Model
	}
	if snap.RequestedModel != "" {
		rec.RequestedModel = snap.RequestedModel
	}
	if snap.Stage != "" {
		rec.Stage = snap.Stage
	}
	rec.AccountID, rec.AccountName = snap.AccountID, snap.AccountName
	rec.FirstByteMs = snap.FirstByteMs
}

func applyRequestProgress(rec *history.Record, snap requestctx.TrackerSnapshot) {
	applyProgress(rec, snap.Progress)
	rec.Proxy, rec.Signer = logging.RedactText(snap.Proxy), logging.RedactText(snap.Signer)
	rec.FinishReason, rec.Error = snap.FinishReason, logging.RedactText(snap.Error)
	rec.FirstThoughtMs, rec.FirstContentMs = snap.FirstThoughtMs, snap.FirstContentMs
	rec.Usage, rec.Events = snap.Usage, snap.Events
	rec.RequestParameters, rec.EffectiveParameters = snap.RequestParameters, snap.EffectiveParameters
	rec.Attempts = make([]history.Attempt, 0, len(snap.Attempts))
	for _, a := range snap.Attempts {
		rec.Attempts = append(rec.Attempts, history.Attempt{
			AccountID: a.AccountID, Proxy: logging.RedactText(a.Proxy), StatusCode: a.StatusCode,
			ErrorCode: a.ErrorCode, Error: a.Error, ElapsedMs: a.ElapsedMs,
		})
	}
}

func (s *Server) liveObservation(rec *history.Record, nowMs int64) requestObservation {
	if (rec.ElapsedMs == nil || *rec.ElapsedMs == 0) && rec.StartedAt > 0 {
		rec.ElapsedMs = new(float64(max(0, nowMs-int64(rec.StartedAt*1000))))
	}
	s.mu.Lock()
	observation := s.activeTrackers[rec.RequestID]
	s.mu.Unlock()
	return observation
}

func (s *Server) applyLiveProgress(rec *history.Record, nowMs int64) {
	observation := s.liveObservation(rec, nowMs)
	if observation.tracker != nil {
		applyRequestProgress(rec, observation.tracker.Snapshot())
	}
	if observation.trace != nil {
		rec.ThoughtSignature = observation.trace.ToDict()
	}
}

func (s *Server) liveSummary(rec *history.Record, nowMs int64) history.RequestSummary {
	tracker := s.liveObservation(rec, nowMs).tracker
	if tracker == nil {
		return rec.Summary()
	}
	progress, attempts, tokens := tracker.LiveSummary()
	applyProgress(rec, progress)
	return rec.SummaryWithUsage(attempts, tokens)
}

// Only finished requests are paginated. Keep field order in sync with
// writeCapturedPage, which streams large pages one record at a time.
type requestList[T any] struct {
	Items    []T `json:"items"`
	Page     int `json:"page,omitempty"`
	PageSize int `json:"page_size,omitempty"`
	Total    int `json:"total"`
}

type accountNames struct{ original, display string }

// Resolve each serving account once per response. A rename or removal between
// rows must not change the same placeholder halfway through a page.
type requestLabels struct {
	store *accounts.Store
	seen  map[string]accountNames
}

func (s *Server) requestAccountLabel(id, recorded string) string {
	return requestLabels{store: s.Store}.resolve(id, recorded)
}

func (l requestLabels) resolve(id, recorded string) string {
	if l.store == nil || id == "" || (recorded != id && strings.Contains(recorded, "@")) {
		return recorded
	}
	names, seen := l.seen[id]
	if !seen {
		if account, ok := l.store.Get(id); ok {
			names = accountNames{original: account.Name, display: account.DisplayName()}
		}
		if l.seen != nil {
			l.seen[id] = names
		}
	}
	// Keep the historical identity of deleted or differently named accounts.
	if names.display == "" {
		return recorded
	}
	placeholder := strings.HasPrefix(recorded, "Google Account (u/") && strings.HasSuffix(recorded, ")")
	if recorded == "" || recorded == id || recorded == names.original || placeholder {
		return names.display
	}
	return recorded
}

func (l requestLabels) prepareSummary(summary *history.RequestSummary) {
	var recorded string
	if summary.AccountName != nil {
		recorded = *summary.AccountName
	}
	if name := l.resolve(summary.AccountID, recorded); name != recorded {
		summary.AccountName = &name
	}
}

func (l requestLabels) prepareDetail(rec *history.Record) {
	rec.AccountName = l.resolve(rec.AccountID, rec.AccountName)
	if total, inferred := requestctx.UsageTotal(rec.Usage); inferred {
		// The active row may still be shared with other readers.
		rec.Usage = maps.Clone(rec.Usage)
		rec.Usage["total_tokens"] = total
	}
}

func inAPIFamily(path, base string) bool {
	return path == base || strings.HasPrefix(path, base+"/")
}

func (s *Server) handleAPI(w http.ResponseWriter, r *http.Request) {
	path := r.URL.Path
	switch {
	case inAPIFamily(path, "/api/accounts"):
		s.requireWebAuth(s.handleAccounts)(w, r)
	case inAPIFamily(path, "/api/logs"):
		s.requireWebAuth(s.handleLogs)(w, r)
	case inAPIFamily(path, "/api/requests"):
		s.requireWebAuth(s.handleRequests)(w, r)
	case inAPIFamily(path, "/api/proxies"):
		s.requireWebAuth(s.handleProxies)(w, r)
	case inAPIFamily(path, "/api/updates"):
		s.requireWebAuth(s.handleUpdates)(w, r)
	case path == "/api/ready":
		if readOnly(w, r) {
			s.requireWebAuth(s.handleReady)(w, r)
		}
	default:
		s.writeJSON(w, 404, map[string]any{"detail": "Not found"})
	}
}

func (s *Server) globalProxyURL() string {
	s.mu.Lock()
	p := strings.TrimSpace(s.Settings.ProxyURL)
	s.mu.Unlock()
	if p != "" {
		return p
	}
	if s.Client != nil && s.Client.Session != nil {
		return s.Client.Session.GlobalProxy()
	}
	return ""
}

func (s *Server) handleReady(w http.ResponseWriter, r *http.Request) {
	available := 0
	enabled, credentialErrors := 0, 0
	all := s.Store.HealthList()
	health := s.Rotator.HealthSummary(all)
	for _, m := range all {
		if !m.Enabled || m.VerificationRequired {
			continue
		}
		enabled++
		if health[m.ID].SessionExpired {
			continue
		}
		if !s.Store.CredentialsReady(m.ID) {
			credentialErrors++
			continue
		}
		available++
	}
	if enabled == 0 && s.Settings.AuthFile != "" {
		if cookies, err := accounts.LoadCookiesFromAuthFile(s.Settings.AuthFile); err == nil && len(cookies) > 0 {
			available = 1
		}
	}
	starting := s.signerStarting.Load()
	signerOK := !starting && s.Signer != nil && s.Signer.Healthy(r.Context())
	ready := available > 0 && signerOK
	status := 200
	if !ready {
		status = 503
	}
	w.Header().Set("Cache-Control", "no-store")
	s.writeJSON(w, status, map[string]any{
		"ready": ready, "available_accounts": available, "signer_ok": signerOK,
		"enabled_accounts": enabled, "credential_errors": credentialErrors,
		"signer_starting": starting, "history_enabled": s.Settings.RequestHistory,
		"history_days": s.Settings.HistoryDays, "history_max_rows": s.Settings.HistoryMaxRows, "max_concurrent_requests": s.Settings.MaxConcurrentRequests,
		"inflight_memory_bytes": s.Settings.InflightMemoryBytes, "request_timeout": s.Settings.RequestTimeout,
	})
}

// Local report collections support clearing; their individual views are read-only.
func (s *Server) allowReportMethod(w http.ResponseWriter, r *http.Request, canDelete bool) bool {
	if r.Method == http.MethodGet || canDelete && r.Method == http.MethodDelete {
		return true
	}
	allow := "GET"
	if canDelete {
		allow = "GET, DELETE"
	}
	w.Header().Set("Allow", allow)
	s.writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"detail": "Method not allowed"})
	return false
}

func (s *Server) handleRequests(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if s.History == nil {
		s.writeJSON(w, 503, map[string]any{"detail": "请求历史存储未初始化"})
		return
	}
	labels := requestLabels{store: s.Store, seen: make(map[string]accountNames)}
	path := strings.TrimPrefix(r.URL.Path, "/api/requests")
	collection := path == "" || path == "/"
	if !s.allowReportMethod(w, r, collection || path == "/upstream-snapshots") {
		return
	}
	switch {
	case collection:
		if r.Method == http.MethodDelete {
			if r.URL.RawQuery != "" {
				s.writeError(w, 400, "clearing history does not accept filters", "INVALID_ARGUMENT")
				return
			}
			removed, err := s.History.ClearContext(r.Context())
			if err != nil {
				s.writeHistoryError(w, r.Context(), err, "无法清空请求历史")
				return
			}
			s.writeJSON(w, 200, map[string]any{"removed": removed})
			return
		}
		query := parseOperationalQuery(r)
		page := query.intRange("page", 1, 1, math.MaxInt)
		pageSize := query.intRange("page_size", 50, 1, 200)
		filters := s.requestHistoryFilters(query)
		summaryOnly := query.boolean("summary")
		if !s.validOperationalQuery(w, query) {
			return
		}
		if summaryOnly {
			items, total, err := s.History.QuerySummaryPage(r.Context(), page, pageSize, filters)
			if err != nil {
				s.writeHistoryError(w, r.Context(), err, "无法读取请求历史摘要")
				return
			}
			for i := range items {
				labels.prepareSummary(&items[i])
			}
			s.writeReportJSON(w, r, requestList[history.RequestSummary]{items, page, pageSize, total})
			return
		}
		items, total, err := s.History.QueryPage(r.Context(), page, pageSize, filters)
		if err != nil {
			s.writeHistoryError(w, r.Context(), err, "无法读取请求历史")
			return
		}
		captureBytes := 0
		for i := range items {
			labels.prepareDetail(&items[i])
			captureBytes += len(items[i].Payload) + len(items[i].ClientBody)
		}
		result := requestList[history.Record]{items, page, pageSize, total}
		// Keep the ordinary path for pages with at most 256 KiB of captured data.
		const streamCapturedPageBytes = 256 << 10
		if len(items) > 1 && captureBytes > streamCapturedPageBytes {
			s.writeDownload(w, r, func(out http.ResponseWriter) {
				writeCapturedPage(out, result)
			})
			return
		}
		s.writeReportJSON(w, r, result)
	case path == "/active":
		query := parseOperationalQuery(r)
		summaryOnly := query.boolean("summary")
		if !s.validOperationalQuery(w, query) {
			return
		}
		active := s.History.Active()
		nowMs := time.Now().UnixMilli()
		if summaryOnly {
			out := make([]history.RequestSummary, len(active))
			for i := range active {
				out[i] = s.liveSummary(&active[i], nowMs)
				labels.prepareSummary(&out[i])
			}
			s.writeReportJSON(w, r, requestList[history.RequestSummary]{Items: out, Total: len(out)})
			return
		}
		for i := range active {
			s.applyLiveProgress(&active[i], nowMs)
			labels.prepareDetail(&active[i])
		}
		s.writeReportJSON(w, r, requestList[history.Record]{Items: active, Total: len(active)})
	case path == "/stats":
		// Dashboard metrics: latency percentiles, token totals and series.
		query := parseOperationalQuery(r)
		since, until := query.nonnegative("since"), query.nonnegative("until")
		lookback := query.intRange("lookback_hours", 24, 1, 336)
		if !s.validOperationalQuery(w, query) {
			return
		}
		result, err := s.History.DashboardMetricsContext(r.Context(), since, until, lookback, query.values["model"], query.values["account_id"])
		if err != nil {
			if errors.Is(err, history.ErrBadRange) {
				s.writeJSON(w, 400, map[string]any{"message": err.Error(), "type": "bad_request"})
				return
			}
			s.writeHistoryError(w, r.Context(), err, "无法读取请求统计")
			return
		}
		s.writeReportJSON(w, r, result)
	case path == "/options":
		options, err := s.History.ModelKeyOptionsContext(r.Context())
		if err != nil {
			s.writeHistoryError(w, r.Context(), err, "无法读取请求筛选选项")
			return
		}
		if s.Store != nil {
			options["accounts"] = s.Store.Labels()
		}
		keyNames := map[string]string{"admin": "管理员"}
		for _, item := range config.APIKeyItems() {
			if item.Key != "" {
				keyNames[hashKey(item.Key)] = item.Name
			}
		}
		options["key_names"] = keyNames
		if s.Settings != nil && s.Settings.HistoryMaxRows > 0 {
			options["history_max_rows"] = s.Settings.HistoryMaxRows
		}
		s.writeReportJSON(w, r, options)
	case path == "/export":
		s.handleHistoryExport(w, r)
	case path == "/upstream-snapshots":
		if r.Method == http.MethodDelete {
			scope := clearOption(r.URL.RawQuery, "scope", "all")
			if scope != "all" && scope != "success" {
				s.writeJSON(w, 400, map[string]any{"detail": "scope must be all or success"})
				return
			}
			s.writeJSON(w, 200, map[string]any{"ok": true, "scope": scope, "removed": upstreamdump.Clear(scope)})
			return
		}
		s.handleSnapshotInventory(w, r)
	default:
		id, action, hasAction := strings.Cut(strings.TrimPrefix(path, "/"), "/")
		if strings.HasPrefix(id, "req_") && !strings.Contains(action, "/") {
			if !upstreamdump.IsValidRequestID(id) {
				s.writeJSON(w, 400, map[string]any{"detail": "无效的请求 ID"})
				return
			}
			rec, found, err := s.History.GetContext(r.Context(), id)
			if err != nil {
				s.writeHistoryError(w, r.Context(), err, "无法读取请求记录")
				return
			}
			if !found {
				s.writeJSON(w, 404, map[string]any{"detail": "请求记录不存在或已过保留期"})
				return
			}
			switch {
			case !hasAction:
				if rec.Result == "running" {
					s.applyLiveProgress(&rec, time.Now().UnixMilli())
				}
				labels.prepareDetail(&rec)
				s.writeReportJSON(w, r, rec)
				return
			case action == "payload":
				s.handleRequestPayload(w, r, rec)
				return
			case action == "upstream":
				query := parseOperationalQuery(r)
				download := query.boolean("download")
				if !s.validOperationalQuery(w, query) {
					return
				}
				if download {
					file, err := upstreamdump.OpenFile(id)
					if err != nil {
						s.writeJSON(w, 404, map[string]any{"detail": "此请求无上游交换快照"})
						return
					}
					defer file.Close()
					info, err := file.Stat()
					if err != nil {
						s.writeJSON(w, 500, map[string]any{"detail": "无法读取上游交换快照"})
						return
					}
					w.Header().Set("Content-Type", "application/json")
					w.Header().Set("Content-Disposition", "attachment; filename=\""+filepath.Base(file.Name())+"\"")
					s.writeDownload(w, r, func(out http.ResponseWriter) {
						http.ServeContent(out, r, file.Name(), info.ModTime(), file)
					})
					return
				}
				snapshot, ok := upstreamdump.ReadPreview(id)
				if !ok {
					s.writeJSON(w, 200, map[string]any{
						"available":       false,
						"note":            "此请求无上游交换快照",
						"sampled_running": rec.Result == "running",
					})
					return
				}
				// The parallel detail read may see a newer record. Only the
				// history lookup, not the archive file, owns this marker.
				snapshot["sampled_running"] = rec.Result == "running"
				s.writeReportJSON(w, r, snapshot)
				return
			}
		}
		s.writeJSON(w, 404, map[string]any{"detail": "Not found"})
	}
}

func (s *Server) handleSnapshotInventory(w http.ResponseWriter, r *http.Request) {
	ctx, done := s.reportContext(r.Context())
	defer done()

	stats, err := upstreamdump.Stats(ctx)
	switch {
	case s.lifetime.Err() != nil:
		s.writeJSON(w, http.StatusServiceUnavailable, map[string]string{"detail": "服务正在关闭"})
	case errors.Is(ctx.Err(), context.DeadlineExceeded):
		s.writeJSON(w, http.StatusGatewayTimeout, map[string]string{"detail": "读取快照库存超时"})
	case ctx.Err() != nil:
		// A disconnected client has no use for a (possibly partial) count.
		return
	case err != nil:
		s.writeJSON(w, http.StatusInternalServerError, map[string]string{"detail": "无法读取快照库存"})
	default:
		s.writeJSON(w, http.StatusOK, struct {
			upstreamdump.Inventory
			Keep int `json:"keep"`
		}{stats, config.Logging().UpstreamSnapshotKeep})
	}
}

// Consume this private page after the read transaction closes. Encode one
// record at a time to avoid a page-sized JSON buffer during a slow download.
// Match writeReportJSON's envelope, escaping and field order.
func writeCapturedPage(w http.ResponseWriter, result requestList[history.Record]) {
	items := result.Items
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	var buf bytes.Buffer
	flush := func() {
		if _, err := buf.WriteTo(w); err != nil {
			panic(http.ErrAbortHandler)
		}
	}
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	buf.WriteString(`{"items":[`)
	for i := range items {
		if i != 0 {
			buf.WriteByte(',')
		}
		if err := enc.Encode(&items[i]); err != nil {
			panic(http.ErrAbortHandler)
		}
		items[i] = history.Record{} // Release this row before a potentially blocking write.
		buf.Truncate(buf.Len() - 1) // Encode appends a newline.
		if buf.Len() >= downloadChunkBytes && i+1 < len(items) {
			flush()
		}
	}
	fmt.Fprintf(&buf, `],"page":%d,"page_size":%d,"total":%d}`+"\n", result.Page, result.PageSize, result.Total)
	flush()
}

func (s *Server) writeHistoryError(w http.ResponseWriter, ctx context.Context, err error, detail string) {
	switch {
	case errors.Is(err, context.DeadlineExceeded), errors.Is(ctx.Err(), context.DeadlineExceeded):
		s.writeJSON(w, http.StatusGatewayTimeout, map[string]any{"detail": detail + "，操作超时"})
	case errors.Is(err, context.Canceled), errors.Is(ctx.Err(), context.Canceled):
		return
	default:
		logging.Warning("history", "%s: %v", detail, err)
		s.writeJSON(w, http.StatusInternalServerError, map[string]any{"detail": detail})
	}
}

func (s *Server) requestHistoryFilters(query *operationalQuery) history.QueryFilters {
	filters := history.QueryFilters{
		Retried: query.boolean("retried"),
		Model:   query.values["model"], AccountID: query.values["account_id"], KeyID: query.values["key_id"],
		Result: query.values["result"], Search: query.historySearch(), Protocol: query.values["protocol"],
		MinElapsed: query.nonnegative("min_elapsed_ms"),
		Since:      query.nonnegative("since"), Until: query.nonnegative("until"),
	}
	if query.err == nil && s.Store != nil && filters.Search != "" {
		term := strings.ToLower(filters.Search)
		for _, account := range s.Store.Labels() {
			if strings.Contains(strings.ToLower(account.Name), term) {
				filters.SearchAccountIDs = append(filters.SearchAccountIDs, account.ID)
			}
		}
	}
	return filters
}

func (s *Server) handleHistoryExport(w http.ResponseWriter, r *http.Request) {
	query := parseOperationalQuery(r)
	filters := s.requestHistoryFilters(query)
	itemsOnly := query.boolean("items_only")
	if !s.validOperationalQuery(w, query) {
		return
	}
	ctx, done := s.reportContext(r.Context())
	defer done()
	if !s.reportReady(w, ctx) {
		return
	}
	if !s.exporting.CompareAndSwap(false, true) {
		w.Header().Set("Retry-After", "1")
		s.writeJSON(w, 429, map[string]any{"detail": "已有历史导出正在进行"})
		return
	}
	defer s.exporting.Store(false)

	file, err := os.CreateTemp(s.Settings.DataDir, ".history-export-*.json")
	if err != nil {
		s.writeJSON(w, 500, map[string]any{"detail": "无法创建历史导出文件"})
		return
	}
	defer os.Remove(file.Name())
	defer file.Close()

	result, err := s.History.Export(ctx, file, filters, itemsOnly, s.Settings.HistoryExportMaxBytes)
	if !s.reportReady(w, ctx) {
		return
	}
	if err != nil {
		s.writeHistoryError(w, ctx, err, "无法导出请求历史")
		return
	}
	size, err := file.Seek(0, io.SeekCurrent)
	if err != nil {
		s.writeJSON(w, 500, map[string]any{"detail": "无法读取历史导出文件"})
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Content-Length", strconv.FormatInt(size, 10))
	w.Header().Set("X-AIStudio-Export-Count", strconv.Itoa(result.Count))
	w.Header().Set("X-AIStudio-Export-Total", strconv.Itoa(result.Total))
	if result.Truncated {
		w.Header().Set("X-AIStudio-Export-Truncated", "true")
	}
	s.writeDownloadContext(ctx, w, func(out http.ResponseWriter) {
		if n, err := io.Copy(out, io.NewSectionReader(file, 0, size)); err != nil || n != size {
			panic(http.ErrAbortHandler)
		}
	})
}

// Large log pages, request details and snapshot downloads can block on the
// same client backpressure as an export. Do not arm a timer during a DB read.
func (s *Server) writeReportJSON(w http.ResponseWriter, r *http.Request, v any) {
	s.writeDownload(w, r, func(out http.ResponseWriter) {
		out.Header().Set("Content-Type", "application/json")
		enc := json.NewEncoder(out)
		enc.SetEscapeHTML(false)
		// Encode marshals before its first write. downloadWriter aborts on
		// write failures instead of returning them, so any returned error
		// here precedes the implicit 200 and can still be answered.
		if err := enc.Encode(v); err != nil {
			out.Header().Del("Content-Disposition")
			s.writeJSON(out, http.StatusInternalServerError, map[string]string{"detail": "无法编码报告"})
		}
	})
}

func (s *Server) writeDownload(w http.ResponseWriter, r *http.Request, send func(http.ResponseWriter)) {
	s.serveReport(w, r, func(ctx context.Context) { s.writeDownloadContext(ctx, w, send) })
}

// Reports end on either a canceled request or server shutdown.
func (s *Server) reportContext(parent context.Context) (context.Context, func()) {
	ctx, cancel := context.WithCancel(parent)
	stop := context.AfterFunc(s.lifetime, cancel)
	return ctx, func() { stop(); cancel() }
}

func (s *Server) serveReport(w http.ResponseWriter, r *http.Request, send func(context.Context)) {
	ctx, done := s.reportContext(r.Context())
	defer done()
	if s.reportReady(w, ctx) {
		send(ctx)
	}
}

// Before committing report headers, distinguish shutdown from a canceled client.
func (s *Server) reportReady(w http.ResponseWriter, ctx context.Context) bool {
	if s.lifetime.Err() != nil {
		w.Header().Del("Content-Disposition")
		s.writeJSON(w, http.StatusServiceUnavailable, map[string]string{"detail": "服务正在关闭"})
	} else if err := ctx.Err(); err != nil {
		w.Header().Del("Content-Disposition")
		s.writeHistoryError(w, ctx, err, "无法发送记录")
	} else {
		return true
	}
	return false
}

// watchWriteDeadline bounds each management stream write and interrupts a
// stalled socket on cancellation. Stop the watcher before ServeHTTP returns.
// An idle HTTP/2 stream must not be reset when shutdown begins.
func (s *Server) watchWriteDeadline(ctx context.Context, w http.ResponseWriter, fallback time.Duration) (set func(bool) error, cleanup func()) {
	sendTimeout := s.streamSendTimeout()
	if sendTimeout <= 0 {
		sendTimeout = fallback
	}
	controller := http.NewResponseController(w)
	requestDeadline, _ := ctx.Deadline()

	// A slow but progressing download may take longer than one write. Renew
	// only the stall timer, never the overall request or shutdown deadline.
	var deadlineMu sync.Mutex
	var writing bool
	interrupted := make(chan struct{})
	stop := context.AfterFunc(ctx, func() {
		defer close(interrupted)
		deadlineMu.Lock()
		defer deadlineMu.Unlock()
		if writing {
			_ = controller.SetWriteDeadline(time.Now())
		}
	})
	cleanup = func() {
		if !stop() {
			<-interrupted
		}
	}

	set = func(arm bool) error {
		deadlineMu.Lock()
		defer deadlineMu.Unlock()
		if err := ctx.Err(); err != nil {
			return err
		}
		writing = arm
		var deadline time.Time
		if arm {
			deadline = time.Now().Add(sendTimeout)
			if !requestDeadline.IsZero() && requestDeadline.Before(deadline) {
				deadline = requestDeadline
			}
		}
		// Middleware and tests may provide a writer without deadlines.
		err := controller.SetWriteDeadline(deadline)
		if errors.Is(err, http.ErrNotSupported) {
			return nil
		}
		return err
	}
	return set, cleanup
}

const downloadChunkBytes = 32 << 10

type downloadWriter struct {
	http.ResponseWriter
	setDeadline func(bool) error
}

// A JSON write may contain an entire report. Renew the stall
// timeout in the same sized chunks as a file copy, retaining the total limit.
func (w downloadWriter) Write(p []byte) (int, error) {
	for part := range slices.Chunk(p, downloadChunkBytes) {
		// Cancellation between chunks doesn't interrupt a socket write. An
		// ordinary return would finish the truncated response with a clean EOF.
		if err := w.setDeadline(true); err != nil {
			panic(http.ErrAbortHandler)
		}
		if n, err := w.ResponseWriter.Write(part); err != nil || n != len(part) {
			panic(http.ErrAbortHandler)
		}
		_ = w.setDeadline(false)
	}
	return len(p), nil
}

func (s *Server) writeDownloadContext(ctx context.Context, w http.ResponseWriter, send func(http.ResponseWriter)) {
	setDeadline, stop := s.watchWriteDeadline(ctx, w, 30*time.Second)
	defer stop()
	send(downloadWriter{w, setDeadline})
	// A buffered writer may report a partial transfer only on its final flush.
	if err := setDeadline(true); err != nil {
		panic(http.ErrAbortHandler)
	}
	if err := http.NewResponseController(w).Flush(); err != nil && !errors.Is(err, http.ErrNotSupported) {
		panic(http.ErrAbortHandler)
	}
	_ = setDeadline(false)
}

func (s *Server) handleRequestPayload(w http.ResponseWriter, r *http.Request, rec history.Record) {
	query := parseOperationalQuery(r)
	isDownload, preview := query.boolean("download"), query.boolean("preview")
	if !s.validOperationalQuery(w, query) {
		return
	}
	legacy := false
	if rec.ClientBody == "" && len(rec.Payload) == 0 && rec.ClientBodyBytes == 0 && s.legacyCaptureEnabled(r) {
		if !s.readingLegacyCapture.CompareAndSwap(false, true) {
			w.Header().Set("Retry-After", "1")
			s.writeJSON(w, http.StatusTooManyRequests, map[string]any{"detail": "已有历史转储正在读取"})
			return
		}
		func() {
			defer s.readingLegacyCapture.Store(false)
			rec, legacy = readLegacyCapture(s.legacyCaptureDir(), rec)
		}()
	}
	body := maskedClientBody(rec.Payload, rec.ClientBody)
	if len(body) == 0 {
		if isDownload {
			s.writeJSON(w, 404, map[string]any{"detail": "此请求无保存的客户端请求体"})
			return
		}
		note := "此请求未采集客户端原始请求。可在「设置 → 日志与调试」中开启「保存客户端原始请求」以采集后续请求。"
		if rec.ClientBodyTruncated {
			note = "此请求正文超过当时保留上限，未保存正文。"
		} else if rec.ClientBodyBytes > 0 {
			note = "此请求正文无法安全解析为有效 UTF-8 JSON，未保存正文。"
		}
		response := map[string]any{"available": false, "note": note}
		if preview {
			response["sampled_running"] = rec.Result == "running"
		}
		s.writeJSON(w, 200, response)
		return
	}
	headers := make([][2]string, 0, len(rec.ClientHeaders))
	for _, h := range rec.ClientHeaders {
		val := logging.DiagnosticHeaderValue(h[0], h[1])
		headers = append(headers, [2]string{h[0], val})
	}
	bodyBytes := rec.ClientBodyBytes
	if bodyBytes == 0 {
		bodyBytes = len(body)
	}
	const previewLimit = 32 << 10
	previewTruncated := !isDownload && preview && len(body) > previewLimit
	if previewTruncated {
		cut := previewLimit
		for cut > 0 && !utf8.RuneStart(body[cut]) {
			cut--
		}
		body = body[:cut]
	}
	clientReq := map[string]any{
		"source":            "client",
		"method":            rec.Method,
		"target":            rec.Path,
		"http_version":      rec.ClientHTTPVersion,
		"headers":           headers,
		"body":              string(body),
		"body_encoding":     "utf-8",
		"body_bytes":        bodyBytes,
		"complete":          !rec.ClientBodyTruncated,
		"truncated":         rec.ClientBodyTruncated,
		"preview_truncated": previewTruncated,
	}
	if isDownload {
		w.Header().Set("Content-Disposition", `attachment; filename="`+filepath.Base(rec.RequestID)+`.client.json"`)
		s.writeReportJSON(w, r, clientReq)
		return
	}
	var parsedBody json.RawMessage
	// A numeric prefix can be valid JSON without representing the captured value.
	if !rec.ClientBodyTruncated && !previewTruncated && json.Valid(body) {
		parsedBody = body
	}
	note := "已保存客户端请求正文（鉴权凭据与敏感字段已脱敏）。"
	if legacy {
		note = "只读旧版请求副本（已脱敏并重新序列化，不是客户端原文）。"
	}
	response := map[string]any{
		"available": true,
		"note":      note,
		"payload": map[string]any{
			"client_request":         clientReq,
			"body":                   parsedBody,
			"request_body_truncated": rec.ClientBodyTruncated,
		},
	}
	if preview {
		response["sampled_running"] = rec.Result == "running"
	}
	s.writeReportJSON(w, r, response)
}

type proxyAccountStatus struct {
	AccountID string `json:"account_id"`
	Enabled   bool   `json:"enabled"`
	Name      string `json:"name"`
	Proxy     string `json:"proxy"`
	Source    string `json:"source"`
}

func (s *Server) handleProxies(w http.ResponseWriter, r *http.Request) {
	path := strings.TrimPrefix(r.URL.Path, "/api/proxies")
	if path == "" && r.Method == http.MethodGet {
		globalProxy := s.globalProxyURL()
		display := logging.RedactText(globalProxy)
		source := "direct"
		if globalProxy != "" {
			source = "global"
		}
		accs := []proxyAccountStatus{}
		if s.Store != nil {
			accs = accounts.ProjectList(s.Store, func(m accounts.Meta) proxyAccountStatus {
				row := proxyAccountStatus{AccountID: m.ID, Enabled: m.Enabled, Name: m.Name, Proxy: display, Source: source}
				if m.ProxyURL != nil {
					if proxy := strings.TrimSpace(*m.ProxyURL); proxy != "" {
						row.Proxy, row.Source = logging.RedactText(proxy), "account"
					}
				}
				return row
			})
		}
		signerURL := ""
		if s.Signer != nil {
			signerURL = s.Signer.ServerURL()
		}
		s.writeJSON(w, 200, map[string]any{
			"global_proxy": display,
			"signer":       logging.RedactText(signerURL),
			"bridge":       proxybridge.Stats(),
			"accounts":     accs,
		})
		return
	}
	if path == "/global" && r.Method == http.MethodPut {
		s.handleProxiesGlobal(w, r)
		return
	}
	if path == "/test" && r.Method == http.MethodPost {
		var body struct {
			AccountID string  `json:"account_id"`
			ProxyURL  *string `json:"proxy_url"`
		}
		if err := decodeBody(r, &body); err != nil {
			s.writeJSON(w, 400, map[string]any{"detail": "invalid request body"})
			return
		}
		proxy := s.globalProxyURL()
		if body.AccountID != "" {
			if s.Store == nil {
				s.writeJSON(w, 404, map[string]any{"detail": "账号不存在"})
				return
			}
			m, ok := s.Store.Get(body.AccountID)
			if !ok {
				s.writeJSON(w, 404, map[string]any{"detail": "账号不存在"})
				return
			}
			proxy = s.effectiveAccountProxy(m)
		} else if body.ProxyURL != nil {
			proxy = strings.TrimSpace(*body.ProxyURL)
		}
		if proxy != "" && !validProxy(proxy) {
			s.writeJSON(w, 400, map[string]any{"detail": "代理地址无效"})
			return
		}
		// turn/turns/sstp need the bridge subprocess converted to a
		// local SOCKS5 first; a cold-start failure returns the
		// actionable Chinese guidance (fail-closed, no silent direct
		// fallback that would leak the real IP).
		effective, err := proxybridge.Resolve(transport.NormalizeProxyURL(proxy))
		if err != nil {
			s.writeJSON(w, 400, map[string]any{"detail": logging.RedactText(err.Error())})
			return
		}
		client, cleanup, err := newProbeHTTPClient(effective)
		if err != nil {
			s.writeJSON(w, 400, map[string]any{"detail": logging.RedactText(err.Error())})
			return
		}
		defer cleanup()

		checks := make([]map[string]any, 3)
		targets := []struct {
			name string
			url  string
		}{
			{name: "Google 网络", url: "https://www.google.com/generate_204"},
			{name: "AI Studio", url: "https://aistudio.google.com/"},
			{name: "出口 IP", url: "https://api.ipify.org?format=json"},
		}
		var wg sync.WaitGroup
		for i, target := range targets {
			wg.Add(1)
			go func(idx int, name, rawURL string) {
				defer wg.Done()
				start := time.Now()
				entry := map[string]any{"name": name}
				req, reqErr := http.NewRequestWithContext(r.Context(), http.MethodGet, rawURL, nil)
				if reqErr != nil {
					entry["ok"] = false
					entry["error"] = logging.RedactText(reqErr.Error())
					entry["elapsed_ms"] = float64(time.Since(start).Microseconds()) / 1000.0
					checks[idx] = entry
					return
				}
				resp, doErr := client.Do(req)
				if doErr != nil {
					entry["ok"] = false
					errMsg := logging.RedactText(doErr.Error())
					if len(errMsg) > 300 {
						errMsg = errMsg[:300]
					}
					entry["error"] = errMsg
					entry["elapsed_ms"] = float64(time.Since(start).Microseconds()) / 1000.0
					checks[idx] = entry
					return
				}
				bodyBytes, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
				resp.Body.Close()
				ok := resp.StatusCode < 400
				entry["ok"] = ok
				entry["status_code"] = resp.StatusCode
				if name == "出口 IP" && ok {
					var ipDoc struct {
						IP string `json:"ip"`
					}
					if json.Unmarshal(bodyBytes, &ipDoc) == nil && strings.TrimSpace(ipDoc.IP) != "" {
						ip := strings.TrimSpace(ipDoc.IP)
						if len(ip) > 64 {
							ip = ip[:64]
						}
						entry["ip"] = ip
					}
				}
				entry["elapsed_ms"] = float64(time.Since(start).Microseconds()) / 1000.0
				checks[idx] = entry
			}(i, target.name, target.url)
		}
		wg.Wait()
		allOK := true
		for _, c := range checks {
			if ok, _ := c["ok"].(bool); !ok {
				allOK = false
			}
		}
		s.writeJSON(w, 200, map[string]any{
			"proxy":           logging.RedactText(proxy),
			"effective_proxy": logging.RedactText(effective),
			"checks":          checks,
			"ok":              allOK,
		})
		return
	}
	s.writeJSON(w, 404, map[string]any{"detail": "Not found"})
}

func newProbeHTTPClient(proxy string) (*http.Client, func(), error) {
	tr := &http.Transport{}
	if proxy != "" {
		normalized := proxy
		if strings.HasPrefix(strings.ToLower(normalized), "socks5h://") {
			normalized = "socks5://" + normalized[len("socks5h://"):]
		}
		u, err := url.Parse(normalized)
		if err != nil || u.Scheme == "" || u.Host == "" {
			return nil, func() {}, err
		}
		tr.Proxy = http.ProxyURL(u)
	}
	client := &http.Client{
		Timeout: 8 * time.Second, Transport: tr,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	return client, tr.CloseIdleConnections, nil
}
