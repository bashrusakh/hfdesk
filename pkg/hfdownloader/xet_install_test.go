// Copyright 2026
// SPDX-License-Identifier: Apache-2.0

package hfdownloader

// Installed-helper tests: a fake hfdesk-xet is placed in a temporary directory
// and the existing re-exec fake-helper pattern speaks the control protocol.
// Nothing here depends on the real Rust binary.

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

// withXetHelperSearchDir points installed-helper discovery at dir.
func withXetHelperSearchDir(t *testing.T, dir string) {
	t.Helper()
	original := xetHelperSearchDir
	xetHelperSearchDir = func() (string, error) { return dir, nil }
	t.Cleanup(func() { xetHelperSearchDir = original })
}

// installFakeXetHelper places this test binary under the platform helper name
// in dir and selects the existing fake-helper mode through the inherited
// environment. Linking is preferred over copying a large test binary.
func installFakeXetHelper(t *testing.T, dir, mode string) (path, marker string) {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("resolve the test executable: %v", err)
	}
	path = filepath.Join(dir, xetHelperExecutableName())
	if err := os.Link(exe, path); err != nil {
		if err := os.Symlink(exe, path); err != nil {
			in, rerr := os.Open(exe)
			if rerr != nil {
				t.Fatalf("open the test executable: %v", rerr)
			}
			defer in.Close()
			out, cerr := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o755)
			if cerr != nil {
				t.Fatalf("create the fake helper: %v", cerr)
			}
			if _, cerr := io.Copy(out, in); cerr != nil {
				_ = out.Close()
				t.Fatalf("copy the fake helper: %v", cerr)
			}
			if cerr := out.Close(); cerr != nil {
				t.Fatalf("close the fake helper: %v", cerr)
			}
		}
	}
	marker = filepath.Join(t.TempDir(), "helper-marker")
	t.Setenv(xetFakeHelperEnv, "1")
	t.Setenv(xetFakeModeEnv, mode)
	t.Setenv(xetFakeMarkerEnv, marker)
	return path, marker
}

// xetMarkerMissing reports whether the fake helper never started.
func xetMarkerMissing(t *testing.T, marker string) bool {
	t.Helper()
	_, err := os.Stat(marker)
	return errors.Is(err, os.ErrNotExist)
}

func TestInstalledXetTransportAbsent(t *testing.T) {
	if tr := newInstalledXetTransport(context.Background(), t.TempDir(), nil); tr != nil {
		t.Fatalf("transport = %+v, want nil for an absent helper", tr)
	}
}

func TestInstalledXetTransportRejectsUnusableFiles(t *testing.T) {
	t.Run("directory", func(t *testing.T) {
		dir := t.TempDir()
		if err := os.Mkdir(filepath.Join(dir, xetHelperExecutableName()), 0o755); err != nil {
			t.Fatal(err)
		}
		if tr := newInstalledXetTransport(context.Background(), dir, nil); tr != nil {
			t.Fatalf("transport = %+v, want nil for a directory", tr)
		}
	})
	t.Run("not executable", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("Windows has no executable mode bit")
		}
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, xetHelperExecutableName()), []byte("#!/bin/sh\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if tr := newInstalledXetTransport(context.Background(), dir, nil); tr != nil {
			t.Fatalf("transport = %+v, want nil for a non-executable file", tr)
		}
	})
}

// A helper that starts but speaks another protocol version is a capability
// miss: no transport, no failure, and a bounded warning without the path.
func TestInstalledXetTransportIncompatibleIsACapabilityMiss(t *testing.T) {
	rawLog := installRawLogger(t)
	dir := t.TempDir()
	_, marker := installFakeXetHelper(t, dir, "mismatch")

	if tr := newInstalledXetTransport(context.Background(), dir, nil); tr != nil {
		if tr.close != nil {
			_ = tr.close()
		}
		t.Fatalf("transport = %+v, want nil for an incompatible helper", tr)
	}
	waitXetMarker(t, marker, "helper-start")
	if !strings.Contains(rawLog.String(), "cannot serve this build") {
		t.Fatalf("the capability miss was not logged: %s", rawLog.String())
	}
	if strings.Contains(rawLog.String(), dir) {
		t.Fatalf("the helper directory leaked into the log: %s", rawLog.String())
	}
}

// A helper that cannot be spawned is a warning and an HTTP fallback, never a
// failed download.
func TestInstalledXetTransportSpawnFailureFallsBack(t *testing.T) {
	rawLog := installRawLogger(t)
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, xetHelperExecutableName()), []byte("not an executable image\n"), 0o755); err != nil {
		t.Fatal(err)
	}

	if tr := newInstalledXetTransport(context.Background(), dir, nil); tr != nil {
		if tr.close != nil {
			_ = tr.close()
		}
		t.Fatalf("transport = %+v, want nil after a spawn failure", tr)
	}
	if !strings.Contains(rawLog.String(), "failed to start") {
		t.Fatalf("the spawn failure was not logged: %s", rawLog.String())
	}
	if strings.Contains(rawLog.String(), dir) {
		t.Fatalf("the helper directory leaked into the log: %s", rawLog.String())
	}
}

