// Copyright 2026
// SPDX-License-Identifier: Apache-2.0

package hfdownloader

// Embedded-helper tests: a fake payload is injected through the unexported
// payload seam, so nothing here depends on the real Rust binary or on a
// release build carrying one.

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"testing/fstest"
)

// withEmbeddedXetPayload injects payload as this platform's embedded helper
// and points extraction at a private temporary cache root. It returns the
// cache root and restores both seams when the test ends.
func withEmbeddedXetPayload(t *testing.T, payload []byte) string {
	t.Helper()
	cache := t.TempDir()
	originalFS, originalCacheDir := xetEmbeddedHelperFS, xetHelperCacheDir
	xetEmbeddedHelperFS = fstest.MapFS{
		xetEmbeddedHelperPath(): &fstest.MapFile{Data: payload},
	}
	xetHelperCacheDir = func() (string, error) { return cache, nil }
	t.Cleanup(func() {
		xetEmbeddedHelperFS = originalFS
		xetHelperCacheDir = originalCacheDir
	})
	return cache
}

func TestEmbeddedXetHelperExtractsPrivateExecutable(t *testing.T) {
	payload := []byte("#!/bin/sh\nexit 0\n")
	cache := withEmbeddedXetPayload(t, payload)

	path, err := extractEmbeddedXetHelper()
	if err != nil {
		t.Fatalf("extract: %v", err)
	}
	if !filepath.IsAbs(path) {
		t.Fatalf("extracted path %q is not absolute", path)
	}
	if !strings.HasPrefix(path, cache+string(os.PathSeparator)) {
		t.Fatalf("extracted path %q is not under the cache root", path)
	}
	if base := filepath.Base(path); base != xetHelperExecutableName() {
		t.Fatalf("helper file = %q, want %q", base, xetHelperExecutableName())
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read the extracted helper: %v", err)
	}
	if !bytes.Equal(data, payload) {
		t.Fatalf("extracted bytes = %q, want the payload", data)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat the extracted helper: %v", err)
	}
	if !info.Mode().IsRegular() {
		t.Fatalf("extracted helper mode = %s, want a regular file", info.Mode())
	}
	digest := sha256.Sum256(payload)
	if got, want := filepath.Base(filepath.Dir(path)), hex.EncodeToString(digest[:xetHelperDigestPrefixBytes]); got != want {
		t.Fatalf("content-addressed directory = %q, want %q", got, want)
	}
	if runtime.GOOS != "windows" {
		if perm := info.Mode().Perm(); perm != 0o500 {
			t.Fatalf("helper permissions = %o, want 0500", perm)
		}
		for name, dir := range map[string]string{
			"group": filepath.Dir(path),
			"owner": filepath.Dir(filepath.Dir(path)),
		} {
			dirInfo, err := os.Stat(dir)
			if err != nil {
				t.Fatalf("stat the %s dir: %v", name, err)
			}
			if perm := dirInfo.Mode().Perm(); perm != 0o700 {
				t.Fatalf("%s dir permissions = %o, want 0700", name, perm)
			}
		}
	}
}

func TestEmbeddedXetHelperReusesVerifiedFile(t *testing.T) {
	withEmbeddedXetPayload(t, []byte("reuse payload"))

	first, err := extractEmbeddedXetHelper()
	if err != nil {
		t.Fatalf("first extract: %v", err)
	}
	firstInfo, err := os.Stat(first)
	if err != nil {
		t.Fatal(err)
	}
	second, err := extractEmbeddedXetHelper()
	if err != nil {
		t.Fatalf("second extract: %v", err)
	}
	if first != second {
		t.Fatalf("second extract = %q, want the same path %q", second, first)
	}
	secondInfo, err := os.Stat(second)
	if err != nil {
		t.Fatal(err)
	}
	if !os.SameFile(firstInfo, secondInfo) {
		t.Fatal("a verified helper was rewritten instead of reused")
	}
	entries, err := os.ReadDir(filepath.Dir(second))
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), ".hfdesk-xet-") {
			t.Fatalf("temporary residue left behind: %s", entry.Name())
		}
	}
}

