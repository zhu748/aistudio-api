package accounts

import (
	"context"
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

// probeAccountEmailsMap resolves emails for the reachable account indexes.
func probeAccountEmailsMap(ctx context.Context, cookies map[string]string, authUser, proxy string) map[string]string {
	out := map[string]string{}
	if email, err := ProbeAccountEmail(ctx, cookies, authUser, proxy); err == nil && email != "" {
		out[authUser] = email
	}
	return out
}

// ProbeGoogleAccountsInfinite walks multi-login indexes (u/0, u/1, ...)
// downward until probing fails, with hard caps on count, duration and
// consecutive 403s (IP/quota-level blocks stop the walk).
func ProbeGoogleAccountsInfinite(ctx context.Context, cookies map[string]string, proxy string) []SubAccount {
	if len(cookies) == 0 {
		return nil
	}
	const (
		maxSubAccounts       = 16
		probeDeadlineSeconds = 120.0
	)
	client, cleanup, err := probeClient(proxy, 10*time.Second, false)
	if err != nil {
		logging.Warning("env_injector", "子账号探活代理初始化失败: %v", err)
		return nil
	}
	defer cleanup()
	var valid []SubAccount
	var pendingForbidden []SubAccount
	emails := map[string]string{}
	var emailsMu sync.Mutex
	consecutiveForbidden := 0
	deadline := time.Now().Add(time.Duration(probeDeadlineSeconds) * time.Second)

	for index := 0; index < maxSubAccounts; index++ {
		if time.Now().After(deadline) {
			logging.Warning("env_injector", "子账号探活达到总时长上限 %.0fs，已探测 %d 个索引后停止", probeDeadlineSeconds, index)
			break
		}
		uIndex := fmt.Sprintf("%d", index)
		headers := probeHeaders(cookies, uIndex)
		status, err := postProbe(ctx, client, transport.ListModelsURL, headers)
		if err != nil {
			break
		}
		switch status {
		case http.StatusOK, http.StatusBadRequest, http.StatusForbidden:
			if status == http.StatusForbidden {
				consecutiveForbidden++
				if consecutiveForbidden >= 3 {
					logging.Warning("env_injector", "子账号探活连续 %d 次 HTTP 403（无成功响应），判定为 IP/配额级封锁，停止探测", consecutiveForbidden)
					// Discard unconfirmed 403 entries when the breaker trips.
					return valid
				}
			} else {
				consecutiveForbidden = 0
				if len(pendingForbidden) > 0 {
					valid = append(valid, pendingForbidden...)
					pendingForbidden = nil
				}
			}
			tier := "Free"
			if t, ok := probeBenefitTier(ctx, client, headers); ok {
				tier = t
			}
			emailsMu.Lock()
			email := emails[uIndex]
			emailsMu.Unlock()
			if email == "" {
				for k, v := range probeAccountEmailsMap(ctx, cookies, uIndex, proxy) {
					emailsMu.Lock()
					emails[k] = v
					emailsMu.Unlock()
					if k == uIndex {
						email = v
					}
				}
			}
			entry := SubAccount{
				AuthUser: uIndex, StatusCode: status,
				Name:  "Google Account (u/" + uIndex + ")",
				Email: email, Tier: tier,
			}
			if status == http.StatusForbidden {
				pendingForbidden = append(pendingForbidden, entry)
			} else {
				valid = append(valid, entry)
			}
		default:
			// 401 and anything else: this index is not signed in; stop.
			return valid
		}
	}
	return valid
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
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, transport.BenefitTierURL, strings.NewReader("[]"))
	if err != nil {
		return "", false
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := client.Do(req)
	if err != nil {
		return "", false
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode != http.StatusOK {
		return "", false
	}
	tier := transport.ParseBenefitTierResponse(string(body))
	if tier == "" {
		return "", false
	}
	return tier, true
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
		meta, ok := store.Get(accountID)
		if !ok {
			continue
		}
		cookies, err := store.LoadCookies(accountID)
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
				if sub.Email != "" || (sub.Tier != "" && sub.Tier != "Free") {
					if fresh, ok := store.Get(accountID); ok {
						if sub.Email != "" {
							email := sub.Email
							fresh.Email = &email
						}
						if sub.Tier != "" && sub.Tier != "Free" {
							fresh.Tier = sub.Tier
						}
						_ = store.Update(fresh)
					}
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
			subMeta := Meta{
				ID: subID, Name: name, Tier: sub.Tier, AuthUser: sub.AuthUser,
				Enabled: true, Group: meta.Group,
			}
			if email != "" {
				subMeta.Email = &email
			}
			if accountProxy != "" {
				proxyCopy := accountProxy
				subMeta.ProxyURL = &proxyCopy
			}
			if err := store.Create(subMeta, cookies); err == nil {
				imported++
			}
		}
	}
	return imported
}
