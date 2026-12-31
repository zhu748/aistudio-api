package memorybudget

import (
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"testing"
)

func writeCgroupFile(t *testing.T, path, value string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(value), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestDetectMBHonorsEnvOverride(t *testing.T) {
	t.Setenv("AISTUDIO_MEMORY_BUDGET_MB", "384")
	if got := DetectMB(); got != 384 {
		t.Fatalf("DetectMB() = %d, want 384", got)
	}
}

func TestDetectCgroupV2WalksAncestors(t *testing.T) {
	root := t.TempDir()
	// Parent slice has 512 MiB limit, child has "max" (unlimited) + 128 MiB current usage.
	child := filepath.Join(root, "kubepods", "pod123")
	if err := os.MkdirAll(child, 0o755); err != nil {
		t.Fatal(err)
	}
	writeCgroupFile(t, filepath.Join(root, "kubepods", "memory.max"), "536870912\n")
	writeCgroupFile(t, filepath.Join(child, "memory.max"), "max\n")
	writeCgroupFile(t, filepath.Join(child, "memory.current"), "134217728\n")
	procCgroup := filepath.Join(root, "proc_cgroup")
	writeCgroupFile(t, procCgroup, "0::/kubepods/pod123\n")
	got := detectCgroupFrom(procCgroup, root)
	if !got.HasLimit || got.LimitMB != 512 {
		t.Fatalf("expected ancestor limit 512 MiB, got %+v", got)
	}
	if !got.HasCur || got.CurrentMB != 128 {
		t.Fatalf("expected current 128 MiB, got %+v", got)
	}
	writeCgroupFile(t, filepath.Join(root, "memory.max"), "1048575")
	if got := detectCgroupFrom(procCgroup, root); !got.HasLimit || got.LimitMB != 1 {
		t.Fatalf("sub-MiB root must win over the parent: %+v", got)
	}
}

func TestDetectCgroupV1HierarchicalAndSubMiBFloor(t *testing.T) {
	root := t.TempDir()
	memDir := filepath.Join(root, "memory", "docker", "cid")
	if err := os.MkdirAll(memDir, 0o755); err != nil {
		t.Fatal(err)
	}
	// Huge unlimited limit_in_bytes, but tight hierarchical_memory_limit (512 KiB -> floor 1 MiB).
	writeCgroupFile(t, filepath.Join(memDir, "memory.limit_in_bytes"), "9223372036854771712\n")
	writeCgroupFile(t, filepath.Join(memDir, "memory.stat"), "cache 1024\nhierarchical_memory_limit 524288\n")
	writeCgroupFile(t, filepath.Join(memDir, "memory.usage_in_bytes"), "2097152\n")
	procCgroup := filepath.Join(root, "proc_cgroup")
	writeCgroupFile(t, procCgroup, "4:memory:/docker/cid\n")
	got := detectCgroupFrom(procCgroup, root)
	if !got.HasLimit || got.LimitMB != 1 {
		t.Fatalf("expected sub-MiB hierarchical limit floored to 1 MiB, got %+v", got)
	}
	if !got.HasCur || got.CurrentMB != 2 {
		t.Fatalf("expected current 2 MiB, got %+v", got)
	}
	// A known v2 usage of zero still prevents falling through to v1.
	writeCgroupFile(t, filepath.Join(root, "memory.current"), "0")
	if got := detectCgroupFrom(procCgroup, root); got != (CgroupMemory{HasCur: true}) {
		t.Fatalf("mixed v2 usage and v1 limit: %+v", got)
	}
}

func TestAncestorDirsDistinguishesDotPrefixFromTraversal(t *testing.T) {
	root := filepath.Join(t.TempDir(), "cgroup")
	got := ancestorDirs(root, "/..slice/nested")
	want := []string{filepath.Join(root, "..slice", "nested"), filepath.Join(root, "..slice"), root}
	if !slices.Equal(got, want) {
		t.Fatalf("valid cgroup: got %v, want %v", got, want)
	}
	if got := ancestorDirs(root, "/../other/nested"); !slices.Equal(got, []string{root}) {
		t.Fatalf("outside root: got %v, want [%v]", got, root)
	}
}

func TestZeroByteCgroupLimitsAreFinite(t *testing.T) {
	for _, tc := range []struct {
		file, contents string
		v1             bool
	}{
		{"memory.max", "0", false},
		{"memory.limit_in_bytes", "0", true},
		{"memory.stat", "hierarchical_memory_limit 0\n", true},
	} {
		t.Run(tc.file, func(t *testing.T) {
			root := t.TempDir()
			writeCgroupFile(t, filepath.Join(root, tc.file), tc.contents)
			if got := readHierarchy(root, "", tc.v1); !got.HasLimit || got.LimitMB != 1 {
				t.Fatalf("zero byte limit must use the sub-MiB floor: %+v", got)
			}
		})
	}
}

func TestV2LargeNumericLimitIsNotV1UnlimitedSentinel(t *testing.T) {
	root := t.TempDir()
	writeCgroupFile(t, filepath.Join(root, "memory.max"), "35184372088832\n")
	got := detectCgroupFrom(filepath.Join(root, "missing-proc-cgroup"), root)
	if !got.HasLimit || got.LimitMB != 32<<20 {
		t.Fatalf("32 TiB numeric v2 limit treated as unlimited: %+v", got)
	}
}

func TestDetectCgroupPreservesPathSpaces(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows normalizes trailing spaces in directory names")
	}
	root := t.TempDir()
	for group, limit := range map[string]string{"build": "1048576", "build ": "2097152"} {
		dir := filepath.Join(root, group)
		if err := os.Mkdir(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		writeCgroupFile(t, filepath.Join(dir, "memory.max"), limit)
	}
	proc := filepath.Join(root, "proc_cgroup")
	writeCgroupFile(t, proc, "0::/build \n")
	if got := detectCgroupFrom(proc, root); !got.HasLimit || got.LimitMB != 2 {
		t.Fatalf("budget from wrong cgroup: %+v", got)
	}
}
