// Copyright 2026
// SPDX-License-Identifier: Apache-2.0

//go:build xet_helper

// Interop proof of the Go control client against the REAL Rust helper.
//
// The fake-helper suite proves the client's own behavior against itself; this
// opt-in test proves that the two independent implementations agree on the
// wire: the hello/handshake and its versions, the start_transfer shape, unit
// validation, the classified error vocabulary and the orderly shutdown. It
// needs no Hub and no network: the CAS seam is a filesystem local:// endpoint,
// so the helper opens no socket.
//
// The helper binary is named by HF_XET_HELPER_REAL and the xet_helper build tag
// keeps this file out of the deterministic suite. An unset variable skips; a
// set variable that names nothing usable is a configuration error.
//
//	cargo build --release --locked --offline   # in cmd/hfdesk-xet
//	HF_XET_HELPER_REAL=$PWD/cmd/hfdesk-xet/target/release/hfdesk-xet \
//	  go test -tags xet_helper -run '^TestXetRealHelperProtocolInterop$' ./pkg/hfdownloader -count=1 -v

package hfdownloader

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"
)

const (
	// xetRealHelperEnv names the built native helper. It is deliberately not
	// HF_XET_HELPER: the live test owns that name for the Hub-backed chain.
	xetRealHelperEnv = "HF_XET_HELPER_REAL"

	// xetInteropToken is a clearly synthetic credential. It must never reach
	// an error, a log record or the captured stderr.
	xetInteropToken = "hf_synthetic_TOKEN_do_not_leak_0123456789"
)

// xetInteropVersionShape is the sanity shape of the handshake versions: a
// numeric major.minor.patch prefix. The exact pin stays in the Rust lockfile.
var xetInteropVersionShape = regexp.MustCompile(`^[0-9]+\.[0-9]+\.[0-9]+`)

// realXetHelperPath resolves HF_XET_HELPER_REAL to an absolute regular
// executable file, or skips when it is unset.
func realXetHelperPath(t *testing.T) string {
	t.Helper()
	helper := strings.TrimSpace(os.Getenv(xetRealHelperEnv))
	if helper == "" {
		t.Skipf("set %s to a built hfdesk-xet helper to run the interop test", xetRealHelperEnv)
	}
	abs, err := filepath.Abs(helper)
	if err != nil {
		t.Fatalf("resolve %s %q: %v", xetRealHelperEnv, helper, err)
	}
	resolved, err := filepath.EvalSymlinks(abs)
	if err != nil {
		t.Fatalf("%s %s: %v", xetRealHelperEnv, abs, err)
	}
	fi, err := os.Stat(resolved)
	if err != nil {
		t.Fatalf("%s %s: %v", xetRealHelperEnv, resolved, err)
	}
	if !fi.Mode().IsRegular() {
		t.Fatalf("%s %s is not a regular file", xetRealHelperEnv, resolved)
	}
	if runtimeIsNotWindows() && fi.Mode().Perm()&0o111 == 0 {
		t.Fatalf("%s %s is not executable", xetRealHelperEnv, resolved)
	}
	return resolved
}

// runtimeIsNotWindows keeps the executable-bit check meaningful without
// importing runtime into a test that has no other platform branch.
func runtimeIsNotWindows() bool {
	return os.PathSeparator == '/'
}

// xetInteropDataPlaneClass reports whether class is one of the helper's
// data-plane failures, i.e. an error of the reconstruction or of its local I/O.
//
// The control-stream classes (malformed_message, invalid_unit, invalid_auth,
// unknown_transfer, ...), auth and cancelled are excluded on purpose: the
// assignment is valid, the CAS session is a local filesystem endpoint that
// needs no credentials, and nothing was cancelled. Any of those would mean the
// two sides disagree about the message shape, the unit validation or the
// vocabulary, which is exactly what this test exists to detect.
func xetInteropDataPlaneClass(class string) bool {
	switch class {
	case "network", "integrity", "protocol", "local_io":
		return true
	default:
		return false
	}
}

// TestXetRealHelperProtocolInterop drives the real helper over the control
// protocol through the production client. The local CAS is empty on purpose:
// the helper must accept the framed assignment, validate the unit, open the
// staging payload and then fail in reconstruction with a classified error -
// never with a framing or protocol mismatch, and never echoing the auth values.
func TestXetRealHelperProtocolInterop(t *testing.T) {
	if testing.Short() {
		t.Skip("real-helper interop test is skipped in short mode")
	}
	runXetRealHelperProtocolInterop(t, realXetHelperPath(t))
}

