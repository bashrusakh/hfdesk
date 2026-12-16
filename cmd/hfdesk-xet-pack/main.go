// Copyright 2026
// SPDX-License-Identifier: Apache-2.0

// Command hfdesk-xet-pack gzips one built hfdesk-xet helper into the
// downloader's embed directory under its platform payload name.
//
// Usage, from the repository root:
//
//	go run ./cmd/hfdesk-xet-pack -helper cmd/hfdesk-xet/target/release/hfdesk-xet
//	go run ./cmd/hfdesk-xet-pack -helper dist/hfdesk-xet_windows_amd64.exe -goos windows -goarch amd64
//
// The output is <out>/hfdesk-xet_<goos>_<goarch>[.exe].gz, where <out>
// defaults to pkg/hfdownloader/xetbin/binaries. The raw helper is neither
// copied nor removed: release packaging keeps exactly one payload for the
// target platform in the embed directory, because a build embeds every file
// present at compile time (remove raw or other-platform leftovers yourself).
// The runtime rejects a decompressed payload above its fixed size bound and
// verifies SHA-256 over the decompressed bytes before publishing anything, so
// the helper is always installed from verified content.
//
// This is a local build-input tool. It is not wired into release CI.
package main

import (
	"compress/gzip"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
)

func main() {
	helper := flag.String("helper", "", "path to the built hfdesk-xet helper binary (required)")
	out := flag.String("out", filepath.Join("pkg", "hfdownloader", "xetbin", "binaries"), "embed directory that receives the .gz payload")
	goos := flag.String("goos", runtime.GOOS, "target GOOS of the helper")
	goarch := flag.String("goarch", runtime.GOARCH, "target GOARCH of the helper")
	flag.Parse()
	if *helper == "" {
		fmt.Fprintln(os.Stderr, "hfdesk-xet-pack: -helper is required")
		flag.Usage()
		os.Exit(2)
	}
	if err := run(*helper, *out, *goos, *goarch); err != nil {
		fmt.Fprintln(os.Stderr, "hfdesk-xet-pack:", err)
		os.Exit(1)
	}
}

// run compresses helperPath into outDir under the platform payload name. The
// write goes through a temporary file and a rename, so an interrupted run
// never leaves a partial .gz payload that a build would embed.
func run(helperPath, outDir, goos, goarch string) error {
	if !validPlatformPart(goos) {
		return fmt.Errorf("invalid -goos %q", goos)
	}
	if !validPlatformPart(goarch) {
		return fmt.Errorf("invalid -goarch %q", goarch)
	}
	data, err := os.ReadFile(helperPath)
	if err != nil {
		return err
	}
	if len(data) == 0 {
		return fmt.Errorf("%s is empty", helperPath)
	}
	if err := os.MkdirAll(outDir, 0o755); err != nil {
		return err
	}
	name := "hfdesk-xet_" + goos + "_" + goarch
	if goos == "windows" {
		name += ".exe"
	}
	target := filepath.Join(outDir, name+".gz")

	tmp, err := os.CreateTemp(outDir, ".hfdesk-xet-pack-*.tmp")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	fail := func(err error) error {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
		return err
	}
	zw, err := gzip.NewWriterLevel(tmp, gzip.BestCompression)
	if err != nil {
		return fail(err)
	}
	if _, err := zw.Write(data); err != nil {
		return fail(err)
	}
	if err := zw.Close(); err != nil {
		return fail(err)
	}
	if err := tmp.Sync(); err != nil {
		return fail(err)
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpName)
		return err
	}
	if err := os.Rename(tmpName, target); err != nil {
		_ = os.Remove(tmpName)
		return err
	}
	info, err := os.Stat(target)
	if err != nil {
		return err
	}
	fmt.Printf("packed %s (%d bytes) -> %s (%d bytes, %.1f%%)\n",
		helperPath, len(data), target, info.Size(),
		100*float64(info.Size())/float64(len(data)))
	return nil
}

// validPlatformPart rejects a GOOS/GOARCH value that would escape outDir or
// name a non-directory entry when joined into the payload name.
func validPlatformPart(value string) bool {
	return value != "" && value != "." && value != ".." && !strings.ContainsAny(value, `/\`)
}
