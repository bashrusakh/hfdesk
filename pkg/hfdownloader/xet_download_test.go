// Copyright 2026
// SPDX-License-Identifier: Apache-2.0

package hfdownloader

// Download-level Xet integration: the injected driver fills the typed staging
// pair through the checkpoint engine, and Go publishes the completed payload
// through the existing blob/flat owners. The fake driver exercises the
// boundary without spawning a helper.

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// xetCacheSettings is the cache-mode baseline for these tests: the ranged
// threshold would route the item, but Xet displaces it at selection.
func xetCacheSettings(cacheDir, endpoint string) Settings {
	cfg := ownershipContractSettings(cacheDir, endpoint, "0")
	cfg.Concurrency = 4
	return cfg
}

func xetTestTransport(driver xetTransferDriver) *xetTransport {
	return &xetTransport{
		probe:  func(context.Context) (xetHelperCapability, error) { return xetHelperCompatible, nil },
		driver: driver,
	}
}

func runXetCacheDownload(cfg Settings, xet *xetTransport) ownershipContractOutcome {
	cfg.xet = xet
	return runOwnershipContractDownload(context.Background(), cfg)
}

func assertXetPairPresent(t *testing.T, staging string) {
	t.Helper()
	for _, p := range []string{staging, staging + ".meta"} {
		if _, err := os.Stat(p); err != nil {
			t.Errorf("staging artifact %s was not preserved: %v", filepath.Base(p), err)
		}
	}
}

func assertXetPairGone(t *testing.T, staging string) {
	t.Helper()
	for _, p := range []string{staging, staging + ".meta"} {
		if _, err := os.Stat(p); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("staging artifact %s survived, stat err = %v", filepath.Base(p), err)
		}
	}
}

func assertNoXetPublication(t *testing.T, cacheDir string, repo *RepoDir, sha string) {
	t.Helper()
	if _, err := os.Stat(repo.BlobPath(sha)); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("a blob was published, stat err = %v", err)
	}
	assertXetCacheLinksMissing(t, cacheDir)
}

// assertXetCacheLinks checks the snapshot entry at the Xet test commit and the
// friendly view entry. The shared helper assumes the recording hub's commit.
func assertXetCacheLinks(t *testing.T, cacheDir string) {
	t.Helper()
	repoDir := filepath.Join(cacheDir, "hub", "models--owner--model")
	snap := filepath.Join(repoDir, "snapshots", xetTestCommit, "model.bin")
	if _, err := os.Lstat(snap); err != nil {
		t.Errorf("the snapshot entry %s is missing: %v", snap, err)
	}
	friendly := filepath.Join(cacheDir, "models", "owner", "model", "model.bin")
	if _, err := os.Lstat(friendly); err != nil {
		t.Errorf("the friendly entry %s is missing: %v", friendly, err)
	}
}

func assertXetCacheLinksMissing(t *testing.T, cacheDir string) {
	t.Helper()
	snap := filepath.Join(cacheDir, "hub", "models--owner--model", "snapshots", xetTestCommit, "model.bin")
	if _, err := os.Lstat(snap); !os.IsNotExist(err) {
		t.Errorf("the snapshot entry %s exists, err=%v", snap, err)
	}
}

// blockingXetDriver writes and checkpoints the first assigned unit, signals,
// then waits for cancellation and returns it.
type blockingXetDriver struct {
	payload []byte
	ready   chan xetUnit
}

func (d *blockingXetDriver) Transfer(ctx context.Context, req xetTransferRequest, completed func(xetUnit) error) error {
	f, err := os.OpenFile(req.Staging, os.O_RDWR, 0o644)
	if err != nil {
		return err
	}
	defer f.Close()
	u := req.Units[0]
	if _, err := (&xetUnitWriter{f: f, u: u}).WriteAt(d.payload[u.Start:u.End+1], u.Start); err != nil {
		return err
	}
	if err := completed(u); err != nil {
		return err
	}
	d.ready <- u
	<-ctx.Done()
	return ctx.Err()
}

// truncatingXetDriver runs the inner driver and then shortens the payload, so
// a complete-looking unit layout refers to a short file.
type truncatingXetDriver struct{ inner xetTransferDriver }

func (d truncatingXetDriver) Transfer(ctx context.Context, req xetTransferRequest, completed func(xetUnit) error) error {
	if err := d.inner.Transfer(ctx, req, completed); err != nil {
		return err
	}
	return os.Truncate(req.Staging, req.Size-1)
}

