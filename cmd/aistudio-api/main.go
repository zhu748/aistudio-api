// Command aistudio-api runs the Go AI Studio API gateway.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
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
	if err == nil {
		err = run(port)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "fatal:", err)
		os.Exit(1)
	}
}

func parseServerArgs(args []string, output io.Writer) (int, error) {
	if len(args) > 0 && args[0] == "server" {
		args = args[1:]
	}
	flags := flag.NewFlagSet("aistudio-api [server]", flag.ContinueOnError)
	flags.SetOutput(output)
	port := flags.Int("port", 0, "listen port (defaults to the configured port)")
	if err := flags.Parse(args); err != nil {
		return 0, err
	}
	if flags.NArg() != 0 && (flags.NArg() != 1 || flags.Arg(0) != "server") {
		return 0, fmt.Errorf("unexpected argument %q", flags.Arg(0))
	}
	if *port < 0 || *port > 65535 {
		return 0, fmt.Errorf("port must be in the range 0–65535")
	}
	return *port, nil
}

func run(portOverride int) error {
	if err := config.EnsureConfigFile(); err != nil {
		return fmt.Errorf("seed config: %w", err)
	}
	settings := config.Load()
	if portOverride > 0 {
		settings.Port = portOverride
	}
	if err := os.MkdirAll(settings.DataDir, 0o700); err != nil {
		return err
	}
	logCfg := config.Logging()
	logging.SetLevel(logCfg.Level)
	_ = logging.StartArchive(filepath.Join(settings.DataDir, "logs"))
	defer logging.StopArchive()
	dumpToFile := settings.DumpToFile || logCfg.DumpToFile
	dumpDir := settings.DumpDir
	if dumpDir == "" {
		dumpDir = logCfg.DumpDir
	}
	if dumpToFile && dumpDir != "" {
		_ = logging.StartFileLogging(dumpDir)
	}
	defer logging.StopFileLogging()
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

	hist := history.New(filepath.Join(settings.DataDir, "requests.sqlite3"), settings.RequestHistory, settings.HistoryDays, settings.HistoryMaxRows)
	defer hist.Close()

	accountsDir := settings.AccountsDir
	if accountsDir == "" {
		accountsDir = filepath.Join(settings.DataDir, "accounts")
	}
	store, err := accounts.NewStore(accountsDir)
	if err != nil {
		return fmt.Errorf("account store: %w", err)
	}

	// Derive the signal context before launching any background goroutine so
	// every background task observes shutdown and drains before resources close.
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	var bgWG sync.WaitGroup
	defer bgWG.Wait()
	defer stop()

	if report, err := accounts.InjectEnvAccounts(store); err == nil && report.Entries > 0 {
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
	modeldefs.SetInfoProvider(discovery)
	service := application.NewService(store, rot, client, discovery, settings)
	stats := application.NewStats(settings.StatsFile, settings.PersistStats, settings.Timezone)
	stats.Load()
	service.Stats = stats

	signatures.Global.ResolvePath(settings.DataDir)
	upstreamdump.Configure(settings.DumpMaxBytes, settings.DumpMaxFiles, settings.DumpMaxAgeDays, settings.DumpMaxTotalBytes)
	gateway.ConfigureDumpDir(settings.DataDir)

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
		_ = session.TransitionToAccount(settings.AuthFile, nil)
	}

	server := api.NewServer(settings, store, rot, client, discovery, service, signer, manager, stats, hist)

	ka := newKeepaliveRunner(ctx)
	defer ka.Stop()
	ka.Reconfigure(settings.KeepaliveURL, settings.KeepaliveInterval, settings.KeepaliveAllowPrivate)
	server.OnKeepaliveChange = ka.Reconfigure

	discovery.StartBackgroundRefresh(ctx)
	defer discovery.StopBackgroundRefresh()

	bgWG.Add(1)
	go func() {
		defer bgWG.Done()
		accountMaintenanceLoop(ctx, store, rot, session)
	}()
	bgWG.Add(1)
	go func() {
		defer bgWG.Done()
		ticker := time.NewTicker(5 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				_ = stats.Save()
				_ = rot.SaveState()
			}
		}
	}()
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
	srv := &http.Server{Addr: addr, Handler: server.Handler(), ReadHeaderTimeout: 30 * time.Second}
	errCh := make(chan error, 1)
	go func() {
		logging.Info("server", "listening on %s", addr)
		errCh <- srv.ListenAndServe()
	}()
	select {
	case err := <-errCh:
		stop()
		return err
	case <-ctx.Done():
		logging.Info("server", "shutting down")
		server.StartShutdown()
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := srv.Shutdown(shutdownCtx); err != nil {
			_ = srv.Close()
		}
		ka.Stop()
		discovery.StopBackgroundRefresh()
		bgWG.Wait()
		_ = gateway.FlushExchangeSnapshots(shutdownCtx)
		_ = stats.Save()
		_ = rot.SaveState()
		signatures.Global.Flush()
		return nil
	}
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

