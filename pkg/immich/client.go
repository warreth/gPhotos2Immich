package immich

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"warreth.dev/gphotos2immich/pkg/util"
)

const (
	apiMaxRetries    = 3
	apiRetryDelay    = 2 * time.Second
	uploadMaxRetries = 3
	uploadRetryDelay = 3 * time.Second
)

// ErrAssetDownloadForbidden reports that the Immich API key lacks the
// asset.download permission. Immich v3 scopes API keys per action, so a key
// that works for imports can still refuse to hand back original files.
var ErrAssetDownloadForbidden = errors.New("the Immich API key used for the connection cannot download original photos; enable the asset.download permission on that key and try again")

type Album struct {
	Shared     bool         `json:"shared"`
	AssetCount int          `json:"assetCount"`
	OwnerID    string       `json:"ownerId"`
	AlbumName  string       `json:"albumName"`
	Id         string       `json:"id"`
	Assets     []AlbumAsset `json:"assets"`
}

// AlbumAsset is one asset inside an album listing.
type AlbumAsset struct {
	Id               string    `json:"id"`
	OriginalFileName string    `json:"originalFileName"`
	Type             string    `json:"type"`
	LivePhotoVideoID string    `json:"livePhotoVideoId"`
	FileCreatedAt    time.Time `json:"fileCreatedAt"`
	LocalDateTime    string    `json:"localDateTime"`
	DateTimeOriginal string    `json:"dateTimeOriginal"`
	TimeZone         string    `json:"timeZone"`
	Description      string    `json:"description"`
	Checksum         string    `json:"checksum"`
	// OwnerID is the Immich user that owns the asset. It decides which Google
	// account an asset is uploaded with.
	OwnerID string `json:"ownerId"`
}

// AssetMeta holds the date and timezone fields Immich extracted for an asset.
type AssetMeta struct {
	Type             string
	FileCreatedAt    time.Time
	LocalDateTime    string
	DateTimeOriginal string
	TimeZone         string
}

// User is one Immich user.
type User struct {
	ID    string `json:"id"`
	Name  string `json:"name"`
	Email string `json:"email"`
}

// HTTPError is returned when Immich responds with a non-2xx status code.
// Callers can use errors.As to distinguish client errors (e.g. an invalid API
// key) from transient connection failures.
type HTTPError struct {
	StatusCode int
	Status     string
	Body       string
}

func (e *HTTPError) Error() string {
	return fmt.Sprintf("API error: %s - %s", e.Status, e.Body)
}

// AssetIndex is an in-memory view of the assets uploaded by this tool. It is
// built from album details or from a metadata search and is used for dedup and
// for checking whether persistent state entries still exist in Immich.
type AssetIndex struct {
	Images       map[string]string    // normalized Google item name -> image asset ID
	Videos       map[string]string    // normalized Google item name -> video asset ID
	VideoFiles   map[string]string    // full video filename -> video asset ID
	Checksums    map[string]string    // normalized lowercase hex SHA-1 -> asset ID
	IDs          map[string]bool      // every asset ID in the index
	Types        map[string]string    // asset ID -> IMAGE or VIDEO
	Descriptions map[string]string    // asset ID -> current description (optional)
	Meta         map[string]AssetMeta // asset ID -> extracted date/timezone metadata
	Count        int
}

// NewAssetIndex creates an empty asset index.
func NewAssetIndex() *AssetIndex {
	return &AssetIndex{
		Images:       make(map[string]string),
		Videos:       make(map[string]string),
		VideoFiles:   make(map[string]string),
		Checksums:    make(map[string]string),
		IDs:          make(map[string]bool),
		Types:        make(map[string]string),
		Descriptions: make(map[string]string),
		Meta:         make(map[string]AssetMeta),
	}
}

// NormalizeChecksum converts a SHA-1 checksum encoded as hex, standard base64,
// raw standard base64, URL base64, or raw URL base64 into lowercase hex.
func NormalizeChecksum(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	if len(raw) == 40 {
		if b, err := hex.DecodeString(raw); err == nil && len(b) == 20 {
			return hex.EncodeToString(b)
		}
	}
	for _, enc := range []*base64.Encoding{
		base64.StdEncoding,
		base64.RawStdEncoding,
		base64.URLEncoding,
		base64.RawURLEncoding,
	} {
		if b, err := enc.DecodeString(raw); err == nil && len(b) == 20 {
			return hex.EncodeToString(b)
		}
	}
	return ""
}

// AddChecksum records a normalized SHA-1 checksum -> asset ID mapping.
func (i *AssetIndex) AddChecksum(checksum, id string) {
	if i == nil || id == "" {
		return
	}
	norm := NormalizeChecksum(checksum)
	if norm == "" {
		return
	}
	if i.Checksums == nil {
		i.Checksums = make(map[string]string)
	}
	if _, exists := i.Checksums[norm]; !exists {
		i.Checksums[norm] = id
	}
}

// FindByChecksum returns the asset ID matching a SHA-1 checksum in any common encoding.
func (i *AssetIndex) FindByChecksum(checksum string) (string, bool) {
	if i == nil || len(i.Checksums) == 0 {
		return "", false
	}
	norm := NormalizeChecksum(checksum)
	if norm == "" {
		return "", false
	}
	id, ok := i.Checksums[norm]
	return id, ok
}

