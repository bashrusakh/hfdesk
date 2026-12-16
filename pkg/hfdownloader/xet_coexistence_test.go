// Copyright 2026
// SPDX-License-Identifier: Apache-2.0

package hfdownloader

// Cross-transport coexistence at the Download boundary: a Xet-typed pair is
// preserved while HTTP downloads around it, and a valid HTTP v4 pair keeps its
// HTTP resume even when Xet capability is available.

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func xetDownloadItem(payload []byte) PlanItem {
	return PlanItem{
		RelativePath: "model.bin",
		Size:         int64(len(payload)),
		SHA256:       singleTestSHA(payload),
		LFS:          true,
		AcceptRanges: true,
	}
}

// seedXetResumePair writes a Xet-typed record owned by this process instance
// plus a preallocated payload of garbage.
func seedXetResumePair(t *testing.T, staging string, it PlanItem, job Job, commit string, units []RangeProgress) {
	t.Helper()
	if err := os.WriteFile(staging, bytes.Repeat([]byte{0xA5}, int(it.Size)), 0o644); err != nil {
		t.Fatal(err)
	}
	meta := IncompleteMeta{
		PID:          os.Getpid(),
		Instance:     processInstanceToken,
		Host:         processHostname,
		StartedAt:    time.Now().UTC(),
		Size:         it.Size,
		SHA256:       it.SHA256,
		Version:      xetStagingMetaVersion,
		Transport:    transportXet,
		Repo:         job.Repo,
		Commit:       commit,
		CommitPinned: true,
		Path:         it.RelativePath,
		XetUnits:     units,
	}
	if err := writeStagingMeta(staging+".meta", &meta); err != nil {
		t.Fatal(err)
	}
}

// seedForeignXetResumePair rewrites a seeded Xet record so its owner can be
// proven neither self nor dead from this process: another instance token and
// host. Its pair must survive every cleanup.
func seedForeignXetResumePair(t *testing.T, staging string, it PlanItem, job Job, commit string, units []RangeProgress) {
	t.Helper()
	seedXetResumePair(t, staging, it, job, commit, units)
	meta, err := readStagingMeta(staging + ".meta")
	if err != nil {
		t.Fatal(err)
	}
	meta.Instance = "foreign-instance"
	meta.Host = "foreign-host"
	meta.PID = 1
	if err := writeStagingMeta(staging+".meta", meta); err != nil {
		t.Fatal(err)
	}
}

// seedHTTPResumePair writes a valid HTTP v4 record with a committed prefix:
// [0,committed) holds the real bytes, the rest is garbage to be re-fetched.
func seedHTTPResumePair(t *testing.T, staging string, it PlanItem, job Job, commit string, committed int64, full []byte) {
	t.Helper()
	payload := bytes.Repeat([]byte{0xA5}, int(it.Size))
	copy(payload, full[:committed])
	if err := os.WriteFile(staging, payload, 0o644); err != nil {
		t.Fatal(err)
	}
	meta := IncompleteMeta{
		PID:          os.Getpid(),
		Instance:     processInstanceToken,
		Host:         processHostname,
		StartedAt:    time.Now().UTC(),
		Size:         it.Size,
		SHA256:       it.SHA256,
		Version:      stagingMetaVersion,
		Repo:         job.Repo,
		Commit:       commit,
		CommitPinned: true,
		Path:         it.RelativePath,
		Ranges:       []RangeProgress{{Start: 0, End: it.Size - 1, Committed: committed}},
	}
	if err := writeStagingMeta(staging+".meta", &meta); err != nil {
		t.Fatal(err)
	}
}

