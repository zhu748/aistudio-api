package api

import (
	"crypto/sha256"
	"crypto/subtle"
	"net"
	"net/http"
	"os"
	"strings"
	"time"

	"aistudioapi/internal/config"
	"aistudioapi/internal/requestctx"
)

func (s *Server) extractToken(r *http.Request, includeQuery bool) string {
	if includeQuery {
		if v := strings.TrimSpace(r.URL.Query().Get("key")); v != "" {
			return v
		}
	}
	if v := strings.TrimSpace(r.Header.Get("x-goog-api-key")); v != "" {
		return v
	}
	if v := strings.TrimSpace(r.Header.Get("x-api-key")); v != "" {
		return v
	}
	auth := strings.TrimSpace(r.Header.Get("Authorization"))
	if auth != "" {
		parts := strings.SplitN(auth, " ", 2)
		if len(parts) == 2 && strings.EqualFold(parts[0], "bearer") {
			return strings.TrimSpace(parts[1])
		}
	}
	return ""
}

// configuredKeys returns an immutable cache of credential hashes for one config revision.
func (s *Server) configuredKeys(snapshot config.Snapshot) [][sha256.Size]byte {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.cachedCfgKeys != nil && s.cachedKeysRev == snapshot.Revision {
		return s.cachedCfgKeys
	}
	items := snapshot.APIKeyItems()
	keys := make([][sha256.Size]byte, 0, len(items)+len(s.Settings.APIKeys))
	for _, item := range items {
		keys = append(keys, sha256.Sum256([]byte(item.Key)))
	}
	for key := range s.Settings.APIKeys {
		if trimmed := strings.TrimSpace(key); trimmed != "" {
			keys = append(keys, sha256.Sum256([]byte(trimmed)))
		}
	}
	s.cachedCfgKeys, s.cachedKeysRev = keys, snapshot.Revision
	return keys
}

func (s *Server) authConfigured(keys [][sha256.Size]byte) bool {
	return strings.TrimSpace(s.Settings.WebPassword) != "" || len(keys) > 0
}

func (s *Server) writeModelError(w http.ResponseWriter, r *http.Request, status int, message, statusStr string) {
	if strings.HasPrefix(r.URL.Path, "/v1/") {
		s.writeCompatError(w, r, status, message, "")
		return
	}
	s.writeError(w, status, message, statusStr)
}

func (s *Server) authenticateAPIRequest(w http.ResponseWriter, r *http.Request) (string, bool) {
	keys := s.configuredKeys(config.Read())
	if !s.authConfigured(keys) {
		if s.Settings.AllowNoAuth {
			return "", true
		}
		s.writeModelError(w, r, 503, "Authentication is not configured", "UNAVAILABLE")
		return "", false
	}
	token := s.extractToken(r, true)
	if token == "" {
		w.Header().Set("WWW-Authenticate", "Bearer")
		s.writeModelError(w, r, 401, "Invalid or missing API key. Pass via 'x-goog-api-key' header, 'key' query parameter, or 'Authorization: Bearer <key>'", "UNAUTHENTICATED")
		return "", false
	}
	if validAPIKey(token, keys) {
		return hashKey(token), true
	}
	if s.Settings.WebPassword != "" {
		if !s.beginAuthAttempt(r) {
			s.writeModelError(w, r, 429, "Too many failed authentication attempts, please retry later", "RESOURCE_EXHAUSTED")
			return "", false
		}
		if constantEqual(token, s.Settings.WebPassword) {
			s.clearAuthFailures(r)
			return "admin", true
		}
	}
	s.writeModelError(w, r, 401, "Invalid API key provided", "UNAUTHENTICATED")
	return "", false
}

