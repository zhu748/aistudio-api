package proxydial

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"encoding/base64"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	"golang.org/x/net/proxy"
)

// ContextDialer 是按上下文建立网络连接的拨号器接口
type ContextDialer = proxy.ContextDialer

const (
	// connectTimeout 是代理握手与 CONNECT 响应的最长等待时间
	connectTimeout = 30 * time.Second
	// maxConnectResponseBytes 限制代理 CONNECT 响应头读取上限，防止异常代理内存放大
	maxConnectResponseBytes = 64 << 10
)

type bufferedConn struct {
	net.Conn
	r io.Reader
}

func (c *bufferedConn) Read(p []byte) (int, error) {
	return c.r.Read(p)
}

// connectDialer 通过 HTTP 或 HTTPS 代理的 CONNECT 隧道拨号
type connectDialer struct {
	proxyURL    *url.URL
	proxyTarget string
	direct      *net.Dialer
}

// Address 返回代理的拨号地址，HTTP 与 HTTPS 代理省略端口时补齐默认端口
func Address(proxyURL *url.URL) string {
	if proxyURL.Port() != "" {
		return proxyURL.Host
	}
	switch strings.ToLower(proxyURL.Scheme) {
	case "http":
		return net.JoinHostPort(proxyURL.Hostname(), "80")
	case "https":
		return net.JoinHostPort(proxyURL.Hostname(), "443")
	}
	return proxyURL.Host
}

// Dialer 返回经代理建立 TCP 连接的拨号器，支持 HTTP、HTTPS CONNECT 与 SOCKS5 及其账号密码
func Dialer(proxyURL *url.URL) (proxy.ContextDialer, error) {
	direct := &net.Dialer{Timeout: connectTimeout, KeepAlive: 30 * time.Second}
	proxyTarget := Address(proxyURL)
	if proxyURL.Port() == "" && strings.EqualFold(proxyURL.Scheme, "socks5") {
		return nil, fmt.Errorf("SOCKS5 代理 URL 缺少端口")
	}
	if strings.EqualFold(proxyURL.Scheme, "socks5") {
		var auth *proxy.Auth
		if proxyURL.User != nil {
			password, _ := proxyURL.User.Password()
			auth = &proxy.Auth{User: proxyURL.User.Username(), Password: password}
		}
		dialer, err := proxy.SOCKS5("tcp", proxyTarget, auth, direct)
		if err != nil {
			return nil, fmt.Errorf("创建 SOCKS5 代理连接: %w", err)
		}
		return socksDialer{dialer.(proxy.ContextDialer)}, nil
	}
	return &connectDialer{
		proxyURL:    proxyURL,
		proxyTarget: proxyTarget,
		direct:      direct,
	}, nil
}

// socksDialer 为 SOCKS5 握手设置与 CONNECT 相同的最长等待时间
type socksDialer struct {
	proxy.ContextDialer
}

func (dialer socksDialer) DialContext(ctx context.Context, network, address string) (net.Conn, error) {
	ctx, cancel := context.WithTimeout(ctx, connectTimeout)
	defer cancel()
	return dialer.ContextDialer.DialContext(ctx, network, address)
}

func (dialer *connectDialer) DialContext(ctx context.Context, network, address string) (net.Conn, error) {
	var connection net.Conn
	var err error
	if strings.EqualFold(dialer.proxyURL.Scheme, "https") {
		tlsCtx, cancel := context.WithTimeout(ctx, connectTimeout)
		defer cancel()
		tlsDialer := tls.Dialer{
			NetDialer: dialer.direct,
			Config: &tls.Config{
				ServerName: dialer.proxyURL.Hostname(),
				NextProtos: []string{"http/1.1"},
			},
		}
		connection, err = tlsDialer.DialContext(tlsCtx, network, dialer.proxyTarget)
	} else {
		connection, err = dialer.direct.DialContext(ctx, network, dialer.proxyTarget)
	}
	if err != nil {
		return nil, err
	}
	success := false
	defer func() {
		if !success {
			_ = connection.Close()
		}
	}()
	deadline := time.Now().Add(connectTimeout)
	if contextDeadline, ok := ctx.Deadline(); ok && contextDeadline.Before(deadline) {
		deadline = contextDeadline
	}
	if err := connection.SetDeadline(deadline); err != nil {
		return nil, err
	}
	stopCancel := context.AfterFunc(ctx, func() {
		_ = connection.Close()
	})
	cancelStopped := false
	defer func() {
		if !cancelStopped {
			stopCancel()
		}
	}()
	request := (&http.Request{
		Method: http.MethodConnect,
		URL:    &url.URL{Host: address},
		Host:   address,
		Header: make(http.Header),
	}).WithContext(ctx)
	if dialer.proxyURL.User != nil && dialer.proxyURL.User.Username() != "" {
		password, _ := dialer.proxyURL.User.Password()
		credentials := dialer.proxyURL.User.Username() + ":" + password
		request.Header.Set("Proxy-Authorization", "Basic "+base64.StdEncoding.EncodeToString([]byte(credentials)))
	}
	if err := request.Write(connection); err != nil {
		return nil, err
	}
	limited := &io.LimitedReader{R: connection, N: maxConnectResponseBytes}
	br := bufio.NewReader(limited)
	response, err := http.ReadResponse(br, request)
	if err != nil {
		if limited.N == 0 {
			return nil, fmt.Errorf("代理 CONNECT 响应头超过大小限制 (%d bytes)", maxConnectResponseBytes)
		}
		return nil, err
	}
	if response.StatusCode != http.StatusOK {
		_ = response.Body.Close()
		return nil, fmt.Errorf("代理 CONNECT 返回 %s", response.Status)
	}
	var extra []byte
	if buffered := br.Buffered(); buffered > 0 {
		peeked, peekErr := br.Peek(buffered)
		if peekErr != nil {
			return nil, peekErr
		}
		extra = append([]byte(nil), peeked...)
	}
	if err := connection.SetDeadline(time.Time{}); err != nil {
		return nil, err
	}
	cancelStopped = true
	if !stopCancel() {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, ctxErr
		}
		return nil, context.Canceled
	}
	success = true
	if len(extra) > 0 {
		return &bufferedConn{
			Conn: connection,
			r:    io.MultiReader(bytes.NewReader(extra), connection),
		}, nil
	}
	return connection, nil
}