func TestEmbeddedXetHelperReplacesTamperedFile(t *testing.T) {
	payload := []byte("genuine payload")
	withEmbeddedXetPayload(t, payload)

	path, err := extractEmbeddedXetHelper()
	if err != nil {
		t.Fatalf("extract: %v", err)
	}
	if err := os.Chmod(path, 0o700); err != nil {
		t.Fatalf("make the helper writable: %v", err)
	}
	if err := os.WriteFile(path, []byte("tampered payload"), 0o600); err != nil {
		t.Fatalf("tamper with the helper: %v", err)
	}

	replaced, err := extractEmbeddedXetHelper()
	if err != nil {
		t.Fatalf("re-extract: %v", err)
	}
	if replaced != path {
		t.Fatalf("re-extract = %q, want the same content-addressed path %q", replaced, path)
	}
	data, err := os.ReadFile(replaced)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(data, payload) {
		t.Fatalf("helper bytes = %q, want the genuine payload", data)
	}
	if runtime.GOOS != "windows" {
		info, err := os.Stat(replaced)
		if err != nil {
			t.Fatal(err)
		}
		if perm := info.Mode().Perm(); perm != 0o500 {
			t.Fatalf("replaced helper permissions = %o, want 0500", perm)
		}
	}
}

func TestEmbeddedXetHelperRefusesSymlinkTarget(t *testing.T) {
	payload := []byte("symlink payload")
	withEmbeddedXetPayload(t, payload)

	path, err := extractEmbeddedXetHelper()
	if err != nil {
		t.Fatalf("extract: %v", err)
	}
	victim := filepath.Join(t.TempDir(), "victim")
	if err := os.WriteFile(victim, []byte("untouched"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(victim, path); err != nil {
		t.Skipf("symlinks are unavailable: %v", err)
	}

	got, err := extractEmbeddedXetHelper()
	if err != nil {
		t.Fatalf("extract over a symlink: %v", err)
	}
	info, err := os.Lstat(got)
	if err != nil {
		t.Fatal(err)
	}
	if !info.Mode().IsRegular() {
		t.Fatalf("target mode = %s, want the symlink replaced by a regular file", info.Mode())
	}
	data, err := os.ReadFile(got)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(data, payload) {
		t.Fatalf("helper bytes = %q, want the payload", data)
	}
	victimData, err := os.ReadFile(victim)
	if err != nil {
		t.Fatal(err)
	}
	if string(victimData) != "untouched" {
		t.Fatalf("the symlink victim was modified: %q", victimData)
	}
}

func TestEmbeddedXetHelperRefusesSymlinkedCacheDir(t *testing.T) {
	cache := withEmbeddedXetPayload(t, []byte("payload"))
	realDir := t.TempDir()
	if err := os.Symlink(realDir, filepath.Join(cache, xetHelperCacheOwner)); err != nil {
		t.Skipf("symlinks are unavailable: %v", err)
	}

	if _, err := extractEmbeddedXetHelper(); err == nil {
		t.Fatal("extraction accepted a symlinked cache directory")
	}
	entries, err := os.ReadDir(realDir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Fatalf("extraction wrote through the symlink: %v", entries)
	}
}

func TestEmbeddedXetHelperConcurrentExtraction(t *testing.T) {
	payload := []byte("concurrent payload")
	withEmbeddedXetPayload(t, payload)

	const workers = 8
	paths := make([]string, workers)
	errs := make([]error, workers)
	var wg sync.WaitGroup
	for i := range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			paths[i], errs[i] = extractEmbeddedXetHelper()
		}()
	}
	wg.Wait()
	for i := range workers {
		if errs[i] != nil {
			t.Fatalf("extractor %d: %v", i, errs[i])
		}
		if paths[i] != paths[0] {
			t.Fatalf("extractor %d = %q, want the shared path %q", i, paths[i], paths[0])
		}
	}
	data, err := os.ReadFile(paths[0])
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(data, payload) {
		t.Fatalf("concurrently extracted bytes = %q, want the payload", data)
	}
	entries, err := os.ReadDir(filepath.Dir(paths[0]))
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), ".hfdesk-xet-") {
			t.Fatalf("concurrent extraction left temporary residue: %s", entry.Name())
		}
	}
}

