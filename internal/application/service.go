package application

import (
	"context"
	"errors"
	"fmt"
	"math/rand"
	"os"
	"strings"
	"sync"
	"time"

	"aistudioapi/internal/accounts"
	"aistudioapi/internal/config"
	"aistudioapi/internal/domain"
	"aistudioapi/internal/gateway"
	"aistudioapi/internal/logging"
	"aistudioapi/internal/requestctx"
	"aistudioapi/internal/rotator"
	"aistudioapi/internal/signatures"
	"aistudioapi/internal/transport"
	"aistudioapi/internal/waa"
	"aistudioapi/internal/wire"
)

// Service orchestrates accounts, retries and the Gemini lifecycle.
type Service struct {
	Store     *accounts.Store
	Rotator   *rotator.Rotator
	Client    *gateway.Client
	Discovery *gateway.Discovery
	Settings  *config.Settings
	Stats     *Stats

	mu sync.Mutex
}

// NewService creates the application service.
func NewService(store *accounts.Store, rot *rotator.Rotator, client *gateway.Client, discovery *gateway.Discovery, settings *config.Settings) *Service {
	return &Service{Store: store, Rotator: rot, Client: client, Discovery: discovery, Settings: settings}
}

func (s *Service) maxRetries() int {
	if s.Rotator != nil {
		return s.Rotator.MaxRetries()
	}
	return 3
}

func (s *Service) activeProxy() string {
	if s == nil || s.Client == nil || s.Client.Session == nil {
		return ""
	}
	return s.Client.Session.Context().ProxyURL
}

var compatProviderPrefixes = []string{
	"anthropic/",
	"openai/",
	"google/",
	"gcp/",
	"meta/",
	"mistral/",
	"mistralai/",
	"qwen/",
	"deepseek/",
	"zhipu/",
	"moonshot/",
	"moonshotai/",
	"grok/",
	"x-ai/",
	"xai/",
	"amazon/",
	"openrouter/",
}

func stripCompatProviderPrefix(model string) string {
	trimmed := strings.TrimSpace(model)
	lower := strings.ToLower(trimmed)
	for _, prefix := range compatProviderPrefixes {
		if strings.HasPrefix(lower, prefix) {
			return trimmed[len(prefix):]
		}
	}
	return trimmed
}

// ResolveCompatModel maps an OpenAI/Claude model identifier using compat
// config rules (model_mapping with exact, hyphen-prefix & longest-prefix
// wildcard matching, provider prefix stripping, and default_model /
// AISTUDIO_DEFAULT_TEXT_MODEL fallback for non-Gemini names).
func (s *Service) ResolveCompatModel(protocol, model string) string {
	trimmed := strings.TrimSpace(model)
	if trimmed == "" {
		return trimmed
	}
	bare := stripCompatProviderPrefix(trimmed)
	doc := config.Get()
	compat, _ := doc["compat"].(map[string]any)
	section, _ := compat[protocol].(map[string]any)
	if section != nil {
		if mapping, _ := section["model_mapping"].(map[string]any); len(mapping) > 0 {
			for _, candidate := range []string{trimmed, bare} {
				if candidate == "" {
					continue
				}
				if target := lookupModelMapping(mapping, candidate); target != "" {
					return target
				}
				variant, suffix := splitVariantSuffix(candidate)
				if suffix != "" {
					if target := lookupModelMapping(mapping, variant); target != "" {
						return target + suffix
					}
				}
			}
		}
	}
	lower := strings.ToLower(strings.TrimPrefix(bare, "models/"))
	if strings.HasPrefix(lower, "gemini") || strings.HasPrefix(lower, "gemma") ||
		strings.HasPrefix(lower, "imagen") || strings.HasPrefix(lower, "veo") ||
		strings.HasPrefix(lower, "lyria") || strings.HasPrefix(lower, "learnlm") {
		return bare
	}
	if s != nil && s.Discovery != nil {
		if _, ok := s.Discovery.GetModel(bare); ok {
			return bare
		}
	}
	_, suffix := splitVariantSuffix(bare)
	if section != nil {
		if def, ok := section["default_model"].(string); ok && strings.TrimSpace(def) != "" {
			return strings.TrimSpace(def) + suffix
		}
	}
	if envDef := strings.TrimSpace(os.Getenv("AISTUDIO_DEFAULT_TEXT_MODEL")); envDef != "" {
		return envDef + suffix
	}
	return bare
}

func lookupModelMapping(mapping map[string]any, model string) string {
	if v, ok := mapping[model].(string); ok && strings.TrimSpace(v) != "" {
		return strings.TrimSpace(v)
	}
	stripped := strings.TrimPrefix(model, "models/")
	if v, ok := mapping[stripped].(string); ok && strings.TrimSpace(v) != "" {
		return strings.TrimSpace(v)
	}
	lowerModel := strings.ToLower(model)
	lowerStripped := strings.ToLower(stripped)
	bestPrefixLen := -1
	bestPrefix := ""
	for k, raw := range mapping {
		v, ok := raw.(string)
		v = strings.TrimSpace(v)
		if !ok || v == "" {
			continue
		}
		if strings.EqualFold(k, model) || strings.EqualFold(k, stripped) {
			return v
		}
		if strings.HasSuffix(k, "*") {
			prefix := strings.ToLower(strings.TrimSuffix(k, "*"))
			if prefix != "" && (strings.HasPrefix(lowerModel, prefix) || strings.HasPrefix(lowerStripped, prefix)) {
				if len(prefix) > bestPrefixLen {
					bestPrefixLen = len(prefix)
					bestPrefix = v
				}
			}
			continue
		}
		lowerKey := strings.ToLower(strings.TrimPrefix(k, "models/"))
		if lowerKey != "" {
			boundary := lowerKey + "-"
			if strings.HasPrefix(lowerModel, boundary) || strings.HasPrefix(lowerStripped, boundary) {
				if len(boundary) > bestPrefixLen {
					bestPrefixLen = len(boundary)
					bestPrefix = v
				}
			}
		}
	}
	return bestPrefix
}

func splitVariantSuffix(model string) (string, string) {
	lower := strings.ToLower(model)
	if strings.HasSuffix(lower, "-at-stream") {
		return model[:len(model)-len("-at-stream")], model[len(model)-len("-at-stream"):]
	}
	if strings.HasSuffix(lower, "-at") {
		return model[:len(model)-len("-at")], model[len(model)-len("-at"):]
	}
	if strings.HasSuffix(model, " [防截断]") {
		return model[:len(model)-len(" [防截断]")], " [防截断]"
	}
	if strings.HasSuffix(model, "[防截断]") {
		return model[:len(model)-len("[防截断]")], "[防截断]"
	}
	return model, ""
}

func (s *Service) requiredTiers(model string) []string {
	if s.Discovery == nil {
		return nil
	}
	return s.Discovery.GetRequiredTiers(model)
}

func (s *Service) switchToAccountLocked(next accounts.Meta) bool {
	if s.Store == nil || s.Client == nil || s.Client.Session == nil {
		return false
	}
	if _, err := s.Client.Session.ActivateAccount(s.Store, next.ID); err != nil {
		return false
	}
	if s.Discovery != nil {
		s.Discovery.InvalidateCacheIfDegraded()
	}
	return true
}

