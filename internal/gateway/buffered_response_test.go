package gateway

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"aistudioapi/internal/domain"
	"aistudioapi/internal/transport"
	"aistudioapi/internal/wire"
)

func TestBufferedErrorPriority(t *testing.T) {
	var c Client
	for _, tc := range []struct {
		body, contentType string
		kind              domain.Kind
		message           string
	}{
		{"<HtMl>ServiceLogin", "text/html", domain.KindSessionExpired, "登录"},
		{strings.Repeat(" ", 128) + "<!DoCtYpE hTmL>" + strings.Repeat("界", 60), "", domain.KindTransport, "HTML"},
		{`[null,[3,"invalid"]]`, "Application/XHTML+XML", domain.KindTransport, "HTML"},
		{`[null,[3,"invalid"]] \ud800`, "", domain.KindRequest, "invalid"},
		{"[[\"\xff\\ud800\"]]", "", domain.KindTransport, "surrogate"},
		{"[[\"\xff\"]]", "", domain.KindTransport, "UTF-8"},
	} {
		resp := &transport.Response{Status: 200, Header: http.Header{"Content-Type": {tc.contentType}}, Body: []byte(tc.body)}
		_, err := c.parseBufferedResponse(resp)
		if got := domain.AsError(err); got == nil || got.Kind != tc.kind || !strings.Contains(got.Message, tc.message) {
			t.Errorf("body %q, type %q: %v", tc.body, tc.contentType, err)
		}
	}
}

func BenchmarkBufferedResponse(b *testing.B) {
	for _, tc := range []struct{ name, text string }{
		{"short", "Hello world"},
		{"ascii-64k", strings.Repeat("ABCdefgh", 8192)},
		{"ascii-1m", strings.Repeat("ABCdefgh", 131072)},
		{"utf8-1m", strings.Repeat("文字A!", 131072)},
		{"sparse-escapes", strings.Repeat("\n"+strings.Repeat("a", 1022), 1024)},
		{"dense-escapes", strings.Repeat("a\\\n\"\t", 1<<17)},
	} {
		b.Run(tc.name, func(b *testing.B) {
			candidate := make([]any, wire.CandFinishReason+1)
			candidate[wire.CandContent] = (&wire.Content{Role: "model", Parts: []*wire.Part{{Text: &tc.text}}}).ToWire()
			candidate[wire.CandFinishReason] = wire.FinishStop
			row := make([]any, wire.ChunkResponseID+1)
			row[wire.ChunkCandidates] = []any{candidate}
			raw, err := json.Marshal([]any{[]any{row}})
			if err != nil {
				b.Fatal(err)
			}
			resp := &transport.Response{Status: 200, Header: http.Header{"Content-Type": {"application/json"}}, Body: raw}
			var c Client
			b.SetBytes(int64(len(raw)))
			b.ReportAllocs()
			for b.Loop() {
				out, err := c.parseBufferedResponse(resp)
				if err != nil || len(out.Candidates) != 1 || out.Candidates[0].Text != tc.text {
					b.Fatal("buffered response mismatch")
				}
			}
		})
	}
}
