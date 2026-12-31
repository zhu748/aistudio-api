// Command aistudio-api runs the Go AI Studio API gateway.
package main

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"aistudioapi/internal/accounts"
	"aistudioapi/internal/api"
	"aistudioapi/internal/application"
	"aistudioapi/internal/config"
	"aistudioapi/internal/gateway"
	"aistudioapi/internal/history"
	"aistudioapi/internal/logging"
	"aistudioapi/internal/modeldefs"
	"aistudioapi/internal/proxybridge"
	"aistudioapi/internal/rotator"
	"aistudioapi/internal/signatures"
	"aistudioapi/internal/transport"
	"aistudioapi/internal/upstreamdump"
	"aistudioapi/internal/waa"
)

func main() {
	port, err := parseServerArgs(os.Args[1:], os.Stderr)
	if errors.Is(err, flag.ErrHelp) {
		return
	}
	if err != nil {
		os.Exit(1) // The argument parser already printed its diagnostic.
	}
	if err := run(port); err != nil {
		fmt.Fprintln(os.Stderr, "fatal:", err)
		os.Exit(1)
	}
}

func parseServerArgs(args []string, output io.Writer) (int, error) {
	leadingServer := len(args) > 0 && args[0] == "server"
	if leadingServer {
		args = args[1:]
	}
	flags := flag.NewFlagSet("aistudio-api [server]", flag.ContinueOnError)
	flags.SetOutput(output)
	port := -1
	flags.Func("port", "listen port (defaults to the configured port)", func(raw string) error {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 0 || n > 65535 {
			return errors.New("port must be a decimal number in the range 0–65535")
		}
		port = n
		return nil
	})
	if err := flags.Parse(args); err != nil {
		return 0, err
	}
	rest := flags.Args()
	if !leadingServer && flags.Arg(0) == "server" {
		rest = rest[1:]
	}
	if len(rest) != 0 {
		err := fmt.Errorf("unexpected argument %q", rest[0])
		fmt.Fprintln(output, "fatal:", err)
		return 0, err
	}
	return port, nil
}

