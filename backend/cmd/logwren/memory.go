package main

import (
	"fmt"
	"os"
	"strconv"
	"strings"
)

// processMemoryMB is what the server can need on top of the database engine.
const processMemoryMB = 1536

// checkMemory returns a warning if there is not enough memory for a database
// limit. Without the warning, the only sign would be a restart under load.
func checkMemory(databaseMB int) string {
	limit, err := os.ReadFile("/sys/fs/cgroup/memory.max")
	if err != nil {
		limit = nil // not in a container, or not on Linux
	}
	info, err := os.ReadFile("/proc/meminfo")
	if err != nil {
		info = nil
	}
	available := availableMB(string(limit), string(info))
	if needed := databaseMB + processMemoryMB; available > 0 && available < needed {
		return fmt.Sprintf("the server can need %d MB of memory, but there are only %d MB: raise LOGWREN_CONTAINER_MEMORY or lower LOGWREN_MEMORY_LIMIT_MB",
			needed, available)
	}
	return ""
}

// availableMB returns the limit of the container or the memory of the computer,
// whichever is less, or 0 if neither is known.
func availableMB(cgroupLimit, meminfo string) int {
	available := 0
	if n, err := strconv.ParseInt(strings.TrimSpace(cgroupLimit), 10, 64); err == nil {
		available = int(n >> 20)
	}
	for line := range strings.Lines(meminfo) {
		var kb int
		if _, err := fmt.Sscanf(line, "MemTotal: %d kB", &kb); err == nil && (available == 0 || kb>>10 < available) {
			available = kb >> 10
		}
	}
	return available
}