// Out-of-order reconstruction goes through the bounded unit writer, and the
// completed payload is published as the blob with its cache links exactly once.
func TestDownloadXetCachePublishesBlobAndLinks(t *testing.T) {
	if !ownershipOSLockAvailable {
		t.Skip("this platform has no OS ownership lock primitive")
	}
	payload := rangedTestPayload(4096)
	sha := singleTestSHA(payload)
	srv, counters := newXetDownloadHub(t, payload, xetMetadataHeader(payload))
	cacheDir := t.TempDir()
	repo := ownershipContractRepo(t, cacheDir)
	driver := &fakeXetDriver{payload: payload, order: []int{3, 1, 0, 2}}

	hashPassCount.Store(0)
	out := runXetCacheDownload(xetCacheSettings(cacheDir, srv.URL), xetTestTransport(driver))
	if out.err != nil {
		t.Fatalf("Download: %v", out.err)
	}
	if got := hashPassCount.Load(); got != 0 {
		t.Errorf("size-mode Xet transfer performed %d full-file hash passes, want 0", got)
	}
	if len(driver.requests) != 1 || len(driver.requests[0]) != 4 {
		t.Fatalf("driver requests = %v, want one request for the four fresh units", driver.requests)
	}
	if counters.resolveGet.Load() != 0 {
		t.Errorf("HTTP payload requests = %d, want 0 when Xet transferred the file", counters.resolveGet.Load())
	}
	assertExactFile(t, repo.BlobPath(sha), payload)
	assertXetCacheLinks(t, cacheDir)
	// The typed record of a published pair is removed under its claim.
	assertXetPairGone(t, repo.IncompletePath(sha))
}

// A failed Xet run leaves the pair intact; the next run asks the driver only
// for the units the record does not durably claim.
func TestDownloadXetResumeRequestsOnlyComplement(t *testing.T) {
	if !ownershipOSLockAvailable {
		t.Skip("this platform has no OS ownership lock primitive")
	}
	payload := rangedTestPayload(4096)
	sha := singleTestSHA(payload)
	srv, _ := newXetDownloadHub(t, payload, xetMetadataHeader(payload))
	cacheDir := t.TempDir()
	repo := ownershipContractRepo(t, cacheDir)
	cfg := xetCacheSettings(cacheDir, srv.URL)

	first := &fakeXetDriver{payload: payload, order: []int{0, 2}, stopAfter: 2}
	out := runXetCacheDownload(cfg, xetTestTransport(first))
	if out.err == nil || !errors.Is(out.err, errSimulatedXetStop) {
		t.Fatalf("first Download error = %v, want the simulated stop", out.err)
	}
	assertXetPairPresent(t, repo.IncompletePath(sha))
	record := readXetRecord(t, repo.IncompletePath(sha))
	if got := doneXetUnits(record.XetUnits); !slices.Equal(got, []xetUnit{{0, 1023}, {2048, 3071}}) {
		t.Fatalf("durable units after the failed run = %v", got)
	}

	second := &fakeXetDriver{payload: payload}
	out = runXetCacheDownload(cfg, xetTestTransport(second))
	if out.err != nil {
		t.Fatalf("second Download: %v", out.err)
	}
	want := []xetUnit{{1024, 2047}, {3072, 4095}}
	if len(second.requests) != 1 || !slices.Equal(second.requests[0], want) {
		t.Fatalf("restart requested %v, want only the complement %v", second.requests, want)
	}
	assertExactFile(t, repo.BlobPath(sha), payload)
	assertXetCacheLinks(t, cacheDir)
	assertXetPairGone(t, repo.IncompletePath(sha))
}

