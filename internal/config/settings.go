// Package config implements runtime settings, config.yaml loading and hot reload.
package config

import (
	"bytes"
	"cmp"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"math"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"gopkg.in/yaml.v3"

	"aistudioapi/internal/memorybudget"
)

// Settings mirrors the Python Settings dataclass.
type Settings struct {
	Port                    int
	AuthFile                string
	ProxyURL                string
	WebPassword             string
	APIKeys                 map[string]struct{}
	Timezone                string
	DataDir                 string
	AccountsDir             string
	StatsFile               string
	RotatorStateFile        string
	PersistStats            bool
	PersistRotator          bool
	DumpToFile              bool
	DumpDir                 string
	ReadLegacyClientDumps   bool
	AllowNoAuth             bool
	SignerSecret            string
	RequestHistory          bool
	HistoryDays             int
	HistoryMaxRows          int
	HistoryExportMaxBytes   int
	ImportBundleMaxBytes    int
	UpstreamCaptureMaxBytes int
	DumpMaxBytes            int
	DumpMaxFiles            int
	DumpMaxAgeDays          int
	DumpMaxTotalBytes       int
	MaxRequestBytes         int
	MaxConcurrentRequests   int
	InflightMemoryBytes     int
	MaxStreamChunkBytes     int
	RequestTimeout          float64
	StreamHeartbeatInterval float64
	StreamSendTimeout       float64
	UpstreamReadTimeout     float64 // 0 = none
	NonstreamKeepalive      bool
	KeepaliveURL            string
	KeepaliveInterval       int
	DisconnectGraceSeconds  int
	KeepaliveAllowPrivate   bool
}

func env(names ...string) string {
	for _, n := range names {
		v := os.Getenv(n)
		if v != "" {
			return v
		}
	}
	return ""
}

func envBool(defaultValue bool, names ...string) bool {
	return parseEnvBool(env(names...), defaultValue, false)
}

func envDumpBool(defaultValue bool, names ...string) bool {
	return parseEnvBool(env(names...), defaultValue, true)
}

func parseEnvBool(raw string, defaultValue, allowDump bool) bool {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "0", "false", "no", "off", "n", "f":
		return false
	case "1", "true", "yes", "on", "y", "t":
		return true
	case "dump":
		return allowDump || defaultValue
	}
	return defaultValue
}

func envInt(def int, names ...string) int {
	v := strings.TrimSpace(env(names...))
	if v == "" {
		return def
	}
	n, err := strconv.Atoi(v)
	if err != nil {
		return def
	}
	return n
}

func envFloat(def float64, names ...string) float64 {
	v := env(names...)
	if v == "" {
		return def
	}
	f, err := strconv.ParseFloat(strings.TrimSpace(v), 64)
	if err != nil || math.IsNaN(f) || math.IsInf(f, 0) || f >= float64(math.MaxInt64)/float64(time.Second) {
		return def
	}
	return f
}

func clampInt(v, lo, hi int) int {
	return min(max(v, lo), hi)
}

func loadEnvAPIKeys() map[string]struct{} {
	keys := map[string]struct{}{}
	add := func(raw string) {
		raw = strings.TrimSpace(raw)
		if raw == "" {
			return
		}
		if strings.HasPrefix(raw, "[") {
			var arr []any
			if err := yaml.Unmarshal([]byte(raw), &arr); err == nil && arr != nil {
				for _, k := range arr {
					if k == nil {
						continue
					}
					s := strings.TrimSpace(fmt.Sprint(k))
					if s != "" {
						keys[s] = struct{}{}
					}
				}
				return
			}
		}
		normalized := strings.ReplaceAll(raw, `\n`, "\n")
		for _, part := range strings.FieldsFunc(normalized, func(r rune) bool { return r == ',' || r == '\n' }) {
			s := strings.TrimSpace(part)
			if s != "" {
				keys[s] = struct{}{}
			}
		}
	}
	for _, name := range []string{"AISTUDIO_API_KEYS", "AISTUDIO_API_KEY"} {
		add(os.Getenv(name))
	}
	return keys
}

// ConfigFileResolution returns the effective config path.
func ConfigFileResolution() string {
	if p := env("AISTUDIO_CONFIG_FILE"); p != "" {
		return p
	}
	return "config.yaml"
}

// DataDir returns the effective data directory.
func DataDir() string {
	if p := env("AISTUDIO_DATA_DIR"); p != "" {
		return p
	}
	return "data"
}

func inflightMemoryBytes() int {
	if v := strings.TrimSpace(env("AISTUDIO_INFLIGHT_MEMORY_MB")); v != "" {
		n, err := strconv.Atoi(v)
		if err == nil && n > 0 && n <= math.MaxInt/(1024*1024) {
			return n * 1024 * 1024
		}
	}
	container := memorybudget.DetectMB()
	budget := 256
	if container > 0 {
		budget = clampInt(container/2, 1, 1024)
	}
	return budget * 1024 * 1024
}

