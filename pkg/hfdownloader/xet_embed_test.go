// Copyright 2026
// SPDX-License-Identifier: Apache-2.0

package hfdownloader

// Embedded-helper tests: a fake payload is injected through the unexported
// payload seam, so nothing here depends on the real Rust binary or on a
// release build carrying one.

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/fstest"
	"time"
)

// withEmbeddedXetFiles injects files as this platform's embedded payload
// source and points extraction at a private temporary cache root. It returns
// the cache root and restores both seams when the test ends.
func withEmbeddedXetFiles(t *testing.T, files fstest.MapFS) string {
	t.Helper()
	cache := t.TempDir()
	originalFS, originalCacheDir := xetEmbeddedHelperFS, xetHelperCacheDir
	xetEmbeddedHelperFS = files
	xetHelperCacheDir = func() (string, error) { return cache, nil }
	t.Cleanup(func() {
		xetEmbeddedHelperFS = originalFS
		xetHelperCacheDir = originalCacheDir
	})
	return cache
}

// withEmbeddedXetPayload injects payload as this platform's raw embedded
// helper.
func withEmbeddedXetPayload(t *testing.T, payload []byte) string {
	t.Helper()
	return withEmbeddedXetFiles(t, fstest.MapFS{
		xetEmbeddedHelperPath(): &fstest.MapFile{Data: payload},
	})
}

// gzipPayload compresses payload for the embedded gzip form.
func gzipPayload(t *testing.T, payload []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	if _, err := zw.Write(payload); err != nil {
		t.Fatalf("gzip the payload: %v", err)
	}
	if err := zw.Close(); err != nil {
		t.Fatalf("finish the gzip payload: %v", err)
	}
	return buf.Bytes()
}