// selectAccount tries each eligible account at most once, including when
// the highest ranked candidate cannot be activated.
func (s *Service) selectAccount(model string, required []string, excluded map[string]bool) (accounts.Meta, error) {
	return s.selectAccountCtx(context.Background(), model, required, excluded)
}

func (s *Service) selectAccountCtx(ctx context.Context, model string, required []string, excluded map[string]bool) (accounts.Meta, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	active, ok := s.Store.Active()
	if !ok {
		if s.Settings != nil && s.Settings.AuthFile != "" {
			return accounts.Meta{}, nil
		}
		return accounts.Meta{}, domain.SessionExpiredf("No enabled and verified accounts are available.")
	}
	if s.Rotator == nil {
		if excluded[active.ID] {
			return accounts.Meta{}, domain.SessionExpiredf("Account is no longer eligible")
		}
		if len(required) > 0 && !tierAllowed(required, active.Tier) {
			return accounts.Meta{}, domain.AuthErrorf("No eligible account tier for model '%s'.", model)
		}
		return active, nil
	}
	for {
		next, decision := s.Rotator.NextAvailableWithReason(model, active.ID, required, excluded)
		if next == nil {
			break
		}
		if next.ID == active.ID {
			return *next, nil
		}
		if s.switchToAccountLocked(*next) {
			if decision.SwitchReason != "first_select" && active.ID != "" {
				msg := fmt.Sprintf("切号 %s -> %s（%s）", active.ID, next.ID, decision.ReasonDetail)
				logging.Info("rotation", "model=%s %s -> %s reason=%s detail=%s", model, active.ID, next.ID, decision.SwitchReason, decision.ReasonDetail)
				if ctx != nil {
					requestctx.RecordEvent(ctx, "account_switch", msg)
				}
			}
			return *next, nil
		}
		excluded[next.ID] = true
	}
	if len(excluded) > 0 {
		return accounts.Meta{}, domain.TransportErrorf("Failed to load eligible account credentials")
	}
	hasTier := false
	for _, m := range s.Store.List() {
		if !m.Enabled || m.VerificationRequired || len(required) > 0 && !tierAllowed(required, m.Tier) {
			continue
		}
		hasTier = true
		if !s.Rotator.IsSessionExpired(m.ID) {
			return accounts.Meta{}, domain.UsageLimitf("All eligible accounts are in cooldown for this model")
		}
	}
	if !hasTier && len(required) > 0 {
		return accounts.Meta{}, domain.AuthErrorf("模型 '%s' 需要 Google AI Studio %s 订阅，当前账号池中无就绪的付费账号。", model, strings.Join(required, " / "))
	}
	return accounts.Meta{}, domain.SessionExpiredf("All eligible accounts have expired sessions")
}

type retryAccount struct {
	id        string
	alternate bool
}

func (s *Service) preferredRetryAccount(model string, retry retryAccount, required []string) (accounts.Meta, bool) {
	if retry.id == "" {
		return accounts.Meta{}, false
	}
	if retry.alternate && s.Rotator != nil {
		next := s.Rotator.GetNextAccount(model, s.Store.ActiveID(), retry.id, required, nil, false)
		if next != nil && next.ID != retry.id && s.Rotator.IsAccountAvailable(next.ID, model) {
			return *next, true
		}
	}
	previous, ok := s.Store.Get(retry.id)
	if !ok || !previous.Enabled || previous.VerificationRequired ||
		(len(required) != 0 && !tierAllowed(required, previous.Tier)) ||
		(s.Rotator != nil && !s.Rotator.IsAccountAvailable(previous.ID, model)) {
		return accounts.Meta{}, false
	}
	return previous, true
}

func (s *Service) captureAccount(model string, retry retryAccount) (accounts.Meta, gateway.SessionContext, error) {
	return s.captureAccountCtx(context.Background(), model, retry)
}

func (s *Service) captureAccountCtx(ctx context.Context, model string, retry retryAccount) (accounts.Meta, gateway.SessionContext, error) {
	required := s.requiredTiers(model)
	excluded := map[string]bool{}
	var lastErr error
	for {
		active, preferred := s.preferredRetryAccount(model, retry, required)
		retry = retryAccount{}
		var err error
		if !preferred {
			active, err = s.selectAccountCtx(ctx, model, required, excluded)
		}
		if err != nil {
			if lastErr != nil {
				return accounts.Meta{}, gateway.SessionContext{}, lastErr
			}
			return accounts.Meta{}, gateway.SessionContext{}, err
		}
		var sess gateway.SessionContext
		if active.ID == "" {
			sess, err = s.Client.Session.AccountContext(s.Settings.AuthFile, nil)
		} else {
			excluded[active.ID] = true
			var fresh accounts.Meta
			var cookies map[string]string
			fresh, cookies, err = s.Store.LoadCredentials(active.ID)
			if err == nil {
				if !fresh.Enabled || fresh.VerificationRequired || (len(required) > 0 && !tierAllowed(required, fresh.Tier)) {
					continue
				}
				active = fresh
				sess = s.Client.Session.AccountSnapshot(s.Store.AuthPath(active.ID), active, cookies)
			}
		}
		if err != nil {
			lastErr = domain.TransportErrorf("failed to load account credentials: %s", err.Error())
			if active.ID != "" && s.Rotator != nil {
				continue
			}
			return accounts.Meta{}, gateway.SessionContext{}, lastErr
		}
		if len(sess.Cookies) == 0 {
			lastErr = domain.SessionExpiredf("Account has no cookies")
			if active.ID != "" && s.Rotator != nil {
				s.Rotator.RecordSessionExpired(active.ID, true)
				continue
			}
			return accounts.Meta{}, gateway.SessionContext{}, lastErr
		}
		return active, sess, nil
	}
}

func tierAllowed(required []string, tier string) bool {
	for _, t := range required {
		if strings.EqualFold(t, tier) {
			return true
		}
	}
	return false
}

// TrySwitchAccount moves the active account to the next candidate.
func (s *Service) TrySwitchAccount(model, failedID string, requiredTiers []string, sessionExpired, verification bool) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.trySwitchAccountLocked(model, failedID, requiredTiers, sessionExpired, verification) != ""
}

func (s *Service) trySwitchAccountLocked(model, failedID string, requiredTiers []string, sessionExpired, verification bool) string {
	return s.trySwitchAccountExcludedLocked(model, failedID, requiredTiers, sessionExpired, verification, nil)
}

func (s *Service) trySwitchAccountExcludedLocked(model, failedID string, requiredTiers []string, sessionExpired, verification bool, extraExcluded map[string]bool) string {
	if s.Rotator == nil {
		return ""
	}
	if len(requiredTiers) == 0 {
		requiredTiers = s.requiredTiers(model)
	}
	if verification && failedID != "" {
		alreadyMarked := false
		if cur, ok := s.Store.Get(failedID); ok && cur.VerificationRequired && !cur.Enabled {
			alreadyMarked = true
		}
		if !alreadyMarked {
			_, err := s.Store.Edit(failedID, func(meta *accounts.Meta) {
				meta.VerificationRequired = true
				meta.Enabled = false
			})
			if err == nil {
				s.Rotator.RecordAuthError(failedID, model)
			}
		}
	}
	if sessionExpired && failedID != "" {
		s.Rotator.RecordSessionExpired(failedID, true)
	}
	excluded := map[string]bool{failedID: true}
	for id, skip := range extraExcluded {
		if skip {
			excluded[id] = true
		}
	}
	for {
		prevID := s.Store.ActiveID()
		next, decision := s.Rotator.NextAvailableWithReason(model, prevID, requiredTiers, excluded)
		if next == nil {
			return ""
		}
		if s.switchToAccountLocked(*next) {
			logging.Info("rotation", "retry switch model=%s failed=%s %s -> %s reason=%s detail=%s", model, failedID, prevID, next.ID, decision.SwitchReason, decision.ReasonDetail)
			return next.ID
		}
		excluded[next.ID] = true
	}
}

