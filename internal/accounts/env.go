package accounts

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"aistudioapi/internal/transport"
)

// EnvAccountIDPrefix is the id prefix for env-injected accounts.
const EnvAccountIDPrefix = "env_"
const envSource = "environment"

// Old registries predate source tracking. Only the generated ID and its
// matching cookie group together identify an environment-owned entry.
func envManaged(m Meta) bool {
	if m.Source != "" {
		return m.Source == envSource
	}
	match := envIDPattern.FindStringSubmatch(m.ID)
	return match != nil && m.CookieID != nil && *m.CookieID == EnvAccountIDPrefix+match[1]
}

var envIDPattern = regexp.MustCompile(`^env_([0-9a-f]{10})(?:_u(\d+))?$`)

// EnvInjectionReport summarizes env account changes.
type EnvInjectionReport struct {
	Entries    int
	CreatedIDs []string
	UpdatedIDs []string
	PrunedIDs  []string
	Total      int
}

// InjectEnvAccounts imports accounts from AISTUDIO_COOKIES* variables.
func InjectEnvAccounts(store *Store) (*EnvInjectionReport, error) {
	entries, err := collectEnvEntries()
	if err != nil {
		return nil, err
	}
	return injectEntries(store, entries)
}

func injectEntries(store *Store, entries []envEntry) (*EnvInjectionReport, error) {
	report := &EnvInjectionReport{Entries: len(entries)}
	var failures []error
	seen := map[string]bool{}
	seenBases := map[string]bool{}
	for idx, entry := range entries {
		cookies, err := ParseRawCookies(entry.Cookies)
		if err != nil || !HasCoreCookies(cookies) {
			failures = append(failures, fmt.Errorf("invalid environment account entry %d", idx+1))
			continue
		}
		authUser := entry.AuthUser
		if authUser == "" {
			authUser = "0"
		}
		baseDigest := envCookieDigest(cookies)
		seenBases[baseDigest] = true
		id := envAccountIDWithDigest(baseDigest, authUser)
		seen[id] = true
		cid := EnvAccountIDPrefix + baseDigest
		defaultName := fmt.Sprintf("Env Account %d", idx+1)
		if authUser != "" && authUser != "0" {
			defaultName = fmt.Sprintf("%s u%s", defaultName, authUser)
		}
		meta := Meta{
			ID: id, Source: envSource, Name: defaultName, CreatedAt: time.Now().UTC().Format("2006-01-02 15:04:05"),
			AuthUser: authUser, CookieID: &cid, Tier: "Free", Enabled: true, Group: "default",
		}
		if entry.Proxy != "" {
			p := entry.Proxy
			meta.ProxyURL = &p
		}
		if existing, ok := store.Get(id); ok {
			if !envManaged(existing) {
				failures = append(failures, fmt.Errorf("environment account %s conflicts with imported account", id))
				continue
			}
			if existing.Name != "" && !strings.HasPrefix(existing.Name, "Env Account") {
				meta.Name = existing.Name
			}
			meta.CreatedAt = existing.CreatedAt
			meta.LastUsed = existing.LastUsed
			if existing.CookieID != nil && strings.TrimSpace(*existing.CookieID) != "" {
				meta.CookieID = existing.CookieID
			}
			meta.Tier = existing.Tier
			meta.TierCheckedAt = existing.TierCheckedAt
			meta.LastRotatedAt = existing.LastRotatedAt
			meta.Group = existing.Group
			meta.Enabled = existing.Enabled
			meta.Notes = existing.Notes
			meta.VerificationRequired = existing.VerificationRequired
			if existing.Email != nil {
				meta.Email = existing.Email
			}
			// Env entries own env-configured per-account proxy (clearing removes stale proxy).
			mergedCookies := cookies
			if oldCookies, loadErr := store.LoadCookies(id); loadErr == nil && SessionAnchor(oldCookies) == SessionAnchor(cookies) {
				if existing.LastRotatedAt != nil {
					// Preserve fresher rolling cookies produced by prior RotateCookies runs.
					mergedCookies = make(map[string]string, len(cookies)+len(transport.RotatingSessionCookieNames))
					for k, v := range cookies {
						mergedCookies[k] = v
					}
					for _, name := range transport.RotatingSessionCookieNames {
						if v := strings.TrimSpace(oldCookies[name]); v != "" {
							mergedCookies[name] = v
						}
					}
				}
			} else {
				meta.LastRotatedAt = nil
			}
			if err := store.syncEnvironmentAccount(meta, mergedCookies); err != nil {
				failures = append(failures, err)
			} else {
				report.UpdatedIDs = append(report.UpdatedIDs, id)
			}
			continue
		}
		if err := store.Create(meta, cookies); err == nil {
			report.CreatedIDs = append(report.CreatedIDs, id)
		} else {
			failures = append(failures, err)
		}
	}
	// An incomplete import cannot establish which old accounts were removed.
	if len(failures) > 0 {
		report.Total = len(store.List())
		return report, errors.Join(failures...)
	}
	for _, m := range store.List() {
		if m.Source != envSource || seen[m.ID] {
			continue
		}
		// Keep probed multi-login sub-accounts (env_<digest>_uN) whose base cookie is still configured.
		if match := envIDPattern.FindStringSubmatch(m.ID); len(match) >= 2 && seenBases[match[1]] {
			continue
		}
		if err := store.Delete(m.ID); err == nil {
			report.PrunedIDs = append(report.PrunedIDs, m.ID)
		} else {
			failures = append(failures, err)
		}
	}
	report.Total = len(store.List())
	return report, errors.Join(failures...)
}

