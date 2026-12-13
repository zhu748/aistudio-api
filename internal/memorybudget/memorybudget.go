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
	LimitMB   int
	HasLimit  bool
}

// DetectMB returns the container memory budget in MB, or 0 when unlimited or
// undetectable. An explicit AISTUDIO_MEMORY_BUDGET_MB wins over cgroup reads.
func DetectMB() int {
	if override := strings.TrimSpace(os.Getenv("AISTUDIO_MEMORY_BUDGET_MB")); override != "" {
		if value, err := strconv.Atoi(override); err == nil && value > 0 {
			return value
		}
	}
	info := DetectCgroup()
	if info.HasLimit {
		return info.LimitMB
	}
	return 0
}

// DetectCgroup inspects /proc/self/cgroup and root cgroup v2/v1 files to
// report the tightest ancestor memory limit and current usage in MiB.
func DetectCgroup() CgroupMemory {
	return detectCgroupFrom("/proc/self/cgroup", "/sys/fs/cgroup")
}

func detectCgroupFrom(procCgroupPath, cgroupRoot string) CgroupMemory {
	var out CgroupMemory
	v2Rel, v1Rel := parseProcCgroup(procCgroupPath)

	// cgroup v2: walk from process cgroup up to root taking minimum finite limit.
	v2Dirs := ancestorDirs(cgroupRoot, v2Rel)
	for i, dir := range v2Dirs {
		if i == 0 {
			if cur, ok := readPositiveBytes(filepath.Join(dir, "memory.current")); ok {
				out.CurrentMB = bytesToMB(cur)
				out.HasCur = true
			}
		}
		if lim, ok := readCgroupLimitBytes(filepath.Join(dir, "memory.max")); ok {
			mb := bytesToMBFloor1(lim)
			if !out.HasLimit || mb < out.LimitMB {
				out.LimitMB = mb
				out.HasLimit = true
			}
		}
	}
	if out.HasLimit || out.HasCur {
		return out
	}

	// cgroup v1 fallback.
	v1Base := filepath.Join(cgroupRoot, "memory")
	v1Dirs := ancestorDirs(v1Base, v1Rel)
	for i, dir := range v1Dirs {
		if i == 0 {
			if cur, ok := readPositiveBytes(filepath.Join(dir, "memory.usage_in_bytes")); ok {
				out.CurrentMB = bytesToMB(cur)
				out.HasCur = true
			}
			if hlim, ok := readHierarchicalLimit(filepath.Join(dir, "memory.stat")); ok {
				mb := bytesToMBFloor1(hlim)
				if !out.HasLimit || mb < out.LimitMB {
					out.LimitMB = mb
					out.HasLimit = true
				}
			}
		}
		if lim, ok := readCgroupLimitBytes(filepath.Join(dir, "memory.limit_in_bytes")); ok {
			mb := bytesToMBFloor1(lim)
			if !out.HasLimit || mb < out.LimitMB {
				out.LimitMB = mb
				out.HasLimit = true
			}
		}
	}
	return out
}

func parseProcCgroup(path string) (v2Rel string, v1Rel string) {
	data, err := os.ReadFile(path)
	if err != nil {
		return "", ""
	}
	for _, line := range strings.Split(string(data), "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		parts := strings.SplitN(line, ":", 3)
		if len(parts) != 3 {
			continue
		}
		id, controllers, rel := parts[0], parts[1], parts[2]
		if id == "0" && controllers == "" {
			v2Rel = rel
			continue
		}
		for _, ctrl := range strings.Split(controllers, ",") {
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
		parent := filepath.Dir(cur)
		if parent == cur {
			break
		}
		cur = parent
	}
	return dirs
}

func readPositiveBytes(path string) (int64, bool) {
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

func readCgroupLimitBytes(path string) (int64, bool) {
	data, err := os.ReadFile(path)
	if err != nil {
		return 0, false
	}
	raw := strings.TrimSpace(string(data))
	if raw == "" || raw == "max" {
		return 0, false
	}
	val, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || val <= 0 || val >= maxReasonableBytes {
		return 0, false
	}
	return val, true
}

func readHierarchicalLimit(statPath string) (int64, bool) {
	data, err := os.ReadFile(statPath)
	if err != nil {
		return 0, false
	}
	for _, line := range strings.Split(string(data), "\n") {
		fields := strings.Fields(line)
		if len(fields) == 2 && fields[0] == "hierarchical_memory_limit" {
			val, err := strconv.ParseInt(fields[1], 10, 64)
			if err == nil && val > 0 && val < maxReasonableBytes {
				return val, true
			}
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

func bytesToMBFloor1(b int64) int {
	mb := bytesToMB(b)
	if mb < 1 {
		return 1
	}
	return mb
}
