package immich

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestNormalizeAssetName(t *testing.T) {
	tests := map[string]string{
		"gp_abc.jpg":         "gp_abc",
		"gp_abc.cmp.jpg":     "gp_abc",
		"gp_abc.MP.jpg":      "gp_abc",
		"gp_abc.mov":         "gp_abc",
		"gp_abc.cmp.mp4":     "gp_abc",
		"original-photo.jpg": "original-photo",
	}
	for input, want := range tests {
		if got := NormalizeAssetName(input); got != want {
			t.Errorf("NormalizeAssetName(%q) = %q, want %q", input, got, want)
		}
	}
}

func TestAssetIndexSeparatesImagesAndVideos(t *testing.T) {
	index := NewAssetIndex()
	index.Add("img1", "gp_abc.cmp.jpg", "IMAGE", "")
	index.Add("vid1", "gp_abc.cmp.mp4", "VIDEO", "")
	index.Add("vid2", "gp_xyz.MOV", "", "")

	if id, ok := index.FindImage("gp_abc"); !ok || id != "img1" {
		t.Fatalf("expected image img1, got %q (%v)", id, ok)
	}
	if id, ok := index.FindVideo("gp_abc", ""); !ok || id != "vid1" {
		t.Fatalf("expected video vid1, got %q (%v)", id, ok)
	}
	if id, ok := index.FindVideo("gp_xyz", ""); !ok || id != "vid2" {
		t.Fatalf("expected inferred video vid2, got %q (%v)", id, ok)
	}
	if !index.IDs["img1"] || !index.IDs["vid1"] {
		t.Fatal("expected both IDs to be indexed")
	}
	if index.Types["img1"] != "IMAGE" || index.Types["vid1"] != "VIDEO" {
		t.Fatalf("unexpected types: %#v", index.Types)
	}
}

func TestSearchAssetsUsesFilterAndCursor(t *testing.T) {
	requests := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
		var body map[string]interface{}
		json.NewDecoder(r.Body).Decode(&body)
		w.Header().Set("Content-Type", "application/json")
		if body["cursor"] == "next" {
			w.Write([]byte(`{"assets":{"items":[{"id":"vid1","originalFileName":"gp_def.mov","type":"VIDEO"}],"nextCursor":null,"nextPage":null}}`))
			return
		}
		w.Write([]byte(`{"assets":{"items":[{"id":"img1","originalFileName":"gp_abc.jpg","type":"IMAGE"}],"nextCursor":"next","nextPage":null}}`))
	}))
	defer server.Close()

	client := NewClient(server.URL, "key", 1)
	index, err := client.SearchAssets(context.Background(), "gphotos2immich-go", "")
	if err != nil {
		t.Fatalf("search failed: %v", err)
	}
	if requests != 2 {
		t.Fatalf("expected 2 requests, got %d", requests)
	}
	if id, ok := index.FindImage("gp_abc"); !ok || id != "img1" {
		t.Fatalf("expected image img1, got %q (%v)", id, ok)
	}
	if id, ok := index.FindVideo("gp_def", ""); !ok || id != "vid1" {
		t.Fatalf("expected video vid1, got %q (%v)", id, ok)
	}
}

func TestSearchAssetsFallsBackToDeviceID(t *testing.T) {
	filterRequests := 0
	legacyRequests := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]interface{}
		json.NewDecoder(r.Body).Decode(&body)
		w.Header().Set("Content-Type", "application/json")
		if _, hasFilter := body["filter"]; hasFilter {
			filterRequests++
			// Simulate an older server that ignores the filter and returns
			// an unrelated asset.
			w.Write([]byte(`{"assets":{"items":[{"id":"other","originalFileName":"holiday.jpg","type":"IMAGE"}],"nextPage":null}}`))
			return
		}
		legacyRequests++
		w.Write([]byte(`{"assets":{"items":[{"id":"img1","originalFileName":"gp_abc.jpg","type":"IMAGE"}],"nextPage":null}}`))
	}))
	defer server.Close()

	client := NewClient(server.URL, "key", 1)
	index, err := client.SearchAssets(context.Background(), "gphotos2immich-go", "")
	if err != nil {
		t.Fatalf("search failed: %v", err)
	}
	if filterRequests != 1 || legacyRequests != 1 {
		t.Fatalf("expected one filtered and one legacy request, got %d/%d", filterRequests, legacyRequests)
	}
	if id, ok := index.FindImage("gp_abc"); !ok || id != "img1" {
		t.Fatalf("expected legacy result img1, got %q (%v)", id, ok)
	}
	if index.IDs["other"] {
		t.Fatal("ignored-filter result must not leak into the index")
	}
}

