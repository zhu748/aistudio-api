package api

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"aistudioapi/internal/logging"
)

// The log stream flushes a ready event before writing the snapshot. Stop
// reading there so either TCP or HTTP/2 flow control stalls the snapshot.
func TestLogStreamShutdownDuringSnapshot(t *testing.T) {
	defer logging.SetLevel(logging.Level())
	logging.SetLevel("INFO")
	defer logging.Clear()
	// Keep the fixture large enough to fill the socket without dumping
	// hundreds of synthetic log lines to the test output.
	logging.WithMeta("INFO", "model", "req_shutdown", "", "", "", map[string]any{
		"fixture": strings.Repeat("snapshot", 128<<10),
	}, "test log stream")
	for _, proto := range []string{"HTTP/1.1", "HTTP/2.0"} {
		t.Run(proto, func(t *testing.T) {
			app, _ := newTestServer(t, "fixture")
			defer app.StartShutdown()
			app.Settings.StreamSendTimeout = 10
			done := make(chan struct{})
			h := app.Handler()
			srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				defer close(done)
				h.ServeHTTP(w, r)
			}))
			if proto == "HTTP/2.0" {
				srv.EnableHTTP2 = true
				srv.StartTLS()
				srv.Client().Transport.(*http.Transport).HTTP2 = &http.HTTP2Config{MaxReceiveBufferPerStream: 65535}
			} else {
				srv.Listener = smallExportSocketListener{srv.Listener}
				srv.Start()
			}
			defer srv.Close()
			client := srv.Client()
			client.Timeout = 4 * time.Second
			req, err := http.NewRequestWithContext(t.Context(), "GET", srv.URL+"/api/logs/stream?request_id=req_shutdown", nil)
			if err != nil {
				t.Fatal(err)
			}
			req.Header.Set("Authorization", "Bearer fixture")
			res, err := client.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			defer res.Body.Close()
			if res.Proto != proto || res.StatusCode != http.StatusOK {
				t.Fatalf("%v %s", res.Proto, res.Status)
			}
			var prefix [512]byte
			if _, err := io.ReadFull(res.Body, prefix[:]); err != nil || !strings.Contains(string(prefix[:]), "event: snapshot\n") {
				t.Fatalf("snapshot not in progress: %v", err)
			}
			start := time.Now()
			app.StartShutdown()
			select {
			case <-done:
				t.Logf("snapshot released in %v", time.Since(start))
			case <-time.After(time.Second):
				t.Fatal("log snapshot still blocked after shutdown")
			}
		})
	}
}