// TestXetEmbeddedHelperProtocolInterop proves the embedded payload is the real
// helper: it extracts the payload of this build and drives the same interop
// path. Copy the release helper into xetbin/binaries before building.
func TestXetEmbeddedHelperProtocolInterop(t *testing.T) {
	if testing.Short() {
		t.Skip("real-helper interop test is skipped in short mode")
	}
	start := time.Now()
	helper, err := extractEmbeddedXetHelper()
	extraction := time.Since(start)
	if errors.Is(err, errXetEmbeddedHelperAbsent) {
		t.Skip("this build carries no embedded xet helper")
	}
	if err != nil {
		t.Fatalf("extract the embedded helper: %v", err)
	}
	t.Logf("extracted the embedded helper in %s", extraction)

	start = time.Now()
	again, err := extractEmbeddedXetHelper()
	reuse := time.Since(start)
	if err != nil || again != helper {
		t.Fatalf("second extraction = %q, %v; want the reused path %q", again, err, helper)
	}
	t.Logf("reused the verified embedded helper in %s", reuse)

	runXetRealHelperProtocolInterop(t, helper)
}

func runXetRealHelperProtocolInterop(t *testing.T, helper string) {
	t.Helper()

	testExecutable, err := os.Executable()
	if err != nil {
		t.Fatalf("resolve the test executable: %v", err)
	}
	if resolved, err := filepath.EvalSymlinks(testExecutable); err == nil {
		testExecutable = resolved
	}
	if helper == testExecutable {
		t.Fatalf("%s names the test binary itself; the interop test needs the real helper", xetRealHelperEnv)
	}

	scratch := t.TempDir()
	casDir := filepath.Join(scratch, "cas")
	if err := os.MkdirAll(casDir, 0o755); err != nil {
		t.Fatalf("create the empty CAS: %v", err)
	}
	casURL := "local://" + casDir
	if strings.ContainsAny(casURL, " \t\r\n") {
		t.Skipf("the CAS endpoint %q would contain whitespace, which the control protocol refuses", casURL)
	}

	// Keep the helper's caches inside the scratch tree, exactly like the Rust
	// offline test: a protocol test must not read or write the invoking user's
	// Xet cache. t.Setenv replaces the inherited value, so the child sees one
	// value per name (an appended duplicate could leave the original first).
	home := filepath.Join(scratch, "home")
	xdg := filepath.Join(scratch, "xdg")
	hfHome := filepath.Join(scratch, "hf")
	xetCache := filepath.Join(scratch, "xet-cache")
	for _, dir := range []string{home, xdg, hfHome, xetCache} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatalf("create the helper cache dir: %v", err)
		}
	}
	t.Setenv("HOME", home)
	t.Setenv("XDG_CACHE_HOME", xdg)
	t.Setenv("HF_HOME", hfHome)
	t.Setenv("HF_XET_CACHE", xetCache)

	// A preallocated staging payload of exactly the assigned size, filled with
	// a sentinel: after a failed reconstruction not one byte may have changed.
	const size int64 = 16
	staging := filepath.Join(scratch, "model.bin.incomplete")
	sentinel := bytes.Repeat([]byte{0xA5}, int(size))
	if err := os.WriteFile(staging, sentinel, 0o644); err != nil {
		t.Fatalf("create the staging payload: %v", err)
	}

	auth := xetAuthDescriptor{
		casURL:    casURL,
		token:     xetInteropToken,
		expiresAt: 9_999_999_999, // far future: the local CAS ignores it anyway
	}

	rawLog := installRawLogger(t)
	const (
		shutdownTimeout = 10 * time.Second
		killTimeout     = 5 * time.Second
	)
	client, err := newXetHelperClient(xetHelperClientOptions{
		Executable:       helper,
		ClientVersion:    "interop-test",
		Auth:             auth,
		HandshakeTimeout: 30 * time.Second,
		CancelTimeout:    10 * time.Second,
		ShutdownTimeout:  shutdownTimeout,
		KillTimeout:      killTimeout,
		WriteTimeout:     10 * time.Second,
		StderrLimit:      4096,
	})
	if err != nil {
		t.Fatalf("new xet helper client: %v", err)
	}
	closed := false
	t.Cleanup(func() {
		if !closed {
			_ = client.Close(context.Background())
		}
	})

	// 1. The real hello/handshake through the production constructor.
	capability, err := client.probe(context.Background())
	if err != nil || capability != xetHelperCompatible {
		t.Fatalf("probe = %v, %v; want a compatible real helper", capability, err)
	}
	helperVersion, hfXetVersion := client.helperVersions()
	for name, version := range map[string]string{"helper_version": helperVersion, "hf_xet_version": hfXetVersion} {
		if !xetInteropVersionShape.MatchString(version) {
			t.Errorf("%s = %q, want a sane numeric version", name, version)
		}
	}
	client.mu.Lock()
	handshakeStage, process := client.handshakeStage, client.proc
	client.mu.Unlock()
	if handshakeStage != 2 {
		t.Fatalf("handshake stage = %d, want the ready stage 2 after probe", handshakeStage)
	}
	if process == nil {
		t.Fatal("the client reports a compatible helper but owns no process")
	}
	for name, pipe := range map[string]*os.File{"stdin": process.stdin, "stdout": process.stdout, "stderr": process.stderr} {
		fi, err := pipe.Stat()
		if err != nil {
			t.Fatalf("stat the helper %s: %v", name, err)
		}
		if fi.Mode()&os.ModeNamedPipe == 0 {
			t.Fatalf("the helper %s is not a private pipe: mode %s", name, fi.Mode())
		}
	}
	t.Logf("real helper %s: protocol %d, helper %s, hf-xet %s", helper, xetControlProtocolVersion, helperVersion, hfXetVersion)

	// 2. One valid assignment against the empty local:// CAS seam. The client
	// validates it before sending, the helper validates the same shape after
	// receiving it; only the reconstruction can fail.
	req := xetTransferRequest{
		Descriptor: xetFileDescriptor{fileID: xetTestFileID, size: size, commit: xetTestCommit},
		Staging:    staging,
		Size:       size,
		Units:      []xetUnit{{Start: 0, End: size - 1}},
		Auth:       auth,
	}
	var reported []xetUnit
	transferCtx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	transferErr := client.Transfer(transferCtx, req, func(u xetUnit) error {
		reported = append(reported, u)
		return nil
	})
	if transferErr == nil {
		t.Fatal("the real helper reconstructed a unit from an empty CAS")
	}
	var helperErr *xetHelperError
	if !errors.As(transferErr, &helperErr) {
		t.Fatalf("transfer error = %v (%T), want a classified helper error: a framing mismatch would mean the two sides disagree on the wire", transferErr, transferErr)
	}
	for _, forbidden := range []error{errXetHelperProtocol, errXetHelperIncompatible, errXetHelperExited} {
		if errors.Is(transferErr, forbidden) {
			t.Fatalf("transfer error = %v also classifies as %v", transferErr, forbidden)
		}
	}
	if helperErr.fatal {
		t.Fatalf("helper error %v is fatal; a failed reconstruction must leave the session alive", transferErr)
	}
	if !xetInteropDataPlaneClass(helperErr.class) {
		t.Fatalf("helper error class = %q, want a data-plane class (network, integrity, protocol or local_io): %v", helperErr.class, transferErr)
	}
	// The rendered error is exactly the fixed vocabulary: no upstream text,
	// no CAS value and no payload byte can have crossed into it.
	if want := fmt.Sprintf("%s: transfer %s error", errXetHelperReported.Error(), helperErr.class); transferErr.Error() != want {
		t.Fatalf("transfer error = %q, want exactly %q", transferErr.Error(), want)
	}
	if len(reported) != 0 {
		t.Fatalf("reported units = %v, want none from a failed reconstruction", reported)
	}
	// A non-fatal transfer error must not end the shared session.
	if capability := client.capability(); capability != xetHelperCompatible {
		t.Fatalf("capability after the transfer error = %v, want the helper still compatible", capability)
	}
	t.Logf("real helper classified the empty-CAS assignment: class=%s fatal=%v error=%v", helperErr.class, helperErr.fatal, transferErr)

	// 2b. A persisted layout may hold more units than one control line can
	// carry. The client delivers such an assignment in bounded batches under
	// one transfer id; the real helper must accumulate them in order and start
	// its worker only after the last one. Its data-plane error - never a
	// framing or unit-validation error - proves the two sides agree on the
	// extension.
	batchedStaging := filepath.Join(scratch, "batched.bin.incomplete")
	const batchedSize int64 = 4096
	batchedSentinel := bytes.Repeat([]byte{0xA5}, int(batchedSize))
	if err := os.WriteFile(batchedStaging, batchedSentinel, 0o644); err != nil {
		t.Fatalf("create the batched staging payload: %v", err)
	}
	batchedUnits := make([]xetUnit, batchedSize)
	for i := range batchedUnits {
		batchedUnits[i] = xetUnit{Start: int64(i), End: int64(i)}
	}
	if batches, ok := xetBatchUnits(batchedUnits, "t-interop", xetTestFileID, batchedSize, batchedStaging, auth, xetControlMaxLineBytes); !ok || len(batches) < 2 {
		t.Fatalf("the %d-unit assignment was not split into batches: ok=%v batches=%d", len(batchedUnits), ok, len(batches))
	}
	var batchedReported []xetUnit
	batchedErr := client.Transfer(transferCtx, xetTransferRequest{
		Descriptor: xetFileDescriptor{fileID: xetTestFileID, size: batchedSize, commit: xetTestCommit},
		Staging:    batchedStaging,
		Size:       batchedSize,
		Units:      batchedUnits,
		Auth:       auth,
	}, func(u xetUnit) error {
		batchedReported = append(batchedReported, u)
		return nil
	})
	var batchedHelperErr *xetHelperError
	if !errors.As(batchedErr, &batchedHelperErr) {
		t.Fatalf("batched transfer error = %v (%T), want a classified helper error: a framing mismatch would mean the two sides disagree on the batched assignment", batchedErr, batchedErr)
	}
	if len(batchedReported) != 0 {
		t.Fatalf("batched reported units = %v, want none from a failed reconstruction", batchedReported)
	}
	if errors.Is(batchedErr, errXetHelperProtocol) || batchedHelperErr.fatal || !xetInteropDataPlaneClass(batchedHelperErr.class) {
		t.Fatalf("batched assignment: class=%q fatal=%v error=%v; want a non-fatal data-plane class", batchedHelperErr.class, batchedHelperErr.fatal, batchedErr)
	}
	if written, err := os.ReadFile(batchedStaging); err != nil || !bytes.Equal(written, batchedSentinel) {
		t.Fatalf("the failed batched reconstruction changed its staging payload: %v", err)
	}
	t.Logf("real helper accepted the %d-unit assignment in batches: class=%s", len(batchedUnits), batchedHelperErr.class)

	// 3. Shutdown: bounded exit and reap of the real process. (A cancel after
	// the failed transfer has no registered assignment left, so shutdown is
	// the lifecycle path that proves the same orderly stop.)
	start := time.Now()
	closeErr := client.Close(context.Background())
	closed = true
	elapsed := time.Since(start)
	if closeErr != nil {
		t.Fatalf("close the real helper: %v", closeErr)
	}
	if bound := shutdownTimeout + 4*killTimeout; elapsed > bound {
		t.Fatalf("helper shutdown took %s, want at most %s", elapsed, bound)
	}
	for name, done := range map[string]chan struct{}{
		"process": process.waitDone,
		"reader":  process.readerDone,
		"stderr":  process.stderrDone,
	} {
		select {
		case <-done:
		default:
			t.Fatalf("%s goroutine did not stop after Close", name)
		}
	}
	// cmd.Wait has reaped the child: ProcessState is the OS record of that,
	// so an exited state is the no-orphan proof (the PID could be reused, a
	// /proc check could not prove more).
	if process.cmd.ProcessState == nil || !process.cmd.ProcessState.Exited() {
		t.Fatalf("helper process state = %v, want an exited (reaped) process", process.cmd.ProcessState)
	}
	if process.waitErr != nil {
		t.Fatalf("helper exit = %v, want a clean exit after shutdown", process.waitErr)
	}
	t.Logf("real helper shut down and was reaped in %s", elapsed)

	// 4. No payload crossed the control stream, as observed at the client
	// boundary: the read loop parses every helper line as a JSON control
	// message, so a well-formed typed error for this transfer (step 2) is
	// proof the stream carried only framed control data; and the staging
	// payload still holds exactly its sentinel.
	written, err := os.ReadFile(staging)
	if err != nil {
		t.Fatalf("read the staging payload: %v", err)
	}
	if !bytes.Equal(written, sentinel) {
		t.Fatalf("the failed reconstruction changed the staging payload: %d bytes, want the %d-byte sentinel", len(written), len(sentinel))
	}

	// 5. The synthetic auth values never reached a surface the client exposes:
	// the error, its formats, the auth descriptor's formats, the bounded
	// redacted stderr capture (complete after Close joined the reader) and the
	// raw log records.
	stderrText := client.stderrText()
	if len(stderrText) > 4096 {
		t.Fatalf("stderr capture = %d bytes, want at most the configured 4096", len(stderrText))
	}
	surfaces := map[string]string{
		"error":           transferErr.Error(),
		"formatted error": fmt.Sprintf("%v|%+v|%#v|%q|%x", transferErr, transferErr, transferErr, transferErr, transferErr),
		"auth descriptor": fmt.Sprintf("%v|%+v|%#v|%q|%x", auth, auth, auth, auth, auth),
		"stderr":          stderrText,
		"log records":     rawLog.String(),
	}
	for name, text := range surfaces {
		for _, secret := range []string{xetInteropToken, "Bearer " + xetInteropToken, casURL} {
			if strings.Contains(text, secret) {
				t.Errorf("%s carries the auth value %q: %q", name, secret, text)
			}
		}
	}
}