func TestDownloadRoutesHTTPAroundXetResumeRecord(t *testing.T) {
	payload := rangedTestPayload(4096)
	it := xetDownloadItem(payload)
	job := Job{Repo: "owner/repo", Revision: "main"}
	units := []RangeProgress{
		{Start: 0, End: 2047, Done: true},
		{Start: 2048, End: 4095},
	}
	run := func(t *testing.T, seed func(*testing.T, string)) (staging string) {
		t.Helper()
		srv, _ := newXetDownloadHub(t, payload, nil)
		out := t.TempDir()
		base, err := DestinationBase(out, "owner/repo")
		if err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(base, 0o755); err != nil {
			t.Fatal(err)
		}
		staging = filepath.Join(base, "model.bin") + ".incomplete"
		seed(t, staging)

		// The threshold would select the ranged route, so only the Xet-record
		// guard keeps it off the Xet pair.
		err = Download(context.Background(), job, Settings{
			OutputDir:          out,
			OwnershipDir:       t.TempDir(),
			Endpoint:           srv.URL,
			Verify:             "size",
			MultipartThreshold: "1KB",
			Concurrency:        2,
			Retries:            0,
			StallTimeout:       "0",
		}, nil)
		if err != nil {
			t.Fatalf("Download: %v", err)
		}
		assertExactFile(t, filepath.Join(base, "model.bin"), payload)
		return staging
	}

	t.Run("an owned pair is removed after HTTP publication", func(t *testing.T) {
		staging := run(t, func(t *testing.T, staging string) {
			seedXetResumePair(t, staging, it, job, xetTestCommit, units)
		})
		for _, p := range []string{staging, staging + ".meta"} {
			if _, err := os.Stat(p); !errors.Is(err, os.ErrNotExist) {
				t.Errorf("owned Xet artifact %s survived HTTP publication, stat err = %v", filepath.Base(p), err)
			}
		}
	})

	t.Run("a foreign pair is preserved", func(t *testing.T) {
		var beforePayload, beforeMeta []byte
		staging := run(t, func(t *testing.T, staging string) {
			seedForeignXetResumePair(t, staging, it, job, xetTestCommit, units)
			var err error
			if beforePayload, err = os.ReadFile(staging); err != nil {
				t.Fatal(err)
			}
			if beforeMeta, err = os.ReadFile(staging + ".meta"); err != nil {
				t.Fatal(err)
			}
		})
		afterPayload, err := os.ReadFile(staging)
		if err != nil {
			t.Fatalf("the foreign Xet payload was removed: %v", err)
		}
		afterMeta, err := os.ReadFile(staging + ".meta")
		if err != nil {
			t.Fatalf("the foreign Xet record was removed: %v", err)
		}
		if !bytes.Equal(beforePayload, afterPayload) || !bytes.Equal(beforeMeta, afterMeta) {
			t.Fatal("the HTTP route mutated the foreign Xet resume pair")
		}
	})
}

func TestDownloadKeepsHTTPResumeWhenXetCapable(t *testing.T) {
	payload := rangedTestPayload(8192)
	srv, counters := newXetDownloadHub(t, payload, xetMetadataHeader(payload))
	out := t.TempDir()
	base, err := DestinationBase(out, "owner/repo")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(base, 0o755); err != nil {
		t.Fatal(err)
	}
	publish := filepath.Join(base, "model.bin")
	staging := publish + ".incomplete"
	it := xetDownloadItem(payload)
	job := Job{Repo: "owner/repo", Revision: "main"}
	const committed = 4096
	seedHTTPResumePair(t, staging, it, job, xetTestCommit, committed, payload)

	transfers := 0
	xet := &xetTransport{
		probe: func(context.Context) (xetHelperCapability, error) { return xetHelperCompatible, nil },
		driver: xetDriverFunc(func(context.Context, xetTransferRequest, func(xetUnit) error) error {
			transfers++
			return errors.New("Xet must not run over a valid HTTP resume pair")
		}),
	}
	err = Download(context.Background(), job, Settings{
		OutputDir:          out,
		OwnershipDir:       t.TempDir(),
		Endpoint:           srv.URL,
		Verify:             "size",
		MultipartThreshold: "1KB",
		Concurrency:        2,
		Retries:            0,
		StallTimeout:       "0",
		xet:                xet,
	}, nil)
	if err != nil {
		t.Fatalf("Download: %v", err)
	}
	if transfers != 0 {
		t.Fatalf("Xet transfer calls = %d, want 0 while a valid HTTP pair exists", transfers)
	}
	ranges := counters.recordedRanges()
	if len(ranges) == 0 {
		t.Fatal("no ranged payload request was made")
	}
	// The plan's one-byte addressing probe is also a ranged GET; the transfer
	// itself must resume from the committed prefix instead of switching
	// transports or restarting from zero.
	want := "bytes=4096-8191"
	if !slices.Contains(ranges, want) {
		t.Fatalf("Range headers = %v, want %q (resume from the committed prefix)", ranges, want)
	}
	assertExactFile(t, publish, payload)
}