// withEmbeddedXetGzipPayload injects the gzip form of payload.
func withEmbeddedXetGzipPayload(t *testing.T, payload []byte) string {
	t.Helper()
	return withEmbeddedXetFiles(t, fstest.MapFS{
		xetEmbeddedHelperGzipPath(): &fstest.MapFile{Data: gzipPayload(t, payload)},
	})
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

func TestEmbeddedXetHelperExtractsGzipPayload(t *testing.T) {
	payload := []byte("#!/bin/sh\nexit 0\n")
	withEmbeddedXetGzipPayload(t, payload)

	path, err := extractEmbeddedXetHelper()
	if err != nil {
		t.Fatalf("extract: %v", err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read the extracted helper: %v", err)
	}
	if !bytes.Equal(data, payload) {
		t.Fatalf("extracted bytes = %q, want the decompressed payload", data)
	}
	digest := sha256.Sum256(payload)
	if got, want := filepath.Base(filepath.Dir(path)), hex.EncodeToString(digest[:xetHelperDigestPrefixBytes]); got != want {
		t.Fatalf("content-addressed directory = %q, want the SHA-256 of the decompressed bytes %q", got, want)
	}
}

func TestEmbeddedXetHelperPrefersGzipPayload(t *testing.T) {
	want := []byte("gzip wins")
	withEmbeddedXetFiles(t, fstest.MapFS{
		xetEmbeddedHelperPath():     &fstest.MapFile{Data: []byte("raw loses")},
		xetEmbeddedHelperGzipPath(): &fstest.MapFile{Data: gzipPayload(t, want)},
	})

	path, err := extractEmbeddedXetHelper()
	if err != nil {
		t.Fatalf("extract: %v", err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(data, want) {
		t.Fatalf("extracted bytes = %q, want the gzip payload %q", data, want)
	}
}

func TestEmbeddedXetHelperRejectsOversizedPayload(t *testing.T) {
	original := xetHelperMaxPayloadBytes
	xetHelperMaxPayloadBytes = 8
	t.Cleanup(func() { xetHelperMaxPayloadBytes = original })

	payload := []byte("0123456789") // 10 bytes, above the injected bound
	cases := map[string]fstest.MapFS{
		"raw":  {xetEmbeddedHelperPath(): &fstest.MapFile{Data: payload}},
		"gzip": {xetEmbeddedHelperGzipPath(): &fstest.MapFile{Data: gzipPayload(t, payload)}},
	}
	for name, files := range cases {
		t.Run(name, func(t *testing.T) {
			cache := withEmbeddedXetFiles(t, files)
			path, err := extractEmbeddedXetHelper()
			if err == nil {
				t.Fatalf("extract = %q, nil; want the oversize rejection", path)
			}
			if path != "" {
				t.Fatalf("extract returned %q with an error", path)
			}
			if errors.Is(err, errXetEmbeddedHelperAbsent) {
				t.Fatalf("an oversized payload was reported as absent: %v", err)
			}
			entries, readErr := os.ReadDir(cache)
			if readErr != nil {
				t.Fatal(readErr)
			}
			if len(entries) != 0 {
				t.Fatalf("an oversized payload wrote cache entries: %v", entries)
			}
		})
	}
}

func TestEmbeddedXetHelperRejectsCorruptGzipPayload(t *testing.T) {
	valid := gzipPayload(t, []byte("corrupt me"))
	badChecksum := append([]byte(nil), valid...)
	badChecksum[len(badChecksum)-1] ^= 0xff
	cases := map[string][]byte{
		"not gzip":     []byte("not a gzip stream"),
		"truncated":    valid[:len(valid)-6],
		"bad checksum": badChecksum,
	}
	for name, compressed := range cases {
		t.Run(name, func(t *testing.T) {
			withEmbeddedXetFiles(t, fstest.MapFS{
				xetEmbeddedHelperGzipPath(): &fstest.MapFile{Data: compressed},
			})
			path, err := extractEmbeddedXetHelper()
			if err == nil {
				t.Fatalf("extract = %q, nil; want the corrupt stream rejection", path)
			}
			if path != "" {
				t.Fatalf("extract returned %q with an error", path)
			}
			if errors.Is(err, errXetEmbeddedHelperAbsent) {
				t.Fatalf("a corrupt gzip payload was reported as absent: %v", err)
			}
		})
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

// replaceXetHelperBeforeOpen makes the next helper open observe a different
// inode at target, exactly as a concurrent extractor's atomic publication
// would: the open seam performs the replacement immediately before delegating
// to the real open. It reports whether the replacement happened.
func replaceXetHelperBeforeOpen(t *testing.T, target string, content []byte) *bool {
	t.Helper()
	original := xetHelperOpenFile
	replaced := false
	mode := os.FileMode(0o500)
	if runtime.GOOS == "windows" {
		// Windows cannot rename over a read-only entry; a real replacement
		// there goes through the bounded remove-and-retry publication.
		mode = 0o600
	}
	xetHelperOpenFile = func(path string) (*os.File, error) {
		if !replaced {
			replaced = true
			tmp := target + ".replacement"
			if err := os.WriteFile(tmp, content, mode); err != nil {
				t.Fatalf("write the replacement: %v", err)
			}
			if err := os.Rename(tmp, target); err != nil {
				t.Fatalf("replace the helper: %v", err)
			}
		}
		return original(path)
	}
	t.Cleanup(func() { xetHelperOpenFile = original })
	return &replaced
}

// A concurrent extractor can atomically publish the same content-addressed
// bytes between an earlier path observation and the open. The decision is made
// from the opened handle, so identical content is accepted while different
// content is still refused.
func TestEmbeddedXetHelperVerifiesOpenedContentNotPathIdentity(t *testing.T) {
	payload := []byte("payload verified from the handle")
	want := sha256.Sum256(payload)
	cases := map[string]struct {
		content []byte
		match   bool
	}{
		"identical replacement":  {content: payload, match: true},
		"mismatched replacement": {content: []byte("unverified bytes"), match: false},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			target := filepath.Join(t.TempDir(), "helper")
			mode := os.FileMode(0o500)
			if runtime.GOOS == "windows" {
				mode = 0o600
			}
			if err := os.WriteFile(target, payload, mode); err != nil {
				t.Fatal(err)
			}
			replaced := replaceXetHelperBeforeOpen(t, target, tc.content)
			matches, err := xetHelperFileMatches(target, want)
			if err != nil {
				t.Fatalf("verify: %v", err)
			}
			if !*replaced {
				t.Fatal("the open seam did not replace the helper")
			}
			if matches != tc.match {
				t.Fatalf("matches = %v, want %v for the replaced path", matches, tc.match)
			}
		})
	}
}

func TestEmbeddedXetHelperConcurrentExtraction(t *testing.T) {
	payload := []byte("concurrent payload")
	withEmbeddedXetPayload(t, payload)
	digest := sha256.Sum256(payload)

	originalLink, originalRename := xetHelperLink, xetHelperRename
	var linked, renamed atomic.Int64
	xetHelperLink = func(oldname, newname string) error {
		err := originalLink(oldname, newname)
		if err == nil {
			linked.Add(1)
		}
		return err
	}
	xetHelperRename = func(oldname, newname string) error {
		renamed.Add(1)
		return originalRename(oldname, newname)
	}
	t.Cleanup(func() {
		xetHelperLink = originalLink
		xetHelperRename = originalRename
	})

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
		// Every returned path must carry the payload, not just the last one.
		matches, err := xetHelperFileMatches(paths[i], digest)
		if err != nil || !matches {
			t.Fatalf("extractor %d returned unverified bytes: matches = %v, err = %v", i, matches, err)
		}
	}
	data, err := os.ReadFile(paths[0])
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(data, payload) {
		t.Fatalf("concurrently extracted bytes = %q, want the payload", data)
	}
	// Exactly one extractor creates the published name; every loser verifies
	// the winner instead of replacing it.
	if got := linked.Load(); got != 1 {
		t.Fatalf("successful no-replace publications = %d, want exactly 1", got)
	}
	if got := renamed.Load(); got != 0 {
		t.Fatalf("concurrent extraction renamed over a published helper %d times, want no replacement", got)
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

func TestEmbeddedXetHelperPrunesOldVersions(t *testing.T) {
	withEmbeddedXetPayload(t, []byte("prune payload"))
	path, err := extractEmbeddedXetHelper()
	if err != nil {
		t.Fatalf("extract: %v", err)
	}
	versionDir := filepath.Dir(path)
	group := filepath.Dir(versionDir)
	current := filepath.Base(versionDir)
	// The current version must survive even when it is the oldest.
	oldest := time.Now().Add(-10 * time.Hour)
	if err := os.Chtimes(versionDir, oldest, oldest); err != nil {
		t.Fatal(err)
	}
	ages := map[string]time.Duration{
		"0000000000000001": -4 * time.Hour,
		"0000000000000002": -3 * time.Hour,
		"0000000000000003": -2 * time.Hour,
		"0000000000000004": -1 * time.Hour,
	}
	for name, age := range ages {
		dir := filepath.Join(group, name)
		if err := os.Mkdir(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		stamp := time.Now().Add(age)
		if err := os.Chtimes(dir, stamp, stamp); err != nil {
			t.Fatal(err)
		}
	}

	if _, err := extractEmbeddedXetHelper(); err != nil {
		t.Fatalf("extract again: %v", err)
	}
	entries, err := os.ReadDir(group)
	if err != nil {
		t.Fatal(err)
	}
	got := make(map[string]bool, len(entries))
	for _, entry := range entries {
		got[entry.Name()] = true
	}
	want := map[string]bool{current: true, "0000000000000003": true, "0000000000000004": true}
	if len(got) != len(want) {
		t.Fatalf("surviving versions = %v, want %v", got, want)
	}
	for name := range want {
		if !got[name] {
			t.Fatalf("surviving versions = %v, want %v", got, want)
		}
	}
}

func TestEmbeddedXetHelperPruneIgnoresRemovalErrors(t *testing.T) {
	withEmbeddedXetPayload(t, []byte("prune error payload"))
	path, err := extractEmbeddedXetHelper()
	if err != nil {
		t.Fatalf("extract: %v", err)
	}
	group := filepath.Dir(filepath.Dir(path))
	for _, name := range []string{"0000000000000011", "0000000000000012", "0000000000000013", "0000000000000014"} {
		if err := os.Mkdir(filepath.Join(group, name), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	original := xetHelperRemoveAll
	xetHelperRemoveAll = func(string) error { return errors.New("sharing violation") }
	t.Cleanup(func() { xetHelperRemoveAll = original })

	if _, err := extractEmbeddedXetHelper(); err != nil {
		t.Fatalf("extract with a failing remover: %v", err)
	}
	entries, err := os.ReadDir(group)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 5 {
		t.Fatalf("version directories after a failed prune = %d, want the current one plus four untouched", len(entries))
	}
}

func TestEmbeddedXetHelperFailsClosedWhenTargetCannotBeReplaced(t *testing.T) {
	withEmbeddedXetPayload(t, []byte("genuine payload"))
	path, err := extractEmbeddedXetHelper()
	if err != nil {
		t.Fatalf("extract: %v", err)
	}
	if err := os.Chmod(path, 0o700); err != nil {
		t.Fatalf("make the helper writable: %v", err)
	}
	stale := []byte("stale payload")
	if err := os.WriteFile(path, stale, 0o600); err != nil {
		t.Fatalf("tamper with the helper: %v", err)
	}

	originalRename, originalRemove := xetHelperRename, xetHelperRemove
	xetHelperRename = func(string, string) error { return errors.New("sharing violation") }
	xetHelperRemove = func(string) error { return errors.New("sharing violation") }
	t.Cleanup(func() {
		xetHelperRename = originalRename
		xetHelperRemove = originalRemove
	})

	got, err := extractEmbeddedXetHelper()
	if err == nil {
		t.Fatalf("extract = %q, nil; want a bounded failure", got)
	}
	if got != "" {
		t.Fatalf("extract returned %q with an error; a stale file must never be returned", got)
	}
	data, readErr := os.ReadFile(path)
	if readErr != nil {
		t.Fatal(readErr)
	}
	if !bytes.Equal(data, stale) {
		t.Fatalf("the unreplaceable target changed unexpectedly: %q", data)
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

// testExecutablePayload returns this test binary's bytes: the payload the
// fake-helper fixtures embed and link, so an embedded and an adjacent helper
// can be made the same or a different release.
func testExecutablePayload(t *testing.T) []byte {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("resolve the test executable: %v", err)
	}
	payload, err := os.ReadFile(exe)
	if err != nil {
		t.Fatalf("read the test executable: %v", err)
	}
	return payload
}

// installEmbeddedFakeXetHelper embeds this test binary as the platform helper
// payload and selects the existing fake-helper mode, so the embedded fallback
// can be driven end to end without the Rust binary.
func installEmbeddedFakeXetHelper(t *testing.T, mode string) (marker string) {
	t.Helper()
	withEmbeddedXetPayload(t, testExecutablePayload(t))
	marker = filepath.Join(t.TempDir(), "helper-marker")
	t.Setenv(xetFakeHelperEnv, "1")
	t.Setenv(xetFakeModeEnv, mode)
	t.Setenv(xetFakeMarkerEnv, marker)
	return marker
}

// Without an external helper the embedded one is extracted and started.
func TestInstalledXetTransportFallsBackToEmbeddedHelper(t *testing.T) {
	clearXetProxyEnv(t)
	marker := installEmbeddedFakeXetHelper(t, "success")

	tr := newInstalledXetTransport(context.Background(), t.TempDir(), nil, 0)
	if tr == nil {
		t.Fatal("the embedded helper was not used")
	}
	defer func() { _ = tr.close() }()
	if capability, err := tr.probe(context.Background()); err != nil || capability != xetHelperCompatible {
		t.Fatalf("probe = %v, %v; want a compatible embedded helper", capability, err)
	}
	waitXetMarker(t, marker, "helper-start")
}

// Without an embedded payload the installed helper is used: no embedded
// extraction is attempted.
func TestInstalledXetTransportPrefersExternalHelper(t *testing.T) {
	clearXetProxyEnv(t)
	withEmbeddedXetFiles(t, fstest.MapFS{})
	dir := t.TempDir()
	installFakeXetHelper(t, dir, "success")

	original := xetHelperCacheDir
	xetHelperCacheDir = func() (string, error) {
		t.Error("embedded extraction ran despite an installed helper")
		return "", errors.New("no cache")
	}
	t.Cleanup(func() { xetHelperCacheDir = original })

	tr := newInstalledXetTransport(context.Background(), dir, nil, 0)
	if tr == nil {
		t.Fatal("the installed helper was not used")
	}
	_ = tr.close()
}

// A failed extraction is a capability miss with a warning: the HTTP transport
// stays available and no path reaches the log.
func TestInstalledXetTransportEmbeddedExtractionFailureKeepsHTTP(t *testing.T) {
	clearXetProxyEnv(t)
	cache := withEmbeddedXetPayload(t, []byte("payload"))
	if err := os.WriteFile(filepath.Join(cache, xetHelperCacheOwner), []byte("not a directory"), 0o600); err != nil {
		t.Fatal(err)
	}
	rawLog := installRawLogger(t)

	if tr := newInstalledXetTransport(context.Background(), t.TempDir(), nil, 0); tr != nil {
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
