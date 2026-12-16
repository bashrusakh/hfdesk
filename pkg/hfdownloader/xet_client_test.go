// Copyright 2026
// SPDX-License-Identifier: Apache-2.0

package hfdownloader

// Sidecar-client tests with a FAKE helper: the test binary re-executes itself
// with HFDESK_XET_FAKE_HELPER set and TestMain dispatches to
// runXetFakeHelper. The fake speaks only the JSON-lines control protocol; it
// performs no CAS access and no reconstruction. Every scenario is selected by
// environment so the production client code path is exercised unchanged.

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

const (
	xetFakeHelperEnv   = "HFDESK_XET_FAKE_HELPER"
	xetFakeModeEnv     = "HFDESK_XET_FAKE_MODE"
	xetFakeMarkerEnv   = "HFDESK_XET_FAKE_MARKER"
	xetFakeOversizeEnv = "HFDESK_XET_FAKE_OVERSIZE"
	// xetFakeProgressEnv selects the malformed progress variant of the
	// bad_progress mode.
	xetFakeProgressEnv = "HFDESK_XET_FAKE_PROGRESS"
	// xetFakeEchoAuthEnv makes the fake write each received CAS session to
	// stderr, so a test can prove the redaction capture already knows it.
	xetFakeEchoAuthEnv = "HFDESK_XET_FAKE_ECHO_AUTH"
	// xetFakeCrashStderrEnv makes the partial_crash fake emit a diagnostic
	// line carrying the CAS session to stderr before it dies, so a test can
	// check the redacted failure diagnostic.
	xetFakeCrashStderrEnv = "HFDESK_XET_FAKE_CRASH_STDERR"

	fakeXetToken  = "hf_synthetic_TOKEN_do_not_leak_0123456789"
	fakeXetCASURL = "https://cas.example.test/xet"
)

// ── Fake helper process ────────────────────────────────────────────────

// fakeXetClientMessage is the subset of client messages the fake reacts to.
type fakeXetClientMessage struct {
	Type        string        `json:"type"`
	TransferID  string        `json:"transfer_id"`
	XetFileID   string        `json:"xet_file_id"`
	Size        int64         `json:"size"`
	Units       []xetWireUnit `json:"units"`
	UnitTotal   int           `json:"unit_total"`
	StagingPath string        `json:"staging_path"`
	Auth        xetWireAuth   `json:"auth"`
}

// fakeXetHelper is one fake helper instance.
type fakeXetHelper struct {
	out    *bufio.Writer
	marker string
	mode   string
	active int
	// batchUnits and batchTotal accumulate one batched assignment in the
	// batch_success mode; the transfer is completed only when every declared
	// unit arrived. staging is the path carried by the first message: later
	// continue_transfer batches do not repeat it.
	batchUnits []xetWireUnit
	batchTotal int
	staging    string
}

// send writes one framed helper message.
func (h *fakeXetHelper) send(message any) {
	line, err := json.Marshal(message)
	if err != nil {
		os.Exit(98)
	}
	_, _ = h.out.Write(line)
	_ = h.out.WriteByte('\n')
	_ = h.out.Flush()
}

// record appends one line to the scenario marker file, so the test can observe
// ordering (start received, cancel acknowledged, stdin closed) without a race.
func (h *fakeXetHelper) record(format string, args ...any) {
	if h.marker == "" {
		return
	}
	f, err := os.OpenFile(h.marker, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return
	}
	_, _ = fmt.Fprintf(f, format+"\n", args...)
	_ = f.Close()
}

// progress sends one progress heartbeat for the assignment and records its
// exact wire form, so a test can prove it carries control data only.
func (h *fakeXetHelper) progress(msg *fakeXetClientMessage, bytes int64) {
	message := map[string]any{"type": "progress", "transfer_id": msg.TransferID, "bytes": bytes}
	if line, err := json.Marshal(message); err == nil {
		h.record("progress-line:%s", line)
	}
	h.send(message)
}

// succeed writes and reports every assigned unit, then the transfer success.
func (h *fakeXetHelper) succeed(msg *fakeXetClientMessage) {
	for _, u := range msg.Units {
		fakeWriteUnit(msg.StagingPath, u)
		h.send(map[string]any{"type": "completed_unit", "transfer_id": msg.TransferID, "start": u.Start, "end": u.End})
	}
	h.send(map[string]any{"type": "success", "transfer_id": msg.TransferID})
}

// start reacts to one start_transfer. It returns an exit code and whether the
// helper stops.
func (h *fakeXetHelper) start(msg *fakeXetClientMessage, starts int) (int, bool) {
	units, _ := json.Marshal(msg.Units)
	h.record("start:%s", units)
	// The first message of an assignment carries the staging path; the
	// continuation batches of the same transfer do not.
	h.staging = msg.StagingPath
	if os.Getenv(xetFakeEchoAuthEnv) != "" {
		_, _ = fmt.Fprintf(os.Stderr, "auth:%s|%s\n", msg.Auth.AccessToken, msg.Auth.CASURL)
	}
	switch h.mode {
	case "batch_success":
		h.batchTotal = msg.UnitTotal
		return h.completeBatch(msg)
	case "record_auth":
		// Record the framed CAS session so a test can assert it arrived over
		// the control pipe, then complete the transfer like success.
		h.record("auth:%s|%s|%d", msg.Auth.CASURL, msg.Auth.AccessToken, msg.Auth.ExpiresAt)
		h.succeed(msg)
	case "success":
		h.succeed(msg)
	case "auth_once":
		// The first assignment commits one unit and then reports the
		// classified auth error; the retry after a renewal succeeds.
		h.record("auth:%s|%s|%d", msg.Auth.CASURL, msg.Auth.AccessToken, msg.Auth.ExpiresAt)
		if starts == 1 {
			u := msg.Units[0]
			fakeWriteUnit(msg.StagingPath, u)
			h.send(map[string]any{"type": "completed_unit", "transfer_id": msg.TransferID, "start": u.Start, "end": u.End})
			h.send(map[string]any{"type": "error", "class": "auth", "fatal": false, "transfer_id": msg.TransferID})
			return 0, false
		}
		h.succeed(msg)
	case "auth_twice":
		// Two assignments commit one unit each and then report the classified
		// auth error; the third succeeds. Every retry proves durable progress
		// since the previous renewal.
		h.record("auth:%s|%s|%d", msg.Auth.CASURL, msg.Auth.AccessToken, msg.Auth.ExpiresAt)
		if starts <= 2 {
			u := msg.Units[0]
			fakeWriteUnit(msg.StagingPath, u)
			h.send(map[string]any{"type": "completed_unit", "transfer_id": msg.TransferID, "start": u.Start, "end": u.End})
			h.send(map[string]any{"type": "error", "class": "auth", "fatal": false, "transfer_id": msg.TransferID})
			return 0, false
		}
		h.succeed(msg)
	case "auth_always":
		h.record("auth:%s|%s|%d", msg.Auth.CASURL, msg.Auth.AccessToken, msg.Auth.ExpiresAt)
		h.send(map[string]any{"type": "error", "class": "auth", "fatal": false, "transfer_id": msg.TransferID})
	case "auth_then_prestart":
		// The first assignment commits one unit and loses the CAS session;
		// the retry after the renewal is rejected before it starts. That
		// rejection must not become a "never started" HTTP fallback.
		h.record("auth:%s|%s|%d", msg.Auth.CASURL, msg.Auth.AccessToken, msg.Auth.ExpiresAt)
		if starts == 1 {
			u := msg.Units[0]
			fakeWriteUnit(msg.StagingPath, u)
			h.send(map[string]any{"type": "completed_unit", "transfer_id": msg.TransferID, "start": u.Start, "end": u.End})
			h.send(map[string]any{"type": "error", "class": "auth", "fatal": false, "transfer_id": msg.TransferID})
			return 0, false
		}
		h.send(map[string]any{"type": "error", "class": "unsupported", "fatal": false, "transfer_id": msg.TransferID, "pre_start": true})
	case "progress_keepalive":
		// Regular heartbeats exercise the progress forwarding before the
		// transfer succeeds.
		for i := 1; i <= 8; i++ {
			h.progress(msg, int64(i*2))
			time.Sleep(20 * time.Millisecond)
		}
		h.succeed(msg)
	case "bad_progress":
		// One malformed heartbeat per variant; the client must reject it.
		switch os.Getenv(xetFakeProgressEnv) {
		case "missing_transfer":
			h.send(map[string]any{"type": "progress", "bytes": 4})
		case "missing_bytes":
			h.send(map[string]any{"type": "progress", "transfer_id": msg.TransferID})
		case "negative":
			h.progress(msg, -1)
		case "oversize":
			h.progress(msg, msg.Size+1)
		case "repeat":
			h.progress(msg, 4)
			h.progress(msg, 4)
		case "regress":
			h.progress(msg, 8)
			h.progress(msg, 4)
		}
	case "network_event":
		h.send(map[string]any{"type": "error", "class": "network", "fatal": false, "transfer_id": msg.TransferID})
	case "partial_crash":
		u := msg.Units[0]
		fakeWriteUnit(msg.StagingPath, u)
		h.send(map[string]any{"type": "completed_unit", "transfer_id": msg.TransferID, "start": u.Start, "end": u.End})
		if os.Getenv(xetFakeCrashStderrEnv) != "" {
			_, _ = fmt.Fprintf(os.Stderr, "helper diagnostic: token=%s url=%s\n", msg.Auth.AccessToken, msg.Auth.CASURL)
		}
		return 7, true
	case "duplicate_unit":
		u := msg.Units[0]
		h.send(map[string]any{"type": "completed_unit", "transfer_id": msg.TransferID, "start": u.Start, "end": u.End})
		h.send(map[string]any{"type": "completed_unit", "transfer_id": msg.TransferID, "start": u.Start, "end": u.End})
	case "unknown_unit":
		h.send(map[string]any{
			"type":        "completed_unit",
			"transfer_id": msg.TransferID,
			"start":       msg.Units[0].End + 1,
			"end":         msg.Units[0].End + 2,
		})
	case "error_event":
		h.send(map[string]any{"type": "error", "class": "integrity", "fatal": false, "transfer_id": msg.TransferID})
	case "pre_start_error":
		// A rejection issued before any worker started: the additive flag
		// marks it and the class keeps the underlying cause.
		h.send(map[string]any{"type": "error", "class": "unsupported", "fatal": false, "transfer_id": msg.TransferID, "pre_start": true})
	case "cancel_ack", "cancel_ignore":
		h.record("started")
	case "count_active":
		h.active++
		h.record("active:%d", h.active)
	case "stderr_secret":
		_, _ = fmt.Fprintf(os.Stderr, "token=%s url=%s %s\n", msg.Auth.AccessToken, msg.Auth.CASURL, strings.Repeat("x", 512))
		h.send(map[string]any{"type": "error", "class": "integrity", "fatal": false, "transfer_id": msg.TransferID})
	case "stall_two_crash":
		h.record("started-%d", starts)
		if starts >= 2 {
			return 9, true
		}
	}
	return 0, false
}

// cont reacts to one continue_transfer: it appends the batch to the pending
// assignment exactly like the real helper's state machine.
func (h *fakeXetHelper) cont(msg *fakeXetClientMessage) (int, bool) {
	units, _ := json.Marshal(msg.Units)
	h.record("continue:%s", units)
	if h.mode == "batch_success" {
		return h.completeBatch(msg)
	}
	return 0, false
}

// completeBatch accumulates one batch of the batched-assignment scenario and
// completes the transfer only once every declared unit arrived: the fake never
// reports a unit the client did not assign. The payload is written once at the
// end (one open, one sync): this scenario proves the framing and ordering of a
// batched assignment, not per-unit durability, which the checkpoint tests own.
// An I/O failure stops the helper with a nonzero exit instead of reporting
// units it did not write.
func (h *fakeXetHelper) completeBatch(msg *fakeXetClientMessage) (int, bool) {
	h.batchUnits = append(h.batchUnits, msg.Units...)
	h.record("batch:%d/%d", len(h.batchUnits), h.batchTotal)
	if len(h.batchUnits) != h.batchTotal {
		return 0, false
	}
	// Only the first message carries the staging path; the batch that
	// completes the assignment is often a continue_transfer.
	staging := msg.StagingPath
	if staging == "" {
		staging = h.staging
	}
	f, err := os.OpenFile(staging, os.O_RDWR, 0o644)
	if err != nil {
		fmt.Fprintf(os.Stderr, "fake helper: open the staging payload: %v\n", err)
		return 3, true
	}
	for _, u := range h.batchUnits {
		if u.End < u.Start {
			continue
		}
		if _, err := f.WriteAt(bytes.Repeat([]byte{0x5A}, int(u.End-u.Start+1)), u.Start); err != nil {
			_ = f.Close()
			fmt.Fprintf(os.Stderr, "fake helper: write the staged unit: %v\n", err)
			return 3, true
		}
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		fmt.Fprintf(os.Stderr, "fake helper: sync the staging payload: %v\n", err)
		return 3, true
	}
	if err := f.Close(); err != nil {
		fmt.Fprintf(os.Stderr, "fake helper: close the staging payload: %v\n", err)
		return 3, true
	}
	for _, u := range h.batchUnits {
		h.send(map[string]any{"type": "completed_unit", "transfer_id": msg.TransferID, "start": u.Start, "end": u.End})
	}
	h.send(map[string]any{"type": "success", "transfer_id": msg.TransferID})
	return 0, false
}

// cancel reacts to one cancel message.
func (h *fakeXetHelper) cancel(msg *fakeXetClientMessage) (int, bool) {
	switch h.mode {
	case "cancel_ack":
		h.record("ack")
		h.send(map[string]any{"type": "error", "class": "cancelled", "fatal": false, "transfer_id": msg.TransferID})
	case "progress_stall":
		h.record("cancel-received")
		h.send(map[string]any{"type": "error", "class": "cancelled", "fatal": false, "transfer_id": msg.TransferID})
	case "cancel_ignore":
		h.record("cancel-ignored")
	case "count_active":
		h.active--
		h.send(map[string]any{"type": "error", "class": "cancelled", "fatal": false, "transfer_id": msg.TransferID})
	}
	return 0, false
}

