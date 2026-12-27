package app

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"warreth.dev/gphotos2immich/pkg/config"
	"warreth.dev/gphotos2immich/pkg/googlephotos"
	"warreth.dev/gphotos2immich/pkg/gphotosweb"
	"warreth.dev/gphotos2immich/pkg/immich"
	"warreth.dev/gphotos2immich/pkg/notify"
	"warreth.dev/gphotos2immich/pkg/privateimport"
	"warreth.dev/gphotos2immich/pkg/progress"
	"warreth.dev/gphotos2immich/pkg/redact"
	"warreth.dev/gphotos2immich/pkg/state"
	"warreth.dev/gphotos2immich/pkg/syncback"
	"warreth.dev/gphotos2immich/pkg/tzrepair"
	"warreth.dev/gphotos2immich/pkg/upload"
)

type App struct {
	Cfg            *config.Config
	Client         *immich.Client
	GPClient       *googlephotos.Client
	Logger         *slog.Logger
	State          *state.SyncState
	UploadState    *upload.State
	SyncBack       *syncback.Service
	PrivateImport  *privateimport.Manager
	TimezoneRepair *tzrepair.Manager
	Notifier       *notify.Service
	ImmichUserID   string
	syncCh         chan struct{}
	descriptionCh  chan descriptionUpdate
	configCh       chan struct{}
	cfgMu          sync.RWMutex
}

type descriptionUpdate struct {
	client          *immich.Client
	assetID         string
	description     string
	takenAt         time.Time
	hasTimezone     bool
	isVideo         bool
	waitForMetadata bool
	force           bool
}

func New(cfg *config.Config) (*App, error) {
	// Register the connection secrets before the first log line so every
	// handler created here masks them by default.
	redact.SetSecrets(cfg.SensitiveValues())
	level := slog.LevelInfo
	if cfg.Debug {
		level = slog.LevelDebug
	}
	logger := newLogger(os.Stdout, level)
	workers := cfg.Workers
	if workers < 1 {
		workers = 1
	}
	client := immich.NewClient(cfg.ApiURL, cfg.EffectiveApiKey(), workers)
	gpClient := googlephotos.NewClient(logger, workers)

	// Initialize persistent dedup state and media temp directory
	dataDir := cfg.DataDir
	if dataDir == "" {
		dataDir = "./data"
	}
	tmpDir := filepath.Join(dataDir, "tmp")
	googlephotos.CleanupTempDir(tmpDir)
	gpClient.SetTempDir(tmpDir)
	syncState := state.New(filepath.Join(dataDir, "sync-state.json"))
	if err := syncState.Load(); err != nil {
		logger.Warn("Failed to load sync state, starting fresh", "error", err)
	}
	logger.Info("Loaded persistent dedup state", "entries", syncState.Count())

	application := &App{
		Cfg:           cfg,
		Client:        client,
		GPClient:      gpClient,
		Logger:        logger,
		State:         syncState,
		syncCh:        make(chan struct{}, 1),
		descriptionCh: make(chan descriptionUpdate, 10000),
		configCh:      make(chan struct{}, 1),
	}
	webClient := gphotosweb.NewClient(cfg.EffectiveWebCookiesFile())
	uploadState := upload.NewState(filepath.Join(dataDir, "upload-state.json"))
	if err := uploadState.Load(); err != nil {
		logger.Warn("Could not load upload state", "error", err)
	}
	application.UploadState = uploadState
	application.Notifier = notify.New(client, cfg.Notifications, logger)
	application.applyNotificationTarget(cfg)
	application.SyncBack = newSyncBackWithState(cfg, syncState, uploadState, logger, application.Notifier, webClient)
	application.PrivateImport = privateimport.NewManager(&privateimport.Service{
		Web:         webClient,
		Immich:      client,
		State:       syncState,
		Logger:      logger,
		StagingRoot: filepath.Join(dataDir, "private-staging"),
	})
	application.TimezoneRepair = tzrepair.NewManager(filepath.Join(dataDir, "timezone-repair.json"), workers, logger)
	return application, nil
}

// newLogger builds the application logger with the short time format and the
// secret redaction used by every service.
func newLogger(w io.Writer, level slog.Level) *slog.Logger {
	opts := &slog.HandlerOptions{
		Level: level,
		ReplaceAttr: func(groups []string, a slog.Attr) slog.Attr {
			if a.Key == slog.LevelKey {
				return slog.Attr{}
			}
			if a.Key == slog.TimeKey {
				t := a.Value.Time()
				return slog.String(slog.TimeKey, t.Format("15:04:05"))
			}
			return redact.ReplaceAttr(groups, a)
		},
	}
	return slog.New(slog.NewTextHandler(w, opts))
}

// Config returns the current configuration. A caller may keep the pointer for
// the duration of one operation: UpdateConfig replaces the pointer instead of
// mutating the previous value.
func (a *App) Config() *config.Config {
	if a == nil {
		return nil
	}
	a.cfgMu.RLock()
	defer a.cfgMu.RUnlock()
	return a.Cfg
}

// UpdateConfig applies settings that do not need a restart. The changed
// pointer is published first; dependent services are updated afterwards so
// they never observe a half-applied configuration.
func (a *App) UpdateConfig(cfg *config.Config) {
	if a == nil || cfg == nil {
		return
	}
	// A rotated key or token must be redacted immediately, before any service
	// logs a request that uses it.
	redact.SetSecrets(cfg.SensitiveValues())
	a.cfgMu.Lock()
	a.Cfg = cfg
	a.cfgMu.Unlock()

	if a.SyncBack != nil {
		a.SyncBack.SetAccounts(cfg.Accounts, cfg.GoogleUpload.StrictAccountMatching)
	}
	if a.Notifier != nil {
		a.Notifier.SetConfig(cfg.Notifications)
	}
	a.applyNotificationTarget(cfg)

	select {
	case a.configCh <- struct{}{}:
	default:
	}
}

// NeedsRestart reports whether a change to one of the connection-level fields
// requires rebuilding the app. The upload thread count is fixed when the
// uploader is built, so it also needs a restart. Everything else is applied
// live.
func NeedsRestart(old, new *config.Config) bool {
	if old == nil || new == nil {
		return true
	}
	if old.ApiURL != new.ApiURL || old.EffectiveApiKey() != new.EffectiveApiKey() || old.DataDir != new.DataDir {
		return true
	}
	if old.GoogleUpload.GotohpBinary != new.GoogleUpload.GotohpBinary ||
		old.GoogleUpload.GotohpConfig != new.GoogleUpload.GotohpConfig ||
		old.GoogleUpload.WebCookiesFile != new.GoogleUpload.WebCookiesFile ||
		old.GoogleUpload.Threads != new.GoogleUpload.Threads {
		return true
	}
	return false
}

