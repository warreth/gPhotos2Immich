package googlephotos

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"html"
	"io"
	"log/slog"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"
)

const maxPageBytes = 32 << 20

func readBounded(body io.Reader, limit int64, sizeError error) ([]byte, error) {
	data, err := io.ReadAll(io.LimitReader(body, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > limit {
		return nil, sizeError
	}
	return data, nil
}

// Pre-compiled regexps for scraping performance
var (
	titleRe      = regexp.MustCompile(`<meta property="og:title" content="([^"]+)">`)
	dateSuffixRe = regexp.MustCompile(`\s*·.*$`)
	startRe      = regexp.MustCompile(`key:\s*'ds:1'.*?data:`)
	wizSNlM0eRe  = regexp.MustCompile(`"SNlM0e":"([^"]+)"`)
	wizFdrFJeRe  = regexp.MustCompile(`"FdrFJe":"([^"]+)"`)
	wizCfb2hRe   = regexp.MustCompile(`"cfb2h":"([^"]+)"`)
	wizEptZeRe   = regexp.MustCompile(`"eptZe":"([^"]+)"`)
)

type Album struct {
	ID        string
	Title     string
	Photos    []Photo
	ItemCount int    // total items found (set by both ScrapeAlbum and ResolveAlbumInfo)
	MediaKey  string // album media key used by the Google Photos API
}

type Photo struct {
	ID          string
	URL         string
	DedupKey    string // Google Photos SHA-1 dedup key (itemArr[3]), raw URL-safe base64
	Width       int
	Height      int
	IsVideo     bool
	IsLivePhoto bool
	HasExtMeta  bool // true when the scraped item contained an extension metadata map
	TakenAt     time.Time
	HasTimezone bool
	// Description is reserved for a per-item caption. Google's shared-album
	// page does not expose captions inline, so this is normally empty.
	Description  string
	Photographer string
}

// ScrapeAlbum parses a Google Photos shared album URL and returns the Album structure.
// Handles pagination automatically for albums with more than ~300 items.
func ScrapeAlbum(ctx context.Context, client *Client, albumURL string) (*Album, error) {
	return ScrapeAlbumWithProgress(ctx, client, albumURL, nil)
}

// ScrapeAlbumWithProgress parses a Google Photos shared album URL and reports
// pagination progress via onProgress(page, totalItemsSoFar).
func ScrapeAlbumWithProgress(ctx context.Context, client *Client, albumURL string, onProgress func(page, items int)) (*Album, error) {
	resp, err := client.Get(ctx, albumURL)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	if resp.StatusCode != 200 {
		return nil, fmt.Errorf("failed to fetch album: %d", resp.StatusCode)
	}

	// Capture final URL after redirects (short URLs like photos.app.goo.gl redirect to photos.google.com)
	finalURL := albumURL
	if resp.Request != nil && resp.Request.URL != nil {
		finalURL = resp.Request.URL.String()
	}

	bodyBytes, err := readBounded(resp.Body, maxPageBytes, fmt.Errorf("Google album page exceeds the %d MiB limit", maxPageBytes>>20))
	if err != nil {
		return nil, err
	}
	htmlContent := string(bodyBytes)

	// Extract Title from OG:TITLE
	title := "Google Photos Album"
	titleMatch := titleRe.FindStringSubmatch(htmlContent)
	if len(titleMatch) > 1 {
		title = titleMatch[1]
	}

	// Clean Title
	title = html.UnescapeString(title)
	// Remove Date Range Suffix (e.g. " · Feb 6–7") and emojis
	title = dateSuffixRe.ReplaceAllString(title, "")
	title = strings.TrimSpace(title)
	title = strings.TrimSuffix(title, " 📸")

	data, err := extractAlbumData(htmlContent)
	if err != nil {
		return nil, err
	}

	// Structure: [metadata, [item1, item2, ...], token, ...]
	// Index 1 is usually the item list.
	var list []interface{}
	if len(data) > 1 {
		if l, ok := data[1].([]interface{}); ok {
			list = l
		}
	}
	// Fallback check
	if list == nil && len(data) > 0 {
		if l, ok := data[0].([]interface{}); ok {
			list = l
		}
	}

	// Parse the album's contributor list so every item can carry the name of
	// the person who added (and normally took) the photo.
	contributors := parseContributors(data)

	// Parse initial batch of items from embedded page data
	photos := parsePhotoItems(list, contributors)

	// Extract pagination tokens for fetching remaining album items
	wiz := extractWizTokens(htmlContent)
	var continueToken string
	// Primary: continuation token is at data[2]
	if len(data) > 2 {
		if tok, ok := data[2].(string); ok && tok != "" {
			continueToken = tok
		}
	}
	// Fallback: scan all top-level string elements after the item list for a long token-like string
	if continueToken == "" {
		for i := 2; i < len(data); i++ {
			if tok, ok := data[i].(string); ok && len(tok) > 10 {
				continueToken = tok
				break
			}
		}
	}

	// Paginate through remaining pages via batchexecute API
	// Note: wiz.AT (SNlM0e CSRF token) is NOT present on public shared album pages
	// batchexecute works without it for public albums
	sourcePath, albumMediaKey := extractAlbumPath(finalURL)
	if albumMediaKey == "" && len(data) > 3 {
		if meta, ok := data[3].([]interface{}); ok && len(meta) > 0 {
			if key, ok := meta[0].(string); ok {
				albumMediaKey = key
			}
		}
	}

	if continueToken != "" {
		mediaKey := albumMediaKey
		authKey := extractAuthKeyFromURL(finalURL)

		// Fallback: extract authKey from embedded album metadata at data[3][19]
		if authKey == "" && len(data) > 3 {
			if meta, ok := data[3].([]interface{}); ok && len(meta) > 19 {
				if key, ok := meta[19].(string); ok {
					authKey = key
				}
			}
		}

		if mediaKey == "" {
			return nil, fmt.Errorf("incomplete Google album: pagination has no album media key")
		}
		client.logger.Info("Album has continuation token, fetching remaining items", "count", len(photos))
		if onProgress != nil {
			onProgress(1, len(photos))
		}
		const maxPages = 500
		for page := 0; page < maxPages && continueToken != ""; page++ {
			client.logger.Debug("Fetching album page", "page", page+2, "total_items", len(photos))
			nextPhotos, nextToken, err := fetchNextPage(ctx, client, mediaKey, authKey, continueToken, sourcePath, wiz, contributors)
			if err != nil {
				return nil, fmt.Errorf("incomplete Google album: page %d: %w", page+2, err)
			}
			if nextToken == continueToken {
				return nil, fmt.Errorf("incomplete Google album: repeated continuation token on page %d", page+2)
			}
			photos = append(photos, nextPhotos...)
			continueToken = nextToken
			if onProgress != nil {
				onProgress(page+2, len(photos))
			}
		}
		if continueToken != "" {
			return nil, fmt.Errorf("incomplete Google album: pagination limit reached")
		}
	}

	// Remove duplicate photos from overlapping pages
	photos = deduplicatePhotos(photos)

	return &Album{
		ID:        finalURL,
		Title:     title,
		Photos:    photos,
		ItemCount: len(photos),
		MediaKey:  albumMediaKey,
	}, nil
}

// ResolveAlbumInfo fetches only the first page of a shared Google Photos album
// to extract its final URL, title, media key, and initial item count without
// paginating through remaining items.
func ResolveAlbumInfo(ctx context.Context, client *Client, albumURL string) (*Album, error) {
	resp, err := client.Get(ctx, albumURL)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	if resp.StatusCode != 200 {
		return nil, fmt.Errorf("failed to fetch album: %d", resp.StatusCode)
	}

	finalURL := albumURL
	if resp.Request != nil && resp.Request.URL != nil {
		finalURL = resp.Request.URL.String()
	}

	bodyBytes, err := readBounded(resp.Body, maxPageBytes, fmt.Errorf("Google album page exceeds the %d MiB limit", maxPageBytes>>20))
	if err != nil {
		return nil, err
	}
	htmlContent := string(bodyBytes)

	title := "Google Photos Album"
	titleMatch := titleRe.FindStringSubmatch(htmlContent)
	if len(titleMatch) > 1 {
		title = titleMatch[1]
	}
	title = html.UnescapeString(title)
	title = dateSuffixRe.ReplaceAllString(title, "")
	title = strings.TrimSpace(title)
	title = strings.TrimSuffix(title, " 📸")

	data, err := extractAlbumData(htmlContent)
	if err != nil {
		return nil, err
	}

	var list []interface{}
	if len(data) > 1 {
		if l, ok := data[1].([]interface{}); ok {
			list = l
		}
	}
	if list == nil && len(data) > 0 {
		if l, ok := data[0].([]interface{}); ok {
			list = l
		}
	}

	_, albumMediaKey := extractAlbumPath(finalURL)
	if albumMediaKey == "" && len(data) > 3 {
		if meta, ok := data[3].([]interface{}); ok && len(meta) > 0 {
			if key, ok := meta[0].(string); ok {
				albumMediaKey = key
			}
		}
	}

	return &Album{
		ID:        finalURL,
		Title:     title,
		ItemCount: len(list),
		MediaKey:  albumMediaKey,
	}, nil
}

// extractAlbumData finds the embedded album data array in a shared album page.
// Google wraps it in an AF_initDataCallback script block with key 'ds:1'.
// Kept as one function so the parser has a single seam to repair when Google
// changes the page format again.
func extractAlbumData(htmlContent string) ([]interface{}, error) {
	loc := startRe.FindStringIndex(htmlContent)
	if loc == nil {
		return nil, fmt.Errorf("could not find album data (ds:1) in page")
	}

	startPos := loc[1]
	jsonStart := -1
	for i := startPos; i < len(htmlContent); i++ {
		if htmlContent[i] == '[' {
			jsonStart = i
			break
		}
	}
	if jsonStart == -1 {
		return nil, fmt.Errorf("could not find start of JSON array")
	}

	balance := 0
	inString := false
	escape := false
	jsonEnd := -1
	for i := jsonStart; i < len(htmlContent); i++ {
		char := htmlContent[i]
		if escape {
			escape = false
			continue
		}
		if char == '\\' {
			escape = true
			continue
		}
		if char == '"' {
			inString = !inString
			continue
		}
		if !inString {
			if char == '[' {
				balance++
			} else if char == ']' {
				balance--
				if balance == 0 {
					jsonEnd = i + 1
					break
				}
			}
		}
	}
	if jsonEnd == -1 {
		return nil, fmt.Errorf("could not find end of JSON array")
	}

	var data []interface{}
	if err := json.Unmarshal([]byte(htmlContent[jsonStart:jsonEnd]), &data); err != nil {
		return nil, fmt.Errorf("failed to parse album JSON: %v", err)
	}
	return data, nil
}

// extractInt converts interface{} values to int64 (handles JSON string and float64)
func extractInt(v interface{}) (int64, bool) {
	switch val := v.(type) {
	case string:
		if i, err := strconv.ParseInt(val, 10, 64); err == nil {
			return i, true
		}
	case float64:
		return int64(val), true
	}
	return 0, false
}

// normalizeTimestamp converts timestamps in various epoch units to milliseconds
func normalizeTimestamp(t int64) int64 {
	if t > 1e15 {
		return t / 1000 // microseconds to milliseconds
	}
	if t > 0 && t < 1e10 {
		return t * 1000 // seconds to milliseconds
	}
	return t
}

func firstString(v interface{}) string {
	switch val := v.(type) {
	case string:
		return val
	case []interface{}:
		for _, item := range val {
			if s, ok := item.(string); ok && s != "" {
				return s
			}
		}
	}
	return ""
}

// parseContributors extracts the album's contributor list. Google stores one
// or more contributor entries in the album metadata; the exact index varies
// between page versions (data[3][9] holds a list of entries on current pages,
// while data[3][21] has been seen on others). Each entry carries the user ID
// at index 0 or 5 and the display-name details at index 3 or 11.
func parseContributors(data []interface{}) map[string]string {
	contributors := make(map[string]string)
	if len(data) <= 3 {
		return contributors
	}
	meta, ok := data[3].([]interface{})
	if !ok {
		return contributors
	}

	// contributorID accepts both layouts: the owner object has the ID (or an
	// ID pair) at index 0, while the contributor list may also carry the pair
	// at index 5.
	contributorID := func(entry []interface{}) string {
		if len(entry) == 0 {
			return ""
		}
		if id := firstString(entry[0]); id != "" {
			return id
		}
		if len(entry) > 5 {
			if id := firstString(entry[5]); id != "" {
				return id
			}
		}
		return ""
	}

	// contributorName accepts the owner layout (index 11) and the
	// contributor-list layout (index 3).
	contributorName := func(entry []interface{}) string {
		for _, idx := range []int{3, 11} {
			if len(entry) <= idx {
				continue
			}
			if details, ok := entry[idx].([]interface{}); ok && len(details) > 0 {
				if name, ok := details[0].(string); ok && name != "" {
					return name
				}
			}
		}
		return ""
	}

	var addAll func(interface{})
	addAll = func(v interface{}) {
		entry, ok := v.([]interface{})
		if !ok || len(entry) == 0 {
			return
		}

		// A single contributor entry starts with a string ID, or with an ID
		// pair of exactly two strings. A list of entries starts with another
		// entry, so the first element is a longer list.
		isSingle := false
		switch first := entry[0].(type) {
		case string:
			isSingle = true
		case []interface{}:
			if len(first) == 2 {
				_, idOK := first[0].(string)
				_, userOK := first[1].(string)
				isSingle = idOK && userOK
			}
		}

		if isSingle {
			if id := contributorID(entry); id != "" {
				if name := contributorName(entry); name != "" {
					contributors[id] = name
				}
			}
			return
		}

		for _, child := range entry {
			addAll(child)
		}
	}

	if len(meta) > 21 {
		addAll(meta[21])
	}
	if len(meta) > 9 {
		addAll(meta[9])
	}
	return contributors
}

// itemContributorID returns the contributor ID stored on a scraped item.
// Google puts it in the item's index 6 list.
func itemContributorID(itemArr []interface{}) string {
	if len(itemArr) <= 6 {
		return ""
	}
	list, ok := itemArr[6].([]interface{})
	if !ok {
		return ""
	}
	for _, v := range list {
		if id, ok := v.(string); ok && id != "" {
			return id
		}
	}
	return ""
}

// parsePhotoItems extracts Photo structs from a list of raw scraped item arrays.
func parsePhotoItems(list []interface{}, contributors map[string]string) []Photo {
	var photos []Photo
	for _, item := range list {
		itemArr, ok := item.([]interface{})
		if !ok || len(itemArr) < 2 {
			continue
		}

		id, _ := itemArr[0].(string)

		mediaArr, ok := itemArr[1].([]interface{})
		if !ok || len(mediaArr) < 1 {
			continue
		}

		photoURL, _ := mediaArr[0].(string)
		w := 0
		h := 0
		if len(mediaArr) >= 3 {
			if fw, ok := mediaArr[1].(float64); ok {
				w = int(fw)
			}
			if fh, ok := mediaArr[2].(float64); ok {
				h = int(fh)
			}
		}

		timestamp, hasTZ := extractTimestampWithZone(itemArr)
		dedupKey := ""
		if len(itemArr) > 3 {
			if dk, ok := itemArr[3].(string); ok {
				dedupKey = strings.TrimSpace(dk)
			}
		}
		isVideo, isLivePhoto, hasExt := itemExtFlags(itemArr)

		photographer := contributors[itemContributorID(itemArr)]
		if photographer == "" && len(contributors) == 1 {
			// Older album payloads do not carry a per-item contributor ID.
			for _, name := range contributors {
				photographer = name
			}
		}

		if photoURL != "" {
			photos = append(photos, Photo{
				ID:           id,
				URL:          photoURL,
				DedupKey:     dedupKey,
				Width:        w,
				Height:       h,
				IsVideo:      isVideo,
				IsLivePhoto:  isLivePhoto && !isVideo,
				HasExtMeta:   hasExt,
				TakenAt:      timestamp,
				HasTimezone:  hasTZ,
				Photographer: photographer,
			})
		}
	}

	return photos
}

// itemExtFlags inspects an item's extension metadata map(s) and reports
// whether it is a video, a Live/Motion Photo (key "146008172"), and whether
// any extension metadata map was present at all.
func itemExtFlags(itemArr []interface{}) (isVideo, isLive, hasExt bool) {
	for _, part := range itemArr {
		meta, ok := part.(map[string]interface{})
		if !ok {
			continue
		}
		hasExt = true
		if _, ok := meta["146008172"]; ok {
			isLive = true
		}
		for _, v := range meta {
			entry, ok := v.([]interface{})
			if !ok || len(entry) < 6 {
				continue
			}
			mediaType, ok := entry[5].(float64)
			if ok && mediaType == 4 {
				isVideo = true
			}
		}
	}
	return isVideo, isLive, hasExt
}

// itemIsVideo reports whether a scraped album item is a video, based on the
// item's embedded media metadata. Google marks video items with a video-info
// object (key "76647426") whose media-type element equals 4, e.g.
//
//	"76647426":[46929,null,1080,1920,null,4,134,null,[[1,null,1080,1920]],...]
//
// Photos and motion-photo containers do not carry this object. The key name is
// opaque, so every metadata object is scanned for the video shape instead of
// relying on the key alone.
func itemIsVideo(itemArr []interface{}) bool {
	isVideo, _, _ := itemExtFlags(itemArr)
	return isVideo
}

// wizTokens holds Google session tokens needed for pagination requests
type wizTokens struct {
	AT   string // CSRF token (SNlM0e)
	SID  string // Session ID (FdrFJe)
	BL   string // Build label (cfb2h)
	Path string // URL path prefix (eptZe), typically "/_/PhotosUi/"
}

// extractWizTokens parses WIZ_global_data tokens from page HTML for batchexecute requests
func extractWizTokens(htmlContent string) wizTokens {
	var tokens wizTokens
	if m := wizSNlM0eRe.FindStringSubmatch(htmlContent); len(m) > 1 {
		tokens.AT = m[1]
	}
	if m := wizFdrFJeRe.FindStringSubmatch(htmlContent); len(m) > 1 {
		tokens.SID = m[1]
	}
	if m := wizCfb2hRe.FindStringSubmatch(htmlContent); len(m) > 1 {
		tokens.BL = m[1]
	}
	if m := wizEptZeRe.FindStringSubmatch(htmlContent); len(m) > 1 {
		tokens.Path = m[1]
	}
	if tokens.Path == "" {
		tokens.Path = "/_/PhotosUi/"
	}
	return tokens
}

// extractAlbumPath returns the source-path and album media key from a shared album URL
func extractAlbumPath(rawURL string) (string, string) {
	u, err := url.Parse(rawURL)
	if err != nil {
		return "", ""
	}

	sourcePath := u.Path
	if u.RawQuery != "" {
		sourcePath += "?" + u.RawQuery
	}

	// Extract media key from path: /share/<mediaKey>
	parts := strings.Split(strings.TrimRight(u.Path, "/"), "/")
	mediaKey := ""
	for i, p := range parts {
		if p == "share" && i+1 < len(parts) {
			mediaKey = parts[i+1]
			break
		}
	}

	return sourcePath, mediaKey
}

// extractAuthKeyFromURL gets the shared album auth key from URL query parameter
func extractAuthKeyFromURL(rawURL string) string {
	u, err := url.Parse(rawURL)
	if err != nil {
		return ""
	}
	return u.Query().Get("key")
}

// fetchNextPage calls Google's internal batchexecute API to get the next page of album items
func fetchNextPage(ctx context.Context, client *Client, mediaKey, authKey, pageToken, sourcePath string, wiz wizTokens, contributors map[string]string) ([]Photo, string, error) {
	// Build the inner request payload
	innerData := []interface{}{mediaKey, pageToken, nil, authKey}
	innerJSON, err := json.Marshal(innerData)
	if err != nil {
		return nil, "", fmt.Errorf("failed to marshal inner request: %w", err)
	}

	// Wrap in batchexecute envelope
	outerData := []interface{}{
		[]interface{}{
			[]interface{}{"snAcKc", string(innerJSON), nil, "generic"},
		},
	}
	outerJSON, err := json.Marshal(outerData)
	if err != nil {
		return nil, "", fmt.Errorf("failed to marshal outer request: %w", err)
	}

	formBody := url.Values{}
	formBody.Set("f.req", string(outerJSON))
	// AT (CSRF token) is optional — not present on public shared album pages
	if wiz.AT != "" {
		formBody.Set("at", wiz.AT)
	}

	batchURL := url.URL{Scheme: "https", Host: "photos.google.com", Path: wiz.Path + "data/batchexecute"}
	batchURL.RawQuery = url.Values{
		"rpcids": {"snAcKc"}, "source-path": {sourcePath}, "f.sid": {wiz.SID},
		"bl": {wiz.BL}, "pageId": {"none"}, "rt": {"c"},
	}.Encode()
	resp, err := client.Post(ctx, batchURL.String(), "application/x-www-form-urlencoded;charset=UTF-8", formBody.Encode())
	if err != nil {
		return nil, "", fmt.Errorf("batchexecute request failed: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != 200 {
		return nil, "", fmt.Errorf("batchexecute returned status %d", resp.StatusCode)
	}

	respBody, err := readBounded(resp.Body, maxPageBytes, fmt.Errorf("Google album page exceeds the %d MiB limit", maxPageBytes>>20))
	if err != nil {
		return nil, "", fmt.Errorf("failed to read batchexecute response: %w", err)
	}

	return parseBatchResponse(string(respBody), contributors)
}

// parseBatchResponse parses Google's batchexecute multi-line RPC response format
func parseBatchResponse(body string, contributors map[string]string) ([]Photo, string, error) {
	lines := strings.Split(body, "\n")

	for _, line := range lines {
		line = strings.TrimSpace(line)
		if !strings.Contains(line, "wrb.fr") {
			continue
		}

		// Parse the envelope JSON
		var envelope []interface{}
		if err := json.Unmarshal([]byte(line), &envelope); err != nil {
			continue
		}

		if len(envelope) == 0 {
			continue
		}

		respArr, ok := envelope[0].([]interface{})
		if !ok || len(respArr) < 3 {
			continue
		}

		// Verify RPC ID matches our request
		rpcId, _ := respArr[1].(string)
		if rpcId != "snAcKc" {
			continue
		}

		payloadStr, ok := respArr[2].(string)
		if !ok || payloadStr == "" {
			continue
		}

		// Parse the actual data payload
		var payload []interface{}
		if err := json.Unmarshal([]byte(payloadStr), &payload); err != nil {
			continue
		}

		if len(payload) < 2 {
			continue
		}
		var photos []Photo
		if payload[1] != nil {
			items, ok := payload[1].([]interface{})
			if !ok {
				continue
			}
			photos = parsePhotoItems(items, contributors)
			if len(items) != 0 && len(photos) == 0 {
				continue
			}
		}

		// Extract continuation token from payload[2]
		var nextToken string
		if len(payload) > 2 {
			if tok, ok := payload[2].(string); ok {
				nextToken = tok
			}
		}

		return photos, nextToken, nil
	}

	return nil, "", fmt.Errorf("no valid response envelope found in batchexecute response")
}

// deduplicatePhotos removes duplicate photos based on their ID
func deduplicatePhotos(photos []Photo) []Photo {
	seen := make(map[string]bool, len(photos))
	result := make([]Photo, 0, len(photos))
	for _, p := range photos {
		if p.ID != "" && !seen[p.ID] {
			seen[p.ID] = true
			result = append(result, p)
		}
	}
	return result
}

// extractTimezoneOffset reads the per-item capture timezone offset in
// milliseconds from itemArr[4] and returns it in seconds.
func extractTimezoneOffset(itemArr []interface{}) (int, bool) {
	if len(itemArr) <= 4 {
		return 0, false
	}
	ms, ok := extractInt(itemArr[4])
	if !ok {
		return 0, false
	}
	const (
		minOffsetMs = -12 * 3600 * 1000
		maxOffsetMs = 14 * 3600 * 1000
	)
	if ms < minOffsetMs || ms > maxOffsetMs || ms%60000 != 0 {
		return 0, false
	}
	return int(ms / 1000), true
}

// extractTimestamp extracts the best available timestamp from a scraped item
func extractTimestamp(itemArr []interface{}) time.Time {
	t, _ := extractTimestampWithZone(itemArr)
	return t
}

// extractTimestampWithZone extracts the best available timestamp from a
// scraped item and attaches Google's capture timezone offset when present.
func extractTimestampWithZone(itemArr []interface{}) (time.Time, bool) {
	now := time.Now()
	offsetSec, hasTZ := extractTimezoneOffset(itemArr)
	var candidates []int64

	// Collect all plausible timestamps from the item
	for i := 2; i < len(itemArr); i++ {
		if hasTZ && i == 4 {
			continue
		}
		if metaArr, ok := itemArr[i].([]interface{}); ok && len(metaArr) > 0 {
			if t, ok := extractInt(metaArr[0]); ok {
				t = normalizeTimestamp(t)
				if t > 946684800000 && time.UnixMilli(t).Before(now.Add(24*time.Hour)) {
					candidates = append(candidates, t)
				}
			}
		}
		if t, ok := extractInt(itemArr[i]); ok {
			t = normalizeTimestamp(t)
			if t > 946684800000 && time.UnixMilli(t).Before(now.Add(24*time.Hour)) {
				candidates = append(candidates, t)
			}
		}
	}

	if len(candidates) == 0 {
		return time.Time{}, false
	}

	// Prefer the oldest valid timestamp (most likely the "taken" date)
	best := candidates[0]
	for _, c := range candidates[1:] {
		if c < best {
			best = c
		}
	}

	t := time.UnixMilli(best)
	if hasTZ {
		return t.In(time.FixedZone("", offsetSec)), true
	}
	return t, false
}

// hasMotionPhotoXMP checks if data contains any motion photo XMP markers
func hasMotionPhotoXMP(data []byte) bool {
	markers := [][]byte{
		[]byte(`MotionPhoto="1"`),
		[]byte(`MicroVideo="1"`),
		[]byte("MotionPhoto>1<"),
		[]byte("MicroVideo>1<"),
	}
	for _, m := range markers {
		if bytes.Contains(data, m) {
			return true
		}
	}
	return false
}

// ExtractMotionPhoto checks if a JPEG contains an embedded MP4 video.
// Returns hadMotionXMP=true when motion markers are present even if no video payload
// is embedded in the image bytes.
func ExtractMotionPhoto(data []byte, logger *slog.Logger) ([]byte, []byte, bool, bool) {
	if !hasMotionPhotoXMP(data) {
		return data, nil, false, false
	}

	// Check if actual video data is embedded
	ftypMagic := []byte("ftyp")
	lastFtyp := bytes.LastIndex(data, ftypMagic)

	// ftyp must be after image header (>4KB) with 4 bytes before for box size
	if lastFtyp >= 8 && lastFtyp > 4096 {
		videoStart := lastFtyp - 4
		videoSize := len(data) - videoStart

		// Validate: box size should be reasonable (8 bytes to 1MB) and video should be > 1KB
		boxSize := int(data[videoStart])<<24 | int(data[videoStart+1])<<16 | int(data[videoStart+2])<<8 | int(data[videoStart+3])
		if boxSize >= 8 && boxSize <= 1024*1024 && videoSize > 1024 {
			videoData := data[videoStart:]
			imageData := make([]byte, videoStart)
			copy(imageData, data[:videoStart])
			StripMotionPhotoXMP(imageData)

			logger.Debug("Motion photo extracted",
				"image_size", videoStart,
				"video_size", videoSize,
				"ftyp_offset", lastFtyp,
			)
			return imageData, videoData, true, true
		}
	}

	// Has motion photo XMP but no valid embedded video in the container bytes.
	// Caller may attempt sidecar download (=dv) before deciding to strip XMP.
	logger.Debug("Motion photo XMP found but no embedded video",
		"file_size", len(data),
	)
	return data, nil, false, true
}

// StripMotionPhotoXMP disables motion photo flags in XMP metadata (same-length replacements)
func StripMotionPhotoXMP(data []byte) {
	replacements := []struct{ old, new []byte }{
		{[]byte(`MotionPhoto="1"`), []byte(`MotionPhoto="0"`)},
		{[]byte(`MicroVideo="1"`), []byte(`MicroVideo="0"`)},
		{[]byte("MotionPhoto>1<"), []byte("MotionPhoto>0<")},
		{[]byte("MicroVideo>1<"), []byte("MicroVideo>0<")},
	}
	for _, r := range replacements {
		if idx := bytes.Index(data, r.old); idx != -1 {
			copy(data[idx:], r.new)
		}
	}
}

// extensionFromContentType maps Content-Type to file extension
func extensionFromContentType(contentType string) string {
	ct := strings.ToLower(strings.TrimSpace(strings.SplitN(contentType, ";", 2)[0]))
	switch ct {
	case "image/jpeg":
		return ".jpg"
	case "image/png":
		return ".png"
	case "image/gif":
		return ".gif"
	case "image/webp":
		return ".webp"
	case "image/heic", "image/heif":
		return ".heic"
	case "image/avif":
		return ".avif"
	case "video/mp4":
		return ".mp4"
	case "video/webm":
		return ".webm"
	case "video/quicktime":
		return ".mov"
	case "video/x-matroska":
		return ".mkv"
	default:
		if strings.HasPrefix(ct, "video/") {
			return ".mp4"
		}
		return ".jpg"
	}
}

// isVideoMagicBytes checks if data starts with known video container signatures
func isVideoMagicBytes(data []byte) bool {
	if len(data) < 12 {
		return false
	}
	// MP4/MOV: ftyp box or QuickTime top-level atom at offset 4.
	// Some iPhone Live Photo .mov streams omit ftyp and begin directly with a
	// wide/mdat/moov/free/skip/pnot atom.
	boxSize := binary.BigEndian.Uint32(data[0:4])
	boxType := string(data[4:8])
	if boxType == "ftyp" {
		return true
	}
	if boxSize == 1 || boxSize >= 8 {
		switch boxType {
		case "wide", "mdat", "moov", "free", "skip", "pnot":
			return true
		}
	}
	// WebM/Matroska: EBML header
	if data[0] == 0x1A && data[1] == 0x45 && data[2] == 0xDF && data[3] == 0xA3 {
		return true
	}
	// AVI: RIFF....AVI
	if string(data[0:4]) == "RIFF" && len(data) >= 12 && string(data[8:12]) == "AVI " {
		return true
	}
	return false
}

// isImageMagicBytes checks if data starts with known image file signatures.
// Used to distinguish real image content from video poster frames so that
// iOS Live Photo JPEG components are not accidentally replaced by their
// paired .MOV sidecar.
func isImageMagicBytes(data []byte) bool {
	if len(data) < 12 {
		return false
	}
	// JPEG: FF D8 FF
	if data[0] == 0xFF && data[1] == 0xD8 && data[2] == 0xFF {
		return true
	}
	// PNG: 89 50 4E 47 0D 0A 1A 0A
	if data[0] == 0x89 && data[1] == 0x50 && data[2] == 0x4E && data[3] == 0x47 {
		return true
	}
	// GIF: GIF87a or GIF89a
	if string(data[0:3]) == "GIF" {
		return true
	}
	// WebP: RIFF....WEBP
	if string(data[0:4]) == "RIFF" && len(data) >= 12 && string(data[8:12]) == "WEBP" {
		return true
	}
	// HEIC/HEIF: ftyp box with an ISO BMFF image brand. Besides the common
	// heic/mif1/heif brands, cover the HEVC image-sequence and AVIF brands so
	// they are never mistaken for a video container.
	if string(data[4:8]) == "ftyp" && len(data) >= 12 {
		switch string(data[8:12]) {
		case "heic", "heix", "hevc", "hevx", "heim", "heis", "mif1", "msf1", "heif", "avif", "avis":
			return true
		}
	}
	// TIFF: II (little-endian) or MM (big-endian)
	if (data[0] == 0x49 && data[1] == 0x49 && data[2] == 0x2A && data[3] == 0x00) ||
		(data[0] == 0x4D && data[1] == 0x4D && data[2] == 0x00 && data[3] == 0x2A) {
		return true
	}
	// BMP: BM
	if data[0] == 0x42 && data[1] == 0x4D {
		return true
	}
	return false
}

// ItemMedia is the fully classified result of downloading one album item.
// Callers must call Close() to release any RAM reservation or temp file.
type ItemMedia struct {
	Kind     string        // "image", "video" or "live"
	Primary  *MediaPayload // primary asset payload
	Ext      string        // extension for the primary asset, including the dot
	Video    *MediaPayload // motion/live video component, nil for plain images and videos
	VideoExt string        // extension of the video component, including the dot
}

// Close releases both primary and sidecar payloads.
func (m *ItemMedia) Close() error {
	if m == nil {
		return nil
	}
	var err error
	if m.Primary != nil {
		if e := m.Primary.Close(); e != nil && err == nil {
			err = e
		}
	}
	if m.Video != nil {
		if e := m.Video.Close(); e != nil && err == nil {
			err = e
		}
	}
	return err
}

// DownloadItemMedia downloads one album item and classifies it using both the
// item metadata from the album scrape and the downloaded bytes.
//
// Video items are authoritatively marked in the album data (Photo.IsVideo).
// Their =d endpoint serves a JPEG poster frame, and =dv serves the actual
// stream, which may still carry Apple Live Photo metadata tags even though it
// is a standalone video: iPhone clips shared to Google Photos keep those tags.
// Byte-based sniffing alone therefore misclassifies iPhone videos as live
// photo sidecars, so the item metadata decides first and the bytes only
// validate the result.
func DownloadItemMedia(ctx context.Context, client *Client, p Photo) (ItemMedia, error) {
	if p.IsVideo {
		return downloadVideoItem(ctx, client, p)
	}
	return downloadImageItem(ctx, client, p)
}

// downloadVideoItem fetches the playable =dv stream directly for video items,
// falling back to =d only if =dv fails or does not return video bytes.
func downloadVideoItem(ctx context.Context, client *Client, p Photo) (ItemMedia, error) {
	payload, ext, sidecarErr := DownloadMotionVideoSidecarPayload(ctx, client, p.URL)
	if sidecarErr == nil {
		if isVideoMagicBytes(payload.Header()) {
			if ext == "" {
				ext = ".mp4"
			}
			return ItemMedia{Kind: "video", Primary: payload, Ext: ext}, nil
		}
		_ = payload.Close()
	}

	// Fallback to =d in case =dv is unavailable for this video item.
	resp, err := client.Get(ctx, p.URL+"=d")
	if err != nil {
		if sidecarErr != nil {
			return ItemMedia{}, fmt.Errorf("item is a video per album metadata but video download failed: %w", sidecarErr)
		}
		return ItemMedia{}, fmt.Errorf("item is a video per album metadata but video download failed: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != 200 {
		if sidecarErr != nil {
			return ItemMedia{}, fmt.Errorf("item is a video per album metadata but video download failed: %w", sidecarErr)
		}
		return ItemMedia{}, fmt.Errorf("item is a video per album metadata but =d returned status %d", resp.StatusCode)
	}

	primary, err := client.readPayload(resp)
	if err != nil {
		return ItemMedia{}, fmt.Errorf("failed to read video response body: %w", err)
	}
	ct := resp.Header.Get("Content-Type")
	if isVideoBytes(primary.Header()) || (strings.HasPrefix(strings.ToLower(ct), "video/") && isVideoMagicBytes(primary.Header())) {
		return ItemMedia{Kind: "video", Primary: primary, Ext: extensionFromContentType(ct)}, nil
	}
	_ = primary.Close()
	if sidecarErr != nil {
		return ItemMedia{}, fmt.Errorf("item is a video per album metadata but video download failed: %w", sidecarErr)
	}
	return ItemMedia{}, fmt.Errorf("item is a video per album metadata but neither =dv nor =d returned video bytes")
}

// downloadPrimaryImagePayload fetches =d without probing =dv. If =d turns
// out to be a video stream, it returns isVideo=true after preferring =dv.
func downloadPrimaryImagePayload(ctx context.Context, client *Client, baseUrl string) (*MediaPayload, string, bool, error) {
	resp, err := client.Get(ctx, baseUrl+"=d")
	if err != nil {
		return nil, "", false, fmt.Errorf("download failed: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != 200 {
		return nil, "", false, fmt.Errorf("download returned status %d", resp.StatusCode)
	}

	ct := resp.Header.Get("Content-Type")
	if strings.HasPrefix(strings.ToLower(ct), "video/") {
		resp2, err := client.Get(ctx, baseUrl+"=dv")
		if err != nil {
			return nil, "", false, fmt.Errorf("video re-download failed: %w", err)
		}
		defer resp2.Body.Close()
		if resp2.StatusCode == 200 {
			videoCt := resp2.Header.Get("Content-Type")
			videoPayload, err := client.readPayload(resp2)
			if err != nil {
				return nil, "", false, fmt.Errorf("failed to read video response body: %w", err)
			}
			return videoPayload, extensionFromContentType(videoCt), true, nil
		}
	}

	primary, err := client.readPayload(resp)
	if err != nil {
		return nil, "", false, fmt.Errorf("failed to read response body: %w", err)
	}

	if isVideoBytes(primary.Header()) {
		resp2, err := client.Get(ctx, baseUrl+"=dv")
		if err != nil {
			_ = primary.Close()
			return nil, "", false, fmt.Errorf("video re-download failed: %w", err)
		}
		defer resp2.Body.Close()
		if resp2.StatusCode == 200 {
			videoCt := resp2.Header.Get("Content-Type")
			videoPayload, err := client.readPayload(resp2)
			if err != nil {
				_ = primary.Close()
				return nil, "", false, fmt.Errorf("failed to read video response body: %w", err)
			}
			_ = primary.Close()
			return videoPayload, extensionFromContentType(videoCt), true, nil
		}
	}

	isVideoFinal := strings.HasPrefix(strings.ToLower(ct), "video/") || isVideoBytes(primary.Header())
	return primary, extensionFromContentType(ct), isVideoFinal, nil
}

// downloadImageItem fetches a photo item and detects sidecar live photo
// video without downloading =dv twice.
func downloadImageItem(ctx context.Context, client *Client, p Photo) (ItemMedia, error) {
	if p.IsLivePhoto {
		primary, ext, isVideo, err := downloadPrimaryImagePayload(ctx, client, p.URL)
		if err != nil {
			return ItemMedia{}, err
		}
		if isVideo {
			return ItemMedia{Kind: "video", Primary: primary, Ext: ext}, nil
		}
		// Embedded Android motion photos carry their MP4 inside the JPEG;
		// leave them as "image" so ExtractMotionPhoto splits them (and falls
		// back to =dv if the XMP marker has no embedded payload).
		if data, inMem := primary.Bytes(); inMem && hasMotionPhotoXMP(data) {
			return ItemMedia{Kind: "image", Primary: primary, Ext: ext}, nil
		}
		// Trust Google Photos' Live Photo metadata (146008172): keep the still
		// photo and attach =dv even when Google stripped QuickTime markers.
		sidecar, sidecarExt, err := DownloadMotionVideoSidecarPayload(ctx, client, p.URL)
		if err != nil {
			return ItemMedia{Kind: "image", Primary: primary, Ext: ext}, nil
		}
		return ItemMedia{Kind: "live", Primary: primary, Ext: ext, Video: sidecar, VideoExt: sidecarExt}, nil
	}

	if p.HasExtMeta {
		primary, ext, isVideo, err := downloadPrimaryImagePayload(ctx, client, p.URL)
		if err != nil {
			return ItemMedia{}, err
		}
		if isVideo {
			return ItemMedia{Kind: "video", Primary: primary, Ext: ext}, nil
		}
		return ItemMedia{Kind: "image", Primary: primary, Ext: ext}, nil
	}

	primary, ext, isVideo, isLive, sidecar, sidecarExt, err := downloadMediaPayload(ctx, client, p.URL)
	if err != nil {
		return ItemMedia{}, err
	}
	if isVideo {
		_ = sidecar.Close()
		return ItemMedia{Kind: "video", Primary: primary, Ext: ext}, nil
	}
	if !isLive {
		_ = sidecar.Close()
		return ItemMedia{Kind: "image", Primary: primary, Ext: ext}, nil
	}
	if sidecar != nil {
		return ItemMedia{Kind: "live", Primary: primary, Ext: ext, Video: sidecar, VideoExt: sidecarExt}, nil
	}
	// Defensive fallback if sidecar was not retained.
	fetched, fetchedExt, err := DownloadMotionVideoSidecarPayload(ctx, client, p.URL)
	if err != nil {
		return ItemMedia{Kind: "image", Primary: primary, Ext: ext}, nil
	}
	return ItemMedia{Kind: "live", Primary: primary, Ext: ext, Video: fetched, VideoExt: fetchedExt}, nil
}

// DownloadMedia downloads original media from Google Photos into memory.
// Prefer DownloadItemMedia for streaming/file-backed handling.
func DownloadMedia(ctx context.Context, client *Client, baseUrl string) ([]byte, string, bool, bool, error) {
	primary, ext, isVideo, isLive, sidecar, _, err := downloadMediaPayload(ctx, client, baseUrl)
	if err != nil {
		return nil, "", false, false, err
	}
	_ = sidecar.Close()
	defer primary.Close()

	data, err := payloadToBytes(primary)
	if err != nil {
		return nil, "", false, false, err
	}
	return data, ext, isVideo, isLive, nil
}

func payloadToBytes(p *MediaPayload) ([]byte, error) {
	if p == nil {
		return nil, nil
	}
	if b, ok := p.Bytes(); ok {
		return b, nil
	}
	rc, err := p.Open()
	if err != nil {
		return nil, err
	}
	defer rc.Close()
	return io.ReadAll(rc)
}

func downloadMediaPayload(ctx context.Context, client *Client, baseUrl string) (*MediaPayload, string, bool, bool, *MediaPayload, string, error) {
	// Always fetch =d first. For motion photos this is the image container file.
	resp, err := client.Get(ctx, baseUrl+"=d")
	if err != nil {
		return nil, "", false, false, nil, "", fmt.Errorf("download failed: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != 200 {
		return nil, "", false, false, nil, "", fmt.Errorf("download returned status %d", resp.StatusCode)
	}

	ct := resp.Header.Get("Content-Type")
	// If =d is already a video response, avoid reading that whole body unless we
	// have to fall back to it. Prefer =dv for the actual playable payload.
	if strings.HasPrefix(strings.ToLower(ct), "video/") {
		resp2, err := client.Get(ctx, baseUrl+"=dv")
		if err != nil {
			return nil, "", false, false, nil, "", fmt.Errorf("video re-download failed: %w", err)
		}
		defer resp2.Body.Close()
		if resp2.StatusCode == 200 {
			videoCt := resp2.Header.Get("Content-Type")
			videoPayload, err := client.readPayload(resp2)
			if err != nil {
				return nil, "", false, false, nil, "", fmt.Errorf("failed to read video response body: %w", err)
			}
			return videoPayload, extensionFromContentType(videoCt), true, false, nil, "", nil
		}
	}

	primary, err := client.readPayload(resp)
	if err != nil {
		return nil, "", false, false, nil, "", fmt.Errorf("failed to read response body: %w", err)
	}

	// If =d is actually a video item, prefer =dv for the original video stream.
	if isVideoBytes(primary.Header()) {
		resp2, err := client.Get(ctx, baseUrl+"=dv")
		if err != nil {
			_ = primary.Close()
			return nil, "", false, false, nil, "", fmt.Errorf("video re-download failed: %w", err)
		}
		defer resp2.Body.Close()
		if resp2.StatusCode == 200 {
			videoCt := resp2.Header.Get("Content-Type")
			videoPayload, err := client.readPayload(resp2)
			if err != nil {
				_ = primary.Close()
				return nil, "", false, false, nil, "", fmt.Errorf("failed to read video response body: %w", err)
			}
			_ = primary.Close()
			return videoPayload, extensionFromContentType(videoCt), true, false, nil, "", nil
		}
		// =dv failed, fall through and use the =d payload as-is
	}

	// Some Google Photos shared-album video items may return an image poster on =d.
	// Probe =dv once and retain the payload so callers never re-download it.
	data, inMem := primary.Bytes()
	if inMem && !hasMotionPhotoXMP(data) {
		if sidecar, sidecarExt, sidecarErr := DownloadMotionVideoSidecarPayload(ctx, client, baseUrl); sidecarErr == nil {
			if isLikelyLivePhotoSidecarPayload(sidecar) {
				return primary, extensionFromContentType(ct), false, true, sidecar, sidecarExt, nil
			}
			_ = primary.Close()
			return sidecar, sidecarExt, true, false, nil, "", nil
		}
	}

	// Fallback: determine if this is video by checking both Content-Type and magic bytes.
	isVideoFinal := strings.HasPrefix(strings.ToLower(ct), "video/") || isVideoBytes(primary.Header())
	ext := extensionFromContentType(ct)
	return primary, ext, isVideoFinal, false, nil, "", nil
}

// isVideoBytes reports whether a =d payload is a video container. HEIC, HEIF
// and AVIF images share the ISO BMFF ftyp box with MP4 and MOV, so a payload
// that matches an image brand is an image even though isVideoMagicBytes
// accepts it. Fixes iPhone HEIC Live Photos being imported as the .mov only.
func isVideoBytes(data []byte) bool {
	return isVideoMagicBytes(data) && !isImageMagicBytes(data)
}

var livePhotoMarkers = [][]byte{
	[]byte("com.apple.quicktime.still-image-time"),
	[]byte("com.apple.quicktime.content.identifier"),
	[]byte("com.apple.quicktime.live-photo"),
}

func isLikelyLivePhotoSidecar(data []byte) bool {
	for _, marker := range livePhotoMarkers {
		if bytes.Contains(data, marker) {
			return true
		}
	}
	return false
}

func isLikelyLivePhotoSidecarPayload(p *MediaPayload) bool {
	return p.ContainsAnyMarker(livePhotoMarkers)
}

// DownloadMotionVideoSidecar fetches the motion sidecar stream (if present) into memory.
func DownloadMotionVideoSidecar(ctx context.Context, client *Client, baseUrl string) ([]byte, string, error) {
	payload, ext, err := DownloadMotionVideoSidecarPayload(ctx, client, baseUrl)
	if err != nil {
		return nil, "", err
	}
	defer payload.Close()
	data, err := payloadToBytes(payload)
	if err != nil {
		return nil, "", err
	}
	return data, ext, nil
}

// DownloadMotionVideoSidecarPayload fetches the motion sidecar stream (if present)
// into a RAM-budgeted or file-backed MediaPayload.
func DownloadMotionVideoSidecarPayload(ctx context.Context, client *Client, baseUrl string) (*MediaPayload, string, error) {
	resp, err := client.Get(ctx, baseUrl+"=dv")
	if err != nil {
		return nil, "", fmt.Errorf("sidecar download failed: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != 200 {
		return nil, "", fmt.Errorf("sidecar download returned status %d", resp.StatusCode)
	}

	ct := resp.Header.Get("Content-Type")
	var payload *MediaPayload
	if !strings.HasPrefix(strings.ToLower(ct), "video/") {
		// If it's not explicitly marked as video, sniff a small chunk before downloading fully.
		buf := make([]byte, 512)
		n, _ := io.ReadAtLeast(resp.Body, buf, 12)
		if n > 0 && !isVideoMagicBytes(buf[:n]) {
			return nil, "", fmt.Errorf("sidecar is not a video payload (type: %s)", ct)
		}
		reader := io.MultiReader(bytes.NewReader(buf[:n]), resp.Body)
		payload, err = client.readPayloadFrom(reader, resp.ContentLength)
		if err != nil {
			return nil, "", fmt.Errorf("failed to read sidecar body: %w", err)
		}
	} else {
		payload, err = client.readPayload(resp)
		if err != nil {
			return nil, "", fmt.Errorf("failed to read sidecar body: %w", err)
		}
	}

	isVideo := strings.HasPrefix(strings.ToLower(ct), "video/") || isVideoMagicBytes(payload.Header())
	if !isVideo || payload.Size() <= 1024 {
		_ = payload.Close()
		return nil, "", fmt.Errorf("sidecar is not a valid video payload")
	}

	ext := extensionFromContentType(ct)
	if ext == "" || ext == ".jpg" {
		ext = ".mp4"
	}

	return payload, ext, nil
}
