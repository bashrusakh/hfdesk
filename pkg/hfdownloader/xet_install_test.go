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

// xetInstallTestAuth is a synthetic CAS session descriptor. The fake helper
// never contacts CAS; the values only let the client accept a transfer.
func xetInstallTestAuth() xetAuthDescriptor {
	return xetAuthDescriptor{
		casURL:    fakeXetCASURL,
		token:     fakeXetToken,
		expiresAt: time.Now().Add(time.Hour).Unix(),
	}
}

// withXetHelperSearchDir points installed-helper discovery at dir.
func withXetHelperSearchDir(t *testing.T, dir string) {
	t.Helper()
	original := xetHelperSearchDir
	xetHelperSearchDir = func() (string, error) { return dir, nil }
	t.Cleanup(func() { xetHelperSearchDir = original })
}

// withXetInstalledAuth sets the CAS descriptor used for the installed helper.
func withXetInstalledAuth(t *testing.T, auth xetAuthDescriptor) {
	t.Helper()
	original := xetInstalledAuth
	xetInstalledAuth = auth
	t.Cleanup(func() { xetInstalledAuth = original })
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
	withXetInstalledAuth(t, xetInstallTestAuth())
	if tr := newInstalledXetTransport(context.Background(), t.TempDir()); tr != nil {
		t.Fatalf("transport = %+v, want nil for an absent helper", tr)
	}
}

func TestInstalledXetTransportRejectsUnusableFiles(t *testing.T) {
	withXetInstalledAuth(t, xetInstallTestAuth())
	t.Run("directory", func(t *testing.T) {
		dir := t.TempDir()
		if err := os.Mkdir(filepath.Join(dir, xetHelperExecutableName()), 0o755); err != nil {
			t.Fatal(err)
		}
		if tr := newInstalledXetTransport(context.Background(), dir); tr != nil {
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
		if tr := newInstalledXetTransport(context.Background(), dir); tr != nil {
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
	withXetInstalledAuth(t, xetInstallTestAuth())

	if tr := newInstalledXetTransport(context.Background(), dir); tr != nil {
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
	withXetInstalledAuth(t, xetInstallTestAuth())

	if tr := newInstalledXetTransport(context.Background(), dir); tr != nil {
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
	withXetInstalledAuth(t, xetInstallTestAuth())

	if tr := newInstalledXetTransport(context.Background(), t.TempDir()); tr != nil {
		_ = tr.close()
		t.Fatalf("transport = %+v, want nil: PATH must never be searched", tr)
	}
	if !xetMarkerMissing(t, marker) {
		t.Fatal("a helper found through PATH was started")
	}

	// Control: the same fake is used when its own directory is passed.
	tr := newInstalledXetTransport(context.Background(), pathDir)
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
	withXetInstalledAuth(t, xetInstallTestAuth())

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
	withXetInstalledAuth(t, xetInstallTestAuth())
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
	withXetInstalledAuth(t, xetInstallTestAuth())

	if err := runXetDownload(t, server.URL, out, nil); err != nil {
		t.Fatalf("second Download: %v", err)
	}
	if !xetMarkerMissing(t, marker) {
		t.Fatal("the helper was started for a cache hit")
	}
}