// runXetFakeHelper is the fake helper entry point; TestMain calls it before
// running any test.
func runXetFakeHelper() int {
	h := &fakeXetHelper{
		out:    bufio.NewWriter(os.Stdout),
		marker: os.Getenv(xetFakeMarkerEnv),
		mode:   os.Getenv(xetFakeModeEnv),
	}
	in := bufio.NewReaderSize(os.Stdin, xetControlMaxLineBytes+2)
	h.record("helper-start")

	switch h.mode {
	case "mismatch":
		h.send(map[string]any{"type": "hello", "protocol": 999, "helper_version": "fake"})
		fakeDrain(in)
		return 0
	case "silent":
		fakeDrain(in)
		return 0
	case "no_hello":
		h.send(map[string]any{"type": "completed_unit", "transfer_id": "t-x", "start": 0, "end": 0})
		fakeDrain(in)
		return 0
	case "malformed_hello":
		_, _ = fmt.Fprint(os.Stdout, "{not json\n")
		fakeDrain(in)
		return 0
	case "oversize_hello":
		n := 4096
		if raw := os.Getenv(xetFakeOversizeEnv); raw != "" {
			if v, err := strconv.Atoi(raw); err == nil {
				n = v
			}
		}
		_, _ = fmt.Fprint(os.Stdout, strings.Repeat("a", n)+"\n")
		fakeDrain(in)
		return 0
	}

	h.send(map[string]any{"type": "hello", "protocol": xetControlProtocolVersion, "helper_version": "fake-0.1", "hf_xet_version": "0.0.1-fake"})
	line, ok := fakeReadLine(in)
	if !ok {
		return 0
	}
	var handshake struct {
		Type     string `json:"type"`
		Protocol int    `json:"protocol"`
	}
	if json.Unmarshal(line, &handshake) != nil || handshake.Type != "handshake" {
		h.send(map[string]any{"type": "error", "class": "handshake_required", "fatal": true})
		return 2
	}
	if h.mode == "slow_handshake_ok" {
		// Keep the client's start in flight while the test closes the client.
		h.record("got-handshake")
		time.Sleep(200 * time.Millisecond)
	}
	if h.mode == "handshake_ok_wrong_protocol" {
		h.send(map[string]any{"type": "handshake_ok", "protocol": xetControlProtocolVersion + 1})
		fakeDrain(in)
		return 0
	}
	if h.mode == "handshake_version_mismatch" {
		h.send(map[string]any{"type": "error", "class": "version_mismatch", "fatal": true})
		fakeDrain(in)
		return 0
	}
	h.send(map[string]any{"type": "handshake_ok", "protocol": xetControlProtocolVersion})
	if h.mode == "stop_reading" {
		// Keep the process (and its stdin read end) alive without reading,
		// so the client's control pipe fills and its next write blocks.
		h.record("stop-reading")
		for {
			time.Sleep(time.Hour)
		}
	}
	if h.mode == "malformed" {
		_, _ = fmt.Fprint(os.Stdout, "{oops\n")
		fakeDrain(in)
		return 0
	}
	if h.mode == "truncated" {
		// A frame without its terminator: the client must classify the
		// truncated stream, not accept the partial message. The process stays
		// alive so the classification cannot be masked by an exit.
		_, _ = fmt.Fprint(os.Stdout, `{"type":"completed_unit"`)
		_ = os.Stdout.Close()
		fakeDrain(in)
		return 0
	}

	starts := 0
	for {
		line, ok := fakeReadLine(in)
		if !ok {
			h.record("eof")
			return 0
		}
		var msg fakeXetClientMessage
		if json.Unmarshal(line, &msg) != nil {
			continue
		}
		if msg.Type == "start_transfer" || msg.Type == "continue_transfer" {
			h.record("line-len:%d", len(line))
		}
		switch msg.Type {
		case "start_transfer":
			starts++
			if code, stop := h.start(&msg, starts); stop {
				return code
			}
		case "continue_transfer":
			if code, stop := h.cont(&msg); stop {
				return code
			}
		case "cancel":
			if code, stop := h.cancel(&msg); stop {
				return code
			}
		case "shutdown":
			if h.mode == "ignore_shutdown" {
				h.record("shutdown-ignored")
				continue
			}
			h.record("shutdown")
			return 0
		}
	}
}

// fakeReadLine returns one line without its terminator, or ok=false at EOF.
func fakeReadLine(r *bufio.Reader) ([]byte, bool) {
	line, err := r.ReadBytes('\n')
	if err != nil && len(line) == 0 {
		return nil, false
	}
	line = bytes.TrimSuffix(line, []byte("\n"))
	line = bytes.TrimSuffix(line, []byte("\r"))
	return line, true
}

// fakeDrain consumes input until EOF or a read error (for example after the
// client killed the helper).
func fakeDrain(r *bufio.Reader) {
	buf := make([]byte, 4096)
	for {
		if _, err := r.Read(buf); err != nil {
			return
		}
	}
}

// fakeWriteUnit writes one assigned unit into the staging payload and syncs
// it, mirroring the helper's durability duty.
func fakeWriteUnit(staging string, u xetWireUnit) {
	if u.End < u.Start {
		return
	}
	f, err := os.OpenFile(staging, os.O_RDWR, 0o644)
	if err != nil {
		return
	}
	defer f.Close()
	length := u.End - u.Start + 1
	if length > 1<<20 {
		return
	}
	if _, err := f.WriteAt(bytes.Repeat([]byte{0x5A}, int(length)), u.Start); err != nil {
		return
	}
	_ = f.Sync()
}

// ── Test helpers ───────────────────────────────────────────────────────

// newFakeXetClient builds a client whose helper is this test binary in the
// requested fake mode. The marker file records the fake's lifecycle events.
func newFakeXetClient(t *testing.T, mode string, mutate func(*xetHelperClientOptions)) (*xetHelperClient, string) {
	t.Helper()
	executable, err := os.Executable()
	if err != nil {
		t.Fatalf("resolve the test executable: %v", err)
	}
	marker := filepath.Join(t.TempDir(), "helper-marker")
	opts := xetHelperClientOptions{
		Executable:       executable,
		ClientVersion:    "test",
		Auth:             xetAuthDescriptor{casURL: fakeXetCASURL, token: fakeXetToken, expiresAt: time.Now().Add(time.Hour).Unix()},
		HandshakeTimeout: 5 * time.Second,
		CancelTimeout:    300 * time.Millisecond,
		ShutdownTimeout:  5 * time.Second,
		KillTimeout:      5 * time.Second,
		WriteTimeout:     5 * time.Second,
		MaxLineBytes:     xetControlMaxLineBytes,
		StderrLimit:      1024,
		// Env is the complete child environment: keep the parent's and select
		// the fake helper on top, exactly like an inherited environment.
		Env: append(os.Environ(),
			xetFakeHelperEnv+"=1",
			xetFakeModeEnv+"="+mode,
			xetFakeMarkerEnv+"="+marker,
		),
	}
	if mutate != nil {
		mutate(&opts)
	}
	client, err := newXetHelperClient(opts)
	if err != nil {
		t.Fatalf("new xet helper client: %v", err)
	}
	t.Cleanup(func() { _ = client.Close(context.Background()) })
	return client, marker
}

// fakeXetTransferRequest is one gapped assignment over a preallocated 16-byte
// staging payload.
func fakeXetTransferRequest(t *testing.T) xetTransferRequest {
	t.Helper()
	staging := filepath.Join(t.TempDir(), "model.bin.incomplete")
	if err := os.WriteFile(staging, make([]byte, 16), 0o644); err != nil {
		t.Fatalf("create the staging payload: %v", err)
	}
	return xetTransferRequest{
		Descriptor: xetFileDescriptor{
			fileID:        xetTestFileID,
			size:          16,
			commit:        xetTestCommit,
			authRoute:     xetTestAuthRoute,
			resolveOrigin: xetOrigin(xetTestResolveURL),
		},
		Staging: staging,
		Size:    16,
		Units:   []xetUnit{{Start: 0, End: 7}, {Start: 12, End: 15}},
	}
}

// waitXetMarker waits until the marker file contains text.
func waitXetMarker(t *testing.T, marker, text string) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if data, err := os.ReadFile(marker); err == nil && strings.Contains(string(data), text) {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	data, _ := os.ReadFile(marker)
	t.Fatalf("marker %s never contained %q; content: %s", filepath.Base(marker), text, data)
}

// fakeRecordedStarts returns the unit assignments of every start_transfer the
// fake received, in order.
func fakeRecordedStarts(t *testing.T, marker string) [][]xetWireUnit {
	t.Helper()
	data, err := os.ReadFile(marker)
	if err != nil {
		t.Fatalf("read the marker: %v", err)
	}
	var out [][]xetWireUnit
	for _, line := range strings.Split(string(data), "\n") {
		if !strings.HasPrefix(line, "start:") {
			continue
		}
		var units []xetWireUnit
		if err := json.Unmarshal([]byte(strings.TrimPrefix(line, "start:")), &units); err != nil {
			t.Fatalf("parse a recorded start: %v", err)
		}
		out = append(out, units)
	}
	return out
}

// assertXetClientStopped proves every goroutine the client owns is gone: the
// process was reaped and both pipe readers finished.
func assertXetClientStopped(t *testing.T, client *xetHelperClient) {
	t.Helper()
	client.mu.Lock()
	process := client.proc
	client.mu.Unlock()
	if process == nil {
		return
	}
	for name, done := range map[string]chan struct{}{
		"process": process.waitDone,
		"reader":  process.readerDone,
		"stderr":  process.stderrDone,
		"writer":  process.writerDone,
	} {
		if done == nil {
			continue
		}
		select {
		case <-done:
		case <-time.After(10 * time.Second):
			t.Fatalf("%s goroutine did not stop", name)
		}
	}
}

// killXetHelper deterministically ends the helper as an external death would:
// the process is killed and its reaper observed, so the client's session
// failure is recorded before the caller continues.
func killXetHelper(t *testing.T, client *xetHelperClient) {
	t.Helper()
	client.mu.Lock()
	process := client.proc
	client.mu.Unlock()
	if process == nil {
		t.Fatal("the helper was never spawned")
	}
	process.kill()
	select {
	case <-process.waitDone:
	case <-time.After(10 * time.Second):
		t.Fatal("the helper did not die")
	}
}

// assertFakeUnitBytes checks that the fake wrote its 0x5A pattern exactly
// inside the given units.
func assertFakeUnitBytes(t *testing.T, staging string, units []xetUnit) {
	t.Helper()
	data, err := os.ReadFile(staging)
	if err != nil {
		t.Fatalf("read the staging payload: %v", err)
	}
	for _, u := range units {
		for i := u.Start; i <= u.End; i++ {
			if data[i] != 0x5A {
				t.Fatalf("byte %d = %#x, want the helper's 0x5A", i, data[i])
			}
		}
	}
}

func wireUnits(units []xetWireUnit) []xetUnit {
	out := make([]xetUnit, len(units))
	for i, u := range units {
		out[i] = xetUnit{Start: u.Start, End: u.End}
	}
	return out
}

// ── Executable path ────────────────────────────────────────────────────

func TestXetClientRequiresAnExplicitExecutablePath(t *testing.T) {
	options := func(executable string) xetHelperClientOptions {
		return xetHelperClientOptions{
			Executable:       executable,
			Auth:             xetAuthDescriptor{casURL: fakeXetCASURL, token: fakeXetToken, expiresAt: time.Now().Add(time.Hour).Unix()},
			HandshakeTimeout: time.Second,
		}
	}
	for _, path := range []string{"", "hfdesk-xet", "./hfdesk-xet", "relative/hfdesk-xet"} {
		client, err := newXetHelperClient(options(path))
		if err != nil {
			t.Fatalf("path %q: construction: %v", path, err)
		}
		capability, probeErr := client.probe(context.Background())
		if probeErr == nil {
			t.Errorf("path %q: probe error = nil, want an explicit-path rejection", path)
		}
		if capability != xetHelperUnavailable {
			t.Errorf("path %q: capability = %v, want unavailable", path, capability)
		}
		client.mu.Lock()
		spawned := client.proc != nil
		client.mu.Unlock()
		if spawned {
			t.Errorf("path %q: a helper process was spawned", path)
		}
	}

	// An absent absolute executable is a capability miss, not a hard error.
	client, err := newXetHelperClient(options(filepath.Join(t.TempDir(), "no-helper")))
	if err != nil {
		t.Fatalf("construction: %v", err)
	}
	capability, probeErr := client.probe(context.Background())
	if probeErr != nil || capability != xetHelperUnavailable {
		t.Fatalf("missing executable: capability = %v, error = %v; want unavailable and no error", capability, probeErr)
	}

	// A directory is not an executable.
	client, err = newXetHelperClient(options(t.TempDir()))
	if err != nil {
		t.Fatalf("construction: %v", err)
	}
	if _, probeErr := client.probe(context.Background()); probeErr == nil {
		t.Fatal("a directory was accepted as the helper executable")
	}
}

// ── Handshake and capability ──────────────────────────────────────────

func TestXetClientHandshakeAndShutdown(t *testing.T) {
	client, marker := newFakeXetClient(t, "success", nil)
	capability, err := client.probe(context.Background())
	if err != nil || capability != xetHelperCompatible {
		t.Fatalf("probe = %v, %v; want compatible", capability, err)
	}
	if err := client.Close(context.Background()); err != nil {
		t.Fatalf("close: %v", err)
	}
	waitXetMarker(t, marker, "shutdown")
	assertXetClientStopped(t, client)
}

