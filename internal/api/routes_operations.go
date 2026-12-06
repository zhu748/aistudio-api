package api

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"aistudioapi/internal/accounts"
	"aistudioapi/internal/config"
	"aistudioapi/internal/history"
	"aistudioapi/internal/logging"
	"aistudioapi/internal/proxybridge"
	"aistudioapi/internal/transport"
	"aistudioapi/internal/upstreamdump"
)

func (s *Server) handleAPI(w http.ResponseWriter, r *http.Request) {
	path := r.URL.Path
	switch {
	case strings.HasPrefix(path, "/api/accounts"):
		s.requireWebAuth(s.handleAccounts)(w, r)
	case strings.HasPrefix(path, "/api/logs"):
		s.requireWebAuth(s.handleLogs)(w, r)
	case strings.HasPrefix(path, "/api/requests"):
		s.requireWebAuth(s.handleRequests)(w, r)
	case strings.HasPrefix(path, "/api/proxies"):
		s.requireWebAuth(s.handleProxies)(w, r)
	case path == "/api/ready":
		s.handleReady(w, r)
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
	hasEnabled := false
	var health map[string]map[string]any
	if s.Rotator != nil {
		health = s.Rotator.HealthSummary()
	}
	for _, m := range s.Store.List() {
		if !m.Enabled || m.VerificationRequired {
			continue
		}
		hasEnabled = true
		if health != nil {
			if h, ok := health[m.ID]; ok {
				if expired, _ := h["session_expired"].(bool); expired {
					continue
				}
			}
		}
		available++
	}
	if !hasEnabled && s.Settings.AuthFile != "" {
		if cookies, err := accounts.LoadCookiesFromAuthFile(s.Settings.AuthFile); err == nil && len(cookies) > 0 {
			available = 1
		}
	}
	ready := available > 0
	signerOK := s.Signer != nil && s.Signer.Healthy(r.Context())
	if !signerOK {
		ready = false
	}
	status := 200
	if !ready {
		status = 503
	}
	w.Header().Set("Cache-Control", "no-store")
	s.writeJSON(w, status, map[string]any{
		"ready": ready, "available_accounts": available, "signer_ok": signerOK,
		"signer_starting": false, "history_enabled": s.Settings.RequestHistory,
		"history_days": s.Settings.HistoryDays, "max_concurrent_requests": s.Settings.MaxConcurrentRequests,
		"inflight_memory_bytes": s.Settings.InflightMemoryBytes, "request_timeout": s.Settings.RequestTimeout,
	})
}

func queryBoolPtr(r *http.Request, key string) *bool {
	raw := strings.ToLower(strings.TrimSpace(r.URL.Query().Get(key)))
	switch raw {
	case "1", "true", "yes":
		v := true
		return &v
	case "0", "false", "no":
		v := false
		return &v
	default:
		return nil
	}
}

func (s *Server) handleRequests(w http.ResponseWriter, r *http.Request) {
	if s.History == nil {
		s.writeJSON(w, 503, map[string]any{"detail": "请求历史存储未初始化"})
		return
	}
	path := strings.TrimPrefix(r.URL.Path, "/api/requests")
	switch {
	case path == "" || path == "/":
		if r.Method == http.MethodDelete {
			removed, err := s.History.ClearContext(r.Context())
			if err != nil {
				s.writeHistoryError(w, r.Context(), err, "无法清空请求历史")
				return
			}
			s.writeJSON(w, 200, map[string]any{"removed": removed})
			return
		}
		if r.Method != http.MethodGet {
			s.writeJSON(w, 405, map[string]any{"detail": "Method not allowed"})
			return
		}
		page := queryInt(r, "page", 1, 1, 100000)
		pageSize := queryInt(r, "page_size", 50, 1, 200)
		filters := requestHistoryFilters(r)
		if summaryOnly := queryBoolPtr(r, "summary"); summaryOnly != nil && *summaryOnly {
			items, total, err := s.History.QuerySummaries(r.Context(), page, pageSize, filters)
			if err != nil {
				s.writeHistoryError(w, r.Context(), err, "无法读取请求历史摘要")
				return
			}
			s.writeJSON(w, 200, map[string]any{"items": items, "total": total, "page": page, "page_size": pageSize})
			return
		}
		items, total, err := s.History.QueryPage(r.Context(), page, pageSize, filters)
		if err != nil {
			s.writeHistoryError(w, r.Context(), err, "无法读取请求历史")
			return
		}
		s.writeJSON(w, 200, map[string]any{"items": items, "total": total, "page": page, "page_size": pageSize})
	case path == "/active":
		if r.Method != http.MethodGet {
			s.writeJSON(w, 405, map[string]any{"detail": "Method not allowed"})
			return
		}
		active := s.History.Active()
		out := make([]map[string]any, 0, len(active))
		nowMs := time.Now().UnixMilli()
		for _, item := range active {
			s.mu.Lock()
			tracker := s.activeTrackers[item.RequestID]
			s.mu.Unlock()
			if tracker != nil {
				snap := tracker.Snapshot()
				if snap.Model != "" {
					item.Model = snap.Model
				}
				if snap.RequestedModel != "" {
					item.RequestedModel = snap.RequestedModel
				}
				if snap.AccountID != "" {
					item.AccountID = snap.AccountID
				}
				if snap.AccountName != "" {
					item.AccountName = snap.AccountName
				}
				if snap.Stage != "" {
					item.Stage = snap.Stage
				}
				if snap.FirstByteMs != nil {
					item.FirstByteMs = snap.FirstByteMs
				}
				if len(snap.Attempts) > 0 {
					attempts := make([]history.Attempt, 0, len(snap.Attempts))
					for _, a := range snap.Attempts {
						attempts = append(attempts, history.Attempt{
							ErrorCode:  a.ErrorCode,
							AccountID:  a.AccountID,
							Proxy:      logging.RedactText(a.Proxy),
							StatusCode: a.StatusCode,
							ElapsedMs:  a.ElapsedMs,
							Error:      a.Error,
						})
					}
					item.Attempts = attempts
				}
			}
			if item.ElapsedMs == 0 && item.StartedAt > 0 {
				elapsed := nowMs - int64(item.StartedAt*1000)
				if elapsed > 0 {
					item.ElapsedMs = elapsed
				}
			}
			out = append(out, item.Summary())
		}
		s.writeJSON(w, 200, map[string]any{"items": out, "total": len(out)})
	case path == "/stats":
		if r.Method != http.MethodGet {
			s.writeJSON(w, 405, map[string]any{"detail": "Method not allowed"})
			return
		}
		// Dashboard metrics: latency percentiles, token totals and series.
		since := queryFloat(r, "since", 0)
		until := queryFloat(r, "until", 0)
		model := r.URL.Query().Get("model")
		accountID := r.URL.Query().Get("account_id")
		lookback := queryInt(r, "lookback_hours", 24, 1, 336)
		result, err := s.History.DashboardMetricsContext(r.Context(), since, until, lookback, model, accountID)
		if err != nil {
			if errors.Is(err, history.ErrBadRange) {
				s.writeJSON(w, 400, map[string]any{"message": err.Error(), "type": "bad_request"})
				return
			}
			s.writeHistoryError(w, r.Context(), err, "无法读取请求统计")
			return
		}
		s.writeJSON(w, 200, result)
	case path == "/options":
		if r.Method != http.MethodGet {
			s.writeJSON(w, 405, map[string]any{"detail": "Method not allowed"})
			return
		}
		options, err := s.History.OptionsContext(r.Context())
		if err != nil {
			s.writeHistoryError(w, r.Context(), err, "无法读取请求筛选选项")
			return
		}
		var accs []accounts.Meta
		if s.Store != nil {
			accs = s.Store.List()
		}
		accountList := make([]map[string]any, 0, len(accs))
		for _, m := range accs {
			accountList = append(accountList, map[string]any{"id": m.ID, "name": m.Name})
		}
		options["accounts"] = accountList
		keyNames := map[string]string{"admin": "管理员"}
		for _, item := range config.APIKeyItems() {
			if item.Key != "" {
				keyNames[hashKey(item.Key)] = item.Name
			}
		}
		options["key_names"] = keyNames
		s.writeJSON(w, 200, options)
	case path == "/export":
		s.handleHistoryExport(w, r)
	case path == "/upstream-snapshots":
		if r.Method == http.MethodDelete {
			scope := r.URL.Query().Get("scope")
			if scope == "" {
				scope = "all"
			}
			if scope != "all" && scope != "success" {
				s.writeJSON(w, 400, map[string]any{"detail": "scope must be all or success"})
				return
			}
			s.writeJSON(w, 200, map[string]any{"ok": true, "scope": scope, "removed": upstreamdump.Clear(scope)})
			return
		}
		if r.Method != http.MethodGet {
			s.writeJSON(w, 405, map[string]any{"detail": "Method not allowed"})
			return
		}
		stats := upstreamdump.Stats()
		stats["keep"] = config.Logging().UpstreamSnapshotKeep
		s.writeJSON(w, 200, stats)
	default:
		if r.Method != http.MethodGet {
			s.writeJSON(w, 405, map[string]any{"detail": "Method not allowed"})
			return
		}
		parts := strings.Split(strings.TrimPrefix(path, "/"), "/")
		if len(parts) >= 1 && strings.HasPrefix(parts[0], "req_") {
			id := parts[0]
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
			if len(parts) >= 2 {
				switch parts[1] {
				case "payload":
					s.handleRequestPayload(w, r, rec)
				case "upstream":
					dl := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("download")))
					if dl == "1" || dl == "true" {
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
						w.Header().Set("Cache-Control", "no-store")
						http.ServeContent(w, r, file.Name(), info.ModTime(), file)
						return
					}
					snapshot, ok := upstreamdump.ReadPreview(id)
					if !ok {
						s.writeJSON(w, 200, map[string]any{
							"available": false,
							"note":      "此请求无上游交换快照",
						})
						return
					}
					s.writeJSON(w, 200, snapshot)
				default:
					s.writeJSON(w, 404, map[string]any{"detail": "Not found"})
				}
				return
			}
			s.writeJSON(w, 200, rec)
			return
		}
		s.writeJSON(w, 404, map[string]any{"detail": "Not found"})
	}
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

