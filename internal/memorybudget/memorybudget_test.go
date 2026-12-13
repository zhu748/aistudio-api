package memorybudget

import (
	"os"
	"path/filepath"
	"slices"
	"testing"
)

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
	if err := os.WriteFile(filepath.Join(root, "kubepods", "memory.max"), []byte("536870912\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(child, "memory.max"), []byte("max\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(child, "memory.current"), []byte("134217728\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	procCgroup := filepath.Join(root, "proc_cgroup")
	if err := os.WriteFile(procCgroup, []byte("0::/kubepods/pod123\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	got := detectCgroupFrom(procCgroup, root)
	if !got.HasLimit || got.LimitMB != 512 {
		t.Fatalf("expected ancestor limit 512 MiB, got %+v", got)
	}
	if !got.HasCur || got.CurrentMB != 128 {
		t.Fatalf("expected current 128 MiB, got %+v", got)
	}
}

func TestDetectCgroupV1HierarchicalAndSubMiBFloor(t *testing.T) {
	root := t.TempDir()
	memDir := filepath.Join(root, "memory", "docker", "cid")
	if err := os.MkdirAll(memDir, 0o755); err != nil {
		t.Fatal(err)
	}
	// Huge unlimited limit_in_bytes, but tight hierarchical_memory_limit (512 KiB -> floor 1 MiB).
	if err := os.WriteFile(filepath.Join(memDir, "memory.limit_in_bytes"), []byte("9223372036854771712\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(memDir, "memory.stat"), []byte("cache 1024\nhierarchical_memory_limit 524288\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(memDir, "memory.usage_in_bytes"), []byte("2097152\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	procCgroup := filepath.Join(root, "proc_cgroup")
	if err := os.WriteFile(procCgroup, []byte("4:memory:/docker/cid\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	got := detectCgroupFrom(procCgroup, root)
	if !got.HasLimit || got.LimitMB != 1 {
		t.Fatalf("expected sub-MiB hierarchical limit floored to 1 MiB, got %+v", got)
	}
	if !got.HasCur || got.CurrentMB != 2 {
		t.Fatalf("expected current 2 MiB, got %+v", got)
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
