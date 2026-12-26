//go:build linux

package googlephotos

import (
	"math"
	"os"
	"runtime/debug"
	"strconv"
	"strings"
)

func readSystemMemory() memStats {
	var cgroupLimit, cgroupAvail int64

	// cgroup v2
	if raw, err := os.ReadFile("/sys/fs/cgroup/memory.max"); err == nil {
		if maxVal, ok := parseCgroupMemoryMax(string(raw)); ok {
			cgroupLimit = maxVal
			if curRaw, err := os.ReadFile("/sys/fs/cgroup/memory.current"); err == nil {
				if curVal, err := strconv.ParseInt(strings.TrimSpace(string(curRaw)), 10, 64); err == nil && curVal >= 0 {
					cgroupAvail = max(0, maxVal-curVal)
				}
			}
		}
	}

	// cgroup v1 fallback
	if cgroupLimit == 0 {
		if raw, err := os.ReadFile("/sys/fs/cgroup/memory/memory.limit_in_bytes"); err == nil {
			if maxVal, ok := parseCgroupMemoryMax(string(raw)); ok {
				cgroupLimit = maxVal
				if curRaw, err := os.ReadFile("/sys/fs/cgroup/memory/memory.usage_in_bytes"); err == nil {
					if curVal, err := strconv.ParseInt(strings.TrimSpace(string(curRaw)), 10, 64); err == nil && curVal >= 0 {
						cgroupAvail = max(0, maxVal-curVal)
					}
				}
			}
		}
	}

	var hostTotal, hostAvail int64
	if raw, err := os.ReadFile("/proc/meminfo"); err == nil {
		hostTotal, hostAvail = parseProcMemInfo(string(raw))
	}

	var goLimit int64
	if v := debug.SetMemoryLimit(-1); v > 0 && v < math.MaxInt64 {
		goLimit = v
	}

	return memStats{
		limitBytes:     minPositive(cgroupLimit, goLimit, hostTotal),
		availableBytes: minPositive(cgroupAvail, hostAvail),
	}
}
