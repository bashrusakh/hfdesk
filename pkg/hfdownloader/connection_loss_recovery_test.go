// Copyright 2026
// SPDX-License-Identifier: Apache-2.0

package hfdownloader

import (
	"bytes"
	"context"
	"crypto/sha256"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// partRequest records one range request served for a part. The connection-loss
// tests need the requested start (the resume offset) and the client's remote
// address, because a changed address proves the retry used a fresh connection.
type partRequest struct {
	start      int64
	remoteAddr string
}

// connectionLossFixture is the mutable state shared by the connection-loss
// test servers and the test body. Every field is reached through a
// mutex-protected method so the HTTP handler goroutines and the test goroutine
// never race.
type connectionLossFixture struct {
	*httptest.Server
	mu       sync.Mutex
	requests map[int][]partRequest
	firstErr atomic.Pointer[string]
}

func newConnectionLossFixture() *connectionLossFixture {
	return &connectionLossFixture{requests: make(map[int][]partRequest)}
}

// recordRequest appends one served range request and returns this part's
// request count including the current one.
func (f *connectionLossFixture) recordRequest(part int, start int64, remoteAddr string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.requests[part] = append(f.requests[part], partRequest{start: start, remoteAddr: remoteAddr})
	return len(f.requests[part])
}

// requestsFor returns a snapshot of a part's served range requests.
func (f *connectionLossFixture) requestsFor(part int) []partRequest {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]partRequest(nil), f.requests[part]...)
}

// err returns the first handler-side error recorded by the fixture.
func (f *connectionLossFixture) err() string {
	if p := f.firstErr.Load(); p != nil {
		return *p
	}
	return ""
}

// recordErr records the first handler-side error. HTTP handlers must not call
// t.Fatal/t.Errorf from their goroutines, so setup failures are surfaced from
// the test body after the download returns.
func (f *connectionLossFixture) recordErr(format string, args ...interface{}) {
	msg := fmt.Sprintf(format, args...)
	f.firstErr.CompareAndSwap(nil, &msg)
}

// parseRequestedRange extracts the inclusive byte interval from a Range
// header. It rejects a malformed or inverted interval.
func parseRequestedRange(v string) (start, end int64, ok bool) {
	if _, err := fmt.Sscanf(v, "bytes=%d-%d", &start, &end); err != nil || start < 0 || end < start {
		return 0, 0, false
	}
	return start, end, true
}

// partIndexFor maps an absolute range start to the fixture's part number.
func partIndexFor(start, chunk int64, nParts int) int {
	part := int(start / chunk)
	if part < 0 {
		part = 0
	}
	if part >= nParts {
		part = nParts - 1
	}
	return part
}

// testPayload builds a deterministic payload and its SHA-256 hex digest.
func testPayload(size int) ([]byte, string) {
	full := make([]byte, size)
	for i := range full {
		full[i] = byte(i % 256)
	}
	return full, fmt.Sprintf("%x", sha256.Sum256(full))
}

// connectionLossServer deterministically simulates a connection-level failure
// mid-range using an HTTP/1.1 connection hijack. The first range request for
// each part is hijacked after only a short prefix is written, then the
// underlying connection is closed. Subsequent requests for the same part are
// served normally from the requested offset. This exercises resume-from-prefix
// without relying on transport-layer timeouts.
func connectionLossServer(t *testing.T, full []byte, nParts, prefixLen int) *connectionLossFixture {
	t.Helper()
	chunk := int64(len(full) / nParts)
	f := newConnectionLossFixture()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodHead {
			w.Header().Set("Accept-Ranges", "bytes")
			w.Header().Set("Content-Length", strconv.Itoa(len(full)))
			return
		}

		rng := r.Header.Get("Range")
		if rng == "" {
			w.Header().Set("Content-Length", strconv.Itoa(len(full)))
			w.Write(full)
			return
		}

		start, end, ok := parseRequestedRange(rng)
		if !ok || end >= int64(len(full)) {
			f.recordErr("invalid range %q for %d bytes", rng, len(full))
			http.Error(w, "bad range", http.StatusBadRequest)
			return
		}

		part := partIndexFor(start, chunk, nParts)
		if f.recordRequest(part, start, r.RemoteAddr) > 1 {
			content := full[start : end+1]
			w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end, len(full)))
			w.Header().Set("Content-Length", strconv.Itoa(len(content)))
			w.WriteHeader(http.StatusPartialContent)
			w.Write(content)
			return
		}

		// First request for this part: hijack the connection and send a
		// short prefix, then close the connection abruptly.
		hj, ok := w.(http.Hijacker)
		if !ok {
			f.recordErr("ResponseWriter does not support Hijack")
			http.Error(w, "hijack not supported", http.StatusInternalServerError)
			return
		}
		conn, bw, err := hj.Hijack()
		if err != nil {
			f.recordErr("Hijack failed: %v", err)
			http.Error(w, "hijack failed", http.StatusInternalServerError)
			return
		}
		defer conn.Close()

		send := int64(prefixLen)
		want := end - start + 1
		if send > want {
			send = want
		}

		fmt.Fprintf(bw, "HTTP/1.1 206 Partial Content\r\n")
		fmt.Fprintf(bw, "Content-Range: bytes %d-%d/%d\r\n", start, end, len(full))
		fmt.Fprintf(bw, "Content-Length: %d\r\n", want)
		fmt.Fprintf(bw, "Connection: close\r\n\r\n")
		bw.Write(full[start : start+send])
		bw.Flush()
	}))
	f.Server = srv
	t.Cleanup(srv.Close)
	return f
}

