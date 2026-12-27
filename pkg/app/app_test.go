package app

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"warreth.dev/gphotos2immich/pkg/config"
	"warreth.dev/gphotos2immich/pkg/googlephotos"
	"warreth.dev/gphotos2immich/pkg/immich"
	"warreth.dev/gphotos2immich/pkg/redact"
	"warreth.dev/gphotos2immich/pkg/upload"
)

func TestTriggerSync(t *testing.T) {
	cfg := &config.Config{
		ApiKey:  "test-key",
		ApiURL:  "http://localhost:2283/api",
		DataDir: t.TempDir(),
	}

	app, err := New(cfg)
	if err != nil {
		t.Fatalf("failed to create app: %v", err)
	}

	// TriggerSync on idle app should send to channel without blocking
	app.TriggerSync()

	select {
	case <-app.syncCh:
		// success
	case <-time.After(50 * time.Millisecond):
		t.Fatal("expected syncCh to receive event")
	}

	// Multiple TriggerSync calls should not block even if channel full (buffer size 1)
	app.TriggerSync()
	app.TriggerSync()

	select {
	case <-app.syncCh:
		// drained one
	default:
		t.Fatal("expected channel to have event")
	}
}

func TestIsPermanentImmichError(t *testing.T) {
	tests := []struct {
		name string
		err  error
		want bool
	}{
		{"unauthorized", &immich.HTTPError{StatusCode: http.StatusUnauthorized}, true},
		{"not found", &immich.HTTPError{StatusCode: http.StatusNotFound}, true},
		{"rate limited", &immich.HTTPError{StatusCode: http.StatusTooManyRequests}, false},
		{"server error", &immich.HTTPError{StatusCode: http.StatusInternalServerError}, false},
		{"connection refused", errors.New("dial tcp: connection refused"), false},
		{"wrapped unauthorized", fmt.Errorf("request failed: %w", &immich.HTTPError{StatusCode: http.StatusUnauthorized}), true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := isPermanentImmichError(tt.err); got != tt.want {
				t.Fatalf("isPermanentImmichError(%v) = %v, want %v", tt.err, got, tt.want)
			}
		})
	}
}

func TestWaitForImmichSucceeds(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/users/me" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"id":"user-1","name":"Test User"}`))
	}))
	defer server.Close()

	app := newTestApp(t, server.URL)
	id, name, err := app.waitForImmich(context.Background())
	if err != nil {
		t.Fatalf("connect failed: %v", err)
	}
	if id != "user-1" || name != "Test User" {
		t.Fatalf("got user %q (%q), want user-1 (Test User)", name, id)
	}
}

func TestWaitForImmichReturnsPermanentErrorWithoutRetrying(t *testing.T) {
	requests := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
		http.Error(w, `{"message":"Invalid API key"}`, http.StatusUnauthorized)
	}))
	defer server.Close()

	app := newTestApp(t, server.URL)

	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()

	start := time.Now()
	_, _, err := app.waitForImmich(ctx)
	if err == nil {
		t.Fatal("expected an error")
	}
	if requests != 1 {
		t.Fatalf("expected a permanent error not to be retried, got %d requests", requests)
	}
	if elapsed := time.Since(start); elapsed > 500*time.Millisecond {
		t.Fatalf("permanent error took %s, expected an immediate return", elapsed)
	}
}

func TestWaitForImmichRetriesTransientErrorsUntilCancelled(t *testing.T) {
	requests := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
		http.Error(w, "not ready", http.StatusServiceUnavailable)
	}))
	defer server.Close()

	app := newTestApp(t, server.URL)

	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()

	_, _, err := app.waitForImmich(ctx)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected context deadline exceeded, got %v", err)
	}
	if requests == 0 {
		t.Fatal("expected at least one request")
	}
}

func TestBuildDescription(t *testing.T) {
	p := googlephotos.Photo{Photographer: "Alice", Description: "Holiday"}
	got := buildDescription(p, "Album", "https://photos.app.goo.gl/x")
	want := "Holiday\n\nPhotographer: Alice\n\nSource Album: Album (https://photos.app.goo.gl/x)"
	if got != want {
		t.Fatalf("buildDescription() = %q, want %q", got, want)
	}

	got = buildDescription(googlephotos.Photo{}, "Album", "url")
	if got != "Source Album: Album (url)" {
		t.Fatalf("empty description = %q", got)
	}
}