func TestGetAlbumFallsBackToSearchForV3(t *testing.T) {
	searchPayloads := []map[string]interface{}{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/albums/album-1"):
			w.Write([]byte(`{"id":"album-1","albumName":"Werkjaar"}`))
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/search/metadata"):
			var body map[string]interface{}
			json.NewDecoder(r.Body).Decode(&body)
			searchPayloads = append(searchPayloads, body)
			w.Write([]byte(`{"assets":{"items":[
				{"id":"asset-1","originalFileName":"gp_one.jpg","type":"IMAGE","ownerId":"user-1"},
				{"id":"asset-2","originalFileName":"gp_two.mp4","type":"VIDEO","ownerId":"user-2","livePhotoVideoId":"asset-1"}
			],"nextPage":null}}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	client := NewClient(server.URL, "key", 1)
	album, err := client.GetAlbum(context.Background(), "album-1")
	if err != nil {
		t.Fatalf("GetAlbum failed: %v", err)
	}
	if len(album.Assets) != 2 {
		t.Fatalf("assets = %#v", album.Assets)
	}
	if album.Assets[0].OwnerID != "user-1" || album.Assets[1].LivePhotoVideoID != "asset-1" {
		t.Fatalf("assets = %#v", album.Assets)
	}
	if len(searchPayloads) != 1 {
		t.Fatalf("search payloads = %d", len(searchPayloads))
	}
	albumIDs, ok := searchPayloads[0]["albumIds"].([]interface{})
	if !ok || len(albumIDs) != 1 || albumIDs[0] != "album-1" {
		t.Fatalf("albumIds payload = %#v", searchPayloads[0]["albumIds"])
	}
}

func TestGetAlbumKeepsLegacyAssetsWithoutSearch(t *testing.T) {
	searchRequests := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if strings.HasSuffix(r.URL.Path, "/search/metadata") {
			searchRequests++
			w.Write([]byte(`{"assets":{"items":[],"nextPage":null}}`))
			return
		}
		w.Write([]byte(`{"id":"album-1","albumName":"Werkjaar","assets":[{"id":"legacy-1","originalFileName":"gp_legacy.jpg","type":"IMAGE"}]}`))
	}))
	defer server.Close()

	client := NewClient(server.URL, "key", 1)
	album, err := client.GetAlbum(context.Background(), "album-1")
	if err != nil {
		t.Fatalf("GetAlbum failed: %v", err)
	}
	if len(album.Assets) != 1 || album.Assets[0].Id != "legacy-1" {
		t.Fatalf("assets = %#v", album.Assets)
	}
	if searchRequests != 0 {
		t.Fatalf("search must not run when the album already has assets")
	}
}

func TestListAlbumAssetsStopsWhenPaginationRepeats(t *testing.T) {
	requests := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"assets":{"items":[{"id":"asset-1","originalFileName":"gp_one.jpg","type":"IMAGE"}],"nextPage":"2"}}`))
	}))
	defer server.Close()

	client := NewClient(server.URL, "key", 1)
	assets, err := client.ListAlbumAssets(context.Background(), "album-1")
	if err != nil {
		t.Fatalf("ListAlbumAssets failed: %v", err)
	}
	if len(assets) != 1 || assets[0].Id != "asset-1" {
		t.Fatalf("assets = %#v", assets)
	}
	if requests != 2 {
		t.Fatalf("expected the repeated page to stop after 2 requests, got %d", requests)
	}
}

func TestGetUserReturnsHTTPError(t *testing.T) {
	requests := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
		http.Error(w, `{"message":"Invalid API key"}`, http.StatusUnauthorized)
	}))
	defer server.Close()

	client := NewClient(server.URL, "bad-key", 1)
	_, _, err := client.GetUser(context.Background())
	if err == nil {
		t.Fatal("expected an error")
	}
	if requests != 1 {
		t.Fatalf("expected a 4xx response not to be retried, got %d requests", requests)
	}

	var httpErr *HTTPError
	if !errors.As(err, &httpErr) {
		t.Fatalf("expected *HTTPError, got %T: %v", err, err)
	}
	if httpErr.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected status 401, got %d", httpErr.StatusCode)
	}
}