// applyNotificationTarget points the notifier at the configured Immich account
// or, when no account is selected, at the primary profile.
func (a *App) applyNotificationTarget(cfg *config.Config) {
	if a == nil || a.Notifier == nil {
		return
	}
	if cfg == nil {
		a.Notifier.SetImmichTarget(nil, "")
		return
	}
	wanted := strings.TrimSpace(cfg.Notifications.ImmichAccountID)
	if wanted == "" {
		a.cfgMu.RLock()
		userID := a.ImmichUserID
		a.cfgMu.RUnlock()
		a.Notifier.SetImmichTarget(a.Client, userID)
		return
	}
	for _, acc := range cfg.Accounts {
		if !strings.EqualFold(strings.TrimSpace(acc.ID), wanted) &&
			!strings.EqualFold(strings.TrimSpace(acc.ImmichUserID), wanted) {
			continue
		}
		key := strings.TrimSpace(acc.ImmichAPIKey)
		if key == "" {
			a.Notifier.SetImmichTarget(nil, "")
			return
		}
		a.Notifier.SetImmichTarget(immich.NewClient(cfg.ApiURL, key, 1), strings.TrimSpace(acc.ImmichUserID))
		return
	}
	a.Notifier.SetImmichTarget(nil, "")
}

// StartSyncBack starts the automatic backward upload schedule. The schedule
// reads the live configuration on every tick, so it is always started and the
// GoogleUpload.Enabled switch inside the tick controls the work.
func (a *App) StartSyncBack(ctx context.Context) {
	if a.SyncBack == nil {
		return
	}
	a.SyncBack.StartSchedule(ctx, a.Config, 15*time.Minute)
}

// TriggerSync requests an immediate sync of all albums outside the schedule
func (a *App) TriggerSync() {
	select {
	case a.syncCh <- struct{}{}:
	default:
	}
}

// queueDescription schedules an asset metadata update without blocking the
// upload workers. Immich v3 ignores the description field on upload and its
// metadata-extraction job can overwrite a description or timezone written too
// early, so updates are applied asynchronously after extraction has finished.
func (a *App) queueDescription(update descriptionUpdate) {
	hasDate := update.hasTimezone && !update.takenAt.IsZero()
	if update.assetID == "" || (update.description == "" && !hasDate) {
		return
	}
	select {
	case a.descriptionCh <- update:
	default:
		a.Logger.Warn("Description update queue is full, skipping", "asset_id", update.assetID)
	}
}

func (a *App) descriptionWorker(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case update := <-a.descriptionCh:
			a.applyDescriptionUpdate(ctx, update)
		}
	}
}

func isPermissionError(err error) bool {
	var httpErr *immich.HTTPError
	return errors.As(err, &httpErr) && httpErr.StatusCode == http.StatusForbidden
}

func needsUploadTimezoneFix(asset *immich.Asset, takenAt time.Time, isVideo bool) bool {
	if asset == nil || takenAt.IsZero() {
		return false
	}
	tz := strings.TrimSpace(asset.ExifInfo.TimeZone)
	if tz == "" {
		return true
	}
	_, offsetSec := takenAt.Zone()
	if (isVideo || asset.Type == "VIDEO") && offsetSec != 0 && immich.IsUTCTimeZone(tz) {
		return true
	}
	return false
}

func (a *App) applyDescriptionUpdate(ctx context.Context, update descriptionUpdate) {
	client := update.client
	if client == nil {
		client = a.Client
	}
	var fetched *immich.Asset
	if update.waitForMetadata {
		deadline := time.Now().Add(30 * time.Second)
		for {
			asset, err := client.GetAsset(ctx, update.assetID)
			if err == nil {
				fetched = asset
				if asset.HasMetadata {
					break
				}
			}
			var httpErr *immich.HTTPError
			if errors.As(err, &httpErr) && httpErr.StatusCode == http.StatusNotFound {
				return
			}
			if time.Now().After(deadline) {
				break
			}
			select {
			case <-ctx.Done():
				return
			case <-time.After(500 * time.Millisecond):
			}
		}
	}

	if fetched == nil && (!update.force || update.hasTimezone) {
		if asset, err := client.GetAsset(ctx, update.assetID); err == nil {
			fetched = asset
		}
	}

	payload := immich.AssetMetadataUpdate{Description: update.description}
	if !update.force && payload.Description != "" && fetched != nil {
		current := fetched.ExifInfo.Description
		if current != "" && current != payload.Description && !strings.Contains(current, "Source Album:") {
			a.Logger.Debug("Leaving user-edited description untouched", "asset_id", update.assetID)
			payload.Description = ""
		}
	}

	if update.hasTimezone && !update.takenAt.IsZero() && needsUploadTimezoneFix(fetched, update.takenAt, update.isVideo) {
		payload.DateTimeOriginal = immich.FormatDateTimeOriginal(update.takenAt)
	}

	if payload.Description == "" && payload.DateTimeOriginal == "" {
		return
	}

	if err := client.UpdateAssetMetadata(ctx, update.assetID, payload); err != nil {
		if isPermissionError(err) {
			a.Logger.Warn("Immich API key is missing the asset.update permission; descriptions, timezones and live-photo links cannot be updated",
				"asset_id", update.assetID, "error", err)
			return
		}
		a.Logger.Warn("Failed to update asset metadata", "asset_id", update.assetID, "error", err)
	}
}

func (a *App) queueUploadDescription(cfg *config.Config, client *immich.Client, assetID, description string, p googlephotos.Photo, isVideo, isDup bool) {
	if assetID == "" {
		return
	}
	hasDate := p.HasTimezone && !p.TakenAt.IsZero()
	if description == "" && !hasDate {
		return
	}
	if isDup && (cfg == nil || !cfg.UpdateExistingMetadata) {
		return
	}
	a.queueDescription(descriptionUpdate{
		client:          client,
		assetID:         assetID,
		description:     description,
		takenAt:         p.TakenAt,
		hasTimezone:     hasDate && !isDup,
		isVideo:         isVideo,
		waitForMetadata: !isDup,
		force:           !isDup,
	})
}

func (a *App) maybeQueueDescription(cfg *config.Config, client *immich.Client, assetID string, p googlephotos.Photo, albumTitle, albumURL string, globalAssets, albumAssets *immich.AssetIndex) {
	if cfg == nil || !cfg.UpdateExistingMetadata || assetID == "" {
		return
	}
	description := buildDescription(p, albumTitle, albumURL)
	if description == "" {
		return
	}
	if albumAssets != nil {
		if current, ok := albumAssets.Descriptions[assetID]; ok && descriptionAlreadySet(current, p.Photographer) {
			return
		}
	}
	if globalAssets != nil {
		if current, ok := globalAssets.Descriptions[assetID]; ok && descriptionAlreadySet(current, p.Photographer) {
			return
		}
	}
	a.queueDescription(descriptionUpdate{
		client:      client,
		assetID:     assetID,
		description: description,
	})
}