// NormalizeAssetName reduces an Immich filename to the stable Google item name
// used by this tool. It strips the extension and any compressor marker such as
// ".cmp" from "gp_<id>.cmp.jpg", yielding "gp_<id>".
func NormalizeAssetName(filename string) string {
	base := util.StripExtension(filename)
	if strings.HasPrefix(base, "gp_") {
		if dot := strings.Index(base, "."); dot > 0 {
			base = base[:dot]
		}
	}
	return base
}

// Add registers one asset in the index.
func (i *AssetIndex) Add(id, filename, assetType, deviceAssetID string) {
	if i == nil || id == "" {
		return
	}
	i.Count++
	i.IDs[id] = true
	if assetType == "" {
		if util.IsVideoFilename(filename) {
			assetType = "VIDEO"
		} else {
			assetType = "IMAGE"
		}
	}
	i.Types[id] = assetType
	if filename != "" {
		base := NormalizeAssetName(filename)
		if assetType == "VIDEO" {
			i.Videos[base] = id
			i.VideoFiles[filename] = id
		} else {
			i.Images[base] = id
		}
	}
	// Older Immich versions expose deviceAssetId; use it as a fallback for
	// images so old-format names such as "gp_<id>.jpg-12345" still match.
	if deviceAssetID != "" {
		daid := stripNumericSuffix(deviceAssetID)
		if !util.IsVideoFilename(daid) {
			base := NormalizeAssetName(daid)
			if _, exists := i.Images[base]; !exists {
				i.Images[base] = id
			}
		}
	}
}

// FindImage looks up an image by its normalized Google item name.
func (i *AssetIndex) FindImage(baseName string) (string, bool) {
	if i == nil {
		return "", false
	}
	id, ok := i.Images[baseName]
	return id, ok
}

// FindVideo looks up a video by its normalized Google item name or full filename.
func (i *AssetIndex) FindVideo(baseName, filename string) (string, bool) {
	if i == nil {
		return "", false
	}
	if filename != "" {
		if id, ok := i.VideoFiles[filename]; ok {
			return id, true
		}
	}
	id, ok := i.Videos[baseName]
	return id, ok
}

// FindReplacement looks up an existing asset of the same media type when the
// persistent state entry is stale.
func (i *AssetIndex) FindReplacement(baseName string, isVideo bool) (string, bool) {
	if isVideo {
		return i.FindVideo(baseName, "")
	}
	return i.FindImage(baseName)
}

// stripNumericSuffix removes an old-style "-<size>" suffix from a deviceAssetId.
func stripNumericSuffix(s string) string {
	if dash := strings.LastIndex(s, "-"); dash > 0 {
		suffix := s[dash+1:]
		allDigits := suffix != ""
		for _, c := range suffix {
			if c < '0' || c > '9' {
				allDigits = false
				break
			}
		}
		if allDigits {
			return s[:dash]
		}
	}
	return s
}

type Client struct {
	APIURL         string
	APIKey         string
	client         *http.Client
	downloadClient *http.Client
}

// Hostnames are case-insensitive, but IPv6 interface zone names are not.
func normalizedHostname(hostname string) string {
	address, zone, hasZone := strings.Cut(hostname, "%")
	if hasZone {
		return strings.ToLower(address) + "%" + zone
	}
	return strings.ToLower(address)
}

// CanonicalAPIURL is the endpoint identity used in persistent state. Network
// requests retain the configured spelling, including any IPv6 zone.
func (c *Client) CanonicalAPIURL() string {
	u, err := url.Parse(c.APIURL)
	if err != nil || u.Hostname() == "" {
		return c.APIURL
	}
	host, port := normalizedHostname(u.Hostname()), u.Port()
	if (u.Scheme == "http" && port == "80") || (u.Scheme == "https" && port == "443") {
		port = ""
	}
	if port != "" {
		host = net.JoinHostPort(host, port)
	} else if strings.Contains(host, ":") {
		host = "[" + host + "]"
	}
	u.Host = host
	return u.String()
}

// NewClient creates an Immich API client with connection pooling tuned to the given concurrency level
func NewClient(apiURL, apiKey string, maxConnsPerHost int) *Client {
	apiURL = strings.TrimSuffix(strings.TrimSpace(apiURL), "/")
	if maxConnsPerHost < 20 {
		maxConnsPerHost = 20
	}
	transport := &http.Transport{
		MaxIdleConns:        100,
		MaxIdleConnsPerHost: maxConnsPerHost,
		IdleConnTimeout:     90 * time.Second,
		ForceAttemptHTTP2:   true,
	}
	return &Client{
		APIURL: apiURL,
		APIKey: apiKey,
		client: &http.Client{
			Transport: transport,
			Timeout:   120 * time.Second,
		},
		// Original files can be large videos. API calls keep their timeout,
		// downloads rely on the caller's context instead.
		downloadClient: &http.Client{
			Transport: transport,
			Timeout:   0,
		},
	}
}

// doHTTP executes a single HTTP request with the standard API client.
func (c *Client) doHTTP(ctx context.Context, method, path string, body io.Reader, contentType string) ([]byte, int, error) {
	return c.doHTTPWithClient(ctx, c.client, method, path, body, contentType)
}