func run(portOverride int) error {
	if err := config.EnsureConfigFile(); err != nil {
		return fmt.Errorf("seed config: %w", err)
	}
	settings := config.Load()
	if portOverride >= 0 {
		settings.Port = portOverride
	}
	if err := os.MkdirAll(settings.DataDir, 0o700); err != nil {
		return err
	}
	logCfg := config.Logging()
	logging.SetLevel(logCfg.Level)
	if err := logging.StartArchive(filepath.Join(settings.DataDir, "logs")); err != nil {
		logging.Warning("archive", "logging.StartArchive failed: %v", err)
	}
	defer logging.StopArchive()
	if logCfg.DumpToFile && logCfg.DumpDir != "" {
		if err := logging.StartFileLogging(logCfg.DumpDir); err != nil {
			logging.Warning("logging", "logging.StartFileLogging failed: %v", err)
		}
	}
	defer logging.StopFileLogging()
	if err := configureAuthWithConsole(settings, os.Stderr); err != nil {
		return fmt.Errorf("configure authentication: %w", err)
	}
	// Bind before launching workers. An explicit --port 0 requests an OS-
	// assigned port, not the configured default; publish the actual port.
	listener, err := net.Listen("tcp", fmt.Sprintf(":%d", settings.Port))
	if err != nil {
		return fmt.Errorf("listen: %w", err)
	}
	defer listener.Close()
	settings.Port = listener.Addr().(*net.TCPAddr).Port
	logging.Info("server", "AI Studio API (Go) starting on port %d", settings.Port)

	manager := transport.NewManager()
	defer manager.CloseIdleConnections()
	defer proxybridge.ShutdownAll()
	defer waa.StopSignerDaemon()
	waaServer := config.ActiveWAAServer()
	signer := waa.NewSigner(waaServer.URL, settings.SignerSecret)
	session := gateway.NewSession(manager, signer)
	session.SetGlobalProxy(settings.ProxyURL)
	client := gateway.NewClient(session, manager, signer, settings)
	defer client.Close()

	hist := history.NewDeferred(filepath.Join(settings.DataDir, "requests.sqlite3"), settings.RequestHistory, settings.HistoryDays, settings.HistoryMaxRows)
	defer hist.Close()

	accountsDir := settings.AccountsDir
	if accountsDir == "" {
		accountsDir = filepath.Join(settings.DataDir, "accounts")
	}
	store, err := accounts.NewStore(accountsDir)
	if err != nil {
		return fmt.Errorf("account store: %w", err)
	}
	session.BindStore(store)

	// Derive the signal context before launching any background goroutine so
	// every background task observes shutdown and drains before resources close.
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	var bgWG sync.WaitGroup
	defer bgWG.Wait()
	defer stop()

	report, injectErr := accounts.InjectEnvAccounts(store)
	if injectErr != nil {
		logging.Warning("accounts", "环境账号同步不完整: %v", injectErr)
	}
	if report != nil && (report.Entries > 0 || len(report.PrunedIDs) > 0) {
		logging.Info("accounts", "env accounts: entries=%d created=%d updated=%d pruned=%d total=%d",
			report.Entries, len(report.CreatedIDs), len(report.UpdatedIDs), len(report.PrunedIDs), report.Total)
		if len(report.CreatedIDs) > 0 {
			// Probe multi-login sub-accounts (u/1..u/N) for fresh imports only.
			bgWG.Add(1)
			go func(ids []string) {
				defer bgWG.Done()
				probeCtx, cancel := context.WithTimeout(ctx, 3*time.Minute)
				defer cancel()
				if imported := accounts.ProbeEnvSubAccounts(probeCtx, store, ids, session.GlobalProxy()); imported > 0 {
					logging.Info("accounts", "env 子账号探活导入 %d 个多登子账号", imported)
				}
			}(append([]string{}, report.CreatedIDs...))
		}
	}
	loadConfigPresets(store)
	rot := rotator.New(store, settings.RotatorStateFile, settings.PersistRotator)
	discovery := gateway.NewDiscovery(client)
	rot.SetQuotaSiblingsProvider(discovery.QuotaFamilySiblings)
	rot.SetPaidModelProvider(discovery.IsPaidModel)
	modeldefs.SetInfoProvider(discovery)
	service := application.NewService(store, rot, client, discovery, settings)
	stats := application.NewStats(settings.StatsFile, settings.PersistStats, settings.Timezone)
	stats.Load()
	service.Stats = stats

	signatures.Global.ResolvePath(settings.DataDir)
	upstreamdump.Configure(settings.DumpMaxBytes, settings.DumpMaxFiles, settings.DumpMaxAgeDays, settings.DumpMaxTotalBytes)
	gateway.ConfigureDumpDir(settings.DataDir, logCfg.DumpDir)

	// Activate the persisted account before serving; only fall back to
	// settings.AuthFile when no store account is active so account metadata
	// (AuthUser/Tier/ProxyURL) is never overwritten with nil.
	if active, ok := store.Active(); ok {
		authPath := store.AuthPath(active.ID)
		if err := session.TransitionToAccount(authPath, &active); err != nil {
			logging.Warning("accounts", "failed to load active account: %v", err)
		} else {
			logging.Info("accounts", "active account: %s", active.ID)
		}
	} else if settings.AuthFile != "" {
		if err := session.TransitionToAccount(settings.AuthFile, nil); err != nil {
			logging.Warning("accounts", "session.TransitionToAccount failed: %v", err)
		}
	}

	server := api.NewServer(settings, store, rot, client, discovery, service, signer, manager, stats, hist)
	defer server.StartShutdown()
	if err := server.AttachNative(); err != nil {
		return err
	}

	cookieCommit := func(id string, before, updated map[string]string) ([]string, error) {
		return session.CommitCookieRotation(store, id, before, updated)
	}
	keepaliveMgr := accounts.NewKeepaliveManager(
		store,
		cookieCommit,
		session.GlobalProxy,
		func(id string) { rot.ClearSessionExpired(id) },
		rot.RecordSessionExpired,
	)
	server.Keepalive = keepaliveMgr

	ka := newKeepaliveRunner(ctx)
	defer ka.Stop()
	ka.Reconfigure(settings.KeepaliveURL, settings.KeepaliveInterval, settings.KeepaliveAllowPrivate)
	server.OnKeepaliveChange = ka.Reconfigure

	discovery.StartBackgroundRefresh(ctx)
	defer discovery.StopBackgroundRefresh()

	bgWG.Add(1)
	go func() {
		defer bgWG.Done()
		keepaliveMgr.RunLoop(ctx)
	}()
	saveRuntimeState := func() {
		if err := stats.Save(); err != nil {
			logging.Warning("stats", "saving statistics: %v", err)
		}
		if err := rot.SaveState(); err != nil {
			logging.Warning("rotator", "saving scheduler state: %v", err)
		}
	}
	bgWG.Go(func() {
		ticker := time.NewTicker(5 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				saveRuntimeState()
			}
		}
	})
	if signer.IsLocal() {
		server.SetSignerStarting(true)
		bgWG.Add(1)
		go func() {
			defer bgWG.Done()
			defer server.SetSignerStarting(false)
			if err := waa.EnsureSignerReadyContext(ctx, signer.ServerURL(), session.ProxyResolved()); err != nil && ctx.Err() == nil {
				logging.Warning("signer", "local signer unavailable: %v", err)
			}
		}()
	}

	addr := fmt.Sprintf(":%d", settings.Port)
	srv := &http.Server{
		Addr: addr, Handler: server.Handler(),
		ReadHeaderTimeout: 30 * time.Second,
		IdleTimeout:       90 * time.Second, // Between requests only; never interrupts an active stream.
	}
	errCh := make(chan error, 1)
	go func() {
		logging.Info("server", "listening on %s", addr)
		errCh <- srv.Serve(listener)
	}()
	if err := server.AwaitNative(); err != nil {
		stop()
		_ = srv.Close()
		return err
	}
	return waitAndDrainServer(ctx, srv, errCh, func() {
		stop()
		logging.Info("server", "shutting down")
		server.StartShutdown()
	}, func(shutdownCtx context.Context) {
		ka.Stop()
		discovery.StopBackgroundRefresh()
		bgWG.Wait()
		if err := gateway.FlushExchangeSnapshots(shutdownCtx); err != nil {
			logging.Warning("snapshots", "gateway.FlushExchangeSnapshots failed: %v", err)
		}
		saveRuntimeState()
		signatures.Global.Flush()
	})
}