func descriptionAlreadySet(current, photographer string) bool {
	if current == "" {
		return false
	}
	if !strings.Contains(current, "Source Album:") {
		// A custom caption is left untouched by updateExistingMetadata.
		return true
	}
	if photographer == "" {
		return true
	}
	return strings.Contains(current, "Photographer: "+photographer)
}

func buildDescription(p googlephotos.Photo, albumTitle, albumURL string) string {
	parts := make([]string, 0, 3)
	if p.Description != "" {
		parts = append(parts, p.Description)
	}
	if p.Photographer != "" {
		parts = append(parts, "Photographer: "+p.Photographer)
	}
	parts = append(parts, fmt.Sprintf("Source Album: %s (%s)", albumTitle, albumURL))
	return strings.Join(parts, "\n\n")
}

const (
	immichConnectInitialDelay = 2 * time.Second
	immichConnectMaxDelay     = 30 * time.Second
)

// waitForImmich waits for Immich to accept requests. The sync container is
// often started at the same time as Immich, which then still needs to boot, so
// connection failures are retried with backoff instead of aborting startup.
// Client errors (bad API key, wrong URL) are returned immediately because
// retrying them cannot succeed.
func (a *App) waitForImmich(ctx context.Context) (string, string, error) {
	delay := immichConnectInitialDelay
	for attempt := 1; ; attempt++ {
		id, name, err := a.Client.GetUser(ctx)
		if err == nil {
			return id, name, nil
		}
		if ctx.Err() != nil {
			return "", "", ctx.Err()
		}
		if isPermanentImmichError(err) {
			return "", "", err
		}

		a.Logger.Warn("Immich is not reachable yet, retrying",
			"attempt", attempt,
			"retry_in", delay.Round(time.Second),
			"error", err,
		)

		select {
		case <-ctx.Done():
			return "", "", ctx.Err()
		case <-time.After(delay):
		}

		delay *= 2
		if delay > immichConnectMaxDelay {
			delay = immichConnectMaxDelay
		}
	}
}

// isPermanentImmichError reports whether retrying the request cannot help,
// for example when the API key is rejected or the API URL does not exist.
func isPermanentImmichError(err error) bool {
	var httpErr *immich.HTTPError
	if !errors.As(err, &httpErr) {
		return false
	}
	return httpErr.StatusCode >= 400 &&
		httpErr.StatusCode < 500 &&
		httpErr.StatusCode != http.StatusTooManyRequests
}

func (a *App) Run(ctx context.Context) error {
	cfg := a.Config()
	a.Logger.Info("Starting Immich Sync", "dedup_mode", cfg.EffectiveDedupMode())

	id, name, err := a.waitForImmich(ctx)
	if err != nil {
		if ctx.Err() != nil {
			a.Logger.Info("Shutdown requested, stopping sync loop")
			return nil
		}
		return fmt.Errorf("failed to connect to Immich: %w", err)
	}
	a.Logger.Info("Connected to Immich", "user_id", id, "name", name)
	a.cfgMu.Lock()
	a.ImmichUserID = id
	a.cfgMu.Unlock()
	a.applyNotificationTarget(a.Config())
	progress.AddEvent("info", "system", "Connected to Immich", map[string]any{"name": name})

	if len(cfg.GooglePhotos) == 0 {
		a.Logger.Warn("No albums configured; waiting for an album to be added")
	}

	// Description updates are applied asynchronously so a slow metadata
	// extraction job never blocks the upload workers.
	for i := 0; i < 4; i++ {
		go a.descriptionWorker(ctx)
	}

	// Initialize schedule - all albums due immediately
	nextRun := make(map[string]time.Time)
	intervals := make(map[string]string, len(cfg.GooglePhotos))
	nowStart := time.Now()
	for _, ac := range cfg.GooglePhotos {
		nextRun[ac.URL] = nowStart
		intervals[ac.URL] = ac.SyncInterval
	}
	progress.SetScheduleTimes(time.Time{}, nowStart)

	for {
		// Check for shutdown between cycles
		select {
		case <-ctx.Done():
			a.Logger.Info("Shutdown requested, stopping sync loop")
			return nil
		default:
		}

		cfg = a.Config()
		if cfg == nil {
			cfg = &config.Config{}
		}
		// Pick up albums and intervals saved while the app was running. New
		// albums run immediately; removed albums stop being scheduled.
		current := make(map[string]bool, len(cfg.GooglePhotos))
		for _, ac := range cfg.GooglePhotos {
			current[ac.URL] = true
			if _, ok := nextRun[ac.URL]; !ok {
				nextRun[ac.URL] = time.Now()
			}
			if previous, ok := intervals[ac.URL]; ok && previous != ac.SyncInterval {
				// The interval changed while the app was running. Run the album
				// now and apply the new interval from this completion.
				nextRun[ac.URL] = time.Now()
			}
			intervals[ac.URL] = ac.SyncInterval
		}
		for url := range nextRun {
			if !current[url] {
				delete(nextRun, url)
				delete(intervals, url)
			}
		}

		albumWorkers := cfg.AlbumWorkers
		if albumWorkers < 1 {
			albumWorkers = 1
		}

		// Collect albums due for sync and find earliest next run
		var due []config.GooglePhotosConfig
		earliest := time.Now().Add(24 * time.Hour)

		for _, ac := range cfg.GooglePhotos {
			if !time.Now().Before(nextRun[ac.URL]) {
				due = append(due, ac)
			} else if nextRun[ac.URL].Before(earliest) {
				earliest = nextRun[ac.URL]
			}
		}

		if len(due) > 0 {
			fullCycle := len(due) == len(cfg.GooglePhotos)
			a.TimezoneRepair.BeginScan(fullCycle)
			progress.BeginCycle(len(due))
			a.Logger.Info("Processing due albums", "count", len(due), "album_workers", albumWorkers)

			// Share read-only caches within a cycle, keyed by the actual
			// API key so different owners never share album or dedup caches.
			owners := make(map[string]*importOwner)
			sem := make(chan struct{}, albumWorkers)
			var wg sync.WaitGroup
			resultsCh := make(chan albumRunResult, len(due))
			for _, ac := range due {
				client, err := a.immichClientFor(cfg, ac)
				if err != nil {
					label := redact.AlbumLabel(ac.AlbumName, ac.URL)
					progress.FailAlbum(label, err)
					resultsCh <- albumRunResult{Album: label, Err: err}
					continue
				}
				owner := owners[client.APIKey]
				if owner == nil {
					owner = &importOwner{client: client}
					owners[client.APIKey] = owner
				}
				wg.Add(1)
				go func(ac config.GooglePhotosConfig, owner *importOwner) {
					defer wg.Done()
					sem <- struct{}{}
					defer func() { <-sem }()
					owner.once.Do(func() { a.loadImportOwner(ctx, owner, id) })
					resultsCh <- a.processAlbum(ctx, cfg, ac, owner)
				}(ac, owner)
			}
			wg.Wait()
			close(resultsCh)

			var added, skipped, failed int
			var failedAlbums []string
			for result := range resultsCh {
				added += result.Added
				skipped += result.Skipped
				failed += result.Failed
				if result.Err != nil {
					failedAlbums = append(failedAlbums, redact.String(fmt.Sprintf("%s: %v", result.Album, result.Err)))
				}
			}
			if a.Notifier != nil {
				if len(failedAlbums) > 0 || failed > 0 {
					description := fmt.Sprintf("%d added, %d skipped, %d failed.", added, skipped, failed)
					if len(failedAlbums) > 0 {
						shown := failedAlbums
						if len(shown) > 3 {
							shown = shown[:3]
						}
						description += " " + strings.Join(shown, "; ")
					}
					a.Notifier.Send(ctx, notify.EventSyncFailed, "error",
						"gPhotos2Immich sync failed", description,
						map[string]any{"added": added, "skipped": skipped, "failed": failed})
				} else if added > 0 {
					a.Notifier.Send(ctx, notify.EventImportComplete, "success",
						"gPhotos2Immich import complete",
						fmt.Sprintf("Added %d photos from %d albums.", added, len(due)),
						map[string]any{"added": added, "albums": len(due)})
				}
			}
			progress.FinishCycle(added, skipped, failed, len(failedAlbums))
			a.TimezoneRepair.FinishScan(fullCycle && len(failedAlbums) == 0)

			// Schedule next runs and record completion
			nowCompleted := time.Now()
			nextEarliest := nowCompleted.Add(24 * time.Hour)
			for _, ac := range due {
				interval, err := time.ParseDuration(ac.SyncInterval)
				if err != nil || interval <= 0 {
					interval = 24 * time.Hour
				}
				nextRun[ac.URL] = nowCompleted.Add(interval)
				a.Logger.Info("Scheduled next sync", "album", redact.AlbumLabel(ac.AlbumName, ac.URL), "next_run", nextRun[ac.URL].Format("15:04:05"))
			}
			for _, nr := range nextRun {
				if nr.Before(nextEarliest) {
					nextEarliest = nr
				}
			}
			progress.SetScheduleTimes(nowCompleted, nextEarliest)
			continue
		}

		// Wait until the next album is due or context cancellation
		waitDuration := time.Until(earliest)
		if waitDuration < time.Second {
			waitDuration = time.Second
		}
		a.Logger.Debug("Waiting for next sync cycle", "wait", waitDuration.Round(time.Second))

		select {
		case <-ctx.Done():
			a.Logger.Info("Shutdown requested, stopping sync loop")
			return nil
		case <-a.configCh:
			a.Logger.Debug("Configuration changed, refreshing schedule")
			continue
		case <-a.syncCh:
			a.Logger.Info("Sync triggered manually, running all albums immediately")
			progress.AddEvent("info", "system", "Sync triggered manually", nil)
			now := time.Now()
			if latest := a.Config(); latest != nil {
				for _, ac := range latest.GooglePhotos {
					nextRun[ac.URL] = now
				}
			}
		case <-time.After(waitDuration):
		}
	}
}

