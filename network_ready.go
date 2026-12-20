package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net"
	"net/url"
	"time"
)

const (
	// networkReadyTimeout bounds how long a Wi-Fi-triggered run waits for DNS.
	networkReadyTimeout       = 30 * time.Second
	networkReadyRetryInterval = 500 * time.Millisecond
)

// waitForReadeckDNS waits until the configured Readeck hostname resolves or
// the startup readiness deadline expires.
func waitForReadeckDNS(ctx context.Context, serverURL string, timeout time.Duration) error {
	parsedURL, err := url.Parse(serverURL)
	if err != nil {
		return &readeckError{summary: "parse Readeck URL for DNS readiness: invalid URL", cause: err}
	}
	host := parsedURL.Hostname()
	if host == "" {
		return fmt.Errorf("readeck URL has no hostname for DNS readiness")
	}
	if net.ParseIP(host) != nil {
		return nil
	}
	return waitForHostname(ctx, host, timeout, net.DefaultResolver.LookupHost)
}

// hostnameLookup resolves host using the supplied context.
type hostnameLookup func(context.Context, string) ([]string, error)

// waitForHostname retries lookup until it succeeds or timeout/context expires.
func waitForHostname(ctx context.Context, host string, timeout time.Duration, lookup hostnameLookup) error {
	if timeout <= 0 {
		return fmt.Errorf("DNS readiness timeout must be greater than 0")
	}

	deadlineCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	var lastErr error
	var attempts int
	started := time.Now()
	for {
		attempts++
		_, err := lookup(deadlineCtx, host)
		if err == nil {
			if attempts > 1 {
				log.Printf("network readiness DNS recovered host=%q attempts=%d wait=%s",
					host, attempts, time.Since(started).Truncate(time.Millisecond))
			}
			return nil
		}
		lastErr = err
		if attempts == 1 {
			log.Printf("network readiness DNS pending host=%q error_kind=%s", host, networkErrorKind(err))
		}

		timer := time.NewTimer(networkReadyRetryInterval)
		select {
		case <-deadlineCtx.Done():
			timer.Stop()
			lookupErr := newReadeckNetworkError("last DNS lookup", lastErr)
			return fmt.Errorf("resolve Readeck host %q before startup deadline: %w", host,
				errors.Join(deadlineCtx.Err(), lookupErr))
		case <-timer.C:
		}
	}
}
