// Package gateway implements the AI Studio session, client and model discovery.
package gateway

import (
	"errors"
	"maps"
	"net/http"
	"strings"
	"sync"
	"time"

	"aistudioapi/internal/accounts"
	"aistudioapi/internal/config"
	"aistudioapi/internal/logging"
	"aistudioapi/internal/proxybridge"
	"aistudioapi/internal/transport"
	"aistudioapi/internal/waa"
)

// SessionContext is a snapshot of the active credentials.
type SessionContext struct {
	AuthUser  string
	AuthFile  string
	Tier      string
	Cookies   map[string]string
	ProxyURL  string
	CreatedAt time.Time
}

// IsUsable reports whether the context can sign requests.
func (c *SessionContext) IsUsable() bool { return c.AuthFile != "" || len(c.Cookies) > 0 }

// Session holds the active auth context and its caches.
type Session struct {
	accountMu   sync.Mutex
	mu          sync.RWMutex
	ctx         SessionContext
	globalProxy string
	transport   *transport.Manager
	signer      *waa.Signer
	store       *accounts.Store
	persistTail chan struct{}
	persistSem  chan struct{}
}

// NewSession creates a gateway session.
func NewSession(manager *transport.Manager, signer *waa.Signer) *Session {
	return &Session{transport: manager, signer: signer, persistSem: make(chan struct{}, 8)}
}

// BindStore attaches an account store so upstream Set-Cookie headers persist asynchronously.
func (s *Session) BindStore(store *accounts.Store) {
	if s == nil {
		return
	}
	s.mu.Lock()
	s.store = store
	s.mu.Unlock()
}

// Close waits for pending background cookie persistence tasks to finish.
func (s *Session) Close() {
	if s == nil {
		return
	}
	s.mu.RLock()
	tail := s.persistTail
	s.mu.RUnlock()
	if tail != nil {
		<-tail
	}
}

// SetGlobalProxy sets the fallback proxy URL used when an account has no dedicated proxy.
func (s *Session) SetGlobalProxy(proxy string) {
	s.mu.Lock()
	s.globalProxy = strings.TrimSpace(proxy)
	s.mu.Unlock()
}

// GlobalProxy returns the configured fallback proxy URL.
func (s *Session) GlobalProxy() string {
	s.mu.RLock()
	p := s.globalProxy
	s.mu.RUnlock()
	if p != "" {
		return p
	}
	if netCfg := config.NetworkSettings(); netCfg != nil {
		if v, ok := netCfg["proxy_url"].(string); ok && strings.TrimSpace(v) != "" {
			return strings.TrimSpace(v)
		}
	}
	return ""
}

// Context returns a snapshot copy of the active context.
func (s *Session) Context() SessionContext {
	s.mu.RLock()
	c := s.ctx
	s.mu.RUnlock()
	if c.ProxyURL == "" {
		c.ProxyURL = s.GlobalProxy()
	}
	if len(c.Cookies) > 0 {
		copied := make(map[string]string, len(c.Cookies))
		for k, v := range c.Cookies {
			copied[k] = v
		}
		c.Cookies = copied
	}
	return c
}

func loadAccountContext(authFile string, meta *accounts.Meta) (SessionContext, error) {
	cookies := map[string]string{}
	if authFile != "" {
		if c, err := accounts.LoadCookiesFromAuthFile(authFile); err == nil {
			cookies = c
		} else {
			return SessionContext{}, err
		}
	}
	return buildAccountContext(authFile, meta, cookies), nil
}

func buildAccountContext(authFile string, meta *accounts.Meta, cookies map[string]string) SessionContext {
	authUser := "0"
	tier := "Free"
	proxy := ""
	if meta != nil {
		if strings.TrimSpace(meta.AuthUser) != "" {
			authUser = strings.TrimSpace(meta.AuthUser)
		}
		tier = meta.Tier
		if meta.ProxyURL != nil {
			proxy = strings.TrimSpace(*meta.ProxyURL)
		}
	}
	return SessionContext{
		AuthUser: authUser, AuthFile: authFile, Tier: transport.NormalizeBenefitTier(tier),
		Cookies: cookies, ProxyURL: proxy, CreatedAt: time.Now(),
	}
}