func requestHistoryFilters(r *http.Request) history.QueryFilters {
	query := r.URL.Query()
	return history.QueryFilters{
		Model: query.Get("model"), AccountID: query.Get("account_id"), KeyID: query.Get("key_id"),
		Result: query.Get("result"), Search: query.Get("search"), Protocol: query.Get("protocol"),
		Retried: queryBoolPtr(r, "retried"), MinElapsed: int64(queryInt(r, "min_elapsed_ms", 0, 0, 1<<30)),
		Since: queryFloat(r, "since", 0), Until: queryFloat(r, "until", 0),
	}
}

func (s *Server) handleHistoryExport(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		s.writeJSON(w, 405, map[string]any{"detail": "Method not allowed"})
		return
	}
	if !s.exporting.CompareAndSwap(false, true) {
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

	itemsOnly := queryBoolPtr(r, "items_only")
	result, err := s.History.Export(r.Context(), file, requestHistoryFilters(r),
		itemsOnly != nil && *itemsOnly, s.Settings.HistoryExportMaxBytes)
	if err != nil {
		s.writeHistoryError(w, r.Context(), err, "无法导出请求历史")
		return
	}
	size, err := file.Seek(0, io.SeekCurrent)
	if err == nil {
		_, err = file.Seek(0, io.SeekStart)
	}
	if err != nil {
		s.writeJSON(w, 500, map[string]any{"detail": "无法读取历史导出文件"})
		return
	}
	if err := r.Context().Err(); err != nil {
		s.writeHistoryError(w, r.Context(), err, "无法导出请求历史")
		return
	}
	if deadline, ok := r.Context().Deadline(); ok {
		controller := http.NewResponseController(w)
		if err := controller.SetWriteDeadline(deadline); err == nil {
			defer controller.SetWriteDeadline(time.Time{})
		}
	}

	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Content-Length", strconv.FormatInt(size, 10))
	w.Header().Set("X-AIStudio-Export-Count", strconv.Itoa(result.Count))
	w.Header().Set("X-AIStudio-Export-Total", strconv.Itoa(result.Total))
	if result.Truncated {
		w.Header().Set("X-AIStudio-Export-Truncated", "true")
	}
	_, _ = io.Copy(w, file)
}

