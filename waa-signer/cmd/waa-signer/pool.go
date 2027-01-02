package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/Mag1cFall/AIStudio2API/internal/aistudio"
	"github.com/Mag1cFall/AIStudio2API/internal/camoufoxnative"
)

// maxWorkerAge caps hot-worker reuse so page build IDs and visitId do not go
// stale after many hours and trigger 403s.
const maxWorkerAge = 6 * time.Hour

// workerBuildTimeout bounds a singleflight cold start independently of any
// individual waiter's request context.
const workerBuildTimeout = 90 * time.Second

var errWorkerPoolClosed = errors.New("WAA WorkerPool 已关闭")

type poolWorker interface {
	State() aistudio.WorkerState
	ProofByDigest(ctx context.Context, digest, page string) (string, http.Header, error)
	ProtocolHeaders(ctx context.Context, origin string) (http.Header, error)
	SendProtected(ctx context.Context, request aistudio.ProtectedRequest) (*aistudio.RPCResponse, error)
	BrowserStorageState(ctx context.Context) (aistudio.StorageState, error)
	Close() error
}

type workerFactory func(context.Context, string, camoufoxnative.Options, aistudio.StorageState) (poolWorker, error)

// workerInit carries the outcome of an in-flight cold start (singleflight).
// Closing done establishes happens-before for worker and err.
// waiters and cancel are guarded by workerEntry.mu.
type workerInit struct {
	done    chan struct{}
	worker  poolWorker
	err     error
	proxy   string
	waiters int
	cancel  context.CancelFunc
}

type workerEntry struct {
	mu               sync.Mutex
	workerMu         sync.RWMutex
	worker           poolWorker
	inputFingerprint string
	inputCookies     map[cookieIdentity][]fingerprintCookie
	statePath        string
	authUser         int
	proxy            string
	createdAt        time.Time
	lastUsed         time.Time
	detached         bool
	init             *workerInit
}

func (entry *workerEntry) workerSnapshot() poolWorker {
	entry.workerMu.RLock()
	defer entry.workerMu.RUnlock()
	return entry.worker
}

func (entry *workerEntry) setWorker(worker poolWorker) {
	entry.workerMu.Lock()
	defer entry.workerMu.Unlock()
	entry.worker = worker
}

type WorkerPool struct {
	mu          sync.RWMutex
	closed      bool
	closeCtx    context.Context
	closeCancel context.CancelFunc
	entries     map[string]*workerEntry
	stateDir    string
	proxy       string
	locale      string
	timezone    string
	maxWorkers  int
	idleTTL     time.Duration
	factory     workerFactory
}

func NewWorkerPool(stateDir, proxy, locale, timezone string, maxWorkers int, idleTTL time.Duration) *WorkerPool {
	if maxWorkers <= 0 {
		maxWorkers = 32
	}
	if idleTTL <= 0 {
		idleTTL = 30 * time.Minute
	}
	closeCtx, closeCancel := context.WithCancel(context.Background())
	return &WorkerPool{
		closeCtx:    closeCtx,
		closeCancel: closeCancel,
		entries:     make(map[string]*workerEntry),
		stateDir:    stateDir,
		proxy:       proxy,
		locale:      locale,
		timezone:    timezone,
		maxWorkers:  maxWorkers,
		idleTTL:     idleTTL,
		factory:     createNativeWorker,
	}
}

func createNativeWorker(ctx context.Context, key string, opts camoufoxnative.Options, state aistudio.StorageState) (poolWorker, error) {
	if err := os.MkdirAll(filepath.Dir(opts.StorageStatePath), 0o700); err != nil {
		return nil, fmt.Errorf("创建账户状态目录失败: %w", err)
	}
	if err := aistudio.WriteStorageState(opts.StorageStatePath, state); err != nil {
		return nil, fmt.Errorf("写入 storage-state.json 失败: %w", err)
	}
	return aistudio.NewSpiderMonkeyWorker(ctx, key, opts)
}

func (p *WorkerPool) CloseAll() {
	p.mu.Lock()
	p.closed = true
	if p.closeCancel != nil {
		p.closeCancel()
	}
	entries := make([]*workerEntry, 0, len(p.entries))
	for _, entry := range p.entries {
		entries = append(entries, entry)
	}
	p.entries = make(map[string]*workerEntry)
	p.mu.Unlock()

	for _, entry := range entries {
		entry.mu.Lock()
		entry.detached = true
		worker := entry.workerSnapshot()
		entry.setWorker(nil)
		entry.inputFingerprint = ""
		entry.inputCookies = nil
		entry.mu.Unlock()
		if worker != nil {
			_ = worker.Close()
		}
	}
}