func TestListUsers(t *testing.T) {
	var gotPath string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		if r.Header.Get("x-api-key") != "key" {
			t.Errorf("missing api key header")
		}
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`[
			{"id":"owner-warre","name":"Warre","email":"warre@example.com"},
			{"id":"owner-lotte","name":"Lotte","email":"lotte@example.com"}
		]`))
	}))
	defer server.Close()

	users, err := NewClient(server.URL, "key", 1).ListUsers(context.Background())
	if err != nil {
		t.Fatalf("ListUsers failed: %v", err)
	}
	if gotPath != "/users" {
		t.Fatalf("path = %q", gotPath)
	}
	if len(users) != 2 {
		t.Fatalf("users = %#v", users)
	}
	if users[0].ID != "owner-warre" || users[0].Name != "Warre" || users[0].Email != "warre@example.com" {
		t.Fatalf("first user = %#v", users[0])
	}
	if users[1].ID != "owner-lotte" {
		t.Fatalf("second user = %#v", users[1])
	}
}

func TestListUsersHTTPError(t *testing.T) {
	requests := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
		http.Error(w, `{"message":"forbidden"}`, http.StatusForbidden)
	}))
	defer server.Close()

	if _, err := NewClient(server.URL, "key", 1).ListUsers(context.Background()); err == nil {
		t.Fatal("expected an error")
	}
	if requests != 1 {
		t.Fatalf("a 4xx response must not be retried, got %d requests", requests)
	}
}

func TestAlbumAssetsParseOwnerID(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/albums/album-1" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{
			"id":"album-1",
			"albumName":"Familie",
			"assets":[
				{"id":"a1","originalFileName":"one.jpg","type":"IMAGE","ownerId":"owner-warre"},
				{"id":"a2","originalFileName":"two.jpg","type":"IMAGE","ownerId":"owner-lotte"},
				{"id":"a3","originalFileName":"three.jpg","type":"IMAGE"}
			]
		}`))
	}))
	defer server.Close()

	album, err := NewClient(server.URL, "key", 1).GetAlbum(context.Background(), "album-1")
	if err != nil {
		t.Fatalf("GetAlbum failed: %v", err)
	}
	if len(album.Assets) != 3 {
		t.Fatalf("assets = %#v", album.Assets)
	}
	if album.Assets[0].OwnerID != "owner-warre" || album.Assets[1].OwnerID != "owner-lotte" {
		t.Fatalf("owner ids were not parsed: %#v", album.Assets)
	}
	if album.Assets[2].OwnerID != "" {
		t.Fatalf("a missing ownerId must stay empty: %#v", album.Assets[2])
	}
}

func TestGetAssetParsesOwnerID(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/assets/a1" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"id":"a1","type":"IMAGE","ownerId":"owner-papa"}`))
	}))
	defer server.Close()

	asset, err := NewClient(server.URL, "key", 1).GetAsset(context.Background(), "a1")
	if err != nil {
		t.Fatalf("GetAsset failed: %v", err)
	}
	if asset.OwnerID != "owner-papa" {
		t.Fatalf("owner id = %q", asset.OwnerID)
	}
}

func TestDownloadAssetFlagsMissingDownloadPermission(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/assets/a1/original" {
			http.NotFound(w, r)
			return
		}
		w.WriteHeader(http.StatusForbidden)
		w.Write([]byte(`{"message":"Missing required permission: asset.download"}`))
	}))
	defer server.Close()

	err := NewClient(server.URL, "key", 1).DownloadAssetToFile(context.Background(), "a1", t.TempDir()+"/a1.jpg")
	if !errors.Is(err, ErrAssetDownloadForbidden) {
		t.Fatalf("err = %v, want ErrAssetDownloadForbidden", err)
	}
	if !strings.Contains(err.Error(), "asset.download") {
		t.Fatalf("err = %v, want the permission name", err)
	}
}

func TestDownloadAssetKeepsOtherForbiddenErrors(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusForbidden)
		w.Write([]byte(`{"message":"Missing required permission: asset.read"}`))
	}))
	defer server.Close()

	err := NewClient(server.URL, "key", 1).DownloadAssetToFile(context.Background(), "a1", t.TempDir()+"/a1.jpg")
	if err == nil || errors.Is(err, ErrAssetDownloadForbidden) {
		t.Fatalf("err = %v, want an unrelated forbidden error", err)
	}
}