func (s *Server) requireAPIKey(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if _, verified := r.Context().Value(apiAuthenticated{}).(struct{}); verified {
			next(w, r)
			return
		}
		keyID, ok := s.authenticateAPIRequest(w, r)
		if !ok {
			return
		}
		if keyID != "" {
			if tracker := requestctx.GetTracker(r.Context()); tracker != nil {
				tracker.SetKeyID(keyID)
			}
			r = r.WithContext(requestctx.WithKeyID(r.Context(), keyID))
		}
		next(w, r)
	}
}

type apiAuthenticated struct{}

func validAPIKey(token string, keys [][sha256.Size]byte) bool {
	if token == "" {
		return false
	}
	digest := sha256.Sum256([]byte(token))
	matched := 0
	for _, key := range keys {
		matched |= subtle.ConstantTimeCompare(digest[:], key[:])
	}
	return matched == 1
}

func constantEqual(a, b string) bool {
	ha := sha256.Sum256([]byte(a))
	hb := sha256.Sum256([]byte(b))
	return subtle.ConstantTimeCompare(ha[:], hb[:]) == 1
}

func (s *Server) requireWebAuth(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		keys := s.configuredKeys(config.Read())
		if !s.authConfigured(keys) {
			if s.Settings.AllowNoAuth {
				next(w, r)
				return
			}
			s.writeJSON(w, 503, map[string]any{"message": "Authentication is not configured", "type": "service_unavailable"})
			return
		}
		if strings.TrimRight(r.URL.Path, "/") == "/api/logs/stream" {
			if ticket := strings.TrimSpace(r.URL.Query().Get("ticket")); ticket != "" && s.consumeStreamTicket(ticket) {
				next(w, r)
				return
			}
		}
		token := s.extractToken(r, false)
		if token == "" {
			w.Header().Set("WWW-Authenticate", "Bearer")
			s.writeJSON(w, 401, map[string]any{"message": "管理控制台鉴权失败，请输入正确的管理密码"})
			return
		}
		if !s.beginAuthAttempt(r) {
			s.writeJSON(w, 429, map[string]any{"message": "管理端鉴权失败次数过多，请 1 分钟后重试"})
			return
		}
		if s.Settings.WebPassword != "" {
			if constantEqual(token, s.Settings.WebPassword) || s.validSession(token) {
				s.clearAuthFailures(r)
				s.serveAdminWithUpdateGuard(w, r, next)
				return
			}
		} else if validAPIKey(token, keys) {
			s.clearAuthFailures(r)
			if s.sensitiveWrite(r) {
				s.writeJSON(w, 403, map[string]any{"message": "敏感配置写操作需要先设置管理密码（AISTUDIO_WEB_PASSWORD）并使用管理密码会话"})
				return
			}
			next(w, r)
			return
		}
		s.writeJSON(w, 401, map[string]any{"message": "管理控制台鉴权失败，请输入正确的管理密码"})
	}
}

var sensitiveWritePrefixes = []string{"/config", "/api-keys", "/api/proxies", "/api/logs", "/api/requests", "/accounts", "/api/accounts", "/rotation"}

func (s *Server) sensitiveWrite(r *http.Request) bool {
	switch r.Method {
	case http.MethodPost, http.MethodPut, http.MethodDelete, http.MethodPatch:
	default:
		return false
	}
	for _, prefix := range sensitiveWritePrefixes {
		if strings.HasPrefix(r.URL.Path, prefix) {
			trimmed := strings.TrimRight(r.URL.Path, "/")
			if trimmed == "/api/logs/stream-ticket" ||
				strings.HasSuffix(trimmed, "/detect-email") ||
				strings.HasSuffix(trimmed, "/detect-tier") {
				return false
			}
			return true
		}
	}
	return false
}

func trustProxyHeaders() bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv("AISTUDIO_TRUST_PROXY"))) {
	case "1", "true", "yes", "on":
		return true
	default:
		return false
	}
}