func (p *WorkerPool) ActiveCount() int {
	p.mu.RLock()
	entries := make([]*workerEntry, 0, len(p.entries))
	for _, entry := range p.entries {
		entries = append(entries, entry)
	}
	p.mu.RUnlock()
	count := 0
	for _, entry := range entries {
		if worker := entry.workerSnapshot(); worker != nil {
			st := worker.State()
			if st.Phase == aistudio.WorkerReady || st.Phase == aistudio.WorkerBusy {
				count++
			}
		}
	}
	return count
}

func (p *WorkerPool) reapExpired() int {
	now := time.Now()
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return 0
	}
	var detached []*workerEntry
	for key, entry := range p.entries {
		if !entry.mu.TryLock() {
			continue
		}
		worker := entry.workerSnapshot()
		expired := worker != nil && (now.Sub(entry.lastUsed) > p.idleTTL || (!entry.createdAt.IsZero() && now.Sub(entry.createdAt) >= maxWorkerAge))
		staleEmpty := worker == nil && entry.init == nil
		if expired || staleEmpty {
			entry.detached = true
			delete(p.entries, key)
			detached = append(detached, entry)
		}
		entry.mu.Unlock()
	}
	p.mu.Unlock()

	for _, entry := range detached {
		entry.mu.Lock()
		worker := entry.workerSnapshot()
		entry.setWorker(nil)
		entry.inputFingerprint = ""
		entry.inputCookies = nil
		entry.mu.Unlock()
		if worker != nil {
			_ = worker.Close()
		}
	}
	return len(detached)
}

// StartReaper periodically closes idle or over-age workers (every minute).
func (p *WorkerPool) StartReaper(ctx context.Context) {
	go func() {
		ticker := time.NewTicker(time.Minute)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				if n := p.reapExpired(); n > 0 {
					slog.Info("回收空闲或超龄 WAA Worker", "count", n)
				}
			}
		}
	}()
}

func accountKeyFromState(state aistudio.StorageState, authUser int) string {
	now := time.Now()
	seed, ok := state.CookieValue("SAPISID", "https://aistudio.google.com/", now)
	if !ok || seed == "" {
		seed, _ = state.CookieValue("__Secure-3PAPISID", "https://aistudio.google.com/", now)
	}
	if seed == "" {
		seed, _ = state.CookieValue("SID", "https://aistudio.google.com/", now)
	}
	sum := sha256.Sum256([]byte(seed))
	return fmt.Sprintf("acc_%s_u%d", hex.EncodeToString(sum[:6]), authUser)
}

func (p *WorkerPool) getEntry(key string) (*workerEntry, error) {
	var toClose *workerEntry
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return nil, errWorkerPoolClosed
	}
	entry, ok := p.entries[key]
	if !ok {
		if len(p.entries) >= p.maxWorkers {
			var idleKey string
			var idleEntry *workerEntry
			var oldest time.Time
			for k, e := range p.entries {
				if !e.mu.TryLock() {
					continue
				}
				w := e.workerSnapshot()
				initializing := w == nil && e.init != nil
				recentlyUsed := w != nil && time.Since(e.lastUsed) < time.Minute
				busy := w != nil && w.State().Phase == aistudio.WorkerBusy
				empty := w == nil && e.init == nil
				lu := e.lastUsed
				e.mu.Unlock()
				if initializing || recentlyUsed || busy {
					continue
				}
				if empty || idleEntry == nil || lu.Before(oldest) {
					idleKey, idleEntry, oldest = k, e, lu
				}
			}
			// Acquire candidate without blocking p.mu and re-check eligibility.
			if idleEntry != nil {
				if !idleEntry.mu.TryLock() {
					idleEntry = nil
				} else {
					w := idleEntry.workerSnapshot()
					initializing := w == nil && idleEntry.init != nil
					recentlyUsed := w != nil && time.Since(idleEntry.lastUsed) < time.Minute
					busy := w != nil && w.State().Phase == aistudio.WorkerBusy
					if initializing || recentlyUsed || busy {
						idleEntry.mu.Unlock()
						idleEntry = nil
					} else {
						idleEntry.detached = true
						idleEntry.mu.Unlock()
						delete(p.entries, idleKey)
						toClose = idleEntry
					}
				}
			}
			if idleEntry == nil {
				p.mu.Unlock()
				return nil, fmt.Errorf("worker 池已满（%d）且无空闲可回收，拒绝创建新 worker", len(p.entries))
			}
		}
		entry = &workerEntry{}
		p.entries[key] = entry
	}
	p.mu.Unlock()

	if toClose != nil {
		toClose.mu.Lock()
		worker := toClose.workerSnapshot()
		toClose.setWorker(nil)
		toClose.inputFingerprint = ""
		toClose.inputCookies = nil
		toClose.mu.Unlock()
		if worker != nil {
			_ = worker.Close()
		}
	}
	return entry, nil
}

