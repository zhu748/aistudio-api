package api

import (
	"bytes"
	"testing"
)

func BenchmarkResumeSSEBatch(b *testing.B) {
	const records = 4000
	data := bytes.Repeat([]byte("data: streaming response\n\n"), records)
	reg := newResumeRegistry()
	b.SetBytes(int64(len(data)))
	b.ReportAllocs()
	for b.Loop() {
		run := resumeRun{}
		if !run.recordSSELocked(reg, data) || len(run.records) != records {
			b.Fatal("journal failed to store all records")
		}
		reg.reserve(run.owner, -run.bytes)
	}
}