func TestDescriptionAlreadySet(t *testing.T) {
	if descriptionAlreadySet("", "Alice") {
		t.Fatal("empty description must not count as set")
	}
	if !descriptionAlreadySet("Photographer: Alice\n\nSource Album: x", "Alice") {
		t.Fatal("expected photographer match")
	}
	if !descriptionAlreadySet("My own caption", "Alice") {
		t.Fatal("user captions are left untouched and must not be queued")
	}
}

func TestResolveStateAsset(t *testing.T) {
	newApp := func(t *testing.T, mode string) *App {
		t.Helper()
		app := newTestApp(t, "http://localhost:2283/api")
		app.Cfg.DedupMode = mode
		return app
	}
	global := func(entries ...struct {
		id, name, typ string
	}) *immich.AssetIndex {
		index := immich.NewAssetIndex()
		for _, e := range entries {
			index.Add(e.id, e.name, e.typ, "")
		}
		return index
	}

	t.Run("no state entry", func(t *testing.T) {
		app := newApp(t, "safe")
		if _, action := app.resolveStateAsset(app.Config(), "gp_x", "gp_x", true, false, global()); action != stateNone {
			t.Fatalf("expected stateNone, got %v", action)
		}
	})

	t.Run("valid state entry", func(t *testing.T) {
		app := newApp(t, "safe")
		app.State.Set("gp_x", "img1")
		idx := global(struct{ id, name, typ string }{"img1", "gp_x.jpg", "IMAGE"})
		id, action := app.resolveStateAsset(app.Config(), "gp_x", "gp_x", true, false, idx)
		if action != stateUse || id != "img1" {
			t.Fatalf("expected stateUse img1, got %v %q", action, id)
		}
	})

	t.Run("deleted asset is skipped in safe mode", func(t *testing.T) {
		app := newApp(t, "safe")
		app.State.Set("gp_x", "gone")
		if _, action := app.resolveStateAsset(app.Config(), "gp_x", "gp_x", true, false, global()); action != stateSkip {
			t.Fatalf("expected stateSkip, got %v", action)
		}
	})

	t.Run("compressed replacement is adopted", func(t *testing.T) {
		app := newApp(t, "safe")
		app.State.Set("gp_x", "gone")
		idx := global(struct{ id, name, typ string }{"cmp1", "gp_x.cmp.jpg", "IMAGE"})
		id, action := app.resolveStateAsset(app.Config(), "gp_x", "gp_x", true, false, idx)
		if action != stateUse || id != "cmp1" {
			t.Fatalf("expected adopted cmp1, got %v %q", action, id)
		}
		if stored, _ := app.State.Get("gp_x"); stored != "cmp1" {
			t.Fatalf("state was not updated to replacement: %q", stored)
		}
	})

	t.Run("repair mode reuploads missing asset", func(t *testing.T) {
		app := newApp(t, "repair")
		app.State.Set("gp_x", "gone")
		if _, action := app.resolveStateAsset(app.Config(), "gp_x", "gp_x", true, false, global()); action != stateReupload {
			t.Fatalf("expected stateReupload, got %v", action)
		}
	})

	t.Run("fast mode trusts state", func(t *testing.T) {
		app := newApp(t, "fast")
		app.State.Set("gp_x", "gone")
		id, action := app.resolveStateAsset(app.Config(), "gp_x", "gp_x", true, false, global())
		if action != stateUse || id != "gone" {
			t.Fatalf("expected trusted state, got %v %q", action, id)
		}
	})

	t.Run("type mismatch is reprocessed", func(t *testing.T) {
		app := newApp(t, "safe")
		app.State.Set("gp_x", "vid1")
		idx := global(struct{ id, name, typ string }{id: "vid1", name: "gp_x.mov", typ: "VIDEO"})
		id, action := app.resolveStateAsset(app.Config(), "gp_x", "gp_x", true, false, idx)
		if action != stateReprocess || id != "vid1" {
			t.Fatalf("expected stateReprocess with vid1, got %v %q", action, id)
		}
	})

	t.Run("missing global index trusts state", func(t *testing.T) {
		app := newApp(t, "safe")
		app.State.Set("gp_x", "gone")
		id, action := app.resolveStateAsset(app.Config(), "gp_x", "gp_x", true, false, nil)
		if action != stateUse || id != "gone" {
			t.Fatalf("expected trusted state, got %v %q", action, id)
		}
	})

	t.Run("primary owner falls back to legacy key and promotes when verified", func(t *testing.T) {
		app := newApp(t, "safe")
		app.State.Set("gp_x", "img1")
		idx := global(struct{ id, name, typ string }{"img1", "gp_x.jpg", "IMAGE"})
		id, action := app.resolveStateAsset(app.Config(), "asset/scope/gp_x", "gp_x", true, false, idx)
		if action != stateUse || id != "img1" {
			t.Fatalf("expected legacy fallback img1, got %v %q", action, id)
		}
		if got, ok := app.State.Get("asset/scope/gp_x"); !ok || got != "img1" {
			t.Fatalf("expected scoped key promoted to img1, got %q (%v)", got, ok)
		}
	})

	t.Run("secondary owner ignores legacy key", func(t *testing.T) {
		app := newApp(t, "safe")
		app.State.Set("gp_x", "img1")
		idx := global(struct{ id, name, typ string }{"img1", "gp_x.jpg", "IMAGE"})
		if _, action := app.resolveStateAsset(app.Config(), "asset/other/gp_x", "gp_x", false, false, idx); action != stateNone {
			t.Fatalf("secondary owner must ignore legacy key, got %v", action)
		}
	})

	t.Run("primary owner skips deleted legacy asset in safe mode", func(t *testing.T) {
		app := newApp(t, "safe")
		app.State.Set("gp_x", "deleted-id")
		if _, action := app.resolveStateAsset(app.Config(), "asset/scope/gp_x", "gp_x", true, false, global()); action != stateSkip {
			t.Fatalf("deleted legacy asset must stay skipped in safe mode, got %v", action)
		}
	})
}