var keepaliveDisallowedPrefixes = func() []netip.Prefix {
	cidrs := []string{
		"0.0.0.0/8",       // "this network"
		"10.0.0.0/8",      // RFC1918
		"100.64.0.0/10",   // CGNAT
		"127.0.0.0/8",     // loopback
		"169.254.0.0/16",  // link-local / cloud metadata
		"172.16.0.0/12",   // RFC1918
		"192.0.0.0/24",    // IETF protocol assignments
		"192.0.2.0/24",    // TEST-NET-1
		"192.168.0.0/16",  // RFC1918
		"198.18.0.0/15",   // benchmarking
		"198.51.100.0/24", // TEST-NET-2
		"203.0.113.0/24",  // TEST-NET-3
		"224.0.0.0/4",     // multicast
		"240.0.0.0/4",     // reserved / broadcast 255.255.255.255
		"::/128",          // unspecified
		"::1/128",         // loopback
		"64:ff9b::/96",    // NAT64 well-known
		"64:ff9b:1::/48",  // NAT64 local-use
		"100::/64",        // discard-only
		"2001::/32",       // Teredo
		"2001:db8::/32",   // documentation
		"2002::/16",       // 6to4
		"fc00::/7",        // ULA
		"fe80::/10",       // link-local
		"fec0::/10",       // deprecated site-local
		"ff00::/8",        // multicast
	}
	out := make([]netip.Prefix, 0, len(cidrs))
	for _, c := range cidrs {
		out = append(out, netip.MustParsePrefix(c))
	}
	return out
}()

func isDisallowedKeepaliveHost(host string) bool {
	h := strings.TrimSuffix(strings.ToLower(strings.TrimSpace(host)), ".")
	if h == "" || h == "localhost" || strings.HasSuffix(h, ".localhost") ||
		strings.HasSuffix(h, ".local") || strings.HasSuffix(h, ".internal") {
		return true
	}
	if addr, err := netip.ParseAddr(h); err == nil {
		return isDisallowedKeepaliveAddr(addr)
	}
	return false
}

func isDisallowedKeepaliveAddr(addr netip.Addr) bool {
	addr = addr.Unmap()
	if !addr.IsGlobalUnicast() || addr.IsPrivate() || addr.IsLoopback() ||
		addr.IsLinkLocalUnicast() || addr.IsLinkLocalMulticast() ||
		addr.IsInterfaceLocalMulticast() || addr.IsMulticast() || addr.IsUnspecified() {
		return true
	}
	for _, p := range keepaliveDisallowedPrefixes {
		if p.Contains(addr) {
			return true
		}
	}
	return false
}

func keepaliveDialContext(allowPrivate bool) func(ctx context.Context, network, addr string) (net.Conn, error) {
	dialer := &net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second}
	if allowPrivate {
		return dialer.DialContext
	}
	return func(ctx context.Context, network, addr string) (net.Conn, error) {
		host, port, err := net.SplitHostPort(addr)
		if err != nil {
			return nil, err
		}
		if isDisallowedKeepaliveHost(host) {
			return nil, fmt.Errorf("keepalive target resolved to disallowed private address")
		}
		ips, err := net.DefaultResolver.LookupIPAddr(ctx, host)
		if err != nil || len(ips) == 0 {
			if err != nil {
				return nil, err
			}
			return nil, fmt.Errorf("keepalive dial failed for %s", host)
		}
		addrs := make([]netip.Addr, 0, len(ips))
		for _, ip := range ips {
			parsed, ok := netip.AddrFromSlice(ip.IP)
			if !ok || isDisallowedKeepaliveAddr(parsed) {
				return nil, fmt.Errorf("keepalive target resolved to disallowed private address")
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
		if lastErr != nil {
			return nil, lastErr
		}
		return nil, fmt.Errorf("keepalive dial failed for %s", host)
	}
}

func validateKeepaliveURL(u *url.URL) bool {
	return u != nil && (u.Scheme == "http" || u.Scheme == "https") && u.Hostname() != "" && u.User == nil
}

func keepaliveLoop(ctx context.Context, rawURL string, interval time.Duration, allowPrivate bool) {
	u, err := url.Parse(rawURL)
	if err != nil || !validateKeepaliveURL(u) {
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
			if !validateKeepaliveURL(req.URL) {
				return fmt.Errorf("disallowed redirect URL")
			}
			return nil
		},
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
			if err != nil {
				continue
			}
			resp, err := client.Do(req)
			if err != nil {
				logging.Debug("keepalive", "ping failed: %v", err)
				continue
			}
			_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
			resp.Body.Close()
		}
	}
}

