package googlephotos

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"testing"
)

func TestIsLikelyLivePhotoSidecar(t *testing.T) {
	marker := []byte("com.apple.quicktime.content.identifier")

	t.Run("recognizes normal live photo", func(t *testing.T) {
		data := append([]byte("video-data-"), marker...)
		if !isLikelyLivePhotoSidecar(data) {
			t.Fatal("expected Apple metadata marker to identify a Live Photo")
		}
	})

	t.Run("recognizes live photo larger than 25 MiB", func(t *testing.T) {
		data := make([]byte, 26*1024*1024)
		copy(data[len(data)-len(marker):], marker)
		if !isLikelyLivePhotoSidecar(data) {
			t.Fatal("expected file size not to override Apple metadata")
		}
	})

	t.Run("does not classify ordinary video as live photo", func(t *testing.T) {
		data := []byte{
			0x00, 0x00, 0x00, 0x18,
			'f', 't', 'y', 'p',
			'i', 's', 'o', 'm',
		}
		if isLikelyLivePhotoSidecar(data) {
			t.Fatal("ordinary video without Apple Live Photo metadata was misclassified")
		}
	})
}

func TestScrapeAlbumReportsFailedContinuation(t *testing.T) {
	client := newTestClient(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			http.NotFound(w, r)
			return
		}
		fmt.Fprint(w, `AF_initDataCallback({key:'ds:1',data:[null,[["item",["https://lh3.googleusercontent.com/item",1,1]]],"continuation"]});`)
	}))
	album, err := ScrapeAlbum(context.Background(), client, "https://photos.google.com/share/test-album")
	if album != nil || err == nil || !strings.Contains(err.Error(), "page 2") {
		t.Fatalf("album = %v, error = %v, want an incomplete album error", album, err)
	}
}

func TestReadBoundedRejectsOversizedPage(t *testing.T) {
	if _, err := readBounded(strings.NewReader("abc"), 2, fmt.Errorf("too big")); err == nil {
		t.Fatal("expected size error")
	}
	if body, err := readBounded(strings.NewReader("ab"), 2, fmt.Errorf("too big")); err != nil || string(body) != "ab" {
		t.Fatalf("body at limit = %q, %v", body, err)
	}
}