// doHTTPWithClient executes a single HTTP request using the supplied client and
// returns the response body, status code, and any error.
func (c *Client) doHTTPWithClient(ctx context.Context, httpClient *http.Client, method, path string, body io.Reader, contentType string) ([]byte, int, error) {
	if httpClient == nil {
		httpClient = c.client
	}
	url := fmt.Sprintf("%s/%s", c.APIURL, path)

	req, err := http.NewRequestWithContext(ctx, method, url, body)
	if err != nil {
		return nil, 0, err
	}

	req.Header.Set("Accept", "application/json")
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	} else {
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set("x-api-key", c.APIKey)

	res, err := httpClient.Do(req)
	if err != nil {
		return nil, 0, err
	}
	defer res.Body.Close()

	respBody, err := io.ReadAll(res.Body)
	if err != nil {
		return nil, res.StatusCode, err
	}

	if res.StatusCode >= 400 {
		return respBody, res.StatusCode, &HTTPError{
			StatusCode: res.StatusCode,
			Status:     res.Status,
			Body:       string(respBody),
		}
	}

	return respBody, res.StatusCode, nil
}

// request performs a JSON API call with automatic retry on transient errors
func (c *Client) request(ctx context.Context, method, path string, payload []byte, contentType string) ([]byte, error) {
	var lastErr error
	var lastBody []byte

	for attempt := 0; attempt <= apiMaxRetries; attempt++ {
		if err := ctx.Err(); err != nil {
			return nil, err
		}

		if attempt > 0 {
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(apiRetryDelay * time.Duration(attempt)):
			}
		}

		var body io.Reader
		if payload != nil {
			body = bytes.NewReader(payload)
		}

		respBody, statusCode, err := c.doHTTP(ctx, method, path, body, contentType)
		if err == nil {
			return respBody, nil
		}

		lastErr = err
		lastBody = respBody

		// Don't retry 4xx client errors (except 429 rate limit)
		if statusCode >= 400 && statusCode < 500 && statusCode != 429 {
			return respBody, err
		}
	}

	if lastErr != nil {
		return lastBody, fmt.Errorf("request %s %s failed after %d retries: %w", method, path, apiMaxRetries, lastErr)
	}
	return lastBody, nil
}

func (c *Client) GetAlbums(ctx context.Context) ([]Album, error) {
	body, err := c.request(ctx, "GET", "albums", nil, "")
	if err != nil {
		return nil, err
	}
	var albums []Album
	err = json.Unmarshal(body, &albums)
	return albums, err
}

// ListAlbums returns every album owned by the API key's user.
func (c *Client) ListAlbums(ctx context.Context) ([]Album, error) {
	body, err := c.request(ctx, "GET", "albums", nil, "")
	if err != nil {
		return nil, err
	}
	var albums []Album
	if err := json.Unmarshal(body, &albums); err != nil {
		return nil, err
	}
	return albums, nil
}

// GetAlbum fetches a single album with its full asset list. Immich v3 removed
// the assets field from album responses, so an empty response falls back to
// POST /search/metadata with an albumIds filter.
func (c *Client) GetAlbum(ctx context.Context, albumId string) (*Album, error) {
	body, err := c.request(ctx, "GET", fmt.Sprintf("albums/%s", albumId), nil, "")
	if err != nil {
		return nil, err
	}
	var album Album
	if err := json.Unmarshal(body, &album); err != nil {
		return nil, err
	}
	if len(album.Assets) == 0 {
		assets, err := c.ListAlbumAssets(ctx, albumId)
		if err != nil {
			return nil, fmt.Errorf("read album assets: %w", err)
		}
		album.Assets = assets
	}
	return &album, nil
}

// ListAlbumAssets returns the assets in an album through the metadata search
// endpoint. Immich v3 removed the assets field from AlbumResponseDto.
func (c *Client) ListAlbumAssets(ctx context.Context, albumId string) ([]AlbumAsset, error) {
	albumId = strings.TrimSpace(albumId)
	if albumId == "" {
		return nil, nil
	}
	seen := make(map[string]bool)
	var assets []AlbumAsset
	cursor := ""
	page := 1
	for iterations := 0; iterations < 10000; iterations++ {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		payload := map[string]interface{}{
			"albumIds": []string{albumId},
			"size":     1000,
			"withExif": true,
		}
		if cursor != "" {
			payload["cursor"] = cursor
		} else if page > 1 {
			payload["page"] = page
		}
		jsonPayload, err := json.Marshal(payload)
		if err != nil {
			return nil, fmt.Errorf("failed to marshal album search payload: %w", err)
		}
		body, err := c.request(ctx, "POST", "search/metadata", jsonPayload, "")
		if err != nil {
			return nil, err
		}
		var resp assetSearchResponse
		if err := json.Unmarshal(body, &resp); err != nil {
			return nil, fmt.Errorf("failed to parse album search response: %w", err)
		}
		added := 0
		for _, item := range resp.Assets.Items {
			if item.Id == "" || seen[item.Id] {
				continue
			}
			seen[item.Id] = true
			assets = append(assets, AlbumAsset{
				Id:               item.Id,
				OriginalFileName: item.OriginalFileName,
				Type:             item.Type,
				LivePhotoVideoID: item.LivePhotoVideoID,
				FileCreatedAt:    item.FileCreatedAt,
				LocalDateTime:    item.LocalDateTime,
				DateTimeOriginal: item.ExifInfo.DateTimeOriginal,
				TimeZone:         item.ExifInfo.TimeZone,
				Description:      item.ExifInfo.Description,
				Checksum:         item.Checksum,
				OwnerID:          item.OwnerID,
			})
			added++
		}
		nextCursor := ""
		if resp.Assets.NextCursor != nil {
			nextCursor = strings.TrimSpace(*resp.Assets.NextCursor)
		}
		if nextCursor == "" && resp.Assets.NextPage == nil {
			break
		}
		// Some v3 releases ignore pagination parameters and return the same
		// page forever. Stop when a page adds nothing new.
		if added == 0 {
			break
		}
		if nextCursor != "" {
			if nextCursor == cursor {
				break
			}
			cursor = nextCursor
			continue
		}
		next := page + 1
		if raw := fmt.Sprint(resp.Assets.NextPage); raw != "" && raw != "<nil>" {
			if n, err := strconv.Atoi(raw); err == nil && n > page {
				next = n
			}
		}
		if next <= page {
			break
		}
		page = next
	}
	return assets, nil
}

