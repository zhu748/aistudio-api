//go:build linux && (amd64 || arm64)

package main

import (
	"bufio"
	"context"
	"crypto/rand"
	"crypto/subtle"
	"crypto/tls"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"os/exec"
	"strings"
	"time"

	"aistudioapi/internal/nativeupdate"
)

// gh's TUF client owns its TLS validation, built-in root keys and metadata
// policy. Never give it a general-purpose proxy or an alternate TUF mirror.
// This one-command loopback filter authorizes exactly its two HTTPS origins.
func bootstrap(ctx context.Context, cmd *exec.Cmd, proxy *url.URL) ([]byte, error) {
	if proxy == nil {
		return cmd.Output()
	}
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		return nil, errors.New("cannot open private local TUF filter")
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	key := rand.Text()
	auth := "Basic " + base64.StdEncoding.EncodeToString([]byte("tuf:"+key))
	failures := make(chan error, 1)
	server := http.Server{
		ErrorLog: log.New(io.Discard, "", 0), MaxHeaderBytes: 4096, ReadHeaderTimeout: 3 * time.Second,
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			target := r.RequestURI
			if r.Method != http.MethodConnect ||
				subtle.ConstantTimeCompare([]byte(r.Header.Get("Proxy-Authorization")), []byte(auth)) != 1 ||
				(target != "tuf-repo-cdn.sigstore.dev:443" && target != "tuf-repo.github.com:443") {
				w.WriteHeader(http.StatusForbidden)
				return
			}
			if err := forwardTUF(ctx, w, proxy, target); err != nil {
				select {
				case failures <- err:
				default:
				}
			}
		}),
	}
	go server.Serve(listener)
	defer server.Close()
	local := "http://tuf:" + key + "@" + listener.Addr().String()
	cmd.Env = append(cmd.Env, "HTTPS_PROXY="+local, "HTTP_PROXY="+local)
	data, err := cmd.Output()
	if err != nil {
		select {
		case reason := <-failures:
			return nil, reason
		default:
		}
	}
	return data, err
}

// Never return the CLI's stderr, which may include a URL or proxy detail.
func bootstrapError(err error) error {
	var reason nativeupdate.Problem
	if errors.As(err, &reason) {
		return reason
	}
	var failure *exec.ExitError
	if errors.As(err, &failure) {
		switch msg := string(failure.Stderr); {
		case strings.Contains(msg, "lookup "), strings.Contains(msg, "no such host"):
			return nativeupdate.DNS
		case strings.Contains(msg, "x509:"), strings.Contains(msg, "tls:"):
			return nativeupdate.TLS
		case strings.Contains(msg, "dial tcp"), strings.Contains(msg, "timeout"), strings.Contains(msg, "deadline exceeded"):
			return nativeupdate.Network
		}
	}
	return errors.New("无法获取或验证官方 TUF 信任根。请检查固定版 gh、系统时间及 TUF 网络连接。")
}

func forwardTUF(ctx context.Context, w http.ResponseWriter, proxy *url.URL, target string) error {
	client, _, err := w.(http.Hijacker).Hijack()
	if err != nil {
		return nativeupdate.Network
	}
	defer client.Close()
	ctx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()
	var upstream net.Conn
	if proxy.Scheme == "https" {
		upstream, err = (&tls.Dialer{}).DialContext(ctx, "tcp", proxy.Host)
	} else {
		upstream, err = (&net.Dialer{}).DialContext(ctx, "tcp", proxy.Host)
	}
	if err != nil {
		return nativeupdate.ConnectionError(err)
	}
	defer upstream.Close()
	stop := context.AfterFunc(ctx, func() { upstream.Close(); client.Close() })
	defer stop()
	// Reconstruct CONNECT from the allowed authority, never relay local
	// credentials, arbitrary headers or a proxy response body.
	if _, err := fmt.Fprintf(upstream, "CONNECT %s HTTP/1.1\r\nHost: %s\r\n\r\n", target, target); err != nil {
		return nativeupdate.Network
	}
	reader := bufio.NewReader(io.LimitReader(upstream, 16<<10))
	res, err := http.ReadResponse(reader, &http.Request{Method: http.MethodConnect})
	if err != nil || res.StatusCode != http.StatusOK || reader.Buffered() != 0 {
		return nativeupdate.ProxyDenied
	}
	if _, err := io.WriteString(client, "HTTP/1.1 200 Connection Established\r\n\r\n"); err != nil {
		return nativeupdate.Network
	}
	go func() { io.Copy(upstream, client); upstream.Close() }()
	io.Copy(client, upstream)
	return nil
}
