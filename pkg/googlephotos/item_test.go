package googlephotos

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"testing"
	"time"
)

// parseRawItems decodes a raw scraped item list for fixture tests.
func parseRawItems(t *testing.T, raw string) []interface{} {
	t.Helper()
	var list []interface{}
	if err := json.Unmarshal([]byte(raw), &list); err != nil {
		t.Fatalf("failed to decode fixture: %v", err)
	}
	return list
}

// The album metadata marks videos with a video-info object (real fixture:
// an iPhone MOV shared into an album, trimmed to the relevant structure).
func TestItemIsVideoDetectsVideoMetadata(t *testing.T) {
	video := parseRawItems(t, `[["id1",["url",1080,1920,null,null,null,null,null,[null,null,1],[1645601]],1654019272000,"x",14400000,1784785332472,["a"],[[2]],2,{"101428965":[0,"v"],"15":57048,"76647426":[46929,null,1080,1920,null,4,134,null,[[1,null,1080,1920]],0,null,null,null,["url"]]}]]`)
	if !itemIsVideo(video[0].([]interface{})) {
		t.Fatal("expected video item to be detected as video")
	}
}

// Photos and motion-photo containers carry no video-info object (real
// fixtures from a Pixel motion photo and a plain JPEG).
func TestItemIsVideoFalseForPhotosAndMotionPhotos(t *testing.T) {
	photo := parseRawItems(t, `[["id2",["url",3072,4080,null,null,null,null,null,[null,null,1],[10326927]],1788523856669,"x",19800000,1788528482978,["a"],[[2]],2,{"101428965":[0,"v"],"146008172":[null,2054],"15":57689}]]`)
	if itemIsVideo(photo[0].([]interface{})) {
		t.Fatal("expected motion photo item to not be detected as video")
	}
	plain := parseRawItems(t, `[["id3",["url",400,300,null,null,null,null,null,[null,null,1],[9740727]],1262300400000,"x",3600000,1788502661928,["a"],[[2]],2,{"101428965":[0,"v"],"15":29}]]`)
	if itemIsVideo(plain[0].([]interface{})) {
		t.Fatal("expected plain photo item to not be detected as video")
	}
	// Empty and malformed arrays must not crash or claim video.
	if itemIsVideo(nil) || itemIsVideo([]interface{}{"str"}) {
		t.Fatal("malformed item arrays must not be detected as video")
	}
}

// parsePhotoItems must carry the video flag through to the Photo struct.
func TestParsePhotoItemsSetsIsVideo(t *testing.T) {
	list := parseRawItems(t, `[["id1",["url1",1080,1920,null,null,null,null,null,[null,null,1],[1645601]],1654019272000,"x",14400000,1784785332472,["a"],[[2]],2,{"76647426":[46929,null,1080,1920,null,4,134]}],["id2",["url2",400,300,null,null,null,null,null,[null,null,1],[9740727]],1262300400000,"x",3600000,1788502661928,["a"],[[2]],2,{"15":29}]]`)
	photos := parsePhotoItems(list, nil)
	if len(photos) != 2 {
		t.Fatalf("expected 2 photos, got %d", len(photos))
	}
	if !photos[0].IsVideo {
		t.Fatal("expected first item (video metadata present) to have IsVideo set")
	}
	if photos[1].IsVideo {
		t.Fatal("expected second item (plain photo) to not have IsVideo set")
	}
}