func clientIP(r *http.Request) string {
	if trustProxyHeaders() {
		if fwd := strings.TrimSpace(r.Header.Get("X-Forwarded-For")); fwd != "" {
			parts := strings.Split(fwd, ",")
			for i := len(parts) - 1; i >= 0; i-- {
				if ip := strings.TrimSpace(parts[i]); ip != "" {
					return ip
				}
			}
		}
	}
	if host, _, err := net.SplitHostPort(strings.TrimSpace(r.RemoteAddr)); err == nil && host != "" {
		return host
	}
	return strings.TrimSpace(r.RemoteAddr)
}

const authFailureThreshold = 10
const maxAuthClients = 4096

type authFailureHistory struct {
	client string
	hits   []time.Time
}

// beginAuthAttempt counts an attempt before checking the candidate so
// concurrent requests share one decision window. A verified credential clears
// it. Retain only the window's last threshold+1 entries per recent client.
func (s *Server) beginAuthAttempt(r *http.Request) bool {
	ip := clientIP(r)
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now()
	cutoff := now.Add(-time.Minute)
	for oldest := s.authOrder.Front(); oldest != nil; oldest = s.authOrder.Front() {
		window := oldest.Value.(*authFailureHistory)
		if window.hits[len(window.hits)-1].After(cutoff) {
			break
		}
		s.authOrder.Remove(oldest)
		delete(s.authFailures, window.client)
	}
	elem := s.authFailures[ip]
	if elem == nil {
		elem = s.authOrder.PushBack(&authFailureHistory{client: ip, hits: make([]time.Time, 0, authFailureThreshold+1)})
		s.authFailures[ip] = elem
	} else {
		s.authOrder.MoveToBack(elem)
	}
	h := elem.Value.(*authFailureHistory)
	expired := 0
	for expired < len(h.hits) && !h.hits[expired].After(cutoff) {
		expired++
	}
	if expired == 0 && len(h.hits) == cap(h.hits) {
		expired = 1
	}
	if expired > 0 {
		h.hits = h.hits[:copy(h.hits, h.hits[expired:])]
	}
	h.hits = append(h.hits, now)
	if len(s.authFailures) > maxAuthClients {
		oldest := s.authOrder.Front()
		delete(s.authFailures, oldest.Value.(*authFailureHistory).client)
		s.authOrder.Remove(oldest)
	}
	return len(h.hits) <= authFailureThreshold
}

func (s *Server) clearAuthFailures(r *http.Request) {
	ip := clientIP(r)
	s.mu.Lock()
	if elem := s.authFailures[ip]; elem != nil {
		s.authOrder.Remove(elem)
		delete(s.authFailures, ip)
	}
	s.mu.Unlock()
}

func (s *Server) isManagementSession(r *http.Request) bool {
	keys := s.configuredKeys(config.Read())
	if !s.authConfigured(keys) {
		return s.Settings.AllowNoAuth
	}
	if s.Settings.WebPassword != "" {
		token := s.extractToken(r, false)
		return token != "" && (constantEqual(token, s.Settings.WebPassword) || s.validSession(token))
	}
	token := s.extractToken(r, false)
	return token != "" && validAPIKey(token, keys)
}

func (s *Server) isAdminPasswordSession(r *http.Request) bool {
	if s.Settings.WebPassword == "" {
		return false
	}
	token := s.extractToken(r, false)
	return token != "" && (constantEqual(token, s.Settings.WebPassword) || s.validSession(token))
}

func (s *Server) newStreamTicket() string {
	ticket := randomHex(32)
	now := time.Now()
	s.mu.Lock()
	if len(s.tickets) >= 256 {
		for k, exp := range s.tickets {
			if !now.Before(exp) {
				delete(s.tickets, k)
			}
		}
		for len(s.tickets) >= 256 {
			for k := range s.tickets {
				delete(s.tickets, k)
				break
			}
		}
	}
	s.tickets[ticket] = now.Add(30 * time.Second)
	s.mu.Unlock()
	return ticket
}