// A driver pre-start rejection hands the same file to the single-request HTTP
// path: the preserved Xet pair is never inherited or published, and the file
// completes from the Hub with no Xet unit committed.
func TestDownloadFallsBackToHTTPOnDriverPreStartRejection(t *testing.T) {
	if !ownershipOSLockAvailable {
		t.Skip("this platform has no OS ownership lock primitive")
	}
	payload := rangedTestPayload(4096)
	sha := singleTestSHA(payload)
	srv, counters := newXetDownloadHub(t, payload, xetMetadataHeader(payload))
	cacheDir := t.TempDir()
	repo := ownershipContractRepo(t, cacheDir)

	calls := 0
	driver := xetDriverFunc(func(context.Context, xetTransferRequest, func(xetUnit) error) error {
		calls++
		return &xetPreStartError{cause: errors.New("helper could not open the staging payload")}
	})
	// The configured threshold would select the ranged route; the pre-start
	// fallback must force the single-request path off the Xet pair.
	out := runXetCacheDownload(xetCacheSettings(cacheDir, srv.URL), xetTestTransport(driver))
	if out.err != nil {
		t.Fatalf("Download: %v", out.err)
	}
	if calls != 1 {
		t.Fatalf("Xet driver calls = %d, want exactly the rejected attempt", calls)
	}
	if counters.resolveGet.Load() == 0 {
		t.Fatal("the file was not fetched over HTTP after the pre-start rejection")
	}
	assertExactFile(t, repo.BlobPath(sha), payload)
	assertXetCacheLinks(t, cacheDir)
	staging := repo.IncompletePath(sha)
	assertXetPairPresent(t, staging)
	if units := doneXetUnits(readXetRecord(t, staging).XetUnits); len(units) != 0 {
		t.Fatalf("durable Xet units = %v, want none inherited by the HTTP fallback", units)
	}
}

// A pair whose units are all durable (a crash before publication) publishes
// without asking the driver for anything.
func TestDownloadXetCompletePairPublishesWithoutDriverRequests(t *testing.T) {
	if !ownershipOSLockAvailable {
		t.Skip("this platform has no OS ownership lock primitive")
	}
	payload := rangedTestPayload(4096)
	sha := singleTestSHA(payload)
	srv, _ := newXetDownloadHub(t, payload, xetMetadataHeader(payload))
	cacheDir := t.TempDir()
	repo := ownershipContractRepo(t, cacheDir)
	staging := repo.IncompletePath(sha)
	job := Job{Repo: "owner/model", Revision: "main"}
	it := xetDownloadItem(payload)
	seedXetResumePair(t, staging, it, job, xetTestCommit, []RangeProgress{{Start: 0, End: int64(len(payload)) - 1, Done: true}})
	// seedXetResumePair preallocates garbage; the durable layout describes the
	// real completed payload.
	if err := os.WriteFile(staging, payload, 0o644); err != nil {
		t.Fatal(err)
	}

	driver := &fakeXetDriver{payload: payload}
	out := runXetCacheDownload(xetCacheSettings(cacheDir, srv.URL), xetTestTransport(driver))
	if out.err != nil {
		t.Fatalf("Download: %v", out.err)
	}
	if len(driver.requests) != 0 {
		t.Fatalf("driver requests = %v, want none for a complete pair", driver.requests)
	}
	assertExactFile(t, repo.BlobPath(sha), payload)
	assertXetCacheLinks(t, cacheDir)
	assertXetPairGone(t, staging)
}

// Incomplete coverage and a short payload never publish or create links.
func TestDownloadXetRefusesIncompleteCoverageAndWrongPayload(t *testing.T) {
	if !ownershipOSLockAvailable {
		t.Skip("this platform has no OS ownership lock primitive")
	}
	payload := rangedTestPayload(4096)
	sha := singleTestSHA(payload)

	t.Run("incomplete coverage", func(t *testing.T) {
		srv, _ := newXetDownloadHub(t, payload, xetMetadataHeader(payload))
		cacheDir := t.TempDir()
		repo := ownershipContractRepo(t, cacheDir)
		// A short order writes and reports only the first unit, then returns
		// nil: driver return is not completion proof.
		driver := &fakeXetDriver{payload: payload, order: []int{0}}
		out := runXetCacheDownload(xetCacheSettings(cacheDir, srv.URL), xetTestTransport(driver))
		if out.err == nil || !errors.Is(out.err, errXetCoverageIncomplete) {
			t.Fatalf("Download error = %v, want incomplete coverage", out.err)
		}
		assertNoXetPublication(t, cacheDir, repo, sha)
		assertXetPairPresent(t, repo.IncompletePath(sha))
	})

	t.Run("wrong payload size", func(t *testing.T) {
		srv, _ := newXetDownloadHub(t, payload, xetMetadataHeader(payload))
		cacheDir := t.TempDir()
		repo := ownershipContractRepo(t, cacheDir)
		driver := truncatingXetDriver{inner: &fakeXetDriver{payload: payload}}
		out := runXetCacheDownload(xetCacheSettings(cacheDir, srv.URL), xetTestTransport(driver))
		if out.err == nil || !errors.Is(out.err, errStagingPayloadSize) {
			t.Fatalf("Download error = %v, want the payload-size refusal", out.err)
		}
		assertNoXetPublication(t, cacheDir, repo, sha)
		assertXetPairPresent(t, repo.IncompletePath(sha))
	})
}

