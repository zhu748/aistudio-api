package aistudio

import (
	"context"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

var fallbackDNSOnce sync.Once

func resolvConfHasNameserver(path string) bool {
	data, err := os.ReadFile(path)
	if err != nil {
		return false
	}
	for _, line := range strings.Split(string(data), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") || strings.HasPrefix(line, ";") {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) >= 2 && fields[0] == "nameserver" {
			return true
		}
	}
	return false
}

func parseResolvNameservers(path string) []string {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	var servers []string
	for _, line := range strings.Split(string(data), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") || strings.HasPrefix(line, ";") {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) >= 2 && fields[0] == "nameserver" {
			ip := net.ParseIP(fields[1])
			if ip != nil && !ip.IsLoopback() {
				servers = append(servers, net.JoinHostPort(ip.String(), "53"))
			}
		}
	}
	return servers
}

// newFallbackDNSDialer 构造按次原子轮转并在单次拨号失败时依次切节点的 DNS Dial 函数。
// UDP 拨号仅建本地 socket 恒成功，轮转起始下标确保 Go stub resolver 重试时能切换至备选 DNS 节点。
func newFallbackDNSDialer(servers []string, dialFn func(context.Context, string, string) (net.Conn, error)) func(context.Context, string, string) (net.Conn, error) {
	list := append([]string(nil), servers...)
	if len(list) == 0 {
		list = []string{"8.8.8.8:53", "1.1.1.1:53", "223.5.5.5:53"}
	}
	var counter atomic.Uint64
	return func(ctx context.Context, network, _ string) (net.Conn, error) {
		start := int((counter.Add(1) - 1) % uint64(len(list)))
		var lastErr error
		for offset := range list {
			srv := list[(start+offset)%len(list)]
			conn, err := dialFn(ctx, network, srv)
			if err == nil {
				return conn, nil
			}
			lastErr = err
		}
		return nil, lastErr
	}
}

// EnsureFallbackDNS configures net.DefaultResolver for environments like Android Termux
// where a GOOS=linux netgo binary lacks /etc/resolv.conf and would otherwise fail on [::1]:53.
func EnsureFallbackDNS() {
	if runtime.GOOS == "windows" || runtime.GOOS == "darwin" {
		return
	}
	fallbackDNSOnce.Do(func() {
		if resolvConfHasNameserver("/etc/resolv.conf") {
			return
		}

		var candidates []string
		if prefix := strings.TrimSpace(os.Getenv("PREFIX")); prefix != "" {
			candidates = append(candidates, parseResolvNameservers(filepath.Join(prefix, "etc", "resolv.conf"))...)
		}
		candidates = append(candidates, parseResolvNameservers("/data/data/com.termux/files/usr/etc/resolv.conf")...)
		candidates = append(candidates, "8.8.8.8:53", "1.1.1.1:53", "223.5.5.5:53")

		seen := map[string]struct{}{}
		servers := make([]string, 0, len(candidates))
		for _, srv := range candidates {
			if _, ok := seen[srv]; !ok {
				seen[srv] = struct{}{}
				servers = append(servers, srv)
			}
		}

		dialer := &net.Dialer{Timeout: 3 * time.Second}
		net.DefaultResolver = &net.Resolver{
			PreferGo: true,
			Dial:     newFallbackDNSDialer(servers, dialer.DialContext),
		}
	})
}
