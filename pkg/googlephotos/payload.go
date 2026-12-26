package googlephotos

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
)

const (
	payloadHeaderSize = 512
	payloadChunkSize  = 256 << 10 // 256 KiB chunks when Content-Length is unknown
	payloadCopySize   = 32 << 10  // 32 KiB buffer when streaming to disk
	scanHeadBytes     = 2 << 20   // Scan first 2 MiB of spilled files for QuickTime atoms
	scanTailBytes     = 8 << 20   // Scan last 8 MiB of spilled files for QuickTime atoms
	scanWindowSize    = 64 << 10
	tempFilePrefix    = "gphotos-"
)

// MediaPayload holds a downloaded media item either in memory (when it fits
// comfortably in the container/host RAM budget) or in a temporary file on disk.
// Callers must call Close() when finished to release the RAM reservation or
// delete the temporary file.
type MediaPayload struct {
	data     []byte
	filePath string
	size     int64
	header   []byte
	budget   *MemoryBudget
	reserved int64
	closed   bool
}

// NewMemoryPayload wraps an existing byte slice as an in-memory payload.
func NewMemoryPayload(data []byte) *MediaPayload {
	hLen := min(len(data), payloadHeaderSize)
	header := make([]byte, hLen)
	copy(header, data[:hLen])
	return &MediaPayload{
		data:   data,
		size:   int64(len(data)),
		header: header,
	}
}

// ReadPayload reads r into memory when it fits in budget, or spills to a
// temporary file under tempDir otherwise. When contentLength > 0 and fits, an
// exact-sized buffer is allocated so there is no slice-doubling overhead.
func ReadPayload(r io.Reader, contentLength int64, budget *MemoryBudget, tempDir string) (*MediaPayload, error) {
	if r == nil {
		return nil, errors.New("nil reader")
	}

	// Fast path: known positive Content-Length.
	if contentLength > 0 {
		if budget == nil || budget.TryReserve(contentLength) {
			reserved := int64(0)
			if budget != nil {
				reserved = contentLength
			}
			buf := bytes.NewBuffer(make([]byte, 0, contentLength))
			n, err := io.CopyN(buf, r, contentLength)
			if err != nil && !errors.Is(err, io.EOF) {
				budget.Release(reserved)
				return nil, err
			}
			if errors.Is(err, io.EOF) || n < contentLength {
				if excess := reserved - n; excess > 0 {
					budget.Release(excess)
					reserved = n
				}
				data := buf.Bytes()
				return &MediaPayload{
					data:     data,
					size:     int64(len(data)),
					header:   cloneHeader(data),
					budget:   budget,
					reserved: reserved,
				}, nil
			}
			// Check whether the body continues beyond the declared Content-Length.
			var probe [1]byte
			pn, perr := r.Read(probe[:])
			if pn == 0 && (errors.Is(perr, io.EOF) || perr == nil) {
				if perr == nil {
					// Zero-byte non-EOF read is rare; fall through to chunked read.
					return readChunkedPayload(r, buf, budget, reserved, tempDir)
				}
				data := buf.Bytes()
				return &MediaPayload{
					data:     data,
					size:     int64(len(data)),
					header:   cloneHeader(data),
					budget:   budget,
					reserved: reserved,
				}, nil
			}
			if pn == 0 && perr != nil {
				budget.Release(reserved)
				return nil, perr
			}
			// Declared Content-Length was smaller than actual body; continue via chunked path.
			rest := io.MultiReader(bytes.NewReader(probe[:pn]), r)
			if perr != nil && !errors.Is(perr, io.EOF) {
				budget.Release(reserved)
				return nil, perr
			}
			if errors.Is(perr, io.EOF) {
				if budget == nil || budget.TryReserve(int64(pn)) {
					if budget != nil {
						reserved += int64(pn)
					}
					buf.Write(probe[:pn])
					data := buf.Bytes()
					return &MediaPayload{
						data:     data,
						size:     int64(len(data)),
						header:   cloneHeader(data),
						budget:   budget,
						reserved: reserved,
					}, nil
				}
				return spillToTempFile(buf.Bytes(), probe[:pn], nil, budget, reserved, tempDir)
			}
			return readChunkedPayload(rest, buf, budget, reserved, tempDir)
		}

		// Declared Content-Length does not fit in RAM: stream straight to disk.
		return spillToTempFile(nil, nil, r, budget, 0, tempDir)
	}

	// Unknown Content-Length: read in chunks into memory, spilling if budget fills.
	return readChunkedPayload(r, nil, budget, 0, tempDir)
}

