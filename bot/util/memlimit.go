package util

import (
	"os"
	"runtime/debug"
	"strconv"
	"strings"
)

// cgroupMemoryFiles hold the container memory limit under cgroup v2 and v1.
var cgroupMemoryFiles = []string{
	"/sys/fs/cgroup/memory.max",
	"/sys/fs/cgroup/memory/memory.limit_in_bytes",
}

// ApplyContainerMemoryLimit makes the garbage collector aware of the container's
// memory limit. Without it the heap may grow to twice the live size before a
// collection, so garbage alone can get the process OOM-killed. A quarter is left
// for ffmpeg children and memory Go does not manage.
//
// It returns the applied soft limit in bytes, or 0 when there is no container
// limit or the user already set GOMEMLIMIT.
func ApplyContainerMemoryLimit() int64 {
	if os.Getenv("GOMEMLIMIT") != "" {
		return 0
	}
	limit := containerMemoryLimit(cgroupMemoryFiles) / 4 * 3
	if limit > 0 {
		debug.SetMemoryLimit(limit)
	}
	return limit
}

func containerMemoryLimit(files []string) int64 {
	for _, file := range files {
		data, err := os.ReadFile(file)
		if err != nil {
			continue
		}
		// cgroup v2 reports "max" and v1 a value near MaxInt64 when unlimited.
		limit, err := strconv.ParseInt(strings.TrimSpace(string(data)), 10, 64)
		if err != nil || limit <= 0 || limit >= 1<<50 {
			return 0
		}
		return limit
	}
	return 0
}