type processResult struct {
	ID              string
	WasUploaded     bool
	Error           error
	BytesDownloaded int64
	BytesUploaded   int64
}

// immichClientFor uses the explicit import account if one was selected.
// An unavailable explicit account must not silently redirect imports to another user.
func (a *App) immichClientFor(cfg *config.Config, ac config.GooglePhotosConfig) (*immich.Client, error) {
	wanted := strings.TrimSpace(ac.ImmichAccountID)
	if wanted == "" {
		return a.Client, nil
	}
	if cfg == nil {
		return nil, fmt.Errorf("selected Immich import account has no configured API key")
	}
	for _, acc := range cfg.Accounts {
		if !strings.EqualFold(strings.TrimSpace(acc.ID), wanted) &&
			!strings.EqualFold(strings.TrimSpace(acc.ImmichUserID), wanted) {
			continue
		}
		key := strings.TrimSpace(acc.ImmichAPIKey)
		if key == "" {
			break
		}
		if a.Client != nil && key == a.Client.APIKey {
			return a.Client, nil
		}
		workers := cfg.Workers
		if workers < 1 {
			workers = 1
		}
		return immich.NewClient(cfg.ApiURL, key, workers), nil
	}
	return nil, fmt.Errorf("selected Immich import account has no configured API key")
}

type importOwner struct {
	once         sync.Once
	client       *immich.Client
	id           string
	scope        string
	albums       []immich.Album
	albumListErr error
	assets       *immich.AssetIndex
	err          error
}

func (a *App) loadImportOwner(ctx context.Context, owner *importOwner, primaryID string) {
	owner.id = primaryID
	if owner.client != a.Client {
		owner.id, _, owner.err = owner.client.GetUserOnce(ctx)
	}
	if owner.err == nil && owner.id == "" {
		owner.err = fmt.Errorf("Immich did not return an import owner ID")
	}
	if owner.err != nil {
		return
	}
	owner.scope = fmt.Sprintf("%x", sha256.Sum256([]byte(owner.client.CanonicalAPIURL()+"\x00"+owner.id)))
	owner.albums, owner.albumListErr = owner.client.GetAlbums(ctx)
	assets, err := owner.client.SearchAssets(ctx, "gphotos2immich-go", owner.id)
	if err != nil {
		a.Logger.Warn("Failed to fetch global assets for import owner, dedup state will be trusted without verification", "error", err)
	} else {
		a.Logger.Debug("Pre-fetched global assets from Immich", "count", assets.Count)
		if stateCount := a.State.Count(); stateCount > 0 && assets.Count*2 < stateCount {
			a.Logger.Warn("Global asset search returned far fewer assets than the local dedup state; some state entries may look missing",
				"state_entries", stateCount, "global_assets", assets.Count)
		}
		owner.assets = assets
	}
}