func TestAlbumMembershipContinuesAfterARejectedAsset(t *testing.T) {
	var batches atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		batches.Add(1)
		var request struct {
			IDs []string `json:"ids"`
		}
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			t.Error(err)
			return
		}
		results := make([]map[string]any, 0, len(request.IDs))
		for _, id := range request.IDs {
			result := map[string]any{"id": id, "success": id != "asset-0"}
			if id == "asset-0" {
				result["error"] = "no_permission"
			}
			results = append(results, result)
		}
		json.NewEncoder(w).Encode(results)
	}))
	defer server.Close()
	ids := make([]string, 201)
	for i := range ids {
		ids[i] = fmt.Sprintf("asset-%d", i)
	}
	client := NewClient(server.URL, "fixture", 1)
	var membership *AlbumMembershipError
	err := client.AddAssetsToAlbum(context.Background(), "album", ids)
	if !errors.As(err, &membership) || len(membership.Pending) != 1 || membership.Pending[0] != "asset-0" {
		t.Fatalf("expected one unresolved ID, got %+v (%v)", membership, err)
	}
	if batches.Load() != 3 {
		t.Fatalf("sent %d batches, want all 3", batches.Load())
	}
}

func TestCanonicalAPIURLKeepsBasePathsAndNonDefaultPorts(t *testing.T) {
	for input, want := range map[string]string{
		"https://IMMICH.example.test:443/api/":    "https://immich.example.test/api",
		"https://immich.example.test/api":         "https://immich.example.test/api",
		"http://IMMICH.example.test:80/media/api": "http://immich.example.test/media/api",
		"https://IMMICH.example.test:2443/api":    "https://immich.example.test:2443/api",
		"http://[FE80::1%25LAN]:80/api":           "http://[fe80::1%25LAN]/api",
	} {
		if got := NewClient(input, "", 1).CanonicalAPIURL(); got != want {
			t.Errorf("%s canonicalizes to %s, want %s", input, got, want)
		}
	}
}

func TestTimeFormattingHelpers(t *testing.T) {
	utcTime := time.Date(2025, 12, 27, 13, 0, 0, 0, time.UTC)
	if got := FormatDateTimeOriginal(utcTime); got != "2025-12-27T13:00:00+00:00" {
		t.Fatalf("FormatDateTimeOriginal(UTC) = %q", got)
	}
	plusOne := utcTime.In(time.FixedZone("", 3600))
	if got := FormatDateTimeOriginal(plusOne); got != "2025-12-27T14:00:00+01:00" {
		t.Fatalf("FormatDateTimeOriginal(+01:00) = %q", got)
	}

	tzCases := map[int]string{
		0:      "UTC+0",
		3600:   "UTC+1",
		7200:   "UTC+2",
		-18000: "UTC-5",
		19800:  "UTC+5:30",
		-12600: "UTC-3:30",
	}
	for sec, want := range tzCases {
		if got := FormatTimeZone(sec); got != want {
			t.Errorf("FormatTimeZone(%d) = %q, want %q", sec, got, want)
		}
	}

	for _, tz := range []string{"", "UTC", "utc+0", "UTC-0", "UTC+00:00", "Etc/UTC", "Etc/GMT", "Z", "+00:00", "-00:00"} {
		if !IsUTCTimeZone(tz) {
			t.Errorf("IsUTCTimeZone(%q) = false, want true", tz)
		}
	}
	for _, tz := range []string{"UTC+1", "Europe/Berlin", "America/New_York", "UTC-5"} {
		if IsUTCTimeZone(tz) {
			t.Errorf("IsUTCTimeZone(%q) = true, want false", tz)
		}
	}

	if !ParseAssetTime("").IsZero() || !ParseAssetTime("invalid").IsZero() {
		t.Fatal("empty/invalid timestamp must return zero time")
	}
	parsed := ParseAssetTime("2025-12-27T13:00:00.123Z")
	if parsed.IsZero() || parsed.Unix() != utcTime.Unix() {
		t.Fatalf("ParseAssetTime = %v", parsed)
	}
}