// staleHTTP2Server serves HTTP/2 and leaves the first range request for each
// part on an open connection that delivers a short prefix and then nothing.
// The server never closes that stream; only the client's stall watchdog can
// abort it, exactly like a VPN or route change that leaves a pooled HTTP/2
// connection alive but unusable. Later requests serve the requested suffix
// normally.
func staleHTTP2Server(t *testing.T, full []byte, nParts, prefixLen int) *connectionLossFixture {
	t.Helper()
	chunk := int64(len(full) / nParts)
	f := newConnectionLossFixture()
	// stop releases handlers that are still waiting when the test ends, so
	// srv.Close cannot hang on an abandoned stream.
	stop := make(chan struct{})

	// Every part's first range request must reach the server before any prefix
	// is written. Without this barrier a retry from one part can run while a
	// sibling's stalled stream is still open, so CloseIdleConnections would not
	// yet close the shared connection and the fresh-connection assertion could
	// flake under load.
	firstArrivals := make(chan struct{}, nParts)
	allFirstArrived := make(chan struct{})
	go func() {
		for i := 0; i < nParts; i++ {
			select {
			case <-firstArrivals:
			case <-stop:
				return
			}
		}
		close(allFirstArrived)
	}()

	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.ProtoMajor != 2 {
			f.recordErr("request used %s, want HTTP/2", r.Proto)
		}
		if r.Method == http.MethodHead {
			w.Header().Set("Accept-Ranges", "bytes")
			w.Header().Set("Content-Length", strconv.Itoa(len(full)))
			return
		}

		rng := r.Header.Get("Range")
		if rng == "" {
			w.Header().Set("Content-Length", strconv.Itoa(len(full)))
			w.Write(full)
			return
		}

		start, end, ok := parseRequestedRange(rng)
		if !ok || end >= int64(len(full)) {
			f.recordErr("invalid range %q for %d bytes", rng, len(full))
			http.Error(w, "bad range", http.StatusBadRequest)
			return
		}

		part := partIndexFor(start, chunk, nParts)
		if f.recordRequest(part, start, r.RemoteAddr) > 1 {
			content := full[start : end+1]
			w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end, len(full)))
			w.Header().Set("Content-Length", strconv.Itoa(len(content)))
			w.WriteHeader(http.StatusPartialContent)
			w.Write(content)
			return
		}

		// First request for this part: hold it until every sibling's first
		// request has arrived, so all stall timers start from the same barrier
		// release and no retry can race an un-aborted sibling stream.
		select {
		case firstArrivals <- struct{}{}:
		case <-r.Context().Done():
			return
		case <-stop:
			return
		}
		select {
		case <-allFirstArrived:
		case <-r.Context().Done():
			return
		case <-stop:
			return
		}

		// A stale HTTP/2 connection stays open but delivers only the prefix.
		// The full Content-Length is declared so the client must abort on its
		// stall timeout instead of seeing EOF.
		want := end - start + 1
		send := int64(prefixLen)
		if send > want {
			send = want
		}
		w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end, len(full)))
		w.Header().Set("Content-Length", strconv.FormatInt(want, 10))
		w.WriteHeader(http.StatusPartialContent)
		if _, err := w.Write(full[start : start+send]); err != nil {
			f.recordErr("write stale prefix: %v", err)
			return
		}
		flusher, ok := w.(http.Flusher)
		if !ok {
			f.recordErr("HTTP/2 ResponseWriter does not support Flush")
			return
		}
		flusher.Flush()
		select {
		case <-r.Context().Done():
		case <-stop:
		}
	}))
	srv.EnableHTTP2 = true
	srv.StartTLS()
	f.Server = srv
	t.Cleanup(func() {
		close(stop)
		srv.Close()
	})
	return f
}