func (s *Service) switchForRetry(next *retryAccount, model, failedID string, requiredTiers []string, sessionExpired, verification bool) bool {
	return s.switchForRetryExcluding(next, model, failedID, requiredTiers, sessionExpired, verification, nil)
}

func (s *Service) switchForRetryExcluding(next *retryAccount, model, failedID string, requiredTiers []string, sessionExpired, verification bool, extraExcluded map[string]bool) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	id := s.trySwitchAccountExcludedLocked(model, failedID, requiredTiers, sessionExpired, verification, extraExcluded)
	*next = retryAccount{id: id}
	return id != ""
}

func (s *Service) commitRotatedCookies(accountID string, before, updated map[string]string) ([]string, error) {
	if s.Client != nil && s.Client.Session != nil {
		return s.Client.Session.CommitCookieRotation(s.Store, accountID, before, updated)
	}
	return s.Store.CommitCookieRotation(accountID, before, updated)
}

func (s *Service) rotateAccountCookies(ctx context.Context, accountID string) {
	if s == nil || s.Store == nil || accountID == "" {
		return
	}
	meta, cookies, err := s.Store.LoadCredentials(accountID)
	if err != nil || len(cookies) == 0 {
		return
	}
	proxy := ""
	if meta.ProxyURL != nil && strings.TrimSpace(*meta.ProxyURL) != "" {
		proxy = strings.TrimSpace(*meta.ProxyURL)
	} else if s.Client != nil && s.Client.Session != nil {
		proxy = s.Client.Session.GlobalProxy()
	}
	rctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	runWarmup := false
	if config.CookieKeepalive().AllowDirectRotate {
		updated, rerr := accounts.RotateCookies(rctx, cookies, proxy)
		switch {
		case errors.Is(rerr, accounts.ErrMissingRotationSeed):
			runWarmup = true
		case rerr != nil:
			return
		default:
			changed, cerr := s.commitRotatedCookies(accountID, cookies, updated)
			if cerr == nil && len(changed) == 0 && s.Client != nil && s.Client.Session != nil && s.Store.ActiveID() == accountID {
				// The auth retry still needs a fresh proof when cookies did not change.
				s.Client.Session.InvalidateProofCache()
			}
			if cerr != nil && !errors.Is(cerr, accounts.ErrCookiesChanged) && !errors.Is(cerr, accounts.ErrAccountNotFound) {
				logging.Warning("accounts", "failed to save cookie rotation for %s: %v", accountID, cerr)
			}
			return
		}
	} else {
		runWarmup = true
	}
	if !runWarmup {
		return
	}
	warm, werr := accounts.WarmupSession(rctx, cookies, proxy)
	if werr != nil || len(warm.Updated) == 0 {
		return
	}
	changed, cerr := s.commitRotatedCookies(accountID, cookies, warm.Updated)
	if cerr == nil && len(changed) == 0 && s.Client != nil && s.Client.Session != nil && s.Store.ActiveID() == accountID {
		s.Client.Session.InvalidateProofCache()
	}
	if cerr != nil && !errors.Is(cerr, accounts.ErrCookiesChanged) && !errors.Is(cerr, accounts.ErrAccountNotFound) {
		logging.Warning("accounts", "failed to save warmup cookies for %s: %v", accountID, cerr)
	}
}

func (s *Service) recordAccountMeta(ctx context.Context, serving accounts.Meta, sess gateway.SessionContext, model string) {
	tracker := requestctx.GetTracker(ctx)
	if tracker == nil {
		return
	}
	tracker.SetAccount(serving.ID, serving.DisplayName(), sess.ProxyURL)
	if s.Client != nil && s.Client.Signer != nil {
		tracker.SetSigner(s.Client.Signer.ServerURL())
	}
	tracker.SetModel(strings.TrimPrefix(model, "models/"), "")
}

func (s *Service) recordStatsAndRotator(servingID, model string, attemptedAt time.Time, success bool, usage map[string]any, finish string) {
	if s.Rotator != nil && servingID != "" {
		s.Rotator.RecordAttemptOutcome(servingID, model, attemptedAt, success, usage)
	}
	if s.Stats != nil {
		status := "error"
		if success {
			status = "success"
		}
		s.Stats.Record(model, status, usage, finish)
	}
}

func (s *Service) recordTerminalError(servingID, model string, err error) {
	if err == nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return
	}
	e := domain.AsError(err)
	// Rate limits were already counted in handleAttemptError.
	if e.Kind == domain.KindUsageLimit {
		return
	}
	if e.Kind == domain.KindVerificationRequired ||
		e.Kind == domain.KindRegionRestricted ||
		e.Kind == domain.KindAccountRestricted ||
		(e.Kind == domain.KindAuth && domain.IsPermanentForbiddenMessage(e.Message)) {
		if s.Stats != nil {
			s.Stats.Record(model, "error", nil, "")
		}
		return
	}
	s.recordStatsAndRotator(servingID, model, time.Time{}, false, nil, "")
}

// traceFromContext extracts the per-request signature trace (nil outside
// model calls).
func traceFromContext(ctx context.Context) *signatures.Trace {
	if v, ok := requestctx.Trace(ctx).(*signatures.Trace); ok {
		return v
	}
	return nil
}

func partSignatureCarrier(part map[string]any) (string, string, string) {
	if part == nil {
		return "unknown", "", ""
	}
	if fc, ok := part["functionCall"].(map[string]any); ok {
		name, _ := fc["name"].(string)
		callID, _ := fc["id"].(string)
		return "function_call", name, callID
	}
	if thought, _ := part["thought"].(bool); thought {
		return "thought", "", ""
	}
	if _, ok := part["inlineData"]; ok {
		return "inline_data", "", ""
	}
	if _, ok := part["text"]; ok {
		return "text", "", ""
	}
	return "part", "", ""
}

// generationScope derives the model-turn replay scope for a request.
func generationScope(ctx context.Context, sess gateway.SessionContext, req *GeminiRequest, tools, toolConfig []any) string {
	var systemInstruction any
	if req.SystemInstruction != nil {
		systemInstruction = convertContent(*req.SystemInstruction).ToWire()
	}
	return gateway.ComputeTurnScope(requestctx.KeyID(ctx), sess.AuthFile, sess.AuthUser, req.Model, systemInstruction, tools, toolConfig)
}

func sendFrame(ctx context.Context, out chan<- map[string]any, frame map[string]any) bool {
	select {
	case out <- frame:
		return true
	case <-ctx.Done():
		return false
	}
}

func recordAttempt(ctx context.Context, start time.Time, err error) {
	code, message := 0, ""
	if err != nil {
		code, message, _ = domain.ClassifyPayload(err)
	}
	requestctx.EndAttempt(ctx, time.Since(start), code, message)
}

