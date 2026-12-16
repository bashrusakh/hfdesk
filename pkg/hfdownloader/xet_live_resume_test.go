// Copyright 2026
// SPDX-License-Identifier: Apache-2.0

//go:build xet_live

// Opt-in live cancel-and-resume test for the native Xet transport.
//
// The deterministic suite never runs it: the xet_live build tag excludes it,
// and it skips unless HF_XET_HELPER names a built native helper. Public
// unauthenticated traffic only: one small pinned file, at most two Downloads.
//
// The first Download is cancelled as soon as the authoritative typed record
// durably claims one whole unit; the pair must survive (the cleanup policy is
// off). The second Download must resume that pair through the real helper and
// publish exact bytes. The second run's driver assignment is observed through
// the existing Settings.xet seam: the real installed-helper driver is wrapped by
// a recording driver (test-only, no product change), so the requested units can
// be compared with the durable complement.
//
//	cargo build --release --locked --offline   # in cmd/hfdesk-xet
//	HF_XET_HELPER=$PWD/cmd/hfdesk-xet/target/release/hfdesk-xet \
//	  go test -tags xet_live -run '^TestDownloadXetLiveResumeAfterCancel$' ./pkg/hfdownloader -count=1 -v -timeout 15m
//
// Prerequisite: a direct connection. HTTP_PROXY, HTTPS_PROXY and ALL_PROXY
// must be unset (any case): the helper is never started under an active proxy
// policy.

package hfdownloader

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

const (
	// liveResumePollInterval bounds how soon the cancel lands after the first
	// durable unit checkpoint. The record is replaced atomically, so a poll
	// reads either a complete predecessor or a complete successor.
	liveResumePollInterval = 2 * time.Millisecond
)

// liveXetRecordUnits reads the typed Xet record without failing: a missing or
// not-yet-Xet record is "not observable yet", never a test error. The record,
// not the rate-bounded progress event, is the authoritative durable state.
func liveXetRecordUnits(metaPath string) (done, total int, ok bool) {
	raw, err := os.ReadFile(metaPath)
	if err != nil {
		return 0, 0, false
	}
	var meta IncompleteMeta
	if json.Unmarshal(raw, &meta) != nil || !isXetStagingMeta(&meta) {
		return 0, 0, false
	}
	for _, u := range meta.XetUnits {
		total++
		if u.Done {
			done++
		}
	}
	return done, total, true
}

// assignedUnitsDriver records the units each transfer requests. It wraps the
// real helper driver and changes no behavior; Settings.xet is the existing
// injection seam.
type assignedUnitsDriver struct {
	inner xetTransferDriver

	mu       sync.Mutex
	requests [][]xetUnit
}

func (d *assignedUnitsDriver) Transfer(ctx context.Context, req xetTransferRequest, completed func(xetUnit) error) error {
	d.mu.Lock()
	d.requests = append(d.requests, append([]xetUnit(nil), req.Units...))
	d.mu.Unlock()
	return d.inner.Transfer(ctx, req, completed)
}

