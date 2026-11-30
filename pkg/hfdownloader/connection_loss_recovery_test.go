// Copyright 2026
// SPDX-License-Identifier: Apache-2.0

package hfdownloader

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// recordedRequest is one request observed by a connection-loss fixture. start
// is the requested Range start (0 when no Range was sent), and remoteAddr
// identifies the client connection so a changed address proves a fresh one.
type recordedRequest struct {
	start       int64
	rangeHeader string
	remoteAddr  string
	at          time.Time
}

// connectionLossFixture records the requests of the connection-loss test
// servers. Every field is reached through a mutex-protected method so the HTTP
// handler goroutines and the test goroutine never race.
type connectionLossFixture struct {
	*httptest.Server
	mu       sync.Mutex
	requests map[string][]recordedRequest
	prefixAt map[string]time.Time
	firstErr atomic.Pointer[string]
}

func newConnectionLossFixture() *connectionLossFixture {
	return &connectionLossFixture{
		requests: make(map[string][]recordedRequest),
		prefixAt: make(map[string]time.Time),
	}
}

// record appends one served request under key and returns the request count
// including the current one.
func (f *connectionLossFixture) record(key string, r *http.Request) int {
	req := recordedRequest{
		rangeHeader: r.Header.Get("Range"),
		remoteAddr:  r.RemoteAddr,
		at:          time.Now(),
	}
	if req.rangeHeader != "" {
		if start, _, ok := parseRequestedRange(req.rangeHeader); ok {
			req.start = start
		}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.requests[key] = append(f.requests[key], req)
	return len(f.requests[key])
}

// requestsFor returns a snapshot of the requests recorded under key.
func (f *connectionLossFixture) requestsFor(key string) []recordedRequest {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]recordedRequest(nil), f.requests[key]...)
}

// recordFirstPrefix records when a first-attempt prefix was flushed.
func (f *connectionLossFixture) recordFirstPrefix(key string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, ok := f.prefixAt[key]; !ok {
		f.prefixAt[key] = time.Now()
	}
}

// firstPrefixAt returns when key's first-attempt prefix was flushed.
func (f *connectionLossFixture) firstPrefixAt(key string) time.Time {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.prefixAt[key]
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

func partKey(part int) string {
	return "part:" + strconv.Itoa(part)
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

// requestedInterval resolves the request's interval: its Range when present,
// otherwise the whole payload. A malformed or out-of-bounds range is recorded
// and answered with 400.
func requestedInterval(f *connectionLossFixture, w http.ResponseWriter, r *http.Request, full []byte) (start, end int64, hasRange, ok bool) {
	rng := r.Header.Get("Range")
	if rng == "" {
		return 0, int64(len(full)) - 1, false, true
	}
	start, end, ok = parseRequestedRange(rng)
	if !ok || end >= int64(len(full)) {
		f.recordErr("invalid range %q for %d bytes", rng, len(full))
		http.Error(w, "bad range", http.StatusBadRequest)
		return 0, 0, true, false
	}
	return start, end, true, true
}

// serveRequested serves the requested interval: the whole payload for a
// rangeless request, otherwise a validated partial response.
func serveRequested(w http.ResponseWriter, full []byte, start, end int64, hasRange bool) {
	if !hasRange {
		w.Header().Set("Content-Length", strconv.Itoa(len(full)))
		_, _ = w.Write(full)
		return
	}
	content := full[start : end+1]
	w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end, len(full)))
	w.Header().Set("Content-Length", strconv.Itoa(len(content)))
	w.WriteHeader(http.StatusPartialContent)
	_, _ = w.Write(content)
}