func readChunkedPayload(r io.Reader, existing *bytes.Buffer, budget *MemoryBudget, reserved int64, tempDir string) (*MediaPayload, error) {
	buf := existing
	if buf == nil {
		buf = &bytes.Buffer{}
	}
	chunk := make([]byte, payloadChunkSize)
	for {
		n, err := r.Read(chunk)
		if n > 0 {
			if budget == nil || budget.TryReserve(int64(n)) {
				if budget != nil {
					reserved += int64(n)
				}
				buf.Write(chunk[:n])
			} else {
				var rest io.Reader
				if err == nil {
					rest = r
				} else if !errors.Is(err, io.EOF) {
					budget.Release(reserved)
					return nil, err
				}
				return spillToTempFile(buf.Bytes(), chunk[:n], rest, budget, reserved, tempDir)
			}
		}
		if errors.Is(err, io.EOF) {
			data := buf.Bytes()
			return &MediaPayload{
				data:     data,
				size:     int64(len(data)),
				header:   cloneHeader(data),
				budget:   budget,
				reserved: reserved,
			}, nil
		}
		if err != nil {
			budget.Release(reserved)
			return nil, err
		}
	}
}

func spillToTempFile(initial, extra []byte, rest io.Reader, budget *MemoryBudget, reserved int64, tempDir string) (*MediaPayload, error) {
	if strings.TrimSpace(tempDir) == "" {
		tempDir = os.TempDir()
	}
	if err := os.MkdirAll(tempDir, 0755); err != nil {
		budget.Release(reserved)
		return nil, fmt.Errorf("create temp media directory: %w", err)
	}
	f, err := os.CreateTemp(tempDir, tempFilePrefix+"*")
	if err != nil {
		budget.Release(reserved)
		return nil, fmt.Errorf("create temp media file: %w", err)
	}
	path := f.Name()
	cleanup := func() {
		_ = f.Close()
		_ = os.Remove(path)
		budget.Release(reserved)
	}

	var header []byte
	appendHeader := func(b []byte) {
		if len(header) >= payloadHeaderSize || len(b) == 0 {
			return
		}
		need := payloadHeaderSize - len(header)
		take := min(need, len(b))
		header = append(header, b[:take]...)
	}

	var size int64
	if len(initial) > 0 {
		appendHeader(initial)
		nw, werr := f.Write(initial)
		size += int64(nw)
		if werr != nil {
			cleanup()
			return nil, fmt.Errorf("write temp media file: %w", werr)
		}
	}
	if len(extra) > 0 {
		appendHeader(extra)
		nw, werr := f.Write(extra)
		size += int64(nw)
		if werr != nil {
			cleanup()
			return nil, fmt.Errorf("write temp media file: %w", werr)
		}
	}

	// Buffered bytes are now on disk; release RAM reservation immediately.
	if reserved > 0 {
		budget.Release(reserved)
		reserved = 0
	}

	if rest != nil {
		copyBuf := make([]byte, payloadCopySize)
		for {
			nr, rerr := rest.Read(copyBuf)
			if nr > 0 {
				appendHeader(copyBuf[:nr])
				nw, werr := f.Write(copyBuf[:nr])
				size += int64(nw)
				if werr != nil {
					cleanup()
					return nil, fmt.Errorf("write temp media file: %w", werr)
				}
			}
			if errors.Is(rerr, io.EOF) {
				break
			}
			if rerr != nil {
				cleanup()
				return nil, fmt.Errorf("read media stream: %w", rerr)
			}
		}
	}

	if err := f.Close(); err != nil {
		_ = os.Remove(path)
		return nil, fmt.Errorf("close temp media file: %w", err)
	}

	return &MediaPayload{
		filePath: path,
		size:     size,
		header:   header,
		budget:   budget,
	}, nil
}