// Cancellation preserves the pair, publishes nothing, and the next run resumes
// the complement.
func TestDownloadXetCancelPreservesPair(t *testing.T) {
	if !ownershipOSLockAvailable {
		t.Skip("this platform has no OS ownership lock primitive")
	}
	payload := rangedTestPayload(4096)
	sha := singleTestSHA(payload)
	srv, _ := newXetDownloadHub(t, payload, xetMetadataHeader(payload))
	cacheDir := t.TempDir()
	repo := ownershipContractRepo(t, cacheDir)
	cfg := xetCacheSettings(cacheDir, srv.URL)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ready := make(chan xetUnit, 1)
	cfg.xet = xetTestTransport(&blockingXetDriver{payload: payload, ready: ready})
	result := make(chan ownershipContractOutcome, 1)
	go func() { result <- runOwnershipContractDownload(ctx, cfg) }()

	var blocked xetUnit
	select {
	case blocked = <-ready:
	case <-time.After(60 * time.Second):
		t.Fatal("the driver never checkpointed its first unit")
	}
	cancel()
	out := <-result
	if !errors.Is(out.err, context.Canceled) {
		t.Fatalf("Download error = %v, want cancellation", out.err)
	}
	assertNoXetPublication(t, cacheDir, repo, sha)
	assertXetPairPresent(t, repo.IncompletePath(sha))
	record := readXetRecord(t, repo.IncompletePath(sha))
	if got := doneXetUnits(record.XetUnits); !slices.Equal(got, []xetUnit{blocked}) {
		t.Fatalf("durable units after cancel = %v, want only %v", got, blocked)
	}

	resume := &fakeXetDriver{payload: payload}
	out = runXetCacheDownload(cfg, xetTestTransport(resume))
	if out.err != nil {
		t.Fatalf("resume Download: %v", out.err)
	}
	if len(resume.requests) != 1 || slices.Contains(resume.requests[0], blocked) {
		t.Fatalf("resume requested %v, the checkpointed unit %v must not be re-requested", resume.requests, blocked)
	}
	assertExactFile(t, repo.BlobPath(sha), payload)
	assertXetCacheLinks(t, cacheDir)
}

// Xet file identity is not a SHA-256 proof: the known digest is proven in Go
// exactly once before publication, and a mismatch discards the pair.
func TestDownloadXetKnownDigestProof(t *testing.T) {
	if !ownershipOSLockAvailable {
		t.Skip("this platform has no OS ownership lock primitive")
	}
	payload := rangedTestPayload(4096)
	sha := singleTestSHA(payload)

	t.Run("mismatch never publishes", func(t *testing.T) {
		srv, _ := newXetDownloadHub(t, payload, xetMetadataHeader(payload))
		cacheDir := t.TempDir()
		repo := ownershipContractRepo(t, cacheDir)
		corrupt := append([]byte(nil), payload...)
		corrupt[0] ^= 0xFF

		cfg := xetCacheSettings(cacheDir, srv.URL)
		cfg.Verify = "sha256"
		out := runXetCacheDownload(cfg, xetTestTransport(&fakeXetDriver{payload: corrupt}))
		if out.err == nil || !strings.Contains(out.err.Error(), "sha256 verify failed") {
			t.Fatalf("Download error = %v, want the known-digest mismatch", out.err)
		}
		assertNoXetPublication(t, cacheDir, repo, sha)
		assertXetPairGone(t, repo.IncompletePath(sha))
	})

	t.Run("match proves once and publishes", func(t *testing.T) {
		srv, _ := newXetDownloadHub(t, payload, xetMetadataHeader(payload))
		cacheDir := t.TempDir()
		repo := ownershipContractRepo(t, cacheDir)

		cfg := xetCacheSettings(cacheDir, srv.URL)
		cfg.Verify = "sha256"
		hashPassCount.Store(0)
		out := runXetCacheDownload(cfg, xetTestTransport(&fakeXetDriver{payload: payload}))
		if out.err != nil {
			t.Fatalf("Download: %v", out.err)
		}
		if got := hashPassCount.Load(); got != 1 {
			t.Fatalf("full-file hash passes = %d, want exactly one pre-publication proof", got)
		}
		assertExactFile(t, repo.BlobPath(sha), payload)
		assertXetCacheLinks(t, cacheDir)
		assertXetPairGone(t, repo.IncompletePath(sha))
	})
}