// writeStallResponse declares the requested length, delivers only a prefix and
// then withholds the rest until the client cancels the attempt or the test
// ends. The body is never closed: the client must abort it on its stall
// watchdog, which is what leaves the connection looking usable.
func writeStallResponse(f *connectionLossFixture, w http.ResponseWriter, r *http.Request, key string, full []byte, start, end, prefixLen int64, hasRange bool, stop <-chan struct{}) {
	want := end - start + 1
	if hasRange {
		w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end, len(full)))
	}
	w.Header().Set("Content-Length", strconv.FormatInt(want, 10))
	if hasRange {
		w.WriteHeader(http.StatusPartialContent)
	} else {
		w.WriteHeader(http.StatusOK)
	}
	send := prefixLen
	if send > want {
		send = want
	}
	if _, err := w.Write(full[start : start+send]); err != nil {
		f.recordErr("write stalled prefix: %v", err)
		return
	}
	flusher, ok := w.(http.Flusher)
	if !ok {
		f.recordErr("ResponseWriter does not support Flush")
		return
	}
	flusher.Flush()
	f.recordFirstPrefix(key)
	select {
	case <-r.Context().Done():
	case <-stop:
	}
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
			_, _ = w.Write(full)
			return
		}

		start, end, ok := parseRequestedRange(rng)
		if !ok || end >= int64(len(full)) {
			f.recordErr("invalid range %q for %d bytes", rng, len(full))
			http.Error(w, "bad range", http.StatusBadRequest)
			return
		}

		part := partIndexFor(start, chunk, nParts)
		if f.record(partKey(part), r) > 1 {
			serveRequested(w, full, start, end, true)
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
		_, _ = bw.Write(full[start : start+send])
		_ = bw.Flush()
	}))
	f.Server = srv
	t.Cleanup(srv.Close)
	return f
}

// staleHTTP2Server serves HTTP/2 and leaves the first range request for each
// part on a connection that delivers a short prefix and then nothing. The
// server never closes that stream; only the client's stall watchdog can abort
// it. A delayedPart's first prefix is withheld for delay, which keeps that
// sibling stream active while another part's retry starts. Later requests
// serve the requested suffix normally.
func staleHTTP2Server(t *testing.T, full []byte, nParts, prefixLen, delayedPart int, delay time.Duration) *connectionLossFixture {
	t.Helper()
	chunk := int64(len(full) / nParts)
	f := newConnectionLossFixture()
	stop := make(chan struct{})

	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.ProtoMajor != 2 {
			f.recordErr("request used %s, want HTTP/2", r.Proto)
		}
		if r.Method == http.MethodHead {
			w.Header().Set("Accept-Ranges", "bytes")
			w.Header().Set("Content-Length", strconv.Itoa(len(full)))
			return
		}

		start, end, hasRange, ok := requestedInterval(f, w, r, full)
		if !ok {
			return
		}
		if !hasRange {
			f.recordErr("range request without a Range header")
			http.Error(w, "range required", http.StatusBadRequest)
			return
		}

		part := partIndexFor(start, chunk, nParts)
		key := partKey(part)
		if f.record(key, r) > 1 {
			serveRequested(w, full, start, end, true)
			return
		}

		if part == delayedPart && delay > 0 {
			select {
			case <-time.After(delay):
			case <-r.Context().Done():
				return
			case <-stop:
				return
			}
		}
		writeStallResponse(f, w, r, key, full, start, end, int64(prefixLen), true, stop)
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

// singleStallServer serves one file. Its first request receives a declared
// length, a flushed prefix and then silence; the retry is served normally.
func singleStallServer(t *testing.T, full []byte, prefixLen int) *connectionLossFixture {
	t.Helper()
	f := newConnectionLossFixture()
	stop := make(chan struct{})

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start, end, hasRange, ok := requestedInterval(f, w, r, full)
		if !ok {
			return
		}
		if f.record("file", r) > 1 {
			serveRequested(w, full, start, end, hasRange)
			return
		}
		writeStallResponse(f, w, r, "file", full, start, end, int64(prefixLen), hasRange, stop)
	}))
	f.Server = srv
	t.Cleanup(func() {
		close(stop)
		srv.Close()
	})
	return f
}

