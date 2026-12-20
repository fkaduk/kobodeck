package main

import (
	"crypto/tls"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptrace"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

var httpAttemptID atomic.Uint64

// copyResponseBody separates a response-body read failure from a local write failure.
func copyResponseBody(destination io.Writer, source io.Reader) (int64, error, error) {
	buffer := make([]byte, 32*1024)
	var copied int64
	emptyReads := 0
	for {
		read, readErr := source.Read(buffer)
		if read > 0 {
			written, writeErr := destination.Write(buffer[:read])
			copied += int64(written)
			if writeErr != nil {
				return copied, nil, writeErr
			}
			if written != read {
				return copied, nil, io.ErrShortWrite
			}
		}
		if read == 0 && readErr == nil {
			emptyReads++
			if emptyReads == 100 {
				return copied, io.ErrNoProgress, nil
			}
			continue
		}
		emptyReads = 0
		if readErr == io.EOF {
			return copied, nil, nil
		}
		if readErr != nil {
			return copied, readErr, nil
		}
	}
}

type httpAttemptTrace struct {
	mu        sync.Mutex
	events    []string
	started   time.Time
	bootStart time.Duration
	bootOK    bool
	id        uint64
	runID     string
	phase     string
	method    string
	path      string
	verbose   bool
}

// startHTTPAttempt attaches a trace to req and returns a function that logs its outcome.
func startHTTPAttempt(req *http.Request, runID, phase string, verbose bool) (*http.Request, func(int, int64, error)) {
	trace := &httpAttemptTrace{
		started:   time.Now(),
		bootStart: boottimeSinceBoot(),
		bootOK:    true,
		id:        httpAttemptID.Add(1),
		runID:     runID,
		phase:     phase,
		method:    req.Method,
		path:      req.URL.EscapedPath(),
		verbose:   verbose,
	}
	if trace.bootStart < 0 {
		trace.bootOK = false
	}

	clientTrace := &httptrace.ClientTrace{
		DNSStart: func(info httptrace.DNSStartInfo) {
			trace.addEvent("dns_start host=%q", info.Host)
		},
		DNSDone: func(info httptrace.DNSDoneInfo) {
			trace.addEvent("dns_done addresses=%v error_kind=%s", info.Addrs, networkErrorKind(info.Err))
		},
		GetConn: func(hostPort string) {
			trace.addEvent("get_conn target=%q", hostPort)
		},
		GotConn: func(info httptrace.GotConnInfo) {
			trace.addEvent("got_conn remote=%q reused=%t was_idle=%t idle_time=%s",
				info.Conn.RemoteAddr(), info.Reused, info.WasIdle, info.IdleTime.Truncate(time.Millisecond))
		},
		ConnectStart: func(network, address string) {
			trace.addEvent("connect_start network=%s address=%q", network, address)
		},
		ConnectDone: func(network, address string, err error) {
			trace.addEvent("connect_done network=%s address=%q error_kind=%s", network, address, networkErrorKind(err))
		},
		TLSHandshakeStart: func() {
			trace.addEvent("tls_start")
		},
		TLSHandshakeDone: func(state tls.ConnectionState, err error) {
			trace.addEvent("tls_done version=%x error_kind=%s", state.Version, networkErrorKind(err))
		},
		WroteRequest: func(info httptrace.WroteRequestInfo) {
			trace.addEvent("request_written error_kind=%s", networkErrorKind(info.Err))
		},
		GotFirstResponseByte: func() {
			trace.addEvent("first_response_byte")
		},
	}
	ctx := httptrace.WithClientTrace(req.Context(), clientTrace)
	return req.WithContext(ctx), func(status int, bytes int64, err error) {
		trace.finish(status, bytes, err)
	}
}

// addEvent records a timestamped HTTP transport stage.
func (trace *httpAttemptTrace) addEvent(format string, args ...any) {
	trace.mu.Lock()
	defer trace.mu.Unlock()
	trace.events = append(trace.events,
		fmt.Sprintf("+%s "+format, append([]any{time.Since(trace.started).Truncate(time.Millisecond)}, args...)...))
}

// finish logs the recorded request stages, timings, and failure context.
func (trace *httpAttemptTrace) finish(status int, bytes int64, err error) {
	trace.mu.Lock()
	events := strings.Join(trace.events, "; ")
	trace.mu.Unlock()
	activeDuration := time.Since(trace.started).Truncate(time.Millisecond)
	message := fmt.Sprintf("http run_id=%q pid=%d phase=%s attempt=%d method=%s path=%q status=%d bytes=%d active_duration=%s stages=[%s]",
		trace.runID, syscall.Getpid(), trace.phase, trace.id, trace.method, trace.path, status, bytes, activeDuration, events)
	if trace.bootOK {
		bootDuration := boottimeSinceBoot() - trace.bootStart
		if bootDuration >= 0 {
			suspendedGap := bootDuration - activeDuration
			if suspendedGap < 0 {
				suspendedGap = 0
			}
			message += fmt.Sprintf(" boottime_duration=%s suspended_gap=%s",
				bootDuration.Truncate(time.Millisecond), suspendedGap.Truncate(time.Millisecond))
		}
	}
	if err != nil {
		log.Printf("%s error=%q network={%s}", message, readeckErrorSummary(err), networkSnapshot())
	} else {
		debugf(trace.verbose, "%s", message)
	}
}

// boottimeSinceBoot returns a suspend-aware clock value, or -1 if unavailable.
func boottimeSinceBoot() time.Duration {
	var now unix.Timespec
	if err := unix.ClockGettime(unix.CLOCK_BOOTTIME, &now); err != nil {
		return -1
	}
	return time.Duration(now.Sec)*time.Second + time.Duration(now.Nsec)
}

// networkSnapshot returns a bounded summary of the active interface, default route, and DNS servers.
func networkSnapshot() string {
	interfaceName := os.Getenv("INTERFACE")
	if interfaceName == "" {
		interfaceName = "wlan0"
	}

	var fields []string
	iface, err := net.InterfaceByName(interfaceName)
	if err != nil {
		fields = append(fields, fmt.Sprintf("interface=%s error=%v", interfaceName, err))
	} else {
		fields = append(fields, fmt.Sprintf("interface=%s flags=%s mtu=%d", iface.Name, iface.Flags, iface.MTU))
		addresses, err := iface.Addrs()
		if err != nil {
			fields = append(fields, fmt.Sprintf("addresses_error=%v", err))
		} else {
			fields = append(fields, fmt.Sprintf("addresses=%v", addresses))
		}
	}

	if data, err := os.ReadFile("/proc/net/route"); err != nil {
		fields = append(fields, fmt.Sprintf("route_error=%v", err))
	} else {
		foundDefaultRoute := false
		for _, line := range strings.Split(string(data), "\n") {
			columns := strings.Fields(line)
			if len(columns) >= 4 && columns[1] == "00000000" {
				fields = append(fields, fmt.Sprintf("default_route=dev:%s gateway_hex:%s flags:%s", columns[0], columns[2], columns[3]))
				foundDefaultRoute = true
				break
			}
		}
		if !foundDefaultRoute {
			fields = append(fields, "default_route=missing")
		}
	}

	if data, err := os.ReadFile("/etc/resolv.conf"); err != nil {
		fields = append(fields, fmt.Sprintf("resolver_error=%v", err))
	} else {
		var nameservers []string
		for _, line := range strings.Split(string(data), "\n") {
			columns := strings.Fields(line)
			if len(columns) >= 2 && columns[0] == "nameserver" {
				nameservers = append(nameservers, columns[1])
			}
		}
		fields = append(fields, fmt.Sprintf("nameservers=%v", nameservers))
	}
	return strings.Join(fields, " ")
}