// A link failure after the blob is published fails the item; the next run
// reuses the same published blob and repairs the links.
func TestDownloadXetPublishThenLinkFailureRecovery(t *testing.T) {
	if !ownershipOSLockAvailable {
		t.Skip("this platform has no OS ownership lock primitive")
	}
	payload := rangedTestPayload(4096)
	sha := singleTestSHA(payload)
	srv, _ := newXetDownloadHub(t, payload, xetMetadataHeader(payload))
	cacheDir := t.TempDir()
	repo := ownershipContractRepo(t, cacheDir)
	cfg := xetCacheSettings(cacheDir, srv.URL)

	oldCreate := cacheEntryLinkCreate
	cacheEntryLinkCreate = func(_ context.Context, _ *RepoDir, _, relativePath, _, _ string, _ bool) error {
		return fmt.Errorf("%w: the snapshot entry of %s could not be created: injected link failure", ErrCacheLinkUnreachable, relativePath)
	}
	out := runXetCacheDownload(cfg, xetTestTransport(&fakeXetDriver{payload: payload}))
	cacheEntryLinkCreate = oldCreate
	if out.err == nil || !errors.Is(out.err, ErrCacheLinkUnreachable) {
		t.Fatalf("Download error = %v, want the unreachable-cache-path error", out.err)
	}
	assertExactFile(t, repo.BlobPath(sha), payload)
	before, err := os.Stat(repo.BlobPath(sha))
	if err != nil {
		t.Fatal(err)
	}

	driver := &fakeXetDriver{payload: payload}
	out = runXetCacheDownload(cfg, xetTestTransport(driver))
	if out.err != nil {
		t.Fatalf("repair Download: %v", out.err)
	}
	if len(driver.requests) != 0 {
		t.Fatalf("repair run called the driver %v; the published blob must be reused", driver.requests)
	}
	after, err := os.Stat(repo.BlobPath(sha))
	if err != nil {
		t.Fatal(err)
	}
	if !os.SameFile(before, after) {
		t.Fatal("the repair run replaced the published blob instead of reusing it")
	}
	assertXetCacheLinks(t, cacheDir)
}

// A record-removal failure after publication leaves the blob for the next run;
// the next run repairs the links without replacing it.
func TestDownloadXetPublishThenRecordRemovalFailureRecovery(t *testing.T) {
	if !ownershipOSLockAvailable {
		t.Skip("this platform has no OS ownership lock primitive")
	}
	payload := rangedTestPayload(4096)
	sha := singleTestSHA(payload)
	srv, _ := newXetDownloadHub(t, payload, xetMetadataHeader(payload))
	cacheDir := t.TempDir()
	repo := ownershipContractRepo(t, cacheDir)
	cfg := xetCacheSettings(cacheDir, srv.URL)

	oldRemove := xetPublishedRecordRemove
	xetPublishedRecordRemove = func(path string) error {
		if strings.HasSuffix(path, ".incomplete.meta") {
			return errors.New("injected record removal failure")
		}
		return oldRemove(path)
	}
	out := runXetCacheDownload(cfg, xetTestTransport(&fakeXetDriver{payload: payload}))
	xetPublishedRecordRemove = oldRemove
	if out.err == nil || !strings.Contains(out.err.Error(), "remove the Xet record") {
		t.Fatalf("Download error = %v, want the record-removal failure", out.err)
	}
	assertExactFile(t, repo.BlobPath(sha), payload)
	before, err := os.Stat(repo.BlobPath(sha))
	if err != nil {
		t.Fatal(err)
	}

	driver := &fakeXetDriver{payload: payload}
	out = runXetCacheDownload(cfg, xetTestTransport(driver))
	if out.err != nil {
		t.Fatalf("repair Download: %v", out.err)
	}
	if len(driver.requests) != 0 {
		t.Fatalf("repair run called the driver %v; the published blob must be reused", driver.requests)
	}
	after, err := os.Stat(repo.BlobPath(sha))
	if err != nil {
		t.Fatal(err)
	}
	if !os.SameFile(before, after) {
		t.Fatal("the repair run replaced the published blob instead of reusing it")
	}
	assertXetCacheLinks(t, cacheDir)
}

// Flat output publishes the reconstructed payload to the destination path and
// leaves no staging pair behind.
func TestDownloadXetFlatPublication(t *testing.T) {
	payload := rangedTestPayload(4096)
	srv, counters := newXetDownloadHub(t, payload, xetMetadataHeader(payload))
	out := t.TempDir()
	driver := &fakeXetDriver{payload: payload}
	if err := runXetDownload(t, srv.URL, out, xetTestTransport(driver)); err != nil {
		t.Fatalf("Download: %v", err)
	}
	if counters.resolveGet.Load() != 0 {
		t.Errorf("HTTP payload requests = %d, want 0 when Xet transferred the file", counters.resolveGet.Load())
	}
	final := filepath.Join(out, "owner", "repo", "model.bin")
	assertExactFile(t, final, payload)
	assertXetPairGone(t, final+".incomplete")
}