func (s *Server) handleRequestPayload(w http.ResponseWriter, r *http.Request, rec history.Record) {
	bodyText := rec.ClientBody
	if bodyText == "" && len(rec.Payload) > 0 {
		bodyText = string(rec.Payload)
	}
	dl := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("download")))
	if dl == "1" || dl == "true" {
		if bodyText == "" {
			s.writeJSON(w, 404, map[string]any{"detail": "此请求无保存的客户端请求体"})
			return
		}
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.Header().Set("Content-Disposition", "attachment; filename=\""+filepath.Base(rec.RequestID)+".json\"")
		w.WriteHeader(200)
		_, _ = w.Write([]byte(bodyText))
		return
	}
	if bodyText == "" {
		s.writeJSON(w, 200, map[string]any{
			"available": false,
			"note":      "此请求未保存客户端请求载荷",
		})
		return
	}
	headers := rec.ClientHeaders
	if headers == nil {
		headers = [][2]string{}
	}
	bodyBytes := rec.ClientBodyBytes
	if bodyBytes == 0 {
		bodyBytes = len(bodyText)
	}
	var parsedBody any
	if json.Valid([]byte(bodyText)) {
		_ = json.Unmarshal([]byte(bodyText), &parsedBody)
	}
	clientReq := map[string]any{
		"source":            "client",
		"method":            rec.Method,
		"target":            rec.Path,
		"http_version":      "HTTP/1.1",
		"headers":           headers,
		"body":              bodyText,
		"body_encoding":     "utf-8",
		"body_bytes":        bodyBytes,
		"complete":          !rec.ClientBodyTruncated,
		"truncated":         rec.ClientBodyTruncated,
		"preview_truncated": rec.ClientBodyTruncated,
	}
	s.writeJSON(w, 200, map[string]any{
		"available": true,
		"note":      "client request payload",
		"payload": map[string]any{
			"client_request":         clientReq,
			"body":                   parsedBody,
			"request_body_truncated": rec.ClientBodyTruncated,
		},
	})
}