func recordGenerationConfig(ctx context.Context, gc *wire.GenerationConfig) {
	if requestctx.GetTracker(ctx) == nil || gc == nil {
		return
	}
	effective := map[string]any{}
	for _, key := range []string{"temperature", "top_p", "top_k", "max_tokens"} {
		if value, ok := asFloat(gc.GetAttr(key)); ok {
			effective[key] = value
		}
	}
	thinking := asList(gc.Get(wire.GCThinkingConfig))
	for key, slot := range map[string]int{"thinking_mode": wire.ThinkingModeSlot, "thinking_budget": wire.ThinkingBudgetSlot} {
		if value, ok := asInt(wire.GetAt(thinking, slot)); ok {
			effective[key] = value
		}
	}
	if level, ok := asInt(wire.GetAt(thinking, wire.ThinkingLevelSlot)); ok {
		if name := wire.ThinkingLevel(level).Name(); name != "" {
			effective["thinking_level"] = strings.ToLower(name)
		}
	}
	requestctx.SetEffectiveParameters(ctx, effective)
	requestctx.RecordEvent(ctx, "configured", "已解析生成参数")
}

// A generation is local to one request, including all its attempts.
type generation struct {
	model             string
	req               *GeminiRequest
	wireReq           *wire.Request
	tools, toolConfig []any
	nameRestore       map[string]string
	anti              *AntiTruncationContext
	buffered          bool
	migration         *gateway.HistorySignatureMigration
	trace             *signatures.Trace
	previousID        string
}

func newGeneration(ctx context.Context, model string, req *GeminiRequest, antiOverride *bool) (*generation, error) {
	requestedModel := strings.TrimPrefix(model, "models/")
	variant, _ := ResolveModelVariant(model)
	model = variant.ModelPath
	req.Model = model
	tracker := requestctx.GetTracker(ctx)
	if tracker != nil {
		tracker.SetModel(strings.TrimPrefix(model, "models/"), requestedModel)
	}
	nameRestore := ExtractFunctionNameRestore(req.Tools)
	wrappedReq, _ := ApplyMeowWrap(req, model)
	wireReq, normTools, normToolConfig, err := BuildWireRequest(wrappedReq)
	if err != nil {
		return nil, err
	}
	recordGenerationConfig(ctx, wireReq.GenerationConfig)
	override := antiOverride
	if variant.AntiTruncation && override == nil {
		v := true
		override = &v
	}
	atCtx := PrepareAntiTruncation(wrappedReq, wireReq, override)
	var migration *gateway.HistorySignatureMigration
	if wrappedReq.MigrateHistory {
		migration = gateway.NewHistorySignatureMigration()
	}
	trace := traceFromContext(ctx)
	if trace != nil {
		trace.RecordClientContents(wireReq.Contents)
	}
	return &generation{model: model, req: wrappedReq, wireReq: wireReq, tools: normTools, toolConfig: normToolConfig,
		nameRestore: nameRestore, anti: atCtx, buffered: variant.Buffered && atCtx.Active, migration: migration, trace: trace}, nil
}

func (s *Service) prepareAttempt(ctx context.Context, g *generation, retries *generationRetries, attempt int, serving accounts.Meta, sess gateway.SessionContext) (*gateway.Prepared, time.Time, error) {
	servingID := serving.ID
	model := g.model
	if g.previousID != "" && servingID != g.previousID {
		retries.auth403 = 0
		retries.prepared = nil
		if g.req.MigrateHistory {
			g.migration = gateway.NewHistorySignatureMigration()
		}
	}
	g.previousID = servingID
	retries.gen = g
	retries.servingTier = serving.Tier

	s.recordAccountMeta(ctx, serving, sess, model)
	scope := ""
	if !g.anti.Active {
		scope = generationScope(ctx, sess, g.req, g.tools, g.toolConfig)
	}
	if g.trace != nil {
		g.trace.SetContext(requestctx.RequestID(ctx), strings.TrimPrefix(model, "models/"), servingID)
		g.trace.ResetAttempt()
	}
	attemptStart := time.Now()
	var err error
	prep := retries.prepared
	retries.prepared = nil
	if prep == nil {
		prep, err = s.Client.Prepare(ctx, g.wireReq, &gateway.GenerationOptions{Account: &sess, Scope: scope, Migration: g.migration, Trace: g.trace, RequestID: requestctx.RequestID(ctx), Attempt: attempt + 1})
	}
	if err == nil {
		retries.lastPrepared = prep
	}
	return prep, attemptStart, err
}

func (s *Service) applyPassiveThinkingFallback(g *generation) {
	if s == nil || s.Discovery == nil || g == nil || g.wireReq == nil || g.wireReq.GenerationConfig == nil {
		return
	}
	gc := g.wireReq.GenerationConfig
	tc := asList(gc.Get(wire.GCThinkingConfig))
	lvl, ok := asInt(wire.GetAt(tc, wire.ThinkingLevelSlot))
	if !ok || lvl <= 0 {
		return
	}
	rejected := s.Discovery.RejectedThinkingLevels(g.model)
	if !rejected[lvl] {
		return
	}
	updatedTC := append([]any(nil), tc...)
	if fb, hasFB := s.Discovery.SuggestFallbackThinkingLevel(g.model, lvl); hasFB {
		wire.SetAt(&updatedTC, wire.ThinkingLevelSlot, fb)
		gc.Set(wire.GCThinkingConfig, wire.TrimTrailingNil(updatedTC))
		logging.Info("gateway", "模型 %s 命中被动拒绝缓存，思考档位 %d 自动调整为 %d", g.model, lvl, fb)
	} else {
		wire.SetAt(&updatedTC, wire.ThinkingLevelSlot, nil)
		updatedTC = wire.TrimTrailingNil(updatedTC)
		if len(updatedTC) == 0 {
			gc.Set(wire.GCThinkingConfig, nil)
		} else {
			gc.Set(wire.GCThinkingConfig, updatedTC)
		}
		gc.Values = wire.TrimTrailingNil(gc.Values)
		logging.Info("gateway", "模型 %s 命中被动拒绝缓存，移除显式思考档位 %d", g.model, lvl)
	}
}

// GenerateContent performs a unary generation with retries and failover.
func (s *Service) GenerateContent(ctx context.Context, model string, req *GeminiRequest, antiOverride *bool) (map[string]any, error) {
	g, err := newGeneration(ctx, model, req, antiOverride)
	if err != nil {
		return nil, err
	}
	s.applyPassiveThinkingFallback(g)
	return s.generateBuffered(ctx, g, false)
}