func TestApplyDescriptionUpdateWaitsForMetadata(t *testing.T) {
	var mu sync.Mutex
	gets := 0
	var updated string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.Method {
		case http.MethodGet:
			mu.Lock()
			gets++
			n := gets
			mu.Unlock()
			if n < 2 {
				w.Write([]byte(`{"id":"a1","hasMetadata":false}`))
				return
			}
			w.Write([]byte(`{"id":"a1","hasMetadata":true,"exifInfo":{"description":""}}`))
		case http.MethodPut:
			var body map[string]string
			json.NewDecoder(r.Body).Decode(&body)
			mu.Lock()
			updated = body["description"]
			mu.Unlock()
			w.Write([]byte(`{}`))
		}
	}))
	defer server.Close()

	app := newTestApp(t, server.URL)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	app.applyDescriptionUpdate(ctx, descriptionUpdate{
		client:          app.Client,
		assetID:         "a1",
		description:     "Photographer: Alice",
		waitForMetadata: true,
		force:           true,
	})

	mu.Lock()
	defer mu.Unlock()
	if updated != "Photographer: Alice" {
		t.Fatalf("expected description update, got %q", updated)
	}
	if gets < 2 {
		t.Fatalf("expected metadata polling, got %d GETs", gets)
	}
}

func TestApplyDescriptionUpdateLeavesUserCaption(t *testing.T) {
	var mu sync.Mutex
	puts := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.Method {
		case http.MethodGet:
			w.Write([]byte(`{"id":"a1","hasMetadata":true,"exifInfo":{"description":"My own caption"}}`))
		case http.MethodPut:
			mu.Lock()
			puts++
			mu.Unlock()
			w.Write([]byte(`{}`))
		}
	}))
	defer server.Close()

	app := newTestApp(t, server.URL)
	app.applyDescriptionUpdate(context.Background(), descriptionUpdate{
		client:      app.Client,
		assetID:     "a1",
		description: "Photographer: Alice",
	})

	mu.Lock()
	defer mu.Unlock()
	if puts != 0 {
		t.Fatalf("user-edited description must not be overwritten, got %d PUTs", puts)
	}
}

func newTestApp(t *testing.T, apiURL string) *App {
	t.Helper()
	app, err := New(&config.Config{
		ApiKey:  "test-key",
		ApiURL:  apiURL,
		DataDir: t.TempDir(),
	})
	if err != nil {
		t.Fatalf("failed to create app: %v", err)
	}
	return app
}

