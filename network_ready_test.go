package main

import (
	"context"
	"errors"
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
	lookup := func(context.Context, string) ([]string, error) {
		return nil, errors.New("network is unreachable")
	}
	// When
	err := waitForHostname(context.Background(), "readeck.example", 10*time.Millisecond, lookup)
	// Then
	if err == nil || !strings.Contains(err.Error(), "startup deadline") {
		t.Fatalf("waitForHostname error = %v, want startup deadline error", err)
	}
}