func resolveTimezone() string {
	if v := strings.TrimSpace(env("AISTUDIO_TIMEZONE")); v != "" {
		return v
	}
	return "America/Los_Angeles"
}

// Load builds the runtime settings.
func Load() *Settings {
	dataDir := DataDir()
	port := envInt(8080, "AISTUDIO_PORT", "PORT")
	if port < 1 || port > 65535 {
		port = 8080
	}
	s := &Settings{
		Port:                    port,
		AuthFile:                strings.TrimSpace(env("AISTUDIO_AUTH_FILE")),
		ProxyURL:                discoverProxyURL(),
		WebPassword:             strings.TrimSpace(env("AISTUDIO_WEB_PASSWORD", "AISTUDIO_ADMIN_PASSWORD")),
		APIKeys:                 loadEnvAPIKeys(),
		Timezone:                resolveTimezone(),
		DataDir:                 dataDir,
		AccountsDir:             env("AISTUDIO_ACCOUNTS_DIR"),
		StatsFile:               env("AISTUDIO_STATS_FILE"),
		RotatorStateFile:        env("AISTUDIO_ROTATOR_STATE_FILE"),
		PersistStats:            envBool(true, "AISTUDIO_PERSIST_STATS"),
		PersistRotator:          envBool(true, "AISTUDIO_PERSIST_ROTATOR"),
		DumpToFile:              envDumpBool(false, "AISTUDIO_DUMP_FILE", "AISTUDIO_DUMP_TO_FILE"),
		DumpDir:                 strings.TrimSpace(env("AISTUDIO_DUMP_DIR")),
		ReadLegacyClientDumps:   envBool(false, "AISTUDIO_READ_LEGACY_CLIENT_DUMPS"),
		AllowNoAuth:             envBool(false, "AISTUDIO_ALLOW_NO_AUTH"),
		SignerSecret:            env("AISTUDIO_SIGNER_SECRET"),
		RequestHistory:          envBool(true, "AISTUDIO_REQUEST_HISTORY"),
		HistoryDays:             clampInt(envInt(3, "AISTUDIO_HISTORY_DAYS"), 1, 100000),
		HistoryMaxRows:          clampInt(envInt(100, "AISTUDIO_HISTORY_MAX_ROWS"), 1, 1<<30),
		HistoryExportMaxBytes:   clampInt(envInt(64<<20, "AISTUDIO_HISTORY_EXPORT_MAX_BYTES"), 1024, math.MaxInt32),
		ImportBundleMaxBytes:    clampInt(envInt(8<<20, "AISTUDIO_IMPORT_BUNDLE_MAX_BYTES"), 1024, math.MaxInt32),
		UpstreamCaptureMaxBytes: clampInt(envInt(64<<20, "AISTUDIO_UPSTREAM_CAPTURE_MAX_BYTES"), 1024, math.MaxInt32),
		DumpMaxBytes:            clampInt(envInt(1<<20, "AISTUDIO_DUMP_MAX_BYTES"), 1024, math.MaxInt32),
		DumpMaxFiles:            clampInt(envInt(1000, "AISTUDIO_DUMP_MAX_FILES"), 1, 1<<30),
		DumpMaxAgeDays:          clampInt(envInt(7, "AISTUDIO_DUMP_MAX_AGE_DAYS"), 1, 100000),
		DumpMaxTotalBytes:       clampInt(envInt(256<<20, "AISTUDIO_DUMP_MAX_TOTAL_BYTES"), 1<<20, math.MaxInt32),
		MaxRequestBytes:         clampInt(envInt(32<<20, "AISTUDIO_MAX_REQUEST_BYTES"), 1024, math.MaxInt32),
		MaxConcurrentRequests:   clampInt(envInt(50, "AISTUDIO_MAX_CONCURRENT_REQUESTS"), 1, 100000),
		InflightMemoryBytes:     inflightMemoryBytes(),
		MaxStreamChunkBytes:     clampInt(envInt(64<<20, "AISTUDIO_MAX_STREAM_CHUNK_BYTES"), 1024, math.MaxInt32),
		RequestTimeout:          envFloat(0, "AISTUDIO_REQUEST_TIMEOUT"),
		StreamHeartbeatInterval: envFloat(15, "AISTUDIO_STREAM_HEARTBEAT_INTERVAL"),
		StreamSendTimeout:       envFloat(30, "AISTUDIO_STREAM_SEND_TIMEOUT"),
		UpstreamReadTimeout:     envFloat(0, "AISTUDIO_UPSTREAM_READ_TIMEOUT"),
		NonstreamKeepalive:      envBool(true, "AISTUDIO_NONSTREAM_KEEPALIVE"),
	}
	if s.StatsFile == "" {
		s.StatsFile = filepath.Join(dataDir, "stats.json")
	}
	if s.RotatorStateFile == "" {
		s.RotatorStateFile = filepath.Join(dataDir, "rotator_state.json")
	}
	if s.StreamHeartbeatInterval < 1 {
		s.StreamHeartbeatInterval = 15
	}
	if s.StreamSendTimeout < 1 {
		s.StreamSendTimeout = 30
	}
	if s.RequestTimeout < 0 {
		s.RequestTimeout = 0
	}
	if s.UpstreamReadTimeout < 0 {
		s.UpstreamReadTimeout = 0
	}
	// network config values (proxy may be overridden by YAML)
	network := NetworkSettings()
	if s.ProxyURL == "" {
		if v, _ := network["proxy_url"].(string); strings.TrimSpace(v) != "" {
			s.ProxyURL = strings.TrimSpace(v)
		}
	}
	keepalive := KeepaliveFromYAML(network).WithEnvironment()
	s.KeepaliveURL = keepalive.URL
	s.KeepaliveInterval = keepalive.Interval
	s.KeepaliveAllowPrivate = keepalive.AllowPrivate
	s.DisconnectGraceSeconds, _ = DisconnectGrace(network)
	return s
}