func (c *Client) CreateAlbum(ctx context.Context, name string) (*Album, error) {
	payload := map[string]string{"albumName": name}
	jsonPayload, err := json.Marshal(payload)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal create album payload: %w", err)
	}
	body, err := c.request(ctx, "POST", "albums", jsonPayload, "")
	if err != nil {
		return nil, err
	}
	var album Album
	err = json.Unmarshal(body, &album)
	if err != nil {
		return nil, err
	}
	if album.Id == "" {
		return nil, fmt.Errorf("created album has no ID (response: %s)", string(body))
	}
	return &album, err
}

// AlbumMembershipError reports unresolved asset IDs after all possible batches
// have been sent. Callers can retry those IDs without resending successful adds.
type AlbumMembershipError struct {
	Pending []string
	err     error
}

func (e *AlbumMembershipError) Error() string { return e.err.Error() }
func (e *AlbumMembershipError) Unwrap() error { return e.err }

func (c *Client) AddAssetsToAlbum(ctx context.Context, albumID string, assetIDs []string) error {
	const batchSize = 100
	var pending []string
	var firstErr error
	for i := 0; i < len(assetIDs); i += batchSize {
		if err := ctx.Err(); err != nil {
			firstErr = err
			pending = append(pending, assetIDs[i:]...)
			break
		}
		chunk := assetIDs[i:min(i+batchSize, len(assetIDs))]
		failed, err := c.addAssetBatch(ctx, albumID, chunk)
		pending = append(pending, failed...)
		if firstErr == nil {
			firstErr = err
		}
	}
	if len(pending) > 0 {
		return &AlbumMembershipError{
			Pending: pending,
			err:     fmt.Errorf("Immich album %s membership failed for %d assets: %w", albumID, len(pending), firstErr),
		}
	}
	return nil
}

func (c *Client) addAssetBatch(ctx context.Context, albumID string, ids []string) ([]string, error) {
	data, err := json.Marshal(map[string][]string{"ids": ids})
	if err != nil {
		return ids, err
	}
	body, err := c.request(ctx, "PUT", fmt.Sprintf("albums/%s/assets", albumID), data, "")
	if err != nil {
		return ids, err
	}
	if len(bytes.TrimSpace(body)) == 0 {
		return nil, nil // older servers may return no per-asset results
	}
	var results []struct {
		ID      string `json:"id"`
		Success bool   `json:"success"`
		Error   string `json:"error"`
	}
	if err := json.Unmarshal(body, &results); err != nil {
		return ids, fmt.Errorf("invalid Immich album membership response: %w", err)
	}
	completed := make(map[string]bool, len(results))
	rejected := make(map[string]string)
	for _, result := range results {
		if result.Success || result.Error == "duplicate" {
			completed[result.ID] = true
		} else {
			rejected[result.ID] = result.Error
		}
	}
	var failed []string
	var firstErr error
	for _, id := range ids {
		if completed[id] {
			continue
		}
		failed = append(failed, id)
		if firstErr == nil {
			if reason, found := rejected[id]; found {
				firstErr = fmt.Errorf("Immich rejected asset %s (%s)", id, reason)
			} else {
				firstErr = fmt.Errorf("Immich returned no membership result for asset %s", id)
			}
		}
	}
	return failed, firstErr
}

// UploadAsset uploads a file to Immich with automatic retry on transient errors
func (c *Client) UploadAsset(ctx context.Context, data []byte, filename string, createdAt time.Time, description string) (string, bool, error) {
	return c.uploadAssetWithOptions(ctx, data, filename, createdAt, description, "", "")
}

// UploadAssetWithLive uploads an asset and optionally links it to a live photo video, with retry
func (c *Client) UploadAssetWithLive(ctx context.Context, data []byte, filename string, createdAt time.Time, description string, livePhotoVideoId string) (string, bool, error) {
	return c.uploadAssetWithOptions(ctx, data, filename, createdAt, description, livePhotoVideoId, "")
}

// UploadAssetWithVisibility uploads an asset with optional custom visibility (e.g. "hidden").
func (c *Client) UploadAssetWithVisibility(ctx context.Context, data []byte, filename string, createdAt time.Time, description string, visibility string) (string, bool, error) {
	return c.uploadAssetWithOptions(ctx, data, filename, createdAt, description, "", visibility)
}

