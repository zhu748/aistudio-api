package logging

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestUpgradeReadsPythonAndGoArchivesInTimestampOrder(t *testing.T) {
	dir := t.TempDir()
	// Python QueueHandlers and Go writers can both persist timestamps out of
	// order. Ties are resolved by file/byte position, not map iteration.
	for name, rows := range map[string][]int{"runtime.jsonl.1": {10, 40}, "runtime.jsonl": {30}, archiveFileName: {20, 40}} {
		var data string
		for i, stamp := range rows {
			data += fmt.Sprintf("{\"level\":\"INFO\",\"category\":\"model\",\"ts_ms\":%d,\"message\":\"%s:%d\"}\n", stamp, name, i)
		}
		if err := os.WriteFile(filepath.Join(dir, name), []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
	}
	if err := StartArchive(dir); err != nil {
		t.Fatal(err)
	}
	defer StopArchive()
	for _, tc := range []struct {
		order  string
		page   int
		first  string
		second string
	}{{"asc", 1, "runtime.jsonl.1:0", "logs.jsonl:0"}, {"asc", 2, "runtime.jsonl:0", "runtime.jsonl.1:1"}, {"desc", 1, "logs.jsonl:1", "runtime.jsonl.1:1"}, {"desc", 2, "runtime.jsonl:0", "logs.jsonl:0"}} {
		result, err := QueryArchivePageWithPositions(t.Context(), "INFO", "", tc.order, "model", "", "", "", tc.page, 2, false)
		if err != nil || result.Total != 5 || len(result.Entries) != 2 || result.Entries[0].Message != tc.first || result.Entries[1].Message != tc.second {
			t.Fatalf("%s page %d = %+v, total %d: %v", tc.order, tc.page, result.Entries, result.Total, err)
		}
	}
}

func TestFreshUpgradeKeepsPythonRotationFamily(t *testing.T) {
	dir := t.TempDir()
	old := filepath.Join(dir, pythonArchiveName)
	if err := os.WriteFile(old, []byte("{\"level\":\"INFO\",\"message\":\"before upgrade\"}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := StartArchive(dir); err != nil {
		t.Fatal(err)
	}
	defer StopArchive()
	std.archiveMu.Lock()
	std.rotateArchiveLocked()
	std.archiveMu.Unlock()
	data, err := os.ReadFile(old + ".1")
	if err != nil || !strings.Contains(string(data), "before upgrade") {
		t.Fatalf("legacy archive did not rotate: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, archiveFileName)); !os.IsNotExist(err) {
		t.Fatal("created a second archive family on a fresh Python upgrade")
	}
}