// KeepaliveSettings describes the outbound keepalive job.
type KeepaliveSettings struct {
	URL          string
	Interval     int
	AllowPrivate bool
}

func KeepaliveFromYAML(network map[string]any) KeepaliveSettings {
	target, _ := network["keepalive_url"].(string)
	allow, _ := network["keepalive_allow_private"].(bool)
	interval, ok := parseConfigInt(network["keepalive_interval"])
	if !ok || interval <= 0 {
		interval = 60
	}
	return KeepaliveSettings{URL: strings.TrimSpace(target), Interval: clampInt(interval, 5, 86400), AllowPrivate: allow}
}

func (k KeepaliveSettings) WithEnvironment() KeepaliveSettings {
	if raw := strings.TrimSpace(env("AISTUDIO_KEEPALIVE_URL")); raw != "" {
		k.URL = raw
	}
	if raw := strings.TrimSpace(env("AISTUDIO_KEEPALIVE_INTERVAL")); raw != "" {
		if n, err := strconv.Atoi(raw); err == nil {
			k.Interval = clampInt(n, 5, 86400)
		}
	}
	k.AllowPrivate = envBool(k.AllowPrivate, "AISTUDIO_KEEPALIVE_ALLOW_PRIVATE")
	return k
}

// DisconnectGrace reports the effective window and its source. An invalid
// configured value disables the grace window.
func DisconnectGrace(network map[string]any) (int, string) {
	source := "yaml"
	raw := network["disconnect_grace_seconds"]
	if v := strings.TrimSpace(env("AISTUDIO_DISCONNECT_GRACE_SECONDS")); v != "" {
		raw = v
		source = "env"
	}
	if raw == nil {
		return 30, "default"
	}
	n, ok := parseConfigInt(raw)
	if !ok || n < 0 || n > 120 {
		return 0, "invalid"
	}
	return n, source
}

func discoverProxyURL() string {
	for _, n := range []string{"AISTUDIO_PROXY", "HTTPS_PROXY", "https_proxy", "HTTP_PROXY", "http_proxy", "ALL_PROXY", "all_proxy"} {
		if v := strings.TrimSpace(os.Getenv(n)); v != "" {
			return v
		}
	}
	// Local proxy auto-detection is intentionally omitted; env/config is authoritative.
	return ""
}

// NetworkSettings returns config.yaml network section (cached by mtime).
func NetworkSettings() map[string]any {
	cfg := Current()
	if cfg == nil {
		return map[string]any{}
	}
	if n, ok := cfg.doc["network"].(map[string]any); ok {
		return n
	}
	return map[string]any{}
}

// config document cache

// ErrConfigConflict indicates a compare-and-swap revision mismatch when saving config.yaml.
var ErrConfigConflict = fmt.Errorf("config revision conflict")

type document struct {
	path              string
	doc               map[string]any
	revision          string
	reconnectRevision string
	fileInfo          os.FileInfo
	raw               string
	invalidRaw        string
	invalidRevision   string
}

var (
	reloadMu sync.Mutex
	writeMu  sync.Mutex
	cfgCache atomic.Pointer[document]
)

func (d *document) matches(path string, st os.FileInfo) bool {
	return d != nil && d.path == path && os.SameFile(d.fileInfo, st) &&
		d.fileInfo.ModTime().Equal(st.ModTime()) && d.fileInfo.Size() == st.Size()
}