// UploadOptions configures optional upload form fields.
type UploadOptions struct {
	LivePhotoVideoID string
	Visibility       string
}

// UploadAssetFromOpener streams an asset from an opener function with retries.
// The opener is invoked on each attempt so transient failures never send an
// empty body, and the returned ReadCloser is closed after each attempt.
func (c *Client) UploadAssetFromOpener(ctx context.Context, open func() (io.ReadCloser, error), filename string, createdAt time.Time, description string, opts UploadOptions) (string, bool, error) {
	return c.uploadWithRetry(ctx, open, filename, createdAt, description, opts.LivePhotoVideoID, opts.Visibility)
}

func (c *Client) uploadAssetWithOptions(ctx context.Context, data []byte, filename string, createdAt time.Time, description string, livePhotoVideoId string, visibility string) (string, bool, error) {
	return c.UploadAssetFromOpener(ctx, func() (io.ReadCloser, error) {
		return io.NopCloser(bytes.NewReader(data)), nil
	}, filename, createdAt, description, UploadOptions{
		LivePhotoVideoID: livePhotoVideoId,
		Visibility:       visibility,
	})
}

// UploadAssetFromFile uploads a file without reading it into memory. The file
// is reopened for each retry so a transient failure does not send an empty body.
func (c *Client) UploadAssetFromFile(ctx context.Context, path, filename string, createdAt time.Time, description string) (string, bool, error) {
	if filename == "" {
		filename = filepath.Base(path)
	}
	return c.UploadAssetFromOpener(ctx, func() (io.ReadCloser, error) {
		return os.Open(path)
	}, filename, createdAt, description, UploadOptions{})
}

func (c *Client) uploadWithRetry(ctx context.Context, open func() (io.ReadCloser, error), filename string, createdAt time.Time, description string, livePhotoVideoId string, visibility string) (string, bool, error) {
	var lastErr error
	for attempt := 0; attempt <= uploadMaxRetries; attempt++ {
		if err := ctx.Err(); err != nil {
			return "", false, err
		}
		if attempt > 0 {
			select {
			case <-ctx.Done():
				return "", false, ctx.Err()
			case <-time.After(uploadRetryDelay * time.Duration(attempt)):
			}
		}
		source, err := open()
		if err != nil {
			return "", false, err
		}
		id, isDup, uploadErr := c.doUpload(ctx, source, filename, createdAt, description, livePhotoVideoId, visibility)
		_ = source.Close()
		if uploadErr == nil {
			return id, isDup, nil
		}
		lastErr = uploadErr
	}
	return "", false, fmt.Errorf("upload of %s failed after %d retries: %w", filename, uploadMaxRetries, lastErr)
}

// doUpload performs a single multipart upload attempt. The caller owns source.
// It uses downloadClient (Timeout: 0) so large video uploads rely on ctx
// cancellation instead of failing after the 120s API timeout.
func (c *Client) doUpload(ctx context.Context, source io.Reader, filename string, createdAt time.Time, description string, livePhotoVideoId string, visibility string) (string, bool, error) {
	pr, pw := io.Pipe()
	multipartWriter := multipart.NewWriter(pw)

	go func() {
		defer pw.Close()
		defer multipartWriter.Close()

		_ = multipartWriter.WriteField("deviceAssetId", filename)
		_ = multipartWriter.WriteField("deviceId", "gphotos2immich-go")

		creationTime := time.Now()
		if !createdAt.IsZero() {
			creationTime = createdAt
		}

		_ = multipartWriter.WriteField("fileCreatedAt", creationTime.Format(time.RFC3339))
		_ = multipartWriter.WriteField("fileModifiedAt", creationTime.Format(time.RFC3339))
		_ = multipartWriter.WriteField("isFavorite", "false")
		if description != "" {
			_ = multipartWriter.WriteField("description", description)
		}
		if livePhotoVideoId != "" {
			_ = multipartWriter.WriteField("livePhotoVideoId", livePhotoVideoId)
		}
		if visibility != "" {
			_ = multipartWriter.WriteField("visibility", visibility)
		}

		part, err := multipartWriter.CreateFormFile("assetData", filename)
		if err != nil {
			pw.CloseWithError(err)
			return
		}
		if _, err := io.Copy(part, source); err != nil {
			pw.CloseWithError(err)
			return
		}
	}()

	resp, _, err := c.doHTTPWithClient(ctx, c.downloadClient, "POST", "assets", pr, multipartWriter.FormDataContentType())
	if err != nil {
		return "", false, err
	}

	var res map[string]interface{}
	json.Unmarshal(resp, &res)

	isDup := false
	if d, ok := res["duplicate"].(bool); ok && d {
		isDup = true
	}
	// Newer Immich versions use "status": "duplicate" instead of "duplicate": true
	if s, ok := res["status"].(string); ok && s == "duplicate" {
		isDup = true
	}

	if id, ok := res["id"].(string); ok {
		return id, isDup, nil
	}

	if msg, ok := res["message"].(string); ok {
		return "", false, fmt.Errorf("upload failed: %s", msg)
	}

	return "", false, fmt.Errorf("upload returned no ID (response: %s)", string(resp))
}