func (s *Server) consumeStreamTicket(ticket string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	exp, ok := s.tickets[ticket]
	if !ok {
		return false
	}
	delete(s.tickets, ticket)
	return time.Now().Before(exp)
}

func (s *Server) handleAuthCheck(w http.ResponseWriter, r *http.Request) {
	if !readOnly(w, r) {
		return
	}
	keys := s.configuredKeys(config.Read())
	hasPassword := strings.TrimSpace(s.Settings.WebPassword) != ""
	authEnabled := s.authConfigured(keys)
	mode := "open"
	if hasPassword {
		mode = "password"
	} else if authEnabled {
		mode = "api_key"
	} else if !s.Settings.AllowNoAuth {
		mode = "unconfigured"
	}
	w.Header().Set("Cache-Control", "no-store")
	s.writeJSON(w, 200, map[string]any{
		"auth_enabled":     mode != "open",
		"web_password_set": hasPassword,
		"mode":             mode,
	})
}

func (s *Server) handleAuthVerify(w http.ResponseWriter, r *http.Request) {
	if !readOnly(w, r) {
		return
	}
	keys := s.configuredKeys(config.Read())
	if !s.authConfigured(keys) {
		if s.Settings.AllowNoAuth {
			w.Header().Set("Cache-Control", "no-store")
			w.WriteHeader(http.StatusNoContent)
			return
		}
		s.writeJSON(w, 503, map[string]any{"message": "Authentication is not configured", "type": "service_unavailable"})
		return
	}
	if s.extractToken(r, false) == "" {
		w.Header().Set("WWW-Authenticate", "Bearer")
		s.writeJSON(w, 401, map[string]any{"message": "管理控制台鉴权失败，请输入正确的管理密码"})
		return
	}
	if !s.beginAuthAttempt(r) {
		s.writeJSON(w, 429, map[string]any{"message": "管理端鉴权失败次数过多，请 1 分钟后重试"})
		return
	}
	if !s.isManagementSession(r) {
		s.writeJSON(w, 401, map[string]any{"message": "管理控制台鉴权失败，请输入正确的管理密码"})
		return
	}
	s.clearAuthFailures(r)
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handleAuthSession(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if r.Method == http.MethodDelete {
		if token := s.extractToken(r, false); token != "" {
			if err := s.revokeSession(token); err != nil {
				s.writeJSON(w, 503, map[string]any{"message": "Could not persist session logout"})
				return
			}
		}
		w.WriteHeader(http.StatusNoContent)
		return
	}
	if r.Method != http.MethodPost {
		s.writeJSON(w, 405, map[string]any{"message": "method not allowed"})
		return
	}
	if !s.beginAuthAttempt(r) {
		s.writeJSON(w, 429, map[string]any{"message": "管理端鉴权失败次数过多，请 1 分钟后重试"})
		return
	}
	var body struct {
		Password string `json:"password"`
	}
	if err := decodeBody(r, &body); err != nil {
		s.writeJSON(w, 400, map[string]any{"message": "invalid request body"})
		return
	}
	body.Password = strings.TrimSpace(body.Password)
	webPassword := strings.TrimSpace(s.Settings.WebPassword)
	if webPassword != "" {
		if !constantEqual(body.Password, webPassword) {
			s.writeJSON(w, 401, map[string]any{"message": "管理控制台鉴权失败，请输入正确的管理密码"})
			return
		}
		s.clearAuthFailures(r)
		token, expires := s.issueSession()
		s.writeJSON(w, 200, map[string]any{"ok": true, "token": token, "expires_at": expires, "mode": "password"})
		return
	}
	if validAPIKey(body.Password, s.configuredKeys(config.Read())) {
		s.clearAuthFailures(r)
		s.writeJSON(w, 200, map[string]any{"ok": true, "token": body.Password, "expires_at": nil, "mode": "api_key"})
		return
	}
	s.writeJSON(w, 401, map[string]any{"message": "管理控制台鉴权失败，请输入正确的管理密码"})
}