func TestXetClientProtocolMismatchIsACapabilityMiss(t *testing.T) {
	client, _ := newFakeXetClient(t, "mismatch", nil)

	var heads atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodHead {
			heads.Add(1)
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()

	backend, desc, err := chooseXetBackend(context.Background(), server.Client(), "", server.URL+"/resolve", xetTestCommit, 64, client.probe)
	if err != nil || backend != transferBackendHTTP || desc != nil {
		t.Fatalf("chooseXetBackend = %v, %+v, %v; want the HTTP fallback", backend, desc, err)
	}
	if heads.Load() != 0 {
		t.Fatalf("metadata requests = %d, want 0 for an incompatible helper", heads.Load())
	}
	// The capability miss is typed and sticky, never a silent continue.
	if err := client.start(context.Background()); !errors.Is(err, errXetHelperIncompatible) {
		t.Fatalf("start error = %v, want errXetHelperIncompatible", err)
	}
}

func TestXetClientHandshakeRejectIsACapabilityMiss(t *testing.T) {
	client, _ := newFakeXetClient(t, "handshake_version_mismatch", nil)
	capability, err := client.probe(context.Background())
	if err != nil || capability != xetHelperIncompatible {
		t.Fatalf("probe = %v, %v; want incompatible and no error", capability, err)
	}
}

func TestXetClientProtocolViolationsAreClassified(t *testing.T) {
	for _, mode := range []string{"no_hello", "malformed_hello", "oversize_hello", "handshake_ok_wrong_protocol"} {
		t.Run(mode, func(t *testing.T) {
			client, _ := newFakeXetClient(t, mode, func(o *xetHelperClientOptions) {
				if mode == "oversize_hello" {
					o.MaxLineBytes = 512
					o.Env = append(o.Env, xetFakeOversizeEnv+"=4096")
				}
			})
			err := client.start(context.Background())
			if !errors.Is(err, errXetHelperProtocol) {
				t.Fatalf("start error = %v, want a classified protocol error", err)
			}
			assertXetClientStopped(t, client)
		})
	}

	t.Run("malformed_after_handshake", func(t *testing.T) {
		client, _ := newFakeXetClient(t, "malformed", nil)
		if err := client.start(context.Background()); err != nil {
			t.Fatalf("start: %v", err)
		}
		err := client.Transfer(context.Background(), fakeXetTransferRequest(t), func(xetUnit) error { return nil })
		if !errors.Is(err, errXetHelperProtocol) {
			t.Fatalf("transfer error = %v, want a classified protocol error", err)
		}
	})

	t.Run("truncated_after_handshake", func(t *testing.T) {
		client, _ := newFakeXetClient(t, "truncated", nil)
		if err := client.start(context.Background()); err != nil {
			t.Fatalf("start: %v", err)
		}
		err := client.Transfer(context.Background(), fakeXetTransferRequest(t), func(xetUnit) error { return nil })
		if !errors.Is(err, errXetHelperProtocol) {
			t.Fatalf("transfer error = %v, want a classified truncated-stream error", err)
		}
	})
}

// A fully received handshake message is queued before the reader can classify
// a later stream failure. The buffered message must not be lost to the
// concurrent session error, and the failure must still surface on the next
// read: a truncated stream is never a successful session.
func TestXetClientBufferedHandshakeMessageWinsOverSessionFailure(t *testing.T) {
	client, err := newXetHelperClient(xetHelperClientOptions{})
	if err != nil {
		t.Fatalf("new client: %v", err)
	}
	protocol := xetControlProtocolVersion
	client.handshakeCh <- xetHelperMessage{Type: "handshake_ok", Protocol: &protocol}
	client.failSession(newXetProtocolError("truncated helper message at end of stream"))

	msg, err := client.nextHandshakeMessage(context.Background())
	if err != nil || msg.Type != "handshake_ok" {
		t.Fatalf("first read = %+v, %v; want the buffered handshake_ok", msg, err)
	}
	if _, err := client.nextHandshakeMessage(context.Background()); !errors.Is(err, errXetHelperProtocol) {
		t.Fatalf("second read = %v, want the classified session failure", err)
	}
}

// The control writer is closed by a session failure while a line is in
// flight. The generic closed-writer error must not replace the classified
// cause that closed it.
func TestXetClientClosedWriterKeepsRecordedSessionFailure(t *testing.T) {
	client, err := newXetHelperClient(xetHelperClientOptions{})
	if err != nil {
		t.Fatalf("new client: %v", err)
	}
	process := &xetHelperProcess{
		cmd:        &exec.Cmd{}, // no Process: kill is a no-op
		writeCh:    make(chan xetWriteRequest),
		stopWrites: make(chan struct{}),
	}
	client.proc = process // set before the client is shared with the goroutine
	protocolErr := newXetProtocolError("helper message is not valid JSON")
	go func() {
		req := <-process.writeCh
		// The session fails after the line was handed to the writer; the
		// writer reports the closed stdin for it.
		client.failSession(protocolErr)
		req.done <- errXetHelperClosed
	}()
	if err := client.sendMessage(xetWireShutdown{Type: "shutdown"}); !errors.Is(err, errXetHelperProtocol) {
		t.Fatalf("send error = %v, want the recorded protocol failure", err)
	}
}

func TestXetClientHandshakeTimeoutIsBounded(t *testing.T) {
	client, _ := newFakeXetClient(t, "silent", func(o *xetHelperClientOptions) {
		o.HandshakeTimeout = 200 * time.Millisecond
	})
	start := time.Now()
	err := client.start(context.Background())
	if !errors.Is(err, errXetHelperProtocol) {
		t.Fatalf("start error = %v, want a classified handshake timeout", err)
	}
	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Fatalf("handshake wait was not bounded: %s", elapsed)
	}
	assertXetClientStopped(t, client)
}

// The handshake budget covers its write too: a helper that stopped reading
// must not extend the start past HandshakeTimeout through the generic write
// bound.
func TestXetClientHandshakeWriteIsBoundedByItsContext(t *testing.T) {
	client, err := newXetHelperClient(xetHelperClientOptions{
		HandshakeTimeout: 100 * time.Millisecond,
		WriteTimeout:     10 * time.Second,
	})
	if err != nil {
		t.Fatalf("new client: %v", err)
	}
	process := &xetHelperProcess{
		cmd:        &exec.Cmd{}, // no Process: kill is a no-op
		writeCh:    make(chan xetWriteRequest),
		stopWrites: make(chan struct{}),
	}
	client.mu.Lock()
	client.proc = process
	client.mu.Unlock()
	protocol := xetControlProtocolVersion
	client.handshakeCh <- xetHelperMessage{Type: "hello", Protocol: &protocol}

	start := time.Now()
	err = client.handshake(context.Background())
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("handshake took %s, want it bounded by the handshake timeout", elapsed)
	}
	if !errors.Is(err, errXetHelperProtocol) {
		t.Fatalf("handshake error = %v, want the classified handshake timeout", err)
	}
}

// An expiry after the handshake write was handed off must stop the helper
// through the existing bounded kill instead of leaving a blocked writer.
func TestXetClientHandshakeWriteExpiryStopsTheHelper(t *testing.T) {
	client, err := newXetHelperClient(xetHelperClientOptions{
		HandshakeTimeout: 100 * time.Millisecond,
		WriteTimeout:     10 * time.Second,
		KillTimeout:      time.Second,
	})
	if err != nil {
		t.Fatalf("new client: %v", err)
	}
	process := &xetHelperProcess{
		cmd:        &exec.Cmd{},
		writeCh:    make(chan xetWriteRequest),
		stopWrites: make(chan struct{}),
	}
	accepted := make(chan struct{})
	released := make(chan struct{})
	go func() {
		defer close(released)
		var req xetWriteRequest
		select {
		case req = <-process.writeCh:
			close(accepted)
		case <-process.stopWrites:
			// The expiry fired before the writer accepted the line: there is
			// no in-flight write to release.
			return
		}
		<-process.stopWrites // the bounded cleanup releases the write
		req.done <- errors.New("write interrupted by the kill")
	}()
	client.mu.Lock()
	client.proc = process
	client.mu.Unlock()
	protocol := xetControlProtocolVersion
	client.handshakeCh <- xetHelperMessage{Type: "hello", Protocol: &protocol}

	start := time.Now()
	err = client.handshake(context.Background())
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("handshake took %s with an expired handshake budget, want the bounded cleanup", elapsed)
	}
	if !errors.Is(err, errXetHelperProtocol) {
		t.Fatalf("handshake error = %v, want the classified handshake timeout", err)
	}
	select {
	case <-accepted:
	case <-time.After(10 * time.Second):
		t.Fatal("the fake writer never accepted the handshake: no write was in flight")
	}
	select {
	case <-process.stopWrites:
	default:
		t.Fatal("the helper was not stopped after the handshake write expired")
	}
	select {
	case <-released:
	case <-time.After(10 * time.Second):
		t.Fatal("the handed-off write was never released")
	}
}

// A reply that already arrived is not lost when the session fails just after
// the handshake write completed: the write's session error surfaces only after
// the buffered message was considered.
func TestXetClientHandshakeCompletedWriteKeepsABufferedReply(t *testing.T) {
	client, err := newXetHelperClient(xetHelperClientOptions{
		HandshakeTimeout: 5 * time.Second,
		WriteTimeout:     5 * time.Second,
	})
	if err != nil {
		t.Fatalf("new client: %v", err)
	}
	process := &xetHelperProcess{
		cmd:        &exec.Cmd{},
		writeCh:    make(chan xetWriteRequest),
		stopWrites: make(chan struct{}),
	}
	go func() {
		req := <-process.writeCh
		protocol := xetControlProtocolVersion
		client.handshakeCh <- xetHelperMessage{Type: "handshake_ok", Protocol: &protocol}
		client.failSession(newXetProtocolError("truncated helper message at end of stream"))
		req.done <- nil // the write itself completed
	}()
	client.mu.Lock()
	client.proc = process
	client.mu.Unlock()
	protocol := xetControlProtocolVersion
	client.handshakeCh <- xetHelperMessage{Type: "hello", Protocol: &protocol}

	if err := client.handshake(context.Background()); err != nil {
		t.Fatalf("handshake = %v, want the buffered handshake_ok", err)
	}
}

// The handshake write deadline can expire after the helper read the handshake
// and queued handshake_ok but before the writer reported the write. The queued
// reply must not turn the expired write into a successful handshake: the
// timeout is the outcome. (A completed write keeps its reply - see above.)
func TestXetClientHandshakeDeadlineDoesNotAcceptABufferedReply(t *testing.T) {
	client, err := newXetHelperClient(xetHelperClientOptions{
		HandshakeTimeout: 100 * time.Millisecond,
		WriteTimeout:     10 * time.Second,
		KillTimeout:      time.Second,
	})
	if err != nil {
		t.Fatalf("new client: %v", err)
	}
	process := &xetHelperProcess{
		cmd: &exec.Cmd{}, // no Process: kill is a no-op
		// Buffered so the handshake line is always handed off; the fake
		// writer keeps it pending past the deadline.
		writeCh:    make(chan xetWriteRequest, 1),
		stopWrites: make(chan struct{}),
	}
	queued := make(chan struct{})
	release := make(chan struct{})
	released := make(chan struct{})
	go func() {
		defer close(released)
		// The helper read the handshake and queued handshake_ok; the write
		// itself never completes before the handshake deadline.
		protocol := xetControlProtocolVersion
		client.handshakeCh <- xetHelperMessage{Type: "handshake_ok", Protocol: &protocol}
		close(queued)
		req := <-process.writeCh
		<-release
		req.done <- nil
	}()
	client.mu.Lock()
	client.proc = process
	client.mu.Unlock()
	protocol := xetControlProtocolVersion
	client.handshakeCh <- xetHelperMessage{Type: "hello", Protocol: &protocol}
	<-queued // the reply is buffered before the write deadline can expire

	err = client.handshake(context.Background())
	if !errors.Is(err, errXetHelperProtocol) {
		t.Fatalf("handshake error = %v, want the classified handshake timeout", err)
	}
	// The deadline ended the wait, not a completed write: the fake writer is
	// still holding it.
	select {
	case <-released:
		t.Fatal("the fake writer completed the write before teardown")
	default:
	}
	close(release)
	select {
	case <-released:
	case <-time.After(10 * time.Second):
		t.Fatal("the fake writer did not finish")
	}
}

// ── Transfers ─────────────────────────────────────────────────────────

func TestXetClientTransferSuccess(t *testing.T) {
	client, marker := newFakeXetClient(t, "success", nil)
	req := fakeXetTransferRequest(t)
	var reported []xetUnit
	if err := client.Transfer(context.Background(), req, func(u xetUnit) error {
		reported = append(reported, u)
		return nil
	}); err != nil {
		t.Fatalf("Transfer: %v", err)
	}
	if !slices.Equal(reported, req.Units) {
		t.Fatalf("reported units = %v, want %v", reported, req.Units)
	}
	assertFakeUnitBytes(t, req.Staging, req.Units)
	starts := fakeRecordedStarts(t, marker)
	if len(starts) != 1 || !slices.Equal(wireUnits(starts[0]), req.Units) {
		t.Fatalf("helper assignments = %v, want %v", starts, req.Units)
	}
	if err := client.Close(context.Background()); err != nil {
		t.Fatalf("close: %v", err)
	}
	assertXetClientStopped(t, client)
}

// fakeHugeXetTransferRequest is an assignment of count one-byte units over a
// payload of exactly count bytes, so the frame cost grows with the unit count.
func fakeHugeXetTransferRequest(t *testing.T, count int) xetTransferRequest {
	t.Helper()
	staging := filepath.Join(t.TempDir(), "model.bin.incomplete")
	if err := os.WriteFile(staging, make([]byte, count), 0o644); err != nil {
		t.Fatalf("create the staging payload: %v", err)
	}
	units := make([]xetUnit, count)
	for i := range units {
		units[i] = xetUnit{Start: int64(i), End: int64(i)}
	}
	return xetTransferRequest{
		Descriptor: xetFileDescriptor{
			fileID:        xetTestFileID,
			size:          int64(count),
			commit:        xetTestCommit,
			authRoute:     xetTestAuthRoute,
			resolveOrigin: xetOrigin(xetTestResolveURL),
		},
		Staging: staging,
		Size:    int64(count),
		Units:   units,
	}
}

// TestXetClientDeliversAHugeAssignmentInBoundedBatches drives an assignment far
// beyond one control line through the fake helper: every message stays within
// the line bound, the batches concatenate to the exact assignment in order, and
// the helper completes the transfer only after the last batch.
func TestXetClientDeliversAHugeAssignmentInBoundedBatches(t *testing.T) {
	const count = 5000
	client, marker := newFakeXetClient(t, "batch_success", nil)
	req := fakeHugeXetTransferRequest(t, count)
	var reported []xetUnit
	if err := client.Transfer(context.Background(), req, func(u xetUnit) error {
		reported = append(reported, u)
		return nil
	}); err != nil {
		t.Fatalf("Transfer: %v", err)
	}
	if !slices.Equal(reported, req.Units) {
		t.Fatalf("reported %d units, want the exact %d-unit assignment", len(reported), count)
	}
	// Every reported unit was actually written into the staging payload: the
	// success above is not a zeroed staging file.
	staged, err := os.ReadFile(req.Staging)
	if err != nil {
		t.Fatalf("read the staging payload: %v", err)
	}
	if want := bytes.Repeat([]byte{0x5A}, count); !bytes.Equal(staged, want) {
		written := 0
		for _, b := range staged {
			if b == 0x5A {
				written++
			}
		}
		t.Fatalf("staged payload holds %d of %d written units", written, count)
	}
	data, err := os.ReadFile(marker)
	if err != nil {
		t.Fatalf("read the marker: %v", err)
	}
	var batches [][]xetWireUnit
	var lineLens []int
	var declaredTotal int
	for _, line := range strings.Split(string(data), "\n") {
		switch {
		case strings.HasPrefix(line, "start:"), strings.HasPrefix(line, "continue:"):
			raw := line[strings.IndexByte(line, ':')+1:]
			var units []xetWireUnit
			if err := json.Unmarshal([]byte(raw), &units); err != nil {
				t.Fatalf("parse %q: %v", line, err)
			}
			batches = append(batches, units)
		case strings.HasPrefix(line, "line-len:"):
			n, _ := strconv.Atoi(strings.TrimPrefix(line, "line-len:"))
			lineLens = append(lineLens, n)
		case strings.HasPrefix(line, "batch:"):
			var got, total int
			if _, err := fmt.Sscanf(strings.TrimPrefix(line, "batch:"), "%d/%d", &got, &total); err == nil {
				declaredTotal = total
			}
		}
	}
	if len(batches) < 2 {
		t.Fatalf("assignment was sent in %d message(s), want it batched", len(batches))
	}
	if declaredTotal != count {
		t.Fatalf("declared unit total = %d, want %d", declaredTotal, count)
	}
	var seen []xetWireUnit
	for i, batch := range batches {
		if len(batch) == 0 {
			t.Fatalf("batch %d is empty", i)
		}
		seen = append(seen, batch...)
	}
	if !slices.Equal(wireUnits(seen), req.Units) {
		t.Fatalf("batches cover %d units, want the exact %d-unit assignment in order", len(seen), count)
	}
	if len(lineLens) != len(batches) {
		t.Fatalf("recorded %d line lengths for %d assignment messages", len(lineLens), len(batches))
	}
	for i, n := range lineLens {
		if n > xetControlMaxLineBytes {
			t.Fatalf("assignment message %d is %d bytes, over the %d-byte line bound", i, n, xetControlMaxLineBytes)
		}
	}
	if err := client.Close(context.Background()); err != nil {
		t.Fatalf("close: %v", err)
	}
	assertXetClientStopped(t, client)
}

