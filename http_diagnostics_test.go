package main

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"strings"
	"syscall"
	"testing"
)

type testRoundTripper func(*http.Request) (*http.Response, error)

// RoundTrip supplies a controlled transport result to the real HTTP client.
func (fn testRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	return fn(req)
}

// captureDiagnosticLog collects logger output for a non-parallel test.
func captureDiagnosticLog(t *testing.T) *bytes.Buffer {
	t.Helper()
	var output bytes.Buffer
	originalOutput := log.Writer()
	log.SetOutput(&output)
	t.Cleanup(func() { log.SetOutput(originalOutput) })
	return &output
}

type failingResponseReader struct{}

func (failingResponseReader) Read([]byte) (int, error) {
	return 0, errors.New("connection reset by peer")
}

type failingResponseWriter struct{}

func (failingResponseWriter) Write([]byte) (int, error) {
	return 0, errors.New("read-only file system")
}

func TestCopyResponseBodySeparatesReadAndWriteErrors(t *testing.T) {
	// Given
	// When
	_, readErr, writeErr := copyResponseBody(failingResponseWriter{}, strings.NewReader("article"))
	// Then
	if readErr != nil {
		t.Fatalf("read error = %v, want nil when destination write fails", readErr)
	}
	if writeErr == nil || !strings.Contains(writeErr.Error(), "read-only file system") {
		t.Fatalf("write error = %v, want destination write error", writeErr)
	}
}

func TestCopyResponseBodyReportsInterruptedResponseRead(t *testing.T) {
	// Given
	// When
	_, readErr, writeErr := copyResponseBody(io.Discard, failingResponseReader{})
	// Then
	if readErr == nil || !strings.Contains(readErr.Error(), "connection reset by peer") {
		t.Fatalf("read error = %v, want response read error", readErr)
	}
	if writeErr != nil {
		t.Fatalf("write error = %v, want nil", writeErr)
	}
}

// TestAPIRequestRedactsHTTPClientAndTraceErrors covers both the URL wrapper and its cause.
func TestAPIRequestRedactsHTTPClientAndTraceErrors(t *testing.T) {
	// Given
	transport := testRoundTripper(func(req *http.Request) (*http.Response, error) {
		err := fmt.Errorf("Authorization: %s: %w", req.Header.Get("Authorization"), syscall.ECONNRESET)
		httptrace.ContextClientTrace(req.Context()).WroteRequest(httptrace.WroteRequestInfo{Err: err})
		return nil, err
	})
	client := newReadeckClient(&http.Client{Transport: transport}, serverConfig{Token: "header-secret"}, false)
	client.runID = "test-run"
	client.phase = "test"
	output := captureDiagnosticLog(t)

	// When
	_, err := client.doAPIRequest(http.MethodGet, "https://user-secret:password-secret@readeck.example/api/bookmarks?token=query-secret", nil)

	// Then
	if !errors.Is(err, syscall.ECONNRESET) {
		t.Fatalf("API error = %v, want the original connection reset cause", err)
	}
	got := output.String() + "\n" + err.Error()
	for _, want := range []string{"test-run", "phase=test", `path="/api/bookmarks"`, "request_written error_kind=connection_reset", "send API request: connection_reset", "network={"} {
		if !strings.Contains(got, want) {
			t.Errorf("HTTP diagnostic = %q, want it to contain %q", got, want)
		}
	}
	for _, secret := range []string{"query-secret", "user-secret", "password-secret", "header-secret", "Authorization"} {
		if strings.Contains(got, secret) {
			t.Errorf("HTTP diagnostic contains secret %q: %q", secret, got)
		}
	}
}

// TestListBookmarksRedactsMalformedRedirect covers URL text in the underlying error.
func TestListBookmarksRedactsMalformedRedirect(t *testing.T) {
	// Given
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Location", "https://[bad-host/path?key=redirect-secret")
		w.WriteHeader(http.StatusFound)
	}))
	t.Cleanup(server.Close)
	client := newReadeckClient(server.Client(), serverConfig{URL: server.URL}, false)
	output := captureDiagnosticLog(t)

	// When
	_, err := client.listBookmarks(fetchConfig{})

	// Then
	if err == nil || !strings.Contains(err.Error(), "list bookmarks: send API request:") {
		t.Fatalf("list error = %v, want request failure", err)
	}
	if strings.Contains(output.String()+err.Error(), "redirect-secret") {
		t.Fatal("HTTP diagnostics printed the malformed redirect URL")
	}
}

// TestDownloadRedactsURLAndHTTPReasonPhrase keeps the status code but drops remote text.
func TestDownloadRedactsURLAndHTTPReasonPhrase(t *testing.T) {
	// Given
	transport := testRoundTripper(func(_ *http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: http.StatusForbidden, Status: "403 reason-secret"}, nil
	})
	client := newReadeckClient(&http.Client{Transport: transport}, serverConfig{URL: "https://user-secret:password-secret@readeck.example"}, false)
	output := captureDiagnosticLog(t)

	// When
	_, err := client.downloadBookmarkFile(outputConfig{Path: t.TempDir()}, readeckBookmark{ID: "test-bookmark"})

	// Then
	if err == nil || !strings.Contains(err.Error(), "HTTP 403") {
		t.Fatalf("download error = %v, want HTTP 403", err)
	}
	if !strings.Contains(output.String(), "downloading bookmark test-bookmark") || !strings.Contains(output.String(), "status=403") {
		t.Fatalf("download log missing bookmark or status: %s", output.String())
	}
	for _, secret := range []string{"user-secret", "password-secret", "reason-secret"} {
		if strings.Contains(output.String()+err.Error(), secret) {
			t.Errorf("download diagnostics printed %q", secret)
		}
	}
}

func TestHTTPAttemptLogsTransportStagesWhenVerbose(t *testing.T) {
	// Given
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if _, err := w.Write([]byte("ok")); err != nil {
			t.Errorf("write response: %v", err)
		}
	}))
	t.Cleanup(server.Close)
	req, err := http.NewRequest(http.MethodGet, server.URL+"/health", nil)
	if err != nil {
		t.Fatalf("build HTTP request: %v", err)
	}
	req, finish := startHTTPAttempt(req, "transport-run", "list_bookmarks", true)
	output := captureDiagnosticLog(t)
	// When
	response, err := server.Client().Do(req)
	if err != nil {
		t.Fatalf("HTTP request: %v", err)
	}
	bytesRead, readErr := io.Copy(io.Discard, response.Body)
	closeErr := response.Body.Close()
	if readErr != nil || closeErr != nil {
		t.Fatalf("read/close response: read=%v close=%v", readErr, closeErr)
	}
	finish(response.StatusCode, bytesRead, nil)
	// Then
	got := output.String()
	for _, want := range []string{"phase=list_bookmarks", "connect_start", "got_conn", "tls_start", "tls_done", "request_written", "first_response_byte", "status=200", "bytes=2"} {
		if !strings.Contains(got, want) {
			t.Errorf("HTTP trace = %q, want it to contain %q", got, want)
		}
	}
}