// The iPhone regression: a video item whose =dv stream carries Apple Live
// Photo QuickTime metadata must still classify as a standalone video.
// These iPhone clips keep their live-photo tags after being shared to a
// Google Photos album, so byte sniffing alone would call them live photos.
func TestDownloadItemMediaVideoWithAppleLivePhotoTags(t *testing.T) {
	appleMOV := append(ftypBox("qt  "), bytes.Repeat([]byte{0xBB}, 2048)...)
	appleMOV = append(appleMOV, []byte("com.apple.quicktime.live-photo")...)
	client := newTestClient(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/item=d":
			w.Header().Set("Content-Type", "image/jpeg")
			w.Write(fakeJPEG())
		case "/item=dv":
			w.Header().Set("Content-Type", "video/quicktime")
			w.Write(appleMOV)
		default:
			http.NotFound(w, r)
		}
	}))
	media, err := DownloadItemMedia(context.Background(), client, Photo{URL: "/item", IsVideo: true})
	if err != nil {
		t.Fatalf("download failed: %v", err)
	}
	defer media.Close()
	if media.Kind != "video" {
		t.Fatalf("expected video, got kind %q", media.Kind)
	}
	if media.Ext != ".mov" {
		t.Fatalf("expected .mov extension, got %q", media.Ext)
	}
	got, err := payloadToBytes(media.Primary)
	if err != nil || !bytes.Equal(got, appleMOV) {
		t.Fatal("expected the =dv video bytes as primary data")
	}
	if media.Video != nil {
		t.Fatal("a standalone video must not carry a live-photo sidecar")
	}
}

// Issue #21 end-to-end: an iPhone HEIC Live Photo must produce a live photo
// with the HEIC still as primary data, not the .mov clip, and fetch =dv once.
func TestDownloadItemMediaHeicLivePhoto(t *testing.T) {
	heic := append(ftypBox("heic"), bytes.Repeat([]byte{0x11}, 2048)...)
	sidecar := videoPayload("qt  ")
	sidecar = append(sidecar, []byte("com.apple.quicktime.content.identifier")...)
	var dvHits int
	client := newTestClient(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/item=d":
			w.Header().Set("Content-Type", "image/heif")
			w.Write(heic)
		case "/item=dv":
			dvHits++
			w.Header().Set("Content-Type", "video/quicktime")
			w.Write(sidecar)
		default:
			http.NotFound(w, r)
		}
	}))
	media, err := DownloadItemMedia(context.Background(), client, Photo{URL: "/item"})
	if err != nil {
		t.Fatalf("download failed: %v", err)
	}
	defer media.Close()
	if dvHits != 1 {
		t.Fatalf("expected =dv to be fetched once, got %d", dvHits)
	}
	if media.Kind != "live" {
		t.Fatalf("expected live photo, got kind %q", media.Kind)
	}
	if got, _ := payloadToBytes(media.Primary); !bytes.Equal(got, heic) {
		t.Fatal("expected the HEIC still as primary data")
	}
	if got, _ := payloadToBytes(media.Video); !bytes.Equal(got, sidecar) {
		t.Fatal("expected the QuickTime clip as sidecar data")
	}
}

// A plain HEIC photo must be an image, not a video.
func TestDownloadItemMediaPlainHeic(t *testing.T) {
	heic := append(ftypBox("heic"), bytes.Repeat([]byte{0x11}, 2048)...)
	client := newTestClient(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/item=d":
			w.Header().Set("Content-Type", "image/heif")
			w.Write(heic)
		default:
			http.NotFound(w, r)
		}
	}))
	media, err := DownloadItemMedia(context.Background(), client, Photo{URL: "/item"})
	if err != nil {
		t.Fatalf("download failed: %v", err)
	}
	defer media.Close()
	if media.Kind != "image" {
		t.Fatalf("expected image, got kind %q", media.Kind)
	}
	if media.Ext != ".heic" {
		t.Fatalf("expected .heic extension, got %q", media.Ext)
	}
}

