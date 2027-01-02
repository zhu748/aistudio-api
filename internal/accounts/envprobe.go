package accounts

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	"aistudioapi/internal/logging"
	"aistudioapi/internal/transport"
)

// SubAccount is one probed multi-login account index (u/N).
type SubAccount struct {
	AuthUser   string
	StatusCode int
	Name       string
	Email      string
	Tier       string
}

// probeHeaders builds the MakerSuite request headers for one auth_user index.
func probeHeaders(cookies map[string]string, authUser string) map[string]string {
	headers := transport.DefaultHeaders(authUser, "")
	filtered := transport.FilterMinimalCookies(cookies, false)
	if auth := transport.CalculateSAPISIDHASH(cookies); auth != "" {
		headers["Authorization"] = auth
	}
	if ck := transport.CookieHeader(filtered); ck != "" {
		headers["Cookie"] = ck
	}
	return headers
}

// probeEmailsFn is a test hook; when nil, ProbeGoogleAccountsDetailed reuses a
// single email probing HTTP client across all sub-account indexes.
var probeEmailsFn func(ctx context.Context, cookies map[string]string, authUser, proxy string) map[string]string

// ProbeGoogleAccountsInfinite walks multi-login indexes (u/0, u/1, ...)
// downward until probing fails, with hard caps on count, duration and
// consecutive 403s (IP/quota-level blocks stop the walk).
func ProbeGoogleAccountsInfinite(ctx context.Context, cookies map[string]string, proxy string) []SubAccount {
	valid, _ := ProbeGoogleAccountsDetailed(ctx, cookies, proxy)
	return valid
}