func TestImmichClientForSelectsAlbumAccount(t *testing.T) {
	primary := immich.NewClient("http://immich.local/api", "primary-key", 1)
	app := &App{
		Cfg: &config.Config{
			ApiURL:  "http://immich.local/api",
			Workers: 2,
			Accounts: []config.AccountMapping{
				{ID: "acc-1", ImmichUserID: "owner-1", ImmichAPIKey: "key-1"},
				{ID: "acc-2", ImmichUserID: "owner-2"},
			},
		},
		Client: primary,
	}

	tests := []struct {
		name      string
		account   string
		wantKey   string
		wantSame  bool
		wantError bool
	}{
		{name: "no album account keeps the primary client", wantSame: true},
		{name: "mapping id", account: "acc-1", wantKey: "key-1"},
		{name: "immich user id", account: "owner-1", wantKey: "key-1"},
		{name: "trimmed and case insensitive", account: " ACC-1 ", wantKey: "key-1"},
		{name: "mapping without a key fails", account: "acc-2", wantError: true},
		{name: "unknown mapping fails", account: "missing", wantError: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := app.immichClientFor(app.Config(), config.GooglePhotosConfig{ImmichAccountID: tt.account})
			if (err != nil) != tt.wantError {
				t.Fatalf("client error = %v, want error %v", err, tt.wantError)
			}
			if tt.wantError {
				return
			}
			if tt.wantSame {
				if got != primary {
					t.Fatalf("expected the primary client, got %#v", got)
				}
				return
			}
			if got == primary {
				t.Fatal("expected a dedicated client")
			}
			if got.APIKey != tt.wantKey || got.APIURL != "http://immich.local/api" {
				t.Fatalf("client = %q %q", got.APIURL, got.APIKey)
			}
		})
	}
}

func TestPrefetchAlbumAssetsUsesGivenClient(t *testing.T) {
	var keys []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		keys = append(keys, r.Header.Get("x-api-key"))
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path != "/albums/album-1" {
			http.NotFound(w, r)
			return
		}
		w.Write([]byte(`{"id":"album-1","albumName":"Album","assets":[
			{"id":"a1","originalFileName":"gp_one.jpg","type":"IMAGE"},
			{"id":"a2","originalFileName":"gp_two.jpg","type":"IMAGE"}
		]}`))
	}))
	defer server.Close()

	app := newTestApp(t, server.URL)
	albumClient := immich.NewClient(server.URL, "album-key", 1)

	index, err := app.prefetchAlbumAssets(context.Background(), "album-1", &importOwner{client: albumClient})
	if err != nil {
		t.Fatal(err)
	}
	if index.Count != 2 {
		t.Fatalf("index count = %d", index.Count)
	}
	if len(keys) != 1 || keys[0] != "album-key" {
		t.Fatalf("keys = %#v", keys)
	}
}

func TestResolveAlbumIDCreatesWithGivenClient(t *testing.T) {
	var keys []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		keys = append(keys, r.Header.Get("x-api-key"))
		w.Header().Set("Content-Type", "application/json")
		if r.Method != http.MethodPost || r.URL.Path != "/albums" {
			http.NotFound(w, r)
			return
		}
		w.Write([]byte(`{"id":"new-album","albumName":"Album"}`))
	}))
	defer server.Close()

	app := newTestApp(t, server.URL)
	albumClient := immich.NewClient(server.URL, "album-key", 1)

	id, err := app.resolveAlbumID(context.Background(), config.GooglePhotosConfig{}, "Album", app.Logger, &importOwner{client: albumClient})
	if err != nil {
		t.Fatal(err)
	}
	if id != "new-album" {
		t.Fatalf("album id = %q", id)
	}
	if len(keys) != 1 || keys[0] != "album-key" {
		t.Fatalf("keys = %#v", keys)
	}

	// A configured album id never calls Immich.
	keys = nil
	if _, err := app.resolveAlbumID(context.Background(), config.GooglePhotosConfig{ImmichAlbumID: "album-9"}, "Album", app.Logger, &importOwner{client: albumClient}); err != nil {
		t.Fatal(err)
	}
	if len(keys) != 0 {
		t.Fatalf("keys = %#v", keys)
	}
}

func TestResolveAlbumIDMatchesCaseInsensitively(t *testing.T) {
	var requests int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
		http.Error(w, "must not create a second album", http.StatusInternalServerError)
	}))
	defer server.Close()

	app := newTestApp(t, server.URL)
	albumClient := immich.NewClient(server.URL, "album-key", 1)
	cache := []immich.Album{
		{Id: "album-1", AlbumName: " Summer 2024 "},
		{Id: "album-2", AlbumName: "Winter"},
	}

	id, err := app.resolveAlbumID(context.Background(), config.GooglePhotosConfig{}, "summer 2024", app.Logger, &importOwner{client: albumClient, albums: cache})
	if err != nil {
		t.Fatal(err)
	}
	if id != "album-1" {
		t.Fatalf("album id = %q, want the cached album", id)
	}
	if requests != 0 {
		t.Fatalf("requests = %d, want no create call", requests)
	}
}