// The helper is only ever looked up in the explicit directory: a working fake
// on PATH must be ignored.
func TestInstalledXetTransportNeverSearchesPath(t *testing.T) {
	pathDir := t.TempDir()
	_, marker := installFakeXetHelper(t, pathDir, "success")
	t.Setenv("PATH", pathDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	if tr := newInstalledXetTransport(context.Background(), t.TempDir(), nil); tr != nil {
		_ = tr.close()
		t.Fatalf("transport = %+v, want nil: PATH must never be searched", tr)
	}
	if !xetMarkerMissing(t, marker) {
		t.Fatal("a helper found through PATH was started")
	}

	// Control: the same fake is used when its own directory is passed.
	tr := newInstalledXetTransport(context.Background(), pathDir, nil)
	if tr == nil {
		t.Fatal("the fake helper in its explicit directory was not used")
	}
	if err := tr.close(); err != nil {
		t.Fatalf("close: %v", err)
	}
	waitXetMarker(t, marker, "helper-start")
}

// With a compatible helper installed, Download selects the Xet path, runs the
// transfer, and the per-run owner closes the helper exactly once afterwards.
func TestInstalledXetTransportRunsADownloadAndClosesOnce(t *testing.T) {
	payload := []byte("installed xet helper payload")
	server, counters := newXetDownloadHub(t, payload, xetMetadataHeader(payload))
	helperDir := t.TempDir()
	_, marker := installFakeXetHelper(t, helperDir, "success")
	withXetHelperSearchDir(t, helperDir)

	out := t.TempDir()
	if err := Download(context.Background(), Job{Repo: "owner/repo", Revision: "main"}, Settings{
		OutputDir:    out,
		OwnershipDir: t.TempDir(),
		Endpoint:     server.URL,
		Verify:       "size",
	}, nil); err != nil {
		t.Fatalf("Download: %v", err)
	}
	if got := counters.resolveHead.Load(); got != 1 {
		t.Fatalf("metadata requests = %d, want 1 when the installed helper selected Xet", got)
	}
	if got := counters.resolveGet.Load(); got != 0 {
		t.Fatalf("HTTP payload requests = %d, want 0 when the installed helper transferred", got)
	}

	data, err := os.ReadFile(marker)
	if err != nil {
		t.Fatalf("read the helper marker: %v", err)
	}
	text := string(data)
	if got := strings.Count(text, "helper-start"); got != 1 {
		t.Fatalf("helper starts = %d, want exactly 1 (one capability probe per run)", got)
	}
	if !strings.Contains(text, "start:") {
		t.Fatalf("the helper never received a transfer: %s", text)
	}
	if got := strings.Count(text, "shutdown"); got != 1 {
		t.Fatalf("helper shutdowns = %d, want exactly 1", got)
	}
	if strings.Index(text, "start:") > strings.Index(text, "shutdown") {
		t.Fatalf("the helper was closed before its transfer finished: %s", text)
	}
}

// Without an installed helper the HTTP path is unchanged.
func TestDownloadWithoutInstalledHelperKeepsHTTP(t *testing.T) {
	withXetHelperSearchDir(t, t.TempDir())
	payload := []byte("http fallback payload")
	server, counters := newXetDownloadHub(t, payload, xetMetadataHeader(payload))
	if err := runXetDownload(t, server.URL, t.TempDir(), nil); err != nil {
		t.Fatalf("Download: %v", err)
	}
	if got := counters.resolveHead.Load(); got != 0 {
		t.Fatalf("metadata requests = %d, want 0 without a helper", got)
	}
	if got := counters.resolveGet.Load(); got == 0 {
		t.Fatal("HTTP payload was never requested")
	}
}

// An incompatible installed helper falls back to HTTP without a Xet metadata
// request.
func TestDownloadWithIncompatibleInstalledHelperKeepsHTTP(t *testing.T) {
	helperDir := t.TempDir()
	_, marker := installFakeXetHelper(t, helperDir, "mismatch")
	withXetHelperSearchDir(t, helperDir)
	payload := []byte("incompatible helper payload")
	server, counters := newXetDownloadHub(t, payload, xetMetadataHeader(payload))

	if err := runXetDownload(t, server.URL, t.TempDir(), nil); err != nil {
		t.Fatalf("Download: %v", err)
	}
	waitXetMarker(t, marker, "helper-start")
	if got := counters.resolveHead.Load(); got != 0 {
		t.Fatalf("metadata requests = %d, want 0 for an incompatible helper", got)
	}
	if got := counters.resolveGet.Load(); got == 0 {
		t.Fatal("HTTP payload was never requested")
	}
}

// A cache hit returns before transport selection, so the helper is not even
// started.
func TestInstalledXetHelperIsNotStartedForCacheHit(t *testing.T) {
	payload := []byte("cache hit payload")
	server, _ := newXetDownloadHub(t, payload, xetMetadataHeader(payload))
	out := t.TempDir()

	// The first run over HTTP seeds the destination.
	withXetHelperSearchDir(t, t.TempDir())
	if err := runXetDownload(t, server.URL, out, nil); err != nil {
		t.Fatalf("first Download: %v", err)
	}

	helperDir := t.TempDir()
	_, marker := installFakeXetHelper(t, helperDir, "success")
	withXetHelperSearchDir(t, helperDir)

	if err := runXetDownload(t, server.URL, out, nil); err != nil {
		t.Fatalf("second Download: %v", err)
	}
	if !xetMarkerMissing(t, marker) {
		t.Fatal("the helper was started for a cache hit")
	}
}

// The installed transport's probe follows the helper's session: after the
// shared helper dies, a new selection is a capability miss (HTTP), never the
// sticky session error. The run owner still closes the helper exactly once.
func TestInstalledXetTransportProbeIsAMissAfterSessionFailure(t *testing.T) {
	dir := t.TempDir()
	installFakeXetHelper(t, dir, "partial_crash")
	tr := newInstalledXetTransport(context.Background(), dir, nil)
	if tr == nil {
		t.Fatal("the installed helper was not resolved")
	}
	if capability, err := tr.probe(context.Background()); err != nil || capability != xetHelperCompatible {
		t.Fatalf("probe = %v, %v; want compatible", capability, err)
	}
	req := fakeXetTransferRequest(t)
	req.Auth = xetAuthDescriptor{casURL: fakeXetCASURL, token: fakeXetToken, expiresAt: time.Now().Add(time.Hour).Unix()}
	if err := tr.driver.Transfer(context.Background(), req, func(xetUnit) error { return nil }); !errors.Is(err, errXetHelperExited) {
		t.Fatalf("transfer error = %v, want errXetHelperExited", err)
	}
	if capability, err := tr.probe(context.Background()); err != nil || capability != xetHelperUnavailable {
		t.Fatalf("probe after the helper died = %v, %v; want a capability miss without error", capability, err)
	}
	if err := tr.close(); err != nil {
		t.Fatalf("close: %v", err)
	}
}

// A helper start interrupted by the item's own context is not a verdict for
// the run: the next item re-attempts instead of inheriting the context error.
func TestXetTransportResolverRetriesAfterCancelledStart(t *testing.T) {
	helperDir := t.TempDir()
	installFakeXetHelper(t, helperDir, "success")
	start := func(ctx context.Context) *xetTransport {
		return newInstalledXetTransport(ctx, helperDir, nil)
	}

	resolver := newXetTransportResolver(nil)
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	first := resolver.resolve(cancelled, start)
	if first == nil || !first.startCancelled {
		t.Fatalf("first resolve = %+v, want a cancelled-start transport", first)
	}
	if _, err := first.probe(context.Background()); !errors.Is(err, context.Canceled) {
		t.Fatalf("the cancelled item's probe error = %v, want context.Canceled", err)
	}

	second := resolver.resolve(context.Background(), start)
	if second == nil || second.driver == nil || second.startCancelled {
		t.Fatalf("second resolve = %+v, want a re-attempted working transport", second)
	}
	if capability, err := second.probe(context.Background()); err != nil || capability != xetHelperCompatible {
		t.Fatalf("second probe = %v, %v; want a compatible helper", capability, err)
	}
	if err := second.close(); err != nil {
		t.Fatalf("close: %v", err)
	}
}

// A real helper failure is deterministic for the run and stays cached: later
// items receive the same failure instead of starting the helper again.
func TestXetTransportResolverCachesDeterministicFailure(t *testing.T) {
	starts := 0
	start := func(context.Context) *xetTransport {
		starts++
		return &xetTransport{probe: func(context.Context) (xetHelperCapability, error) {
			return xetHelperUnavailable, errXetHelperExited
		}}
	}
	resolver := newXetTransportResolver(nil)
	first := resolver.resolve(context.Background(), start)
	second := resolver.resolve(context.Background(), start)
	if starts != 1 {
		t.Fatalf("helper starts = %d, want the failure resolved once", starts)
	}
	if first != second {
		t.Fatalf("later resolve = %+v, want the cached failure %+v", second, first)
	}
}

// An injected transport is already resolved and is never started again.
func TestXetTransportResolverUsesInjectedTransport(t *testing.T) {
	injected := &xetTransport{probe: func(context.Context) (xetHelperCapability, error) {
		return xetHelperCompatible, nil
	}}
	resolver := newXetTransportResolver(injected)
	started := false
	got := resolver.resolve(context.Background(), func(context.Context) *xetTransport {
		started = true
		return nil
	})
	if got != injected || started {
		t.Fatalf("resolve = %+v, started = %v; want the injected transport without a start", got, started)
	}
}
