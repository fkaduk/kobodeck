package main

import (
	"context"
	"crypto/tls"
	"errors"
	"io"
	"net"
	"syscall"
)

// readeckError carries a safe summary for logs while preserving the original cause.
type readeckError struct {
	summary string
	cause   error
}

// Error returns only the summary, which must be built from trusted text.
func (err *readeckError) Error() string { return err.summary }

// Unwrap preserves error inspection without exposing the cause in the summary.
func (err *readeckError) Unwrap() error { return err.cause }

func newReadeckNetworkError(operation string, err error) *readeckError {
	return &readeckError{summary: operation + ": " + networkErrorKind(err), cause: err}
}

// readeckErrorSummary prints a safe application summary or classifies an unknown error.
func readeckErrorSummary(err error) string {
	var safe *readeckError
	if errors.As(err, &safe) {
		return safe.summary
	}
	return networkErrorKind(err)
}

// networkErrorKind classifies errors without printing URLs, headers, or remote text.
func networkErrorKind(err error) string {
	var dnsErr *net.DNSError
	var timeoutErr net.Error
	var certificateErr *tls.CertificateVerificationError
	var tlsRecordErr tls.RecordHeaderError
	var tlsAlertErr tls.AlertError
	switch {
	case err == nil:
		return "none"
	case errors.As(err, &dnsErr):
		switch {
		case dnsErr.IsNotFound:
			return "dns_not_found"
		case dnsErr.IsTimeout:
			return "dns_timeout"
		default:
			return "dns_failure"
		}
	case errors.Is(err, context.Canceled):
		return "canceled"
	case errors.Is(err, context.DeadlineExceeded), errors.As(err, &timeoutErr) && timeoutErr.Timeout():
		return "timeout"
	case errors.Is(err, syscall.ECONNRESET):
		return "connection_reset"
	case errors.Is(err, syscall.ECONNREFUSED):
		return "connection_refused"
	case errors.Is(err, syscall.ENETUNREACH), errors.Is(err, syscall.EHOSTUNREACH):
		return "network_unreachable"
	case errors.Is(err, syscall.EPIPE):
		return "broken_pipe"
	case errors.Is(err, io.ErrUnexpectedEOF):
		return "unexpected_eof"
	case errors.Is(err, io.EOF):
		return "eof"
	case errors.As(err, &certificateErr), errors.As(err, &tlsRecordErr), errors.As(err, &tlsAlertErr):
		return "tls_failure"
	default:
		return "unclassified_error"
	}
}
