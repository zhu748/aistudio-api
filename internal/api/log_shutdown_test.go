package api

import (
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"aistudioapi/internal/history"
	"aistudioapi/internal/logging"
)

// Stop reading after the response starts, so either TCP or HTTP/2 flow
// control stalls the remainder of the snapshot.
func TestManagementShutdownDuringSnapshot(t *testing.T) {
	defer logging.SetLevel(logging.Level())
	logging.SetLevel("INFO")
	defer logging.Clear()
	// Keep the fixture large enough to fill the socket without dumping
	// hundreds of synthetic log lines to the test output.
	logging.WithMeta("INFO", "model", "req_shutdown", "", "", "", map[string]any{
		"fixture": strings.Repeat("snapshot", 128<<10),
	}, "test log stream")
	for _, tc := range []struct {
		name, path, prefix string
	}{
		{"stream", "/api/logs/stream?request_id=req_shutdown", "event: snapshot\n"},
		{"stream-request-cancel", "/api/logs/stream?request_id=req_shutdown", "event: snapshot\n"},
		{"ring", "/api/logs?request_id=req_shutdown", `"logs":[`},
		{"archive", "/api/logs/history?request_id=req_shutdown&items_only=true", `"items":[`},
		{"detail", "/api/requests/req_shutdown", "req_shutdown"},
		{"stats", "/stats", `"models":{`},
		{"page", "/api/requests?page_size=4", `"items":[`},
	} {
		for _, proto := range []string{"HTTP/1.1", "HTTP/2.0"} {
			t.Run(tc.name+"/"+proto, func(t *testing.T) {
				app, _ := newTestServer(t, "fixture")
				defer app.StartShutdown()
				app.Settings.StreamSendTimeout = 10
				if tc.name == "stats" {
					app.Stats.Record("fixture", "success", nil, strings.Repeat("x", 1<<20))
				}
				if tc.name == "detail" {
					app.History.Finish(history.Record{
						RequestID: "req_shutdown", StartedAt: float64(time.Now().Unix()),
						Result: "success", ClientBody: strings.Repeat("fixture ", 128<<10),
					})
				}
				if tc.name == "page" {
					for _, id := range []string{"req_1", "req_2", "req_3", "req_4"} {
						app.History.Finish(history.Record{
							RequestID: id, StartedAt: float64(time.Now().Unix()),
							Result: "success", ClientBody: strings.Repeat("fixture ", 32<<10),
						})
					}
				}
				done := make(chan struct{})
				h := app.Handler()
				srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					defer close(done)
					h.ServeHTTP(w, r)
				}))
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				srv.Config.BaseContext = func(net.Listener) context.Context { return ctx }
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
				req, err := http.NewRequestWithContext(t.Context(), "GET", srv.URL+tc.path, nil)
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
				if _, err := io.ReadFull(res.Body, prefix[:]); err != nil || !strings.Contains(string(prefix[:]), tc.prefix) {
					t.Fatalf("snapshot not in progress: %v", err)
				}
				start := time.Now()
				if tc.name == "stream-request-cancel" {
					cancel() // Cancel the request context without closing its socket.
				} else {
					app.StartShutdown()
				}
				select {
				case <-done:
					t.Logf("snapshot released in %v", time.Since(start))
				case <-time.After(time.Second):
					t.Fatal("snapshot still blocked after cancellation")
				}
			})
		}
	}
}