// A failed listener stops accepting but leaves active HTTP handlers alive.
// Drain and finalize for both signals and listener errors before returning.
func waitAndDrainServer(ctx context.Context, srv *http.Server, serveErrors <-chan error, begin func(), finish func(context.Context)) error {
	var serveErr error
	select {
	case serveErr = <-serveErrors:
		serveErrors = nil
	case <-ctx.Done():
	}
	begin()
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	shutdownErr := srv.Shutdown(shutdownCtx)
	if shutdownErr != nil {
		_ = srv.Close()
	}
	// If cancellation arrived first, join Serve before finalizing. Only
	// ErrServerClosed is the expected result of our own Shutdown.
	if serveErrors != nil {
		serveErr = <-serveErrors
		if errors.Is(serveErr, http.ErrServerClosed) {
			serveErr = nil
		}
	}
	finish(shutdownCtx)
	return errors.Join(serveErr, shutdownErr)
}

type keepaliveRunner struct {
	parent context.Context
	mu     sync.Mutex
	cancel context.CancelFunc
	wg     sync.WaitGroup
	closed bool
}

func newKeepaliveRunner(parent context.Context) *keepaliveRunner {
	return &keepaliveRunner{parent: parent}
}

func (k *keepaliveRunner) Stop() {
	k.mu.Lock()
	k.closed = true
	if k.cancel != nil {
		k.cancel()
		k.cancel = nil
	}
	k.mu.Unlock()
	k.wg.Wait()
}