// Unary and buffered streaming requests share retries, accounting and output restoration.
func (s *Service) generateBuffered(ctx context.Context, g *generation, stream bool) (map[string]any, error) {
	model := g.model
	tracker := requestctx.GetTracker(ctx)
	retries := generationRetries{maxAttempts: s.maxRetries()}
	attempts := retries.maxAttempts + 5
	var lastErr error

	for attempt := 0; attempt < attempts; attempt++ {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		serving, sess, err := s.captureAccountCtx(ctx, model, retries.takeAccount())
		if err != nil {
			return nil, err
		}
		servingID := serving.ID
		prep, attemptStart, err := s.prepareAttempt(ctx, g, &retries, attempt, serving, sess)
		var output *domain.ModelOutput
		if err == nil {
			output, err = s.Client.ExecutePrepared(ctx, prep)
		}
		if err == nil && len(output.Candidates) == 0 {
			err = domain.TransportErrorf("upstream returned no usable content or finish reason on HTTP 200")
		}
		recordAttempt(ctx, attemptStart, err)
		if stream && ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if err == nil {
			waa.Default.RecordProofAccepted(servingID)
			RestoreAntiTruncationOutput(output, g.anti)
			RestoreOutputFunctionNames(output, g.nameRestore)
			responseModel := output.Model
			if responseModel == "" {
				responseModel = strings.TrimPrefix(model, "models/")
			}
			if prefix := unaryChatPrefixFromContext(ctx); !stream && prefix != nil {
				prefix.Inspect(output)
			}
			resp := BuildGeminiResponse(output, responseModel)
			finish := domain.ToGeminiFinishReason(output.Candidates[0].FinishReason, output.Candidates[0].FinishReasonSet)
			if tracker != nil {
				tracker.SetFinishReason(finish)
				tracker.SetUsage(output.Usage)
			}
			if !HasBufferedOutput(resp) {
				resp = appendDiagnostic(resp, fmt.Sprintf(EmptyOutputDiagnostic, finish))
				if stream {
					resp[nativeOutputDiagnostic] = true
				}
				s.recordStatsAndRotator(servingID, model, attemptStart, false, nil, finish)
			} else {
				s.recordStatsAndRotator(servingID, model, attemptStart, true, output.Usage, finish)
			}
			return resp, nil
		}
		lastErr = err
		if domain.IsCorruptedThoughtSignature(err) && g.migration != nil && !g.migration.Retrying && len(g.migration.Candidates) > 0 {
			// Upstream rejected an externally-imported history
			// signature: retry once with SKIP-migrated turns.
			g.migration.Retrying = true
			retries.account = retryAccount{id: servingID}
			continue
		}
		retry, httpErr := s.handleAttemptError(ctx, err, model, servingID, &retries, false)
		if !retry {
			s.recordTerminalError(servingID, model, httpErr)
			if tracker != nil {
				_, msg, _ := domain.ClassifyPayload(httpErr)
				tracker.SetError(msg)
			}
			return nil, httpErr
		}
		if httpErr != nil {
			lastErr = httpErr
		}
	}
	if lastErr == nil {
		lastErr = domain.TransportErrorf("upstream request failed after retries")
	}
	s.recordTerminalError(g.previousID, model, lastErr)
	if tracker != nil {
		_, msg, _ := domain.ClassifyPayload(lastErr)
		tracker.SetError(msg)
	}
	return nil, lastErr
}

func appendDiagnostic(resp map[string]any, text string) map[string]any {
	candidates, _ := resp["candidates"].([]any)
	if len(candidates) > 0 {
		if cm, ok := candidates[0].(map[string]any); ok {
			content, _ := cm["content"].(map[string]any)
			parts, _ := content["parts"].([]any)
			parts = append(parts, map[string]any{"text": text})
			content["parts"] = parts
			cm["content"] = content
			candidates[0] = cm
			resp["candidates"] = candidates
		}
	}
	return resp
}

type generationRetries struct {
	maxAttempts      int
	transient        int
	auth403          int
	trial403         map[string]int
	thinkingAdjusted bool
	servingTier      string
	gen              *generation
	account          retryAccount
	prepared         *gateway.Prepared
	lastPrepared     *gateway.Prepared
	auth401Probed    map[string]bool
	excludedAccounts map[string]bool
}

func (r *generationRetries) excludeAccount(id string) map[string]bool {
	if id == "" {
		return r.excludedAccounts
	}
	if r.excludedAccounts == nil {
		r.excludedAccounts = map[string]bool{}
	}
	r.excludedAccounts[id] = true
	return r.excludedAccounts
}

func (r *generationRetries) takeAccount() retryAccount {
	next := r.account
	r.account = retryAccount{}
	return next
}

func (r *generationRetries) retryTransient(ctx context.Context, err error, servingID string, limit int, backoff bool) (bool, error) {
	if r.transient >= min(limit, r.maxAttempts-1) {
		return false, err
	}
	if backoff && !sleepBackoff(ctx, r.transient) {
		return false, ctx.Err()
	}
	r.transient++
	r.account = retryAccount{id: servingID, alternate: backoff}
	return true, nil
}

func (s *Service) tryRecoverExpiredSession(ctx context.Context, accountID string) bool {
	if s == nil || s.Store == nil || accountID == "" {
		return false
	}
	meta, before, err := s.Store.LoadCredentials(accountID)
	if err != nil || len(before) == 0 {
		return false
	}
	proxy := ""
	if meta.ProxyURL != nil && strings.TrimSpace(*meta.ProxyURL) != "" {
		proxy = strings.TrimSpace(*meta.ProxyURL)
	} else if s.Client != nil && s.Client.Session != nil {
		proxy = s.Client.Session.GlobalProxy()
	}
	probeCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	warm, err := accounts.WarmupSession(probeCtx, before, proxy)
	if err != nil || !warm.Alive {
		return false
	}
	current := before
	anyChanged := false
	if len(warm.Updated) > 0 {
		changed, cerr := s.commitRotatedCookies(accountID, current, warm.Updated)
		if errors.Is(cerr, accounts.ErrCookiesChanged) {
			return false
		}
		if cerr == nil && len(changed) > 0 {
			anyChanged = true
			if reloaded, lerr := s.Store.LoadCookies(accountID); lerr == nil && len(reloaded) > 0 {
				current = reloaded
			}
		}
	}
	if config.CookieKeepalive().AllowDirectRotate {
		rctx, rcancel := context.WithTimeout(ctx, 15*time.Second)
		updated, rerr := accounts.RotateCookies(rctx, current, proxy)
		rcancel()
		if rerr == nil {
			changed, cerr := s.commitRotatedCookies(accountID, current, updated)
			if cerr == nil && len(changed) > 0 {
				anyChanged = true
			} else if cerr == nil && s.Client != nil && s.Client.Session != nil && s.Store.ActiveID() == accountID {
				s.Client.Session.InvalidateProofCache()
			}
		}
	}
	if !anyChanged {
		if _, after, lerr := s.Store.LoadCredentials(accountID); lerr == nil {
			for _, name := range transport.RotatingSessionCookieNames {
				if after[name] != "" && after[name] != before[name] {
					anyChanged = true
					break
				}
			}
		}
	}
	if anyChanged {
		if s.Rotator != nil {
			s.Rotator.ClearSessionExpired(accountID)
		}
		logging.Info("accounts", "账号 %s 触发 401 后完成 Cookie 轮换，原地重试", accountID)
		return true
	}
	return false
}