func TestNeedsRestart(t *testing.T) {
	base := func() *config.Config {
		return &config.Config{
			ApiURL:  "http://immich/api",
			ApiKey:  "key",
			DataDir: "./data",
			GoogleUpload: config.GoogleUploadConfig{
				GotohpBinary:   "gotohp-cli",
				GotohpConfig:   "./data/gotohp.config",
				WebCookiesFile: "./data/cookies.txt",
			},
		}
	}

	tests := []struct {
		name   string
		change func(*config.Config)
		want   bool
	}{
		{name: "no change", change: func(*config.Config) {}, want: false},
		{name: "api url", change: func(c *config.Config) { c.ApiURL = "http://new/api" }, want: true},
		{name: "api key", change: func(c *config.Config) { c.ApiKey = "new" }, want: true},
		{name: "data dir", change: func(c *config.Config) { c.DataDir = "./other" }, want: true},
		{name: "gotohp binary", change: func(c *config.Config) { c.GoogleUpload.GotohpBinary = "/app/gotohp" }, want: true},
		{name: "gotohp config", change: func(c *config.Config) { c.GoogleUpload.GotohpConfig = "./x" }, want: true},
		{name: "cookies file", change: func(c *config.Config) { c.GoogleUpload.WebCookiesFile = "./x" }, want: true},
		{name: "upload threads", change: func(c *config.Config) { c.GoogleUpload.Threads = 4 }, want: true},
		{name: "debug", change: func(c *config.Config) { c.Debug = true }, want: false},
		{name: "workers", change: func(c *config.Config) { c.Workers = 4 }, want: false},
		{name: "dedup mode", change: func(c *config.Config) { c.DedupMode = "fast" }, want: false},
		{name: "notifications", change: func(c *config.Config) { c.Notifications.Immich = true }, want: false},
		{name: "accounts", change: func(c *config.Config) {
			c.Accounts = []config.AccountMapping{{ID: "acc-1", ImmichUserID: "u1"}}
		}, want: false},
		{name: "albums", change: func(c *config.Config) {
			c.GooglePhotos = []config.GooglePhotosConfig{{URL: "https://photos.app.goo.gl/x"}}
		}, want: false},
		{name: "upload schedule", change: func(c *config.Config) { c.GoogleUpload.Enabled = true }, want: false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			old := base()
			updated := base()
			tt.change(updated)
			if got := NeedsRestart(old, updated); got != tt.want {
				t.Fatalf("NeedsRestart() = %v, want %v", got, tt.want)
			}
		})
	}

	if !NeedsRestart(nil, base()) || !NeedsRestart(base(), nil) {
		t.Fatal("a missing configuration must need a restart")
	}
}

func TestUpdateConfigAppliesLiveAndSignalsSchedule(t *testing.T) {
	app := newTestApp(t, "http://localhost:2283/api")
	initial := app.Config()

	updated := &config.Config{
		ApiKey:  "test-key",
		ApiURL:  "http://localhost:2283/api",
		DataDir: initial.DataDir,
		Debug:   true,
		Accounts: []config.AccountMapping{{
			ID: "acc-1", ImmichUserID: "u1", Name: "Lotte",
		}},
		GooglePhotos: []config.GooglePhotosConfig{{
			URL: "https://photos.app.goo.gl/x", SyncInterval: "1h",
		}},
	}
	app.UpdateConfig(updated)

	if app.Config() != updated {
		t.Fatal("Config() did not return the updated pointer")
	}
	if len(app.SyncBack.Accounts()) != 1 || app.SyncBack.Accounts()[0].ID != "acc-1" {
		t.Fatalf("syncback accounts = %#v", app.SyncBack.Accounts())
	}

	select {
	case <-app.configCh:
		// The schedule loop is woken to reconcile the album list.
	case <-time.After(time.Second):
		t.Fatal("expected a config change signal")
	}
}