func accountMaintenanceLoop(ctx context.Context, store *accounts.Store, rot *rotator.Rotator, session *gateway.Session) {
	ticker := time.NewTicker(60 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			for _, listed := range store.List() {
				if ctx.Err() != nil {
					return
				}
				meta, ok := store.Get(listed.ID)
				if !ok || !meta.Enabled || meta.VerificationRequired {
					continue
				}
				if meta.LastRotatedAt != nil && time.Since(time.Unix(int64(*meta.LastRotatedAt), 0)) < 420*time.Second {
					continue
				}
				cookies, err := store.LoadCookies(meta.ID)
				if err != nil {
					continue
				}
				proxy := ""
				if meta.ProxyURL != nil && strings.TrimSpace(*meta.ProxyURL) != "" {
					proxy = strings.TrimSpace(*meta.ProxyURL)
				} else if session != nil {
					proxy = session.GlobalProxy()
				}
				rctx, cancel := context.WithTimeout(ctx, 20*time.Second)
				updated, err := accounts.RotateCookies(rctx, cookies, proxy)
				cancel()
				if err != nil {
					var httpErr *accounts.HTTPStatusError
					if errors.As(err, &httpErr) && (httpErr.Status == http.StatusUnauthorized || httpErr.Status == http.StatusForbidden) {
						probeCtx, pcancel := context.WithTimeout(ctx, 10*time.Second)
						alive, probeErr := accounts.ProbeSession(probeCtx, cookies, proxy)
						pcancel()
						if probeErr == nil {
							rot.RecordSessionExpired(meta.ID, !alive)
						}
					}
					continue
				}
				if session != nil {
					_, err = session.CommitCookieRotation(store, meta.ID, cookies, updated)
				} else {
					_, err = store.CommitCookieRotation(meta.ID, cookies, updated)
				}
				if err != nil && !errors.Is(err, accounts.ErrCookiesChanged) && !errors.Is(err, accounts.ErrAccountNotFound) {
					logging.Warning("accounts", "failed to save cookie rotation for %s: %v", meta.ID, err)
				}
			}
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
	for _, item := range list {
		m, ok := item.(map[string]any)
		if !ok {
			continue
		}
		p := accounts.Preset{
			ID:           stringField(m["id"]),
			Name:         stringField(m["name"]),
			Description:  stringField(m["description"]),
			Action:       stringField(m["action"]),
			IsSystem:     true,
			AccountIDs:   []string{},
			TargetTiers:  []string{},
			TargetGroups: []string{},
		}
		if p.Name == "" {
			p.Name = "未命名预设"
		}
		if p.Action == "" {
			p.Action = "snapshot"
		}
		if list, ok := m["account_ids"].([]any); ok {
			for _, x := range list {
				if s, ok := x.(string); ok {
					p.AccountIDs = append(p.AccountIDs, s)
				}
			}
		}
		if list, ok := m["target_tiers"].([]any); ok {
			for _, x := range list {
				if s, ok := x.(string); ok {
					p.TargetTiers = append(p.TargetTiers, s)
				}
			}
		}
		if list, ok := m["target_groups"].([]any); ok {
			for _, x := range list {
				if s, ok := x.(string); ok {
					p.TargetGroups = append(p.TargetGroups, s)
				}
			}
		}
		if p.ID != "" {
			if existing, ok := store.GetPreset(p.ID); ok && presetUnchanged(existing, p) {
				continue
			}
		}
		_ = store.SavePreset(p)
	}
}

func stringField(v any) string {
	s, _ := v.(string)
	return s
}