// Plain videos fetch =dv directly once without downloading the =d poster frame.
func TestDownloadItemMediaPlainVideo(t *testing.T) {
	mp4 := videoPayload("isom")
	var dHits, dvHits int
	client := newTestClient(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/item=d":
			dHits++
			w.Header().Set("Content-Type", "image/jpeg")
			w.Write(fakeJPEG())
		case "/item=dv":
			dvHits++
			w.Header().Set("Content-Type", "video/mp4")
			w.Write(mp4)
		default:
			http.NotFound(w, r)
		}
	}))
	media, err := DownloadItemMedia(context.Background(), client, Photo{URL: "/item", IsVideo: true})
	if err != nil {
		t.Fatalf("download failed: %v", err)
	}
	defer media.Close()
	if dHits != 0 || dvHits != 1 {
		t.Fatalf("expected =d:0 =dv:1, got =d:%d =dv:%d", dHits, dvHits)
	}
	if got, _ := payloadToBytes(media.Primary); media.Kind != "video" || !bytes.Equal(got, mp4) {
		t.Fatalf("expected video with raw =dv bytes, got kind %q size %d", media.Kind, media.Primary.Size())
	}
}

// Large videos exceeding the RAM budget spill to disk cleanly.
func TestDownloadItemMediaSpillsLargeVideoToDisk(t *testing.T) {
	mp4 := videoPayload("isom")
	client := newTestClient(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/item=dv":
			w.Header().Set("Content-Type", "video/mp4")
			w.Write(mp4)
		default:
			http.NotFound(w, r)
		}
	}))
	client.SetTempDir(t.TempDir())
	client.SetMemoryBudget(NewFixedMemoryBudget(256))

	media, err := DownloadItemMedia(context.Background(), client, Photo{URL: "/item", IsVideo: true})
	if err != nil {
		t.Fatalf("download failed: %v", err)
	}
	defer media.Close()
	if !media.Primary.IsFileBacked() {
		t.Fatal("expected large video to spill to disk")
	}
	if got, _ := payloadToBytes(media.Primary); !bytes.Equal(got, mp4) {
		t.Fatal("spilled video bytes mismatch")
	}
}

// Photo items keep live-photo pairing: a real live photo serves its image
// on =d and the motion video on =dv, fetching =dv only once.
func TestDownloadItemMediaLivePhoto(t *testing.T) {
	jpg := fakeJPEG()
	sidecar := videoPayload("qt  ")
	sidecar = append(sidecar, []byte("com.apple.quicktime.still-image-time")...)
	var dvHits int
	client := newTestClient(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/item=d":
			w.Header().Set("Content-Type", "image/jpeg")
			w.Write(jpg)
		case "/item=dv":
			dvHits++
			w.Header().Set("Content-Type", "video/quicktime")
			w.Write(sidecar)
		default:
			http.NotFound(w, r)
		}
	}))
	media, err := DownloadItemMedia(context.Background(), client, Photo{URL: "/item"})
	if err != nil {
		t.Fatalf("download failed: %v", err)
	}
	defer media.Close()
	if dvHits != 1 {
		t.Fatalf("expected =dv to be fetched once, got %d", dvHits)
	}
	if media.Kind != "live" {
		t.Fatalf("expected live photo, got kind %q", media.Kind)
	}
	if got, _ := payloadToBytes(media.Primary); !bytes.Equal(got, jpg) {
		t.Fatal("expected the =d image bytes as primary data")
	}
	if got, _ := payloadToBytes(media.Video); !bytes.Equal(got, sidecar) {
		t.Fatal("expected the =dv bytes as the live photo video component")
	}
}

// A plain image stays an image, with no sidecar fetches.
func TestDownloadItemMediaPlainImage(t *testing.T) {
	client := newTestClient(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/item=d":
			w.Header().Set("Content-Type", "image/jpeg")
			w.Write(fakeJPEG())
		default:
			http.NotFound(w, r)
		}
	}))
	media, err := DownloadItemMedia(context.Background(), client, Photo{URL: "/item"})
	if err != nil {
		t.Fatalf("download failed: %v", err)
	}
	defer media.Close()
	if media.Kind != "image" {
		t.Fatalf("expected image, got kind %q", media.Kind)
	}
}