// AccountContext captures credentials and the effective proxy for one account.
func (s *Session) AccountContext(authFile string, meta *accounts.Meta) (SessionContext, error) {
	c, err := loadAccountContext(authFile, meta)
	if err == nil && c.ProxyURL == "" {
		c.ProxyURL = s.GlobalProxy()
	}
	return c, err
}

// AccountSnapshot uses matching metadata and cookies read by the account store.
func (s *Session) AccountSnapshot(authFile string, meta accounts.Meta, cookies map[string]string) SessionContext {
	c := buildAccountContext(authFile, &meta, cookies)
	if c.ProxyURL == "" {
		c.ProxyURL = s.GlobalProxy()
	}
	return c
}

// TransitionToAccount loads credentials from an auth file.
func (s *Session) TransitionToAccount(authFile string, meta *accounts.Meta) error {
	c, err := loadAccountContext(authFile, meta)
	if err != nil {
		return err
	}
	s.setContext(c)
	return nil
}

func (s *Session) setContext(c SessionContext) {
	s.mu.Lock()
	s.ctx = c
	s.mu.Unlock()
}

// ActivateAccount publishes new credentials only after validation and persistence succeed.
func (s *Session) ActivateAccount(store *accounts.Store, id string) (accounts.Meta, error) {
	return s.ActivateAccountIf(store, id, nil)
}

// ActivateAccountIf keeps the same publication order for conditional switches.
func (s *Session) ActivateAccountIf(store *accounts.Store, id string, check *accounts.ActivationCheck) (accounts.Meta, error) {
	s.accountMu.Lock()
	defer s.accountMu.Unlock()
	var next SessionContext
	meta, err := store.ActivateIf(id, check, func(meta accounts.Meta) error {
		var err error
		next, err = loadAccountContext(store.AuthPath(id), &meta)
		return err
	})
	if err != nil {
		return accounts.Meta{}, err
	}
	s.setContext(next)
	s.InvalidateProofCache()
	return meta, nil
}

// SyncActiveAccount refreshes the live session after the account pool changes.
func (s *Session) SyncActiveAccount(store *accounts.Store, fallback string) error {
	s.accountMu.Lock()
	defer s.accountMu.Unlock()
	var err error
	if active, ok := store.Active(); ok {
		err = s.TransitionToAccount(store.AuthPath(active.ID), &active)
	} else {
		err = s.TransitionToAccount(fallback, nil)
	}
	if err != nil {
		s.setContext(SessionContext{})
	}
	s.InvalidateProofCache()
	return err
}

// CommitCookieRotation refreshes the live jar from the active account's own saved file.
func (s *Session) CommitCookieRotation(store *accounts.Store, id string, before, updated map[string]string) ([]string, error) {
	s.accountMu.Lock()
	defer s.accountMu.Unlock()
	changed, affectedIDs, err := store.CommitCookieRotationDetailed(id, before, updated)
	if err != nil {
		return nil, err
	}
	s.mu.RLock()
	authFile := s.ctx.AuthFile
	s.mu.RUnlock()
	for _, affectedID := range affectedIDs {
		if authFile != store.AuthPath(affectedID) {
			continue
		}
		cookies, err := store.LoadCookies(affectedID)
		if err != nil {
			return changed, err
		}
		if s.SetCookiesFor(authFile, cookies) {
			s.InvalidateProofCache()
		}
		break
	}
	return changed, nil
}

// SetCookies updates the live cookie jar.
func (s *Session) SetCookies(cookies map[string]string) {
	copied := make(map[string]string, len(cookies))
	for k, v := range cookies {
		copied[k] = v
	}
	s.mu.Lock()
	s.ctx.Cookies = copied
	s.mu.Unlock()
}

// SetCookiesFor updates the live jar if the requested account is still active.
// It returns true when the active session matched and was updated.
func (s *Session) SetCookiesFor(authFile string, cookies map[string]string) bool {
	if authFile == "" {
		return false
	}
	copied := make(map[string]string, len(cookies))
	for k, v := range cookies {
		copied[k] = v
	}
	s.mu.Lock()
	matched := s.ctx.AuthFile == authFile
	if matched {
		s.ctx.Cookies = copied
	}
	s.mu.Unlock()
	return matched
}