func (k *keepaliveRunner) Reconfigure(rawURL string, intervalSec int, allowPrivate bool) {
	k.mu.Lock()
	if k.closed || k.parent.Err() != nil {
		k.mu.Unlock()
		return
	}
	if k.cancel != nil {
		k.cancel()
		k.cancel = nil
	}
	target := strings.TrimSpace(rawURL)
	if target == "" {
		k.mu.Unlock()
		return
	}
	if intervalSec < 5 {
		intervalSec = 5
	}
	runCtx, cancel := context.WithCancel(k.parent)
	k.cancel = cancel
	k.wg.Add(1)
	k.mu.Unlock()
	go func() {
		defer k.wg.Done()
		keepaliveLoop(runCtx, target, time.Duration(intervalSec)*time.Second, allowPrivate)
	}()
}

func configureAuthWithConsole(settings *config.Settings, console io.Writer) error {
	if settings == nil {
		return nil
	}
	webPWSet := strings.TrimSpace(settings.WebPassword) != ""
	cfgKeys := config.Read().APIKeyItems()
	hasKeys := len(settings.APIKeys) > 0 || len(cfgKeys) > 0
	if !webPWSet && !hasKeys {
		if settings.AllowNoAuth {
			logging.Warning("auth", "未配置任何鉴权（AISTUDIO_API_KEYS / AISTUDIO_WEB_PASSWORD / config.yaml api_keys）且已显式设置 AISTUDIO_ALLOW_NO_AUTH=1：服务将以完全开放模式运行，请仅在可信内网使用")
			return nil
		}
		buf := make([]byte, 12)
		if _, err := rand.Read(buf); err != nil {
			return fmt.Errorf("generate bootstrap password: %w", err)
		}
		generated := base64.RawURLEncoding.EncodeToString(buf)
		// Operators need the password once on the process console. Never put it in
		// the application ring, the management API or persistent JSONL archives.
		if _, err := fmt.Fprintf(console, "[auth] 临时管理密码（仅启动时显示）: %s\n", generated); err != nil {
			return fmt.Errorf("display bootstrap password: %w", err)
		}
		settings.WebPassword = generated
		logging.Warning("auth", "已生成临时管理密码。重启后会重新生成；要固定密码，请设置 AISTUDIO_WEB_PASSWORD。")
		return nil
	}
	if hasKeys && !webPWSet {
		logging.Warning("auth", "已配置 API Key 但未设置管理密码（AISTUDIO_WEB_PASSWORD）：管理控制台将允许任意有效 API Key 登录，敏感写操作仍受保护。建议设置独立管理密码以隔离面板与 API 权限。")
	}
	return nil
}

func keepaliveDialContext(allowPrivate bool) func(ctx context.Context, network, addr string) (net.Conn, error) {
	dialer := &net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second}
	return func(ctx context.Context, network, addr string) (net.Conn, error) {
		host, port, err := net.SplitHostPort(addr)
		if err != nil {
			return nil, err
		}
		if config.IsDisallowedKeepaliveHostWithPolicy(host, allowPrivate) {
			return nil, fmt.Errorf("keepalive target resolved to disallowed address")
		}
		ips, err := net.DefaultResolver.LookupIPAddr(ctx, host)
		if err != nil {
			return nil, err
		}
		if len(ips) == 0 {
			return nil, fmt.Errorf("keepalive dial failed for %s", host)
		}
		addrs := make([]netip.Addr, 0, len(ips))
		for _, ip := range ips {
			parsed, ok := netip.AddrFromSlice(ip.IP)
			if !ok || config.IsDisallowedKeepaliveAddrWithPolicy(parsed, allowPrivate) {
				return nil, fmt.Errorf("keepalive target resolved to disallowed address")
			}
			addrs = append(addrs, parsed.Unmap())
		}
		var lastErr error
		for _, parsed := range addrs {
			conn, err := dialer.DialContext(ctx, network, net.JoinHostPort(parsed.String(), port))
			if err == nil {
				return conn, nil
			}
			lastErr = err
		}
		// len(ips) > 0 and every address was validated before dialing.
		return nil, lastErr
	}
}

