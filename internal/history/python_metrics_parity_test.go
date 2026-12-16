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
	if row.SuccessRate != 3.12 || row.RetryRate != 3.12 || row.LatencyP50 != 2.67 || row.LastUsed != "1970-01-01T00:00:01.125000+00:00" {
		t.Fatalf("expected Python rounding and a fractional timestamp: %+v", row)
	}
}