// Current loads (or reloads when changed) config.yaml into memory.
func Current() *document {
	path := ConfigFileResolution()
	st, err := os.Stat(path)
	if current := cfgCache.Load(); err == nil && current.matches(path, st) {
		return current
	}

	// Serialize misses only. Other requests may have published the same
	// file generation while we waited; never parse it once per reader.
	reloadMu.Lock()
	defer reloadMu.Unlock()
	previous := cfgCache.Load()
	if previous != nil && previous.path != path {
		previous = nil
	}
	if err == nil && previous.matches(path, st) {
		return previous
	}
	file, err := os.Open(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			cfgCache.Store(nil)
			return nil
		}
		return previous
	}
	defer file.Close()
	// Stat the opened file so an atomic rename cannot pair a revision with
	// the metadata of a different file.
	st, err = file.Stat()
	if err != nil || previous.matches(path, st) {
		return previous
	}
	raw, err := io.ReadAll(file)
	if err != nil {
		return previous
	}
	doc, syntax, parseErr := decodeYAML(raw)
	var nd *document
	if parseErr != nil && previous != nil {
		// Keep the last readable configuration and remember the rejected file
		// generation so readers don't repeatedly parse it until it changes.
		rejected := *previous
		rejected.fileInfo = st
		rejected.invalidRaw = string(raw)
		rejected.invalidRevision = yamlRevision(raw)
		nd = &rejected
	} else {
		if doc == nil {
			doc = map[string]any{}
		}
		nd = &document{path: path, doc: doc, revision: yamlRevision(raw), fileInfo: st, raw: string(raw)}
		// Only retain the field receipt, never the whole YAML syntax tree.
		if parseErr == nil {
			nd.reconnectRevision = reconnectFieldRevision(syntax)
		}
	}
	cfgCache.Store(nd)
	return nd
}

// ParseYAML decodes a single configuration mapping. An empty file uses defaults.
func ParseYAML(raw []byte) (map[string]any, error) {
	doc, _, err := decodeYAML(raw)
	return doc, err
}

// Decode the mapping and the editor's syntax from a single parse. Node.Decode
// still validates mapping types, duplicate keys and alias expansion.
func decodeYAML(raw []byte) (map[string]any, *yaml.Node, error) {
	dec := yaml.NewDecoder(bytes.NewReader(raw))
	var syntax yaml.Node
	doc := map[string]any{}
	if err := dec.Decode(&syntax); errors.Is(err, io.EOF) {
		return doc, &syntax, nil
	} else if err != nil {
		return nil, nil, err
	}
	root := syntax.Content[0]
	// An explicitly delimited but empty document has an implicit null
	// node. Treat it like the empty mapping our settings editor exposes.
	if root.Kind == yaml.ScalarNode && root.Tag == "!!null" && root.Value == "" && root.Style == 0 && root.Anchor == "" {
		root.Kind, root.Tag = yaml.MappingNode, "!!map"
	}
	if root.Kind != yaml.MappingNode {
		return nil, nil, errors.New("config.yaml must contain a mapping")
	}
	if err := syntax.Decode(&doc); err != nil {
		return nil, nil, err
	}
	if err := dec.Decode(new(yaml.Node)); err == nil {
		return nil, nil, errors.New("config.yaml must contain a single YAML document")
	} else if !errors.Is(err, io.EOF) {
		return nil, nil, err
	}
	return doc, &syntax, nil
}

