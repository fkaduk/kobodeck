package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

const (
	maxBookmarkIDLength = 128
	mib                 = 1 << 20

	maxEPUBSize        = 257 * mib
	maxAPIResponseSize = 8 * mib
)

// readeckBookmark is the Readeck API representation of a bookmark, as returned
// by the list and single-bookmark endpoints.
type readeckBookmark struct {
	ID           string    `json:"id"`
	Title        string    `json:"title"`
	URL          string    `json:"url"`
	Updated      time.Time `json:"updated"`
	ReadProgress int       `json:"read_progress"`
	IsArchived   bool      `json:"is_archived"`
	IsMarked     bool      `json:"is_marked"` // "marked" is what Readeck calls a favorite.
	Labels       []string  `json:"labels"`
	Loaded       bool      `json:"loaded"`
}

type readeckClient struct {
	httpClient *http.Client
	baseURL    string
	token      string
	verbose    bool
	runID      string
	phase      string
}

func newReadeckClient(httpClient *http.Client, server serverConfig, verbose bool) readeckClient {
	return readeckClient{
		httpClient: httpClient,
		baseURL:    server.URL,
		token:      server.Token,
		verbose:    verbose,
	}
}

// closeReadeckResponseBody reports close failures without logging remote text.
func closeReadeckResponseBody(body io.Closer) {
	err := body.Close()
	if err != nil {
		log.Printf("warning: close Readeck response body: %s", networkErrorKind(err))
	}
}

// validateBookmarkID checks that id is a non-empty bookmark ID using only
// [A-Za-z0-9_-] within the length limit.
func validateBookmarkID(id string) error {
	if id == "" {
		return fmt.Errorf("invalid bookmark ID: empty")
	}
	if len(id) > maxBookmarkIDLength {
		return fmt.Errorf("invalid bookmark ID: exceeds %d bytes", maxBookmarkIDLength)
	}
	for _, char := range id {
		if (char < 'a' || char > 'z') && (char < 'A' || char > 'Z') &&
			(char < '0' || char > '9') && char != '_' && char != '-' {
			return fmt.Errorf("invalid bookmark ID %q", id)
		}
	}
	return nil
}

// buildBookmarkFilePath returns the path to a bookmark file (id+suffix)
// inside outputDir, rejecting IDs that would escape the directory.
func buildBookmarkFilePath(outputDir, id, suffix string) (string, error) {
	if err := validateBookmarkID(id); err != nil {
		return "", err
	}
	root, err := filepath.Abs(outputDir)
	if err != nil {
		return "", fmt.Errorf("resolve output directory: %w", err)
	}
	path := filepath.Join(root, id+suffix)
	rel, err := filepath.Rel(root, path)
	if err != nil {
		return "", fmt.Errorf("check output path: %w", err)
	}
	if rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("bookmark path escapes output directory")
	}
	return path, nil
}

// buildBookmarkURL returns the Readeck API URL for the bookmark with the given ID.
func (client readeckClient) buildBookmarkURL(id string) (string, error) {
	if err := validateBookmarkID(id); err != nil {
		return "", err
	}
	apiURL, err := url.JoinPath(client.baseURL, "api", "bookmarks", id)
	if err != nil {
		return "", &readeckError{summary: "build bookmark URL: invalid URL", cause: err}
	}
	return apiURL, nil
}

// doAPIRequest sends an authenticated API request and returns the response body.
// Returns an error if the status code is outside the 2xx range.
func (client readeckClient) doAPIRequest(method, apiURL string, body io.Reader) (data []byte, returnErr error) {
	req, err := http.NewRequest(method, apiURL, body)
	if err != nil {
		return nil, &readeckError{summary: "build API request: invalid request", cause: err}
	}
	req.Header.Set("Authorization", "Bearer "+client.token)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set("Accept", "application/json")

	req, finishTrace := startHTTPAttempt(req, client.runID, client.phase, client.verbose)
	status := 0
	var responseBytes int64
	defer func() {
		finishTrace(status, responseBytes, returnErr)
	}()
	resp, err := client.httpClient.Do(req)
	if err != nil {
		return nil, newReadeckNetworkError("send API request", err)
	}
	status = resp.StatusCode
	defer closeReadeckResponseBody(resp.Body)
	if resp.ContentLength > maxAPIResponseSize {
		return nil, &readeckError{summary: fmt.Sprintf("API response exceeds %d-byte limit", maxAPIResponseSize)}
	}

	data, err = io.ReadAll(io.LimitReader(resp.Body, maxAPIResponseSize+1))
	responseBytes = int64(len(data))
	if err != nil {
		return nil, newReadeckNetworkError("read API response", err)
	}
	if len(data) > maxAPIResponseSize {
		return nil, &readeckError{summary: fmt.Sprintf("API response exceeds %d-byte limit", maxAPIResponseSize)}
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return data, &readeckError{summary: fmt.Sprintf("API request: HTTP %d", resp.StatusCode)}
	}
	return data, nil
}