func (p *WorkerPool) AcquireWorker(
	ctx context.Context,
	rawCookies string,
	authUser int,
	model string,
	proxyOverride string,
	forceRecreate bool,
) (poolWorker, string, error) {
	return p.acquireWorker(ctx, rawCookies, authUser, model, proxyOverride, forceRecreate, nil)
}

// AcquireWorkerReplacing replaces the worker only if replaceWorker is still the
// entry's active instance, preventing concurrent callers from destroying a fresh
// replacement created by another goroutine.
func (p *WorkerPool) AcquireWorkerReplacing(
	ctx context.Context,
	rawCookies string,
	authUser int,
	model string,
	proxyOverride string,
	replaceWorker poolWorker,
) (poolWorker, string, error) {
	return p.acquireWorker(ctx, rawCookies, authUser, model, proxyOverride, true, replaceWorker)
}

func (p *WorkerPool) acquireWorker(
	ctx context.Context,
	rawCookies string,
	authUser int,
	model string,
	proxyOverride string,
	forceRecreate bool,
	replaceWorker poolWorker,
) (poolWorker, string, error) {
	state, err := aistudio.ParseCookieText(rawCookies)
	if err != nil {
		return nil, "", fmt.Errorf("解析 Cookie 失败: %w", err)
	}
	inputFingerprint, err := effectiveCookieFingerprint(state)
	if err != nil {
		return nil, "", fmt.Errorf("规范化 Cookie 失败: %w", err)
	}

	key := accountKeyFromState(state, authUser)
	effectiveProxy := normalizeProxySetting(proxyOverride)
	if strings.TrimSpace(proxyOverride) == "" {
		effectiveProxy = p.proxy
	}
	explicitMeta := cookieMetadataExplicit(rawCookies)

	for retry := 0; ; retry++ {
		entry, err := p.getEntry(key)
		if err != nil {
			return nil, "", err
		}

		entry.mu.Lock()
		if entry.detached {
			entry.mu.Unlock()
			if retry >= 2 {
				return nil, "", fmt.Errorf("worker 条目在获取期间被回收，请重试")
			}
			continue
		}

		var stale poolWorker
		recreateState := state
		var previousInputCookies map[cookieIdentity][]fingerprintCookie
		worker := entry.workerSnapshot()
		canReuseCurrent := !forceRecreate || (replaceWorker != nil && worker != replaceWorker)
		if canReuseCurrent && worker != nil && entry.proxy == effectiveProxy {
			st := worker.State()
			if st.Phase == aistudio.WorkerReady || st.Phase == aistudio.WorkerBusy {
				if !entry.createdAt.IsZero() && time.Since(entry.createdAt) >= maxWorkerAge {
					slog.Info(
						"热 Worker 已超过最大复用时长，回收后冷启动加载最新页面",
						"account", key,
						"age", time.Since(entry.createdAt).Truncate(time.Minute).String(),
						"max_age", maxWorkerAge.String(),
					)
					if current, stateErr := worker.BrowserStorageState(ctx); stateErr == nil {
						recreateState = mergeRecreatedState(current, state, time.Now())
					}
					previousInputCookies = entry.inputCookies
				} else {
					reuse := entry.inputFingerprint == inputFingerprint.input
					if !reuse {
						if current, stateErr := worker.BrowserStorageState(ctx); stateErr == nil {
							currentFP, fpErr := effectiveCookieFingerprint(current)
							reuse = fpErr == nil && cookieUpdatesMatchCurrent(inputFingerprint.cookies, entry.inputCookies, currentFP.cookies, explicitMeta)
						}
					}
					if reuse {
						entry.inputFingerprint = inputFingerprint.input
						entry.inputCookies = retainUnsentCookieInputs(entry.inputCookies, inputFingerprint.cookies)
						entry.lastUsed = time.Now()
						entry.mu.Unlock()
						return worker, "hot", nil
					}
				}
			}
		} else if forceRecreate && worker != nil && entry.proxy == effectiveProxy {
			if current, stateErr := worker.BrowserStorageState(ctx); stateErr == nil {
				recreateState = mergeRecreatedState(current, state, time.Now())
			}
			previousInputCookies = entry.inputCookies
		}

		if init := entry.init; init != nil && init.proxy == effectiveProxy {
			init.waiters++
			entry.mu.Unlock()
			worker, ok, waitErr := p.waitForInit(ctx, entry, init)
			if waitErr != nil {
				return nil, "", waitErr
			}
			if !ok {
				if retry >= 2 {
					return nil, "", fmt.Errorf("worker 初始化完成后已被回收，请重试")
				}
				continue
			}
			return worker, "cold", nil
		}

		stale = entry.workerSnapshot()
		entry.setWorker(nil)
		entry.inputFingerprint = ""
		entry.inputCookies = nil
		buildCtx, buildCancel := context.WithTimeout(p.closeCtx, workerBuildTimeout)
		init := &workerInit{
			done:    make(chan struct{}),
			proxy:   effectiveProxy,
			waiters: 1,
			cancel:  buildCancel,
		}
		entry.init = init
		entry.mu.Unlock()

		go func() {
			defer buildCancel()
			if stale != nil {
				_ = stale.Close()
			}
			worker, statePath, buildErr := p.buildWorker(buildCtx, key, recreateState, authUser, model, effectiveProxy)

			entry.mu.Lock()
			superseded := entry.init != init
			if !superseded {
				entry.init = nil
			}
			wasDetached := entry.detached
			if wasDetached || superseded {
				entry.mu.Unlock()
				if worker != nil {
					_ = worker.Close()
				}
				init.worker, init.err = nil, fmt.Errorf("worker 初始化期间条目被回收/取代")
				close(init.done)
				return
			}
			if buildErr == nil {
				entry.setWorker(worker)
				entry.inputFingerprint = inputFingerprint.input
				entry.inputCookies = retainUnsentCookieInputs(previousInputCookies, inputFingerprint.cookies)
				entry.statePath = statePath
				entry.authUser = authUser
				entry.proxy = effectiveProxy
				entry.createdAt = time.Now()
				entry.lastUsed = time.Now()
			}
			entry.mu.Unlock()
			if buildErr != nil {
				wrapped := fmt.Errorf("初始化 SpiderMonkey WAA Worker 失败: %w", buildErr)
				init.worker, init.err = nil, wrapped
				close(init.done)
				return
			}
			init.worker, init.err = worker, nil
			close(init.done)
		}()

		worker, ok, waitErr := p.waitForInit(ctx, entry, init)
		if waitErr != nil {
			return nil, "", waitErr
		}
		if !ok {
			if retry >= 2 {
				return nil, "", fmt.Errorf("worker 初始化完成后已被回收，请重试")
			}
			continue
		}
		return worker, "cold", nil
	}
}

