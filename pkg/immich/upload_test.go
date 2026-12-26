package immich

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestUploadAssetFromFileStreams(t *testing.T) {
	payload := []byte("file-bytes-from-disk")
	var uploaded []byte
	var uploadedName string

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/assets" {
			t.Errorf("path = %q", r.URL.Path)
		}
		if err := r.ParseMultipartForm(10 << 20); err != nil {
			t.Errorf("parse multipart: %v", err)
		}
		file, header, err := r.FormFile("assetData")
		if err != nil {
			t.Errorf("form file: %v", err)
		} else {
			uploaded, _ = io.ReadAll(file)
			file.Close()
			uploadedName = header.Filename
		}
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"id":"asset-1","status":"created"}`))
	}))
	defer server.Close()

	path := filepath.Join(t.TempDir(), "photo.jpg")
	if err := os.WriteFile(path, payload, 0600); err != nil {
		t.Fatal(err)
	}
	client := NewClient(server.URL+"/api", "key", 1)
	id, duplicate, err := client.UploadAssetFromFile(context.Background(), path, "photo.jpg", time.Now(), "description")
	if err != nil {
		t.Fatalf("UploadAssetFromFile failed: %v", err)
	}
	if id != "asset-1" || duplicate {
		t.Fatalf("id = %q duplicate = %v", id, duplicate)
	}
	if string(uploaded) != string(payload) {
		t.Fatalf("uploaded = %q", uploaded)
	}
	if uploadedName != "photo.jpg" {
		t.Fatalf("filename = %q", uploadedName)
	}
}

func TestUploadAssetFromFileMissing(t *testing.T) {
	client := NewClient("http://example.invalid/api", "key", 1)
	if _, _, err := client.UploadAssetFromFile(context.Background(), "/does/not/exist.jpg", "x.jpg", time.Now(), ""); err == nil {
		t.Fatal("expected a missing file error")
	}
}

func TestUploadAssetFromOpenerPassesOptionsAndUsesNoTimeoutClient(t *testing.T) {
	payload := []byte("streamed-media-payload")
	var gotBody []byte
	var gotLive, gotVis string
	var closed int

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := r.ParseMultipartForm(10 << 20); err != nil {
			t.Errorf("parse multipart: %v", err)
		}
		gotLive = r.FormValue("livePhotoVideoId")
		gotVis = r.FormValue("visibility")
		file, _, err := r.FormFile("assetData")
		if err != nil {
			t.Errorf("form file: %v", err)
		} else {
			gotBody, _ = io.ReadAll(file)
			file.Close()
		}
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"id":"asset-2","status":"created"}`))
	}))
	defer server.Close()

	client := NewClient(server.URL+"/api", "key", 1)
	if client.downloadClient.Timeout != 0 {
		t.Fatalf("expected upload client to have no overall timeout, got %s", client.downloadClient.Timeout)
	}
	// Make standard API client timeout impossibly short to prove doUpload uses downloadClient.
	client.client.Timeout = 1 * time.Nanosecond

	id, dup, err := client.UploadAssetFromOpener(context.Background(), func() (io.ReadCloser, error) {
		return &trackingReadCloser{Reader: bytes.NewReader(payload), onClose: func() { closed++ }}, nil
	}, "clip.mov", time.Now(), "desc", UploadOptions{
		LivePhotoVideoID: "live-1",
		Visibility:       "hidden",
	})
	if err != nil {
		t.Fatalf("UploadAssetFromOpener failed: %v", err)
	}
	if id != "asset-2" || dup {
		t.Fatalf("id = %q dup = %v", id, dup)
	}
	if gotLive != "live-1" || gotVis != "hidden" {
		t.Fatalf("opts = live:%q vis:%q", gotLive, gotVis)
	}
	if !bytes.Equal(gotBody, payload) {
		t.Fatalf("body = %q, want %q", gotBody, payload)
	}
	if closed != 1 {
		t.Fatalf("expected opener reader to be closed once, got %d", closed)
	}
}

type trackingReadCloser struct {
	io.Reader
	onClose func()
}

func (t *trackingReadCloser) Close() error {
	if t.onClose != nil {
		t.onClose()
	}
	return nil
}
