package main

import (
	"context"
	"errors"
	"net"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestWaitForReadeckDNSWithLiteralIP(t *testing.T) {
	// Given
	server := httptest.NewServer(nil)
	t.Cleanup(server.Close)
	// When
	err := waitForReadeckDNS(context.Background(), server.URL, time.Second)
	// Then
	if err != nil {
		t.Fatalf("waitForReadeckDNS(%q): %v", server.URL, err)
	}
}

func TestWaitForReadeckDNSRejectsInvalidURL(t *testing.T) {
	// Given
	// When
	err := waitForReadeckDNS(context.Background(), "://bad-url", time.Second)
	// Then
	if err == nil || !strings.Contains(err.Error(), "parse Readeck URL") {
		t.Fatalf("waitForReadeckDNS error = %v, want URL parsing error", err)
	}
}

func TestWaitForHostnameRetriesUntilResolutionSucceeds(t *testing.T) {
	// Given
	var calls atomic.Int32
	lookup := func(context.Context, string) ([]string, error) {
		if calls.Add(1) == 1 {
			return nil, errors.New("network is unreachable")
		}
		return []string{"192.0.2.1"}, nil
	}
	// When
	err := waitForHostname(context.Background(), "readeck.example", time.Second, lookup)
	// Then
	if err != nil {
		t.Fatalf("waitForHostname: %v", err)
	}
	if got := calls.Load(); got != 2 {
		t.Fatalf("lookup calls = %d, want 2", got)
	}
}

func TestWaitForReadeckDNSTimesOut(t *testing.T) {
	// Given
	lookupErr := &net.DNSError{Err: "resolver-secret", IsNotFound: true}
	lookup := func(context.Context, string) ([]string, error) {
		return nil, lookupErr
	}
	output := captureDiagnosticLog(t)
	// When
	err := waitForHostname(context.Background(), "readeck.example", 10*time.Millisecond, lookup)
	// Then
	if !errors.Is(err, context.DeadlineExceeded) || !errors.Is(err, lookupErr) {
		t.Fatalf("waitForHostname error = %v, want deadline and DNS causes", err)
	}
	if !strings.Contains(output.String(), "error_kind=dns_not_found") || !strings.Contains(err.Error(), "last DNS lookup: dns_not_found") {
		t.Fatalf("missing DNS classification: log = %q, error = %v", output.String(), err)
	}
	if strings.Contains(output.String()+err.Error(), "resolver-secret") {
		t.Fatal("DNS diagnostics printed the raw resolver error")
	}
}
