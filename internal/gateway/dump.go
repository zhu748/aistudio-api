package gateway

import (
	"context"
	"net/http"
	"path/filepath"
	"sync"

	"aistudioapi/internal/config"
	"aistudioapi/internal/logging"
	"aistudioapi/internal/requestmemory"
	"aistudioapi/internal/transport"
	"aistudioapi/internal/upstreamdump"
)

// A single worker preserves attempt order without blocking generation on disk
// I/O. At most four jobs, including the running job, can retain a snapshot.
var exchangeWrites = struct {
	once  sync.Once
	jobs  chan func()
	slots chan struct{}
}{
	jobs: make(chan func(), 16), slots: make(chan struct{}, 4),
}

func startExchangeWriter() {
	exchangeWrites.once.Do(func() {
		go func() {
			for job := range exchangeWrites.jobs {
				func() {
					defer func() {
						if r := recover(); r != nil {
							logging.Error("upstream-dump", "snapshot writer recovered panic: %v", r)
						}
					}()
					job()
				}()
			}
		}()
	})
}

// FlushExchangeSnapshots waits for previously queued snapshots.
func FlushExchangeSnapshots(ctx context.Context) error {
	startExchangeWriter()
	saved := make(chan struct{})
	select {
	case exchangeWrites.jobs <- func() { close(saved) }:
	case <-ctx.Done():
		return ctx.Err()
	}
	select {
	case <-saved:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

type responseCapture struct {
	data        []byte
	total       int64
	limit       int
	complete    bool
	extended    bool
	reason      string
	keep        int
	logSummary  bool
	reservation *requestmemory.Request
}

func (c *Client) newResponseCapture() *responseCapture {
	settings := config.Logging()
	capture := &responseCapture{
		limit: upstreamdump.SampleBytes, keep: settings.UpstreamSnapshotKeep,
		logSummary: settings.DumpRequests, reservation: requestmemory.NewRequest(c.captureBudget),
	}
	if c.Settings != nil && (settings.DumpToFile || c.Settings.DumpToFile) && c.Settings.UpstreamCaptureMaxBytes > 0 {
		capture.extended = true
		capture.limit = c.Settings.UpstreamCaptureMaxBytes
	}
	return capture
}

// add copies a borrowed stream-read buffer.
func (capture *responseCapture) add(data []byte) {
	capture.data = append(capture.data, data[:capture.retain(len(data))]...)
}

// takeBuffered transfers a body no other caller will use. Do not retain an
// oversized or truncated backing array; only the admitted bytes are budgeted.
func (capture *responseCapture) takeBuffered(data []byte) {
	n := capture.retain(len(data))
	if len(capture.data) == 0 && n == len(data) && cap(data) <= max(n, upstreamdump.SampleBytes) {
		capture.data = data
		return
	}
	capture.data = append(capture.data, data[:n]...)
}

// retain accounts for the response and returns the number of admitted bytes.
func (capture *responseCapture) retain(size int) int {
	capture.total += int64(size)
	limit := capture.limit
	if capture.extended {
		// The classification sample remains available even under capture pressure.
		limit = max(limit, upstreamdump.SampleBytes)
	}
	n := min(size, max(0, limit-len(capture.data)))
	if retained := len(capture.data) + n - upstreamdump.SampleBytes; retained > 0 {
		if err := capture.reservation.ReserveResponse(retained); err != nil {
			capture.reason = "capture_memory_limit"
			n = min(n, max(0, upstreamdump.SampleBytes-len(capture.data)))
			capture.limit = len(capture.data) + n
		}
	}
	if capture.reason == "" && capture.extended && capture.total > int64(capture.limit) {
		capture.reason = "capture_size_limit"
	}
	return n
}

func (capture *responseCapture) sample() []byte {
	return capture.data[:min(len(capture.data), upstreamdump.SampleBytes)]
}

func (c *Client) saveExchange(prepared *Prepared, status int, header http.Header, capture *responseCapture, sentHeaders [][2]string, httpVersion string, elapsedMs float64, failed bool) {
	if prepared == nil {
		capture.reservation.Close()
		return
	}
	if capture.logSummary {
		logging.WithContext("INFO", "upstream-dump", prepared.requestID, prepared.model, accountIDFromAuthFile(prepared.AuthFile),
			"upstream status=%d failed=%t request_bytes=%d response_bytes_read=%d", status, failed, len(prepared.Body), capture.total)
	}
	if upstreamdump.Dir() == "" || !upstreamdump.ShouldSave(prepared.URL, status, failed, capture.keep) {
		capture.reservation.Close()
		return
	}
	select {
	case exchangeWrites.slots <- struct{}{}:
	default:
		capture.reservation.Close()
		return
	}
	startExchangeWriter()
	body := ""
	if len(prepared.Body) <= upstreamdump.WireBodyLimit {
		body = string(prepared.Body)
	}
	modelExchange := ""
	if prepared.requestID != "" && prepared.attempt > 0 {
		modelExchange = upstreamdump.ModelExchangeID(prepared.requestID, prepared.attempt)
	}
	sample := capture.sample()
	bodyCapture := []byte(nil)
	if capture.extended && capture.limit > 0 {
		bodyCapture = capture.data[:min(len(capture.data), capture.limit)]
	}
	ex := upstreamdump.Exchange{
		URL: prepared.URL, Method: http.MethodPost, WireHeaders: sentHeaders,
		Body: body, BodyBytes: len(prepared.Body), Status: status, Failed: failed,
		ResponseHeaders: transport.SnapshotHeaders(header), ResponseSample: sample, ResponseBytes: capture.total,
		CapturedBody: bodyCapture, BodyComplete: capture.complete && int64(len(bodyCapture)) == capture.total,
		CaptureReason: capture.reason, HTTPVersion: httpVersion, ElapsedMs: elapsedMs,
		Epoch:    upstreamdump.CaptureEpoch(!failed && status >= 200 && status < 300),
		ProxyURL: prepared.Proxy, ModelExchange: modelExchange, RequestID: prepared.requestID,
		Model: prepared.model, AccountID: accountIDFromAuthFile(prepared.AuthFile),
	}
	exchangeWrites.jobs <- func() {
		defer func() {
			capture.reservation.Close()
			<-exchangeWrites.slots
		}()
		upstreamdump.Save(ex, capture.keep)
	}
}

// ConfigureDumpDir binds the upstream snapshot directory, honoring explicit dump_dir when provided.
func ConfigureDumpDir(dataDir string, dumpDir ...string) {
	target := ""
	if len(dumpDir) > 0 {
		target = dumpDir[0]
	}
	if target == "" && dataDir != "" {
		target = filepath.Join(dataDir, "dump")
	}
	// Rebinding the same directory would invalidate pending snapshot writes.
	if upstreamdump.Dir() != target {
		upstreamdump.SetDir(target)
	}
}

func accountIDFromAuthFile(authFile string) string {
	if authFile == "" {
		return ""
	}
	return filepath.Base(filepath.Dir(authFile))
}