// resolveAlbumID finds or creates the Immich album for a given config entry.
func (a *App) resolveAlbumID(ctx context.Context, ac config.GooglePhotosConfig, albumTitle string, logger *slog.Logger, owner *importOwner) (string, error) {
	if ac.ImmichAlbumID != "" {
		return ac.ImmichAlbumID, nil
	}
	if owner.albumListErr != nil {
		return "", fmt.Errorf("list Immich albums: %w", owner.albumListErr)
	}
	wanted := strings.TrimSpace(albumTitle)
	for _, album := range owner.albums {
		if album.Shared || (owner.id != "" && album.OwnerID != "" && album.OwnerID != owner.id) {
			continue
		}
		if strings.EqualFold(strings.TrimSpace(album.AlbumName), wanted) {
			return album.Id, nil
		}
	}
	logger.Info("Creating Immich album", "title", albumTitle)
	newAlbum, err := owner.client.CreateAlbum(ctx, albumTitle)
	if err != nil {
		return "", fmt.Errorf("create Immich album: %w", err)
	}
	if newAlbum.Id == "" {
		return "", fmt.Errorf("create Immich album: empty album ID")
	}
	return newAlbum.Id, nil
}

// prefetchAlbumAssets fetches existing assets from an Immich album for deduplication.
func (a *App) prefetchAlbumAssets(ctx context.Context, albumID string, owner *importOwner) (*immich.AssetIndex, error) {
	album, err := owner.client.GetAlbum(ctx, albumID)
	if err != nil {
		return nil, fmt.Errorf("read Immich album: %w", err)
	}
	index := immich.NewAssetIndex()
	for _, asset := range album.Assets {
		// Index checksums across all album assets (including other users in a
		// shared Immich album) so sync-back originals are never duplicated.
		index.AddChecksum(asset.Checksum, asset.Id)
		if owner.id == "" || asset.OwnerID == "" || asset.OwnerID == owner.id {
			index.Add(asset.Id, asset.OriginalFileName, asset.Type, "")
			if asset.Description != "" {
				index.Descriptions[asset.Id] = asset.Description
			}
			index.Meta[asset.Id] = immich.AssetMeta{
				Type:             asset.Type,
				FileCreatedAt:    asset.FileCreatedAt,
				LocalDateTime:    asset.LocalDateTime,
				DateTimeOriginal: asset.DateTimeOriginal,
				TimeZone:         asset.TimeZone,
			}
		}
	}
	return index, nil
}

type albumRunResult struct {
	Album   string
	Added   int
	Skipped int
	Failed  int
	Err     error
}

func (a *App) processAlbum(ctx context.Context, cfg *config.Config, ac config.GooglePhotosConfig, owner *importOwner) albumRunResult {
	logger := a.Logger.With("album_ref", redact.Ref(ac.URL))
	logger.Info("Syncing Google Photos Album")
	label := redact.AlbumLabel(ac.AlbumName, ac.URL)
	if owner.err != nil {
		progress.FailAlbum(label, owner.err)
		return albumRunResult{Album: label, Err: owner.err}
	}

	progress.SetAlbumPhase(label, "scraping", "Fetching Google Photos album...")
	album, err := googlephotos.ScrapeAlbumWithProgress(ctx, a.GPClient, ac.URL, func(page, items int) {
		progress.SetAlbumPhase(label, "scraping", fmt.Sprintf("Fetching page %d (%d items)...", page+1, items))
	})
	if err != nil {
		logger.Error("Error scraping album", "error", err)
		progress.FailAlbum(label, err)
		return albumRunResult{Album: label, Err: err}
	}

	albumTitle := album.Title
	if ac.AlbumName != "" {
		albumTitle = ac.AlbumName
	}
	if albumTitle != "" && albumTitle != label {
		progress.RenameAlbum(label, albumTitle)
	}

	return a.importAlbum(ctx, cfg, ac, owner, album, logger)
}