// redirectFreshConnectionServer serves the production /resolve/ shape over
// HTTP/2: /resolve/... redirects to /content/file.bin, whose first body
// attempt stalls after a prefix. /hold is a background stream that stays open
// so the shared client's connection is never idle during the test.
func redirectFreshConnectionServer(t *testing.T, full []byte, prefixLen int) (*connectionLossFixture, *http.Client) {
	t.Helper()
	f := newConnectionLossFixture()
	stop := make(chan struct{})

	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.ProtoMajor != 2 {
			f.recordErr("request used %s, want HTTP/2", r.Proto)
		}
		switch {
		case r.URL.Path == "/hold":
			f.record("hold", r)
			w.WriteHeader(http.StatusOK)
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
		case strings.Contains(r.URL.Path, "/resolve/"):
			f.record("resolve", r)
			http.Redirect(w, r, "/content/file.bin", http.StatusFound)
		case r.URL.Path == "/content/file.bin":
			start, end, hasRange, ok := requestedInterval(f, w, r, full)
			if !ok {
				return
			}
			if f.record("content", r) > 1 {
				serveRequested(w, full, start, end, hasRange)
				return
			}
			writeStallResponse(f, w, r, "content", full, start, end, int64(prefixLen), hasRange, stop)
		default:
			http.NotFound(w, r)
		}
	}))
	srv.EnableHTTP2 = true
	srv.StartTLS()
	f.Server = srv
	t.Cleanup(func() {
		close(stop)
		srv.Close()
	})
	return f, srv.Client()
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

// retryLogLine returns the first "download retry" log line containing marker.
func retryLogLine(t *testing.T, logs, marker string) string {
	t.Helper()
	for _, line := range strings.Split(logs, "\n") {
		if strings.Contains(line, "download retry") && strings.Contains(line, marker) {
			return line
		}
	}
	t.Fatalf("no retry log matching %q in:\n%s", marker, logs)
	return ""
}

// retryLogForPart returns the first retry log line for a multipart part.
func retryLogForPart(t *testing.T, logs string, part int) string {
	t.Helper()
	return retryLogLine(t, logs, fmt.Sprintf(" part=%d ", part))
}

// assertDownloaded checks that dst holds exactly want.
func assertDownloaded(t *testing.T, dst string, want []byte) {
	t.Helper()
	got, err := os.ReadFile(dst)
	if err != nil {
		t.Fatalf("read %s: %v", dst, err)
	}
	if !bytes.Equal(got, want) {
		t.Errorf("downloaded content mismatch for %s", dst)
	}
}

