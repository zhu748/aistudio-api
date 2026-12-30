// Package memorybudget detects the container memory budget from cgroup
// limits or the AISTUDIO_MEMORY_BUDGET_MB override.
package memorybudget

import (
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

const maxReasonableBytes int64 = 1 << 45 // 32 TiB sentinel ceiling for "unlimited" cgroups

// CgroupMemory holds detected cgroup memory usage and limit in MiB.
type CgroupMemory struct {
	CurrentMB int
	HasCur    bool
	LimitMB   int // zero when no finite limit was found
	HasLimit  bool
}

// DetectMB returns the container memory budget in MB, or 0 when unlimited or
// undetectable. An explicit AISTUDIO_MEMORY_BUDGET_MB wins over cgroup reads.
func DetectMB() int {
	if mb := OverrideMB(); mb > 0 {
		return mb
	}
	return DetectCgroup().LimitMB
}

// OverrideMB returns the explicit positive budget or zero, without probing cgroups.
func OverrideMB() int {
	if value, err := strconv.Atoi(strings.TrimSpace(os.Getenv("AISTUDIO_MEMORY_BUDGET_MB"))); err == nil && value > 0 {
		return value
	}
	return 0
}

// DetectCgroup inspects /proc/self/cgroup and root cgroup v2/v1 files to
// report the tightest ancestor memory limit and current usage in MiB.
func DetectCgroup() CgroupMemory {
	return detectCgroupFrom("/proc/self/cgroup", "/sys/fs/cgroup")
}

func detectCgroupFrom(procCgroupPath, cgroupRoot string) CgroupMemory {
	v2Rel, v1Rel := parseProcCgroup(procCgroupPath)
	v2 := readHierarchy(cgroupRoot, v2Rel, false)
	if v2.HasCur || v2.HasLimit {
		return v2
	}
	return readHierarchy(filepath.Join(cgroupRoot, "memory"), v1Rel, true)
}

func readHierarchy(root, rel string, v1 bool) CgroupMemory {
	usageFile, limitFile := "memory.current", "memory.max"
	if v1 {
		usageFile, limitFile = "memory.usage_in_bytes", "memory.limit_in_bytes"
	}
	dirs := ancestorDirs(root, rel) // always includes at least the root
	cur, ok := readNonnegativeBytes(filepath.Join(dirs[0], usageFile))
	out := CgroupMemory{CurrentMB: bytesToMB(cur), HasCur: ok}

	// Only v1 encodes "unlimited" as a large numeric sentinel; v2 uses "max".
	consider := func(n int64, ok bool) {
		if ok && (!v1 || n < maxReasonableBytes) {
			mb := max(1, bytesToMB(n))
			if !out.HasLimit || mb < out.LimitMB {
				out.LimitMB, out.HasLimit = mb, true
			}
		}
	}
	if v1 {
		consider(readHierarchicalLimit(filepath.Join(dirs[0], "memory.stat")))
	}
	for _, dir := range dirs {
		consider(readNonnegativeBytes(filepath.Join(dir, limitFile)))
	}
	return out
}

func parseProcCgroup(path string) (v2Rel string, v1Rel string) {
	data, err := os.ReadFile(path)
	if err != nil {
		return "", ""
	}
	for line := range strings.SplitSeq(string(data), "\n") {
		parts := strings.SplitN(strings.TrimSpace(line), ":", 3)
		if len(parts) != 3 {
			continue
		}
		id, controllers, rel := parts[0], parts[1], parts[2]
		if id == "0" && controllers == "" {
			v2Rel = rel
			continue
		}
		for ctrl := range strings.SplitSeq(controllers, ",") {
			if ctrl == "memory" {
				v1Rel = rel
				break
			}
		}
	}
	return v2Rel, v1Rel
}

func ancestorDirs(root, rel string) []string {
	cleanRoot := filepath.Clean(root)
	trimmed := strings.TrimPrefix(strings.TrimSpace(rel), "/")
	if trimmed == "" {
		return []string{cleanRoot}
	}
	cur := filepath.Join(cleanRoot, filepath.FromSlash(trimmed))
	// Reject path traversal outside root.
	if r, err := filepath.Rel(cleanRoot, cur); err != nil || r == ".." || strings.HasPrefix(r, ".."+string(filepath.Separator)) {
		return []string{cleanRoot}
	}
	var dirs []string
	for {
		dirs = append(dirs, cur)
		if cur == cleanRoot {
			break
		}
		cur = filepath.Dir(cur)
	}
	return dirs
}

func readNonnegativeBytes(path string) (int64, bool) {
	data, err := os.ReadFile(path)
	if err != nil {
		return 0, false
	}
	val, err := strconv.ParseInt(strings.TrimSpace(string(data)), 10, 64)
	if err != nil || val < 0 {
		return 0, false
	}
	return val, true
}

func readHierarchicalLimit(statPath string) (int64, bool) {
	data, err := os.ReadFile(statPath)
	if err != nil {
		return 0, false
	}
	for line := range strings.SplitSeq(string(data), "\n") {
		fields := strings.Fields(line)
		if len(fields) == 2 && fields[0] == "hierarchical_memory_limit" {
			val, err := strconv.ParseInt(fields[1], 10, 64)
			return val, err == nil && val >= 0
		}
	}
	return 0, false
}

func bytesToMB(b int64) int {
	mb := b / (1024 * 1024)
	if mb > math.MaxInt {
		return math.MaxInt
	}
	return int(mb)
}