func (s *Service) handleAttemptError(ctx context.Context, err error, model, servingID string, retries *generationRetries, yielded bool) (bool, error) {
	curPrepared := retries.lastPrepared
	retries.lastPrepared = nil
	retries.prepared = nil
	if ctx.Err() != nil {
		return false, ctx.Err()
	}
	e := domain.AsError(err)
	required := s.requiredTiers(model)
	switch {
	case e.Kind == domain.KindSessionExpired:
		if !yielded && servingID != "" && !retries.auth401Probed[servingID] {
			if retries.auth401Probed == nil {
				retries.auth401Probed = map[string]bool{}
			}
			retries.auth401Probed[servingID] = true
			if s.tryRecoverExpiredSession(ctx, servingID) {
				retries.account = retryAccount{id: servingID}
				return true, nil
			}
		}
		if !yielded && s.switchForRetryExcluding(&retries.account, model, servingID, required, true, false, retries.excludeAccount(servingID)) {
			return true, nil
		}
		if yielded && s.Rotator != nil && servingID != "" {
			s.Rotator.RecordSessionExpired(servingID, true)
		}
		return false, e
	case e.Kind == domain.KindVerificationRequired:
		if !yielded && s.switchForRetryExcluding(&retries.account, model, servingID, required, false, true, retries.excludeAccount(servingID)) {
			return true, nil
		}
		if yielded && servingID != "" {
			if s.Store != nil {
				_, _ = s.Store.Edit(servingID, func(meta *accounts.Meta) {
					meta.VerificationRequired = true
					meta.Enabled = false
				})
			}
			if s.Rotator != nil {
				s.Rotator.RecordAuthError(servingID, model)
			}
		}
		return false, e
	case e.Kind == domain.KindRegionRestricted:
		logging.Warning("accounts", "账号 %s 触发地区限制（请检查代理出口节点）: %s", servingID, e.Message)
		if !yielded && s.switchForRetryExcluding(&retries.account, model, servingID, required, false, false, retries.excludeAccount(servingID)) {
			return true, nil
		}
		return false, e
	case e.Kind == domain.KindAccountRestricted:
		if s.Rotator != nil && servingID != "" {
			s.Rotator.RecordAuthError(servingID, model)
		}
		if !yielded && s.switchForRetryExcluding(&retries.account, model, servingID, required, false, false, retries.excludeAccount(servingID)) {
			return true, nil
		}
		return false, e
	case e.Kind == domain.KindModelUnavailable:
		if s.Rotator != nil && servingID != "" {
			s.Rotator.RecordModelUnsupported(servingID, model, e.Message, 24*time.Hour)
		}
		logging.Warning("accounts", "账号 %s 在模型 %s 上无使用权限，已单模型隔离 24h: %s", servingID, model, e.Message)
		if !yielded && s.switchForRetryExcluding(&retries.account, model, servingID, required, false, false, retries.excludeAccount(servingID)) {
			return true, nil
		}
		return false, e
	case e.Kind == domain.KindAuth:
		if yielded {
			waa.Default.RecordProofAccepted(servingID)
			return false, e
		}
		if domain.IsPermanentForbiddenMessage(e.Message) {
			if s.Rotator != nil && servingID != "" {
				s.Rotator.RecordAuthError(servingID, model)
			}
			if s.switchForRetryExcluding(&retries.account, model, servingID, required, false, false, retries.excludeAccount(servingID)) {
				return true, nil
			}
			return false, e
		}
		if servingID != "" && strings.EqualFold(strings.TrimSpace(retries.servingTier), "Pro_Trial") && s.Discovery != nil && s.Discovery.IsPaidModel(model) {
			if retries.trial403 == nil {
				retries.trial403 = map[string]int{}
			}
			retries.trial403[servingID]++
			if retries.trial403[servingID] >= 2 {
				if s.Rotator != nil {
					s.Rotator.RecordModelUnsupported(servingID, model, "试用/免费 Pro 账号在付费模型连续触发 403 权限拒绝", 24*time.Hour)
				}
				logging.Warning("accounts", "试用 Pro 账号 %s 在付费模型 %s 连续 2 次触发 403，已单模型隔离 24h", servingID, model)
				if s.switchForRetryExcluding(&retries.account, model, servingID, required, false, false, retries.excludeAccount(servingID)) {
					return true, nil
				}
				return false, e
			}
		}
		retries.auth403++
		count := retries.auth403
		waa.Default.RecordProofRejected(servingID)
		if count == 1 && !waa.Default.IsDegraded() && s.Rotator != nil && servingID != "" {
			s.Rotator.RecordAuthError(servingID, model)
		}
		if waa.Default.IsDegraded() && count >= 3 {
			return false, domain.AuthErrorf("WAA proof signer circuit breaker open (cooldown %ds): %s", waa.Default.CooldownRemaining(), e.Message)
		}
		switch count {
		case 1, 2:
			retries.prepared = curPrepared
			retries.account = retryAccount{id: servingID}
			return true, nil
		case 3, 4:
			if s.Client != nil && s.Client.Session != nil {
				s.Client.Session.InvalidateProofCache()
			}
			s.rotateAccountCookies(ctx, servingID)
			retries.account = retryAccount{id: servingID}
			return true, nil
		case 5:
			if s.switchForRetry(&retries.account, model, servingID, required, false, false) {
				return true, nil
			}
			return false, e
		default:
			return false, e
		}
	case e.Kind == domain.KindUsageLimit:
		if s.Rotator != nil && servingID != "" {
			s.Rotator.RecordRateLimitedWithInfo(servingID, model, e.QuotaInfo)
			s.Rotator.RecordRateLimitedRequest(servingID, model)
			if domain.IsZeroQuotaLimitError(e) {
				s.Rotator.RecordModelUnsupported(servingID, model, "上游返回该账号在此模型上的配额上限为 0 (limit=0)", 24*time.Hour)
				logging.Warning("accounts", "账号 %s 在模型 %s 上配额上限为 0 (limit=0)，已单模型隔离 24h", servingID, model)
			}
		}
		if s.Stats != nil {
			s.Stats.Record(model, "rate_limited", nil, "")
		}
		if !yielded && s.switchForRetry(&retries.account, model, servingID, required, false, false) {
			return true, nil
		}
		return false, e
	case !yielded && e.Kind == domain.KindRequest && e.Status == 400 && !retries.thinkingAdjusted && domain.IsThinkingLevelRejectedError(e) && s.Discovery != nil && retries.gen != nil && retries.gen.wireReq != nil && retries.gen.wireReq.GenerationConfig != nil:
		gc := retries.gen.wireReq.GenerationConfig
		tc := asList(gc.Get(wire.GCThinkingConfig))
		lvl, ok := asInt(wire.GetAt(tc, wire.ThinkingLevelSlot))
		if ok && lvl > 0 {
			s.Discovery.RecordRejectedThinkingLevel(model, lvl)
			retries.thinkingAdjusted = true
			if fb, hasFB := s.Discovery.SuggestFallbackThinkingLevel(model, lvl); hasFB {
				updatedTC := append([]any(nil), tc...)
				wire.SetAt(&updatedTC, wire.ThinkingLevelSlot, fb)
				gc.Set(wire.GCThinkingConfig, wire.TrimTrailingNil(updatedTC))
				logging.Warning("gateway", "模型 %s 上游 400 拒绝思考档位 %d，已被动记录 6h 并降级至 %d 重试", model, lvl, fb)
			} else {
				updatedTC := append([]any(nil), tc...)
				wire.SetAt(&updatedTC, wire.ThinkingLevelSlot, nil)
				updatedTC = wire.TrimTrailingNil(updatedTC)
				if len(updatedTC) == 0 {
					gc.Set(wire.GCThinkingConfig, nil)
				} else {
					gc.Set(wire.GCThinkingConfig, updatedTC)
				}
				gc.Values = wire.TrimTrailingNil(gc.Values)
				logging.Warning("gateway", "模型 %s 上游 400 拒绝思考档位 %d，已被动记录 6h 并移除显式档位重试", model, lvl)
			}
			retries.account = retryAccount{id: servingID}
			return true, nil
		}
		return false, e
	case !yielded && domain.IsQuotaCounting503(e):
		return false, e
	case !yielded && e.Kind == domain.KindRequest && e.Status == 204:
		return retries.retryTransient(ctx, e, servingID, 1, false)
	case !yielded && domain.IsTransientRPCError(e):
		return retries.retryTransient(ctx, e, servingID, 2, false)
	case !yielded && domain.IsRetryableUpstreamError(e):
		if s.Rotator != nil && servingID != "" {
			s.Rotator.RecordNetworkFault(servingID, model)
		}
		return retries.retryTransient(ctx, e, servingID, 2, true)
	}
	return false, e
}