// assertMultipartParts checks each part's two exchanges: the first request at
// the part start, the retry exactly at start+prefixLen, and optionally that the
// retry used a different connection.
func assertMultipartParts(t *testing.T, srv *connectionLossFixture, nParts int, chunk int64, prefixLen int, wantFresh bool) {
	t.Helper()
	for part := 0; part < nParts; part++ {
		reqs := srv.requestsFor(partKey(part))
		if len(reqs) != 2 {
			t.Errorf("part %d: got %d requests, want exactly 2 (failed attempt + resume): %+v", part, len(reqs), reqs)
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
		if wantFresh && reqs[1].remoteAddr == reqs[0].remoteAddr {
			t.Errorf("part %d retry reused the failed connection %q; want a fresh connection", part, reqs[0].remoteAddr)
		}
	}
}

// TestDownloadMultipart_RouteChangeRecoversAndVerifies checks that the
// downloader can recover from an abrupt HTTP/1.1 connection closure mid-range
// by resuming each part from the exact prefix it already received, that the
// retry log names the connection failure and durable offset, and that the final
// SHA-256 verification runs before publication.
func TestDownloadMultipart_RouteChangeRecoversAndVerifies(t *testing.T) {
	const (
		total     = 4096
		nParts    = 4
		prefixLen = 128
	)

	full, hash := testPayload(total)
	srv := connectionLossServer(t, full, nParts, prefixLen)
	dst := filepath.Join(t.TempDir(), "route-change.bin")
	captured := installRawLogger(t)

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

	assertDownloaded(t, dst, full)
	assertMultipartParts(t, srv, nParts, int64(total/nParts), prefixLen, false)

	line := retryLogForPart(t, captured.String(), 0)
	if !strings.Contains(line, "failure=connection") {
		t.Errorf("part 0 retry log does not name the connection failure: %s", line)
	}
	if !strings.Contains(line, "offset=128") {
		t.Errorf("part 0 retry log does not name the exact resumed offset 128: %s", line)
	}

	if elapsed > 5*time.Second {
		t.Errorf("download took %v; expected prompt completion after the connection loss", elapsed)
	}
}

// TestDownloadMultipart_StaleHTTP2RecoversOnFreshConnection is the acceptance
// test for the stale HTTP/2 case: a stalled range attempt is retried on a
// separate connection. The active-sibling case deliberately withholds one
// part's first prefix so that part's stream is still active while another
// part's retry starts; closing idle connections cannot satisfy this case
// because the suspect connection is not idle.
func TestDownloadMultipart_StaleHTTP2RecoversOnFreshConnection(t *testing.T) {
	cases := []struct {
		name        string
		delayedPart int
		delay       time.Duration
	}{
		{name: "zero-delay-all-parts-stall", delayedPart: -1},
		{name: "active-sibling", delayedPart: 2, delay: 300 * time.Millisecond},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			const (
				total     = 4096
				nParts    = 4
				prefixLen = 128
			)

			full, hash := testPayload(total)
			srv := staleHTTP2Server(t, full, nParts, prefixLen, tc.delayedPart, tc.delay)
			dst := filepath.Join(t.TempDir(), "stale-http2.bin")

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

			assertDownloaded(t, dst, full)
			assertMultipartParts(t, srv, nParts, int64(total/nParts), prefixLen, true)

			if tc.delayedPart >= 0 {
				prefixAt := srv.firstPrefixAt(partKey(tc.delayedPart))
				if prefixAt.IsZero() {
					t.Fatalf("delayed part %d never flushed its first prefix", tc.delayedPart)
				}
				overlapped := false
				for part := 0; part < nParts; part++ {
					if part == tc.delayedPart {
						continue
					}
					reqs := srv.requestsFor(partKey(part))
					if len(reqs) == 2 && reqs[1].at.Before(prefixAt) {
						overlapped = true
					}
				}
				if !overlapped {
					t.Errorf("no sibling retry arrived before delayed part %d's first prefix; the sibling stream was not active during a retry", tc.delayedPart)
				}
			}

			if elapsed > 5*time.Second {
				t.Errorf("download took %v; expected prompt recovery from the stale HTTP/2 connection", elapsed)
			}
		})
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

	assertDownloaded(t, dst, full)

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

// TestDownloadSingle_FreshConnectionThroughResolveRedirect proves that the
// single-path retry runs on a fresh client across the production /resolve/
// redirect chain: a background HTTP/2 stream keeps the shared connection
// active, the first content body stalls after a durable prefix, and both the
// retry's /resolve/ hop and its redirected content request arrive on a
// different connection and resume at the prefix.
func TestDownloadSingle_FreshConnectionThroughResolveRedirect(t *testing.T) {
	const (
		total     = 4096
		prefixLen = 64
	)

	full, hash := testPayload(total)
	srv, httpc := redirectFreshConnectionServer(t, full, prefixLen)
	dst := filepath.Join(t.TempDir(), "redirect.bin")

	// Hold an HTTP/2 stream open on the shared client: the suspect connection
	// is then not idle, so closing idle connections cannot be what gives the
	// retry a fresh one.
	holdResp, err := httpc.Get(srv.URL + "/hold")
	if err != nil {
		t.Fatalf("hold request: %v", err)
	}
	defer holdResp.Body.Close()
	if holdResp.ProtoMajor != 2 {
		t.Fatalf("hold response used HTTP/%d, want HTTP/2", holdResp.ProtoMajor)
	}
	holdReqs := srv.requestsFor("hold")
	if len(holdReqs) != 1 {
		t.Fatalf("hold requests = %d, want 1", len(holdReqs))
	}

	it := PlanItem{
		RelativePath: "redirect.bin",
		URL:          srv.URL + "/o/r/resolve/main/redirect.bin",
		Size:         total,
		AcceptRanges: true,
		LFS:          true,
		SHA256:       hash,
	}
	cfg := Settings{
		Retries:        5,
		BackoffInitial: "20ms",
		BackoffMax:     "50ms",
		StallTimeout:   "100ms",
		Verify:         "sha256",
	}

	verified, err := downloadSingle(context.Background(), httpc, "", Job{Repo: "o/r"}, cfg, it, dst,
		singleOpts{Commit: "abc123", CommitPinned: true}, func(ProgressEvent) {})
	if err != nil {
		t.Fatalf("downloadSingle: %v", err)
	}
	if handlerErr := srv.err(); handlerErr != "" {
		t.Fatalf("redirect server handler error: %s", handlerErr)
	}
	if !verified {
		t.Errorf("expected SHA-256 pre-publication verification to run")
	}

	assertDownloaded(t, dst, full)

	resolveReqs := srv.requestsFor("resolve")
	if len(resolveReqs) != 2 {
		t.Fatalf("resolve requests = %d, want 2 (redirect attempt + retry): %+v", len(resolveReqs), resolveReqs)
	}
	if resolveReqs[0].remoteAddr != holdReqs[0].remoteAddr {
		t.Errorf("first /resolve/ request used %q, hold stream used %q; the test did not keep the suspect connection active",
			resolveReqs[0].remoteAddr, holdReqs[0].remoteAddr)
	}
	if resolveReqs[1].remoteAddr == resolveReqs[0].remoteAddr {
		t.Errorf("retry /resolve/ reused the stalled connection %q; want a fresh connection", resolveReqs[0].remoteAddr)
	}

	contentReqs := srv.requestsFor("content")
	if len(contentReqs) != 2 {
		t.Fatalf("content requests = %d, want 2 (stalled attempt + retry): %+v", len(contentReqs), contentReqs)
	}
	if want := fmt.Sprintf("bytes=%d-%d", prefixLen, total-1); contentReqs[1].rangeHeader != want {
		t.Errorf("content retry Range = %q, want %q", contentReqs[1].rangeHeader, want)
	}
	if contentReqs[1].remoteAddr == contentReqs[0].remoteAddr {
		t.Errorf("redirected content retry reused the stalled connection %q; want a fresh connection", contentReqs[0].remoteAddr)
	}
}

// TestDownloadSingle_RetryLogAndRangeBySize covers the single-path retry
// offset: a pinned known-size transfer resumes with a Range at the durable
// prefix, while a pinned unknown-size transfer sends no Range and restarts at
// zero. Both the retry event and the retry log must report that next offset.
func TestDownloadSingle_RetryLogAndRangeBySize(t *testing.T) {
	const (
		total     = 512
		prefixLen = 64
	)

	cases := []struct {
		name       string
		size       int64
		verify     string
		wantRange  string
		wantOffset string
		wantFrom   int64
	}{
		{
			name:       "known-size-pinned-resumes",
			size:       total,
			verify:     "sha256",
			wantRange:  fmt.Sprintf("bytes=%d-%d", prefixLen, total-1),
			wantOffset: fmt.Sprintf("offset=%d ", prefixLen),
			wantFrom:   prefixLen,
		},
		{
			name:       "unknown-size-pinned-restarts-at-zero",
			size:       0,
			verify:     "size",
			wantRange:  "",
			wantOffset: "offset=0 ",
			wantFrom:   0,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			full, hash := testPayload(total)
			srv := singleStallServer(t, full, prefixLen)
			captured := installRawLogger(t)
			dst := filepath.Join(t.TempDir(), "single.bin")

			sha := ""
			if tc.size > 0 {
				sha = hash
			}
			it := PlanItem{
				RelativePath: "single.bin",
				URL:          srv.URL + "/single.bin",
				Size:         tc.size,
				AcceptRanges: true,
				LFS:          true,
				SHA256:       sha,
			}
			cfg := Settings{
				Retries:        3,
				BackoffInitial: "1ms",
				BackoffMax:     "5ms",
				StallTimeout:   "100ms",
				Verify:         tc.verify,
			}

			var retryMsg atomic.Pointer[string]
			verified, err := downloadSingle(context.Background(), srv.Client(), "", Job{Repo: "o/r"}, cfg, it, dst,
				singleOpts{Commit: "pinned-commit", CommitPinned: true}, func(ev ProgressEvent) {
					if ev.Event == "retry" {
						msg := ev.Message
						retryMsg.Store(&msg)
					}
				})
			if err != nil {
				t.Fatalf("downloadSingle: %v", err)
			}
			if handlerErr := srv.err(); handlerErr != "" {
				t.Fatalf("single-path test server handler error: %s", handlerErr)
			}
			if tc.size > 0 && !verified {
				t.Errorf("expected SHA-256 pre-publication verification to run")
			}

			assertDownloaded(t, dst, full)

			reqs := srv.requestsFor("file")
			if len(reqs) != 2 {
				t.Fatalf("file requests = %d, want 2 (stalled attempt + retry): %+v", len(reqs), reqs)
			}
			if reqs[0].rangeHeader != "" {
				t.Errorf("first request Range = %q, want none", reqs[0].rangeHeader)
			}
			if reqs[1].rangeHeader != tc.wantRange {
				t.Errorf("retry Range = %q, want %q", reqs[1].rangeHeader, tc.wantRange)
			}

			line := retryLogLine(t, captured.String(), " path=single.bin")
			if !strings.Contains(line, tc.wantOffset) {
				t.Errorf("retry log does not report the next offset (%q): %s", tc.wantOffset, line)
			}
			if !strings.Contains(line, "failure=stall") {
				t.Errorf("retry log does not name the stall failure: %s", line)
			}

			msg := retryMsg.Load()
			if msg == nil {
				t.Fatalf("no retry progress event was emitted")
			}
			if !strings.Contains(*msg, fmt.Sprintf("retry from byte %d:", tc.wantFrom)) {
				t.Errorf("retry event message = %q, want next offset %d", *msg, tc.wantFrom)
			}
		})
	}
}

