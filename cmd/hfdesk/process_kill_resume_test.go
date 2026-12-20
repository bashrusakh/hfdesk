// Copyright 2026
// SPDX-License-Identifier: Apache-2.0

// Process-kill recovery of a download: the server is killed hard (SIGKILL on
// Unix, TerminateProcess on Windows) mid-download, not asked to shut down, and
// resumes from its durable checkpoint after a restart on the same state and
// cache directories. The host is a real child process and the Hub a local fake,
// so the process behavior is proved without a network.

package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bashrusakh/hfdesk/pkg/hfdownloader"
)

const (
	processKillRepo   = "owner/model"
	processKillCommit = "0123456789abcdef0123456789abcdef01234567"
	processKillFile   = "model.bin"
	// processKillSize is large enough for a multipart transfer of one range
	// per connection, so some ranges can be durable while others are not.
	processKillSize = 8 << 20
	// processKillConnections is both the configured connection count and the
	// number of ranges the downloader partitions the file into.
	processKillConnections = 4

	// The phases of the fake Hub around the kill.
	processKillPhaseBefore = 1
	processKillPhaseAfter  = 2
)

// TestProcessKillResumesDownloadAfterServerRestart proves that an in-progress
// download survives a hard kill of the server process and resumes with byte
// reuse instead of a manual cleanup and a full re-download.
func TestProcessKillResumesDownloadAfterServerRestart(t *testing.T) {
	requireHost(t)

	root := t.TempDir()
	payload := make([]byte, processKillSize)
	for i := range payload {
		payload[i] = byte((i*37 + i/251) % 251)
	}
	hub := newProcessKillHub(t, payload)

	home := filepath.Join(root, "home")
	configHome := filepath.Join(root, "config")
	cacheDir := filepath.Join(root, "cache")
	childTmp := filepath.Join(root, "tmp")
	childWork := filepath.Join(root, "work")
	for _, dir := range []string{home, configHome, cacheDir, childTmp, childWork} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatalf("create %s: %v", dir, err)
		}
	}

	logPath := filepath.Join(root, "hfdesk.log")
	logFile, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		t.Fatalf("open the server log: %v", err)
	}
	// Registered before the processes and the Hub, so it closes after them.
	t.Cleanup(func() { _ = logFile.Close() })

	env := processKillServerEnv(root, home, configHome, childTmp)

	blobsDir := filepath.Join(cacheDir, "hub", "models--owner--model", "blobs")
	stagingPath := filepath.Join(blobsDir, hub.sha+".incomplete")
	metaPath := stagingPath + ".meta"

	// First run: configure the job through the API, then let it start.
	first := startProcessKillServer(t, env, childWork, cacheDir, logPath, logFile)
	waitForProcessKillHealth(t, first, logPath)
	processKillConfigure(t, first.baseURL, hub.server.URL)
	jobID := processKillStartDownload(t, first.baseURL)

	// Wait for a durable checkpoint: a range that reached clean framing is
	// persisted with its bytes synced, and the staging payload is on disk.
	waitForProcessKillCheckpoint(t, metaPath, stagingPath, logPath, 60*time.Second)

	// The hard kill: SIGKILL on Unix, TerminateProcess on Windows. The host
	// never observes a shutdown signal, so nothing is saved on the way out.
	first.kill(t)

	meta, err := processKillReadMeta(metaPath)
	if err != nil {
		t.Fatalf("read the durable checkpoint record %s: %v", metaPath, err)
	}
	committed := processKillCommitted(meta)
	if committed <= 0 {
		t.Fatalf("the durable checkpoint after the kill is %d bytes, want a nonzero prefix", committed)
	}
	processKillVerifyCommittedBytes(t, stagingPath, payload, meta)

	// The restarted server may request the missing ranges; the ranges of the
	// killed process stay held by design.
	hub.afterKill()

	// Second run on the same directories: the persisted job comes back as a
	// restored (paused) job, and the API resume finishes the download.
	second := startProcessKillServer(t, env, childWork, cacheDir, logPath, logFile)
	waitForProcessKillHealth(t, second, logPath)

	restored := processKillGetJob(t, second.baseURL, jobID)
	if restored.Status != "paused" {
		t.Fatalf("the restarted server restored job %s as %q, want %q", jobID, restored.Status, "paused")
	}
	processKillPost(t, second.baseURL+"/api/jobs/"+jobID+"/resume", nil, http.StatusOK)
	processKillWaitForJob(t, second.baseURL, jobID, 120*time.Second)

	// The published file is byte-identical to the source through the blob and
	// the snapshot entry.
	for name, path := range map[string]string{
		"blob":     filepath.Join(blobsDir, hub.sha),
		"snapshot": filepath.Join(cacheDir, "hub", "models--owner--model", "snapshots", processKillCommit, processKillFile),
	} {
		got, err := os.ReadFile(path)
		if err != nil {
			t.Errorf("%s %s is not readable: %v", name, path, err)
			continue
		}
		if !bytes.Equal(got, payload) {
			t.Errorf("%s %s is not byte-identical to the source payload", name, path)
		}
	}

	// No staging cleanup was needed and none was left behind: the resume
	// published the staged file itself.
	entries, err := os.ReadDir(blobsDir)
	if err != nil {
		t.Fatalf("read the blobs directory: %v", err)
	}
	for _, entry := range entries {
		if strings.Contains(entry.Name(), ".incomplete") {
			t.Errorf("staging artifact %s survived the completed resume", entry.Name())
		}
	}

	// Range evidence of the fake Hub: after the restart no request reaches
	// below a durable committed prefix, and every payload byte crossed the
	// wire exactly once across both process lifetimes.
	requests := hub.recordedRequests()
	var afterRestart []processKillRangeRequest
	for _, req := range requests {
		if req.phase == processKillPhaseAfter {
			afterRestart = append(afterRestart, req)
		}
	}
	if len(afterRestart) == 0 {
		t.Fatal("the restarted server requested no payload range")
	}
	for _, req := range afterRestart {
		floor := processKillDurableFloor(meta, req.start)
		if req.start < floor {
			t.Errorf("after the restart the server requested bytes %d-%d, below the durable offset %d: durable bytes were re-downloaded",
				req.start, req.end, floor)
		}
	}
	if got, want := hub.servedBytes(processKillPhaseBefore), committed; got != want {
		t.Errorf("the killed process transferred %d payload bytes, want the %d durable committed bytes", got, want)
	}
	if got, want := hub.servedBytes(processKillPhaseAfter), int64(len(payload))-committed; got != want {
		t.Errorf("the restarted server transferred %d payload bytes, want only the %d missing bytes (no full re-download)", got, want)
	}
}