func yamlRevision(raw []byte) string {
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

// Restricted views must not publish the checksum of secret-bearing YAML. Their
// opaque, process-local receipts still detect concurrent writes and fail safely
// after a restart. Administrator receipts retain their original format.
var maskedRevisionKey = func() (key [32]byte) { rand.Read(key[:]); return }()

func MaskedRevision(revision string) string {
	if revision == "" {
		return ""
	}
	tag := hmac.New(sha256.New, maskedRevisionKey[:])
	io.WriteString(tag, revision)
	return hex.EncodeToString(tag.Sum(nil))
}

func matchesRevision(base, current string) bool {
	return base == current || base == MaskedRevision(current)
}

// Snapshot binds the original YAML text and its parsed document to a revision.
// The Document map is read-only.
type Snapshot struct {
	Document map[string]any
	Raw      string
	Revision string
	source   *document
}

func Read() Snapshot {
	if c := Current(); c != nil {
		return Snapshot{Document: c.doc, Raw: c.raw, Revision: c.revision, source: c}
	}
	return Snapshot{Document: map[string]any{}}
}

// EditorYAML exposes the exact rejected file and its revision for repair,
// while normal configuration readers continue using the last valid document.
func (s Snapshot) EditorYAML() (raw, revision string) {
	if s.source != nil && s.source.invalidRevision != "" {
		return s.source.invalidRaw, s.source.invalidRevision
	}
	return s.Raw, s.Revision
}

// Revision returns the current config revision.
func Revision() string { return Read().Revision }

// Get returns the read-only config document. Callers must NOT mutate the
// returned map; use Update to perform serialized read-modify-write mutations.
func Get() map[string]any { return Read().Document }

// Invalidate drops the config cache.
func Invalidate() {
	// A pending reload must not republish its old generation after this call.
	reloadMu.Lock()
	cfgCache.Store(nil)
	reloadMu.Unlock()
}

// Update serializes a read-modify-write cycle against config.yaml on a fresh
// parsed map so concurrent readers of Get() never observe in-place mutation.
func Update(fn func(doc map[string]any) error) error {
	_, err := Edit(nil, fn)
	return err
}

// Edit compares the optional base revision against the exact document being
// edited and returns the revision assigned to this write.
func Edit(baseRevision *string, fn func(doc map[string]any) error) (Snapshot, error) {
	writeMu.Lock()
	defer writeMu.Unlock()

	path := ConfigFileResolution()
	raw, revision, err := readForWrite(path, baseRevision)
	if err != nil {
		return Snapshot{}, err
	}
	doc, syntax, err := decodeYAML(raw)
	if err != nil {
		return Snapshot{}, fmt.Errorf("failed to parse config.yaml: %w", err)
	}
	// Decode from the same syntax tree: even a nested YAML map with integer
	// keys must be independent of the map the callback is allowed to mutate.
	before := map[string]any{}
	if len(syntax.Content) > 0 {
		if err := syntax.Decode(&before); err != nil {
			return Snapshot{}, err
		}
	}
	if err := fn(doc); err != nil {
		return Snapshot{}, err
	}
	if revision != "" && reflect.DeepEqual(before, doc) {
		return Snapshot{Document: doc, Raw: string(raw), Revision: revision}, nil
	}
	var out []byte
	if json.Valid(raw) {
		// Reuse the original JSON tokens for values the YAML decoder rounded.
		var original map[string]any
		if err := decodeJSONDocument(raw, &original); err != nil {
			return Snapshot{}, err
		}
		out, err = json.Marshal(mergeUnchangedJSON(original, before, doc))
	} else {
		out, err = yaml.Marshal(doc)
	}
	if err != nil {
		return Snapshot{}, err
	}
	if err := writeYAMLLocked(path, out); err != nil {
		return Snapshot{}, err
	}
	return Snapshot{Document: doc, Raw: string(out), Revision: yamlRevision(out)}, nil
}

// mergeUnchangedJSON uses the exact original value wherever the editor did
// not change its decoded value. Changed map and array entries are merged
// independently so adjacent settings are not rounded.
func mergeUnchangedJSON(original, before, after any) any {
	if reflect.DeepEqual(before, after) {
		return original
	}
	switch next := after.(type) {
	case map[string]any:
		old, ok := before.(map[string]any)
		exact, exactOK := original.(map[string]any)
		if ok && exactOK {
			result := maps.Clone(next)
			for k, value := range next {
				if previous, exists := old[k]; exists {
					result[k] = mergeUnchangedJSON(exact[k], previous, value)
				}
			}
			return result
		}
	case []any:
		old, ok := before.([]any)
		exact, exactOK := original.([]any)
		if ok && exactOK && len(old) == len(exact) {
			result := slices.Clone(next)
			for i := range min(len(next), len(old)) {
				result[i] = mergeUnchangedJSON(exact[i], old[i], next[i])
			}
			return result
		}
	}
	return after
}

// PrepareYAML parses the editor text once. The save function writes only that
// text, never the decoded map, and checks the disk revision at commit time.
func PrepareYAML(text string) (doc map[string]any, save func(*string) (string, error), err error) {
	raw := []byte(text)
	doc, err = ParseYAML(raw)
	if err != nil {
		return nil, nil, err
	}
	return doc, func(base *string) (string, error) {
		writeMu.Lock()
		defer writeMu.Unlock()
		path := ConfigFileResolution()
		if base != nil {
			if _, _, err := readForWrite(path, base); err != nil {
				return "", err
			}
		}
		if err := writeYAMLLocked(path, raw); err != nil {
			return "", err
		}
		return yamlRevision(raw), nil
	}, nil
}

func readForWrite(path string, baseRevision *string) ([]byte, string, error) {
	raw, err := os.ReadFile(path)
	var revision string
	if err == nil {
		revision = yamlRevision(raw)
	} else if errors.Is(err, os.ErrNotExist) {
		raw = nil
	} else {
		return nil, "", err
	}
	if baseRevision != nil && !matchesRevision(*baseRevision, revision) {
		return nil, "", ErrConfigConflict
	}
	return raw, revision, nil
}

// WriteYAML atomically replaces config.yaml with the given text.
func WriteYAML(text string) error {
	_, save, err := PrepareYAML(text)
	if err == nil {
		_, err = save(nil)
	}
	return err
}

func isInPlaceFallbackRenameErr(err error) bool {
	return errors.Is(err, syscall.EBUSY) ||
		errors.Is(err, syscall.EXDEV) ||
		errors.Is(err, syscall.EPERM) ||
		errors.Is(err, syscall.EACCES)
}

func writeYAMLFile(path string, raw []byte, renameFn func(oldpath, newpath string) error) error {
	dir, _ := filepath.Split(path) // Dir would clean symlink/../ before resolving the link.
	dir = cmp.Or(dir, ".")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".config-*.yaml")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if err := writePrivateConfig(tmp, raw); err != nil {
		return err
	}
	reloadMu.Lock()
	defer reloadMu.Unlock()
	if err := renameFn(tmp.Name(), path); err != nil {
		if !isInPlaceFallbackRenameErr(err) {
			return err
		}
		// A bind mount cannot be renamed. Readers must not observe the
		// transient empty generation during the in-place update.
		info, statErr := os.Lstat(path)
		if statErr != nil || !info.Mode().IsRegular() {
			return err
		}
		f, openErr := os.OpenFile(path, os.O_WRONLY, 0)
		if openErr != nil {
			return openErr
		}
		current, statErr := f.Stat()
		if statErr != nil || !os.SameFile(info, current) {
			f.Close()
			return fmt.Errorf("config changed during in-place open")
		}
		if err := writePrivateConfig(f, raw); err != nil {
			return err
		}
	}
	cfgCache.Store(nil)
	return nil
}

