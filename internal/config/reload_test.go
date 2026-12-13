package config

import (
	"os"
	"sync"
	"testing"
)

// A cold burst must share a single immutable parse, including the editor's
// rejected-file receipt when an external config change is malformed.
func TestConcurrentReloadSharesFileGeneration(t *testing.T) {
	path := withTempConfig(t, string(defaultYAML))
	burst := func() Snapshot {
		t.Helper()
		var snapshots [24]Snapshot
		var wg sync.WaitGroup
		start := make(chan struct{})
		for i := range snapshots {
			wg.Go(func() {
				<-start
				snapshots[i] = Read()
			})
		}
		close(start)
		wg.Wait()
		for _, s := range snapshots {
			if s.source == nil || s.source != snapshots[0].source {
				t.Fatal("concurrent readers decoded the same generation more than once")
			}
		}
		return snapshots[0]
	}
	initial := burst()
	if initial.ReconnectRevision() == "" {
		t.Fatal("missing initial receipt")
	}
	bad := initial.Raw + "\nnew: [\n"
	if err := os.WriteFile(path, []byte(bad), 0o600); err != nil {
		t.Fatal(err)
	}
	rejected := burst()
	if raw, rev := rejected.EditorYAML(); raw != bad || rev != yamlRevision([]byte(bad)) ||
		rejected.Revision != initial.Revision || rejected.ReconnectRevision() != "" {
		t.Fatal("rejected file changed live settings or lost its repair receipt")
	}
	if err := WriteYAML("setting: repaired\n"); err != nil {
		t.Fatal(err)
	}
	if fresh := burst(); fresh.Document["setting"] != "repaired" || fresh.Revision == initial.Revision {
		t.Fatal("the new generation was not published")
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if Read().Revision != "" || initial.ReconnectRevision() == "" {
		t.Fatal("deletion kept stale settings or mutated a previous snapshot")
	}
}

func BenchmarkConcurrentConfigReload(b *testing.B) {
	b.Setenv("AISTUDIO_CONFIG_FILE", "defaults.yaml")
	b.Cleanup(Invalidate)
	if Read().Revision == "" {
		b.Fatal("expected a readable configuration")
	}
	b.ReportAllocs()
	for b.Loop() {
		Invalidate()
		var wg sync.WaitGroup
		for range 16 {
			wg.Go(func() { _ = Read() })
		}
		wg.Wait()
	}
}
