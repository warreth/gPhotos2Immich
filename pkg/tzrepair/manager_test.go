package tzrepair

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"warreth.dev/gphotos2immich/pkg/googlephotos"
	"warreth.dev/gphotos2immich/pkg/immich"
)

func TestNeedsRepair(t *testing.T) {
	utc := time.Date(2025, 12, 27, 13, 0, 0, 0, time.UTC)
	plusOne := utc.In(time.FixedZone("", 3600))
	plusTwo := utc.In(time.FixedZone("", 7200))

	tests := []struct {
		name     string
		meta     immich.AssetMeta
		photo    googlephotos.Photo
		wantNeed bool
		wantBulk bool
	}{
		{
			name:     "exif-less photo matching UTC instant uses bulk",
			meta:     immich.AssetMeta{Type: "IMAGE", DateTimeOriginal: "2025-12-27T13:00:00.000Z", TimeZone: ""},
			photo:    googlephotos.Photo{TakenAt: plusOne, HasTimezone: true},
			wantNeed: true,
			wantBulk: true,
		},
		{
			name:     "photo with wrong EXIF instant and no offset uses single",
			meta:     immich.AssetMeta{Type: "IMAGE", DateTimeOriginal: "2010-01-01T00:00:00.000Z", TimeZone: ""},
			photo:    googlephotos.Photo{TakenAt: plusOne, HasTimezone: true},
			wantNeed: true,
			wantBulk: false,
		},
		{
			name:     "video stuck on UTC+0 with Google +02:00 uses bulk",
			meta:     immich.AssetMeta{Type: "VIDEO", DateTimeOriginal: "2025-12-27T13:00:00.000Z", TimeZone: "UTC+0"},
			photo:    googlephotos.Photo{TakenAt: plusTwo, HasTimezone: true, IsVideo: true},
			wantNeed: true,
			wantBulk: true,
		},
		{
			name:     "photo already having timezone is skipped",
			meta:     immich.AssetMeta{Type: "IMAGE", DateTimeOriginal: "2025-12-27T13:00:00.000Z", TimeZone: "Europe/Berlin"},
			photo:    googlephotos.Photo{TakenAt: plusOne, HasTimezone: true},
			wantNeed: false,
		},
		{
			name:     "UTC+0 photo is not prompted",
			meta:     immich.AssetMeta{Type: "IMAGE", DateTimeOriginal: "2025-12-27T13:00:00.000Z", TimeZone: ""},
			photo:    googlephotos.Photo{TakenAt: utc, HasTimezone: true},
			wantNeed: false,
		},
		{
			name:     "photo without Google timezone is skipped",
			meta:     immich.AssetMeta{Type: "IMAGE", DateTimeOriginal: "2025-12-27T13:00:00.000Z", TimeZone: ""},
			photo:    googlephotos.Photo{TakenAt: plusOne, HasTimezone: false},
			wantNeed: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			bulk, need := NeedsRepair(tt.meta, tt.photo)
			if need != tt.wantNeed || (need && bulk != tt.wantBulk) {
				t.Fatalf("NeedsRepair() = (bulk=%v, need=%v), want (bulk=%v, need=%v)", bulk, need, tt.wantBulk, tt.wantNeed)
			}
		})
	}
}

func waitDone(t *testing.T, m *Manager) Status {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		st := m.Status()
		if !st.Running {
			return st
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("repair job did not finish in time")
	return Status{}
}

func TestManagerBulkAndSingleAndDedup(t *testing.T) {
	var mu sync.Mutex
	var bulkCalls []struct {
		tz  string
		ids []string
	}
	singleCalls := make(map[string]string)

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		if r.Method == http.MethodPut && r.URL.Path == "/assets" {
			var body struct {
				IDs      []string `json:"ids"`
				TimeZone string   `json:"timeZone"`
			}
			json.NewDecoder(r.Body).Decode(&body)
			bulkCalls = append(bulkCalls, struct {
				tz  string
				ids []string
			}{tz: body.TimeZone, ids: body.IDs})
			w.WriteHeader(http.StatusNoContent)
			return
		}
		if r.Method == http.MethodPut && len(r.URL.Path) > len("/assets/") {
			id := r.URL.Path[len("/assets/"):]
			var body struct {
				DateTimeOriginal string `json:"dateTimeOriginal"`
			}
			json.NewDecoder(r.Body).Decode(&body)
			singleCalls[id] = body.DateTimeOriginal
			w.Write([]byte(`{}`))
			return
		}
		http.NotFound(w, r)
	}))
	defer server.Close()

	client := immich.NewClient(server.URL, "k", 2)
	m := NewManager(filepath.Join(t.TempDir(), "tz.json"), 2, nil)
	utc := time.Date(2025, 12, 27, 13, 0, 0, 0, time.UTC)
	plusOne := utc.In(time.FixedZone("", 3600))
	plusTwo := utc.In(time.FixedZone("", 7200))

	m.BeginScan(true)
	// Same asset recorded across two albums should deduplicate.
	m.Record(client, "a1", "Album 1", googlephotos.Photo{TakenAt: plusOne, HasTimezone: true}, immich.AssetMeta{Type: "IMAGE", DateTimeOriginal: "2025-12-27T13:00:00Z"})
	m.Record(client, "a1", "Album 2", googlephotos.Photo{TakenAt: plusOne, HasTimezone: true}, immich.AssetMeta{Type: "IMAGE", DateTimeOriginal: "2025-12-27T13:00:00Z"})
	m.Record(client, "v1", "Album 2", googlephotos.Photo{TakenAt: plusTwo, HasTimezone: true, IsVideo: true}, immich.AssetMeta{Type: "VIDEO", DateTimeOriginal: "2025-12-27T13:00:00Z", TimeZone: "UTC+0"})
	m.Record(client, "s1", "Album 1", googlephotos.Photo{TakenAt: plusOne, HasTimezone: true}, immich.AssetMeta{Type: "IMAGE", DateTimeOriginal: "2020-01-01T00:00:00Z"})
	m.FinishScan(true)

	st := m.Status()
	if st.AffectedCount != 3 || st.ImageCount != 2 || st.VideoCount != 1 || st.AlbumCount != 2 || st.EstimatedSeconds <= 0 {
		t.Fatalf("unexpected status before start: %+v", st)
	}

	if _, err := m.Start(context.Background()); err != nil {
		t.Fatalf("Start failed: %v", err)
	}
	final := waitDone(t, m)
	if final.Updated != 3 || final.Failed != 0 || final.AffectedCount != 0 || final.Error != "" {
		t.Fatalf("unexpected final status: %+v", final)
	}
	if len(bulkCalls) != 2 {
		t.Fatalf("expected 2 bulk calls (UTC+1, UTC+2), got %+v", bulkCalls)
	}
	if singleCalls["s1"] != "2025-12-27T14:00:00+01:00" {
		t.Fatalf("singleCalls = %+v", singleCalls)
	}
}