func (c *Client) GetUser(ctx context.Context) (string, string, error) {
	body, err := c.request(ctx, "GET", "users/me", nil, "")
	if err != nil {
		return "", "", err
	}
	var user struct {
		Id   string `json:"id"`
		Name string `json:"name"`
	}
	err = json.Unmarshal(body, &user)
	return user.Id, user.Name, err
}

// GetUserOnce performs a single users/me request without the API retry loop.
// The web UI connection test uses it so a wrong host fails fast.
func (c *Client) GetUserOnce(ctx context.Context) (string, string, error) {
	body, _, err := c.doHTTP(ctx, "GET", "users/me", nil, "")
	if err != nil {
		return "", "", err
	}
	var user struct {
		Id   string `json:"id"`
		Name string `json:"name"`
	}
	if err := json.Unmarshal(body, &user); err != nil {
		return "", "", err
	}
	return user.Id, user.Name, nil
}

// ListUsers returns every user on the Immich server.
func (c *Client) ListUsers(ctx context.Context) ([]User, error) {
	body, err := c.request(ctx, "GET", "users", nil, "")
	if err != nil {
		return nil, err
	}
	var users []User
	if err := json.Unmarshal(body, &users); err != nil {
		return nil, err
	}
	return users, nil
}

// LinkLivePhotoToAsset associates an existing image asset with a motion video asset.
func (c *Client) LinkLivePhotoToAsset(ctx context.Context, assetId string, livePhotoVideoId string) error {
	if assetId == "" || livePhotoVideoId == "" {
		return fmt.Errorf("assetId and livePhotoVideoId are required")
	}

	payload := map[string]string{"livePhotoVideoId": livePhotoVideoId}
	jsonPayload, err := json.Marshal(payload)
	if err != nil {
		return fmt.Errorf("failed to marshal live photo link payload: %w", err)
	}

	_, err = c.request(ctx, "PUT", fmt.Sprintf("assets/%s", assetId), jsonPayload, "")
	if err != nil {
		return fmt.Errorf("failed to link live photo video to asset %s: %w", assetId, err)
	}

	return nil
}

type assetSearchItem struct {
	Id               string    `json:"id"`
	OriginalFileName string    `json:"originalFileName"`
	DeviceAssetId    string    `json:"deviceAssetId"`
	Type             string    `json:"type"`
	LivePhotoVideoID string    `json:"livePhotoVideoId"`
	FileCreatedAt    time.Time `json:"fileCreatedAt"`
	LocalDateTime    string    `json:"localDateTime"`
	Checksum         string    `json:"checksum"`
	OwnerID          string    `json:"ownerId"`
	ExifInfo         struct {
		Description      string `json:"description"`
		DateTimeOriginal string `json:"dateTimeOriginal"`
		TimeZone         string `json:"timeZone"`
	} `json:"exifInfo"`
}

type assetSearchResponse struct {
	Assets struct {
		Items      []assetSearchItem `json:"items"`
		NextPage   interface{}       `json:"nextPage"`
		NextCursor *string           `json:"nextCursor"`
	} `json:"assets"`
}

// SearchAssets fetches the assets uploaded by this tool. Immich v3 removed
// deviceId from the search API, so it first tries the filename filter
// ("gp_...") and falls back to the legacy deviceId search for older servers.
func (c *Client) SearchAssets(ctx context.Context, deviceId, ownerID string) (*AssetIndex, error) {
	index, filtered, err := c.searchAssetsFiltered(ctx, ownerID)
	if err == nil && filtered {
		return index, nil
	}

	legacy, legacyErr := c.searchAssetsLegacy(ctx, deviceId, ownerID)
	if legacyErr == nil {
		return legacy, nil
	}
	if err != nil {
		return nil, fmt.Errorf("filtered search failed (%v); legacy search failed: %w", err, legacyErr)
	}
	return nil, legacyErr
}

// searchAssetsFiltered uses the Immich v3.2+ metadata filter. The bool result
// reports whether the server honoured the filter; older servers ignore it and
// return the whole library, in which case the caller must use the legacy path.
func (c *Client) searchAssetsFiltered(ctx context.Context, ownerID string) (*AssetIndex, bool, error) {
	index := NewAssetIndex()
	cursor := ""

	for page := 0; page < 10000; page++ {
		if err := ctx.Err(); err != nil {
			return nil, false, err
		}

		payload := map[string]interface{}{
			"filter": map[string]interface{}{
				"originalFileName": map[string]interface{}{"startsWith": "gp_"},
			},
			"size":     1000,
			"withExif": true,
		}
		if cursor != "" {
			payload["cursor"] = cursor
		}
		jsonPayload, err := json.Marshal(payload)
		if err != nil {
			return nil, false, fmt.Errorf("failed to marshal search payload: %w", err)
		}

		body, err := c.request(ctx, "POST", "search/metadata", jsonPayload, "")
		if err != nil {
			return nil, false, err
		}

		var resp assetSearchResponse
		if err := json.Unmarshal(body, &resp); err != nil {
			return nil, false, fmt.Errorf("failed to parse search response: %w", err)
		}

		if page == 0 {
			for _, asset := range resp.Assets.Items {
				if asset.OriginalFileName != "" && !strings.HasPrefix(asset.OriginalFileName, "gp_") {
					// The filter was ignored; this is an older Immich server.
					return nil, false, nil
				}
			}
		}

		for _, asset := range resp.Assets.Items {
			if ownerID != "" && asset.OwnerID != "" && asset.OwnerID != ownerID {
				continue
			}
			index.Add(asset.Id, asset.OriginalFileName, asset.Type, asset.DeviceAssetId)
			index.AddChecksum(asset.Checksum, asset.Id)
			index.Descriptions[asset.Id] = asset.ExifInfo.Description
			index.Meta[asset.Id] = AssetMeta{
				Type:             asset.Type,
				FileCreatedAt:    asset.FileCreatedAt,
				LocalDateTime:    asset.LocalDateTime,
				DateTimeOriginal: asset.ExifInfo.DateTimeOriginal,
				TimeZone:         asset.ExifInfo.TimeZone,
			}
		}

		if resp.Assets.NextCursor != nil && *resp.Assets.NextCursor != "" {
			cursor = *resp.Assets.NextCursor
			continue
		}
		// A server that returns nextPage instead of nextCursor does not support
		// cursor pagination; let the legacy path handle it.
		if resp.Assets.NextPage != nil {
			return nil, false, nil
		}
		break
	}

	return index, true, nil
}