func (a *App) importAlbum(ctx context.Context, cfg *config.Config, ac config.GooglePhotosConfig, owner *importOwner, album *googlephotos.Album, logger *slog.Logger) albumRunResult {
	if cfg == nil {
		cfg = &config.Config{}
	}
	albumTitle := album.Title
	if ac.AlbumName != "" {
		albumTitle = ac.AlbumName
	}
	logger.Info("Found photos in album", "count", len(album.Photos), "title", albumTitle)

	if len(album.Photos) == 0 {
		logger.Info("No photos found, skipping")
		progress.FinishAlbum(albumTitle, 0, 0, 0)
		return albumRunResult{Album: albumTitle}
	}

	progress.SetAlbumPhase(albumTitle, "matching", "Checking existing Immich photos...")
	albumId, err := a.resolveAlbumID(ctx, ac, albumTitle, logger, owner)
	if err != nil {
		logger.Error("Error resolving album", "error", err)
		progress.FailAlbum(albumTitle, err)
		return albumRunResult{Album: albumTitle, Err: err}
	}
	existingFiles, err := a.prefetchAlbumAssets(ctx, albumId, owner)
	if err != nil {
		logger.Warn("Failed to fetch album details", "error", err)
		progress.FailAlbum(albumTitle, err)
		return albumRunResult{Album: albumTitle, Err: err}
	}
	globalAssets := owner.assets

	globalCount := 0
	if globalAssets != nil {
		globalCount = globalAssets.Count
	}
	logger.Debug("Dedup cache loaded", "album_assets", existingFiles.Count, "global_assets", globalCount)

	var newAssetIds []string

	total := len(album.Photos)
	processed := 0
	added := 0
	skipped := 0
	failed := 0
	progress.StartAlbum(albumTitle, total)

	numWorkers := cfg.Workers
	if numWorkers < 1 {
		numWorkers = 1
	}
	if numWorkers > total {
		numWorkers = total
	}

	logger.Debug("Processing items", "total_items", total, "workers", numWorkers)

	// Create and start progress tracker
	tracker := progress.New(albumTitle, total, cfg.Debug)
	tracker.Start()

	jobs := make(chan googlephotos.Photo, numWorkers*2)
	results := make(chan processResult, numWorkers*2)
	var wg sync.WaitGroup

	for w := 0; w < numWorkers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for p := range jobs {
				id, uploaded, bytesDown, bytesUp, err := a.processItem(ctx, cfg, owner, p, albumTitle, ac.URL, existingFiles)
				results <- processResult{ID: id, WasUploaded: uploaded, Error: err, BytesDownloaded: bytesDown, BytesUploaded: bytesUp}
			}
		}()
	}

	// Feed jobs with context cancellation support
	go func() {
		defer close(jobs)
		for _, p := range album.Photos {
			select {
			case <-ctx.Done():
				return
			case jobs <- p:
			}
		}
	}()

	// Close results after all workers finish
	go func() {
		wg.Wait()
		close(results)
	}()

	// Stream results, flushing new assets to album every 10%
	flushInterval := total / 10
	if flushInterval < 1 {
		flushInterval = 1
	}
	flush := func(ids []string) ([]string, error) {
		if albumId == "" || len(ids) == 0 {
			return nil, nil
		}
		err := owner.client.AddAssetsToAlbum(ctx, albumId, ids)
		if err == nil {
			return nil, nil
		}
		logger.Error("Error adding assets to album", "error", err)
		var membership *immich.AlbumMembershipError
		if errors.As(err, &membership) {
			return membership.Pending, err
		}
		return ids, err
	}
	var failedMembership []string

	for res := range results {
		processed++
		wasFailed := false
		wasSkipped := false
		wasAdded := false

		if res.Error != nil {
			logger.Error("Failed to process item", "error", res.Error)
			failed++
			wasFailed = true
		} else {
			if res.WasUploaded {
				added++
				wasAdded = true
			} else {
				skipped++
				wasSkipped = true
			}
			if res.ID != "" {
				newAssetIds = append(newAssetIds, res.ID)
			}
		}

		// Update progress tracker
		tracker.RecordItem(res.BytesDownloaded, res.BytesUploaded, wasAdded, wasSkipped, wasFailed)
		progress.RecordImportBytes(albumTitle, wasAdded, wasSkipped, wasFailed, res.BytesDownloaded, res.BytesUploaded)

		// Keep failed IDs until finalization without holding up later batches.
		if processed%flushInterval == 0 {
			pending, _ := flush(newAssetIds)
			failedMembership = append(failedMembership, pending...)
			newAssetIds = newAssetIds[:0]
		}

		// Log progress every 100 items in debug mode
		if cfg.Debug && processed%100 == 0 {
			logger.Debug("Progress", "processed", processed, "total", total, "added", added, "skipped", skipped, "failed", failed)
		}
	}

	// Stop tracker and print final summary
	tracker.Stop()

	// Final flush retries any IDs that failed during incremental flushes.
	_, membershipErr := flush(append(failedMembership, newAssetIds...))
	if cfg.Debug {
		logger.Info("Sync finished", "added", added, "skipped", skipped, "failed", failed, "total", processed)
	}

	// Persist dedup state to disk after each album
	if err := a.State.Save(); err != nil {
		logger.Warn("Failed to save dedup state", "error", err)
	}

	result := albumRunResult{Album: albumTitle, Added: added, Skipped: skipped, Failed: failed}
	if ctx.Err() != nil {
		result.Err = ctx.Err()
		progress.FailAlbum(albumTitle, result.Err)
	} else if membershipErr != nil {
		result.Err = fmt.Errorf("album membership incomplete: %w", membershipErr)
		progress.FailAlbum(albumTitle, result.Err)
	} else {
		progress.FinishAlbum(albumTitle, added, skipped, failed)
	}
	return result
}

func assetMetaFromIndexes(assetID string, globalAssets, albumAssets *immich.AssetIndex) immich.AssetMeta {
	if globalAssets != nil {
		if meta, ok := globalAssets.Meta[assetID]; ok {
			return meta
		}
	}
	if albumAssets != nil {
		if meta, ok := albumAssets.Meta[assetID]; ok {
			return meta
		}
	}
	return immich.AssetMeta{}
}