func TestManagerFallbackOn400AndStopOn403(t *testing.T) {
	t.Run("400 falls back to single PUT", func(t *testing.T) {
		var singleHit bool
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodPut && r.URL.Path == "/assets" {
				http.Error(w, `{"message":"property timeZone should not exist"}`, http.StatusBadRequest)
				return
			}
			if r.Method == http.MethodPut && r.URL.Path == "/assets/a1" {
				singleHit = true
				w.Write([]byte(`{}`))
				return
			}
			http.NotFound(w, r)
		}))
		defer server.Close()

		client := immich.NewClient(server.URL, "k", 1)
		m := NewManager(filepath.Join(t.TempDir(), "tz.json"), 1, nil)
		taken := time.Date(2025, 12, 27, 13, 0, 0, 0, time.UTC).In(time.FixedZone("", 3600))
		m.Record(client, "a1", "Album", googlephotos.Photo{TakenAt: taken, HasTimezone: true}, immich.AssetMeta{Type: "IMAGE", DateTimeOriginal: "2025-12-27T13:00:00Z"})

		if _, err := m.Start(context.Background()); err != nil {
			t.Fatal(err)
		}
		final := waitDone(t, m)
		if !singleHit || final.Updated != 1 || final.Failed != 0 {
			t.Fatalf("singleHit=%v final=%+v", singleHit, final)
		}
	})

	t.Run("403 stops immediately with clear error", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Error(w, `{"message":"forbidden"}`, http.StatusForbidden)
		}))
		defer server.Close()

		client := immich.NewClient(server.URL, "k", 1)
		m := NewManager(filepath.Join(t.TempDir(), "tz.json"), 1, nil)
		taken := time.Date(2025, 12, 27, 13, 0, 0, 0, time.UTC).In(time.FixedZone("", 3600))
		m.Record(client, "a1", "Album", googlephotos.Photo{TakenAt: taken, HasTimezone: true}, immich.AssetMeta{Type: "IMAGE", DateTimeOriginal: "2025-12-27T13:00:00Z"})

		if _, err := m.Start(context.Background()); err != nil {
			t.Fatal(err)
		}
		final := waitDone(t, m)
		if final.Error == "" || final.Updated != 0 {
			t.Fatalf("expected permission error, got %+v", final)
		}
	})
}

func TestManagerDismissPersists(t *testing.T) {
	path := filepath.Join(t.TempDir(), "tz.json")
	m1 := NewManager(path, 1, nil)
	if m1.Status().Dismissed {
		t.Fatal("expected not dismissed initially")
	}
	if err := m1.Dismiss(); err != nil {
		t.Fatalf("Dismiss failed: %v", err)
	}
	m2 := NewManager(path, 1, nil)
	if !m2.Status().Dismissed {
		t.Fatal("expected dismissal to persist across restarts")
	}
}

func TestManagerWaitsForScanBeforeExposingCountsOrStarting(t *testing.T) {
	m := NewManager(filepath.Join(t.TempDir(), "tz.json"), 1, nil)
	client := immich.NewClient("http://localhost:2283/api", "k", 1)
	taken := time.Date(2025, 12, 27, 13, 0, 0, 0, time.UTC).In(time.FixedZone("", 3600))

	m.BeginScan(true)
	m.Record(client, "a1", "Album 1", googlephotos.Photo{TakenAt: taken, HasTimezone: true}, immich.AssetMeta{Type: "IMAGE", DateTimeOriginal: "2025-12-27T13:00:00Z"})

	mid := m.Status()
	if !mid.Scanning || mid.AffectedCount != 0 {
		t.Fatalf("expected mid-scan counts to stay hidden, got %+v", mid)
	}
	if _, err := m.Start(context.Background()); err == nil {
		t.Fatal("expected Start to reject while scanning is in progress")
	}

	m.Record(client, "a2", "Album 2", googlephotos.Photo{TakenAt: taken, HasTimezone: true}, immich.AssetMeta{Type: "IMAGE", DateTimeOriginal: "2025-12-27T13:00:00Z"})
	m.FinishScan(true)

	done := m.Status()
	if done.Scanning || !done.Scanned || done.AffectedCount != 2 || done.AlbumCount != 2 {
		t.Fatalf("expected final count after FinishScan, got %+v", done)
	}
}