func (s *Server) handleProxies(w http.ResponseWriter, r *http.Request) {
	path := strings.TrimPrefix(r.URL.Path, "/api/proxies")
	if path == "" && r.Method == http.MethodGet {
		globalProxy := s.globalProxyURL()
		accs := make([]map[string]any, 0)
		if s.Store != nil {
			for _, m := range s.Store.List() {
				proxy := ""
				source := "direct"
				if m.ProxyURL != nil && strings.TrimSpace(*m.ProxyURL) != "" {
					proxy = strings.TrimSpace(*m.ProxyURL)
					source = "account"
				} else if globalProxy != "" {
					proxy = globalProxy
					source = "global"
				}
				accs = append(accs, map[string]any{"account_id": m.ID, "name": m.Name, "enabled": m.Enabled, "source": source, "proxy": logging.RedactText(proxy)})
			}
		}
		signerURL := ""
		if s.Signer != nil {
			signerURL = s.Signer.ServerURL()
		}
		s.writeJSON(w, 200, map[string]any{
			"global_proxy": logging.RedactText(globalProxy),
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

		checks := []map[string]any{}
		allOK := true
		for _, target := range []string{"https://www.google.com/generate_204", "https://aistudio.google.com/"} {
			start := time.Now()
			ok, statusCode, probeErr := probeHTTPWithClient(r.Context(), client, target)
			if !ok {
				allOK = false
			}
			entry := map[string]any{
				"name":       target,
				"ok":         ok,
				"elapsed_ms": time.Since(start).Milliseconds(),
			}
			if statusCode > 0 {
				entry["status_code"] = statusCode
			}
			if probeErr != "" {
				entry["error"] = probeErr
			}
			checks = append(checks, entry)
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

func probeHTTPWithClient(ctx context.Context, client *http.Client, target string) (bool, int, string) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		return false, 0, logging.RedactText(err.Error())
	}
	resp, err := client.Do(req)
	if err != nil {
		return false, 0, logging.RedactText(err.Error())
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	return resp.StatusCode < 400, resp.StatusCode, ""
}
