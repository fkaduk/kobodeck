# Kobodeck diagnostic logging plan

## Goal

Capture enough sanitized client-side and server-side evidence to distinguish
Kobo suspend/resume, Wi-Fi/DHCP/DNS loss, a stale reused HTTP connection, a
server/proxy reset, and a response-body interruption. Do not log credentials,
request headers, or article content.

## Implementation tasks

- [x] Give each sync invocation a run ID and log its PID, start/end timestamps,
  and phase transitions (`startup`, `list`, `download`, `reconcile`, `rescan`).
- [x] For each HTTP attempt, log method, sanitized URL path, bookmark ID where
  relevant, attempt number, start/end timestamps, status, duration, and a
  classified error. Never include the Authorization header or full article URL
  if it can expose private query data.
- [x] Add Go `net/http/httptrace` instrumentation for DNS start/result, TCP
  connect, TLS handshake, request write, first response byte, and connection
  acquisition. Include whether a connection was reused and its idle duration.
- [x] Log response-body read completion/failure and bytes consumed separately
  from response-header status; downloads can fail after headers arrive.
- [x] On transport failures, record a compact Kobo network snapshot: interface
  state, interface addresses, default route, and nameserver configuration.
  Keep the snapshot bounded and avoid unrelated system data.
- [x] Add suspend-aware timing alongside wall-clock timestamps, so time asleep
  can be distinguished from an active slow request. Prefer CLOCK_BOOTTIME
  compared with Go's monotonic elapsed time, and handle unsupported clocks
  without failing a sync.
- [x] Log lock acquisition/release and the current sync phase. When another
  invocation loses the lock, include enough owner information to correlate it
  with the existing run without exposing unrelated process details.
- [x] Add tests for trace event/error classification, response-body failures,
  and safe URL/header redaction. Avoid tests that require live network access.
- [ ] Confirm one real verbose run logs both success and failure paths without
  credentials, then correlate a failure with Readeck/reverse-proxy logs.

The host-side HTTP tracing, failure snapshots, lock-owner records, and simulated
transport tests are implemented. The final check needs a physical Kobo run and
matching Readeck/reverse-proxy logs for an actual failure.

## Acceptance criteria

- A DNS startup failure is identifiable as a DNS/readiness failure rather than
  an HTTP/TLS failure.
- A TCP reset shows whether the request used a fresh or reused connection and
  which request phase failed.
- A long timestamp gap can be distinguished as device sleep versus an active
  long-running request.
- Logs can be safely shared for diagnosis without exposing API tokens or
  article contents.