// processKillHTTPClient bounds every request to the console host, so a server
// that stops answering fails the test at its deadline instead of hanging it.
var processKillHTTPClient = &http.Client{Timeout: 10 * time.Second}

// processKillRangeRequest is one payload request of the fake Hub, recorded with
// the phase of the test it arrived in.
type processKillRangeRequest struct {
	phase int
	start int64
	end   int64
}

// processKillHub is a local Hugging Face Hub serving one repository with one
// LFS file. Before the kill it serves exactly one payload range completely and
// holds every other response open without a body, so the killed process's
// durable checkpoint is exactly that range; after the kill every range is
// served normally.
type processKillHub struct {
	server  *httptest.Server
	payload []byte
	sha     string

	mu       sync.Mutex
	phase    int
	served   map[int]int64
	requests []processKillRangeRequest
	release  chan struct{}
	released sync.Once
}

func newProcessKillHub(t *testing.T, payload []byte) *processKillHub {
	t.Helper()
	sum := sha256.Sum256(payload)
	hub := &processKillHub{
		payload: payload,
		sha:     hex.EncodeToString(sum[:]),
		phase:   processKillPhaseBefore,
		served:  make(map[int]int64),
		release: make(chan struct{}),
	}
	hub.server = httptest.NewServer(http.HandlerFunc(hub.serve))
	t.Cleanup(hub.close)
	return hub
}

