package application

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"mime"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"path/filepath"
	"strings"
	"time"

	"aistudioapi/internal/domain"
	"aistudioapi/internal/logging"
	"aistudioapi/internal/proxybridge"
	"aistudioapi/internal/requestmemory"
	"aistudioapi/internal/transport"
	"aistudioapi/internal/wire"
)

const maxRemoteMediaBytes = 20 << 20

var disallowedIPPrefixes = func() []netip.Prefix {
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

func mediaRequestError(err error) error {
	var typed *domain.Error
	if errors.As(err, &typed) || errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
		return err
	}
	return domain.RequestError(400, logging.RedactText(err.Error()))
}

// ParseDataURL extracts mime and base64 data from a data URL.
func ParseDataURL(raw string) (string, string, error) {
	trimmed := strings.TrimSpace(raw)
	if !hasDataScheme(trimmed) {
		return "", "", fmt.Errorf("not a data URL")
	}
	idx := strings.Index(trimmed, ",")
	if idx < 0 {
		return "", "", fmt.Errorf("invalid data URL")
	}
	header := trimmed[5:idx]
	payload := trimmed[idx+1:]
	const encoding = ";base64"
	if len(header) < len(encoding) || !strings.EqualFold(header[len(header)-len(encoding):], encoding) {
		return "", "", fmt.Errorf("only base64 data URLs are supported")
	}
	mime, _, _ := strings.Cut(header[:len(header)-len(encoding)], ";")
	mime = strings.TrimSpace(mime)
	if mime == "" {
		mime = "application/octet-stream"
	}
	data, err := normalizeMediaBase64(payload)
	if err != nil {
		return "", "", err
	}
	return mime, data, nil
}

func hasDataScheme(s string) bool {
	return len(s) >= len("data:") && strings.EqualFold(s[:len("data:")], "data:")
}

func normalizeMediaBase64(payload string) (string, error) {
	if canonical, ok := wire.CanonicalInlineBase64(payload); ok {
		return canonical, nil
	}
	return "", domain.RequestError(400, "inline media must contain valid, nonempty base64")
}

func mimeFromFilename(filename string) string {
	ext := strings.ToLower(filepath.Ext(strings.TrimSpace(filename)))
	if ext == "" {
		return ""
	}
	if m := mime.TypeByExtension(ext); m != "" {
		if idx := strings.IndexByte(m, ';'); idx >= 0 {
			m = strings.TrimSpace(m[:idx])
		}
		if m != "" {
			return m
		}
	}
	switch ext {
	case ".pdf":
		return "application/pdf"
	case ".txt":
		return "text/plain"
	case ".md", ".markdown":
		return "text/markdown"
	case ".csv":
		return "text/csv"
	case ".json":
		return "application/json"
	case ".xml":
		return "application/xml"
	case ".html", ".htm":
		return "text/html"
	case ".png":
		return "image/png"
	case ".jpg", ".jpeg":
		return "image/jpeg"
	case ".gif":
		return "image/gif"
	case ".webp":
		return "image/webp"
	case ".mp3":
		return "audio/mpeg"
	case ".wav":
		return "audio/wav"
	case ".mp4":
		return "video/mp4"
	}
	return ""
}

func inlineFileDataToMedia(fileData, filename string) (string, string, error) {
	trimmed := strings.TrimSpace(fileData)
	if hasDataScheme(trimmed) {
		return ParseDataURL(trimmed)
	}
	data, err := normalizeMediaBase64(trimmed)
	if err != nil {
		return "", "", err
	}
	mimeType := mimeFromFilename(filename)
	if mimeType == "" {
		// Content sniffing only needs the first 512 decoded bytes.
		var prefix [512]byte
		decoder := base64.NewDecoder(base64.StdEncoding, strings.NewReader(data))
		n, _ := io.ReadFull(decoder, prefix[:])
		mimeType, _, _ = strings.Cut(http.DetectContentType(prefix[:n]), ";")
	}
	return mimeType, data, nil
}

func mediaToInline(ctx context.Context, rawURL, proxy string) (string, string, error) {
	if hasDataScheme(strings.TrimSpace(rawURL)) {
		return ParseDataURL(rawURL)
	}
	return FetchRemoteMedia(ctx, rawURL, proxy)
}