// Only a successful environment import may take ownership of a legacy
// account. Roll back the metadata if its credential file cannot be written.
func (s *Store) syncEnvironmentAccount(meta Meta, cookies map[string]string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	old := s.accounts[meta.ID]
	if old == nil {
		return ErrAccountNotFound
	}
	if !envManaged(*old) {
		return fmt.Errorf("environment account %s conflicts with imported account", meta.ID)
	}
	if err := s.saveMetaLocked(cloneMeta(&meta), old); err != nil {
		return err
	}
	if _, err := s.updateAccountCookiesLocked(meta.ID, cookies, nil, nil, SessionAnchor(cookies), nil); err != nil {
		return errors.Join(err, s.saveMetaLocked(*old, s.accounts[meta.ID]))
	}
	return nil
}

type envEntry struct {
	Cookies  string
	Proxy    string
	AuthUser string
}

var (
	envAuthUserRe  = regexp.MustCompile(`(?i)(?:^|\n)\s*u/(\d+)\s*(?:\n|$)`)
	envPlusDelimRe = regexp.MustCompile(`^\s*\+\s*|\s*\+\s*$`)
)

func collectEnvEntries() ([]envEntry, error) {
	var raws []string
	if v := strings.TrimSpace(os.Getenv("AISTUDIO_COOKIES")); v != "" {
		raws = append(raws, v)
	}
	type indexedEnv struct {
		num  int
		name string
	}
	var indexed []indexedEnv
	for _, kv := range os.Environ() {
		name := strings.SplitN(kv, "=", 2)[0]
		if strings.HasPrefix(name, "AISTUDIO_COOKIES_") {
			suffix := strings.TrimPrefix(name, "AISTUDIO_COOKIES_")
			if n, err := strconv.Atoi(suffix); err == nil {
				indexed = append(indexed, indexedEnv{num: n, name: name})
			}
		}
	}
	sort.Slice(indexed, func(i, j int) bool {
		if indexed[i].num != indexed[j].num {
			return indexed[i].num < indexed[j].num
		}
		return indexed[i].name < indexed[j].name
	})
	for _, item := range indexed {
		if v := strings.TrimSpace(os.Getenv(item.name)); v != "" {
			raws = append(raws, v)
		}
	}
	if path := strings.TrimSpace(os.Getenv("AISTUDIO_COOKIES_FILE")); path != "" {
		b, err := os.ReadFile(path)
		if err != nil {
			return nil, fmt.Errorf("read AISTUDIO_COOKIES_FILE %q: %w", path, err)
		}
		if trimmed := strings.TrimSpace(string(b)); trimmed != "" {
			raws = append(raws, trimmed)
		}
	}
	var entries []envEntry
	for _, raw := range raws {
		chunks := SplitCookieEntries(raw)
		if len(chunks) == 0 {
			return nil, errors.New("empty environment cookie entry")
		}
		for _, chunk := range chunks {
			proxy := ""
			cookieText := chunk
			if p := ExtractProxyFromText(chunk); p != "" {
				proxy = p
				cookieText = stripProxyFromText(chunk, p)
				cookieText = envPlusDelimRe.ReplaceAllString(strings.TrimSpace(cookieText), "")
			}
			authUser := ""
			if m := envAuthUserRe.FindStringSubmatch(cookieText); len(m) > 1 {
				authUser = m[1]
				cookieText = envAuthUserRe.ReplaceAllString(cookieText, "\n")
			}
			entries = append(entries, envEntry{Cookies: strings.TrimSpace(cookieText), Proxy: proxy, AuthUser: authUser})
		}
	}
	return entries, nil
}

func envCookieDigest(cookies map[string]string) string {
	anchor := SessionAnchor(cookies)
	if anchor == "" {
		keys := make([]string, 0, len(cookies))
		for k := range cookies {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		var b strings.Builder
		for _, k := range keys {
			b.WriteString(k)
			b.WriteByte('=')
			b.WriteString(cookies[k])
			b.WriteByte(';')
		}
		anchor = b.String()
	}
	sum := sha256.Sum256([]byte(anchor))
	return hex.EncodeToString(sum[:])[:10]
}

func envAccountIDWithDigest(digest, authUser string) string {
	id := EnvAccountIDPrefix + digest
	if authUser != "" && authUser != "0" {
		id += "_u" + authUser
	}
	return id
}

func envAccountID(cookies map[string]string, authUser string) string {
	return envAccountIDWithDigest(envCookieDigest(cookies), authUser)
}

// NormalizeAccountID validates an account id.
func NormalizeAccountID(id string) bool {
	return IsValidAccountID(id)
}