func cloneHeader(data []byte) []byte {
	n := min(len(data), payloadHeaderSize)
	h := make([]byte, n)
	copy(h, data[:n])
	return h
}

// Open returns a fresh ReadCloser over the payload bytes without copying the
// entire payload into memory.
func (p *MediaPayload) Open() (io.ReadCloser, error) {
	if p == nil || p.closed {
		return nil, errors.New("media payload is closed")
	}
	if p.filePath != "" {
		return os.Open(p.filePath)
	}
	return io.NopCloser(bytes.NewReader(p.data)), nil
}

// Bytes returns the underlying slice if the payload is stored in memory.
func (p *MediaPayload) Bytes() ([]byte, bool) {
	if p == nil || p.closed || p.filePath != "" {
		return nil, false
	}
	return p.data, true
}

// Header returns up to the first 512 bytes of the payload for magic-byte sniffing.
func (p *MediaPayload) Header() []byte {
	if p == nil {
		return nil
	}
	return p.header
}

// Size returns the payload size in bytes.
func (p *MediaPayload) Size() int64 {
	if p == nil {
		return 0
	}
	return p.size
}

// IsFileBacked reports whether the payload was spilled to a temporary file.
func (p *MediaPayload) IsFileBacked() bool {
	return p != nil && p.filePath != ""
}

// ContainsAnyMarker checks whether any marker appears in the payload. For
// file-backed payloads it scans only the first 2 MiB and last 8 MiB using a
// bounded overlapping window, since QuickTime atoms live near the head or tail.
func (p *MediaPayload) ContainsAnyMarker(markers [][]byte) bool {
	if p == nil || p.closed || len(markers) == 0 {
		return false
	}
	if p.filePath == "" {
		for _, m := range markers {
			if bytes.Contains(p.data, m) {
				return true
			}
		}
		return false
	}

	maxMarkerLen := 0
	for _, m := range markers {
		if len(m) > maxMarkerLen {
			maxMarkerLen = len(m)
		}
	}
	overlap := max(0, maxMarkerLen-1)

	f, err := os.Open(p.filePath)
	if err != nil {
		return false
	}
	defer f.Close()

	if scanRegion(f, 0, min(p.size, scanHeadBytes), markers, overlap) {
		return true
	}
	if p.size > scanHeadBytes {
		tailStart := max(scanHeadBytes, p.size-scanTailBytes)
		if scanRegion(f, tailStart, p.size-tailStart, markers, overlap) {
			return true
		}
	}
	return false
}

func scanRegion(f *os.File, offset, length int64, markers [][]byte, overlap int) bool {
	if length <= 0 {
		return false
	}
	if _, err := f.Seek(offset, io.SeekStart); err != nil {
		return false
	}
	r := io.LimitReader(f, length)
	buf := make([]byte, scanWindowSize)
	var carry []byte
	for {
		n, err := r.Read(buf)
		if n > 0 {
			window := buf[:n]
			if len(carry) > 0 {
				combined := make([]byte, len(carry)+n)
				copy(combined, carry)
				copy(combined[len(carry):], window)
				window = combined
			}
			for _, m := range markers {
				if bytes.Contains(window, m) {
					return true
				}
			}
			if overlap > 0 {
				keep := min(overlap, len(window))
				carry = append(carry[:0], window[len(window)-keep:]...)
			}
		}
		if err != nil {
			break
		}
	}
	return false
}

// Close releases the RAM reservation or removes the backing temporary file.
// Calling Close multiple times is safe.
func (p *MediaPayload) Close() error {
	if p == nil || p.closed {
		return nil
	}
	p.closed = true
	if p.reserved > 0 {
		p.budget.Release(p.reserved)
		p.reserved = 0
	}
	p.data = nil
	if p.filePath != "" {
		err := os.Remove(p.filePath)
		p.filePath = ""
		if err != nil && !os.IsNotExist(err) {
			return err
		}
	}
	return nil
}

// CleanupTempDir removes any stale gphotos-* temporary files left behind by a
// previous crashed or killed run.
func CleanupTempDir(dir string) {
	if strings.TrimSpace(dir) == "" {
		return
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasPrefix(entry.Name(), tempFilePrefix) {
			continue
		}
		_ = os.Remove(filepath.Join(dir, entry.Name()))
	}
}