// searchAssetsLegacy uses the pre-v3 deviceId filter with page pagination.
func (c *Client) searchAssetsLegacy(ctx context.Context, deviceId, ownerID string) (*AssetIndex, error) {
	index := NewAssetIndex()
	page := 1
	const pageSize = 1000

	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}

		payload := map[string]interface{}{
			"deviceId": deviceId,
			"page":     page,
			"size":     pageSize,
			"withExif": true,
		}
		jsonPayload, err := json.Marshal(payload)
		if err != nil {
			return nil, fmt.Errorf("failed to marshal search payload: %w", err)
		}

		body, err := c.request(ctx, "POST", "search/metadata", jsonPayload, "")
		if err != nil {
			return nil, fmt.Errorf("search metadata failed on page %d: %w", page, err)
		}

		var resp assetSearchResponse
		if err := json.Unmarshal(body, &resp); err != nil {
			return nil, fmt.Errorf("failed to parse search response: %w", err)
		}

		if page == 1 && len(resp.Assets.Items) == 0 {
			var raw map[string]interface{}
			if json.Unmarshal(body, &raw) == nil {
				if _, hasAssets := raw["assets"]; !hasAssets && len(raw) > 0 {
					return nil, fmt.Errorf("unexpected search response format (missing 'assets' key)")
				}
			}
		}

		for _, asset := range resp.Assets.Items {
			if ownerID != "" && asset.OwnerID != "" && asset.OwnerID != ownerID {
				continue
			}
			index.Add(asset.Id, asset.OriginalFileName, asset.Type, asset.DeviceAssetId)
			index.AddChecksum(asset.Checksum, asset.Id)
			index.Descriptions[asset.Id] = asset.ExifInfo.Description
			index.Meta[asset.Id] = AssetMeta{
				Type:             asset.Type,
				FileCreatedAt:    asset.FileCreatedAt,
				LocalDateTime:    asset.LocalDateTime,
				DateTimeOriginal: asset.ExifInfo.DateTimeOriginal,
				TimeZone:         asset.ExifInfo.TimeZone,
			}
		}

		nextPageEmpty := resp.Assets.NextPage == nil
		if np, ok := resp.Assets.NextPage.(string); ok && np == "" {
			nextPageEmpty = true
		}
		if nextPageEmpty || len(resp.Assets.Items) < pageSize {
			break
		}
		page++
	}

	return index, nil
}

// Asset is the subset of an Immich asset needed for metadata updates.
type Asset struct {
	IsTrashed        bool      `json:"isTrashed"`
	Id               string    `json:"id"`
	OriginalFileName string    `json:"originalFileName"`
	Type             string    `json:"type"`
	HasMetadata      bool      `json:"hasMetadata"`
	LivePhotoVideoID string    `json:"livePhotoVideoId"`
	FileCreatedAt    time.Time `json:"fileCreatedAt"`
	LocalDateTime    string    `json:"localDateTime"`
	Checksum         string    `json:"checksum"`
	OwnerID          string    `json:"ownerId"`
	ExifInfo         struct {
		Description      string `json:"description"`
		DateTimeOriginal string `json:"dateTimeOriginal"`
		TimeZone         string `json:"timeZone"`
	} `json:"exifInfo"`
}

// AssetMetadataUpdate contains optional fields for PUT /assets/{id}.
type AssetMetadataUpdate struct {
	Description      string
	DateTimeOriginal string
}

// FormatDateTimeOriginal formats a timestamp with an explicit numeric UTC
// offset (including +00:00) for Immich's dateTimeOriginal field.
func FormatDateTimeOriginal(t time.Time) string {
	return t.Format("2006-01-02T15:04:05-07:00")
}

// FormatTimeZone formats a UTC offset in seconds using the FixedOffsetZone
// representation expected by Immich/Luxon (e.g. "UTC+0", "UTC+1", "UTC+5:30").
func FormatTimeZone(offsetSeconds int) string {
	if offsetSeconds == 0 {
		return "UTC+0"
	}
	sign := "+"
	if offsetSeconds < 0 {
		sign = "-"
		offsetSeconds = -offsetSeconds
	}
	hours := offsetSeconds / 3600
	mins := (offsetSeconds % 3600) / 60
	if mins == 0 {
		return fmt.Sprintf("UTC%s%d", sign, hours)
	}
	return fmt.Sprintf("UTC%s%d:%02d", sign, hours, mins)
}