// TestRetryFailureClassification locks the retry log vocabulary and the
// fresh-connection decision to the failure shape.
func TestRetryFailureClassification(t *testing.T) {
	apiErr := &APIError{StatusCode: http.StatusServiceUnavailable, Status: "503 Service Unavailable"}
	cases := []struct {
		name  string
		err   error
		kind  string
		fresh bool
	}{
		{name: "nil", err: nil, kind: "other", fresh: false},
		{name: "stall", err: &StallError{Timeout: time.Second}, kind: "stall", fresh: true},
		{name: "unexpected-eof", err: io.ErrUnexpectedEOF, kind: "connection", fresh: true},
		{name: "eof", err: io.EOF, kind: "connection", fresh: true},
		{name: "wrapped-eof", err: fmt.Errorf("read body: %w", io.EOF), kind: "connection", fresh: true},
		{name: "api-error", err: apiErr, kind: "http", fresh: false},
		{name: "wrapped-api-error", err: fmt.Errorf("fetch: %w", apiErr), kind: "http", fresh: false},
		{name: "net-error", err: &net.OpError{Op: "read", Net: "tcp", Err: errors.New("connection reset")}, kind: "network", fresh: false},
		{name: "url-error-wrapping-eof", err: &url.Error{Op: "Get", URL: "https://example.invalid/f", Err: io.EOF}, kind: "connection", fresh: true},
		{name: "plain-error", err: errors.New("boom"), kind: "other", fresh: false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := retryFailureKind(tc.err); got != tc.kind {
				t.Errorf("retryFailureKind = %q, want %q", got, tc.kind)
			}
			if got := retryNeedsFreshConnection(tc.err); got != tc.fresh {
				t.Errorf("retryNeedsFreshConnection = %v, want %v", got, tc.fresh)
			}
		})
	}
}
