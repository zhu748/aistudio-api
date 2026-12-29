package upstreamdump

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"
)

func BenchmarkSnapshotInventory(b *testing.B) {
	dir := useSnapshotDir(b)
	const errors, successes = 1800, 10
	payload := []byte("{}\n")
	for i := range errors + successes {
		suffix := ".upstream.json"
		if i >= errors {
			suffix = ".upstream.ok.json"
		}
		if err := os.WriteFile(filepath.Join(dir, fmt.Sprintf("req_%04d%s", i, suffix)), payload, 0o600); err != nil {
			b.Fatal(err)
		}
	}
	b.Run("retain_under_cap", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			pruneSnapshots(dir, successes, 2000, 7, maxTotalBytes)
		}
	})
	b.Run("stats", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			stats, err := Stats(context.Background())
			if err != nil || stats != (Inventory{Success: successes, Errors: errors, Bytes: int64((successes + errors) * len(payload))}) {
				b.Fatalf("unexpected inventory: %v, %v", stats, err)
			}
		}
	})
	b.Run("save_parallel", func(b *testing.B) {
		exchange := Exchange{RequestID: "req_0000", URL: "https://example.test/GenerateContent", Status: 500, Body: "[]"}
		b.ReportAllocs()
		b.RunParallel(func(pb *testing.PB) {
			for pb.Next() {
				if path := Save(exchange, successes); path == "" {
					b.Error("snapshot was not saved")
				}
			}
		})
	})

}

func BenchmarkValidateRequestID(b *testing.B) {
	for _, tc := range []struct {
		name, id string
		want     bool
	}{
		{"valid", "req_01HR8MRQSYQJ5P6EJ85Z2DNC0F", true},
		{"invalid", "invalid/path", false},
	} {
		b.Run(tc.name, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				if IsValidRequestID(tc.id) != tc.want {
					b.Fatal("changed request ID validity")
				}
			}
		})
	}
}