// IsUTCTimeZone reports whether a timezone string represents UTC or is empty.
func IsUTCTimeZone(tz string) bool {
	switch strings.ToUpper(strings.TrimSpace(tz)) {
	case "", "UTC", "UTC+0", "UTC-0", "UTC+00:00", "UTC-00:00", "ETC/UTC", "ETC/GMT", "Z", "+00:00", "-00:00":
		return true
	default:
		return false
	}
}

// ParseAssetTime parses an ISO-8601 timestamp string returned by Immich.
func ParseAssetTime(raw string) time.Time {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return time.Time{}
	}
	if t, err := time.Parse(time.RFC3339Nano, raw); err == nil {
		return t
	}
	if t, err := time.Parse(time.RFC3339, raw); err == nil {
		return t
	}
	return time.Time{}
}

// GetAsset fetches a single asset.
func (c *Client) GetAsset(ctx context.Context, assetID string) (*Asset, error) {
	body, err := c.request(ctx, "GET", fmt.Sprintf("assets/%s", assetID), nil, "")
	if err != nil {
		return nil, err
	}
	var asset Asset
	if err := json.Unmarshal(body, &asset); err != nil {
		return nil, err
	}
	return &asset, nil
}

// DownloadAssetToFile streams an asset's original bytes to path. It uses a
// separate client without an overall timeout so large videos can finish.
func (c *Client) DownloadAssetToFile(ctx context.Context, assetID, path string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	url := fmt.Sprintf("%s/assets/%s/original", c.APIURL, assetID)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return fmt.Errorf("create download request: %w", err)
	}
	req.Header.Set("x-api-key", c.APIKey)

	resp, err := c.downloadClient.Do(req)
	if err != nil {
		return fmt.Errorf("download asset %s: %w", assetID, err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		detail := strings.TrimSpace(string(body))
		if resp.StatusCode == http.StatusForbidden && strings.Contains(detail, "asset.download") {
			return ErrAssetDownloadForbidden
		}
		return fmt.Errorf("download asset %s returned %s: %s", assetID, resp.Status, detail)
	}

	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		return fmt.Errorf("create download directory: %w", err)
	}
	file, err := os.Create(path)
	if err != nil {
		return fmt.Errorf("create download file: %w", err)
	}
	_, copyErr := io.Copy(file, resp.Body)
	closeErr := file.Close()
	if copyErr != nil {
		_ = os.Remove(path)
		return fmt.Errorf("write asset %s: %w", assetID, copyErr)
	}
	if closeErr != nil {
		_ = os.Remove(path)
		return fmt.Errorf("close asset %s: %w", assetID, closeErr)
	}
	return nil
}

// UpdateAssetMetadata updates an asset's description and/or original capture
// date with timezone offset via PUT /assets/{id}. Empty fields are omitted.
func (c *Client) UpdateAssetMetadata(ctx context.Context, assetID string, update AssetMetadataUpdate) error {
	body := make(map[string]string, 2)
	if update.Description != "" {
		body["description"] = update.Description
	}
	if update.DateTimeOriginal != "" {
		body["dateTimeOriginal"] = update.DateTimeOriginal
	}
	if len(body) == 0 {
		return nil
	}
	payload, err := json.Marshal(body)
	if err != nil {
		return fmt.Errorf("failed to marshal metadata update payload: %w", err)
	}
	_, err = c.request(ctx, "PUT", fmt.Sprintf("assets/%s", assetID), payload, "")
	if err != nil {
		return fmt.Errorf("failed to update metadata for asset %s: %w", assetID, err)
	}
	return nil
}

// UpdateAssetDescription replaces an asset's description. Immich v3 no longer
// accepts description on upload, so this is called after metadata extraction.
func (c *Client) UpdateAssetDescription(ctx context.Context, assetID, description string) error {
	return c.UpdateAssetMetadata(ctx, assetID, AssetMetadataUpdate{Description: description})
}

// BulkUpdateTimeZone sets the capture timezone for up to 100 assets per
// request via PUT /assets. Immich preserves the underlying UTC instant and
// rewrites sidecars/localDateTime in the background.
func (c *Client) BulkUpdateTimeZone(ctx context.Context, assetIDs []string, timeZone string) error {
	timeZone = strings.TrimSpace(timeZone)
	if len(assetIDs) == 0 || timeZone == "" {
		return nil
	}
	const batchSize = 100
	for i := 0; i < len(assetIDs); i += batchSize {
		if err := ctx.Err(); err != nil {
			return err
		}
		chunk := assetIDs[i:min(i+batchSize, len(assetIDs))]
		payload, err := json.Marshal(map[string]any{
			"ids":      chunk,
			"timeZone": timeZone,
		})
		if err != nil {
			return fmt.Errorf("failed to marshal bulk timezone update payload: %w", err)
		}
		if _, err := c.request(ctx, "PUT", "assets", payload, ""); err != nil {
			return fmt.Errorf("failed to bulk update timezone to %s: %w", timeZone, err)
		}
	}
	return nil
}