// The durable ProofPending gate is written at claim time, before the driver:
// an interrupted Xet transfer in sha256 mode leaves it set, and a later
// size-mode run must still demand and perform the proof before publishing.
func TestDownloadXetInterruptedTransferKeepsProofPending(t *testing.T) {
	if !ownershipOSLockAvailable {
		t.Skip("this platform has no OS ownership lock primitive")
	}
	payload := rangedTestPayload(4096)
	sha := singleTestSHA(payload)
	srv, _ := newXetDownloadHub(t, payload, xetMetadataHeader(payload))
	cacheDir := t.TempDir()
	repo := ownershipContractRepo(t, cacheDir)
	cfg := xetCacheSettings(cacheDir, srv.URL)

	cfg.Verify = "sha256"
	first := &fakeXetDriver{payload: payload, order: []int{0}, stopAfter: 1}
	out := runXetCacheDownload(cfg, xetTestTransport(first))
	if out.err == nil || !errors.Is(out.err, errSimulatedXetStop) {
		t.Fatalf("first Download error = %v, want the simulated stop", out.err)
	}
	if record := readXetRecord(t, repo.IncompletePath(sha)); !record.ProofPending {
		t.Fatal("an interrupted Xet transfer left no durable ProofPending flag")
	}

	cfg.Verify = "size"
	hashPassCount.Store(0)
	out = runXetCacheDownload(cfg, xetTestTransport(&fakeXetDriver{payload: payload}))
	if out.err != nil {
		t.Fatalf("size-mode resume: %v", out.err)
	}
	if got := hashPassCount.Load(); got != 1 {
		t.Fatalf("size-mode resume of a pending Xet record performed %d full-file proofs, want exactly 1", got)
	}
	assertExactFile(t, repo.BlobPath(sha), payload)
	assertXetCacheLinks(t, cacheDir)
	assertXetPairGone(t, repo.IncompletePath(sha))
}

// A resumed pending record whose payload no longer matches the known digest is
// proven again in size mode, and a mismatch never publishes.
func TestDownloadXetPendingRecordMismatchNeverPublishes(t *testing.T) {
	if !ownershipOSLockAvailable {
		t.Skip("this platform has no OS ownership lock primitive")
	}
	payload := rangedTestPayload(4096)
	sha := singleTestSHA(payload)
	corrupt := append([]byte(nil), payload...)
	corrupt[0] ^= 0xFF
	srv, _ := newXetDownloadHub(t, payload, xetMetadataHeader(payload))
	cacheDir := t.TempDir()
	repo := ownershipContractRepo(t, cacheDir)
	cfg := xetCacheSettings(cacheDir, srv.URL)

	cfg.Verify = "sha256"
	out := runXetCacheDownload(cfg, xetTestTransport(&fakeXetDriver{payload: corrupt, order: []int{0}, stopAfter: 1}))
	if out.err == nil || !errors.Is(out.err, errSimulatedXetStop) {
		t.Fatalf("first Download error = %v, want the simulated stop", out.err)
	}
	if record := readXetRecord(t, repo.IncompletePath(sha)); !record.ProofPending {
		t.Fatal("an interrupted Xet transfer left no durable ProofPending flag")
	}

	cfg.Verify = "size"
	out = runXetCacheDownload(cfg, xetTestTransport(&fakeXetDriver{payload: corrupt}))
	if out.err == nil || !strings.Contains(out.err.Error(), "sha256 verify failed") {
		t.Fatalf("size-mode resume error = %v, want the forced known-digest mismatch", out.err)
	}
	assertNoXetPublication(t, cacheDir, repo, sha)
}