// ProbeGoogleAccountsDetailed walks multi-login indexes (u/0, u/1, ...) and
// also returns an error if probing stopped early due to cancellation, deadline,
// proxy initialization failure, or an upstream transport/server failure.
func ProbeGoogleAccountsDetailed(ctx context.Context, cookies map[string]string, proxy string) ([]SubAccount, error) {
	if len(cookies) == 0 {
		return nil, nil
	}
	const (
		maxSubAccounts       = 16
		probeDeadlineSeconds = 120.0
	)
	client, cleanup, err := probeClient(proxy, 15*time.Second, false)
	if err != nil {
		logging.Warning("env_injector", "子账号探活代理初始化失败: %v", err)
		return nil, err
	}
	defer cleanup()
	var (
		emailClient  *http.Client
		emailCleanup func()
		emailInitErr error
	)
	defer func() {
		if emailCleanup != nil {
			emailCleanup()
		}
	}()
	var valid []SubAccount
	emails := map[string]string{}
	var emailsMu sync.Mutex
	consecutiveForbidden := 0
	deadline := time.Now().Add(time.Duration(probeDeadlineSeconds) * time.Second)

	for index := 0; index < maxSubAccounts; index++ {
		if err := ctx.Err(); err != nil {
			logging.Warning("env_injector", "子账号探活已取消，已探测 %d 个索引后停止: %v", index, err)
			return valid, err
		}
		if time.Now().After(deadline) {
			logging.Warning("env_injector", "子账号探活达到总时长上限 %.0fs，已探测 %d 个索引后停止", probeDeadlineSeconds, index)
			return valid, context.DeadlineExceeded
		}
		uIndex := fmt.Sprintf("%d", index)
		headers := probeHeaders(cookies, uIndex)
		status, err := postProbeWithRetry(ctx, client, transport.ListModelsURL, headers, len(valid) > 0)
		if err != nil {
			if ctxErr := ctx.Err(); ctxErr != nil {
				logging.Warning("env_injector", "子账号探活 u/%s 期间已取消: %v", uIndex, ctxErr)
				return valid, ctxErr
			}
			logging.Warning("env_injector", "子账号探活 u/%s 请求失败: %v", uIndex, err)
			return valid, fmt.Errorf("探测 u/%s 失败: %w", uIndex, err)
		}
		switch status {
		case http.StatusForbidden:
			consecutiveForbidden++
			if consecutiveForbidden >= 3 {
				logging.Warning("env_injector", "子账号探活连续 %d 次 HTTP 403（无成功响应），判定为 IP/配额级封锁，停止探测", consecutiveForbidden)
				return valid, nil
			}
			logging.Warning("env_injector", "子账号探活 u/%s 返回 HTTP 403，跳过该槽位不计入有效账号", uIndex)
			continue
		case http.StatusOK, http.StatusBadRequest:
			consecutiveForbidden = 0
			tier := "Free"
			if t, ok := probeBenefitTier(ctx, client, headers); ok {
				tier = t
			}
			if ctxErr := ctx.Err(); ctxErr != nil {
				logging.Warning("env_injector", "子账号探活 u/%s 等级查询期间已取消: %v", uIndex, ctxErr)
				return valid, ctxErr
			}
			emailsMu.Lock()
			email := emails[uIndex]
			emailsMu.Unlock()
			if email == "" {
				var found map[string]string
				if probeEmailsFn != nil {
					found = probeEmailsFn(ctx, cookies, uIndex, proxy)
				} else {
					if emailClient == nil && emailInitErr == nil {
						emailClient, emailCleanup, emailInitErr = probeClient(proxy, 12*time.Second, true)
						if emailInitErr != nil {
							logging.Warning("env_injector", "邮箱探测代理初始化失败: %v", emailInitErr)
						}
					}
					if emailClient != nil {
						var emailErr error
						found, emailErr = probeAccountEmailsWithClient(ctx, emailClient, cookies, uIndex)
						if emailErr != nil && ctx.Err() == nil {
							logging.Debug("env_injector", "子账号 u/%s 邮箱探测未完成: %v", uIndex, emailErr)
						}
					}
				}
				if ctxErr := ctx.Err(); ctxErr != nil {
					logging.Warning("env_injector", "子账号探活 u/%s 邮箱查询期间已取消: %v", uIndex, ctxErr)
					return valid, ctxErr
				}
				for k, v := range found {
					if k == "" || v == "" {
						continue
					}
					emailsMu.Lock()
					emails[k] = v
					emailsMu.Unlock()
					if k == uIndex {
						email = v
					}
				}
			}
			valid = append(valid, SubAccount{
				AuthUser: uIndex, StatusCode: status,
				Name:  "Google Account (u/" + uIndex + ")",
				Email: email, Tier: tier,
			})
		case http.StatusTooManyRequests, http.StatusInternalServerError, http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout:
			logging.Warning("env_injector", "子账号探活 u/%s 返回异常状态 HTTP %d，停止探测", uIndex, status)
			return valid, &HTTPStatusError{Op: "子账号 u/" + uIndex + " 探测失败", Status: status}
		default:
			// 401 and anything else: this index is not signed in; stop.
			return valid, nil
		}
	}
	return valid, nil
}

func waitRetryDelay(ctx context.Context, d time.Duration) bool {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

func shouldRetryProbeStatus(status int) bool {
	return status == http.StatusBadGateway || status == http.StatusServiceUnavailable || status == http.StatusGatewayTimeout
}

func postProbeWithRetry(ctx context.Context, client *http.Client, url string, headers map[string]string, retryOnTimeout bool) (int, error) {
	status, err := postProbe(ctx, client, url, headers)
	if err == nil && !shouldRetryProbeStatus(status) {
		return status, nil
	}
	if ctx.Err() != nil {
		return status, err
	}
	if err != nil && errors.Is(err, context.DeadlineExceeded) && !retryOnTimeout {
		return status, err
	}
	if !waitRetryDelay(ctx, 200*time.Millisecond) {
		return 0, ctx.Err()
	}
	return postProbe(ctx, client, url, headers)
}

func postProbe(ctx context.Context, client *http.Client, url string, headers map[string]string) (int, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, strings.NewReader("[]"))
	if err != nil {
		return 0, err
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := client.Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	return resp.StatusCode, nil
}

func probeBenefitTier(ctx context.Context, client *http.Client, headers map[string]string) (string, bool) {
	for attempt := 0; attempt < 2; attempt++ {
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, transport.BenefitTierURL, strings.NewReader("[]"))
		if err != nil {
			return "", false
		}
		for k, v := range headers {
			req.Header.Set(k, v)
		}
		resp, err := client.Do(req)
		if err != nil {
			if attempt == 0 && ctx.Err() == nil && !errors.Is(err, context.DeadlineExceeded) && waitRetryDelay(ctx, 200*time.Millisecond) {
				continue
			}
			return "", false
		}
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			if attempt == 0 && shouldRetryProbeStatus(resp.StatusCode) && waitRetryDelay(ctx, 200*time.Millisecond) {
				continue
			}
			return "", false
		}
		tier := transport.ParseBenefitTierResponse(string(body))
		if tier == "" {
			return "", false
		}
		return tier, true
	}
	return "", false
}