func TestEmbeddedXetHelperAbsentIsACapabilityMiss(t *testing.T) {
	cases := map[string]fstest.MapFS{
		"no payload":             {},
		"another platform":       {"binaries/hfdesk-xet_plan9_riscv64": &fstest.MapFile{Data: []byte("other")}},
		"empty platform payload": {xetEmbeddedHelperPath(): &fstest.MapFile{}},
	}
	for name, files := range cases {
		t.Run(name, func(t *testing.T) {
			original := xetEmbeddedHelperFS
			xetEmbeddedHelperFS = files
			t.Cleanup(func() { xetEmbeddedHelperFS = original })

			path, err := extractEmbeddedXetHelper()
			if !errors.Is(err, errXetEmbeddedHelperAbsent) {
				t.Fatalf("extract = %q, %v; want the absent capability miss", path, err)
			}
			if path != "" {
				t.Fatalf("extract returned %q with the absent capability miss", path)
			}
		})
	}
}

// installEmbeddedFakeXetHelper embeds this test binary as the platform helper
// payload and selects the existing fake-helper mode, so the embedded fallback
// can be driven end to end without the Rust binary.
func installEmbeddedFakeXetHelper(t *testing.T, mode string) (marker string) {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("resolve the test executable: %v", err)
	}
	payload, err := os.ReadFile(exe)
	if err != nil {
		t.Fatalf("read the test executable: %v", err)
	}
	withEmbeddedXetPayload(t, payload)
	marker = filepath.Join(t.TempDir(), "helper-marker")
	t.Setenv(xetFakeHelperEnv, "1")
	t.Setenv(xetFakeModeEnv, mode)
	t.Setenv(xetFakeMarkerEnv, marker)
	return marker
}

// Without an external helper the embedded one is extracted and started.
func TestInstalledXetTransportFallsBackToEmbeddedHelper(t *testing.T) {
	marker := installEmbeddedFakeXetHelper(t, "success")

	tr := newInstalledXetTransport(context.Background(), t.TempDir())
	if tr == nil {
		t.Fatal("the embedded helper was not used")
	}
	defer func() { _ = tr.close() }()
	if capability, err := tr.probe(context.Background()); err != nil || capability != xetHelperCompatible {
		t.Fatalf("probe = %v, %v; want a compatible embedded helper", capability, err)
	}
	waitXetMarker(t, marker, "helper-start")
}

// The installed helper is the first choice: the embedded payload is never
// even extracted when discovery finds one.
func TestInstalledXetTransportPrefersExternalHelper(t *testing.T) {
	dir := t.TempDir()
	installFakeXetHelper(t, dir, "success")

	original := xetHelperCacheDir
	xetHelperCacheDir = func() (string, error) {
		t.Error("embedded extraction ran despite an installed helper")
		return "", errors.New("no cache")
	}
	t.Cleanup(func() { xetHelperCacheDir = original })

	tr := newInstalledXetTransport(context.Background(), dir)
	if tr == nil {
		t.Fatal("the installed helper was not used")
	}
	_ = tr.close()
}

// A failed extraction is a capability miss with a warning: the HTTP transport
// stays available and no path reaches the log.
func TestInstalledXetTransportEmbeddedExtractionFailureKeepsHTTP(t *testing.T) {
	cache := withEmbeddedXetPayload(t, []byte("payload"))
	if err := os.WriteFile(filepath.Join(cache, xetHelperCacheOwner), []byte("not a directory"), 0o600); err != nil {
		t.Fatal(err)
	}
	rawLog := installRawLogger(t)

	if tr := newInstalledXetTransport(context.Background(), t.TempDir()); tr != nil {
		if tr.close != nil {
			_ = tr.close()
		}
		t.Fatalf("transport = %+v, want nil after a refused extraction", tr)
	}
	if !strings.Contains(rawLog.String(), "embedded xet helper could not be extracted") {
		t.Fatalf("the extraction failure was not logged: %s", rawLog.String())
	}
	if strings.Contains(rawLog.String(), cache) {
		t.Fatalf("the cache path leaked into the log: %s", rawLog.String())
	}
}