// matchesLabelFilter reports whether any of the bookmark's labels match the tag filter.
func matchesLabelFilter(tags map[string]bool, labels []string) bool {
	for _, label := range labels {
		if tags[strings.ToLower(label)] {
			return true
		}
	}
	return false
}

// filterBookmarksByLabel returns the entries selected by a comma-separated
// label filter and the number excluded by that filter.
func filterBookmarksByLabel(entries []readeckBookmark, labels string) ([]readeckBookmark, int) {
	labelFilter := make(map[string]bool)
	if labels != "" {
		for _, label := range strings.Split(strings.ToLower(labels), ",") {
			labelFilter[strings.TrimSpace(label)] = true
		}
	}

	matched := make([]readeckBookmark, 0, len(entries))
	skipped := 0
	for _, entry := range entries {
		if len(labelFilter) > 0 && !matchesLabelFilter(labelFilter, entry.Labels) {
			skipped++
			continue
		}
		matched = append(matched, entry)
	}
	return matched, skipped
}

// listBookmarks fetches bookmarks from Readeck, paging through results
// in batches. Stops early if fetch.Limit is reached.
func (client readeckClient) listBookmarks(fetch fetchConfig) ([]readeckBookmark, error) {
	var all []readeckBookmark
	const batchSize = 100
	for offset := 0; ; offset += batchSize {
		apiURL, err := url.JoinPath(client.baseURL, "api", "bookmarks")
		if err != nil {
			return nil, &readeckError{summary: "build bookmark list URL: invalid URL", cause: err}
		}
		u, err := url.Parse(apiURL)
		if err != nil {
			return nil, &readeckError{summary: "build bookmark list URL: invalid URL", cause: err}
		}
		query := u.Query()
		query.Set("is_archived", "false")
		query.Set("limit", strconv.Itoa(batchSize))
		query.Set("offset", strconv.Itoa(offset))
		for _, s := range strings.Split(fetch.Status, ",") {
			if s = strings.TrimSpace(s); s != "" {
				query.Add("read_status", s)
			}
		}
		u.RawQuery = query.Encode()

		data, err := client.doAPIRequest(http.MethodGet, u.String(), nil)
		if err != nil {
			return nil, fmt.Errorf("list bookmarks: %w", err)
		}

		var pageItems []readeckBookmark
		if err := json.Unmarshal(data, &pageItems); err != nil {
			return nil, &readeckError{summary: "decode bookmarks: invalid JSON response", cause: err}
		}
		all = append(all, pageItems...)

		if len(pageItems) < batchSize || (fetch.Limit > 0 && len(all) >= fetch.Limit) {
			break
		}
	}
	total := len(all)
	if fetch.Limit > 0 && len(all) > fetch.Limit {
		all = all[:fetch.Limit]
	}
	log.Printf("found %d bookmarks, will process %d", total, len(all))
	return all, nil
}

// getBookmark retrieves a single bookmark from Readeck by ID.
func (client readeckClient) getBookmark(id string) (readeckBookmark, error) {
	apiURL, err := client.buildBookmarkURL(id)
	if err != nil {
		return readeckBookmark{}, err
	}
	data, err := client.doAPIRequest(http.MethodGet, apiURL, nil)
	if err != nil {
		return readeckBookmark{}, err
	}
	var bookmark readeckBookmark
	if err := json.Unmarshal(data, &bookmark); err != nil {
		return readeckBookmark{}, &readeckError{summary: "decode bookmark: invalid JSON response", cause: err}
	}
	return bookmark, nil
}

// patchBookmark updates only the provided fields of a bookmark in Readeck
// (HTTP PATCH); fields not in the map are left unchanged.
func (client readeckClient) patchBookmark(id string, fields map[string]any) error {
	apiURL, err := client.buildBookmarkURL(id)
	if err != nil {
		return err
	}
	body, err := json.Marshal(fields)
	if err != nil {
		return fmt.Errorf("encode bookmark patch: %w", err)
	}
	_, err = client.doAPIRequest(http.MethodPatch, apiURL, bytes.NewBuffer(body))
	return err
}