// ProbeEnvSubAccounts probes multi-login sub-accounts for freshly injected
// env accounts and imports the ones not yet known. Optional globalProxy is
// used as fallback when an account has no explicit per-account proxy.
// Returns the number of newly imported sub-accounts.
func ProbeEnvSubAccounts(ctx context.Context, store *Store, accountIDs []string, globalProxy ...string) int {
	if len(accountIDs) == 0 {
		return 0
	}
	fallbackProxy := ""
	if len(globalProxy) > 0 {
		fallbackProxy = strings.TrimSpace(globalProxy[0])
	}
	imported := 0
	for _, accountID := range accountIDs {
		if ctx.Err() != nil {
			break
		}
		meta, cookies, err := store.LoadCredentials(accountID)
		if err != nil || len(cookies) == 0 {
			continue
		}
		accountProxy := ""
		if meta.ProxyURL != nil {
			accountProxy = strings.TrimSpace(*meta.ProxyURL)
		}
		effectiveProxy := accountProxy
		if effectiveProxy == "" {
			effectiveProxy = fallbackProxy
		}
		baseID := accountID
		if match := envIDPattern.FindStringSubmatch(accountID); len(match) >= 2 {
			baseID = EnvAccountIDPrefix + match[1]
		}
		ownAuthUser := meta.AuthUser
		if ownAuthUser == "" {
			ownAuthUser = "0"
		}
		probed := ProbeGoogleAccountsInfinite(ctx, cookies, effectiveProxy)
		for _, sub := range probed {
			if sub.AuthUser == ownAuthUser {
				// Current account is already injected: backfill email and tier only.
				tier := sub.Tier
				if tier == "Free" {
					tier = ""
				}
				if sub.Email != "" || tier != "" {
					_, _ = store.CommitAccountProbe(meta, cookies, sub.Email, tier, nil)
				}
				continue
			}
			subID := baseID
			if sub.AuthUser != "" && sub.AuthUser != "0" {
				subID = baseID + "_u" + sub.AuthUser
			}
			if _, ok := store.Get(subID); ok {
				continue
			}
			if sub.Email != "" {
				duplicate := false
				for _, other := range store.List() {
					if other.Email != nil && *other.Email == sub.Email && other.AuthUser == sub.AuthUser {
						duplicate = true
						break
					}
				}
				if duplicate {
					continue
				}
			}
			name := meta.Name + " u" + sub.AuthUser
			email := sub.Email
			cid := baseID
			if meta.CookieID != nil && strings.TrimSpace(*meta.CookieID) != "" {
				cid = strings.TrimSpace(*meta.CookieID)
			}
			subMeta := Meta{
				ID: subID, Source: envSource, Name: name, CookieID: &cid, Tier: sub.Tier, AuthUser: sub.AuthUser,
				Enabled: true,
			}
			if email != "" {
				subMeta.Email = &email
			}
			if err := store.createProbedSubAccount(meta, cookies, subMeta); err == nil {
				imported++
			}
		}
	}
	return imported
}
