//go:build !linux

package googlephotos

import (
	"math"
	"runtime"
	"runtime/debug"
)

func readSystemMemory() memStats {
	goLimit := debug.SetMemoryLimit(-1)
	if goLimit > 0 && goLimit < math.MaxInt64 {
		var ms runtime.MemStats
		runtime.ReadMemStats(&ms)
		return memStats{
			limitBytes:     goLimit,
			availableBytes: max(0, goLimit-int64(ms.Sys)),
		}
	}
	return memStats{}
}
