// Package tzrepair detects previously imported Immich assets that are missing
// a capture timezone (or videos stuck on UTC) when Google Photos provides a
// non-zero capture offset, and applies the fix only when the user opts in.
package tzrepair

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"warreth.dev/gphotos2immich/pkg/googlephotos"
	"warreth.dev/gphotos2immich/pkg/immich"
)

const (
	bulkBatchSize      = 100
	bulkBatchSeconds   = 0.4
	singleItemSeconds  = 0.15
	bulkFallbackStatus = http.StatusBadRequest
)

// Status describes the current detection and repair state exposed by the Web UI.
type Status struct {
	Scanning         bool      `json:"scanning"`
	Scanned          bool      `json:"scanned"`
	AffectedCount    int       `json:"affectedCount"`
	ImageCount       int       `json:"imageCount"`
	VideoCount       int       `json:"videoCount"`
	AlbumCount       int       `json:"albumCount"`
	EstimatedSeconds int       `json:"estimatedSeconds"`
	Dismissed        bool      `json:"dismissed"`
	Running          bool      `json:"running"`
	Total            int       `json:"total"`
	Processed        int       `json:"processed"`
	Updated          int       `json:"updated"`
	Failed           int       `json:"failed"`
	Error            string    `json:"error,omitempty"`
	CompletedAt      time.Time `json:"completedAt,omitempty"`
}

type candidate struct {
	AssetID   string
	Client    *immich.Client
	OwnerKey  string
	Album     string
	TakenAt   time.Time
	IsVideo   bool
	UseBulkTZ bool
	TimeZone  string
}

type persistedState struct {
	Dismissed bool `json:"dismissed"`
}

// NeedsRepair reports whether an already-imported Immich asset is missing its
// Google Photos capture timezone (or is a video stuck on UTC). useBulkTZ is
// true when Immich already stores the exact UTC instant, allowing fast bulk
// PUT /assets updates in batches of 100.
func NeedsRepair(meta immich.AssetMeta, p googlephotos.Photo) (useBulkTZ bool, needed bool) {
	if !p.HasTimezone || p.TakenAt.IsZero() {
		return false, false
	}
	_, offsetSec := p.TakenAt.Zone()
	if offsetSec == 0 {
		return false, false
	}
	tz := strings.TrimSpace(meta.TimeZone)
	isVideo := p.IsVideo || meta.Type == "VIDEO"
	if tz != "" && !(isVideo && immich.IsUTCTimeZone(tz)) {
		return false, false
	}
	immichDTO := immich.ParseAssetTime(meta.DateTimeOriginal)
	if !immichDTO.IsZero() {
		diff := immichDTO.Sub(p.TakenAt.UTC())
		if diff < 0 {
			diff = -diff
		}
		useBulkTZ = diff <= 5*time.Second
	}
	return useBulkTZ, true
}

// Manager tracks affected assets detected during sync cycles and runs an
// opt-in background repair job.
type Manager struct {
	statePath string
	workers   int
	logger    *slog.Logger

	mu         sync.Mutex
	candidates map[string]candidate
	pending    map[string]candidate
	fullCycle  bool
	scanning   bool
	scanned    bool
	dismissed  bool
	loggedOnce bool

	running     bool
	total       int
	processed   int
	updated     int
	failed      int
	startedAt   time.Time
	completedAt time.Time
	lastErr     string
	cancel      context.CancelFunc
	done        chan struct{}
	closed      bool
}

// NewManager creates a Manager and loads persisted dismissal state from statePath.
func NewManager(statePath string, workers int, logger *slog.Logger) *Manager {
	if workers < 1 {
		workers = 1
	}
	if logger == nil {
		logger = slog.Default()
	}
	m := &Manager{
		statePath:  statePath,
		workers:    workers,
		logger:     logger,
		candidates: make(map[string]candidate),
	}
	m.loadState()
	return m
}

func (m *Manager) loadState() {
	if m.statePath == "" {
		return
	}
	data, err := os.ReadFile(m.statePath)
	if err != nil {
		return
	}
	var st persistedState
	if err := json.Unmarshal(data, &st); err == nil {
		m.dismissed = st.Dismissed
	}
}