func (a *App) processItem(ctx context.Context, cfg *config.Config, owner *importOwner, p googlephotos.Photo, albumTitle, albumURL string, albumAssets *immich.AssetIndex) (string, bool, int64, int64, error) {
	if cfg == nil {
		cfg = &config.Config{}
	}
	client := owner.client
	globalAssets := owner.assets
	isPrimaryOwner := client == a.Client
	safeId := strings.ReplaceAll(p.ID, "/", "_")
	safeId = strings.ReplaceAll(safeId, ":", "_")
	baseName := fmt.Sprintf("gp_%s", safeId)
	stateKey := baseName
	if owner.scope != "" {
		stateKey = "asset/" + owner.scope + "/" + baseName
	}
	isVideoItem := p.IsVideo
	if isVideoItem && cfg.SkipVideos {
		a.Logger.Debug("Skipping video item", "id", p.ID)
		return "", false, 0, 0, nil
	}

	// Album-level dedup: the album is fetched fresh from Immich, so a hit here
	// is authoritative even when the persistent state is stale.
	if assetId, exists := findIndexedAsset(albumAssets, baseName, isVideoItem); exists {
		a.Logger.Debug("Asset already in album (Immich album lookup)", "id", assetId, "filename", baseName)
		a.State.Set(stateKey, assetId)
		a.TimezoneRepair.Record(client, assetId, albumTitle, p, assetMetaFromIndexes(assetId, globalAssets, albumAssets))
		a.maybeQueueDescription(cfg, client, assetId, p, albumTitle, albumURL, globalAssets, albumAssets)
		return "", false, 0, 0, nil
	}

	// Global dedup: assets uploaded by this tool, including compressed
	// replacements whose filename carries a ".cmp" marker.
	if assetId, exists := findIndexedAsset(globalAssets, baseName, isVideoItem); exists {
		a.Logger.Debug("Asset exists in Immich (global search), adding to album", "id", assetId, "filename", baseName)
		a.State.Set(stateKey, assetId)
		a.TimezoneRepair.Record(client, assetId, albumTitle, p, assetMetaFromIndexes(assetId, globalAssets, albumAssets))
		a.maybeQueueDescription(cfg, client, assetId, p, albumTitle, albumURL, globalAssets, albumAssets)
		return assetId, false, 0, 0, nil
	}

	// Keep original Immich assets on sync-back round-trips: if the same bytes
	// are already in this Immich album (even owned by another user in a shared
	// album), or were uploaded to Google Photos by sync-back, never re-import.
	if p.DedupKey != "" {
		if origID, exists := albumAssets.FindByChecksum(p.DedupKey); exists {
			a.Logger.Debug("Original asset already in Immich album (checksum match), keeping original",
				"id", origID, "filename", baseName)
			return "", false, 0, 0, nil
		}
	}
	if a.UploadState != nil {
		if origID, exists := a.UploadState.HasGoogleMediaKey(p.ID); exists {
			a.Logger.Debug("Skipping item uploaded to Google Photos by sync-back (keeping original Immich asset)",
				"id", origID, "gp_item_id", p.ID)
			return "", false, 0, 0, nil
		}
		if p.DedupKey != "" {
			if origID, exists := a.UploadState.HasChecksum(p.DedupKey); exists {
				a.Logger.Debug("Skipping item uploaded to Google Photos by sync-back (checksum match, keeping original)",
					"id", origID, "gp_item_id", p.ID)
				return "", false, 0, 0, nil
			}
		}
	}
	if p.DedupKey != "" {
		if origID, exists := globalAssets.FindByChecksum(p.DedupKey); exists {
			a.Logger.Debug("Original asset exists in Immich library (checksum match), adding to album",
				"id", origID, "filename", baseName)
			return origID, false, 0, 0, nil
		}
	}

	// Persistent local state catches assets uploaded under a different
	// deviceId/filename. Verify it when the global index is available so
	// deletions and compressed replacements are handled correctly.
	stateAssetID, stateAction := a.resolveStateAsset(cfg, stateKey, baseName, isPrimaryOwner, isVideoItem, globalAssets)
	switch stateAction {
	case stateUse:
		a.Logger.Debug("Asset found in persistent dedup cache", "id", stateAssetID, "filename", baseName)
		a.TimezoneRepair.Record(client, stateAssetID, albumTitle, p, assetMetaFromIndexes(stateAssetID, globalAssets, albumAssets))
		a.maybeQueueDescription(cfg, client, stateAssetID, p, albumTitle, albumURL, globalAssets, albumAssets)
		if albumAssets != nil && albumAssets.IDs[stateAssetID] {
			return "", false, 0, 0, nil
		}
		return stateAssetID, false, 0, 0, nil
	case stateSkip:
		a.Logger.Debug("State asset no longer exists in Immich, skipping (dedupMode=safe)",
			"id", stateAssetID, "filename", baseName)
		return "", false, 0, 0, nil
	case stateReupload:
		a.Logger.Info("State asset is missing from Immich, re-uploading (dedupMode=repair)",
			"old_id", stateAssetID, "filename", baseName)
	case stateReprocess:
		a.Logger.Info("State asset has a different media type, re-processing",
			"old_id", stateAssetID, "filename", baseName, "is_video", isVideoItem)
	}

	a.Logger.Debug("Asset not found in dedup, will download",
		"baseName", baseName,
		"gp_item_id", p.ID,
	)

	if cfg.StrictMetadata && p.TakenAt.IsZero() {
		a.Logger.Warn("Skipping item with missing metadata date",
			"id", p.ID)
		return "", false, 0, 0, nil
	}

	a.Logger.Debug("Downloading item", "id", safeId)
	media, err := googlephotos.DownloadItemMedia(ctx, a.GPClient, p)
	if err != nil {
		return "", false, 0, 0, fmt.Errorf("error downloading item: %w", err)
	}
	defer media.Close()

	primaryPayload := media.Primary
	ext, isVideo := media.Ext, media.Kind == "video"

	bytesDownloaded := primaryPayload.Size()
	if media.Video != nil {
		bytesDownloaded += media.Video.Size()
	}

	// If a type-mismatched state entry turns out to match the media we just
	// downloaded (for example a video whose album metadata said image), keep
	// the existing asset instead of re-uploading it on every sync.
	if stateAssetID != "" && globalAssets != nil && globalAssets.IDs[stateAssetID] {
		downloadedIsVideo := media.Kind == "video"
		stateType := globalAssets.Types[stateAssetID]
		if (downloadedIsVideo && stateType == "VIDEO") || (!downloadedIsVideo && stateType == "IMAGE") {
			a.Logger.Debug("Downloaded media matches existing state asset, skipping upload",
				"id", stateAssetID, "filename", baseName)
			a.maybeQueueDescription(cfg, client, stateAssetID, p, albumTitle, albumURL, globalAssets, albumAssets)
			return stateAssetID, false, bytesDownloaded, 0, nil
		}
	}

	if isVideo && cfg.SkipVideos {
		a.Logger.Debug("Skipping video item", "id", p.ID)
		return "", false, bytesDownloaded, 0, nil
	}

	filename := baseName + ext
	if isVideo {
		a.Logger.Debug("Classified item as video",
			"id", safeId,
			"filename", filename,
			"ext", ext,
		)
	}

	description := buildDescription(p, albumTitle, albumURL)

	if p.TakenAt.IsZero() {
		a.Logger.Warn("Uploading item with missing metadata date (using current time)",
			"id", safeId, "is_video", isVideo)
	}

	// Handle motion photos for images (only inspect bytes when in memory; if an
	// unusually large image spilled to disk, stream it straight through).
	if !isVideo {
		var imagePayload *googlephotos.MediaPayload = primaryPayload
		var videoPayload *googlephotos.MediaPayload
		var isMotion, hadMotionXMP bool
		motionVideoExt := ".mp4"

		if rawData, inMem := primaryPayload.Bytes(); inMem {
			var extractedImg, extractedVid []byte
			extractedImg, extractedVid, isMotion, hadMotionXMP = googlephotos.ExtractMotionPhoto(rawData, a.Logger)
			if isMotion {
				imagePayload = googlephotos.NewMemoryPayload(extractedImg)
				videoPayload = googlephotos.NewMemoryPayload(extractedVid)
			} else if hadMotionXMP {
				sidecarPayload, sidecarExt, sidecarErr := googlephotos.DownloadMotionVideoSidecarPayload(ctx, a.GPClient, p.URL)
				if sidecarErr == nil {
					defer sidecarPayload.Close()
					videoPayload = sidecarPayload
					isMotion = true
					if sidecarExt != "" {
						motionVideoExt = sidecarExt
					}
					a.Logger.Debug("Motion photo sidecar downloaded",
						"id", safeId,
						"video_size", videoPayload.Size(),
					)
				} else {
					a.Logger.Debug("Motion XMP found but sidecar unavailable, stripping XMP flags",
						"id", safeId,
						"error", sidecarErr,
					)
					googlephotos.StripMotionPhotoXMP(extractedImg)
					imagePayload = googlephotos.NewMemoryPayload(extractedImg)
				}
			}
		}

		// Live photos detected via Apple QuickTime sidecar metadata: the
		// video component was already fetched by DownloadItemMedia.
		if !isMotion && !hadMotionXMP && media.Kind == "live" && media.Video != nil {
			videoPayload = media.Video
			isMotion = true
			if media.VideoExt != "" {
				motionVideoExt = media.VideoExt
			}
			a.Logger.Debug("Live photo sidecar downloaded",
				"id", safeId,
				"video_size", videoPayload.Size(),
			)
		}

		if isMotion && videoPayload != nil {
			a.Logger.Debug("Detected motion photo",
				"id", safeId,
				"image_size", imagePayload.Size(),
				"video_size", videoPayload.Size(),
			)

			// Upload the video part first
			videoFilename := baseName + motionVideoExt
			videoId, videoDup, videoErr := client.UploadAssetFromOpener(ctx,
				videoPayload.Open, videoFilename, p.TakenAt, "", immich.UploadOptions{Visibility: "hidden"})
			if videoErr != nil {
				a.Logger.Warn("Failed to upload motion video, uploading image as static photo", "error", videoErr)
			} else if videoDup {
				a.Logger.Debug("Motion video deduplicated by Immich", "filename", videoFilename, "id", videoId)
			}

			// Upload the image linked to the video
			var uploadedId string
			var isDup bool
			if videoId != "" {
				uploadedId, isDup, err = client.UploadAssetFromOpener(ctx,
					imagePayload.Open, filename, p.TakenAt, description, immich.UploadOptions{LivePhotoVideoID: videoId})
			} else {
				uploadedId, isDup, err = client.UploadAssetFromOpener(ctx,
					imagePayload.Open, filename, p.TakenAt, description, immich.UploadOptions{})
			}
			if err != nil {
				return "", false, bytesDownloaded, 0, fmt.Errorf("error uploading %s: %w", filename, err)
			}
			if uploadedId == "" {
				return "", false, bytesDownloaded, 0, fmt.Errorf("upload returned empty ID for %s", filename)
			}
			// Only apply the live photo link for deduplicated assets, since UploadAssetWithLive
			// already applied it during the initial upload
			if videoId != "" && isDup {
				if linkErr := client.LinkLivePhotoToAsset(ctx, uploadedId, videoId); linkErr != nil {
					if isPermissionError(linkErr) {
						a.Logger.Warn("Immich API key is missing the asset.update permission; live-photo link was not applied",
							"photo_id", uploadedId, "video_id", videoId, "error", linkErr)
					} else {
						a.Logger.Warn("Failed to link motion video to deduplicated photo", "photo_id", uploadedId, "video_id", videoId, "error", linkErr)
					}
				}
			}

			bytesUploaded := imagePayload.Size()
			if videoId != "" {
				bytesUploaded += videoPayload.Size()
			}
			a.State.Set(stateKey, uploadedId)
			a.queueUploadDescription(cfg, client, uploadedId, description, p, false, isDup)
			if isDup {
				a.warnIfTrashedDuplicate(ctx, client, globalAssets, uploadedId, filename)
				a.Logger.Debug("Motion photo deduplicated by Immich", "filename", filename, "id", uploadedId)
				return uploadedId, false, bytesDownloaded, bytesUploaded, nil
			}
			a.Logger.Debug("Uploaded motion photo", "filename", filename, "id", uploadedId)
			return uploadedId, true, bytesDownloaded, bytesUploaded, nil
		}

		// Not a motion photo
		primaryPayload = imagePayload
	}

	uploadedId, isDup, err := client.UploadAssetFromOpener(ctx, primaryPayload.Open, filename, p.TakenAt, description, immich.UploadOptions{})
	if err != nil {
		return "", false, bytesDownloaded, 0, fmt.Errorf("error uploading %s: %w", filename, err)
	}
	if uploadedId == "" {
		return "", false, bytesDownloaded, 0, fmt.Errorf("upload returned empty ID for %s", filename)
	}

	bytesUploaded := primaryPayload.Size()
	a.State.Set(stateKey, uploadedId)
	a.queueUploadDescription(cfg, client, uploadedId, description, p, isVideo, isDup)

	if isDup {
		a.warnIfTrashedDuplicate(ctx, client, globalAssets, uploadedId, filename)
		a.Logger.Debug("Asset deduplicated by Immich", "filename", filename, "id", uploadedId)
		return uploadedId, false, bytesDownloaded, bytesUploaded, nil
	}

	a.Logger.Debug("Uploaded item", "filename", filename, "id", uploadedId)
	return uploadedId, true, bytesDownloaded, bytesUploaded, nil
}