func (p *WorkerPool) waitForInit(ctx context.Context, entry *workerEntry, init *workerInit) (poolWorker, bool, error) {
	select {
	case <-init.done:
		if init.err != nil {
			return nil, false, init.err
		}
		entry.mu.Lock()
		if entry.detached || entry.workerSnapshot() != init.worker {
			entry.mu.Unlock()
			return nil, false, nil
		}
		entry.lastUsed = time.Now()
		entry.mu.Unlock()
		return init.worker, true, nil
	case <-ctx.Done():
		entry.mu.Lock()
		init.waiters--
		if init.waiters == 0 && entry.init == init {
			entry.init = nil
			if init.cancel != nil {
				init.cancel()
			}
		}
		entry.mu.Unlock()
		return nil, false, ctx.Err()
	}
}

func (p *WorkerPool) buildWorker(
	ctx context.Context,
	key string,
	state aistudio.StorageState,
	authUser int,
	model string,
	effectiveProxy string,
) (poolWorker, string, error) {
	cleanModel := strings.TrimPrefix(strings.TrimSpace(model), "models/")
	if cleanModel == "" {
		cleanModel = defaultModel
	}
	statePath := filepath.Join(p.stateDir, key, "storage-state.json")
	opts := camoufoxnative.Options{
		StorageStatePath: statePath,
		Model:            cleanModel,
		BootstrapPrompt:  camoufoxnative.DefaultBootstrapPrompt,
		Locale:           p.locale,
		Timezone:         p.timezone,
		Proxy:            effectiveProxy,
		AuthUser:         authUser,
	}

	slog.Info("正在初始化 SpiderMonkey 159 WAA Worker", "account", key, "auth_user", authUser, "model", cleanModel, "proxy", effectiveProxy != "")
	t0 := time.Now()
	worker, err := p.factory(ctx, key, opts, state)
	if err != nil {
		return nil, "", err
	}
	if worker == nil {
		return nil, "", fmt.Errorf("初始化 SpiderMonkey WAA Worker 返回空实例")
	}
	slog.Info("SpiderMonkey 159 WAA Worker 初始化就绪", "account", key, "elapsed_ms", time.Since(t0).Milliseconds())
	return worker, statePath, nil
}
