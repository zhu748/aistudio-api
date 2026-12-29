package nativeupdate

import (
	"context"
	"crypto/tls"
	"errors"
	"net"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
)

// Only fixed messages cross the launcher control channel. In particular, never
// stringify a url.Error: a GHCR redirect can contain a signed URL.
type Problem string

func (p Problem) Error() string { return string(p) }

const (
	ProxyEnv = "AISTUDIO_NATIVE_HTTPS_PROXY"

	BadProxy     Problem = "原生更新代理地址无效。请使用不含凭据的 http://主机:端口 或 https://主机:端口。"
	ProxyDenied  Problem = "原生更新代理拒绝了 HTTPS CONNECT 连接。"
	DNS          Problem = "DNS 解析失败。请检查主机网络或更新代理。"
	TLS          Problem = "TLS 握手或证书验证失败。请检查系统时间和证书。"
	Network      Problem = "更新连接中断、超时或无法建立。请检查网络或更新代理。"
	RateLimit    Problem = "更新请求受限，请等待限流解除后再试。"
	HTTP         Problem = "更新服务器拒绝请求或资源不可用。"
	Metadata     Problem = "更新元数据格式或内容无效。"
	Verification Problem = "原生版本、构建来源、平台或文件摘要核验失败。"
	AlreadyTried Problem = "该构建号已尝试过或低于历史最高构建号，请等待新的构建。"
	UpdateBusy   Problem = "存在未完成或待清理的更新记录，请先核实启动器状态或重启。"
	Storage      Problem = "原生更新文件读写失败，请检查磁盘空间和目录权限。"
)

// LauncherReason also accepts older launchers: never echo arbitrary text.
func LauncherReason(detail string) string {
	switch Problem(detail) {
	case BadProxy, ProxyDenied, DNS, TLS, Network, RateLimit, HTTP, Metadata, Verification, AlreadyTried, UpdateBusy, Storage:
		return detail
	}
	return "无法核实原生更新，请检查启动器版本、下载连接和构建来源。"
}

func ConnectionError(err error) Problem {
	var dns *net.DNSError
	var cert *tls.CertificateVerificationError
	var record tls.RecordHeaderError
	var alert tls.AlertError
	switch {
	case errors.Is(err, HTTP):
		return HTTP
	case errors.Is(err, BadProxy):
		return BadProxy
	case errors.Is(err, ProxyDenied):
		return ProxyDenied
	case errors.As(err, &dns):
		return DNS
	case errors.As(err, &cert), errors.As(err, &record), errors.As(err, &alert):
		return TLS
	}
	return Network
}

// ProxyURL never consults HTTP(S)_PROXY, NO_PROXY or gateway settings. A bad
// explicit configuration blocks updates, not startup of an installed gateway.
func ProxyURL() (*url.URL, error) {
	raw := os.Getenv(ProxyEnv)
	if raw == "" {
		return nil, nil
	}
	u, err := url.Parse(raw)
	if err != nil || len(raw) > 320 || (u.Scheme != "http" && u.Scheme != "https") ||
		u.User != nil || u.Hostname() == "" || u.Host != net.JoinHostPort(u.Hostname(), u.Port()) || raw != u.Scheme+"://"+u.Host || strings.ContainsAny(u.Host, "%\\") {
		return nil, BadProxy
	}
	port, err := strconv.Atoi(u.Port())
	if err != nil || port <= 0 || port > 65535 || strconv.Itoa(port) != u.Port() {
		return nil, BadProxy
	}
	if net.ParseIP(u.Hostname()) == nil {
		for _, label := range strings.Split(u.Hostname(), ".") {
			if label == "" || len(label) > 63 || label[0] == '-' || label[len(label)-1] == '-' {
				return nil, BadProxy
			}
			for _, c := range label {
				if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '-') {
					return nil, BadProxy
				}
			}
		}
	}
	return u, nil
}

// ConfigureNetwork is only for the managed native gateway and its launcher.
// The gateway only queries the API. The launcher additionally downloads the
// public OCI artifact; its redirected blob request must carry no credentials.
func ConfigureNetwork(t *http.Transport, registry bool) {
	proxy, configErr := ProxyURL()
	t.Proxy = func(r *http.Request) (*url.URL, error) {
		if r.Method != http.MethodGet || r.URL.Scheme != "https" || r.URL.User != nil {
			return nil, HTTP
		}
		switch r.URL.Host {
		case "api.github.com":
			if registry && r.Header.Get("Authorization") != "" {
				return nil, HTTP
			}
		case "ghcr.io":
			if !registry {
				return nil, HTTP
			}
		case "pkg-containers.githubusercontent.com":
			if !registry || r.Header.Get("Authorization") != "" {
				return nil, HTTP
			}
		default:
			return nil, HTTP
		}
		return proxy, configErr
	}
	t.OnProxyConnectResponse = func(_ context.Context, _ *url.URL, _ *http.Request, r *http.Response) error {
		if r.StatusCode != http.StatusOK {
			return ProxyDenied
		}
		return nil
	}
}