func (a *App) warnIfTrashedDuplicate(ctx context.Context, client *immich.Client, globalAssets *immich.AssetIndex, uploadedId, filename string) {
	if uploadedId == "" || (globalAssets != nil && globalAssets.IDs[uploadedId]) {
		return
	}
	if asset, err := client.GetAsset(ctx, uploadedId); err == nil && asset != nil && asset.IsTrashed {
		a.Logger.Warn("Immich deduplicated upload against an asset in the Trash/Bin; restore it from Trash or empty Trash to re-import",
			"asset_id", uploadedId, "filename", filename)
	}
}

func findIndexedAsset(index *immich.AssetIndex, baseName string, isVideo bool) (string, bool) {
	if index == nil {
		return "", false
	}
	if isVideo {
		return index.FindVideo(baseName, "")
	}
	return index.FindImage(baseName)
}

type stateAction int

const (
	stateNone stateAction = iota
	stateUse
	stateSkip
	stateReupload
	stateReprocess
)

// resolveStateAsset decides what to do with a persistent state entry for an
// item. It returns the asset ID and one of:
//   - stateNone: no state entry, continue with a normal download.
//   - stateUse: the entry is still valid (or a replacement was adopted).
//   - stateSkip: the asset was deleted and safe mode says to respect that.
//   - stateReupload: the asset is missing and repair mode wants it back.
func (a *App) resolveStateAsset(cfg *config.Config, stateKey, baseName string, isPrimaryOwner, isVideo bool, globalAssets *immich.AssetIndex) (string, stateAction) {
	if cfg == nil {
		cfg = &config.Config{}
	}
	assetID, exists := a.State.Get(stateKey)
	fromLegacy := false
	if !exists && isPrimaryOwner && stateKey != baseName {
		assetID, exists = a.State.Get(baseName)
		fromLegacy = exists
	}
	if !exists {
		return "", stateNone
	}

	if !cfg.VerifyDedupState() || globalAssets == nil {
		return assetID, stateUse
	}

	if globalAssets.IDs[assetID] {
		stateType := globalAssets.Types[assetID]
		if (isVideo && stateType == "VIDEO") || (!isVideo && stateType == "IMAGE") {
			if fromLegacy {
				a.State.Set(stateKey, assetID)
			}
			return assetID, stateUse
		}
		// The state points at a different media type. This is the old HEIC
		// Live Photo bug (an image item recorded as its .mov clip), so
		// re-process the item instead of skipping it. Keep the ID so the
		// post-download check can still avoid a needless re-upload when the
		// downloaded media actually matches the existing asset.
		return assetID, stateReprocess
	}

	if cfg.AdoptReplacements() {
		if replacement, ok := globalAssets.FindReplacement(baseName, isVideo); ok {
			a.State.Set(stateKey, replacement)
			return replacement, stateUse
		}
	}

	if cfg.ReuploadMissing() {
		return "", stateReupload
	}
	return "", stateSkip
}