// If the album metadata says video but =dv serves nothing usable, the item
// must fail loudly instead of silently uploading a poster frame.
func TestDownloadItemMediaVideoItemWithoutStream(t *testing.T) {
	client := newTestClient(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/item=d":
			w.Header().Set("Content-Type", "image/jpeg")
			w.Write(fakeJPEG())
		case "/item=dv":
			http.NotFound(w, r)
		default:
			http.NotFound(w, r)
		}
	}))
	_, err := DownloadItemMedia(context.Background(), client, Photo{URL: "/item", IsVideo: true})
	if err == nil {
		t.Fatal("expected an error when a video item has no usable video stream")
	}
}

func TestParsePhotoItemsPreservesTimezoneOffset(t *testing.T) {
	tests := []struct {
		name       string
		raw        string
		wantHasTZ  bool
		wantOffset int
		wantRFC    string
	}{
		{
			name:       "UTC+1",
			raw:        `[["id1",["url1",400,300],1766840400000,"x",3600000,1766844000000]]`,
			wantHasTZ:  true,
			wantOffset: 3600,
			wantRFC:    "2025-12-27T14:00:00+01:00",
		},
		{
			name:       "UTC+2",
			raw:        `[["id2",["url2",400,300],1766840400000,"x",7200000,1766844000000]]`,
			wantHasTZ:  true,
			wantOffset: 7200,
			wantRFC:    "2025-12-27T15:00:00+02:00",
		},
		{
			name:       "UTC+5:30",
			raw:        `[["id3",["url3",400,300],1766840400000,"x",19800000,1766844000000]]`,
			wantHasTZ:  true,
			wantOffset: 19800,
			wantRFC:    "2025-12-27T18:30:00+05:30",
		},
		{
			name:       "UTC-5",
			raw:        `[["id4",["url4",400,300],1766840400000,"x",-18000000,1766844000000]]`,
			wantHasTZ:  true,
			wantOffset: -18000,
			wantRFC:    "2025-12-27T08:00:00-05:00",
		},
		{
			name:       "explicit UTC+0",
			raw:        `[["id5",["url5",400,300],1766840400000,"x",0,1766844000000]]`,
			wantHasTZ:  true,
			wantOffset: 0,
			wantRFC:    "2025-12-27T13:00:00Z",
		},
		{
			name:      "null offset",
			raw:       `[["id6",["url6",400,300],1766840400000,"x",null,1766844000000]]`,
			wantHasTZ: false,
		},
		{
			name:      "missing offset",
			raw:       `[["id7",["url7",400,300],1766840400000,"x"]]`,
			wantHasTZ: false,
		},
		{
			name:      "out of range offset",
			raw:       `[["id8",["url8",400,300],1766840400000,"x",99999999,1766844000000]]`,
			wantHasTZ: false,
		},
		{
			name:      "non-minute offset",
			raw:       `[["id9",["url9",400,300],1766840400000,"x",3600500,1766844000000]]`,
			wantHasTZ: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			photos := parsePhotoItems(parseRawItems(t, tt.raw), nil)
			if len(photos) != 1 {
				t.Fatalf("expected 1 photo, got %d", len(photos))
			}
			p := photos[0]
			if p.HasTimezone != tt.wantHasTZ {
				t.Fatalf("HasTimezone = %v, want %v", p.HasTimezone, tt.wantHasTZ)
			}
			if p.TakenAt.UnixMilli() != 1766840400000 {
				t.Fatalf("UnixMilli = %d, want 1766840400000", p.TakenAt.UnixMilli())
			}
			if tt.wantHasTZ {
				_, offset := p.TakenAt.Zone()
				if offset != tt.wantOffset {
					t.Fatalf("zone offset = %d, want %d", offset, tt.wantOffset)
				}
				if got := p.TakenAt.Format(time.RFC3339); got != tt.wantRFC {
					t.Fatalf("RFC3339 = %q, want %q", got, tt.wantRFC)
				}
			}
		})
	}
}