// slowChunkServer streams a known file as tiny chunks with a flush and a short
// sleep between them. It is used to prove that a transfer whose total duration
// exceeds the stall timeout is not classified as stalled as long as bytes keep
// arriving. The returned counter records how many range requests were served.
func slowChunkServer(t *testing.T, full []byte, chunkSize int, sleep time.Duration) (*httptest.Server, *atomic.Int64) {
	t.Helper()
	var rangeRequests atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodHead {
			w.Header().Set("Accept-Ranges", "bytes")
			w.Header().Set("Content-Length", strconv.Itoa(len(full)))
			return
		}

		flush := func() {
			if f, ok := w.(http.Flusher); ok {
				f.Flush()
			}
		}

		rng := r.Header.Get("Range")
		if rng != "" {
			rangeRequests.Add(1)
			var start, end int64
			fmt.Sscanf(rng, "bytes=%d-%d", &start, &end)
			w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end, len(full)))
			w.WriteHeader(http.StatusPartialContent)
			for i := start; i <= end; {
				n := int64(chunkSize)
				if i+n > end+1 {
					n = end + 1 - i
				}
				w.Write(full[i : i+n])
				flush()
				i += n
				if i <= end {
					time.Sleep(sleep)
				}
			}
			return
		}

		w.Header().Set("Content-Length", strconv.Itoa(len(full)))
		w.WriteHeader(http.StatusOK)
		for i := 0; i < len(full); {
			n := chunkSize
			if i+n > len(full) {
				n = len(full) - i
			}
			w.Write(full[i : i+n])
			flush()
			i += n
			if i < len(full) {
				time.Sleep(sleep)
			}
		}
	}))
	t.Cleanup(srv.Close)
	return srv, &rangeRequests
}

// retryLogForPart returns the first "download retry" log line for a part.
func retryLogForPart(t *testing.T, logs string, part int) string {
	t.Helper()
	marker := fmt.Sprintf(" part=%d ", part)
	for _, line := range strings.Split(logs, "\n") {
		if strings.Contains(line, "download retry") && strings.Contains(line, marker) {
			return line
		}
	}
	t.Fatalf("no retry log for part %d in:\n%s", part, logs)
	return ""
}

// TestDownloadMultipart_RouteChangeRecoversAndVerifies checks that the
// downloader can recover from an abrupt HTTP/1.1 connection closure mid-range
// by resuming each part from the exact prefix it already received, and that the
// final SHA-256 verification runs before publication.
func TestDownloadMultipart_RouteChangeRecoversAndVerifies(t *testing.T) {
	const (
		total     = 4096
		nParts    = 4
		prefixLen = 128
	)

	full, hash := testPayload(total)
	srv := connectionLossServer(t, full, nParts, prefixLen)
	dst := filepath.Join(t.TempDir(), "route-change.bin")

	it := PlanItem{
		RelativePath: "route-change.bin",
		URL:          srv.URL + "/route-change.bin",
		Size:         total,
		AcceptRanges: true,
		LFS:          true,
		SHA256:       hash,
	}
	cfg := Settings{
		Concurrency:    nParts,
		Retries:        5,
		BackoffInitial: "1ms",
		BackoffMax:     "5ms",
		StallTimeout:   "1s",
		Verify:         "sha256",
	}

	start := time.Now()
	verified, err := downloadMultipart(context.Background(), srv.Client(), "", Job{Repo: "o/r"}, cfg, it, dst, withTestDomain(t, dst, multipartOpts{}), func(ProgressEvent) {})
	elapsed := time.Since(start)
	if err != nil {
		t.Fatalf("downloadMultipart: %v", err)
	}
	if handlerErr := srv.err(); handlerErr != "" {
		t.Fatalf("connection-loss server handler error: %s", handlerErr)
	}
	if !verified {
		t.Errorf("expected SHA-256 pre-publication verification to run")
	}

	got, err := os.ReadFile(dst)
	if err != nil {
		t.Fatalf("read dst: %v", err)
	}
	if !bytes.Equal(got, full) {
		t.Errorf("assembled content mismatch")
	}

	chunk := int64(total / nParts)
	for part := 0; part < nParts; part++ {
		reqs := srv.requestsFor(part)
		if len(reqs) != 2 {
			t.Errorf("part %d: got %d requests, want exactly 2 (prefix attempt + resume): %+v", part, len(reqs), reqs)
			continue
		}
		wantFirst := int64(part) * chunk
		if reqs[0].start != wantFirst {
			t.Errorf("part %d first request start = %d, want %d", part, reqs[0].start, wantFirst)
		}
		wantResume := wantFirst + int64(prefixLen)
		if reqs[1].start != wantResume {
			t.Errorf("part %d resume request start = %d, want exactly %d", part, reqs[1].start, wantResume)
		}
	}

	if elapsed > 5*time.Second {
		t.Errorf("download took %v; expected prompt completion after the connection loss", elapsed)
	}
}

