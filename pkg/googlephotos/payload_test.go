package googlephotos

import (
	"bytes"
	"io"
	"os"
	"path/filepath"
	"testing"
)

func TestParseCgroupMemoryMax(t *testing.T) {
	tests := []struct {
		raw  string
		want int64
		ok   bool
	}{
		{"max\n", 0, false},
		{"", 0, false},
		{"   ", 0, false},
		{"not-a-number", 0, false},
		{"0", 0, false},
		{"-1", 0, false},
		{"9223372036854771712\n", 0, false}, // cgroup v1 unlimited sentinel
		{"1258291200\n", 1258291200, true},
		{"2147483648", 2147483648, true},
	}
	for _, tt := range tests {
		got, ok := parseCgroupMemoryMax(tt.raw)
		if got != tt.want || ok != tt.ok {
			t.Errorf("parseCgroupMemoryMax(%q) = (%d, %v), want (%d, %v)", tt.raw, got, ok, tt.want, tt.ok)
		}
	}
}

func TestParseProcMemInfo(t *testing.T) {
	raw := "MemTotal:        4096000 kB\nMemFree:          512000 kB\nMemAvailable:    2048000 kB\n"
	total, avail := parseProcMemInfo(raw)
	if total != 4096000*1024 || avail != 2048000*1024 {
		t.Fatalf("got (%d, %d)", total, avail)
	}

	rawNoAvail := "MemTotal:        4096000 kB\nMemFree:          512000 kB\n"
	total, avail = parseProcMemInfo(rawNoAvail)
	if total != 4096000*1024 || avail != 512000*1024 {
		t.Fatalf("fallback to MemFree got (%d, %d)", total, avail)
	}
}

func TestMemoryBudgetRespectsLowerOfLimitAndAvailable(t *testing.T) {
	avail := int64(200 << 20)
	b := &MemoryBudget{
		readMem: func() memStats {
			return memStats{
				limitBytes:     1000 << 20, // 35% = 350 MiB
				availableBytes: avail,      // 45% = 90 MiB (lower)
			}
		},
	}
	if !b.TryReserve(80 << 20) {
		t.Fatal("expected 80 MiB reservation to succeed")
	}
	// Simulate OS available RAM dropping by the 80 MiB we just allocated.
	avail -= 80 << 20
	if b.TryReserve(20 << 20) {
		t.Fatal("expected extra 20 MiB to exceed available-derived pool")
	}
	b.Release(80 << 20)
	if b.InUse() != 0 {
		t.Fatalf("expected 0 in use, got %d", b.InUse())
	}

	// Below safety floor -> always spill.
	low := &MemoryBudget{
		readMem: func() memStats {
			return memStats{limitBytes: 2000 << 20, availableBytes: 32 << 20}
		},
	}
	if low.TryReserve(1) {
		t.Fatal("expected reservation to fail below safety floor")
	}
}

func TestReadPayloadInMemoryAndSpill(t *testing.T) {
	tmpDir := t.TempDir()
	budget := NewFixedMemoryBudget(1024)

	// Small payload stays strictly in memory with no temp file created.
	smallData := bytes.Repeat([]byte("a"), 512)
	p, err := ReadPayload(bytes.NewReader(smallData), int64(len(smallData)), budget, tmpDir)
	if err != nil {
		t.Fatalf("ReadPayload small: %v", err)
	}
	if p.IsFileBacked() {
		t.Fatal("expected small payload to stay in memory")
	}
	if budget.InUse() != 512 {
		t.Fatalf("inUse = %d, want 512", budget.InUse())
	}
	entries, _ := os.ReadDir(tmpDir)
	if len(entries) != 0 {
		t.Fatalf("expected zero disk writes, found %d files", len(entries))
	}
	if got, ok := p.Bytes(); !ok || !bytes.Equal(got, smallData) {
		t.Fatal("in-memory bytes mismatch")
	}
	if err := p.Close(); err != nil {
		t.Fatal(err)
	}
	if budget.InUse() != 0 {
		t.Fatalf("expected budget released on Close, got %d", budget.InUse())
	}

	// Known large Content-Length spills straight to disk.
	largeData := bytes.Repeat([]byte("b"), 4096)
	p2, err := ReadPayload(bytes.NewReader(largeData), int64(len(largeData)), budget, tmpDir)
	if err != nil {
		t.Fatalf("ReadPayload large: %v", err)
	}
	if !p2.IsFileBacked() {
		t.Fatal("expected large payload to spill to disk")
	}
	if p2.Size() != int64(len(largeData)) {
		t.Fatalf("size = %d, want %d", p2.Size(), len(largeData))
	}
	if budget.InUse() != 0 {
		t.Fatalf("spilled payload must not hold RAM budget, got %d", budget.InUse())
	}
	rc, err := p2.Open()
	if err != nil {
		t.Fatal(err)
	}
	got, _ := io.ReadAll(rc)
	rc.Close()
	if !bytes.Equal(got, largeData) {
		t.Fatal("spilled payload bytes mismatch")
	}
	if err := p2.Close(); err != nil {
		t.Fatal(err)
	}
	entries, _ = os.ReadDir(tmpDir)
	if len(entries) != 0 {
		t.Fatalf("expected temp file removed on Close, found %d", len(entries))
	}

	// Unknown Content-Length spills mid-stream when budget fills.
	p3, err := ReadPayload(bytes.NewReader(largeData), -1, budget, tmpDir)
	if err != nil {
		t.Fatalf("ReadPayload chunked: %v", err)
	}
	defer p3.Close()
	if !p3.IsFileBacked() {
		t.Fatal("expected chunked oversized payload to spill to disk")
	}
	if budget.InUse() != 0 {
		t.Fatalf("expected budget released after spill, got %d", budget.InUse())
	}
	if p3.Size() != int64(len(largeData)) {
		t.Fatalf("chunked size = %d, want %d", p3.Size(), len(largeData))
	}
}

func TestReadPayloadContainsAnyMarkerAcrossBoundary(t *testing.T) {
	tmpDir := t.TempDir()
	marker := []byte("com.apple.quicktime.live-photo")
	data := make([]byte, 0, scanWindowSize+len(marker)+200)
	data = append(data, bytes.Repeat([]byte{0x01}, scanWindowSize-10)...)
	data = append(data, marker...)
	data = append(data, bytes.Repeat([]byte{0x02}, 200)...)

	p, err := ReadPayload(bytes.NewReader(data), int64(len(data)), NewFixedMemoryBudget(1), tmpDir)
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	if !p.IsFileBacked() {
		t.Fatal("expected spilled file")
	}
	if !p.ContainsAnyMarker([][]byte{marker}) {
		t.Fatal("expected marker spanning window boundary to be detected")
	}
	if p.ContainsAnyMarker([][]byte{[]byte("not-present-anywhere")}) {
		t.Fatal("unexpected marker match")
	}
}

func TestCleanupTempDir(t *testing.T) {
	dir := t.TempDir()
	stale := filepath.Join(dir, "gphotos-stale-123")
	keep := filepath.Join(dir, "keep-me.txt")
	os.WriteFile(stale, []byte("x"), 0600)
	os.WriteFile(keep, []byte("y"), 0600)

	CleanupTempDir(dir)
	if _, err := os.Stat(stale); !os.IsNotExist(err) {
		t.Fatal("expected stale temp file to be removed")
	}
	if _, err := os.Stat(keep); err != nil {
		t.Fatal("expected unrelated file to be preserved")
	}
}
