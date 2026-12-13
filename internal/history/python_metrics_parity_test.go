package history

import (
	"testing"
)

func TestMetricDisplayRoundingAndTimestampsMatchPython(t *testing.T) {
	g := newMetricsGroup()
	g.requests = 32
	g.success = 1
	g.retried = 1
	g.latency = g.latency.append(2.675)
	g.lastUsed = 1.125
	row := g.export(nil)
	if row["success_rate"] != 3.12 || row["retry_rate"] != 3.12 || row["latency_p50_ms"] != 2.67 || row["last_used"] != "1970-01-01T00:00:01.125000+00:00" {
		t.Fatalf("expected Python rounding and a fractional timestamp: %+v", row)
	}
}