// A non-resumable HTTP v4 pair is not resumable state, so Xet may be selected;
// the Xet checkpoint preserves the HTTP-owned pair and refuses, and the item
// must fall back to the HTTP route (which discards and retries it) instead of
// failing. The resumable counterpart stays on HTTP as
// TestDownloadKeepsHTTPResumeWhenXetCapable establishes.
func TestDownloadFallsBackToHTTPForNonResumableHTTPPair(t *testing.T) {
	payload := rangedTestPayload(8192)
	srv, counters := newXetDownloadHub(t, payload, xetMetadataHeader(payload))
	out := t.TempDir()
	base, err := DestinationBase(out, "owner/repo")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(base, 0o755); err != nil {
		t.Fatal(err)
	}
	publish := filepath.Join(base, "model.bin")
	staging := publish + ".incomplete"
	it := xetDownloadItem(payload)
	job := Job{Repo: "owner/repo", Revision: "main"}
	// Identity mismatch: owned by this process, but not matching the resolved
	// plan, so the HTTP claim will discard it.
	seedHTTPResumePair(t, staging, it, job, "different-commit", 4096, payload)

	transfers := 0
	probes := 0
	xet := &xetTransport{
		probe: func(context.Context) (xetHelperCapability, error) {
			probes++
			return xetHelperCompatible, nil
		},
		driver: xetDriverFunc(func(context.Context, xetTransferRequest, func(xetUnit) error) error {
			transfers++
			return errors.New("Xet must not run over an HTTP-owned pair")
		}),
	}
	err = Download(context.Background(), job, Settings{
		OutputDir:          out,
		OwnershipDir:       t.TempDir(),
		Endpoint:           srv.URL,
		Verify:             "size",
		MultipartThreshold: "1KB",
		Concurrency:        2,
		Retries:            0,
		StallTimeout:       "0",
		xet:                xet,
	}, nil)
	if err != nil {
		t.Fatalf("Download: %v", err)
	}
	if transfers != 0 {
		t.Fatalf("Xet transfer calls = %d, want 0 after the HTTP pair was preserved", transfers)
	}
	if probes != 1 {
		t.Fatalf("Xet capability probes = %d, want 1 (the Xet checkpoint must have been attempted)", probes)
	}
	if counters.resolveGet.Load() == 0 {
		t.Fatal("the HTTP route did not run after the Xet refusal")
	}
	assertExactFile(t, publish, payload)
}

// An already-published blob with repaired links also makes a preserved Xet
// pair obsolete: it is removed under its claim, not left beside the blob.
func TestDownloadBlobExistsRemovesOwnedXetPair(t *testing.T) {
	if !ownershipOSLockAvailable {
		t.Skip("this platform has no OS ownership lock primitive")
	}
	payload := rangedTestPayload(4096)
	sha := singleTestSHA(payload)
	srv, _ := newXetDownloadHub(t, payload, nil)
	cacheDir := t.TempDir()
	repo := ownershipContractRepo(t, cacheDir)
	if err := os.WriteFile(repo.BlobPath(sha), payload, 0o644); err != nil {
		t.Fatal(err)
	}
	it := xetDownloadItem(payload)
	job := Job{Repo: "owner/model", Revision: "main"}
	seedXetResumePair(t, repo.IncompletePath(sha), it, job, xetTestCommit, []RangeProgress{{Start: 0, End: int64(len(payload)) - 1}})

	out := runXetCacheDownload(xetCacheSettings(cacheDir, srv.URL), nil)
	if out.err != nil {
		t.Fatalf("Download: %v", out.err)
	}
	assertXetPairGone(t, repo.IncompletePath(sha))
	assertXetCacheLinks(t, cacheDir)
}

// xetMetadataHeader builds Xet resolve metadata for payload.
func xetMetadataHeader(payload []byte) http.Header {
	h := http.Header{}
	setXetMetadataHeaders(h, xetTestFileID, xetTestCommit, int64(len(payload)), xetTestAuthRoute)
	return h
}

func TestFinalizeBlobRefusesXetResumePair(t *testing.T) {
	cache := NewHFCache(t.TempDir())
	repo, err := cache.Repo("owner/model", RepoTypeModel)
	if err != nil {
		t.Fatal(err)
	}
	if err := repo.EnsureDirs(); err != nil {
		t.Fatal(err)
	}
	payload := []byte("xet staged payload")
	sha := singleTestSHA(payload)
	staging, metaPath, blob := repo.IncompletePath(sha), repo.IncompleteMetaPath(sha), repo.BlobPath(sha)
	if err := os.WriteFile(staging, payload, 0o644); err != nil {
		t.Fatal(err)
	}
	meta := IncompleteMeta{
		PID:       os.Getpid(),
		Instance:  processInstanceToken,
		Host:      processHostname,
		Size:      int64(len(payload)),
		Version:   xetStagingMetaVersion,
		Transport: transportXet,
		Repo:      "owner/model",
		Path:      "model.bin",
		XetUnits:  []RangeProgress{{Start: 0, End: int64(len(payload)) - 1, Done: true}},
	}
	if err := writeStagingMeta(metaPath, &meta); err != nil {
		t.Fatal(err)
	}

	err = repo.FinalizeBlob(sha)
	if err == nil || !strings.Contains(err.Error(), "Xet resume state") {
		t.Fatalf("FinalizeBlob error = %v, want the Xet resume refusal", err)
	}
	if _, statErr := os.Stat(blob); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("the Xet pair was published, stat error = %v", statErr)
	}
	if _, statErr := os.Stat(staging); statErr != nil {
		t.Fatalf("the Xet payload was not preserved: %v", statErr)
	}
}