// TestDownloadMultipart_StaleHTTP2ConnectionRetriesOnFreshConnection is the
// deterministic acceptance test for the stale HTTP/2 case: the first range
// request for each part stalls after a short prefix, the watchdog aborts it,
// and the retry must resume at the durable prefix on a new connection rather
// than reusing the still-pooled HTTP/2 connection.
func TestDownloadMultipart_StaleHTTP2ConnectionRetriesOnFreshConnection(t *testing.T) {
	const (
		total     = 4096
		nParts    = 4
		prefixLen = 128
	)

	full, hash := testPayload(total)
	srv := staleHTTP2Server(t, full, nParts, prefixLen)
	dst := filepath.Join(t.TempDir(), "stale-http2.bin")
	captured := installRawLogger(t)

	it := PlanItem{
		RelativePath: "stale-http2.bin",
		URL:          srv.URL + "/stale-http2.bin",
		Size:         total,
		AcceptRanges: true,
		LFS:          true,
		SHA256:       hash,
	}
	cfg := Settings{
		Concurrency:    nParts,
		Retries:        5,
		BackoffInitial: "50ms",
		BackoffMax:     "100ms",
		StallTimeout:   "100ms",
		Verify:         "sha256",
	}

	start := time.Now()
	verified, err := downloadMultipart(context.Background(), srv.Client(), "", Job{Repo: "o/r"}, cfg, it, dst, withTestDomain(t, dst, multipartOpts{}), func(ProgressEvent) {})
	elapsed := time.Since(start)
	if err != nil {
		t.Fatalf("downloadMultipart: %v", err)
	}
	if handlerErr := srv.err(); handlerErr != "" {
		t.Fatalf("HTTP/2 test server handler error: %s", handlerErr)
	}
	if !verified {
		t.Errorf("expected SHA-256 pre-publication verification to run")
	}

	got, err := os.ReadFile(dst)
	if err != nil {
		t.Fatalf("read dst: %v", err)
	}
	if !bytes.Equal(got, full) {
		t.Errorf("assembled content mismatch")
	}

	chunk := int64(total / nParts)
	for part := 0; part < nParts; part++ {
		reqs := srv.requestsFor(part)
		if len(reqs) != 2 {
			t.Errorf("part %d: got %d requests, want exactly 2 (stalled attempt + resume): %+v", part, len(reqs), reqs)
			continue
		}
		wantFirst := int64(part) * chunk
		if reqs[0].start != wantFirst {
			t.Errorf("part %d first request start = %d, want %d", part, reqs[0].start, wantFirst)
		}
		wantResume := wantFirst + int64(prefixLen)
		if reqs[1].start != wantResume {
			t.Errorf("part %d resume request start = %d, want exactly %d (committed bytes must not be re-downloaded)", part, reqs[1].start, wantResume)
		}
		if reqs[1].remoteAddr == reqs[0].remoteAddr {
			t.Errorf("part %d retry reused the stalled connection %q; want a fresh connection", part, reqs[0].remoteAddr)
		}
	}

	logs := captured.String()
	line := retryLogForPart(t, logs, 0)
	if !strings.Contains(line, "failure=stall") {
		t.Errorf("part 0 retry log does not name the stall failure: %s", line)
	}
	if !strings.Contains(line, "offset=128") {
		t.Errorf("part 0 retry log does not name the exact resumed offset 128: %s", line)
	}

	if elapsed > 5*time.Second {
		t.Errorf("download took %v; expected prompt recovery from the stale HTTP/2 connection", elapsed)
	}
}