func (m *Manager) saveStateLocked() error {
	if m.statePath == "" {
		return nil
	}
	data, err := json.MarshalIndent(persistedState{Dismissed: m.dismissed}, "", "  ")
	if err != nil {
		return err
	}
	dir := filepath.Dir(m.statePath)
	if err := os.MkdirAll(dir, 0755); err != nil {
		return err
	}
	tmpPath := m.statePath + ".tmp"
	if err := os.WriteFile(tmpPath, data, 0644); err != nil {
		return err
	}
	return os.Rename(tmpPath, m.statePath)
}

// BeginScan marks the start of a sync cycle. Candidates collected during the
// cycle are staged in pending so mid-scan partial counts are never exposed.
func (m *Manager) BeginScan(fullCycle bool) {
	if m == nil {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.scanning = true
	m.fullCycle = fullCycle
	if fullCycle {
		m.pending = make(map[string]candidate)
	} else {
		m.pending = make(map[string]candidate, len(m.candidates))
		for id, c := range m.candidates {
			m.pending[id] = c
		}
	}
}

// Record evaluates one existing Immich asset matched during sync.
func (m *Manager) Record(client *immich.Client, assetID, album string, p googlephotos.Photo, meta immich.AssetMeta) {
	if m == nil || client == nil || assetID == "" {
		return
	}
	useBulk, needed := NeedsRepair(meta, p)

	m.mu.Lock()
	defer m.mu.Unlock()
	if m.running {
		return
	}
	target := m.candidates
	if m.scanning && m.pending != nil {
		target = m.pending
	}
	if !needed {
		delete(target, assetID)
		return
	}
	_, offsetSec := p.TakenAt.Zone()
	ownerKey := client.CanonicalAPIURL() + "\x00" + client.APIKey
	target[assetID] = candidate{
		AssetID:   assetID,
		Client:    client,
		OwnerKey:  ownerKey,
		Album:     album,
		TakenAt:   p.TakenAt,
		IsVideo:   p.IsVideo || meta.Type == "VIDEO",
		UseBulkTZ: useBulk,
		TimeZone:  immich.FormatTimeZone(offsetSec),
	}
}

// FinishScan commits staged scan results and exposes the final count.
func (m *Manager) FinishScan(complete bool) {
	if m == nil {
		return
	}
	m.mu.Lock()
	m.scanning = false
	m.scanned = true
	if m.pending != nil && !m.running {
		if complete || !m.fullCycle {
			m.candidates = m.pending
		} else {
			// Full cycle had a scrape failure: merge updates instead of
			// dropping previously found candidates from failed albums.
			for id, c := range m.pending {
				m.candidates[id] = c
			}
		}
	}
	m.pending = nil
	m.fullCycle = false
	st := m.statusLocked()
	shouldLog := st.AffectedCount > 0 && !m.dismissed && !m.loggedOnce
	if shouldLog {
		m.loggedOnce = true
	}
	m.mu.Unlock()

	if shouldLog {
		m.logger.Info("Found existing Immich items missing capture timezone; open the Web UI Overview to apply the fix",
			"affected", st.AffectedCount,
			"images", st.ImageCount,
			"videos", st.VideoCount,
			"albums", st.AlbumCount,
			"estimated_seconds", st.EstimatedSeconds,
		)
	}
}

// Status returns a snapshot of the detection and repair state.
func (m *Manager) Status() Status {
	if m == nil {
		return Status{}
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.statusLocked()
}

func (m *Manager) statusLocked() Status {
	st := Status{
		Scanning:    m.scanning,
		Scanned:     m.scanned,
		Dismissed:   m.dismissed,
		Running:     m.running,
		Total:       m.total,
		Processed:   m.processed,
		Updated:     m.updated,
		Failed:      m.failed,
		Error:       m.lastErr,
		CompletedAt: m.completedAt,
	}

	albums := make(map[string]struct{})
	bulkGroups := make(map[string]int)
	singleCount := 0

	for _, c := range m.candidates {
		st.AffectedCount++
		if c.IsVideo {
			st.VideoCount++
		} else {
			st.ImageCount++
		}
		if c.Album != "" {
			albums[c.Album] = struct{}{}
		}
		if c.UseBulkTZ {
			bulkGroups[c.OwnerKey+"\x00"+c.TimeZone]++
		} else {
			singleCount++
		}
	}
	st.AlbumCount = len(albums)

	if m.running {
		remaining := m.total - m.processed
		if remaining > 0 {
			elapsed := time.Since(m.startedAt).Seconds()
			if m.processed > 0 && elapsed >= 1 {
				rate := float64(m.processed) / elapsed
				if rate > 0 {
					est := int(math.Ceil(float64(remaining) / rate))
					if est < 1 {
						est = 1
					}
					st.EstimatedSeconds = est
				}
			} else {
				st.EstimatedSeconds = estimateSeconds(bulkGroups, singleCount, m.workers)
			}
		}
	} else if st.AffectedCount > 0 {
		st.EstimatedSeconds = estimateSeconds(bulkGroups, singleCount, m.workers)
	}
	return st
}

func estimateSeconds(bulkGroups map[string]int, singleCount, workers int) int {
	effectiveWorkers := min(max(workers, 4), 8)
	var batches int
	for _, n := range bulkGroups {
		batches += (n + bulkBatchSize - 1) / bulkBatchSize
	}
	secs := float64(batches)*bulkBatchSeconds + (float64(singleCount)/float64(effectiveWorkers))*singleItemSeconds
	est := int(math.Ceil(secs))
	if est < 2 {
		est = 2
	}
	return est
}

// Dismiss hides the prompt and persists that choice.
func (m *Manager) Dismiss() error {
	if m == nil {
		return nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.dismissed = true
	return m.saveStateLocked()
}

// Start launches the repair job in the background for all currently detected
// candidates. The caller's context is not used for the background job.
func (m *Manager) Start(_ context.Context) (Status, error) {
	if m == nil {
		return Status{}, fmt.Errorf("timezone repair is not configured")
	}
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return Status{}, fmt.Errorf("timezone repair is not configured")
	}
	if m.running {
		st := m.statusLocked()
		m.mu.Unlock()
		return st, fmt.Errorf("timezone repair is already running")
	}
	if m.scanning {
		st := m.statusLocked()
		m.mu.Unlock()
		return st, fmt.Errorf("timezone check is still running; wait for the sync to finish")
	}
	if len(m.candidates) == 0 {
		st := m.statusLocked()
		m.mu.Unlock()
		return st, fmt.Errorf("no existing photos need a timezone update")
	}

	items := make([]candidate, 0, len(m.candidates))
	for _, c := range m.candidates {
		items = append(items, c)
	}
	sort.Slice(items, func(i, j int) bool {
		return items[i].AssetID < items[j].AssetID
	})

	jobCtx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	m.cancel = cancel
	m.done = done
	m.running = true
	m.total = len(items)
	m.processed = 0
	m.updated = 0
	m.failed = 0
	m.lastErr = ""
	m.startedAt = time.Now().UTC()
	m.completedAt = time.Time{}
	st := m.statusLocked()
	m.mu.Unlock()

	go m.runJob(jobCtx, cancel, done, items)
	return st, nil
}

func (m *Manager) runJob(ctx context.Context, cancel context.CancelFunc, done chan struct{}, items []candidate) {
	defer close(done)
	defer cancel()

	type groupKey struct {
		ownerKey string
		timeZone string
	}
	groups := make(map[groupKey][]candidate)
	var singles []candidate
	for _, item := range items {
		if item.UseBulkTZ {
			k := groupKey{ownerKey: item.OwnerKey, timeZone: item.TimeZone}
			groups[k] = append(groups[k], item)
		} else {
			singles = append(singles, item)
		}
	}

	// Deterministic group order for reproducible behavior and tests.
	keys := make([]groupKey, 0, len(groups))
	for k := range groups {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool {
		if keys[i].ownerKey != keys[j].ownerKey {
			return keys[i].ownerKey < keys[j].ownerKey
		}
		return keys[i].timeZone < keys[j].timeZone
	})

	recordErr := func(err error) {
		m.mu.Lock()
		if m.lastErr == "" && err != nil {
			m.lastErr = err.Error()
		}
		m.mu.Unlock()
	}

	permissionDenied := false
	// Phase 1: fast bulk PUT /assets grouped by (owner, timeZone).
	for _, k := range keys {
		if ctx.Err() != nil || permissionDenied {
			break
		}
		list := groups[k]
		for i := 0; i < len(list); i += bulkBatchSize {
			if ctx.Err() != nil || permissionDenied {
				break
			}
			batch := list[i:min(i+bulkBatchSize, len(list))]
			ids := make([]string, len(batch))
			for j, c := range batch {
				ids[j] = c.AssetID
			}
			err := batch[0].Client.BulkUpdateTimeZone(ctx, ids, k.timeZone)
			if err == nil {
				m.mu.Lock()
				for _, id := range ids {
					delete(m.candidates, id)
				}
				m.updated += len(ids)
				m.processed += len(ids)
				m.mu.Unlock()
				continue
			}

			var httpErr *immich.HTTPError
			if errors.As(err, &httpErr) && httpErr.StatusCode == bulkFallbackStatus {
				// Older Immich servers without bulk timeZone: fall back per item.
				singles = append(singles, batch...)
				continue
			}
			if errors.As(err, &httpErr) && httpErr.StatusCode == http.StatusForbidden {
				permissionDenied = true
				recordErr(errors.New("Immich API key is missing the asset.update permission"))
				break
			}
			if errors.Is(err, context.Canceled) {
				recordErr(errors.New("Timezone repair canceled."))
				break
			}
			m.mu.Lock()
			m.failed += len(ids)
			m.processed += len(ids)
			m.mu.Unlock()
			recordErr(err)
		}
	}

	// Phase 2: concurrent individual PUT /assets/{id} updates.
	if len(singles) > 0 && ctx.Err() == nil && !permissionDenied {
		workerCount := min(max(m.workers, 4), 8)
		if workerCount > len(singles) {
			workerCount = len(singles)
		}
		jobs := make(chan candidate, workerCount*2)
		var wg sync.WaitGroup
		var stopOnce sync.Once
		for w := 0; w < workerCount; w++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for c := range jobs {
					if ctx.Err() != nil {
						return
					}
					err := c.Client.UpdateAssetMetadata(ctx, c.AssetID, immich.AssetMetadataUpdate{
						DateTimeOriginal: immich.FormatDateTimeOriginal(c.TakenAt),
					})
					if err == nil {
						m.mu.Lock()
						delete(m.candidates, c.AssetID)
						m.updated++
						m.processed++
						m.mu.Unlock()
						continue
					}
					var httpErr *immich.HTTPError
					if errors.As(err, &httpErr) && httpErr.StatusCode == http.StatusForbidden {
						stopOnce.Do(func() {
							recordErr(errors.New("Immich API key is missing the asset.update permission"))
							cancel()
						})
						return
					}
					if errors.Is(err, context.Canceled) {
						return
					}
					m.mu.Lock()
					m.failed++
					m.processed++
					m.mu.Unlock()
					recordErr(err)
				}
			}()
		}
	feed:
		for _, c := range singles {
			select {
			case <-ctx.Done():
				break feed
			case jobs <- c:
			}
		}
		close(jobs)
		wg.Wait()
	}

	m.mu.Lock()
	if ctx.Err() != nil && m.lastErr == "" {
		m.lastErr = "Timezone repair canceled."
	}
	m.running = false
	m.cancel = nil
	m.completedAt = time.Now().UTC()
	updated := m.updated
	failed := m.failed
	lastErr := m.lastErr
	m.mu.Unlock()

	m.logger.Info("Timezone repair finished", "updated", updated, "failed", failed, "error", lastErr)
}

// Cancel stops the running repair job, if any.
func (m *Manager) Cancel() {
	if m == nil {
		return
	}
	m.mu.Lock()
	cancel := m.cancel
	m.mu.Unlock()
	if cancel != nil {
		cancel()
	}
}

// Close prevents new jobs and waits for any in-flight job to stop.
func (m *Manager) Close() {
	if m == nil {
		return
	}
	m.mu.Lock()
	m.closed = true
	cancel := m.cancel
	done := m.done
	m.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	if done != nil {
		<-done
	}
}
