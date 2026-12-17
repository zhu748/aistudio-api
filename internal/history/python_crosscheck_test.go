package history

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"testing"
)

// Optional cross-language check. Point AISTUDIO_PYTHON_BASELINE at a trusted
// checkout of the Python branch; python3 must have its config dependencies.
// Ordinary Go CI remains offline and does not require that checkout or Python.
func TestOriginalPythonHistoryMigration(t *testing.T) {
	baseline := os.Getenv("AISTUDIO_PYTHON_BASELINE")
	if baseline == "" {
		t.Skip("set AISTUDIO_PYTHON_BASELINE to compare against the original Python writer")
	}
	src, err := filepath.Abs(filepath.Join(baseline, "src"))
	if err != nil {
		t.Fatal(err)
	}
	temp := t.TempDir()
	const script = `
import json, sys, time
from pathlib import Path
sys.path.insert(0,sys.argv[1])
from aistudio_api.infrastructure.request_history import RequestHistory
from aistudio_api.infrastructure.request_context import RequestContext, request_snapshot
history = RequestHistory(Path(sys.argv[2]) / "requests.sqlite3")
now = int(time.time())
try:
    for i, duration in enumerate((.17, 10.01, 12.79, 1026.05)):
        ctx = RequestContext(request_id=f"req_actual_{i}", category="model", protocol="gemini",
                             method="POST", path="/fixture", model="models/example", result="success")
        record = request_snapshot(ctx)
        record.update(started_at=now-i+.125, elapsed_ms=duration,
                      attempts=[{"status_code":200,"elapsed_ms":duration/2}],
                      events=[{"stage":"done","message":"fixture","elapsed_ms":duration}],
                      usage={"total_tokens":i})
        history.insert(record)
    print(json.dumps({"items":history.query()["items"],"now":now,
                      "totals":history.metrics(since=now-20,until=now+20)["totals"]}))
finally:
    history.close()
`
	cmd := exec.CommandContext(t.Context(), "python3", "-I", "-B", "-c", script, src, temp)
	cmd.Dir = temp
	cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + temp, "PYTHON_DOTENV_DISABLED=1", "AISTUDIO_DATA_DIR=" + temp}
	data, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("Python baseline writer: %v: %s", err, data)
	}
	var python struct {
		Items  []map[string]any `json:"items"`
		Now    float64          `json:"now"`
		Totals map[string]any   `json:"totals"`
	}
	if err := json.Unmarshal(data, &python); err != nil {
		t.Fatalf("Python output: %v", err)
	}
	store := New(filepath.Join(temp, "requests.sqlite3"), true, 7, 100)
	defer store.Close()
	items, total, err := store.QueryPage(t.Context(), 1, 50, QueryFilters{})
	if err != nil || total != 4 || len(items) != 4 || len(python.Items) != 4 {
		t.Fatalf("Go migration: %d of %d: %v", len(items), total, err)
	}
	object := func(value any) map[string]any {
		t.Helper()
		data, err := json.Marshal(value)
		if err != nil {
			t.Fatal(err)
		}
		var out map[string]any
		if err := json.Unmarshal(data, &out); err != nil {
			t.Fatal(err)
		}
		return out
	}
	for i, item := range items {
		goItem := object(item)
		for _, key := range []string{"request_id", "started_at", "elapsed_ms", "usage", "result", "model", "attempts", "events", "protocol"} {
			if !reflect.DeepEqual(goItem[key], python.Items[i][key]) {
				t.Fatalf("row %d field %s: Go %v, Python %v", i, key, goItem[key], python.Items[i][key])
			}
		}
	}
	report, err := store.scanMetrics(t.Context(), python.Now-20, python.Now+20, "", "")
	if err != nil {
		t.Fatal(err)
	}
	if got := object(report.Totals); !reflect.DeepEqual(got, python.Totals) {
		t.Fatalf("totals: Go %+v, Python %+v", got, python.Totals)
	}
}