func TestNewLoggerRedactsConfigSecrets(t *testing.T) {
	t.Setenv(redact.EnvVar, "")
	t.Cleanup(func() { redact.SetSecrets(nil) })

	cfg := &config.Config{
		ApiKey: "immich-secret-key",
		Notifications: config.NotificationsConfig{
			Ntfy: config.NtfyConfig{Token: "ntfy-secret-token"},
		},
	}
	redact.SetSecrets(cfg.SensitiveValues())

	var buf bytes.Buffer
	logger := newLogger(&buf, slog.LevelInfo)
	logger.Warn("Connection failed",
		"error", fmt.Errorf("request with key immich-secret-key failed"),
		"note", "ntfy-secret-token",
	)

	out := buf.String()
	for _, secret := range []string{"immich-secret-key", "ntfy-secret-token"} {
		if strings.Contains(out, secret) {
			t.Fatalf("secret %q survived the logger: %s", secret, out)
		}
	}
	if !strings.Contains(out, redact.Placeholder) {
		t.Fatalf("logger output missing redaction placeholder: %s", out)
	}
}

func TestNewAndUpdateConfigRegisterSecrets(t *testing.T) {
	t.Setenv(redact.EnvVar, "")
	t.Cleanup(func() { redact.SetSecrets(nil) })

	cfg := &config.Config{
		ApiKey:  "first-secret-key",
		ApiURL:  "http://localhost:2283/api",
		DataDir: t.TempDir(),
	}
	application, err := New(cfg)
	if err != nil {
		t.Fatalf("New() = %v", err)
	}
	if got := redact.String("first-secret-key"); strings.Contains(got, "first-secret-key") {
		t.Fatalf("New() did not register the API key: %q", got)
	}

	rotated := &config.Config{
		ApiKey:  "rotated-secret-key",
		ApiURL:  cfg.ApiURL,
		DataDir: cfg.DataDir,
	}
	application.UpdateConfig(rotated)
	if got := redact.String("rotated-secret-key"); strings.Contains(got, "rotated-secret-key") {
		t.Fatalf("UpdateConfig() did not register the rotated key: %q", got)
	}
}