// Set mode on the open descriptor before replacing any existing bytes. The
// temporary-file and mounted-file paths publish the same private permissions.
func writePrivateConfig(f *os.File, raw []byte) (err error) {
	defer func() { err = errors.Join(err, f.Close()) }()
	if err := f.Chmod(0o600); err != nil {
		return err
	}
	if err := f.Truncate(0); err != nil {
		return err
	}
	if _, err := f.Write(raw); err != nil {
		return err
	}
	return f.Sync()
}

func writeYAMLLocked(path string, raw []byte) error {
	return writeYAMLFile(path, raw, os.Rename)
}

// APIKeyItem is a configured key entry.
type APIKeyItem struct {
	Key         string `json:"key"`
	Name        string `json:"name"`
	CreatedAt   string `json:"created_at"`
	CreatedByIP string `json:"created_by_ip,omitempty"`
}

func stringField(m map[string]any, key string) string {
	v, ok := m[key]
	if !ok || v == nil {
		return ""
	}
	return strings.TrimSpace(fmt.Sprint(v))
}

// APIKeyItems parses config.yaml api_keys.
func APIKeyItems() []APIKeyItem {
	return Read().APIKeyItems()
}

// APIKeyItems parses the keys from this snapshot.
func (s Snapshot) APIKeyItems() []APIKeyItem {
	var items []APIKeyItem
	raw, _ := s.Document["api_keys"].([]any)
	for _, item := range raw {
		if normalized, ok := ParseAPIKeyItem(item); ok {
			items = append(items, normalized)
		}
	}
	return items
}

// ParseAPIKeyItem is shared by auth, listing and mutations so that legacy
// spellings can be renamed and revoked using the ID advertised by the API.
func ParseAPIKeyItem(raw any) (APIKeyItem, bool) {
	item := APIKeyItem{Name: "API Key"}
	switch v := raw.(type) {
	case string:
		item.Key = strings.TrimSpace(v)
	case map[string]any:
		item.Key = stringField(v, "key")
		if name := stringField(v, "name"); name != "" {
			item.Name = name
		}
		item.CreatedAt = stringField(v, "created_at")
		item.CreatedByIP = stringField(v, "created_by_ip")
	}
	return item, item.Key != ""
}

// CookieKeepaliveSettings controls automatic Google session cookie renewal.
type CookieKeepaliveSettings struct {
	Enabled           bool `json:"enabled"`
	IntervalMinutes   int  `json:"interval_minutes"`
	AllowDirectRotate bool `json:"allow_direct_rotate"`
}

// CookieKeepalive returns the effective cookie_keepalive configuration.
func CookieKeepalive() CookieKeepaliveSettings {
	return Read().CookieKeepalive()
}