func sleepBackoff(ctx context.Context, attempt int) bool {
	if attempt < 0 {
		attempt = 0
	}
	if attempt > 6 {
		attempt = 6
	}
	delay := 0.5 * float64(int(1)<<uint(attempt)) * (0.8 + 0.4*rand.Float64())
	timer := time.NewTimer(time.Duration(delay * float64(time.Second)))
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

// CountTokens performs the CountTokens RPC with retries.
func (s *Service) CountTokens(ctx context.Context, model string, req *GeminiRequest) (map[string]any, error) {
	variant, _ := ResolveModelVariant(model)
	model = variant.ModelPath
	if len(req.Contents) == 0 {
		return nil, domain.RequestError(400, "contents is required")
	}
	wrappedReq, _ := ApplyMeowWrap(req, model)
	contents, err := countContents(model, wrappedReq)
	if err != nil {
		return nil, err
	}
	required := s.requiredTiers(model)
	attempts := s.maxRetries() + 2
	var next retryAccount
	var lastErr error
	for attempt := 0; attempt < attempts; attempt++ {
		if ctx.Err() != nil {
			return nil, domain.AsError(ctx.Err())
		}
		serving, sess, err := s.captureAccountCtx(ctx, model, next)
		if err != nil {
			return nil, err
		}
		servingID := serving.ID
		total, err := s.Client.CountTokens(ctx, model, contents, sess)
		if err == nil {
			return map[string]any{"totalTokens": total}, nil
		}
		e := domain.AsError(err)
		lastErr = e
		switch {
		case e.Kind == domain.KindVerificationRequired:
			if s.switchForRetry(&next, model, servingID, required, false, true) {
				continue
			}
			return nil, e
		case e.Kind == domain.KindRegionRestricted:
			logging.Warning("accounts", "CountTokens 账号 %s 触发地区限制（请检查代理出口节点）: %s", servingID, e.Message)
			if s.switchForRetry(&next, model, servingID, required, false, false) {
				continue
			}
			return nil, e
		case e.Kind == domain.KindAccountRestricted:
			if s.Rotator != nil && servingID != "" {
				s.Rotator.RecordAuthError(servingID, model)
			}
			if s.switchForRetry(&next, model, servingID, required, false, false) {
				continue
			}
			return nil, e
		case e.Kind == domain.KindSessionExpired:
			if s.switchForRetry(&next, model, servingID, required, true, false) {
				continue
			}
			return nil, e
		case e.Kind == domain.KindAuth:
			if attempt == 0 && s.switchForRetry(&next, model, servingID, required, false, false) {
				continue
			}
			return nil, e
		case e.Kind == domain.KindUsageLimit:
			if s.Rotator != nil && servingID != "" {
				s.Rotator.RecordRateLimitedWithInfo(servingID, model, e.QuotaInfo)
			}
			// A count rate limit belongs to this request. Return it without
			// selecting another account or exposing the upstream response body.
			return nil, domain.UsageLimitf("Upstream CountTokens rate limit reached.")
		default:
			if e.Kind == domain.KindTransport && ctx.Err() == nil && !errors.Is(err, context.DeadlineExceeded) && !errors.Is(err, context.Canceled) {
				return nil, domain.TransportErrorf("Upstream CountTokens did not return a usable response.")
			}
			return nil, e
		}
	}
	if lastErr == nil {
		lastErr = domain.TransportErrorf("countTokens failed after retries")
	}
	return nil, lastErr
}

// StreamGenerateContent performs a streaming generation with retries.
func (s *Service) StreamGenerateContent(ctx context.Context, model string, req *GeminiRequest, antiOverride *bool, includeStartUsage bool) (<-chan map[string]any, error) {
	g, err := newGeneration(ctx, model, req, antiOverride)
	if err != nil {
		return nil, err
	}
	model = g.model
	responseModel := strings.TrimPrefix(model, "models/")
	tracker := requestctx.GetTracker(ctx)
	out := make(chan map[string]any, 1)
	go func() {
		defer close(out)
		if g.buffered {
			resp, err := s.generateBuffered(ctx, g, true)
			if ctx.Err() != nil {
				return
			}
			if err != nil {
				resp = StreamFailureFrame(err)
			}
			sendFrame(ctx, out, resp)
			return
		}
		retries := generationRetries{maxAttempts: s.maxRetries()}
		attempts := retries.maxAttempts + 5
		var lastErr error

		for attempt := 0; attempt < attempts; attempt++ {
			if ctx.Err() != nil {
				return
			}
			serving, sess, err := s.captureAccountCtx(ctx, model, retries.takeAccount())
			if err != nil {
				sendFrame(ctx, out, StreamFailureFrame(err))
				return
			}
			servingID := serving.ID
			attemptCtx, cancelAttempt := context.WithCancel(ctx)
			prep, attemptStart, err := s.prepareAttempt(attemptCtx, g, &retries, attempt, serving, sess)
			var events <-chan gateway.Event
			if err == nil {
				events, err = s.Client.ExecutePreparedStream(attemptCtx, prep)
			}
			if err != nil {
				cancelAttempt()
				lastErr = err
				recordAttempt(ctx, attemptStart, err)
				if ctx.Err() != nil {
					return
				}
				retry, httpErr := s.handleAttemptError(ctx, err, model, servingID, &retries, false)
				if retry {
					if httpErr != nil {
						lastErr = httpErr
					}
					continue
				}
				s.recordTerminalError(servingID, model, httpErr)
				if tracker != nil {
					_, msg, _ := domain.ClassifyPayload(httpErr)
					tracker.SetError(msg)
				}
				sendFrame(ctx, out, StreamFailureFrame(httpErr))
				return
			}
			atStream := NewAntiTruncationStream(g.anti)
			outAsm := NewOutToolAssembler()
			yielded := false
			hasVisibleOutput := false
			var lastUsage map[string]any
			var responseID string
			finishReason := 0
			finishSet := false
			completed := false
			stoppedByTag := false
			non200Status := 0
			var streamErr error
			emitOutParts := func(outParts []OutPart) bool {
				for _, outPart := range outParts {
					if len(outPart.Part) == 0 {
						continue
					}
					RestoreOutPartFunctionNames(outPart.Part, g.nameRestore)
					if !yielded {
						waa.Default.RecordProofAccepted(servingID)
					}
					if partHasContent(outPart.Part) {
						hasVisibleOutput = true
					}
					frame := map[string]any{
						"modelVersion": responseModel,
						"candidates": []any{map[string]any{
							"content": map[string]any{"role": "model", "parts": []any{outPart.Part}},
							"index":   0,
						}},
					}
					if includeStartUsage && !yielded && len(lastUsage) > 0 {
						frame["usageMetadata"] = EncodeUsageMetadata(lastUsage)
					}
					if responseID != "" {
						frame["responseId"] = responseID
					}
					if !sendFrame(ctx, out, frame) {
						return false
					}
					yielded = true
				}
				return true
			}
			for ev := range events {
				switch ev.Type {
				case "status":
					if ev.Status != 200 {
						// Do not break here: the client emits the typed
						// error event (429/401/403/400) right after status.
						non200Status = ev.Status
					}
				case "usage":
					if len(ev.Usage) > 0 {
						lastUsage = ev.Usage
					}
				case "response_id":
					responseID = ev.ResponseID
				case "ordered_parts":
					if !emitOutParts(outAsm.Feed(atStream.FeedParts(ev.Parts))) {
						cancelAttempt()
						recordAttempt(ctx, attemptStart, ctx.Err())
						if hasVisibleOutput {
							s.recordStatsAndRotator(servingID, model, attemptStart, true, lastUsage, "CANCELLED")
						}
						return
					}
					if atStream.StopMatched() {
						cancelAttempt()
						if !emitOutParts(outAsm.BlockTools()) {
							recordAttempt(ctx, attemptStart, ctx.Err())
							if hasVisibleOutput {
								s.recordStatsAndRotator(servingID, model, attemptStart, true, lastUsage, "CANCELLED")
							}
							return
						}
						finishReason, finishSet = wire.FinishStop, true
						completed = true
						stoppedByTag = true
					}
				case "tool_interruption":
					atStream.Interrupt()
					if !emitOutParts(outAsm.BlockTools()) {
						cancelAttempt()
						recordAttempt(ctx, attemptStart, ctx.Err())
						if hasVisibleOutput {
							s.recordStatsAndRotator(servingID, model, attemptStart, true, lastUsage, "CANCELLED")
						}
						return
					}
				case "finish_reason":
					finishReason, finishSet, _ = atStream.RewriteFinish(ev.FinishReason, ev.FinishSet)
				case "error":
					streamErr = ev.Err
				case "done":
					completed = true
				}
				if streamErr != nil || stoppedByTag {
					break
				}
			}
			cancelAttempt()
			if ctx.Err() != nil {
				recordAttempt(ctx, attemptStart, ctx.Err())
				if hasVisibleOutput {
					s.recordStatsAndRotator(servingID, model, attemptStart, true, lastUsage, "CANCELLED")
				}
				return
			}
			if streamErr == nil && non200Status != 0 {
				streamErr = domain.RequestError(non200Status, "upstream rejected the stream")
			}
			if streamErr == nil && !completed {
				streamErr = domain.TransportErrorf("upstream stream closed without a terminal event")
			}
			recordAttempt(ctx, attemptStart, streamErr)
			if streamErr == nil {
				if !yielded {
					waa.Default.RecordProofAccepted(servingID)
				}
				tailFeed := outAsm.Feed(atStream.Done())
				if !emitOutParts(tailFeed) {
					if hasVisibleOutput {
						s.recordStatsAndRotator(servingID, model, attemptStart, true, lastUsage, "CANCELLED")
					}
					return
				}
				finalCalls := outAsm.Finish(finishReason, finishSet)
				if !emitOutParts(finalCalls) {
					if hasVisibleOutput {
						s.recordStatsAndRotator(servingID, model, attemptStart, true, lastUsage, "CANCELLED")
					}
					return
				}
				finishStr := domain.ToGeminiFinishReason(finishReason, finishSet)
				if !hasVisibleOutput {
					logging.Warning("model", "流式响应为空: model=%s finish=%s", responseModel, finishStr)
					diagFrame := map[string]any{
						"modelVersion": responseModel,
						"candidates": []any{map[string]any{
							"content": map[string]any{
								"role":  "model",
								"parts": []any{map[string]any{"text": fmt.Sprintf(EmptyOutputDiagnostic, finishStr)}},
							},
							"index": 0,
						}},
						nativeOutputDiagnostic: true,
					}
					if responseID != "" {
						diagFrame["responseId"] = responseID
					}
					if includeStartUsage && len(lastUsage) > 0 {
						diagFrame["usageMetadata"] = EncodeUsageMetadata(lastUsage)
					}
					if !sendFrame(ctx, out, diagFrame) {
						return
					}
				}
				terminal := map[string]any{
					"modelVersion": responseModel,
					"candidates": []any{map[string]any{
						"content":      map[string]any{"role": "model", "parts": []any{}},
						"finishReason": finishStr,
						"index":        0,
					}},
					"usageMetadata": EncodeUsageMetadata(lastUsage),
				}
				if responseID != "" {
					terminal["responseId"] = responseID
				}
				if !sendFrame(ctx, out, terminal) {
					if hasVisibleOutput {
						s.recordStatsAndRotator(servingID, model, attemptStart, true, lastUsage, "CANCELLED")
					}
					return
				}
				if tracker != nil {
					tracker.SetFinishReason(finishStr)
					tracker.SetUsage(lastUsage)
				}
				s.recordStatsAndRotator(servingID, model, attemptStart, hasVisibleOutput, lastUsage, finishStr)
				return
			}
			lastErr = streamErr
			if yielded {
				_ = emitOutParts(outAsm.BlockTools())
				_, httpErr := s.handleAttemptError(ctx, streamErr, model, servingID, &retries, true)
				s.recordTerminalError(servingID, model, httpErr)
				if tracker != nil {
					_, msg, _ := domain.ClassifyPayload(httpErr)
					tracker.SetError(msg)
				}
				sendFrame(ctx, out, StreamFailureFrame(httpErr))
				return
			}
			if domain.IsCorruptedThoughtSignature(streamErr) && g.migration != nil && !g.migration.Retrying && len(g.migration.Candidates) > 0 {
				g.migration.Retrying = true
				retries.account = retryAccount{id: servingID}
				continue
			}
			retry, httpErr := s.handleAttemptError(ctx, streamErr, model, servingID, &retries, false)
			if !retry {
				s.recordTerminalError(servingID, model, httpErr)
				if tracker != nil {
					_, msg, _ := domain.ClassifyPayload(httpErr)
					tracker.SetError(msg)
				}
				sendFrame(ctx, out, StreamFailureFrame(httpErr))
				return
			}
			if httpErr != nil {
				lastErr = httpErr
			}
		}
		if lastErr == nil {
			lastErr = domain.TransportErrorf("upstream request failed after retries")
		}
		s.recordTerminalError(g.previousID, model, lastErr)
		if tracker != nil {
			_, msg, _ := domain.ClassifyPayload(lastErr)
			tracker.SetError(msg)
		}
		sendFrame(ctx, out, StreamFailureFrame(lastErr))
	}()
	return out, nil
}

func partHasContent(part map[string]any) bool {
	if part == nil {
		return false
	}
	for _, key := range []string{"text", "inlineData", "fileData", "videoMetadata", "functionCall", "functionResponse", "executableCode", "codeExecutionResult"} {
		if v, ok := part[key]; ok && v != nil {
			if s, ok := v.(string); !ok || s != "" {
				return true
			}
		}
	}
	return false
}

// GeminiErrorBody preserves a more specific status supplied by the caller.
func GeminiErrorBody(status int, message, statusStr string) map[string]any {
	if statusStr == "" {
		statusStr = domain.GeminiStatus(status)
	}
	return map[string]any{"error": map[string]any{
		"code": status, "message": message, "status": statusStr,
	}}
}

// StreamFailureFrame keeps a local interruption distinct from an upstream failure.
func StreamFailureFrame(err error) map[string]any {
	frame := GeminiErrorBody(domain.ClassifyPayload(err))
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		frame[streamInterrupted] = true
	}
	return frame
}