// TestXetBatchUnitsRespectsTheLineBoundAtTheWireBounds packs a worst-case
// assignment - maximum auth values, a long staging path and offsets near the
// int64 range - and re-encodes every produced batch: each message must stay
// within the line bound and the batches must cover the assignment exactly.
func TestXetBatchUnitsRespectsTheLineBoundAtTheWireBounds(t *testing.T) {
	const casPrefix = "https://cas.example.test/"
	auth := xetAuthDescriptor{
		casURL:    casPrefix + strings.Repeat("c", xetControlMaxCASURL-len(casPrefix)),
		token:     strings.Repeat("k", xetControlMaxAuthToken),
		expiresAt: time.Now().Add(time.Hour).Unix(),
	}
	staging := filepath.Join(t.TempDir(), strings.Repeat("s", 256), "model.bin.incomplete")
	const size = int64(1) << 62
	const count = 4000
	units := make([]xetUnit, count)
	for i := range units {
		start := int64(i) * (size / count)
		units[i] = xetUnit{Start: start, End: start + 1023}
	}
	transferID := strings.Repeat("t", xetControlMaxTransferID)
	fileID := strings.Repeat("f", xetControlMaxFileID)
	batches, ok := xetBatchUnits(units, transferID, fileID, size, staging, auth, xetControlMaxLineBytes)
	if !ok || len(batches) < 2 {
		t.Fatalf("batches = %d, ok = %v; want a bounded split", len(batches), ok)
	}
	var seen []xetUnit
	for i, batch := range batches {
		seen = append(seen, batch...)
		var line []byte
		var err error
		if i == 0 {
			line, err = json.Marshal(xetWireStartTransfer{
				Type:        "start_transfer",
				TransferID:  transferID,
				XetFileID:   strings.Repeat("f", xetControlMaxFileID),
				Size:        size,
				Units:       xetWireUnits(batch),
				UnitTotal:   count,
				StagingPath: staging,
				Auth:        xetWireAuth{CASURL: auth.casURL, AccessToken: auth.token, ExpiresAt: auth.expiresAt},
			})
		} else {
			line, err = json.Marshal(xetWireContinueTransfer{Type: "continue_transfer", TransferID: transferID, Units: xetWireUnits(batch)})
		}
		if err != nil {
			t.Fatalf("encode batch %d: %v", i, err)
		}
		if len(line) > xetControlMaxLineBytes {
			t.Fatalf("batch %d is %d bytes, over the %d-byte line bound", i, len(line), xetControlMaxLineBytes)
		}
	}
	if !slices.Equal(seen, units) {
		t.Fatalf("batches cover %d units, want the exact %d in order", len(seen), count)
	}
}

// TestXetBatchUnitsSizesTheStartFrameWithTheFullUnitTotal pins that the first
// frame is measured with the assignment's real unit_total. The base is measured
// on an empty units template, so a zero default would undercount the count's
// digits and accept a frame the helper would reject as oversized.
func TestXetBatchUnitsSizesTheStartFrameWithTheFullUnitTotal(t *testing.T) {
	const count = 4000 // a multi-digit unit_total
	auth := xetAuthDescriptor{
		casURL:    "https://cas.example.test/xet",
		token:     fakeXetToken,
		expiresAt: time.Now().Add(time.Hour).Unix(),
	}
	staging := filepath.Join(string(filepath.Separator), strings.Repeat("s", 900), "model.bin.incomplete")
	transferID := "t-4242-7"
	fileID := strings.Repeat("a", 64)
	units := make([]xetUnit, count)
	for i := range units {
		units[i] = xetUnit{Start: int64(i), End: int64(i)}
	}
	exact := xetStartFrameLenFor(transferID, fileID, count, staging, auth, count, xetWireUnits(units[:1]))

	// Exactly at the limit the one-unit start frame fits.
	batches, ok := xetBatchUnits(units, transferID, fileID, count, staging, auth, exact)
	if !ok {
		t.Fatalf("no batch at the exact one-unit limit of %d bytes", exact)
	}
	if len(batches[0]) != 1 {
		t.Fatalf("first batch holds %d units, want exactly the 1 unit that fits %d bytes", len(batches[0]), exact)
	}
	// The frame the client actually sends is exactly that long.
	line, err := json.Marshal(xetWireStartTransfer{
		Type:        "start_transfer",
		TransferID:  transferID,
		XetFileID:   fileID,
		Size:        count,
		Units:       xetWireUnits(batches[0]),
		UnitTotal:   count,
		StagingPath: staging,
		Auth:        xetWireAuth{CASURL: auth.casURL, AccessToken: auth.token, ExpiresAt: auth.expiresAt},
	})
	if err != nil {
		t.Fatalf("encode the first frame: %v", err)
	}
	if len(line) != exact {
		t.Fatalf("first frame is %d bytes, want the %d-byte estimate", len(line), exact)
	}
	// One byte less: even the single unit no longer fits.
	if batches, ok := xetBatchUnits(units, transferID, fileID, count, staging, auth, exact-1); ok {
		t.Fatalf("batches = %d, ok = true; want no batch one byte under the one-unit frame", len(batches))
	}
}

// TestXetBatchUnitsSizesLiveBatchesWithTheirRealIDs pins that produced batches
// are measured with the identities they will actually carry. A live assignment
// knows its short transfer and file ids; only the pre-assignment estimate, which
// has none yet, may probe them at their wire bounds.
func TestXetBatchUnitsSizesLiveBatchesWithTheirRealIDs(t *testing.T) {
	const count = 5000
	auth := xetAuthDescriptor{
		casURL:    "https://cas.example.test/xet",
		token:     fakeXetToken,
		expiresAt: time.Now().Add(time.Hour).Unix(),
	}
	staging := filepath.Join(t.TempDir(), "model.bin.incomplete")
	transferID := "t-1-1"
	fileID := "abcdef"
	units := make([]xetUnit, count)
	for i := range units {
		units[i] = xetUnit{Start: int64(i), End: int64(i)}
	}
	const want = 8
	exact := xetStartFrameLenFor(transferID, fileID, count, staging, auth, count, xetWireUnits(units[:want]))
	batches, ok := xetBatchUnits(units, transferID, fileID, count, staging, auth, exact)
	if !ok {
		t.Fatalf("no batch at the exact %d-unit limit of %d bytes", want, exact)
	}
	if len(batches[0]) != want {
		t.Fatalf("first batch holds %d units, want the %d that fit with the real ids", len(batches[0]), want)
	}
	placeholder := xetStartFrameLenFor(
		strings.Repeat("t", xetControlMaxTransferID),
		strings.Repeat("f", xetControlMaxFileID),
		count, staging, auth, count, xetWireUnits(units[:want]))
	if placeholder <= exact {
		t.Fatalf("worst-case ids measure %d bytes, real ids %d; want the placeholder estimate to be longer", placeholder, exact)
	}
}

// TestXetBatchUnitsSplitsALargeAssignmentWithoutCopyingIt proves the batches of
// a large assignment are consecutive windows of the transfer-owned array, not
// one full-size copy per batch, so retained memory stays the assignment plus one
// header per batch.
func TestXetBatchUnitsSplitsALargeAssignmentWithoutCopyingIt(t *testing.T) {
	const count = 10000
	units := make([]xetUnit, count)
	for i := range units {
		units[i] = xetUnit{Start: int64(i) * 4, End: int64(i)*4 + 3}
	}
	auth := xetAuthDescriptor{casURL: "https://cas.example.test/xet", token: fakeXetToken, expiresAt: 1}
	staging := filepath.Join(string(filepath.Separator), "srv", "cache", "model.bin.incomplete")

	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	batches, ok := xetBatchUnits(units, "t-1", "f-1", count*4, staging, auth, 512)
	runtime.ReadMemStats(&after)
	if !ok || len(batches) < 100 {
		t.Fatalf("batches = %d, ok = %v; want the large assignment finely split", len(batches), ok)
	}
	offset := 0
	for i, batch := range batches {
		if len(batch) == 0 {
			t.Fatalf("batch %d is empty", i)
		}
		if &batch[0] != &units[offset] {
			t.Fatalf("batch %d starts at offset %d, want the assignment's own unit %d", i, batch[0].Start, units[offset].Start)
		}
		offset += len(batch)
	}
	if offset != count {
		t.Fatalf("batches cover %d units, want %d", offset, count)
	}
	// A copy-per-batch implementation allocates the whole assignment for every
	// batch (tens of MB here); windows allocate only the batch headers.
	if allocated := after.TotalAlloc - before.TotalAlloc; allocated > 8<<20 {
		t.Fatalf("batching allocated %d bytes, want no per-batch copy of the assignment", allocated)
	}
}

func TestXetClientConcurrentTransfers(t *testing.T) {
	client, _ := newFakeXetClient(t, "success", nil)
	requests := []xetTransferRequest{fakeXetTransferRequest(t), fakeXetTransferRequest(t)}
	errs := make(chan error, len(requests))
	for i := range requests {
		go func(i int) {
			errs <- client.Transfer(context.Background(), requests[i], func(xetUnit) error { return nil })
		}(i)
	}
	for range requests {
		select {
		case err := <-errs:
			if err != nil {
				t.Errorf("concurrent transfer: %v", err)
			}
		case <-time.After(15 * time.Second):
			t.Fatal("a concurrent transfer did not finish")
		}
	}
}

func TestXetClientRejectsDuplicateAndUnknownUnitEvents(t *testing.T) {
	for _, mode := range []string{"duplicate_unit", "unknown_unit"} {
		t.Run(mode, func(t *testing.T) {
			client, _ := newFakeXetClient(t, mode, nil)
			err := client.Transfer(context.Background(), fakeXetTransferRequest(t), func(xetUnit) error { return nil })
			if !errors.Is(err, errXetHelperProtocol) {
				t.Fatalf("transfer error = %v, want a classified protocol error", err)
			}
			if err := client.Close(context.Background()); err != nil {
				t.Fatalf("close: %v", err)
			}
			assertXetClientStopped(t, client)
		})
	}
}

func TestXetClientHelperErrorIsReturned(t *testing.T) {
	client, _ := newFakeXetClient(t, "error_event", nil)
	err := client.Transfer(context.Background(), fakeXetTransferRequest(t), func(xetUnit) error { return nil })
	var helperErr *xetHelperError
	if !errors.As(err, &helperErr) || helperErr.class != "integrity" {
		t.Fatalf("transfer error = %v, want the helper's integrity error", err)
	}
}

// A helper rejection issued before any worker started is its own outcome: the
// class stays in the message, but the error unwraps only to the pre-start
// classification so dispatch can retry the same file over HTTP.
func TestXetClientPreStartRejectionIsDistinct(t *testing.T) {
	client, _ := newFakeXetClient(t, "pre_start_error", nil)
	err := client.Transfer(context.Background(), fakeXetTransferRequest(t), func(xetUnit) error { return nil })
	if err == nil || !errors.Is(err, errXetPreStart) {
		t.Fatalf("transfer error = %v, want the pre-start outcome", err)
	}
	if errors.Is(err, errXetHelperReported) {
		t.Fatalf("pre-start error = %v, must not be the started-transfer classification", err)
	}
	if !strings.Contains(err.Error(), "unsupported") {
		t.Fatalf("pre-start error = %v, want the helper's class retained", err)
	}
}

// The counterpart: a worker that already started keeps its ordinary
// classified terminal error, so dispatch never falls back to HTTP for it.
func TestXetClientStartedWorkerFailureIsTerminal(t *testing.T) {
	client, _ := newFakeXetClient(t, "error_event", nil)
	err := client.Transfer(context.Background(), fakeXetTransferRequest(t), func(xetUnit) error { return nil })
	if err == nil || errors.Is(err, errXetPreStart) {
		t.Fatalf("transfer error = %v, want a terminal error, not a pre-start outcome", err)
	}
	if !errors.Is(err, errXetHelperReported) {
		t.Fatalf("transfer error = %v, want the helper classification", err)
	}
}

// A helper can pass the probe and still die before the assignment is sent.
// The transfer never reaches the helper and is a pre-start outcome.
func TestXetClientSessionDeathBeforeAssignmentIsPreStart(t *testing.T) {
	client, marker := newFakeXetClient(t, "success", nil)
	if _, err := client.probe(context.Background()); err != nil {
		t.Fatalf("probe: %v", err)
	}
	killXetHelper(t, client)
	err := client.Transfer(context.Background(), fakeXetTransferRequest(t), func(xetUnit) error { return nil })
	if err == nil || !errors.Is(err, errXetPreStart) {
		t.Fatalf("transfer error = %v, want the pre-start outcome", err)
	}
	if starts := fakeRecordedStarts(t, marker); len(starts) != 0 {
		t.Fatalf("helper assignments = %v, want none", starts)
	}
}

// waitXetTransferRegistered waits until Transfer passed every session check
// and registered its assignment, i.e. it is about to write start_transfer.
func waitXetTransferRegistered(t *testing.T, client *xetHelperClient) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		client.mu.Lock()
		registered := len(client.transfers) == 1
		client.mu.Unlock()
		if registered {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("the transfer was never registered")
		}
		time.Sleep(time.Millisecond)
	}
}

