package streaming

import (
	"os"
	"testing"
)

func TestParserEmitsAllChunks(t *testing.T) {
	data, err := os.ReadFile("testdata/test_output.json")
	if err != nil {
		t.Fatal(err)
	}
	body := append([]byte(")]}'\n"), data...)
	p := New(64 << 20)
	count := 0
	for i := 0; i < len(body); i += 7 {
		end := i + 7
		if end > len(body) {
			end = len(body)
		}
		chunks, err := p.Feed(body[i:end])
		if err != nil {
			t.Fatal(err)
		}
		count += len(chunks)
	}
	final, err := p.Finish()
	if err != nil {
		t.Fatal(err)
	}
	count += len(final)
	if count != 10 {
		t.Fatalf("expected 10 chunks, got %d", count)
	}
}

func TestParserWaitsForXSSI(t *testing.T) {
	p := New(1024)
	if chunks, err := p.Feed([]byte(")]}")); err != nil || len(chunks) != 0 {
		t.Fatalf("partial prefix should buffer: %v %v", chunks, err)
	}
	chunks, err := p.Feed([]byte("'\n[[[null,\"hi\"]]]"))
	if err != nil {
		t.Fatal(err)
	}
	if len(chunks) != 1 {
		t.Fatalf("expected 1 chunk, got %d", len(chunks))
	}
}