func keepaliveLoop(ctx context.Context, rawURL string, interval time.Duration, allowPrivate bool) {
	if _, ok := config.ValidateKeepaliveURL(rawURL, allowPrivate); !ok {
		logging.Warning("keepalive", "invalid keepalive URL ignored")
		return
	}
	tr := &http.Transport{
		DialContext:         keepaliveDialContext(allowPrivate),
		MaxIdleConns:        2,
		IdleConnTimeout:     60 * time.Second,
		TLSHandshakeTimeout: 10 * time.Second,
	}
	defer tr.CloseIdleConnections()
	client := &http.Client{
		Timeout:   30 * time.Second,
		Transport: tr,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 5 {
				return fmt.Errorf("too many redirects")
			}
			if req == nil || req.URL == nil {
				return fmt.Errorf("disallowed redirect URL")
			}
			if _, ok := config.ValidateKeepaliveURL(req.URL.String(), allowPrivate); !ok {
				return fmt.Errorf("disallowed redirect URL")
			}
			return nil
		},
	}
	ping := func() {
		reqCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
		defer cancel()
		req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, rawURL, nil)
		if err != nil {
			return
		}
		resp, err := client.Do(req)
		if err != nil {
			if ctx.Err() == nil {
				logging.Debug("keepalive", "ping failed: %v", err)
			}
			return
		}
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		resp.Body.Close()
	}
	ping()
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			ping()
		}
	}
}

func presetUnchanged(existing, desired accounts.Preset) bool {
	return existing.ID == desired.ID &&
		existing.Name == desired.Name &&
		existing.Description == desired.Description &&
		existing.Action == desired.Action &&
		existing.IsSystem == desired.IsSystem &&
		slices.Equal(existing.AccountIDs, desired.AccountIDs) &&
		slices.Equal(existing.TargetTiers, desired.TargetTiers) &&
		slices.Equal(existing.TargetGroups, desired.TargetGroups)
}

func loadConfigPresets(store *accounts.Store) {
	doc := config.Get()
	list, _ := doc["account_presets"].([]any)
	for index, item := range list {
		m, _ := item.(map[string]any)
		id := stringField(m["id"])
		// Only interactive creation can assign a random ID. System presets
		// cannot be deleted in the UI and must identify the same row on restart.
		if id == "" {
			logging.Warning("presets", "account_presets[%d] 缺少字符串 id，已跳过", index)
			continue
		}
		p := accounts.Preset{
			ID:           id,
			Name:         stringField(m["name"]),
			Description:  stringField(m["description"]),
			Action:       stringField(m["action"]),
			IsSystem:     true,
			AccountIDs:   stringListField(m["account_ids"]),
			TargetTiers:  stringListField(m["target_tiers"]),
			TargetGroups: stringListField(m["target_groups"]),
		}
		if p.Name == "" {
			p.Name = "未命名预设"
		}
		if p.Action == "" {
			p.Action = "snapshot"
		}
		// A config template must not overwrite a user-owned preset.
		if existing, ok := store.GetPreset(p.ID); ok && (!existing.IsSystem || presetUnchanged(existing, p)) {
			continue
		}
		if err := store.SavePreset(p); err != nil {
			logging.Warning("presets", "store.SavePreset failed: %v", err)
		}
	}
}

func stringField(v any) string {
	s, _ := v.(string)
	return s
}

func stringListField(v any) []string {
	values, _ := v.([]any)
	out := make([]string, 0, len(values))
	for _, value := range values {
		if s, ok := value.(string); ok {
			out = append(out, s)
		}
	}
	return out
}