func fileInputPart(data, filename string) (map[string]any, error) {
	mimeType, payload, err := inlineFileDataToMedia(data, filename)
	if err != nil {
		return nil, err
	}
	inline := map[string]any{"mimeType": mimeType, "data": payload}
	if filename != "" {
		inline["filename"] = filename
	}
	return map[string]any{"inlineData": inline}, nil
}

func audioInputPart(audio map[string]any) (map[string]any, error) {
	raw, _ := audio["data"].(string)
	data, err := normalizeMediaBase64(raw)
	if err != nil {
		return nil, err
	}
	format := strings.ToLower(pickString(audio, "format"))
	mime := "audio/" + format
	switch format {
	case "":
		mime = "audio/wav"
	case "mp3":
		mime = "audio/mpeg"
	}
	return map[string]any{"inlineData": map[string]any{"mimeType": mime, "data": data}}, nil
}

// FetchRemoteMedia downloads a remote URL safely (with SSRF protection on both
// DNS resolution and redirects, optional proxy, and requestmemory accounting)
// and returns mime plus base64.
func FetchRemoteMedia(ctx context.Context, rawURL, proxy string) (string, string, error) {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	rawURL = strings.TrimSpace(rawURL)
	if !strings.HasPrefix(strings.ToLower(rawURL), "http://") && !strings.HasPrefix(strings.ToLower(rawURL), "https://") {
		return "", "", fmt.Errorf("remote media must use http(s)")
	}
	proxy = transport.NormalizeProxyURL(proxy)
	useProxy := proxy != ""
	if err := validatePublicURL(ctx, rawURL, !useProxy); err != nil {
		return "", "", err
	}
	if err := ctx.Err(); err != nil {
		return "", "", err
	}
	tr := &http.Transport{
		MaxIdleConns:        2,
		MaxIdleConnsPerHost: 2,
		TLSHandshakeTimeout: 10 * time.Second,
		DialContext:         ssrfSafeDialContext,
	}
	if useProxy {
		resolved, err := proxybridge.Resolve(strings.TrimSpace(proxy))
		if err != nil {
			return "", "", err
		}
		if resolved != "" {
			pu, err := url.Parse(resolved)
			if err != nil || pu.Scheme == "" || pu.Host == "" {
				return "", "", fmt.Errorf("invalid proxy URL")
			}
			if strings.EqualFold(pu.Scheme, "socks5h") {
				pu.Scheme = "socks5"
			}
			tr.Proxy = http.ProxyURL(pu)
			// Proxy dials the remote host itself; local dial connects to the proxy.
			tr.DialContext = (&net.Dialer{Timeout: 10 * time.Second}).DialContext
		}
	}
	defer tr.CloseIdleConnections()

	client := &http.Client{
		Transport: tr,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 5 {
				return fmt.Errorf("stopped after 5 redirects")
			}
			return validatePublicURL(req.Context(), req.URL.String(), !useProxy)
		},
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return "", "", err
	}
	req.Header.Set("User-Agent", "Mozilla/5.0")
	resp, err := client.Do(req)
	if err != nil {
		return "", "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", "", fmt.Errorf("remote media returned HTTP %d", resp.StatusCode)
	}
	if resp.ContentLength > maxRemoteMediaBytes {
		return "", "", fmt.Errorf("remote media exceeds 20MB limit")
	}
	mem := requestmemory.FromContext(ctx)
	accounted := 0
	data, err := requestmemory.ReadAll(io.LimitReader(resp.Body, maxRemoteMediaBytes+1), func(size int) error {
		// AddRemoteMedia already applies the 4x factor covering raw download,
		// base64 expansion, and upstream JSON serialization.
		if err := mem.AddRemoteMedia(size - accounted); err != nil {
			return domain.MemoryLimitError()
		}
		accounted = size
		return nil
	})
	if err != nil {
		return "", "", err
	}
	if len(data) > maxRemoteMediaBytes {
		return "", "", fmt.Errorf("remote media exceeds 20MB limit")
	}
	mime := strings.TrimSpace(strings.Split(resp.Header.Get("Content-Type"), ";")[0])
	if mime == "" {
		mime = sniffMime(data)
	}
	return mime, base64.StdEncoding.EncodeToString(data), nil
}

