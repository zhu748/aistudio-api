package history

import (
	"testing"
)

func TestMetricDisplayRoundingAndTimestampsMatchPython(t *testing.T) {
	g := newMetricsGroup()
	for range 31 {
		g.add(metricsSample{result: "error"})
	}
	g.add(metricsSample{result: "success", attempts: 2, elapsed: 2.675, hasElapsed: true, startedAt: 1.125})
	row := g.export(nil)
	if row.SuccessRate != 3.12 || row.RetryRate != 3.12 || row.LatencyP50 != 2.67 || row.LastUsed != "1970-01-01T00:00:01.125000+00:00" {
		t.Fatalf("expected Python rounding and a fractional timestamp: %+v", row)
	}
}