// CookieKeepalive resolves cookie_keepalive settings from YAML and env overrides.
func (s Snapshot) CookieKeepalive() CookieKeepaliveSettings {
	def := CookieKeepaliveSettings{
		Enabled:           true,
		IntervalMinutes:   15,
		AllowDirectRotate: true,
	}
	if m, ok := s.Document["cookie_keepalive"].(map[string]any); ok {
		if v, ok := m["enabled"].(bool); ok {
			def.Enabled = v
		}
		if n, ok := parseConfigInt(m["interval_minutes"]); ok {
			def.IntervalMinutes = n
		}
		if v, ok := m["allow_direct_rotate"].(bool); ok {
			def.AllowDirectRotate = v
		}
	}
	def.Enabled = envBool(def.Enabled, "AISTUDIO_COOKIE_KEEPALIVE_ENABLED")
	def.IntervalMinutes = clampInt(envInt(def.IntervalMinutes, "AISTUDIO_COOKIE_KEEPALIVE_INTERVAL_MINUTES"), 1, 1440)
	def.AllowDirectRotate = envBool(def.AllowDirectRotate, "AISTUDIO_COOKIE_KEEPALIVE_ALLOW_DIRECT_ROTATE")
	return def
}

// UpdateCookieKeepalive atomically updates the cookie_keepalive section while
// preserving comments and unrelated YAML content.
func UpdateCookieKeepalive(enabled *bool, intervalMinutes *int, allowDirectRotate *bool, baseRevision *string) (CookieKeepaliveSettings, string, error) {
	if intervalMinutes != nil && (*intervalMinutes < 1 || *intervalMinutes > 1440) {
		return CookieKeepaliveSettings{}, "", fmt.Errorf("续期间隔必须在 1–1440 分钟之间")
	}
	updates := map[string]any{}
	if enabled != nil {
		updates["enabled"] = *enabled
	}
	if intervalMinutes != nil {
		updates["interval_minutes"] = *intervalMinutes
	}
	if allowDirectRotate != nil {
		updates["allow_direct_rotate"] = *allowDirectRotate
	}
	saved, err := editSection("cookie_keepalive", baseRevision, updates, nil)
	if err != nil {
		return CookieKeepaliveSettings{}, "", err
	}
	return saved.CookieKeepalive(), saved.Revision, nil
}

// LoggingSettings reports the effective values and the debug override that produced them.
type LoggingSettings struct {
	Level                string
	DebugEnvActive       bool
	DumpRequests         bool
	DumpToFile           bool
	DumpDir              string
	UpstreamSnapshotKeep int
}

// Logging returns the logging settings block.
func Logging() LoggingSettings {
	return Read().Logging()
}

// Logging resolves logging settings from this snapshot and environment overrides.
func (s Snapshot) Logging() LoggingSettings {
	def := LoggingSettings{Level: "INFO", UpstreamSnapshotKeep: 10}
	if m, ok := s.Document["logging"].(map[string]any); ok {
		if v, ok := m["level"].(string); ok && strings.TrimSpace(v) != "" {
			def.Level = strings.ToUpper(strings.TrimSpace(v))
		}
		def.DumpRequests, _ = m["dump_requests"].(bool)
		def.DumpToFile, _ = m["dump_to_file"].(bool)
		if v, ok := m["dump_dir"].(string); ok {
			def.DumpDir = strings.TrimSpace(v)
		}
		if n, ok := parseConfigInt(m["upstream_snapshot_keep"]); ok {
			def.UpstreamSnapshotKeep = n
		}
	}
	def.DebugEnvActive = envDumpBool(false, "DEBUG", "AISTUDIO_DEBUG")
	if def.DebugEnvActive {
		def.Level = "DEBUG"
		def.DumpRequests = true
	} else {
		def.DumpRequests = envDumpBool(def.DumpRequests, "AISTUDIO_DUMP_REQUESTS")
	}
	def.DumpToFile = envDumpBool(def.DumpToFile, "AISTUDIO_DUMP_FILE", "AISTUDIO_DUMP_TO_FILE")
	if raw := strings.TrimSpace(os.Getenv("AISTUDIO_DUMP_DIR")); raw != "" {
		def.DumpDir = raw
	}
	def.UpstreamSnapshotKeep = clampInt(envInt(def.UpstreamSnapshotKeep, "AISTUDIO_UPSTREAM_SNAPSHOT_KEEP"), 0, 1000)
	return def
}

// UpdateLogging updates the logging block while preserving the rest of the YAML.
func UpdateLogging(level *string, dumpRequests, dumpToFile *bool, dumpDir *string, keep *int) (LoggingSettings, error) {
	if keep != nil && (*keep < 0 || *keep > 1000) {
		return LoggingSettings{}, fmt.Errorf("上游成功快照保留条数必须在 0-1000 之间")
	}
	var normalizedLevel string
	if level != nil {
		normalizedLevel = strings.ToUpper(strings.TrimSpace(*level))
		if normalizedLevel == "WARN" {
			normalizedLevel = "WARNING"
		}
		switch normalizedLevel {
		case "DEBUG", "INFO", "WARNING", "ERROR":
		default:
			return LoggingSettings{}, fmt.Errorf("日志级别无效（仅支持 DEBUG / INFO / WARNING / ERROR）")
		}
	}
	var cleanDumpDir string
	if dumpDir != nil {
		cleanDumpDir = strings.TrimSpace(*dumpDir)
		if cleanDumpDir != "" {
			if err := validateDumpDir(cleanDumpDir); err != nil {
				return LoggingSettings{}, err
			}
		}
	}
	updates := map[string]any{}
	if level != nil {
		updates["level"] = normalizedLevel
	}
	if dumpRequests != nil {
		updates["dump_requests"] = *dumpRequests
	}
	if dumpToFile != nil {
		updates["dump_to_file"] = *dumpToFile
	}
	if dumpDir != nil {
		updates["dump_dir"] = cleanDumpDir
	}
	if keep != nil {
		updates["upstream_snapshot_keep"] = *keep
	}
	saved, err := editSection("logging", nil, updates, nil)
	if err != nil {
		return LoggingSettings{}, err
	}
	return saved.Logging(), nil
}