func TestImportMembershipUsesSelectedAccountAndReportsFailure(t *testing.T) {
	var keys []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/albums/target":
			fmt.Fprint(w, `{"id":"target","assets":[{"id":"other","type":"IMAGE","originalFileName":"other.jpg"}]}`)
		case r.Method == http.MethodPut && r.URL.Path == "/albums/target/assets":
			keys = append(keys, r.Header.Get("x-api-key"))
			fmt.Fprint(w, `[{"id":"asset-1","success":false,"error":"no_permission"}]`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	application := newTestApp(t, server.URL)
	index := immich.NewAssetIndex()
	index.Add("asset-1", "gp_photo.jpg", "IMAGE", "")
	owner := &importOwner{client: immich.NewClient(server.URL, "selected-key", 1), id: "owner-1", scope: "scope", assets: index}
	album := &googlephotos.Album{Title: "Holiday", Photos: []googlephotos.Photo{{ID: "photo"}}}
	ac := config.GooglePhotosConfig{ImmichAlbumID: "target"}
	result := application.importAlbum(context.Background(), application.Config(), ac, owner, album, application.Logger)
	if result.Err == nil || !strings.Contains(result.Err.Error(), "membership incomplete") {
		t.Fatalf("expected incomplete membership, got %+v", result)
	}
	if len(keys) != 2 || keys[0] != "selected-key" || keys[1] != "selected-key" {
		t.Fatalf("expected a retry using the selected account, got %v", keys)
	}
	if id, ok := application.State.Get("asset/scope/gp_photo"); !ok || id != "asset-1" {
		t.Fatalf("membership failure lost dedup ID: %q, %t", id, ok)
	}
}

func TestApplyDescriptionUpdateSetsTimezoneOnlyWhenMissing(t *testing.T) {
	t.Run("missing timezone gets combined update", func(t *testing.T) {
		var puts []map[string]string
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			if r.Method == http.MethodGet && r.URL.Path == "/assets/a1" {
				fmt.Fprint(w, `{"id":"a1","type":"IMAGE","hasMetadata":true,"exifInfo":{"description":"","timeZone":""}}`)
				return
			}
			if r.Method == http.MethodPut && r.URL.Path == "/assets/a1" {
				var body map[string]string
				json.NewDecoder(r.Body).Decode(&body)
				puts = append(puts, body)
				fmt.Fprint(w, `{}`)
				return
			}
			http.NotFound(w, r)
		}))
		defer server.Close()

		app := newTestApp(t, server.URL)
		taken := time.Date(2025, 12, 27, 13, 0, 0, 0, time.UTC).In(time.FixedZone("", 3600))
		app.applyDescriptionUpdate(context.Background(), descriptionUpdate{
			client:          app.Client,
			assetID:         "a1",
			description:     "Source Album: Test (url)",
			takenAt:         taken,
			hasTimezone:     true,
			waitForMetadata: true,
			force:           true,
		})

		if len(puts) != 1 {
			t.Fatalf("expected 1 PUT, got %d", len(puts))
		}
		if puts[0]["description"] != "Source Album: Test (url)" || puts[0]["dateTimeOriginal"] != "2025-12-27T14:00:00+01:00" {
			t.Fatalf("PUT body = %#v", puts[0])
		}
	})

	t.Run("existing image timezone is preserved", func(t *testing.T) {
		var puts []map[string]string
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			if r.Method == http.MethodGet && r.URL.Path == "/assets/a2" {
				fmt.Fprint(w, `{"id":"a2","type":"IMAGE","hasMetadata":true,"exifInfo":{"description":"","timeZone":"Europe/Berlin"}}`)
				return
			}
			if r.Method == http.MethodPut && r.URL.Path == "/assets/a2" {
				var body map[string]string
				json.NewDecoder(r.Body).Decode(&body)
				puts = append(puts, body)
				fmt.Fprint(w, `{}`)
				return
			}
			http.NotFound(w, r)
		}))
		defer server.Close()

		app := newTestApp(t, server.URL)
		taken := time.Date(2025, 12, 27, 13, 0, 0, 0, time.UTC).In(time.FixedZone("", 3600))
		app.applyDescriptionUpdate(context.Background(), descriptionUpdate{
			client:          app.Client,
			assetID:         "a2",
			description:     "Source Album: Test (url)",
			takenAt:         taken,
			hasTimezone:     true,
			waitForMetadata: true,
			force:           true,
		})

		if len(puts) != 1 {
			t.Fatalf("expected 1 PUT, got %d", len(puts))
		}
		if _, hasDate := puts[0]["dateTimeOriginal"]; hasDate {
			t.Fatalf("existing timezone must not be overwritten: %#v", puts[0])
		}
		if puts[0]["description"] != "Source Album: Test (url)" {
			t.Fatalf("PUT body = %#v", puts[0])
		}
	})

	t.Run("video UTC fallback gets Google offset", func(t *testing.T) {
		var puts []map[string]string
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			if r.Method == http.MethodGet && r.URL.Path == "/assets/v1" {
				fmt.Fprint(w, `{"id":"v1","type":"VIDEO","hasMetadata":true,"exifInfo":{"description":"","timeZone":"UTC+0"}}`)
				return
			}
			if r.Method == http.MethodPut && r.URL.Path == "/assets/v1" {
				var body map[string]string
				json.NewDecoder(r.Body).Decode(&body)
				puts = append(puts, body)
				fmt.Fprint(w, `{}`)
				return
			}
			http.NotFound(w, r)
		}))
		defer server.Close()

		app := newTestApp(t, server.URL)
		taken := time.Date(2025, 8, 21, 17, 27, 2, 0, time.UTC).In(time.FixedZone("", 7200))
		app.applyDescriptionUpdate(context.Background(), descriptionUpdate{
			client:          app.Client,
			assetID:         "v1",
			description:     "Source Album: Test (url)",
			takenAt:         taken,
			hasTimezone:     true,
			isVideo:         true,
			waitForMetadata: true,
			force:           true,
		})

		if len(puts) != 1 {
			t.Fatalf("expected 1 PUT, got %d", len(puts))
		}
		if puts[0]["dateTimeOriginal"] != "2025-08-21T19:27:02+02:00" {
			t.Fatalf("PUT body = %#v", puts[0])
		}
	})
}