func TestSearchAssetsPopulatesMeta(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"assets":{"items":[
			{"id":"img1","originalFileName":"gp_a.jpg","type":"IMAGE","localDateTime":"2025-12-27T13:00:00.000Z","exifInfo":{"description":"desc","dateTimeOriginal":"2025-12-27T13:00:00.000Z","timeZone":null}},
			{"id":"img2","originalFileName":"gp_b.jpg","type":"IMAGE","localDateTime":"","exifInfo":{"description":"","dateTimeOriginal":"","timeZone":"Europe/Berlin"}}
		],"nextCursor":null,"nextPage":null}}`))
	}))
	defer server.Close()

	index, err := NewClient(server.URL, "key", 1).SearchAssets(context.Background(), "gphotos2immich-go", "")
	if err != nil {
		t.Fatalf("SearchAssets failed: %v", err)
	}
	m1 := index.Meta["img1"]
	if m1.Type != "IMAGE" || m1.DateTimeOriginal != "2025-12-27T13:00:00.000Z" || m1.TimeZone != "" {
		t.Fatalf("img1 meta = %+v", m1)
	}
	m2 := index.Meta["img2"]
	if m2.DateTimeOriginal != "" || m2.TimeZone != "Europe/Berlin" {
		t.Fatalf("img2 meta = %+v", m2)
	}
}

func TestUpdateAssetMetadata(t *testing.T) {
	var bodies []map[string]string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPut || r.URL.Path != "/assets/a1" {
			http.NotFound(w, r)
			return
		}
		var body map[string]string
		json.NewDecoder(r.Body).Decode(&body)
		bodies = append(bodies, body)
		w.Write([]byte(`{}`))
	}))
	defer server.Close()

	client := NewClient(server.URL, "key", 1)
	// Empty update is a no-op
	if err := client.UpdateAssetMetadata(context.Background(), "a1", AssetMetadataUpdate{}); err != nil {
		t.Fatalf("empty update failed: %v", err)
	}
	if err := client.UpdateAssetMetadata(context.Background(), "a1", AssetMetadataUpdate{Description: "hi", DateTimeOriginal: "2025-12-27T14:00:00+01:00"}); err != nil {
		t.Fatalf("combined update failed: %v", err)
	}
	if err := client.UpdateAssetMetadata(context.Background(), "a1", AssetMetadataUpdate{DateTimeOriginal: "2025-12-27T14:00:00+01:00"}); err != nil {
		t.Fatalf("date-only update failed: %v", err)
	}
	if len(bodies) != 2 {
		t.Fatalf("expected 2 requests, got %d", len(bodies))
	}
	if bodies[0]["description"] != "hi" || bodies[0]["dateTimeOriginal"] != "2025-12-27T14:00:00+01:00" {
		t.Fatalf("body[0] = %#v", bodies[0])
	}
	if _, hasDesc := bodies[1]["description"]; hasDesc || bodies[1]["dateTimeOriginal"] != "2025-12-27T14:00:00+01:00" {
		t.Fatalf("body[1] = %#v", bodies[1])
	}
}

func TestBulkUpdateTimeZoneBatchesBy100(t *testing.T) {
	var sizes []int
	var gotTZ string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPut || r.URL.Path != "/assets" {
			http.NotFound(w, r)
			return
		}
		var body struct {
			IDs      []string `json:"ids"`
			TimeZone string   `json:"timeZone"`
		}
		json.NewDecoder(r.Body).Decode(&body)
		sizes = append(sizes, len(body.IDs))
		gotTZ = body.TimeZone
		w.WriteHeader(http.StatusNoContent)
	}))
	defer server.Close()

	ids := make([]string, 205)
	for i := range ids {
		ids[i] = fmt.Sprintf("id-%d", i)
	}
	client := NewClient(server.URL, "key", 1)
	if err := client.BulkUpdateTimeZone(context.Background(), ids, "UTC+2"); err != nil {
		t.Fatalf("BulkUpdateTimeZone failed: %v", err)
	}
	if len(sizes) != 3 || sizes[0] != 100 || sizes[1] != 100 || sizes[2] != 5 || gotTZ != "UTC+2" {
		t.Fatalf("batches = %v tz = %q", sizes, gotTZ)
	}
}

func TestNormalizeChecksumAndIndexLookup(t *testing.T) {
	want := "435be445eef83776ca3aaa9a9d53e8c1d20653d1"
	for _, raw := range []string{
		"Q1vkRe74N3bKOqqanVPowdIGU9E",
		"Q1vkRe74N3bKOqqanVPowdIGU9E=",
		"435BE445EEF83776CA3AAA9A9D53E8C1D20653D1",
		want,
	} {
		if got := NormalizeChecksum(raw); got != want {
			t.Errorf("NormalizeChecksum(%q) = %q, want %q", raw, got, want)
		}
	}
	if got := NormalizeChecksum("not-a-sha1"); got != "" {
		t.Fatalf("expected empty for invalid checksum, got %q", got)
	}

	idx := NewAssetIndex()
	idx.AddChecksum("Q1vkRe74N3bKOqqanVPowdIGU9E=", "orig-1")
	if id, ok := idx.FindByChecksum("Q1vkRe74N3bKOqqanVPowdIGU9E"); !ok || id != "orig-1" {
		t.Fatalf("FindByChecksum = (%q, %v), want (orig-1, true)", id, ok)
	}
}