func validateDumpDir(dir string) error {
	clean := filepath.Clean(dir)
	if clean == "." || clean == "/" || clean == ".." || strings.HasPrefix(clean, ".."+string(filepath.Separator)) {
		return fmt.Errorf("dump_dir 路径不合法")
	}
	if filepath.IsAbs(clean) {
		dataAbs, err1 := filepath.Abs(DataDir())
		dirAbs, err2 := filepath.Abs(clean)
		if err1 != nil || err2 != nil {
			return fmt.Errorf("dump_dir 路径无法解析")
		}
		rel, err := filepath.Rel(dataAbs, dirAbs)
		if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			return fmt.Errorf("dump_dir 必须位于数据目录内或使用相对路径")
		}
	}
	return nil
}

//go:embed defaults.yaml
var defaultYAML []byte

// UsesShippedConfig refuses stale snapshots and any operator edits.
func UsesShippedConfig() bool {
	b, err := os.ReadFile(ConfigFileResolution())
	return err == nil && bytes.Equal(b, defaultYAML)
}

// EnsureConfigFile seeds config.yaml from the embedded template when missing.
func EnsureConfigFile() error {
	writeMu.Lock()
	defer writeMu.Unlock()
	path := ConfigFileResolution()
	if info, err := os.Stat(path); err == nil {
		if info.IsDir() {
			return fmt.Errorf("config path %q is a directory", path)
		}
		return nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return writeYAMLLocked(path, defaultYAML)
}

// WAAServer is a configured signer node.
type WAAServer struct {
	ID        string
	URL       string
	UserAgent string
	Headers   map[string]string
}

func parseWAAServer(m map[string]any) WAAServer {
	out := WAAServer{}
	out.ID, _ = m["id"].(string)
	out.URL, _ = m["url"].(string)
	out.UserAgent, _ = m["user_agent"].(string)
	if headers, ok := m["headers"].(map[string]any); ok {
		out.Headers = map[string]string{}
		for k, v := range headers {
			if s, ok := v.(string); ok {
				out.Headers[k] = s
			}
		}
	}
	return out
}

// ActiveWAAServer returns the configured active signer node, honoring
// AISTUDIO_WAA_SERVER (which may be a configured server ID or a direct URL),
// AISTUDIO_PROOF_SERVER_URL, and AISTUDIO_WAA_URL overrides.
func ActiveWAAServer() WAAServer {
	return Read().ActiveWAAServer()
}

// ActiveWAAServer resolves the configured signer from this snapshot.
func (s Snapshot) ActiveWAAServer() WAAServer {
	waaCfg, _ := s.Document["waa"].(map[string]any)
	active, _ := waaCfg["active_server"].(string)
	servers, _ := waaCfg["servers"].([]any)

	byID := map[string]map[string]any{}
	var first map[string]any
	for _, item := range servers {
		m, ok := item.(map[string]any)
		if !ok {
			continue
		}
		if first == nil {
			first = m
		}
		if id, _ := m["id"].(string); id != "" {
			byID[id] = m
		}
	}

	if override := strings.TrimSpace(env("AISTUDIO_WAA_SERVER", "AISTUDIO_PROOF_SERVER_URL", "AISTUDIO_WAA_URL")); override != "" {
		if m, ok := byID[override]; ok {
			out := parseWAAServer(m)
			if out.URL == "" {
				out.URL = "http://127.0.0.1:8081"
			}
			return out
		}
		if strings.HasPrefix(override, "http://") || strings.HasPrefix(override, "https://") {
			return WAAServer{ID: "env_override", URL: strings.TrimRight(override, "/")}
		}
	}

	chosen := byID[active]
	if chosen == nil {
		chosen = first
	}
	out := WAAServer{ID: "local_spidermonkey", URL: "http://127.0.0.1:8081"}
	if chosen != nil {
		out = parseWAAServer(chosen)
	}
	if out.URL == "" {
		out.URL = "http://127.0.0.1:8081"
	}
	return out
}