// TestDownloadMultipart_SlowButProgressingNotStalled verifies that a transfer
// whose total duration exceeds the stall timeout still succeeds without a
// retry when every read returns bytes faster than the stall timeout.
func TestDownloadMultipart_SlowButProgressingNotStalled(t *testing.T) {
	const (
		total     = 800
		nParts    = 2
		chunkSize = 10
	)
	stall := 500 * time.Millisecond
	chunkGap := 20 * time.Millisecond

	full, _ := testPayload(total)
	srv, rangeRequests := slowChunkServer(t, full, chunkSize, chunkGap)
	dst := filepath.Join(t.TempDir(), "slow.bin")

	it := PlanItem{
		RelativePath: "slow.bin",
		URL:          srv.URL + "/slow.bin",
		Size:         total,
		AcceptRanges: true,
	}
	cfg := Settings{
		Concurrency:    nParts,
		Retries:        2,
		BackoffInitial: "1ms",
		BackoffMax:     "2ms",
		StallTimeout:   stall.String(),
		Verify:         "size",
	}

	start := time.Now()
	_, err := downloadMultipart(context.Background(), srv.Client(), "", Job{Repo: "o/r"}, cfg, it, dst, withTestDomain(t, dst, multipartOpts{}), func(ProgressEvent) {})
	elapsed := time.Since(start)
	if err != nil {
		t.Fatalf("downloadMultipart: %v", err)
	}

	got, err := os.ReadFile(dst)
	if err != nil {
		t.Fatalf("read dst: %v", err)
	}
	if !bytes.Equal(got, full) {
		t.Errorf("assembled content mismatch")
	}

	// The total transfer must outlast the stall timeout while every gap
	// between delivered chunks stayed far below it.
	if elapsed <= stall {
		t.Fatalf("download took %v, want longer than the %v stall timeout; the test did not exercise the no-stall property", elapsed, stall)
	}
	if elapsed <= 750*time.Millisecond {
		t.Fatalf("download took %v, want more than 750ms so the transfer clearly outlasts the %v stall timeout", elapsed, stall)
	}
	if got := rangeRequests.Load(); got != nParts {
		t.Errorf("range requests = %d, want %d; a stall retry re-requested a part despite steady progress", got, nParts)
	}
}

// TestDownloadMultipart_RetryLogIncludesOffsetAndFailure verifies that the
// retry log emitted during connection-loss recovery names the failure kind and
// the exact resumed byte offset.
func TestDownloadMultipart_RetryLogIncludesOffsetAndFailure(t *testing.T) {
	const (
		total     = 4096
		nParts    = 4
		prefixLen = 128
	)

	full, hash := testPayload(total)
	srv := connectionLossServer(t, full, nParts, prefixLen)
	dst := filepath.Join(t.TempDir(), "log-offset.bin")
	captured := installRawLogger(t)

	it := PlanItem{
		RelativePath: "log-offset.bin",
		URL:          srv.URL + "/log-offset.bin",
		Size:         total,
		AcceptRanges: true,
		LFS:          true,
		SHA256:       hash,
	}
	cfg := Settings{
		Concurrency:    nParts,
		Retries:        5,
		BackoffInitial: "1ms",
		BackoffMax:     "5ms",
		StallTimeout:   "1s",
		Verify:         "sha256",
	}

	_, err := downloadMultipart(context.Background(), srv.Client(), "", Job{Repo: "o/r"}, cfg, it, dst, withTestDomain(t, dst, multipartOpts{}), func(ProgressEvent) {})
	if err != nil {
		t.Fatalf("downloadMultipart: %v", err)
	}
	if handlerErr := srv.err(); handlerErr != "" {
		t.Fatalf("connection-loss server handler error: %s", handlerErr)
	}

	logs := captured.String()
	line := retryLogForPart(t, logs, 0)
	if !strings.Contains(line, "failure=connection") {
		t.Errorf("part 0 retry log does not name the connection failure: %s", line)
	}
	if !strings.Contains(line, "offset=128") {
		t.Errorf("part 0 retry log does not name the exact resumed offset 128: %s", line)
	}
}