// TestDownloadXetLiveResumeAfterCancel proves a cancelled live Xet transfer
// leaves a durable typed record that the next Download resumes through the
// real helper and publishes with exact content.
func TestDownloadXetLiveResumeAfterCancel(t *testing.T) {
	helper := liveXetHelperPath(t)
	if testing.Short() {
		t.Skip("live Xet test is skipped in short mode")
	}
	proxy := liveXetDirectProxy(t)

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()

	job := Job{
		Repo:        liveXetRepo,
		Revision:    liveXetCommit,
		StrictFiles: true,
		Filters:     []string{liveXetFile},
	}
	plan, err := PlanRepo(ctx, job, Settings{Proxy: proxy})
	if err != nil {
		t.Fatalf("plan %s@%s: %v", liveXetRepo, liveXetCommit, err)
	}
	if plan.Commit != liveXetCommit || !plan.CommitPinned {
		t.Fatalf("plan identity = %q pinned=%v, want the pinned commit %q", plan.Commit, plan.CommitPinned, liveXetCommit)
	}
	if len(plan.Items) != 1 || plan.Items[0].RelativePath != liveXetFile {
		t.Fatalf("plan items = %+v, want exactly %q", plan.Items, liveXetFile)
	}
	item := plan.Items[0]
	if !item.LFS || !canonicalSHA256(item.SHA256) {
		t.Fatalf("planned item is not an LFS file with a canonical SHA-256: lfs=%v sha256=%q", item.LFS, item.SHA256)
	}
	if item.Size != liveXetLinkedSize {
		t.Fatalf("Hub tree size = %d, want the pinned X-Linked-Size %d", item.Size, liveXetLinkedSize)
	}

	helperDir := t.TempDir()
	installLiveHelper(t, helperDir, helper)
	withXetHelperSearchDir(t, helperDir)
	// Keep the helper's own cache out of the user's home; resume state lives in
	// the scratch HF cache below.
	t.Setenv("HF_XET_CACHE", t.TempDir())

	cacheDir := t.TempDir()
	cfg := Settings{
		CacheDir:           cacheDir,
		Proxy:              proxy,
		Concurrency:        2,
		MaxActiveDownloads: 1,
		Verify:             "sha256",
		Retries:            2,
		BackoffInitial:     "1s",
		BackoffMax:         "10s",
		StallTimeout:       "60s",
		// CleanupPartialsOnCancel is deliberately nil: an explicit cancel must
		// preserve the typed Xet pair that the second run resumes.
	}

	rawLog := installRawLogger(t)
	repoDir, err := NewHFCache(cacheDir).Repo(liveXetRepo, RepoTypeModel)
	if err != nil {
		t.Fatalf("open the live cache repository: %v", err)
	}
	staging := repoDir.IncompletePath(item.SHA256)
	metaPath := repoDir.IncompleteMetaPath(item.SHA256)
	blob := repoDir.BlobPath(item.SHA256)

	var mu sync.Mutex
	var events []ProgressEvent
	progress := func(ev ProgressEvent) {
		mu.Lock()
		events = append(events, ev)
		mu.Unlock()
		if ev.Event != "file_progress" {
			t.Logf("event: %s path=%q message=%q", ev.Event, ev.Path, ev.Message)
		}
	}

	// First run: cancel as soon as the record durably claims one whole unit.
	runCtx, cancelRun := context.WithCancel(ctx)
	defer cancelRun()
	pollCtx, stopPoll := context.WithCancel(context.Background())
	pollDone := make(chan struct{})
	go func() {
		defer close(pollDone)
		tick := time.NewTicker(liveResumePollInterval)
		defer tick.Stop()
		for {
			select {
			case <-pollCtx.Done():
				return
			case <-tick.C:
				if done, _, ok := liveXetRecordUnits(metaPath); ok && done > 0 {
					cancelRun()
					return
				}
			}
		}
	}()

	marker := newLiveHelperMarker(t)
	t.Setenv(liveHelperMarkerEnv, marker)
	firstTracker := startLiveHelperTracker(t, marker)

	firstErr := Download(runCtx, job, cfg, progress)
	stopPoll()
	<-pollDone

	if !errors.Is(firstErr, context.Canceled) {
		t.Fatalf("first live Xet Download error = %v, want a cancellation (the transfer may have finished before the cancel)", firstErr)
	}
	if _, err := os.Stat(blob); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the cancelled run published a blob: stat err = %v", err)
	}
	assertXetPairPresent(t, staging)

	record, err := readStagingMeta(metaPath)
	if err != nil {
		t.Fatalf("read the typed record after the cancelled run: %v", err)
	}
	if !isXetStagingMeta(record) || record.Version != xetStagingMetaVersion {
		t.Fatalf("surviving record is not the typed Xet record: version=%d transport=%q", record.Version, record.Transport)
	}
	if record.Size != item.Size || !strings.EqualFold(record.SHA256, item.SHA256) {
		t.Fatalf("surviving record identity = size %d sha256 %q, want %d %q", record.Size, record.SHA256, item.Size, item.SHA256)
	}
	done := doneXetUnits(record.XetUnits)
	if len(done) == 0 {
		t.Fatalf("the cancelled run left no durable unit: %+v", record.XetUnits)
	}
	if len(done) == len(record.XetUnits) {
		t.Fatalf("every unit was durable when the cancel landed (%v); the run is not a mid-transfer cancel - use a larger file", done)
	}

	mu.Lock()
	firstEvents := append([]ProgressEvent(nil), events...)
	mu.Unlock()
	var maxProgress int64
	for _, ev := range firstEvents {
		if ev.Event == "file_progress" && ev.Downloaded > maxProgress {
			maxProgress = ev.Downloaded
		}
	}
	t.Logf("first run cancelled: durable units %d/%d %v, max file_progress downloaded=%d of %d",
		len(done), len(record.XetUnits), done, maxProgress, item.Size)

	// The per-run owner must have shut the helper down and reaped it before a
	// second run could even start one. This first run resolved its transport
	// inside Download, so no process signal is reachable here: the tracker's
	// bounded /proc poll is the explicit fallback.
	firstTracker.assertReaped(t, nil)

	// Second run: the same scratch cache must resume the durable pair through
	// the real helper and publish exact bytes.
	logOffset := len(rawLog.String())
	mu.Lock()
	events = nil
	mu.Unlock()

	secondCtx, cancelSecond := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancelSecond()
	// A new marker and tracker scope the reap check to this run's helper; the
	// transport's capability probe starts it before Download does.
	marker = newLiveHelperMarker(t)
	t.Setenv(liveHelperMarkerEnv, marker)
	secondTracker := startLiveHelperTracker(t, marker)
	// The existing injection seam lets the real installed-helper driver be
	// wrapped for observation without a product change.
	transport := newInstalledXetTransport(secondCtx, helperDir, proxy)
	if transport == nil || transport.driver == nil {
		t.Fatalf("the real installed helper transport was not created for the second run")
	}
	// Capture the run's process-completion signal before the driver is wrapped
	// for observation.
	secondProcessDone := helperProcessDone(transport)
	assigned := &assignedUnitsDriver{inner: transport.driver}
	transport.driver = assigned
	secondCfg := cfg
	secondCfg.xet = transport
	if err := Download(secondCtx, job, secondCfg, progress); err != nil {
		t.Fatalf("second live Xet Download: %v (log: %s)", err, rawLog.String()[logOffset:])
	}
	segment := rawLog.String()[logOffset:]
	if !strings.Contains(segment, "xet helper ready") {
		t.Fatalf("the second run never started the real helper: %s", segment)
	}

	mu.Lock()
	secondEvents := append([]ProgressEvent(nil), events...)
	mu.Unlock()
	xetPrepared := false
	var finalProgress int64
	for _, ev := range secondEvents {
		if ev.Event == "file_preparing" && strings.Contains(ev.Message, "Xet") {
			xetPrepared = true
		}
		if ev.Event == "file_progress" && ev.Downloaded > finalProgress {
			finalProgress = ev.Downloaded
		}
	}
	if !xetPrepared {
		t.Fatalf("the second run did not use the Xet transfer path: %+v", secondEvents)
	}
	if finalProgress != item.Size {
		t.Fatalf("the second run's last durable progress = %d, want full coverage %d", finalProgress, item.Size)
	}

	assertLiveFile(t, "cache blob", blob, item.Size, item.SHA256)
	snap, err := repoDir.SnapshotPath(liveXetCommit, liveXetFile)
	if err != nil {
		t.Fatalf("resolve the snapshot entry: %v", err)
	}
	assertLiveFile(t, "snapshot entry", snap, item.Size, item.SHA256)
	friendly := filepath.Join(repoDir.FriendlyPath(), filepath.FromSlash(liveXetFile))
	assertLiveFile(t, "friendly entry", friendly, item.Size, item.SHA256)

	// The successful resume removed the typed pair; any staging-shaped
	// remnant in blobs/ would be residue the next run has to reconcile.
	assertXetPairGone(t, staging)
	entries, err := os.ReadDir(repoDir.BlobsDir())
	if err != nil {
		t.Fatalf("list the live cache blobs: %v", err)
	}
	for _, entry := range entries {
		name := entry.Name()
		if strings.Contains(name, ".incomplete") || strings.HasSuffix(name, ".meta") || strings.HasSuffix(name, ".meta.tmp") {
			t.Errorf("blobs residue after the resumed Xet download: %s", name)
		}
	}

	secondTracker.assertReaped(t, secondProcessDone)

	// The durable record's missing units are the work contract the resumed run
	// must request: every requested unit must be part of that complement, and
	// every missing unit must have been requested at least once. A retry may
	// split the assignment, so the union is compared, not one request.
	var missing []xetUnit
	for _, u := range record.XetUnits {
		if !u.Done {
			missing = append(missing, xetUnit{Start: u.Start, End: u.End})
		}
	}
	missingSet := make(map[xetUnit]bool, len(missing))
	for _, u := range missing {
		missingSet[u] = true
	}
	assigned.mu.Lock()
	requests := append([][]xetUnit(nil), assigned.requests...)
	assigned.mu.Unlock()
	if len(requests) == 0 {
		t.Fatalf("the resumed run never assigned a transfer")
	}
	requested := make(map[xetUnit]bool)
	for _, req := range requests {
		for _, u := range req {
			requested[u] = true
			if !missingSet[u] {
				t.Errorf("the resumed run requested unit %d-%d outside the durable complement %v", u.Start, u.End, missing)
			}
		}
	}
	for _, u := range missing {
		if !requested[u] {
			t.Errorf("the resumed run never requested missing unit %d-%d", u.Start, u.End)
		}
	}

	t.Logf("live Xet cancel-and-resume verified: %s size=%d sha256=%s durable units before resume=%v complement requested=%v",
		liveXetFile, item.Size, item.SHA256, done, requests)
}