// The session can also fail after Transfer's own checks but before the
// assignment line was handed to the writer. No worker can have started, so the
// outcome stays the pre-start one the dispatcher may retry over HTTP - never
// the raw session error.
func TestXetClientPreStartWriteRejectionKeepsTheHTTPOutcome(t *testing.T) {
	client := newBareXetClient(t)
	process := &xetHelperProcess{
		cmd:        &exec.Cmd{}, // no Process: kill is a no-op
		writeCh:    make(chan xetWriteRequest),
		stopWrites: make(chan struct{}),
		stderrSink: newXetRedactedSink(1024, nil),
	}
	client.proc = process // set before the client is shared with the goroutine
	client.started = true // the start gate is not what this test exercises

	req := fakeXetTransferRequest(t)
	errs := make(chan error, 1)
	go func() {
		errs <- client.Transfer(context.Background(), req, func(xetUnit) error { return nil })
	}()

	// Wait for the registration: Transfer passed every session check and is
	// about to write start_transfer. Nobody accepts from writeCh, so the
	// failure below is observed before the handoff.
	waitXetTransferRegistered(t, client)
	client.failSession(&xetHelperExitError{status: "exit code 7"})

	select {
	case err := <-errs:
		if !errors.Is(err, errXetPreStart) {
			t.Fatalf("transfer error = %v, want the pre-start outcome", err)
		}
		if errors.Is(err, errXetHelperReported) {
			t.Fatalf("pre-start error = %v, must not be the started-transfer classification", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Transfer did not return after the session failure")
	}
	client.mu.Lock()
	remaining := len(client.transfers)
	client.mu.Unlock()
	if remaining != 0 {
		t.Fatalf("transfers left registered = %d, want 0", remaining)
	}
}

// A caller cancellation while start_transfer still waits for the control
// writer is the caller's outcome: no helper-exit error, no session failure for
// a line that was never sent, and no HTTP fallback.
func TestXetClientStartWriteCancelBeforeHandoff(t *testing.T) {
	client := newBareXetClient(t)
	process := &xetHelperProcess{
		cmd:        &exec.Cmd{}, // no Process: kill is a no-op
		writeCh:    make(chan xetWriteRequest),
		stopWrites: make(chan struct{}),
		stderrSink: newXetRedactedSink(1024, nil),
	}
	client.proc = process // set before the client is shared with the goroutine
	client.started = true // the start gate is not what this test exercises

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	errs := make(chan error, 1)
	go func() {
		errs <- client.Transfer(ctx, fakeXetTransferRequest(t), func(xetUnit) error { return nil })
	}()
	// Nobody accepts from writeCh: the cancellation is observed before the
	// assignment line is handed off.
	waitXetTransferRegistered(t, client)
	cancel()

	select {
	case err := <-errs:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("transfer error = %v, want context.Canceled", err)
		}
		if errors.Is(err, errXetPreStart) {
			t.Fatalf("transfer error = %v, must not authorize the HTTP fallback", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Transfer did not return after the cancellation")
	}
	if err := client.recordedSessionFailure(); err != nil {
		t.Fatalf("session failure = %v, want none for a line that was never sent", err)
	}
}

// A caller cancellation after start_transfer was handed to the writer is
// ambiguous: the assignment is stopped with the bounded cancellation, the unit
// reports it delivered are checkpointed, and the caller's error is returned
// instead of a helper-exit error.
func TestXetClientStartWriteCancelAfterHandoff(t *testing.T) {
	client := newBareXetClient(t)
	client.opts.CancelTimeout = 100 * time.Millisecond
	client.opts.KillTimeout = 100 * time.Millisecond
	reaped := make(chan struct{})
	close(reaped)
	process := &xetHelperProcess{
		cmd:        &exec.Cmd{}, // no Process: kill is a no-op
		writeCh:    make(chan xetWriteRequest),
		stopWrites: make(chan struct{}),
		waitDone:   reaped,
		stderrSink: newXetRedactedSink(1024, nil),
	}
	routed := make(chan bool, 1)
	release := make(chan struct{})
	releaseWrite := sync.OnceFunc(func() { close(release) })
	t.Cleanup(releaseWrite)
	released := make(chan struct{})
	go func() {
		defer close(released)
		var req xetWriteRequest
		select {
		case req = <-process.writeCh:
		case <-process.stopWrites:
			return
		}
		// The assignment is running: one unit is reported before the cancel.
		// The signal follows a successful routing, so the cancel cannot
		// finish cleanup before the unit reached the transfer's queue.
		client.mu.Lock()
		var transfer *xetTransferState
		for _, active := range client.transfers {
			transfer = active
		}
		client.mu.Unlock()
		if transfer == nil {
			routed <- false
		} else {
			u := transfer.units[0]
			start, end := u.Start, u.End
			routed <- client.routeCompletedUnit(xetHelperMessage{Type: "completed_unit", TransferID: transfer.id, Start: &start, End: &end})
		}
		// Keep the write pending: the cancel is what stops it, never a
		// completed write.
		<-release
		req.done <- errors.New("write interrupted by the kill")
	}()
	client.proc = process // set before the client is shared with the goroutine
	client.started = true // the start gate is not what this test exercises

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var reported []xetUnit
	errs := make(chan error, 1)
	go func() {
		errs <- client.Transfer(ctx, fakeXetTransferRequest(t), func(u xetUnit) error {
			reported = append(reported, u)
			return nil
		})
	}()
	select {
	case ok := <-routed:
		if !ok {
			t.Fatal("the fake helper could not route the completed unit")
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the fake writer never accepted and routed the assignment")
	}
	cancel()

	select {
	case err := <-errs:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("transfer error = %v, want context.Canceled", err)
		}
		if errors.Is(err, errXetHelperExited) {
			t.Fatalf("transfer error = %v, the helper outcome masked the cancellation", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Transfer did not return after the cancellation")
	}
	if want := []xetUnit{{Start: 0, End: 7}}; !slices.Equal(reported, want) {
		t.Fatalf("checkpointed units = %v, want the unit reported before the stop %v", reported, want)
	}
	client.mu.Lock()
	remaining := len(client.transfers)
	client.mu.Unlock()
	if remaining != 0 {
		t.Fatalf("transfers left registered = %d, want 0", remaining)
	}
	releaseWrite()
	select {
	case <-released:
	case <-time.After(10 * time.Second):
		t.Fatal("the fake writer did not finish")
	}
}

func TestXetClientHelperCrashFailsTheActiveTransfer(t *testing.T) {
	client, _ := newFakeXetClient(t, "partial_crash", nil)
	req := fakeXetTransferRequest(t)
	var reported []xetUnit
	err := client.Transfer(context.Background(), req, func(u xetUnit) error {
		reported = append(reported, u)
		return nil
	})
	if !errors.Is(err, errXetHelperExited) {
		t.Fatalf("transfer error = %v, want errXetHelperExited", err)
	}
	// The unit the helper reported before dying is still delivered: a retry
	// can reuse it.
	if len(reported) != 1 || reported[0] != req.Units[0] {
		t.Fatalf("reported units = %v, want the first unit", reported)
	}
	assertFakeUnitBytes(t, req.Staging, req.Units[:1])
}

// A terminal session failure (the shared helper died) is a capability miss for
// NEW selections: the next file keeps HTTP. The transfer that was already
// using the helper keeps its deterministic error.
func TestXetClientProbeIsACapabilityMissAfterSessionFailure(t *testing.T) {
	client, _ := newFakeXetClient(t, "partial_crash", nil)
	err := client.Transfer(context.Background(), fakeXetTransferRequest(t), func(xetUnit) error { return nil })
	if !errors.Is(err, errXetHelperExited) {
		t.Fatalf("transfer error = %v, want errXetHelperExited", err)
	}
	capability, probeErr := client.probe(context.Background())
	if probeErr != nil || capability != xetHelperUnavailable {
		t.Fatalf("probe after the session failure = %v, %v; want a capability miss without error", capability, probeErr)
	}

	var heads atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodHead {
			heads.Add(1)
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()
	backend, desc, err := chooseXetBackend(context.Background(), server.Client(), "", server.URL+"/resolve", xetTestCommit, 64, client.probe)
	if err != nil || backend != transferBackendHTTP || desc != nil {
		t.Fatalf("chooseXetBackend = %v, %+v, %v; want the HTTP fallback", backend, desc, err)
	}
	if heads.Load() != 0 {
		t.Fatalf("metadata requests = %d, want 0 after the session failure", heads.Load())
	}
}

func TestXetClientHelperDeathFailsAllActiveTransfers(t *testing.T) {
	client, marker := newFakeXetClient(t, "stall_two_crash", nil)
	requests := []xetTransferRequest{fakeXetTransferRequest(t), fakeXetTransferRequest(t)}
	errs := make(chan error, len(requests))
	for i := range requests {
		go func(i int) {
			errs <- client.Transfer(context.Background(), requests[i], func(xetUnit) error { return nil })
		}(i)
	}
	waitXetMarker(t, marker, "started-2")
	for range requests {
		select {
		case err := <-errs:
			if err == nil {
				t.Fatal("a transfer survived the helper's death")
			}
		case <-time.After(15 * time.Second):
			t.Fatal("a transfer did not observe the helper's death")
		}
	}
}

// ── Failure priority, lifecycle bounds and fencing ───────────────────

// newBareXetClient builds a client without a helper process.
func newBareXetClient(t *testing.T) *xetHelperClient {
	t.Helper()
	client, err := newXetHelperClient(xetHelperClientOptions{
		Auth: xetAuthDescriptor{casURL: fakeXetCASURL, token: fakeXetToken, expiresAt: time.Now().Add(time.Hour).Unix()},
	})
	if err != nil {
		t.Fatalf("new xet helper client: %v", err)
	}
	return client
}

// The session failure and a queued unit can be ready at the same time; the
// unit must still reach the checkpoint in both readiness orders.
func TestXetTransferDrainsQueuedEventsBeforeSessionFailure(t *testing.T) {
	unit := xetUnit{Start: 0, End: 7}

	t.Run("queued unit is applied", func(t *testing.T) {
		client := newBareXetClient(t)
		client.failSession(&xetHelperExitError{status: "exit code 7"})
		transfer := &xetTransferState{events: make(chan xetTransferEvent, 2)}
		transfer.events <- xetTransferEvent{kind: xetEventUnit, unit: unit}
		var got []xetUnit
		err := client.failAfterSession(transfer, func(u xetUnit) error {
			got = append(got, u)
			return nil
		})
		if !errors.Is(err, errXetHelperExited) {
			t.Fatalf("error = %v, want the session failure", err)
		}
		if len(got) != 1 || got[0] != unit {
			t.Fatalf("applied units = %v, want %v", got, unit)
		}
	})

	t.Run("queued failure keeps its specific error", func(t *testing.T) {
		client := newBareXetClient(t)
		client.failSession(&xetHelperExitError{status: "exit code 7"})
		transfer := &xetTransferState{events: make(chan xetTransferEvent, 2)}
		transfer.events <- xetTransferEvent{kind: xetEventFailure, err: errSimulatedXetCrash}
		err := client.failAfterSession(transfer, func(xetUnit) error { return nil })
		if !errors.Is(err, errSimulatedXetCrash) {
			t.Fatalf("error = %v, want the queued transfer error", err)
		}
	})

	t.Run("queued success is a success", func(t *testing.T) {
		client := newBareXetClient(t)
		client.failSession(&xetHelperExitError{status: "exit code 7"})
		transfer := &xetTransferState{events: make(chan xetTransferEvent, 2)}
		transfer.events <- xetTransferEvent{kind: xetEventSuccess}
		if err := client.failAfterSession(transfer, func(xetUnit) error { return nil }); err != nil {
			t.Fatalf("error = %v, want nil for a queued success", err)
		}
	})

	t.Run("callback refusal is the returned error", func(t *testing.T) {
		client := newBareXetClient(t)
		client.failSession(&xetHelperExitError{status: "exit code 7"})
		transfer := &xetTransferState{events: make(chan xetTransferEvent, 2)}
		transfer.events <- xetTransferEvent{kind: xetEventUnit, unit: unit}
		err := client.failAfterSession(transfer, func(xetUnit) error { return errSimulatedXetCrash })
		if !errors.Is(err, errSimulatedXetCrash) {
			t.Fatalf("error = %v, want the callback error", err)
		}
	})
}

// A helper can finish the assignment and die before the start write returns.
// The queued unit reports and the success are the transfer's results: the
// registration must survive the session failure long enough to drain them.
func TestXetClientSendStartFailureDrainsQueuedResults(t *testing.T) {
	client := newBareXetClient(t)
	process := &xetHelperProcess{
		cmd:        &exec.Cmd{},
		writeCh:    make(chan xetWriteRequest),
		stopWrites: make(chan struct{}),
		readerDone: make(chan struct{}),
		stderrSink: newXetRedactedSink(1024, nil),
	}
	// The simulated reader below queues every event before it answers the
	// write, so the drain has nothing left to wait for.
	close(process.readerDone)
	client.proc = process // set before the client is shared with the goroutine
	client.started = true // the start gate is not what this test exercises

	go func() {
		req := <-process.writeCh // the assignment is handed off
		client.mu.Lock()
		var transfer *xetTransferState
		for _, active := range client.transfers {
			transfer = active
		}
		client.mu.Unlock()
		if transfer == nil {
			req.done <- errors.New("no registered transfer")
			return
		}
		for _, unit := range transfer.units {
			start, end := unit.Start, unit.End
			if !client.routeCompletedUnit(xetHelperMessage{Type: "completed_unit", TransferID: transfer.id, Start: &start, End: &end}) {
				req.done <- errors.New("completed_unit was rejected")
				return
			}
		}
		if !client.routeSuccess(xetHelperMessage{Type: "success", TransferID: transfer.id}) {
			req.done <- errors.New("success was rejected")
			return
		}
		// The helper is done with the assignment and the session ends before
		// the client returns from the write.
		client.failSession(&xetHelperExitError{status: "exit code 9"})
		req.done <- nil
	}()

	req := fakeXetTransferRequest(t)
	var reported []xetUnit
	err := client.Transfer(context.Background(), req, func(u xetUnit) error {
		reported = append(reported, u)
		return nil
	})
	if err != nil {
		t.Fatalf("Transfer = %v, want the queued success", err)
	}
	if !slices.Equal(reported, req.Units) {
		t.Fatalf("reported units = %v, want %v", reported, req.Units)
	}
	client.mu.Lock()
	remaining := len(client.transfers)
	client.mu.Unlock()
	if remaining != 0 {
		t.Fatalf("transfers left registered = %d, want 0", remaining)
	}
}

// A failed control write is secondary: an already-recorded session error is
// returned unchanged instead of being masked by the write error.
func TestXetClientWriteFailureKeepsTheRecordedSessionError(t *testing.T) {
	client, _ := newFakeXetClient(t, "partial_crash", nil)
	if err := client.Transfer(context.Background(), fakeXetTransferRequest(t), func(xetUnit) error { return nil }); !errors.Is(err, errXetHelperExited) {
		t.Fatalf("transfer error = %v, want errXetHelperExited", err)
	}
	recorded := client.sessionFailure()
	err := client.sendMessage(xetWireCancel{Type: "cancel", TransferID: "t-1"})
	if err != recorded {
		t.Fatalf("write failure = %v, want the recorded session error %v", err, recorded)
	}
	if strings.Contains(err.Error(), "control write failed") {
		t.Fatalf("the write error masked the session error: %v", err)
	}
}

// The helper's read end can outlive the recorded failure while the process
// exits, so a write that succeeds into the pipe must still surface the
// recorded error - and must not be sent at all once the failure is known.
func TestXetClientSendMessageSurfacesARecordedFailure(t *testing.T) {
	client := newBareXetClient(t)
	stdinR, stdinW, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer stdinR.Close()
	defer stdinW.Close()
	client.mu.Lock()
	client.proc = &xetHelperProcess{cmd: &exec.Cmd{}, stdin: stdinW}
	client.mu.Unlock()
	recorded := &xetHelperExitError{status: "control stream ended"}
	client.failSession(recorded)

	// The read end is open, so the pipe itself would accept the write.
	if err := client.sendMessage(xetWireCancel{Type: "cancel", TransferID: "t-1"}); err != recorded {
		t.Fatalf("sendMessage = %v, want the recorded session error %v", err, recorded)
	}
	if err := stdinR.SetReadDeadline(time.Now().Add(100 * time.Millisecond)); err != nil {
		t.Fatal(err)
	}
	if n, _ := stdinR.Read(make([]byte, 64)); n != 0 {
		t.Fatalf("sendMessage wrote %d bytes after the session failure was recorded", n)
	}
}

// start acquisition is context-aware: a cancelled caller does not wait behind
// another start, and the cancelled attempt leaves no sticky failure.
func TestXetClientStartAcquisitionHonorsContext(t *testing.T) {
	client, _ := newFakeXetClient(t, "success", nil)
	client.startGate <- struct{}{}
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	if err := client.start(cancelled); !errors.Is(err, context.Canceled) {
		t.Fatalf("start error = %v, want context.Canceled", err)
	}
	<-client.startGate
	if err := client.start(context.Background()); err != nil {
		t.Fatalf("start after the cancelled acquisition: %v", err)
	}
}

// Close fences with an in-flight start: it cannot return while a start still
// holds the gate.
func TestXetClientCloseFencesWithInFlightStart(t *testing.T) {
	client, _ := newFakeXetClient(t, "success", nil)
	client.startGate <- struct{}{} // simulate an in-flight start
	closed := make(chan error, 1)
	go func() { closed <- client.Close(context.Background()) }()
	select {
	case err := <-closed:
		t.Fatalf("Close returned (%v) while a start held the gate", err)
	case <-time.After(150 * time.Millisecond):
	}
	<-client.startGate
	select {
	case err := <-closed:
		if err != nil {
			t.Fatalf("close: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Close did not proceed after the start released the gate")
	}
	if err := client.Close(context.Background()); err != nil {
		t.Fatalf("second close: %v", err)
	}
}

// A Close that lands while a start is mid-handshake still reaps the helper
// before it returns.
func TestXetClientCloseDuringStartReapsTheHelper(t *testing.T) {
	client, marker := newFakeXetClient(t, "slow_handshake_ok", nil)
	startErr := make(chan error, 1)
	go func() { startErr <- client.start(context.Background()) }()
	waitXetMarker(t, marker, "got-handshake")
	if err := client.Close(context.Background()); err != nil {
		t.Fatalf("close: %v", err)
	}
	client.mu.Lock()
	process := client.proc
	client.mu.Unlock()
	if process == nil {
		t.Fatal("the start never spawned the helper")
	}
	select {
	case <-process.waitDone:
	default:
		t.Fatal("Close returned before the helper was reaped")
	}
	select {
	case <-startErr:
	case <-time.After(10 * time.Second):
		t.Fatal("start did not return after Close")
	}
	if err := client.Close(context.Background()); err != nil {
		t.Fatalf("second close: %v", err)
	}
}

func TestXetClientCloseIsIdempotent(t *testing.T) {
	client, marker := newFakeXetClient(t, "success", nil)
	if _, err := client.probe(context.Background()); err != nil {
		t.Fatalf("probe: %v", err)
	}
	results := make(chan error, 2)
	for i := 0; i < 2; i++ {
		go func() { results <- client.Close(context.Background()) }()
	}
	for i := 0; i < 2; i++ {
		select {
		case err := <-results:
			if err != nil {
				t.Errorf("concurrent close: %v", err)
			}
		case <-time.After(15 * time.Second):
			t.Fatal("a concurrent Close did not return")
		}
	}
	if err := client.Close(context.Background()); err != nil {
		t.Fatalf("third close: %v", err)
	}
	waitXetMarker(t, marker, "shutdown")
	assertXetClientStopped(t, client)
}

// finish bounds even the post-kill wait: an unreapable process must not make
// Close block forever.
func TestXetHelperProcessFinishBoundsAnUnreapableProcess(t *testing.T) {
	readerDone := make(chan struct{})
	close(readerDone)
	stderrDone := make(chan struct{})
	close(stderrDone)
	stdoutR, stdoutW, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer stdoutW.Close()
	stderrR, stderrW, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer stderrW.Close()
	process := &xetHelperProcess{
		cmd:        &exec.Cmd{}, // no Process: kill is a no-op
		stdout:     stdoutR,
		stderr:     stderrR,
		waitDone:   make(chan struct{}), // never closes: an unreapable helper
		readerDone: readerDone,
		stderrDone: stderrDone,
		stderrSink: newXetRedactedSink(16, nil),
	}
	result := make(chan bool, 1)
	go func() { result <- process.finish(50 * time.Millisecond) }()
	select {
	case reaped := <-result:
		if reaped {
			t.Fatal("finish reported a reap that never happened")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("finish blocked past its documented bound")
	}
}

// ── Checkpoint reuse after a crash ────────────────────────────────────

func TestXetCheckpointCrashThenRetryReusesCommittedUnits(t *testing.T) {
	const size = 4096
	staging := newXetCheckpointTestPair(t)
	item := xetCheckpointTestItem(size)

	first, _ := newFakeXetClient(t, "partial_crash", nil)
	firstCheckpoint := openTestXetCheckpoint(t, staging, item, 4)
	if err := firstCheckpoint.run(context.Background(), first, xetTestDescriptor(size)); !errors.Is(err, errXetHelperExited) {
		t.Fatalf("first run error = %v, want errXetHelperExited", err)
	}
	if err := firstCheckpoint.close(); err != nil {
		t.Fatalf("close the first checkpoint: %v", err)
	}
	if err := first.Close(context.Background()); err != nil {
		t.Fatalf("close the first client: %v", err)
	}

	done := doneXetUnits(readXetRecord(t, staging).XetUnits)
	if len(done) != 1 || done[0] != (xetUnit{Start: 0, End: 1023}) {
		t.Fatalf("durable units after the crash = %v, want the first unit", done)
	}

	second, secondMarker := newFakeXetClient(t, "success", nil)
	secondCheckpoint := openTestXetCheckpoint(t, staging, item, 4)
	if err := secondCheckpoint.run(context.Background(), second, xetTestDescriptor(size)); err != nil {
		t.Fatalf("second run: %v", err)
	}
	if err := secondCheckpoint.finish(); err != nil {
		t.Fatalf("finish the second checkpoint: %v", err)
	}
	if err := secondCheckpoint.close(); err != nil {
		t.Fatalf("close the second checkpoint: %v", err)
	}
	if err := second.Close(context.Background()); err != nil {
		t.Fatalf("close the second client: %v", err)
	}

	starts := fakeRecordedStarts(t, secondMarker)
	if len(starts) != 1 {
		t.Fatalf("second run assignments = %v, want exactly one", starts)
	}
	want := []xetUnit{{Start: 1024, End: 2047}, {Start: 2048, End: 3071}, {Start: 3072, End: 4095}}
	if got := wireUnits(starts[0]); !slices.Equal(got, want) {
		t.Fatalf("second run requested %v, want only the complement %v", got, want)
	}
	assertExactFile(t, staging, bytes.Repeat([]byte{0x5A}, size))
}

// ── Cancel and shutdown ──────────────────────────────────────────────

func TestXetClientCancelIsAcknowledged(t *testing.T) {
	client, marker := newFakeXetClient(t, "cancel_ack", nil)
	req := fakeXetTransferRequest(t)
	ctx, cancel := context.WithCancel(context.Background())
	var reported atomic.Int32
	errs := make(chan error, 1)
	go func() {
		errs <- client.Transfer(ctx, req, func(xetUnit) error {
			reported.Add(1)
			return nil
		})
	}()
	waitXetMarker(t, marker, "started")
	start := time.Now()
	cancel()
	err := <-errs
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("transfer error = %v, want context.Canceled", err)
	}
	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Fatalf("cancel acknowledgement took %s, want a prompt reply", elapsed)
	}
	waitXetMarker(t, marker, "ack")
	if n := reported.Load(); n != 0 {
		t.Fatalf("units reported after cancel = %d, want 0", n)
	}
	// An acknowledged cancel is not an escalation.
	client.mu.Lock()
	process := client.proc
	client.mu.Unlock()
	select {
	case <-process.waitDone:
		t.Fatal("helper was killed after it acknowledged the cancel")
	default:
	}
	if err := client.Close(context.Background()); err != nil {
		t.Fatalf("close: %v", err)
	}
	assertXetClientStopped(t, client)
}

func TestXetClientCancelTimeoutKillsAndReaps(t *testing.T) {
	client, marker := newFakeXetClient(t, "cancel_ignore", func(o *xetHelperClientOptions) {
		o.CancelTimeout = 200 * time.Millisecond
	})
	req := fakeXetTransferRequest(t)
	ctx, cancel := context.WithCancel(context.Background())
	errs := make(chan error, 1)
	go func() { errs <- client.Transfer(ctx, req, func(xetUnit) error { return nil }) }()
	waitXetMarker(t, marker, "started")
	start := time.Now()
	cancel()
	err := <-errs
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("transfer error = %v, want context.Canceled", err)
	}
	if elapsed := time.Since(start); elapsed < 100*time.Millisecond {
		t.Fatalf("cancel returned after %s, before the acknowledgement timeout", elapsed)
	}
	waitXetMarker(t, marker, "cancel-ignored")
	client.mu.Lock()
	process := client.proc
	client.mu.Unlock()
	select {
	case <-process.waitDone:
	case <-time.After(10 * time.Second):
		t.Fatal("helper was not killed and reaped after the cancel timeout")
	}
	if err := client.Close(context.Background()); err != nil {
		t.Fatalf("close: %v", err)
	}
	assertXetClientStopped(t, client)
}

// ── Progress heartbeats ──────────────────────────────────────────────

// fakeProgressLines returns the progress messages the fake recorded, parsed.
func fakeProgressLines(t *testing.T, marker string) []map[string]any {
	t.Helper()
	data, err := os.ReadFile(marker)
	if err != nil {
		t.Fatalf("read the marker: %v", err)
	}
	var out []map[string]any
	for _, line := range strings.Split(string(data), "\n") {
		if !strings.HasPrefix(line, "progress-line:") {
			continue
		}
		var msg map[string]any
		if err := json.Unmarshal([]byte(strings.TrimPrefix(line, "progress-line:")), &msg); err != nil {
			t.Fatalf("parse a recorded progress line %q: %v", line, err)
		}
		out = append(out, msg)
	}
	return out
}

// A helper that stays alive but stops writing is bounded by the caller: with
// no watchdog, only the item context ends it, and the outcome stays a
// cancellation.
func TestXetClientSilentHelperEndsOnlyByCancellation(t *testing.T) {
	client, _ := newFakeXetClient(t, "cancel_ack", func(o *xetHelperClientOptions) {
		o.CancelTimeout = 2 * time.Second
	})
	ctx, cancel := context.WithCancel(context.Background())
	errs := make(chan error, 1)
	go func() { errs <- client.Transfer(ctx, fakeXetTransferRequest(t), func(xetUnit) error { return nil }) }()
	time.Sleep(250 * time.Millisecond)
	cancel()
	select {
	case err := <-errs:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("transfer error = %v, want the caller's cancellation", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the transfer did not return after cancellation")
	}
	if err := client.Close(context.Background()); err != nil {
		t.Fatalf("close: %v", err)
	}
}

// A malformed heartbeat - missing fields, negative or over-size bytes, or a
// value that does not advance - is a protocol violation, never a silent
// continue and never an HTTP fallback.
func TestXetClientMalformedProgressIsRejected(t *testing.T) {
	for _, variant := range []string{"missing_transfer", "missing_bytes", "negative", "oversize", "repeat", "regress"} {
		t.Run(variant, func(t *testing.T) {
			client, _ := newFakeXetClient(t, "bad_progress", func(o *xetHelperClientOptions) {
				o.Env = append(o.Env, xetFakeProgressEnv+"="+variant)
			})
			err := client.Transfer(context.Background(), fakeXetTransferRequest(t), func(xetUnit) error { return nil })
			if !errors.Is(err, errXetHelperProtocol) {
				t.Fatalf("transfer error = %v, want a classified protocol error", err)
			}
			if isXetHTTPFallbackEligible(err) {
				t.Fatalf("protocol error %v must not authorize the HTTP fallback", err)
			}
			if err := client.Close(context.Background()); err != nil {
				t.Fatalf("close: %v", err)
			}
			assertXetClientStopped(t, client)
		})
	}
}

// A heartbeat for a transfer that already reached its terminal event (or
// returned) is late: it is ignored and never signals activity.
func TestXetClientProgressAfterTerminalIsIgnored(t *testing.T) {
	client := newBareXetClient(t)
	transfer := &xetTransferState{
		id:       "t-1",
		size:     16,
		finished: true,
		events:   make(chan xetTransferEvent, 2),
		progress: make(chan struct{}, 1),
	}
	client.transfers["t-1"] = transfer
	bytes := int64(16)
	if !client.routeProgress(xetHelperMessage{Type: "progress", TransferID: "t-1", Bytes: &bytes}) {
		t.Fatal("a late progress report was not ignored")
	}
	select {
	case <-transfer.progress:
		t.Fatal("a late progress report signalled activity")
	default:
	}
	// A report for a transfer that already returned is late in the same way.
	if !client.routeProgress(xetHelperMessage{Type: "progress", TransferID: "t-gone", Bytes: &bytes}) {
		t.Fatal("an unknown transfer's progress report was not ignored")
	}
}

// Accepted heartbeats reach the assignment's OnProgress on the Transfer
// goroutine: strictly increasing, bounded by the size, never after Transfer
// returned, and each one is control data only.
func TestXetClientForwardsHeartbeatsToOnProgress(t *testing.T) {
	client, marker := newFakeXetClient(t, "progress_keepalive", nil)
	req := fakeXetTransferRequest(t)
	var beats []int64
	req.OnProgress = func(bytes int64) { beats = append(beats, bytes) }
	if err := client.Transfer(context.Background(), req, func(xetUnit) error { return nil }); err != nil {
		t.Fatalf("Transfer: %v", err)
	}
	if len(beats) == 0 {
		t.Fatal("no heartbeat reached OnProgress")
	}
	var last int64
	for _, b := range beats {
		if b <= last || b > req.Size {
			t.Fatalf("forwarded heartbeat %d is not strictly increasing and bounded after %d", b, last)
		}
		last = b
	}
	progress := fakeProgressLines(t, marker)
	if len(progress) < 2 {
		t.Fatalf("recorded progress messages = %d, want the heartbeat stream", len(progress))
	}
	var wireLast float64
	for _, msg := range progress {
		if len(msg) != 3 || msg["type"] != "progress" {
			t.Fatalf("progress message carries more than control data: %v", msg)
		}
		if _, ok := msg["transfer_id"].(string); !ok {
			t.Fatalf("progress message has no transfer id: %v", msg)
		}
		bytes, ok := msg["bytes"].(float64)
		if !ok {
			t.Fatalf("progress message has no byte count: %v", msg)
		}
		if bytes <= wireLast || bytes > 16 {
			t.Fatalf("progress %v is not monotonic and bounded after %v", bytes, wireLast)
		}
		wireLast = bytes
	}
	count := len(beats)
	time.Sleep(50 * time.Millisecond)
	if len(beats) != count {
		t.Fatal("OnProgress was called after Transfer returned")
	}
	if err := client.Close(context.Background()); err != nil {
		t.Fatalf("close: %v", err)
	}
	assertXetClientStopped(t, client)
}

// write is accepted by the owned writer and still pending at its deadline, so
// the client's single control writer is provably blocked in the OS write. The
// fake helper must have stopped reading stdin (the "stop_reading" mode): with
// the pipe full, an accepted write can then never complete. A completed write
// returns nil; a timeout without the handoff only means an earlier line is the
// one in flight.
// blockXetControlWriter fills the helper's stdin pipe until one supervised
// write is accepted by the owned writer and still pending at its deadline, so
// the client's single control writer is provably blocked in the OS write. The
// fake helper must have stopped reading stdin (the "stop_reading" mode): with
// the pipe full, an accepted write can then never complete. A completed write
// returns nil; a timeout without the handoff only means an earlier line is the
// one in flight.
func blockXetControlWriter(t *testing.T, process *xetHelperProcess) {
	t.Helper()
	line := bytes.Repeat([]byte{'a'}, xetControlMaxLineBytes)
	for attempt := 0; attempt < 128; attempt++ {
		handedOff, err := process.writeLine(line, 50*time.Millisecond)
		if err == nil {
			continue
		}
		if !errors.Is(err, errXetWriteTimeout) {
			t.Fatalf("control write %d failed before it blocked: %v", attempt, err)
		}
		if !handedOff {
			continue
		}
		// The writer accepted this line and had not completed it at the
		// deadline. The follow-up probe proves it is still pending: while the
		// accepted write is in flight the single writer cannot accept another
		// request, so the probe can only time out before its own handoff.
		if nextHandedOff, nextErr := process.writeLine(line, 50*time.Millisecond); !nextHandedOff && errors.Is(nextErr, errXetWriteTimeout) {
			return
		}
	}
	t.Fatal("the control writer never blocked on an accepted write")
}

// spawnBlockedXetWriter starts a helper that completes the handshake and then
// stops reading, leaving the control writer blocked in an OS write.
func spawnBlockedXetWriter(t *testing.T, mutate func(*xetHelperClientOptions)) (*xetHelperClient, *xetHelperProcess) {
	t.Helper()
	client, marker := newFakeXetClient(t, "stop_reading", mutate)
	if _, err := client.probe(context.Background()); err != nil {
		t.Fatalf("probe: %v", err)
	}
	waitXetMarker(t, marker, "stop-reading")
	client.mu.Lock()
	process := client.proc
	client.mu.Unlock()
	if process == nil {
		t.Fatal("the helper was never spawned")
	}
	blockXetControlWriter(t, process)
	return client, process
}

// A helper that stopped reading stdin fills the control pipe, so the cancel
// write cannot complete. Cancellation must still return within its bound and
// kill+reap the helper instead of waiting for the write.
func TestXetClientCancelIsBoundedWithABlockedControlWrite(t *testing.T) {
	client, process := spawnBlockedXetWriter(t, func(o *xetHelperClientOptions) {
		o.CancelTimeout = 100 * time.Millisecond
		o.KillTimeout = 2 * time.Second
	})
	transfer := &xetTransferState{id: "t-blocked", events: make(chan xetTransferEvent, 2)}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	start := time.Now()
	err := client.cancelTransfer(transfer, ctx, nil)
	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Fatalf("cancelTransfer took %s with a blocked control write", elapsed)
	}
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelTransfer = %v, want context.Canceled", err)
	}
	select {
	case <-process.waitDone:
	case <-time.After(10 * time.Second):
		t.Fatal("the helper was not killed and reaped after the blocked cancel")
	}
	assertXetClientStopped(t, client)
}

// TestXetClientCancelEscalatesWhileACheckpointIsSlow proves the cancellation
// deadline keeps governing when the checkpoint callback is slow: an
// unacknowledged cancel must still kill and reap the helper at CancelTimeout,
// and the unit reports delivered before that escalation are checkpointed
// afterwards instead of being lost.
func TestXetClientCancelEscalatesWhileACheckpointIsSlow(t *testing.T) {
	client, _ := newFakeXetClient(t, "cancel_ignore", func(o *xetHelperClientOptions) {
		o.CancelTimeout = 100 * time.Millisecond
		o.KillTimeout = 2 * time.Second
	})
	if _, err := client.probe(context.Background()); err != nil {
		t.Fatalf("probe: %v", err)
	}
	client.mu.Lock()
	process := client.proc
	client.mu.Unlock()
	if process == nil {
		t.Fatal("the helper was never spawned")
	}
	reported := []xetUnit{{Start: 0, End: 7}, {Start: 8, End: 15}}
	transfer := &xetTransferState{id: "t-slow-checkpoint", events: make(chan xetTransferEvent, len(reported)+2)}
	for _, u := range reported {
		transfer.events <- xetTransferEvent{kind: xetEventUnit, unit: u}
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	entered := make(chan xetUnit, len(reported))
	release := make(chan struct{})
	done := make(chan error, 1)
	checkpointed := make(chan []xetUnit, 1)
	go func() {
		var units []xetUnit
		err := client.cancelTransfer(transfer, ctx, func(u xetUnit) error {
			entered <- u
			<-release
			units = append(units, u)
			return nil
		})
		checkpointed <- units
		done <- err
	}()
	select {
	case <-entered:
	case <-time.After(10 * time.Second):
		t.Fatal("the checkpoint callback never ran")
	}
	// The first checkpoint is deliberately slow; the cancel deadline must
	// still escalate and reap the helper meanwhile.
	select {
	case <-process.waitDone:
	case <-time.After(10 * time.Second):
		t.Fatal("a slow checkpoint postponed the cancel escalation")
	}
	close(release)
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelTransfer = %v, want context.Canceled", err)
	}
	if got := <-checkpointed; !slices.Equal(got, reported) {
		t.Fatalf("checkpointed units = %v, want every delivered report %v", got, reported)
	}
	if err := client.Close(context.Background()); err != nil {
		t.Fatalf("close: %v", err)
	}
	assertXetClientStopped(t, client)
}

// Close sends its orderly shutdown line with the shutdown budget itself: a
// blocked control write must not postpone the kill past that budget.
func TestXetClientCloseIsBoundedWithABlockedControlWrite(t *testing.T) {
	client, _ := spawnBlockedXetWriter(t, func(o *xetHelperClientOptions) {
		o.ShutdownTimeout = 100 * time.Millisecond
		o.KillTimeout = 2 * time.Second
	})
	start := time.Now()
	if err := client.Close(context.Background()); err != nil {
		t.Fatalf("close: %v", err)
	}
	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Fatalf("Close took %s with a blocked control write", elapsed)
	}
	assertXetClientStopped(t, client)
}

// Escalation never waits for the control writer: it signals the writer, kills
// the helper and reaps it within its own bound.
func TestXetClientEscalationIsNotBlockedByAControlWrite(t *testing.T) {
	client, process := spawnBlockedXetWriter(t, func(o *xetHelperClientOptions) {
		o.KillTimeout = 2 * time.Second
	})
	start := time.Now()
	client.escalate()
	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Fatalf("escalate took %s with a blocked control write", elapsed)
	}
	select {
	case <-process.waitDone:
	case <-time.After(10 * time.Second):
		t.Fatal("escalation did not reap the helper")
	}
	assertXetClientStopped(t, client)
}

func TestXetClientCloseFallsBackToEOF(t *testing.T) {
	client, marker := newFakeXetClient(t, "ignore_shutdown", nil)
	if _, err := client.probe(context.Background()); err != nil {
		t.Fatalf("probe: %v", err)
	}
	if err := client.Close(context.Background()); err != nil {
		t.Fatalf("close: %v", err)
	}
	waitXetMarker(t, marker, "shutdown-ignored")
	waitXetMarker(t, marker, "eof")
	// The orderly shutdown message is delivered before EOF: the helper that
	// reads must see it in order, not lose it to the stdin close.
	data, err := os.ReadFile(marker)
	if err != nil {
		t.Fatalf("read the marker: %v", err)
	}
	if shutdown, eof := strings.Index(string(data), "shutdown-ignored"), strings.Index(string(data), "eof"); shutdown < 0 || eof < 0 || shutdown > eof {
		t.Fatalf("shutdown message was not delivered before EOF: %s", data)
	}
	assertXetClientStopped(t, client)
}

// ── Secrets and redaction ────────────────────────────────────────────

func TestXetClientNeverExposesAuthValues(t *testing.T) {
	rawLog := installRawLogger(t)
	client, _ := newFakeXetClient(t, "stderr_secret", func(o *xetHelperClientOptions) {
		o.StderrLimit = 256
	})
	err := client.Transfer(context.Background(), fakeXetTransferRequest(t), func(xetUnit) error { return nil })
	if err == nil {
		t.Fatal("expected the helper's error")
	}
	// Closing joins the stderr reader, so the capture is complete.
	if closeErr := client.Close(context.Background()); closeErr != nil {
		t.Fatalf("close: %v", closeErr)
	}
	captured := client.stderrText()
	if !strings.Contains(captured, "xxx") {
		t.Fatalf("stderr capture is empty or lost its diagnostics: %q", captured)
	}
	if len(captured) > 256 {
		t.Fatalf("stderr capture = %d bytes, want at most 256", len(captured))
	}
	surfaces := map[string]string{
		"error":           err.Error(),
		"formatted error": fmt.Sprintf("%v %+v %#v", err, err, err),
		"stderr":          captured,
		"auth descriptor": fmt.Sprintf("%v %+v %#v", client.opts.Auth, client.opts.Auth, client.opts.Auth),
		"log records":     rawLog.String(),
	}
	for name, text := range surfaces {
		for _, secret := range []string{fakeXetToken, fakeXetCASURL} {
			if strings.Contains(text, secret) {
				t.Errorf("%s carries the auth value %q: %q", name, secret, text)
			}
		}
	}
}

func TestXetRedactedSinkHandlesSecretsAcrossWrites(t *testing.T) {
	sink := newXetRedactedSink(1024, []string{"supersecret"})
	for _, chunk := range []string{"before sup", "erse", "cret after"} {
		if _, err := sink.Write([]byte(chunk)); err != nil {
			t.Fatal(err)
		}
	}
	sink.finish()
	got := sink.String()
	for _, leak := range []string{"supersecret", "ersecret"} {
		if strings.Contains(got, leak) {
			t.Errorf("captured text leaks %q: %q", leak, got)
		}
	}
	if !strings.Contains(got, "before ") || !strings.Contains(got, " after") {
		t.Errorf("captured text lost its safe diagnostics: %q", got)
	}

	// A trailing partial secret is redacted at end of stream, never exposed.
	partial := newXetRedactedSink(64, []string{"supersecret"})
	_, _ = partial.Write([]byte("x super"))
	partial.finish()
	if got := partial.String(); strings.Contains(got, "super") {
		t.Errorf("a partial secret reached the capture: %q", got)
	}
}

// ── Per-run ownership, transfer bound and diagnostics ────────────────

// recordingXetCloser is the transport's per-run close owner in tests. It
// records calls and whether a transfer was still active at close time.
type recordingXetCloser struct {
	calls   atomic.Int32
	active  *atomic.Int32
	overlap atomic.Bool
	err     error
}

func (r *recordingXetCloser) close() error {
	r.calls.Add(1)
	if r.active != nil && r.active.Load() != 0 {
		r.overlap.Store(true)
	}
	return r.err
}

// observingXetDriver tracks in-flight transfers around another driver.
type observingXetDriver struct {
	inner  xetTransferDriver
	active atomic.Int32
}

func (d *observingXetDriver) Transfer(ctx context.Context, req xetTransferRequest, completed func(xetUnit) error) error {
	d.active.Add(1)
	defer d.active.Add(-1)
	return d.inner.Transfer(ctx, req, completed)
}

// fakeMarkerMaxActive returns the highest concurrency the fake recorded.
func fakeMarkerMaxActive(t *testing.T, marker string) int {
	t.Helper()
	data, err := os.ReadFile(marker)
	if err != nil {
		t.Fatalf("read the marker: %v", err)
	}
	max := 0
	for _, line := range strings.Split(string(data), "\n") {
		if !strings.HasPrefix(line, "active:") {
			continue
		}
		n, err := strconv.Atoi(strings.TrimPrefix(line, "active:"))
		if err != nil {
			t.Fatalf("parse a recorded concurrency %q: %v", line, err)
		}
		if n > max {
			max = n
		}
	}
	return max
}

func TestXetClientHandshakeVersions(t *testing.T) {
	rawLog := installRawLogger(t)
	client, _ := newFakeXetClient(t, "success", nil)
	if _, err := client.probe(context.Background()); err != nil {
		t.Fatalf("probe: %v", err)
	}
	helperVersion, hfXetVersion := client.helperVersions()
	if helperVersion != "fake-0.1" || hfXetVersion != "0.0.1-fake" {
		t.Fatalf("helper versions = %q/%q, want fake-0.1/0.0.1-fake", helperVersion, hfXetVersion)
	}
	out := rawLog.String()
	for _, want := range []string{"fake-0.1", "0.0.1-fake"} {
		if !strings.Contains(out, want) {
			t.Errorf("the handshake log does not mention %q: %s", want, out)
		}
	}
	for _, secret := range []string{fakeXetToken, fakeXetCASURL} {
		if strings.Contains(out, secret) {
			t.Errorf("the handshake log carries the auth value %q: %s", secret, out)
		}
	}
}

// More transfers than the bound are requested; the fake helper records how
// many start_transfer messages were concurrently in flight.
func TestXetClientBoundsConcurrentTransfers(t *testing.T) {
	client, marker := newFakeXetClient(t, "count_active", nil)
	const requests = xetDefaultMaxTransfers + 4
	reqs := make([]xetTransferRequest, requests)
	for i := range reqs {
		reqs[i] = fakeXetTransferRequest(t)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	results := make(chan error, requests)
	for i := range reqs {
		go func(i int) {
			results <- client.Transfer(ctx, reqs[i], func(xetUnit) error { return nil })
		}(i)
	}
	waitXetMarker(t, marker, fmt.Sprintf("active:%d", xetDefaultMaxTransfers))
	// Give an unbounded implementation time to exceed the bound.
	time.Sleep(300 * time.Millisecond)
	if got := fakeMarkerMaxActive(t, marker); got != xetDefaultMaxTransfers {
		t.Fatalf("concurrent start_transfer messages = %d, want the bound %d", got, xetDefaultMaxTransfers)
	}
	cancel()
	for range reqs {
		select {
		case <-results:
		case <-time.After(15 * time.Second):
			t.Fatal("a bounded transfer did not return")
		}
	}
}

// A transfer waiting for a slot returns on its item context instead of
// waiting for a running transfer.
func TestXetClientTransferSlotWaitHonorsContext(t *testing.T) {
	client, marker := newFakeXetClient(t, "count_active", func(o *xetHelperClientOptions) {
		o.MaxTransfers = 1
	})
	reqs := []xetTransferRequest{fakeXetTransferRequest(t), fakeXetTransferRequest(t)}

	heldCtx, heldCancel := context.WithCancel(context.Background())
	defer heldCancel()
	heldErr := make(chan error, 1)
	go func() { heldErr <- client.Transfer(heldCtx, reqs[0], func(xetUnit) error { return nil }) }()
	waitXetMarker(t, marker, "active:1")

	waitCtx, waitCancel := context.WithCancel(context.Background())
	waitErr := make(chan error, 1)
	go func() { waitErr <- client.Transfer(waitCtx, reqs[1], func(xetUnit) error { return nil }) }()
	time.Sleep(100 * time.Millisecond) // let it block on the slot
	waitCancel()
	select {
	case err := <-waitErr:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("waiting transfer error = %v, want context.Canceled", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("a transfer waiting for a slot ignored its context")
	}
	if got := fakeMarkerMaxActive(t, marker); got != 1 {
		t.Fatalf("concurrent starts = %d, want 1", got)
	}
	heldCancel()
	select {
	case <-heldErr:
	case <-time.After(10 * time.Second):
		t.Fatal("the holding transfer did not return")
	}
}

// The injected transport is closed exactly once on success, after the last
// transfer stopped.
func TestDownloadClosesXetTransportOnceOnSuccess(t *testing.T) {
	payload := []byte("xet per-run owner payload")
	server, _ := newXetDownloadHub(t, payload, xetMetadataHeader(payload))
	client, _ := newFakeXetClient(t, "success", nil)
	driver := &observingXetDriver{inner: client}
	closer := &recordingXetCloser{active: &driver.active}
	transport := &xetTransport{probe: client.probe, driver: driver, close: closer.close}

	if err := runXetDownload(t, server.URL, t.TempDir(), transport); err != nil {
		t.Fatalf("Download: %v", err)
	}
	if got := closer.calls.Load(); got != 1 {
		t.Fatalf("close calls = %d, want exactly 1", got)
	}
	if closer.overlap.Load() {
		t.Fatal("the xet transport was closed while a transfer was active")
	}
}

// The injected transport is closed exactly once when an item fails.
func TestDownloadClosesXetTransportOnceOnItemError(t *testing.T) {
	payload := []byte("xet per-run owner error payload")
	server, _ := newXetDownloadHub(t, payload, xetMetadataHeader(payload))
	client, _ := newFakeXetClient(t, "partial_crash", nil)
	driver := &observingXetDriver{inner: client}
	closer := &recordingXetCloser{active: &driver.active}
	transport := &xetTransport{probe: client.probe, driver: driver, close: closer.close}

	if err := runXetDownload(t, server.URL, t.TempDir(), transport); err == nil {
		t.Fatal("Download succeeded after the driver failed")
	}
	if got := closer.calls.Load(); got != 1 {
		t.Fatalf("close calls = %d, want exactly 1", got)
	}
	if closer.overlap.Load() {
		t.Fatal("the xet transport was closed while a transfer was active")
	}
}

// The injected transport is closed exactly once when the run is cancelled.
func TestDownloadClosesXetTransportOnceOnCancel(t *testing.T) {
	payload := []byte("xet per-run owner cancel payload")
	server, _ := newXetDownloadHub(t, payload, xetMetadataHeader(payload))
	outputDir := t.TempDir()
	ownershipDir := t.TempDir()
	client, marker := newFakeXetClient(t, "cancel_ignore", func(o *xetHelperClientOptions) {
		o.CancelTimeout = 100 * time.Millisecond
	})
	driver := &observingXetDriver{inner: client}
	closer := &recordingXetCloser{active: &driver.active}
	transport := &xetTransport{probe: client.probe, driver: driver, close: closer.close}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	result := make(chan error, 1)
	go func() {
		result <- Download(ctx, Job{Repo: "owner/repo", Revision: "main"}, Settings{
			OutputDir:    outputDir,
			OwnershipDir: ownershipDir,
			Endpoint:     server.URL,
			Verify:       "size",
			xet:          transport,
		}, nil)
	}()
	waitXetMarker(t, marker, "started")
	cancel()
	err := <-result
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("Download error = %v, want cancellation", err)
	}
	if got := closer.calls.Load(); got != 1 {
		t.Fatalf("close calls = %d, want exactly 1", got)
	}
	if closer.overlap.Load() {
		t.Fatal("the xet transport was closed while a transfer was active")
	}
}

// An early return (here a validation failure) still closes the transport, and
// its close error never replaces the real error.
func TestDownloadClosesXetTransportOnceOnEarlyReturn(t *testing.T) {
	closer := &recordingXetCloser{err: errors.New("simulated xet close failure")}
	transport := &xetTransport{close: closer.close}
	err := Download(context.Background(), Job{}, Settings{xet: transport}, nil)
	if err == nil || err.Error() != "missing repo" {
		t.Fatalf("Download error = %v, want the validation error", err)
	}
	if got := closer.calls.Load(); got != 1 {
		t.Fatalf("close calls = %d, want exactly 1", got)
	}
}

// A close failure after a completed run is a warning, not a failure.
func TestDownloadXetCloseFailureIsAWarning(t *testing.T) {
	rawLog := installRawLogger(t)
	payload := []byte("xet per-run owner close payload")
	server, _ := newXetDownloadHub(t, payload, xetMetadataHeader(payload))
	client, _ := newFakeXetClient(t, "success", nil)
	closer := &recordingXetCloser{err: errors.New("simulated xet close failure")}
	transport := &xetTransport{probe: client.probe, driver: client, close: closer.close}

	if err := runXetDownload(t, server.URL, t.TempDir(), transport); err != nil {
		t.Fatalf("a close failure turned a completed run into %v", err)
	}
	if got := closer.calls.Load(); got != 1 {
		t.Fatalf("close calls = %d, want exactly 1", got)
	}
	if !strings.Contains(rawLog.String(), "closing the xet helper failed") {
		t.Fatalf("the close failure was not logged: %s", rawLog.String())
	}
}

// ── Download integration ────────────────────────────────────────────

// The client is injected through the existing unexported Settings.xet seam:
// it is the xetTransferDriver, so the checkpoint engine, publication and the
// HTTP fallback all run unchanged.
func TestDownloadWithXetClientDriver(t *testing.T) {
	payload := []byte("xet client driver payload")
	metadata := http.Header{}
	setXetMetadataHeaders(metadata, xetTestFileID, xetTestCommit, int64(len(payload)), xetTestAuthRoute)
	server, counters := newXetDownloadHub(t, payload, metadata)
	out := t.TempDir()

	client, _ := newFakeXetClient(t, "success", nil)
	transport := &xetTransport{probe: client.probe, driver: client}
	if err := runXetDownload(t, server.URL, out, transport); err != nil {
		t.Fatalf("Download: %v", err)
	}
	if counters.resolveHead.Load() != 1 {
		t.Fatalf("metadata requests = %d, want 1", counters.resolveHead.Load())
	}
	if counters.resolveGet.Load() != 0 {
		t.Fatalf("HTTP payload requests = %d, want 0 when the helper driver ran", counters.resolveGet.Load())
	}
	got, err := os.ReadFile(filepath.Join(out, "owner", "repo", "model.bin"))
	if err != nil {
		t.Fatalf("read the downloaded file: %v", err)
	}
	if len(got) != len(payload) {
		t.Fatalf("downloaded size = %d, want %d", len(got), len(payload))
	}
	for i, b := range got {
		if b != 0x5A {
			t.Fatalf("byte %d = %#x, want the helper's write", i, b)
		}
	}
	if err := client.Close(context.Background()); err != nil {
		t.Fatalf("close: %v", err)
	}
	assertXetClientStopped(t, client)
}

// A helper crash fails the transfer and the Download, but never the HFDesk
// process, and the staging pair is preserved for a resume.
func TestDownloadWithXetClientCrashSurvives(t *testing.T) {
	payload := []byte("xet client crash payload")
	metadata := http.Header{}
	setXetMetadataHeaders(metadata, xetTestFileID, xetTestCommit, int64(len(payload)), xetTestAuthRoute)
	server, _ := newXetDownloadHub(t, payload, metadata)
	out := t.TempDir()

	client, _ := newFakeXetClient(t, "partial_crash", nil)
	transport := &xetTransport{probe: client.probe, driver: client}
	err := runXetDownload(t, server.URL, out, transport)
	if err == nil {
		t.Fatal("Download succeeded after the helper crashed")
	}
	if !errors.Is(err, errXetHelperExited) {
		t.Fatalf("Download error = %v, want the helper exit classification", err)
	}
	staging := filepath.Join(out, "owner", "repo", "model.bin.incomplete")
	for _, path := range []string{staging, staging + ".meta"} {
		if _, statErr := os.Stat(path); statErr != nil {
			t.Errorf("staging artifact %s was not preserved: %v", filepath.Base(path), statErr)
		}
	}
}

// After the shared helper dies during one file, a file that has not started
// yet is a capability miss and completes over HTTP. The failed file keeps its
// deterministic error and staging pair, the run owner closes the transport
// exactly once, the bounded redacted stderr diagnostic is surfaced once, and a
// later Download with a healthy helper selects Xet again.
func TestDownloadXetHelperCrashFallsBackToHTTPForLaterFiles(t *testing.T) {
	rawLog := installRawLogger(t)
	aPayload := []byte("xet crashed file payload")
	bPayload := []byte("http fallback file payload")
	server, counters := newXetDownloadHubFiles(t, []xetHubFile{
		{path: "a.bin", payload: aPayload, metadata: xetMetadataHeader(aPayload)},
		{path: "b.bin", payload: bPayload, metadata: xetMetadataHeader(bPayload)},
	}, nil)

	out := t.TempDir()
	client, marker := newFakeXetClient(t, "partial_crash", func(o *xetHelperClientOptions) {
		o.Env = append(o.Env, xetFakeCrashStderrEnv+"=1")
	})
	var closeCalls atomic.Int32
	transport := &xetTransport{
		probe:  client.probe,
		driver: client,
		close: func() error {
			closeCalls.Add(1)
			return client.Close(context.Background())
		},
	}

	err := Download(context.Background(), Job{Repo: "owner/repo", Revision: "main"}, Settings{
		OutputDir:          out,
		OwnershipDir:       t.TempDir(),
		Endpoint:           server.URL,
		Verify:             "size",
		Concurrency:        2,
		MaxActiveDownloads: 1,
		Retries:            0,
		StallTimeout:       "0",
		xet:                transport,
	}, nil)
	if err == nil || !errors.Is(err, errXetHelperExited) {
		t.Fatalf("Download error = %v, want the helper exit classification", err)
	}

	// The crashed file failed deterministically and kept its Xet pair.
	aFinal := filepath.Join(out, "owner", "repo", "a.bin")
	assertXetPairPresent(t, aFinal+".incomplete")
	if _, statErr := os.Stat(aFinal); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("a.bin was published after the helper crash, stat err = %v", statErr)
	}
	// The file that had not started completed over HTTP with its own bytes.
	assertExactFile(t, filepath.Join(out, "owner", "repo", "b.bin"), bPayload)
	if got := counters.resolveGet.Load(); got == 0 {
		t.Fatal("b.bin was never fetched over HTTP")
	}
	// Only the crashed file reached the Xet driver.
	if starts := fakeRecordedStarts(t, marker); len(starts) != 1 {
		t.Fatalf("helper assignments = %d, want only the crashed file's", len(starts))
	}
	if got := closeCalls.Load(); got != 1 {
		t.Fatalf("close calls = %d, want exactly 1", got)
	}

	// One bounded diagnostic with the versions and the redacted stderr.
	logText := rawLog.String()
	if got := strings.Count(logText, "helper diagnostic"); got != 1 {
		t.Fatalf("stderr diagnostics = %d, want exactly 1:\n%s", got, logText)
	}
	diagnostic := ""
	for _, line := range strings.Split(logText, "\n") {
		if strings.Contains(line, "xet helper session failed") {
			diagnostic = line
		}
	}
	if !strings.Contains(diagnostic, "helper_version=fake-0.1") || !strings.Contains(diagnostic, "hf_xet_version=0.0.1-fake") {
		t.Fatalf("the failure diagnostic does not carry the helper versions: %s", diagnostic)
	}
	for _, secret := range []string{fakeXetSeedToken, fakeXetSeedCASURL} {
		if strings.Contains(logText, secret) {
			t.Fatalf("the log carries the CAS value %q:\n%s", secret, logText)
		}
	}

	// A later Download with a healthy helper still selects Xet: the miss is
	// per-run and per-session, never a permanent downgrade.
	headBefore := counters.resolveHead.Load()
	getBefore := counters.resolveGet.Load()
	secondClient, _ := newFakeXetClient(t, "success", nil)
	if err := Download(context.Background(), Job{Repo: "owner/repo", Revision: "main"}, Settings{
		OutputDir:    t.TempDir(),
		OwnershipDir: t.TempDir(),
		Endpoint:     server.URL,
		Verify:       "size",
		Concurrency:  2,
		Retries:      0,
		StallTimeout: "0",
		xet:          &xetTransport{probe: secondClient.probe, driver: secondClient},
	}, nil); err != nil {
		t.Fatalf("second Download: %v", err)
	}
	if got := counters.resolveHead.Load() - headBefore; got != 2 {
		t.Fatalf("second run metadata requests = %d, want 2 (both files through Xet)", got)
	}
	if got := counters.resolveGet.Load(); got != getBefore {
		t.Fatalf("second run HTTP payload requests = %d, want the first run's %d unchanged", got, getBefore)
	}
}

// A helper that passes the probe and then stops before any assignment is a
// pre-start outcome for that file: it completes over HTTP, the preserved Xet
// pair is not discarded, and the helper never receives a start_transfer.
func TestDownloadFallsBackToHTTPWhenHelperStopsBeforeAssignment(t *testing.T) {
	payload := []byte("xet pre-start fallback payload")
	metadata := http.Header{}
	setXetMetadataHeaders(metadata, xetTestFileID, xetTestCommit, int64(len(payload)), xetTestAuthRoute)
	server, counters := newXetDownloadHub(t, payload, metadata)
	out := t.TempDir()

	client, marker := newFakeXetClient(t, "success", nil)
	stopped := false
	driver := xetDriverFunc(func(ctx context.Context, req xetTransferRequest, completed func(xetUnit) error) error {
		if !stopped {
			stopped = true
			killXetHelper(t, client)
		}
		return client.Transfer(ctx, req, completed)
	})
	transport := &xetTransport{probe: client.probe, driver: driver}
	if err := runXetDownload(t, server.URL, out, transport); err != nil {
		t.Fatalf("Download: %v", err)
	}
	if starts := fakeRecordedStarts(t, marker); len(starts) != 0 {
		t.Fatalf("helper assignments = %v, want none before it stopped", starts)
	}
	if counters.resolveGet.Load() == 0 {
		t.Fatal("the file was not fetched over HTTP after the pre-start rejection")
	}
	final := filepath.Join(out, "owner", "repo", "model.bin")
	assertExactFile(t, final, payload)
	assertXetPairPresent(t, final+".incomplete")
}

// A helper death after its worker started is ambiguous: the transfer may
// already have written bytes, so it keeps its deterministic error and never
// falls back to HTTP; the Xet pair is preserved for a Xet resume.
func TestDownloadXetMidTransferDeathIsTerminal(t *testing.T) {
	payload := []byte("xet mid-transfer death payload")
	metadata := http.Header{}
	setXetMetadataHeaders(metadata, xetTestFileID, xetTestCommit, int64(len(payload)), xetTestAuthRoute)
	server, counters := newXetDownloadHub(t, payload, metadata)
	out := t.TempDir()

	client, _ := newFakeXetClient(t, "partial_crash", nil)
	transport := &xetTransport{probe: client.probe, driver: client}
	err := runXetDownload(t, server.URL, out, transport)
	if !errors.Is(err, errXetHelperExited) {
		t.Fatalf("Download error = %v, want the helper exit classification", err)
	}
	if got := counters.resolveGet.Load(); got != 0 {
		t.Fatalf("HTTP payload requests = %d, want none after a started Xet transfer", got)
	}
	final := filepath.Join(out, "owner", "repo", "model.bin")
	assertXetPairPresent(t, final+".incomplete")
	if _, statErr := os.Stat(final); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("the file was published after the helper died, stat err = %v", statErr)
	}
}