// The finalizing phase is emitted exactly once for a Xet transfer, before the
// potentially long hash proof, and never again after publication.
func TestDownloadXetFinalizingPrecedesProofExactlyOnce(t *testing.T) {
	if !ownershipOSLockAvailable {
		t.Skip("this platform has no OS ownership lock primitive")
	}
	payload := rangedTestPayload(4096)
	srv, _ := newXetDownloadHub(t, payload, xetMetadataHeader(payload))
	cacheDir := t.TempDir()
	ownershipContractRepo(t, cacheDir)
	cfg := xetCacheSettings(cacheDir, srv.URL)
	cfg.Verify = "sha256"
	cfg.xet = xetTestTransport(&fakeXetDriver{payload: payload})
	hashPassCount.Store(0)

	var events []string
	finalizing := 0
	hashAtFinalizing := int64(-1)
	err := Download(context.Background(), Job{Repo: "owner/model", Revision: "main"}, cfg, func(ev ProgressEvent) {
		events = append(events, ev.Event)
		if ev.Event == "file_finalizing" {
			finalizing++
			hashAtFinalizing = hashPassCount.Load()
		}
	})
	if err != nil {
		t.Fatalf("Download: %v", err)
	}
	if finalizing != 1 {
		t.Fatalf("file_finalizing events = %d, want exactly 1 (%v)", finalizing, events)
	}
	if hashAtFinalizing != 0 {
		t.Fatalf("hash passes already at %d when file_finalizing was emitted; it must precede the proof", hashAtFinalizing)
	}
	if got := hashPassCount.Load(); got != 1 {
		t.Fatalf("full-file hash passes = %d, want exactly one pre-publication proof", got)
	}
	finalizingAt, doneAt := slices.Index(events, "file_finalizing"), slices.Index(events, "file_done")
	if finalizingAt < 0 || doneAt < 0 || finalizingAt > doneAt {
		t.Fatalf("event order = %v, want file_finalizing before file_done", events)
	}
}

// The emitter rate-bounds durable checkpoints but never loses the latest
// value: coalesced reports surface as one event with the newest cumulative
// bytes, older reports never move the value back, and the success event always
// covers the whole file.
func TestXetProgressEmitterCoalescesToTheLatestValue(t *testing.T) {
	clock := time.Unix(0, 0)
	var got []ProgressEvent
	p := newXetProgressEmitter("model.bin", 1000, func(ev ProgressEvent) { got = append(got, ev) })
	p.now = func() time.Time { return clock }

	p.committed(100) // the first checkpoint is reported immediately
	clock = clock.Add(10 * time.Millisecond)
	p.committed(200) // coalesced
	clock = clock.Add(10 * time.Millisecond)
	p.committed(300) // replaces the pending 200
	p.committed(150) // an older report never moves the value back
	if len(got) != 1 {
		t.Fatalf("events before the interval elapsed = %d, want only the first", len(got))
	}
	clock = clock.Add(xetProgressInterval)
	p.committed(300) // the interval elapsed: report the latest, not 200
	p.flush()        // nothing newer is pending
	p.finish()       // full coverage precedes success

	var values []int64
	for _, ev := range got {
		values = append(values, ev.Downloaded)
		if ev.Event != "file_progress" || ev.Path != "model.bin" || ev.Total != 1000 {
			t.Errorf("event = %+v, want a complete file_progress envelope", ev)
		}
		if ev.ReadBytes != 0 || !ev.LastReadAt.IsZero() || !ev.LastLocalWriteAt.IsZero() || ev.Bytes != 0 {
			t.Errorf("event %+v invented network or activity bytes", ev)
		}
	}
	if want := []int64{100, 300, 1000}; !slices.Equal(values, want) {
		t.Fatalf("progress values = %v, want %v", values, want)
	}
}

// A failed run still flushes its newest durable value instead of dropping it.
func TestXetProgressEmitterFlushesPendingOnFailure(t *testing.T) {
	clock := time.Unix(0, 0)
	var got []int64
	p := newXetProgressEmitter("model.bin", 1000, func(ev ProgressEvent) { got = append(got, ev.Downloaded) })
	p.now = func() time.Time { return clock }

	p.committed(400) // immediate
	p.committed(500) // pending
	p.flush()

	if want := []int64{400, 500}; !slices.Equal(got, want) {
		t.Fatalf("flushed progress = %v, want %v", got, want)
	}
}

// xetProgressOf returns the file_progress events for path between file_start
// and file_finalizing.
func xetProgressOf(t *testing.T, events []ProgressEvent, path string) []ProgressEvent {
	t.Helper()
	startAt := slices.IndexFunc(events, func(ev ProgressEvent) bool { return ev.Event == "file_start" && ev.Path == path })
	finalizingAt := slices.IndexFunc(events, func(ev ProgressEvent) bool { return ev.Event == "file_finalizing" && ev.Path == path })
	if startAt < 0 || finalizingAt < 0 || finalizingAt < startAt {
		t.Fatalf("event sequence %v has no file_start..file_finalizing window for %s", events, path)
	}
	var progress []ProgressEvent
	for _, ev := range events[startAt+1 : finalizingAt] {
		if ev.Event == "file_progress" {
			progress = append(progress, ev)
		}
	}
	return progress
}