func TestProcessItemKeepsOriginalOnRoundTrip(t *testing.T) {
	checksumStd := "Q1vkRe74N3bKOqqanVPowdIGU9E="
	dedupKeyURL := "Q1vkRe74N3bKOqqanVPowdIGU9E"

	t.Run("shared album original checksum match skips download", func(t *testing.T) {
		app := newTestApp(t, "http://127.0.0.1:1")
		albumIdx := immich.NewAssetIndex()
		albumIdx.AddChecksum(checksumStd, "partner-original")
		owner := &importOwner{client: app.Client, id: "me", scope: "s", assets: immich.NewAssetIndex()}
		p := googlephotos.Photo{ID: "gp-copy-1", URL: "http://127.0.0.1:1/never", DedupKey: dedupKeyURL}

		id, uploaded, down, _, err := app.processItem(context.Background(), app.Config(), owner, p, "Shared", "url", albumIdx)
		if err != nil || uploaded || id != "" || down != 0 {
			t.Fatalf("expected skip keeping original, got id=%q uploaded=%v down=%d err=%v", id, uploaded, down, err)
		}
	})

	t.Run("upload state media key match skips download", func(t *testing.T) {
		app := newTestApp(t, "http://127.0.0.1:1")
		app.UploadState = upload.NewState(t.TempDir() + "/upload-state.json")
		app.UploadState.Set("album-1", "orig-1", upload.AssetState{
			GoogleMediaKey: "gp-uploaded-1",
			Status:         "uploaded",
		})
		owner := &importOwner{client: app.Client, id: "me", scope: "s", assets: immich.NewAssetIndex()}
		p := googlephotos.Photo{ID: "gp-uploaded-1", URL: "http://127.0.0.1:1/never"}

		id, uploaded, down, _, err := app.processItem(context.Background(), app.Config(), owner, p, "Shared", "url", immich.NewAssetIndex())
		if err != nil || uploaded || id != "" || down != 0 {
			t.Fatalf("expected skip for sync-back item, got id=%q uploaded=%v down=%d err=%v", id, uploaded, down, err)
		}
	})

	t.Run("upload state checksum match skips download", func(t *testing.T) {
		app := newTestApp(t, "http://127.0.0.1:1")
		app.UploadState = upload.NewState(t.TempDir() + "/upload-state.json")
		app.UploadState.Set("album-1", "orig-2", upload.AssetState{
			Checksum: checksumStd,
			Status:   "uploaded",
		})
		owner := &importOwner{client: app.Client, id: "me", scope: "s", assets: immich.NewAssetIndex()}
		p := googlephotos.Photo{ID: "gp-other-id", URL: "http://127.0.0.1:1/never", DedupKey: dedupKeyURL}

		id, uploaded, down, _, err := app.processItem(context.Background(), app.Config(), owner, p, "Shared", "url", immich.NewAssetIndex())
		if err != nil || uploaded || id != "" || down != 0 {
			t.Fatalf("expected skip for sync-back checksum match, got id=%q uploaded=%v down=%d err=%v", id, uploaded, down, err)
		}
	})
}

func TestWarnIfTrashedDuplicate(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/assets/trashed-1":
			fmt.Fprint(w, `{"id":"trashed-1","isTrashed":true}`)
		case "/assets/active-1":
			fmt.Fprint(w, `{"id":"active-1","isTrashed":false}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	var buf bytes.Buffer
	app := newTestApp(t, server.URL)
	app.Logger = slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelWarn}))

	app.warnIfTrashedDuplicate(context.Background(), app.Client, immich.NewAssetIndex(), "trashed-1", "gp_1.jpg")
	if !strings.Contains(buf.String(), "Trash/Bin") || !strings.Contains(buf.String(), "trashed-1") {
		t.Fatalf("expected Trash/Bin warning, got %q", buf.String())
	}

	buf.Reset()
	app.warnIfTrashedDuplicate(context.Background(), app.Client, immich.NewAssetIndex(), "active-1", "gp_2.jpg")
	if buf.Len() != 0 {
		t.Fatalf("expected no warning for non-trashed asset, got %q", buf.String())
	}

	buf.Reset()
	global := immich.NewAssetIndex()
	global.Add("trashed-1", "gp_1.jpg", "IMAGE", "")
	app.warnIfTrashedDuplicate(context.Background(), app.Client, global, "trashed-1", "gp_1.jpg")
	if buf.Len() != 0 {
		t.Fatalf("expected no API call/warning when asset is in global index, got %q", buf.String())
	}
}

func TestMaybeQueueDescriptionUsesAlbumIndex(t *testing.T) {
	app := newTestApp(t, "http://127.0.0.1:1")
	app.Cfg.UpdateExistingMetadata = true
	albumIdx := immich.NewAssetIndex()
	albumIdx.Descriptions["a1"] = "Photographer: Alice\n\nSource Album: Test (url)"
	p := googlephotos.Photo{Photographer: "Alice"}
	app.maybeQueueDescription(app.Config(), app.Client, "a1", p, "Test", "url", nil, albumIdx)
	if len(app.descriptionCh) != 0 {
		t.Fatalf("expected description already present in album index not to be queued, got %d", len(app.descriptionCh))
	}
}