func (h *processKillHub) close() {
	// The held responses end on their closed connections; the release is the
	// fallback that keeps the server close from waiting forever.
	h.released.Do(func() { close(h.release) })
	h.server.Close()
}

// afterKill switches the Hub to the serving mode of the restarted server.
func (h *processKillHub) afterKill() {
	h.mu.Lock()
	h.phase = processKillPhaseAfter
	h.mu.Unlock()
}

func (h *processKillHub) serve(w http.ResponseWriter, r *http.Request) {
	switch {
	case r.URL.Path == "/api/models/"+processKillRepo+"/revision/main":
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"sha":%q}`, processKillCommit)
	case strings.HasPrefix(r.URL.Path, "/api/models/"+processKillRepo+"/tree/"):
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `[{"type":"file","path":%q,"size":%d,"lfs":{"oid":%q,"sha256":%q,"size":%d}}]`,
			processKillFile, len(h.payload), h.sha, h.sha, len(h.payload))
	case strings.Contains(r.URL.Path, "/resolve/") || strings.Contains(r.URL.Path, "/raw/"):
		h.servePayload(w, r)
	default:
		http.NotFound(w, r)
	}
}

func (h *processKillHub) servePayload(w http.ResponseWriter, r *http.Request) {
	size := int64(len(h.payload))
	if r.Method == http.MethodHead {
		w.Header().Set("Accept-Ranges", "bytes")
		w.Header().Set("Content-Length", strconv.FormatInt(size, 10))
		w.WriteHeader(http.StatusOK)
		return
	}
	start, end, ok := processKillParseRange(r.Header.Get("Range"), size)
	if !ok {
		http.Error(w, "expected one bounded range", http.StatusBadRequest)
		return
	}
	// The addressing probe is a one-byte bounded GET that reads no payload:
	// it is not a transfer and must not consume the one fully served range.
	probe := r.Header.Get("X-HFDesk-Addressing-Probe") != ""
	if probe {
		writeProcessKillRange(w, h.payload, start, end)
		return
	}

	h.mu.Lock()
	phase := h.phase
	first := len(h.requests) == 0
	h.requests = append(h.requests, processKillRangeRequest{phase: phase, start: start, end: end})
	h.mu.Unlock()

	if phase == processKillPhaseBefore && !first {
		writeProcessKillRangeHeaders(w, start, end, size)
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
		select {
		case <-r.Context().Done():
		case <-h.release:
		}
		return
	}

	h.serveRange(w, start, end, phase)
}

// serveRange answers one full payload range of the fixture. The range is
// accounted before its bytes are handed to the connection: the totals are
// asserted after the child reports completion, so a client that saw the last
// byte must never observe an incomplete total. A write that aborts fails the
// transfer itself, before any total is asserted.
func (h *processKillHub) serveRange(w http.ResponseWriter, start, end int64, phase int) {
	writeProcessKillRangeHeaders(w, start, end, int64(len(h.payload)))
	h.mu.Lock()
	h.served[phase] += end - start + 1
	h.mu.Unlock()
	_, _ = w.Write(h.payload[start : end+1])
}

func writeProcessKillRangeHeaders(w http.ResponseWriter, start, end, size int64) {
	w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end, size))
	w.Header().Set("Content-Length", strconv.FormatInt(end-start+1, 10))
	w.Header().Set("Accept-Ranges", "bytes")
	w.WriteHeader(http.StatusPartialContent)
}

// writeProcessKillRange answers one bounded payload range and returns the
// number of payload bytes the connection accepted.
func writeProcessKillRange(w http.ResponseWriter, payload []byte, start, end int64) int64 {
	writeProcessKillRangeHeaders(w, start, end, int64(len(payload)))
	n, _ := w.Write(payload[start : end+1])
	return int64(n)
}

// processKillParseRange accepts one HTTP range of the fixture; the empty header
// means the whole file.
func processKillParseRange(header string, size int64) (start, end int64, ok bool) {
	if header == "" {
		return 0, size - 1, true
	}
	spec, found := strings.CutPrefix(header, "bytes=")
	if !found || strings.Contains(spec, ",") {
		return 0, 0, false
	}
	startText, endText, found := strings.Cut(spec, "-")
	if !found {
		return 0, 0, false
	}
	start, err := strconv.ParseInt(strings.TrimSpace(startText), 10, 64)
	if err != nil || start < 0 || start >= size {
		return 0, 0, false
	}
	end = size - 1
	if strings.TrimSpace(endText) != "" {
		end, err = strconv.ParseInt(strings.TrimSpace(endText), 10, 64)
		if err != nil || end < start || end >= size {
			return 0, 0, false
		}
	}
	return start, end, true
}

func (h *processKillHub) recordedRequests() []processKillRangeRequest {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]processKillRangeRequest(nil), h.requests...)
}

func (h *processKillHub) servedBytes(phase int) int64 {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.served[phase]
}

// blockingResponseWriter parks Write after signalling entry: the test can then
// inspect what the fixture has accounted at the instant a client would be
// receiving bytes.
type blockingResponseWriter struct {
	header  http.Header
	entered chan struct{}
	release chan struct{}
}

func (w *blockingResponseWriter) Header() http.Header { return w.header }
func (w *blockingResponseWriter) WriteHeader(int)     {}
func (w *blockingResponseWriter) Write(p []byte) (int, error) {
	close(w.entered)
	<-w.release
	return len(p), nil
}

// TestProcessKillHubAccountsRangeBeforeDeliveringIt proves the fixture's byte
// totals are observable before the transfer they describe: a completed
// download would otherwise be asserted against a handler that has delivered
// its last bytes but not yet updated served.
func TestProcessKillHubAccountsRangeBeforeDeliveringIt(t *testing.T) {
	payload := []byte("0123456789")
	hub := &processKillHub{payload: payload, served: make(map[int]int64)}
	w := &blockingResponseWriter{header: make(http.Header), entered: make(chan struct{}), release: make(chan struct{})}

	done := make(chan struct{})
	go func() {
		hub.serveRange(w, 0, int64(len(payload)-1), processKillPhaseAfter)
		close(done)
	}()
	<-w.entered
	if got, want := hub.servedBytes(processKillPhaseAfter), int64(len(payload)); got != want {
		t.Fatalf("served bytes while the range is being delivered = %d, want %d accounted before delivery", got, want)
	}
	close(w.release)
	<-done
}

// processKillRangeCommitted is the durable committed prefix of one range after
// the downloader's normalization: a full prefix without framing proof reserves
// its last byte. It mirrors the production rule that normalizeRangesInPlace
// enforces (pkg/hfdownloader/ranged.go) and RangeProgress documents (hfcache.go);
// this external test package cannot call the unexported function.
func processKillRangeCommitted(r hfdownloader.RangeProgress) int64 {
	want := r.End - r.Start + 1
	switch {
	case r.Done:
		return want
	case r.Committed == want:
		return want - 1
	default:
		return r.Committed
	}
}

// processKillCommitted is the durable committed byte count of the record.
func processKillCommitted(meta *hfdownloader.IncompleteMeta) int64 {
	var total int64
	for _, r := range meta.Ranges {
		total += processKillRangeCommitted(r)
	}
	return total
}

// processKillDurableFloor is the first byte of the range containing offset that
// the durable record does not already authorize.
func processKillDurableFloor(meta *hfdownloader.IncompleteMeta, offset int64) int64 {
	for _, r := range meta.Ranges {
		if offset >= r.Start && offset <= r.End {
			return r.Start + processKillRangeCommitted(r)
		}
	}
	return 0
}

func processKillReadMeta(path string) (*hfdownloader.IncompleteMeta, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var meta hfdownloader.IncompleteMeta
	if err := json.Unmarshal(data, &meta); err != nil {
		return nil, err
	}
	return &meta, nil
}

// waitForProcessKillCheckpoint waits until the download has a nonzero durable
// checkpoint and its staging payload is on disk.
func waitForProcessKillCheckpoint(t *testing.T, metaPath, stagingPath, logPath string, timeout time.Duration) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if meta, err := processKillReadMeta(metaPath); err == nil {
			info, statErr := os.Stat(stagingPath)
			if statErr == nil && info.Size() == meta.Size {
				for _, r := range meta.Ranges {
					if r.Done || processKillRangeCommitted(r) > 0 {
						return
					}
				}
			}
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("no durable checkpoint within %s; the server log:\n%s", timeout, processKillReadLog(logPath))
}

// processKillVerifyCommittedBytes proves that the bytes the durable record
// claims are really the source bytes in the staging payload.
func processKillVerifyCommittedBytes(t *testing.T, stagingPath string, payload []byte, meta *hfdownloader.IncompleteMeta) {
	t.Helper()
	staged, err := os.ReadFile(stagingPath)
	if err != nil {
		t.Fatalf("read the staging payload: %v", err)
	}
	if int64(len(staged)) != meta.Size || meta.Size != int64(len(payload)) {
		t.Fatalf("staging payload is %d bytes, record says %d, source is %d", len(staged), meta.Size, len(payload))
	}
	for _, r := range meta.Ranges {
		committed := processKillRangeCommitted(r)
		if committed == 0 {
			continue
		}
		if !bytes.Equal(staged[r.Start:r.Start+committed], payload[r.Start:r.Start+committed]) {
			t.Errorf("the durable bytes %d-%d of the staging payload do not match the source", r.Start, r.Start+committed-1)
		}
	}
}

// processKillServer is one console host child process.
type processKillServer struct {
	baseURL string
	cmd     *exec.Cmd
	done    chan struct{}
	mu      sync.Mutex
	waitErr error
}

func startProcessKillServer(t *testing.T, env []string, dir, cacheDir, logPath string, log io.Writer) *processKillServer {
	t.Helper()
	port := processKillFreePort(t)
	cmd := exec.Command(hostBinary,
		"--port", strconv.Itoa(port),
		"--cache-dir", cacheDir,
		"--no-open",
		"--log-level", "debug",
		"--log-file", logPath,
	)
	cmd.Dir = dir
	cmd.Env = env
	cmd.Stdout = log
	cmd.Stderr = log
	if err := cmd.Start(); err != nil {
		t.Fatalf("start the console host: %v", err)
	}
	p := &processKillServer{
		baseURL: "http://127.0.0.1:" + strconv.Itoa(port),
		cmd:     cmd,
		done:    make(chan struct{}),
	}
	go func() {
		err := cmd.Wait()
		p.mu.Lock()
		p.waitErr = err
		p.mu.Unlock()
		close(p.done)
	}()
	t.Cleanup(func() { p.kill(t) })
	return p
}

// kill ends the process with the hard-kill primitive of the platform and waits
// for it. It is idempotent: a process that already exited is only reaped.
func (p *processKillServer) kill(t *testing.T) {
	t.Helper()
	select {
	case <-p.done:
		return
	default:
	}
	_ = p.cmd.Process.Kill()
	select {
	case <-p.done:
	case <-time.After(30 * time.Second):
		t.Fatalf("the server process %d did not exit after the kill", p.cmd.Process.Pid)
	}
}

func (p *processKillServer) exited() bool {
	select {
	case <-p.done:
		return true
	default:
		return false
	}
}

func (p *processKillServer) err() error {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.waitErr
}

// processKillFreePort reserves an ephemeral port and releases it for the child.
func processKillFreePort(t *testing.T) int {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("reserve a port: %v", err)
	}
	defer listener.Close()
	return listener.Addr().(*net.TCPAddr).Port
}

// processKillServerEnv is the environment of a host run: every directory the
// host or the platform's path resolution may write to is inside root, and no
// Hugging Face variable leaks in from the test process.
func processKillServerEnv(root, home, configHome, tmp string) []string {
	return []string{
		"PATH=" + os.Getenv("PATH"),
		"HOME=" + home,
		"XDG_CONFIG_HOME=" + configHome,
		"XDG_CACHE_HOME=" + filepath.Join(root, "xdg-cache"),
		"XDG_DATA_HOME=" + filepath.Join(root, "xdg-data"),
		"XDG_STATE_HOME=" + filepath.Join(root, "xdg-state"),
		"TMPDIR=" + tmp,
		"APPDATA=" + filepath.Join(root, "appdata"),
		"LOCALAPPDATA=" + filepath.Join(root, "localappdata"),
		"USERPROFILE=" + home,
	}
}

func waitForProcessKillHealth(t *testing.T, p *processKillServer, logPath string) {
	t.Helper()
	client := &http.Client{Timeout: 5 * time.Second}
	deadline := time.Now().Add(30 * time.Second)
	for {
		if p.exited() {
			t.Fatalf("the server exited before it became healthy: %v\n%s", p.err(), processKillReadLog(logPath))
		}
		if resp, err := client.Get(p.baseURL + "/api/health"); err == nil {
			_, _ = io.Copy(io.Discard, resp.Body)
			_ = resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				return
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("the server at %s did not become healthy within 30s\n%s", p.baseURL, processKillReadLog(logPath))
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// processKillConfigure points the server at the fake Hub and makes the
// transfer multipart (one range per connection) with no retries and no stall
// watchdog, so a held range cannot complete by accident.
func processKillConfigure(t *testing.T, baseURL, endpoint string) {
	t.Helper()
	processKillPost(t, baseURL+"/api/settings", map[string]any{
		"endpoint":           endpoint,
		"connections":        processKillConnections,
		"multipartThreshold": "1MiB",
		"retries":            0,
		"stallTimeout":       "0",
		"verify":             "sha256",
	}, http.StatusOK)
}

func processKillStartDownload(t *testing.T, baseURL string) string {
	t.Helper()
	body := processKillPost(t, baseURL+"/api/download", map[string]string{"repo": processKillRepo}, http.StatusAccepted)
	var job struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(body, &job); err != nil || job.ID == "" {
		t.Fatalf("the download response carries no job id: %v: %s", err, body)
	}
	return job.ID
}

// processKillJobState is the part of a job snapshot the test reads.
type processKillJobState struct {
	ID     string `json:"id"`
	Status string `json:"status"`
	Error  string `json:"error"`
}

func processKillGetJob(t *testing.T, baseURL, id string) processKillJobState {
	t.Helper()
	resp, err := processKillHTTPClient.Get(baseURL + "/api/jobs/" + id)
	if err != nil {
		t.Fatalf("GET the job %s: %v", id, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		t.Fatalf("GET the job %s = %s: %s", id, resp.Status, body)
	}
	var job processKillJobState
	if err := json.NewDecoder(resp.Body).Decode(&job); err != nil {
		t.Fatalf("decode the job %s: %v", id, err)
	}
	return job
}

// processKillWaitForJob waits for the job to finish successfully.
func processKillWaitForJob(t *testing.T, baseURL, id string, timeout time.Duration) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for {
		job := processKillGetJob(t, baseURL, id)
		switch job.Status {
		case "completed":
			return
		case "failed", "cancelled":
			t.Fatalf("the resumed job ended as %q: %s", job.Status, job.Error)
		}
		if time.Now().After(deadline) {
			t.Fatalf("the resumed job is still %q after %s", job.Status, timeout)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// processKillPost sends an optional JSON body and requires wantStatus.
func processKillPost(t *testing.T, url string, body any, wantStatus int) []byte {
	t.Helper()
	var reader io.Reader
	if body != nil {
		data, err := json.Marshal(body)
		if err != nil {
			t.Fatalf("encode the request body: %v", err)
		}
		reader = bytes.NewReader(data)
	}
	resp, err := processKillHTTPClient.Post(url, "application/json", reader)
	if err != nil {
		t.Fatalf("POST %s: %v", url, err)
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != wantStatus {
		t.Fatalf("POST %s = %s, want %d: %s", url, resp.Status, wantStatus, data)
	}
	return data
}

// processKillReadLog returns the console host log for diagnostics.
func processKillReadLog(path string) string {
	data, err := os.ReadFile(path)
	if err != nil {
		return "read " + path + ": " + err.Error()
	}
	return string(data)
}