func TestParsePhotoItemsDedupKeyAndLiveMeta(t *testing.T) {
	raw := `[
		["live1",["url1",3024,4032],1766840400000,"Q1vkRe74N3bKOqqanVPowdIGU9E",3600000,1766844000000,["c"],[[2]],2,{"146008172":[null,2994],"15":11784}],
		["plain1",["url2",3024,4032],1766840400000,"abc123dedup",3600000,1766844000000,["c"],[[2]],2,{"15":11784}]
	]`
	photos := parsePhotoItems(parseRawItems(t, raw), nil)
	if len(photos) != 2 {
		t.Fatalf("expected 2 photos, got %d", len(photos))
	}
	if photos[0].DedupKey != "Q1vkRe74N3bKOqqanVPowdIGU9E" || !photos[0].IsLivePhoto || !photos[0].HasExtMeta || photos[0].IsVideo {
		t.Fatalf("live photo = %+v", photos[0])
	}
	if photos[1].DedupKey != "abc123dedup" || photos[1].IsLivePhoto || !photos[1].HasExtMeta || photos[1].IsVideo {
		t.Fatalf("plain photo = %+v", photos[1])
	}
}

func TestDownloadItemMediaLivePhotoWithoutQuickTimeMarkersAndWideAtom(t *testing.T) {
	jpg := fakeJPEG()
	// QuickTime .mov that starts with a "wide" atom and has NO com.apple.quicktime.* tags.
	wideMOV := []byte{0x00, 0x00, 0x00, 0x08, 'w', 'i', 'd', 'e', 0x00, 0x00, 0x10, 0x00, 'm', 'd', 'a', 't'}
	wideMOV = append(wideMOV, bytes.Repeat([]byte{0xCC}, 2048)...)

	if !isVideoMagicBytes(wideMOV) {
		t.Fatal("expected QuickTime wide atom to be recognized as video magic")
	}

	client := newTestClient(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/live=d":
			w.Header().Set("Content-Type", "image/jpeg")
			w.Write(jpg)
		case "/live=dv":
			w.Header().Set("Content-Type", "video/quicktime")
			w.Write(wideMOV)
		default:
			http.NotFound(w, r)
		}
	}))

	media, err := DownloadItemMedia(context.Background(), client, Photo{
		URL:         "/live",
		IsLivePhoto: true,
		HasExtMeta:  true,
	})
	if err != nil {
		t.Fatalf("download failed: %v", err)
	}
	defer media.Close()
	if media.Kind != "live" || media.Video == nil {
		t.Fatalf("expected live photo with sidecar, got kind=%q video=%v", media.Kind, media.Video)
	}
	if got, _ := payloadToBytes(media.Primary); !bytes.Equal(got, jpg) {
		t.Fatal("expected JPEG still as primary asset")
	}
	if got, _ := payloadToBytes(media.Video); !bytes.Equal(got, wideMOV) {
		t.Fatal("expected QuickTime wide-atom clip as sidecar")
	}
}

func TestDownloadItemMediaPlainPhotoWithExtMetaSkipsDVProbe(t *testing.T) {
	dvHits := 0
	client := newTestClient(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/plain=d":
			w.Header().Set("Content-Type", "image/jpeg")
			w.Write(fakeJPEG())
		case "/plain=dv":
			dvHits++
			http.NotFound(w, r)
		default:
			http.NotFound(w, r)
		}
	}))

	media, err := DownloadItemMedia(context.Background(), client, Photo{
		URL:        "/plain",
		HasExtMeta: true,
	})
	if err != nil {
		t.Fatalf("download failed: %v", err)
	}
	defer media.Close()
	if dvHits != 0 {
		t.Fatalf("plain photo with ext metadata should not probe =dv, got %d hits", dvHits)
	}
	if media.Kind != "image" {
		t.Fatalf("expected image, got %q", media.Kind)
	}
}