// SetTierFor updates the tier if the requested account is still active.
func (s *Session) SetTierFor(authFile, tier string) {
	s.mu.Lock()
	if s.ctx.AuthFile == authFile {
		s.ctx.Tier = transport.NormalizeBenefitTier(tier)
	}
	s.mu.Unlock()
}

// InvalidateProofCache clears cached proofs.
func (s *Session) InvalidateProofCache() {
	if s.signer != nil {
		s.signer.InvalidateProofCache()
	}
}

// VisitIDFor returns a stable visit id for the given account context.
func VisitIDFor(c SessionContext) string {
	scope := "account:" + c.AuthFile
	if scope == "account:" {
		scope = "account:default"
	}
	return transport.VisitID(scope)
}

// VisitID returns a stable visit id for the active account scope.
func (s *Session) VisitID() string {
	if s == nil {
		return transport.VisitID("account:default")
	}
	return VisitIDFor(s.Context())
}

// ObserveSetCookies extracts upstream Set-Cookie updates, updates matching
// live session cookies safely, and persists updated keys asynchronously.
func (s *Session) ObserveSetCookies(authFile string, before map[string]string, hdr http.Header) {
	if s == nil || len(hdr) == 0 {
		return
	}
	updated := accounts.ExtractSetCookies(hdr)
	if len(updated) == 0 {
		return
	}
	s.mu.Lock()
	if authFile != "" && s.ctx.AuthFile == authFile {
		if len(before) == 0 {
			before = s.ctx.Cookies
		}
		updated = accounts.CurrentCookieChanges(s.ctx.Cookies, before, updated)
		if len(updated) == 0 {
			s.mu.Unlock()
			return
		}
		s.ctx.Cookies = accounts.ApplySetCookies(s.ctx.Cookies, updated)
	}
	store := s.store
	if store == nil {
		s.mu.Unlock()
		return
	}

	// Preserve the order in which responses changed the live jar. Bound the
	// queue and apply backpressure outside the session lock during disk stalls.
	prev := s.persistTail
	done := make(chan struct{})
	s.persistTail = done
	sem := s.persistSem
	s.mu.Unlock()
	snapshot := maps.Clone(before)
	persist := func() {
		defer close(done)
		if prev != nil {
			<-prev
		}
		if _, err := store.PersistSetCookies(authFile, snapshot, updated); err != nil && !errors.Is(err, accounts.ErrAccountNotFound) {
			logging.Warning("accounts", "保存响应 Cookie 失败: %v", err)
		}
	}
	select {
	case sem <- struct{}{}:
		go func() { defer func() { <-sem }(); persist() }()
	default:
		persist()
	}
}

// ProxyResolved returns the resolved proxy URL for diagnostics.
func (s *Session) ProxyResolved() string {
	proxy, _ := s.ProxyResolvedErr()
	return proxy
}

// ResolveProxyFor resolves the effective proxy URL for an already-captured SessionContext
// so credentials and proxy always match the exact same account snapshot.
func (s *Session) ResolveProxyFor(c SessionContext) (string, error) {
	resolved := transport.NormalizeProxyURL(c.ProxyURL)
	if resolved == "" {
		return "", nil
	}
	local, err := proxybridge.Resolve(resolved)
	if err != nil {
		return "", err
	}
	if local != "" {
		return local, nil
	}
	return resolved, nil
}

// ProxyResolvedErr returns the normalized proxy URL (account proxy or global
// proxy fallback), propagating bridge launch failures (turn/turns/sstp) so
// callers can fail closed with actionable guidance.
func (s *Session) ProxyResolvedErr() (string, error) {
	return s.ResolveProxyFor(s.Context())
}

// AuthFilePath returns the active auth file.
func (s *Session) AuthFilePath() string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.ctx.AuthFile
}

// AuthUser returns the active auth user.
func (s *Session) AuthUser() string {
	c := s.Context()
	if c.AuthUser == "" {
		return "0"
	}
	return c.AuthUser
}

// Tier returns the active tier.
func (s *Session) Tier() string {
	c := s.Context()
	return c.Tier
}

// Cookies returns the active cookies.
func (s *Session) Cookies() map[string]string {
	return s.Context().Cookies
}