// downloadBookmarkFile fetches and converts the EPUB for a bookmark.
// Download and conversion temporary files are kept in outputCfg.Path so the
// completed KEPUB can be installed with an atomic rename.
func (client readeckClient) downloadBookmarkFile(outputCfg outputConfig, entry readeckBookmark) (bool, error) {
	if err := validateBookmarkID(entry.ID); err != nil {
		return false, err
	}
	if err := os.MkdirAll(outputCfg.Path, os.ModePerm); err != nil {
		return false, fmt.Errorf("create output dir: %w", err)
	}
	epubURL, err := url.JoinPath(client.baseURL, "api", "bookmarks", entry.ID, "article.epub")
	if err != nil {
		return false, &readeckError{summary: "build download URL: invalid URL", cause: err}
	}

	checkPath, err := buildBookmarkFilePath(outputCfg.Path, entry.ID, ".kepub.epub")
	if err != nil {
		return false, err
	}
	info, err := os.Stat(checkPath)
	if err == nil && info.Size() > 0 {
		if err := validateEPUB(checkPath); err == nil {
			debugf(client.verbose, "skipping %s: already downloaded", checkPath)
			return false, nil
		} else {
			log.Printf("warning: existing KEPUB %s is invalid: %v; redownloading", checkPath, err)
		}
	} else if err != nil && !os.IsNotExist(err) {
		return false, fmt.Errorf("stat %s: %w", checkPath, err)
	}

	outputFile, err := os.CreateTemp(outputCfg.Path, ".kobodeck-*.epub.tmp")
	if err != nil {
		return false, fmt.Errorf("create temporary EPUB: %w", err)
	}
	output := outputFile.Name()
	defer removeWithWarning(output)
	if err := outputFile.Close(); err != nil {
		return false, fmt.Errorf("close temporary EPUB %s: %w", output, err)
	}

	log.Printf("downloading bookmark %s to %s", entry.ID, output)
	req, err := http.NewRequest(http.MethodGet, epubURL, nil)
	if err != nil {
		return false, &readeckError{summary: "build download request: invalid URL", cause: err}
	}
	req.Header.Set("Authorization", "Bearer "+client.token)

	req, finishTrace := startHTTPAttempt(req, client.runID, client.phase, client.verbose)
	resp, err := client.httpClient.Do(req)
	if err != nil {
		err := newReadeckNetworkError("send download request", err)
		finishTrace(0, 0, err)
		return false, err
	}
	defer closeReadeckResponseBody(resp.Body)
	if resp.StatusCode != http.StatusOK {
		err := &readeckError{summary: fmt.Sprintf("download request: HTTP %d", resp.StatusCode)}
		finishTrace(resp.StatusCode, 0, err)
		return false, err
	}
	if resp.ContentLength > maxEPUBSize {
		err := &readeckError{summary: fmt.Sprintf("download exceeds %d-byte limit", maxEPUBSize)}
		finishTrace(resp.StatusCode, 0, err)
		return false, err
	}

	out, err := os.OpenFile(output, os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		finishTrace(resp.StatusCode, 0, nil)
		return false, fmt.Errorf("open temporary EPUB %s: %w", output, err)
	}

	n, readErr, writeErr := copyResponseBody(out, io.LimitReader(resp.Body, maxEPUBSize+1))
	if readErr != nil {
		readErr = newReadeckNetworkError("read download response", readErr)
	}
	finishTrace(resp.StatusCode, n, readErr)
	syncErr := out.Sync()
	closeErr := out.Close()
	if readErr != nil || writeErr != nil || syncErr != nil || closeErr != nil {
		if readErr != nil {
			return false, readErr
		}
		if writeErr != nil {
			return false, fmt.Errorf("write %s: %w", output, writeErr)
		}
		if syncErr != nil {
			return false, fmt.Errorf("sync %s: %w", output, syncErr)
		}
		return false, fmt.Errorf("close %s: %w", output, closeErr)
	}
	if n > maxEPUBSize {
		return false, fmt.Errorf("download exceeds %d-byte limit", maxEPUBSize)
	}
	log.Printf("wrote %s (%d bytes)", output, n)

	if err := fixCover(output); err != nil {
		log.Printf("warning: cover fix %s: %v", filepath.Base(output), err)
	}

	kepubPath, err := toKepub(output, checkPath)
	if err != nil {
		return false, fmt.Errorf("kepub convert %s: %w", output, err)
	}
	// Set mtime to the article's update time so Nickel sorts by article date,
	// not download time. Both fixCover and toKepub create new files, so this
	// must happen after conversion.
	if err := os.Chtimes(kepubPath, entry.Updated, entry.Updated); err != nil {
		log.Printf("warning: set mtime %s: %v", filepath.Base(kepubPath), err)
	}
	log.Printf("converted to %s (timestamp %s)", kepubPath, entry.Updated.Format(time.RFC3339))
	return true, nil
}