func isDisallowedIP(ip net.IP) bool {
	if ip == nil {
		return true
	}
	addr, ok := netip.AddrFromSlice(ip)
	if !ok {
		return true
	}
	addr = addr.Unmap()
	if !addr.IsGlobalUnicast() || addr.IsPrivate() || addr.IsLoopback() ||
		addr.IsLinkLocalUnicast() || addr.IsLinkLocalMulticast() ||
		addr.IsInterfaceLocalMulticast() || addr.IsMulticast() || addr.IsUnspecified() {
		return true
	}
	for _, p := range disallowedIPPrefixes {
		if p.Contains(addr) {
			return true
		}
	}
	return false
}

func ssrfSafeDialContext(ctx context.Context, network, addr string) (net.Conn, error) {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, err
	}
	ips, err := net.DefaultResolver.LookupIPAddr(ctx, host)
	if err != nil || len(ips) == 0 {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, fmt.Errorf("media host could not be resolved")
	}
	for _, ipa := range ips {
		if isDisallowedIP(ipa.IP) {
			return nil, fmt.Errorf("private media hosts are not allowed")
		}
	}
	dialer := &net.Dialer{Timeout: 10 * time.Second}
	var lastErr error
	for _, ipa := range ips {
		conn, derr := dialer.DialContext(ctx, network, net.JoinHostPort(ipa.IP.String(), port))
		if derr == nil {
			return conn, nil
		}
		lastErr = derr
	}
	if lastErr == nil {
		lastErr = fmt.Errorf("failed to connect to media host")
	}
	return nil, lastErr
}

func validatePublicURL(ctx context.Context, rawURL string, requireDNS bool) error {
	u, err := url.Parse(rawURL)
	if err != nil {
		return fmt.Errorf("invalid media URL")
	}
	if scheme := strings.ToLower(u.Scheme); scheme != "http" && scheme != "https" {
		return fmt.Errorf("remote media must use http(s)")
	}
	if u.User != nil {
		return fmt.Errorf("media URL must not contain credentials")
	}
	host := strings.TrimRight(strings.TrimSpace(u.Hostname()), ".")
	if host == "" {
		return fmt.Errorf("media URL must include a host")
	}
	lowerHost := strings.ToLower(host)
	if lowerHost == "localhost" || strings.HasSuffix(lowerHost, ".localhost") ||
		lowerHost == "metadata.google.internal" || lowerHost == "metadata.goog" ||
		strings.HasSuffix(lowerHost, ".internal") || strings.HasSuffix(lowerHost, ".local") {
		return fmt.Errorf("metadata or loopback hosts are not allowed")
	}
	if addr, err := netip.ParseAddr(host); err == nil {
		if isDisallowedIP(addr.AsSlice()) {
			return fmt.Errorf("private media hosts are not allowed")
		}
		return nil
	}
	if !strings.Contains(lowerHost, ".") {
		return fmt.Errorf("private media hosts are not allowed")
	}
	ips, err := net.DefaultResolver.LookupIPAddr(ctx, host)
	if err != nil || len(ips) == 0 {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if requireDNS {
			return fmt.Errorf("media host could not be resolved")
		}
		return nil
	}
	for _, ipa := range ips {
		if isDisallowedIP(ipa.IP) {
			return fmt.Errorf("private media hosts are not allowed")
		}
	}
	return nil
}

func sniffMime(data []byte) string {
	if len(data) >= 8 && string(data[:8]) == "\x89PNG\r\n\x1a\n" {
		return "image/png"
	}
	if len(data) >= 3 && data[0] == 0xff && data[1] == 0xd8 && data[2] == 0xff {
		return "image/jpeg"
	}
	if len(data) >= 6 && (string(data[:6]) == "GIF87a" || string(data[:6]) == "GIF89a") {
		return "image/gif"
	}
	if len(data) >= 5 && string(data[:5]) == "%PDF-" {
		return "application/pdf"
	}
	if len(data) >= 12 && string(data[:4]) == "RIFF" && string(data[8:12]) == "WEBP" {
		return "image/webp"
	}
	return "application/octet-stream"
}