// Every Xet progress event stands for whole units the record durably
// committed: monotonic cumulative coverage, no partial prefix, no network
// bytes or speed inputs, and full coverage as the last event before success.
func TestDownloadXetProgressReportsDurableUnits(t *testing.T) {
	if !ownershipOSLockAvailable {
		t.Skip("this platform has no OS ownership lock primitive")
	}
	payload := rangedTestPayload(4096)
	srv, _ := newXetDownloadHub(t, payload, xetMetadataHeader(payload))
	cacheDir := t.TempDir()
	ownershipContractRepo(t, cacheDir)
	cfg := xetCacheSettings(cacheDir, srv.URL)
	driver := &fakeXetDriver{payload: payload, order: []int{3, 1, 0, 2}}
	cfg.xet = xetTestTransport(driver)

	var events []ProgressEvent
	err := Download(context.Background(), Job{Repo: "owner/model", Revision: "main"}, cfg, func(ev ProgressEvent) {
		events = append(events, ev)
	})
	if err != nil {
		t.Fatalf("Download: %v", err)
	}
	progress := xetProgressOf(t, events, "model.bin")
	if len(progress) < 2 {
		t.Fatalf("progress events = %d, want at least the first unit and full coverage", len(progress))
	}
	if bound := len(driver.reports) + 1; len(progress) > bound {
		t.Fatalf("progress events = %d, want at most one per committed unit plus success (%d)", len(progress), bound)
	}
	unit := int64(len(payload)) / int64(cfg.Concurrency)
	var last int64
	for _, ev := range progress {
		if ev.Total != int64(len(payload)) {
			t.Errorf("event total = %d, want %d", ev.Total, len(payload))
		}
		if ev.ReadBytes != 0 || !ev.LastReadAt.IsZero() || !ev.LastLocalWriteAt.IsZero() {
			t.Errorf("event %+v invented network bytes or activity for the Xet transport", ev)
		}
		if ev.Downloaded < last {
			t.Errorf("progress went backwards: %d after %d", ev.Downloaded, last)
		}
		if ev.Downloaded <= 0 || ev.Downloaded > ev.Total {
			t.Errorf("progress %d outside (0,total]", ev.Downloaded)
		}
		if ev.Downloaded%unit != 0 {
			t.Errorf("progress %d is not whole-unit coverage (%d-byte units)", ev.Downloaded, unit)
		}
		last = ev.Downloaded
	}
	if last != int64(len(payload)) {
		t.Fatalf("last progress = %d, want full coverage %d before file_finalizing", last, len(payload))
	}
}

// A unit the driver wrote but never durably checkpointed is never reported.
func TestDownloadXetNoProgressForUncommittedUnit(t *testing.T) {
	if !ownershipOSLockAvailable {
		t.Skip("this platform has no OS ownership lock primitive")
	}
	payload := rangedTestPayload(4096)
	sha := singleTestSHA(payload)
	srv, _ := newXetDownloadHub(t, payload, xetMetadataHeader(payload))
	cacheDir := t.TempDir()
	repo := ownershipContractRepo(t, cacheDir)
	cfg := xetCacheSettings(cacheDir, srv.URL)
	// The first 1024-byte unit (4 workers over 4096 bytes) is written, then the
	// driver stops before reporting it.
	driver := &fakeXetDriver{payload: payload, crashAfterWrite: map[xetUnit]bool{{Start: 0, End: 1023}: true}}
	cfg.xet = xetTestTransport(driver)

	var progress []ProgressEvent
	err := Download(context.Background(), Job{Repo: "owner/model", Revision: "main"}, cfg, func(ev ProgressEvent) {
		if ev.Event == "file_progress" {
			progress = append(progress, ev)
		}
	})
	if err == nil || !errors.Is(err, errSimulatedXetCrash) {
		t.Fatalf("Download error = %v, want the simulated crash", err)
	}
	if len(progress) != 0 {
		t.Fatalf("progress events = %+v, want none for an uncommitted unit", progress)
	}
	if got := doneXetUnits(readXetRecord(t, repo.IncompletePath(sha)).XetUnits); len(got) != 0 {
		t.Fatalf("durable units = %v, want none after an uncommitted write", got)
	}
}
