package googlephotos

import (
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	defaultFallbackPoolBytes = 256 << 20 // 256 MiB when no OS/cgroup/GOMEMLIMIT info is available
	memorySafetyFloorBytes   = 64 << 20  // Always spill to disk when live free RAM drops below 64 MiB
	memoryLimitFraction      = 0.35      // Max 35% of min(containerLimit, hostTotal, GOMEMLIMIT)
	memoryAvailFraction      = 0.45      // Max 45% of (availableBytes + inUse)
	memCacheTTL              = 500 * time.Millisecond

	// cgroup v1 reports values near math.MaxInt64 (typically 9223372036854771712)
	// when no memory limit is set; treat anything >= 1<<58 (256 PiB) as unlimited.
	cgroupUnlimitedThreshold = int64(1) << 58
)

type memStats struct {
	limitBytes     int64
	availableBytes int64
}

// MemoryBudget tracks in-flight in-memory media buffers against the lower of
// the container/process RAM limit and currently available RAM so files only
// spill to disk when keeping them in memory would risk an OOM kill.
type MemoryBudget struct {
	mu            sync.Mutex
	inUse         int64
	inUseAtCache  int64
	overrideLimit int64
	readMem       func() memStats
	cachedMem     memStats
	cachedAt      time.Time
}

// NewMemoryBudget creates a RAM budget backed by OS/container memory detection.
func NewMemoryBudget() *MemoryBudget {
	return &MemoryBudget{
		readMem: readSystemMemory,
	}
}

// NewFixedMemoryBudget creates a RAM budget with a fixed pool cap (useful for tests).
func NewFixedMemoryBudget(limitBytes int64) *MemoryBudget {
	return &MemoryBudget{
		overrideLimit: limitBytes,
	}
}

func (b *MemoryBudget) effectivePoolLimitLocked() int64 {
	if b.overrideLimit > 0 {
		return b.overrideLimit
	}
	if b.overrideLimit < 0 {
		return 0
	}
	if b.readMem == nil {
		return defaultFallbackPoolBytes
	}
	if b.cachedAt.IsZero() || time.Since(b.cachedAt) > memCacheTTL {
		b.cachedMem = b.readMem()
		b.inUseAtCache = b.inUse
		b.cachedAt = time.Now()
	}
	mem := b.cachedMem
	if mem.limitBytes <= 0 && mem.availableBytes <= 0 {
		return defaultFallbackPoolBytes
	}
	if mem.availableBytes > 0 && mem.availableBytes < memorySafetyFloorBytes {
		return 0
	}
	var fromLimit, fromAvail int64
	if mem.limitBytes > 0 {
		fromLimit = int64(float64(mem.limitBytes) * memoryLimitFraction)
	}
	if mem.availableBytes > 0 {
		fromAvail = int64(float64(mem.availableBytes+b.inUseAtCache) * memoryAvailFraction)
	}
	return minPositive(fromLimit, fromAvail)
}

// TryReserve attempts to reserve n bytes in the shared RAM budget.
func (b *MemoryBudget) TryReserve(n int64) bool {
	if b == nil || n <= 0 {
		return true
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	limit := b.effectivePoolLimitLocked()
	if b.inUse+n > limit {
		return false
	}
	b.inUse += n
	return true
}

// Release returns n previously reserved bytes to the shared RAM budget.
func (b *MemoryBudget) Release(n int64) {
	if b == nil || n <= 0 {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	b.inUse -= n
	if b.inUse < 0 {
		b.inUse = 0
	}
}

// InUse reports the total bytes currently reserved in memory.
func (b *MemoryBudget) InUse() int64 {
	if b == nil {
		return 0
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.inUse
}

// parseCgroupMemoryMax parses cgroup v2 memory.max or cgroup v1
// memory.limit_in_bytes. Returns (0, false) for unlimited or invalid values.
func parseCgroupMemoryMax(raw string) (int64, bool) {
	s := strings.TrimSpace(raw)
	if s == "" || s == "max" {
		return 0, false
	}
	v, err := strconv.ParseInt(s, 10, 64)
	if err != nil || v <= 0 || v >= cgroupUnlimitedThreshold {
		return 0, false
	}
	return v, true
}

// parseProcMemInfo parses /proc/meminfo and returns (MemTotal, MemAvailable) in
// bytes, falling back to MemFree when MemAvailable is absent.
func parseProcMemInfo(raw string) (totalBytes, availBytes int64) {
	var memFree int64
	for _, line := range strings.Split(raw, "\n") {
		fields := strings.Fields(line)
		if len(fields) < 2 {
			continue
		}
		key := fields[0]
		valKB, err := strconv.ParseInt(fields[1], 10, 64)
		if err != nil || valKB < 0 {
			continue
		}
		bytes := valKB * 1024
		switch key {
		case "MemTotal:":
			totalBytes = bytes
		case "MemAvailable:":
			availBytes = bytes
		case "MemFree:":
			memFree = bytes
		}
	}
	if availBytes <= 0 && memFree > 0 {
		availBytes = memFree
	}
	return totalBytes, availBytes
}

func minPositive(vals ...int64) int64 {
	var best int64
	for _, v := range vals {
		if v <= 0 {
			continue
		}
		if best == 0 || v < best {
			best = v
		}
	}
	return best
}
