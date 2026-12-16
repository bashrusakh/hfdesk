// Copyright 2026
// SPDX-License-Identifier: Apache-2.0

package hfdownloader

// Xet checkpoint tests: typed resume, unit validation, #140 ordering, restart
// complement and cross-transport preservation. The fake driver exercises the
// boundary without spawning a helper.

import (
	"bytes"
	"context"
	"errors"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

var (
	errSimulatedXetCrash = errors.New("simulated xet crash")
	errSimulatedXetStop  = errors.New("simulated xet stop")
)

// fakeXetDriver writes assigned units through the bounded unit writer.
type fakeXetDriver struct {
	payload []byte
	// order indexes req.Units; nil runs them in order. A short order skips the
	// remaining units deliberately.
	order []int
	// stopAfter returns errSimulatedXetStop after that many reports.
	stopAfter int
	// crashAfterWrite returns errSimulatedXetCrash after writing a unit but
	// before reporting it, modelling a crash between write and checkpoint.
	crashAfterWrite map[xetUnit]bool
	beforeReport    func(xetUnit)
	writes          map[xetUnit]func(*xetUnitWriter) error
	// beats are heartbeat byte counts sent through the assignment's
	// OnProgress before the unit they name is written.
	beats map[xetUnit][]int64

	requests [][]xetUnit
	descs    []xetFileDescriptor
	auths    []xetAuthDescriptor
	reports  []xetUnit
}

func (d *fakeXetDriver) Transfer(ctx context.Context, req xetTransferRequest, completed func(xetUnit) error) error {
	d.requests = append(d.requests, append([]xetUnit(nil), req.Units...))
	d.descs = append(d.descs, req.Descriptor)
	d.auths = append(d.auths, req.Auth)
	f, err := os.OpenFile(req.Staging, os.O_RDWR, 0o644)
	if err != nil {
		return err
	}
	defer f.Close()
	order := d.order
	if order == nil {
		order = make([]int, len(req.Units))
		for i := range order {
			order[i] = i
		}
	}
	for n, idx := range order {
		if err := ctx.Err(); err != nil {
			return err
		}
		u := req.Units[idx]
		for _, b := range d.beats[u] {
			if req.OnProgress != nil {
				req.OnProgress(b)
			}
		}
		w := &xetUnitWriter{f: f, u: u}
		if custom := d.writes[u]; custom != nil {
			if err := custom(w); err != nil {
				return err
			}
		} else if d.payload != nil {
			if _, err := w.WriteAt(d.payload[u.Start:u.End+1], u.Start); err != nil {
				return err
			}
		}
		if d.beforeReport != nil {
			d.beforeReport(u)
		}
		if d.crashAfterWrite[u] {
			return errSimulatedXetCrash
		}
		if err := completed(u); err != nil {
			return err
		}
		d.reports = append(d.reports, u)
		if d.stopAfter > 0 && n+1 >= d.stopAfter {
			return errSimulatedXetStop
		}
	}
	return nil
}

// reportingXetDriver only reports units; it is used to exercise report
// validation independently of writing.
type reportingXetDriver struct {
	reports []xetUnit
}

func (d *reportingXetDriver) Transfer(ctx context.Context, req xetTransferRequest, completed func(xetUnit) error) error {
	for _, u := range d.reports {
		if err := completed(u); err != nil {
			return err
		}
	}
	return nil
}

func xetTestDescriptor(size int64) xetFileDescriptor {
	return xetFileDescriptor{
		fileID:        xetTestFileID,
		size:          size,
		commit:        xetTestCommit,
		authRoute:     xetTestAuthRoute,
		resolveOrigin: xetOrigin(xetTestResolveURL),
	}
}

func xetCheckpointTestItem(size int) PlanItem {
	return PlanItem{RelativePath: "model.bin", Size: int64(size), LFS: true, AcceptRanges: true}
}

// newXetCheckpointTestPair creates the .incomplete pair path under a temp dir.
func newXetCheckpointTestPair(t *testing.T) (staging string) {
	t.Helper()
	return filepath.Join(t.TempDir(), "model.bin.incomplete")
}

// openTestXetCheckpoint opens the assigned pair. The destination domain is
// cached per test, so a reopen in the same test reuses the held scope.
func openTestXetCheckpoint(t *testing.T, staging string, it PlanItem, concurrency int) *xetCheckpoint {
	t.Helper()
	return openTestXetCheckpointProgress(t, staging, it, concurrency, nil)
}

// openTestXetCheckpointProgress is openTestXetCheckpoint with the progress
// observer wired before any driver runs.
func openTestXetCheckpointProgress(t *testing.T, staging string, it PlanItem, concurrency int, onProgress func(downloaded int64)) *xetCheckpoint {
	t.Helper()
	domain := acquireTestDomain(t, strings.TrimSuffix(staging, ".incomplete"))
	c, err := openXetCheckpoint(context.Background(), it, Job{Repo: "owner/repo"}, xetCheckpointOpts{
		Staging:      staging,
		Meta:         staging + ".meta",
		Commit:       xetTestCommit,
		CommitPinned: true,
		Concurrency:  concurrency,
		Domain:       domain,
		OnProgress:   onProgress,
	})
	if err != nil {
		t.Fatalf("open Xet checkpoint: %v", err)
	}
	t.Cleanup(func() { _ = c.close() })
	return c
}

func readXetRecord(t *testing.T, staging string) IncompleteMeta {
	t.Helper()
	meta, err := readStagingMeta(staging + ".meta")
	if err != nil {
		t.Fatalf("read staging record: %v", err)
	}
	return *meta
}

func doneXetUnits(units []RangeProgress) []xetUnit {
	var out []xetUnit
	for _, u := range units {
		if u.Done {
			out = append(out, xetUnit{Start: u.Start, End: u.End})
		}
	}
	return out
}

func TestXetLayoutValidation(t *testing.T) {
	tests := []struct {
		name  string
		units []RangeProgress
		size  int64
		ok    bool
	}{
		{"valid tiling", []RangeProgress{{Start: 0, End: 99}, {Start: 100, End: 199}}, 200, true},
		{"valid mixed done", []RangeProgress{{Start: 0, End: 99, Done: true}, {Start: 100, End: 199}}, 200, true},
		{"done normalizes committed", []RangeProgress{{Start: 0, End: 199, Done: true}}, 200, true},
		{"single unit", []RangeProgress{{Start: 0, End: 199}}, 200, true},
		{"gap", []RangeProgress{{Start: 0, End: 49}, {Start: 100, End: 199}}, 200, false},
		{"overlap", []RangeProgress{{Start: 0, End: 99}, {Start: 50, End: 199}}, 200, false},
		{"duplicate", []RangeProgress{{Start: 0, End: 99}, {Start: 0, End: 99}}, 200, false},
		{"short of the payload", []RangeProgress{{Start: 0, End: 99}}, 200, false},
		{"out of bounds", []RangeProgress{{Start: 0, End: 200}}, 200, false},
		{"overflow end", []RangeProgress{{Start: 0, End: math.MaxInt64}}, 200, false},
		{"negative start", []RangeProgress{{Start: -1, End: 99}, {Start: 100, End: 199}}, 200, false},
		{"end before start", []RangeProgress{{Start: 50, End: 40}}, 200, false},
		{"partial prefix is never trusted", []RangeProgress{{Start: 0, End: 199, Committed: 50}}, 200, false},
		{"empty units", nil, 200, false},
		{"zero size", []RangeProgress{{Start: 0, End: 0}}, 0, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if _, ok := newXetLayout(tt.units, tt.size); ok != tt.ok {
				t.Fatalf("newXetLayout(%v, %d) ok = %v, want %v", tt.units, tt.size, ok, tt.ok)
			}
		})
	}
}

func TestXetUnitWriterCannotEscape(t *testing.T) {
	const size = 1000
	path := filepath.Join(t.TempDir(), "payload")
	if err := os.WriteFile(path, bytes.Repeat([]byte{0x5A}, size), 0o644); err != nil {
		t.Fatal(err)
	}
	f, err := os.OpenFile(path, os.O_RDWR, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()

	u := xetUnit{Start: 100, End: 199}
	w := &xetUnitWriter{f: f, u: u}
	for _, bad := range []struct {
		name string
		off  int64
		n    int
	}{
		{"before the unit", 99, 1},
		{"after the unit", 200, 1},
		{"crosses the end", 100, 101},
		{"negative offset", -1, 1},
	} {
		if _, err := w.WriteAt(make([]byte, bad.n), bad.off); !errors.Is(err, errXetUnitOverflow) {
			t.Errorf("%s: error = %v, want errXetUnitOverflow", bad.name, err)
		}
	}
	// Out-of-order writes inside the unit are allowed.
	if _, err := w.WriteAt([]byte{7}, 150); err != nil {
		t.Fatalf("in-unit write: %v", err)
	}
	if _, err := w.WriteAt([]byte{8}, 100); err != nil {
		t.Fatalf("in-unit write: %v", err)
	}

	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	for i := range got {
		inside := int64(i) >= u.Start && int64(i) <= u.End
		switch {
		case inside && i == 100 && got[i] != 8:
			t.Errorf("byte %d = %d, want 8", i, got[i])
		case inside && i == 150 && got[i] != 7:
			t.Errorf("byte %d = %d, want 7", i, got[i])
		case !inside && got[i] != 0x5A:
			t.Fatalf("write escaped the unit at byte %d: %d", i, got[i])
		}
	}
}

func TestXetCheckpointOutOfOrderUnitsExactBytes(t *testing.T) {
	const size = 4096
	full := rangedTestPayload(size)
	staging := newXetCheckpointTestPair(t)
	c := openTestXetCheckpoint(t, staging, xetCheckpointTestItem(size), 4)

	driver := &fakeXetDriver{payload: full, order: []int{3, 1, 0, 2}}
	if err := c.run(context.Background(), driver, xetTestDescriptor(size)); err != nil {
		t.Fatalf("run: %v", err)
	}
	if err := c.finish(); err != nil {
		t.Fatalf("finish: %v", err)
	}
	if err := c.close(); err != nil {
		t.Fatalf("close: %v", err)
	}
	assertExactFile(t, staging, full)

	record := readXetRecord(t, staging)
	layout, ok := newXetLayout(record.XetUnits, int64(size))
	if !ok || !layout.complete() {
		t.Fatalf("record units = %v, want complete tiling", record.XetUnits)
	}
}

func TestXetCheckpointRestartRequestsOnlyComplement(t *testing.T) {
	const size = 4096
	full := rangedTestPayload(size)
	staging := newXetCheckpointTestPair(t)
	it := xetCheckpointTestItem(size)

	first := openTestXetCheckpoint(t, staging, it, 4)
	driver1 := &fakeXetDriver{payload: full, order: []int{0, 2}, stopAfter: 2}
	if err := first.run(context.Background(), driver1, xetTestDescriptor(size)); !errors.Is(err, errSimulatedXetStop) {
		t.Fatalf("first run error = %v, want the simulated stop", err)
	}
	if err := first.close(); err != nil {
		t.Fatalf("close: %v", err)
	}
	if got := doneXetUnits(readXetRecord(t, staging).XetUnits); !slices.Equal(got, []xetUnit{{0, 1023}, {2048, 3071}}) {
		t.Fatalf("durable units after the first run = %v", got)
	}

	second := openTestXetCheckpoint(t, staging, it, 4)
	driver2 := &fakeXetDriver{payload: full}
	if err := second.run(context.Background(), driver2, xetTestDescriptor(size)); err != nil {
		t.Fatalf("second run: %v", err)
	}
	if len(driver2.requests) != 1 || !slices.Equal(driver2.requests[0], []xetUnit{{1024, 2047}, {3072, 4095}}) {
		t.Fatalf("restart requested %v, want only the complement", driver2.requests)
	}
	if err := second.finish(); err != nil {
		t.Fatalf("finish: %v", err)
	}
	if err := second.close(); err != nil {
		t.Fatalf("close: %v", err)
	}
	assertExactFile(t, staging, full)

	// A complete pair resumes without asking the driver for anything.
	third := openTestXetCheckpoint(t, staging, it, 4)
	driver3 := &fakeXetDriver{payload: full}
	if err := third.run(context.Background(), driver3, xetTestDescriptor(size)); err != nil {
		t.Fatalf("third run: %v", err)
	}
	if len(driver3.requests) != 0 {
		t.Fatalf("a complete pair requested %v, want nothing", driver3.requests)
	}
	_ = third.close()
}

func TestXetCheckpointChangedConcurrencyKeepsCommittedUnits(t *testing.T) {
	const size = 4000
	full := rangedTestPayload(size)
	staging := newXetCheckpointTestPair(t)
	it := xetCheckpointTestItem(size)

	first := openTestXetCheckpoint(t, staging, it, 2)
	driver1 := &fakeXetDriver{payload: full, order: []int{0}, stopAfter: 1}
	if err := first.run(context.Background(), driver1, xetTestDescriptor(size)); !errors.Is(err, errSimulatedXetStop) {
		t.Fatalf("first run error = %v, want the simulated stop", err)
	}
	if err := first.close(); err != nil {
		t.Fatalf("close: %v", err)
	}
	before := readXetRecord(t, staging).XetUnits

	second := openTestXetCheckpoint(t, staging, it, 5)
	second.mu.Lock()
	units := append([]RangeProgress(nil), second.layout.units...)
	second.mu.Unlock()
	if len(units) != len(before) {
		t.Fatalf("reopening with concurrency 5 re-partitioned %d units into %d", len(before), len(units))
	}
	for i := range units {
		if units[i].Start != before[i].Start || units[i].End != before[i].End {
			t.Fatalf("unit %d changed across restart: %+v -> %+v", i, before[i], units[i])
		}
	}
	driver2 := &fakeXetDriver{payload: full}
	if err := second.run(context.Background(), driver2, xetTestDescriptor(size)); err != nil {
		t.Fatalf("second run: %v", err)
	}
	if len(driver2.requests) != 1 || !slices.Equal(driver2.requests[0], []xetUnit{{2000, 3999}}) {
		t.Fatalf("restart requested %v, want the uncommitted unit only", driver2.requests)
	}
	if err := second.finish(); err != nil {
		t.Fatalf("finish: %v", err)
	}
	_ = second.close()
	assertExactFile(t, staging, full)
}

func TestXetCheckpointCrashAfterWriteBeforeCheckpoint(t *testing.T) {
	const size = 4096
	full := rangedTestPayload(size)
	staging := newXetCheckpointTestPair(t)
	it := xetCheckpointTestItem(size)
	crashUnit := xetUnit{Start: 1024, End: 2047}

	// Observe the payload sync that precedes every checkpoint: the record on
	// disk must never claim the unit being synced yet (metadata never leads data).
	originalSync := syncStagingPayload
	var syncing xetUnit
	syncStagingPayload = func(f *os.File) error {
		record, err := readStagingMeta(staging + ".meta")
		if err != nil {
			return err
		}
		for _, u := range record.XetUnits {
			if u.Start == syncing.Start && u.End == syncing.End && u.Done {
				t.Errorf("record claims unit %v before its payload sync", syncing)
			}
		}
		return f.Sync()
	}
	t.Cleanup(func() { syncStagingPayload = originalSync })

	first := openTestXetCheckpoint(t, staging, it, 4)
	driver1 := &fakeXetDriver{
		payload:         full,
		crashAfterWrite: map[xetUnit]bool{crashUnit: true},
		beforeReport:    func(u xetUnit) { syncing = u },
	}
	if err := first.run(context.Background(), driver1, xetTestDescriptor(size)); !errors.Is(err, errSimulatedXetCrash) {
		t.Fatalf("run error = %v, want the simulated crash", err)
	}
	if got := doneXetUnits(readXetRecord(t, staging).XetUnits); slices.Contains(got, crashUnit) {
		t.Fatalf("the crashed unit was claimed ahead of its checkpoint: %v", got)
	}
	if err := first.close(); err != nil {
		t.Fatalf("close: %v", err)
	}

	second := openTestXetCheckpoint(t, staging, it, 4)
	driver2 := &fakeXetDriver{payload: full, beforeReport: func(u xetUnit) { syncing = u }}
	if err := second.run(context.Background(), driver2, xetTestDescriptor(size)); err != nil {
		t.Fatalf("recovery run: %v", err)
	}
	if len(driver2.requests) != 1 || !slices.Contains(driver2.requests[0], crashUnit) {
		t.Fatalf("recovery requested %v, want the crashed unit again", driver2.requests)
	}
	if err := second.finish(); err != nil {
		t.Fatalf("finish: %v", err)
	}
	_ = second.close()
	assertExactFile(t, staging, full)
}

// A record rename is a directory operation: the payload sync and the record
// file sync alone do not persist the new name, so a checkpoint must sync the
// containing directory after the rename before it acknowledges the unit.
func TestXetCheckpointSyncsRecordDirectoryAfterRename(t *testing.T) {
	const size = 4096
	full := rangedTestPayload(size)
	staging := newXetCheckpointTestPair(t)
	c := openTestXetCheckpoint(t, staging, xetCheckpointTestItem(size), 2)

	var events []string
	oldRename := renameStagingClaimRecord
	renameStagingClaimRecord = func(oldpath, newpath string) error {
		events = append(events, "rename-record")
		return oldRename(oldpath, newpath)
	}
	t.Cleanup(func() { renameStagingClaimRecord = oldRename })
	oldDirSync := syncStagingClaimDir
	syncStagingClaimDir = func(dir string) error {
		events = append(events, "sync-dir:"+dir)
		return oldDirSync(dir)
	}
	t.Cleanup(func() { syncStagingClaimDir = oldDirSync })

	if err := c.run(context.Background(), &fakeXetDriver{payload: full}, xetTestDescriptor(size)); err != nil {
		t.Fatalf("run: %v", err)
	}
	dir := filepath.Dir(staging + ".meta")
	want := []string{"rename-record", "sync-dir:" + dir, "rename-record", "sync-dir:" + dir}
	if !slices.Equal(events, want) {
		t.Fatalf("checkpoint events = %v, want %v: every acknowledged unit syncs the record directory after its rename", events, want)
	}
	if done := doneXetUnits(readXetRecord(t, staging).XetUnits); len(done) != 2 {
		t.Fatalf("durable units = %v, want both units acknowledged", done)
	}
}

// A checkpoint is acknowledged only when the renamed record's directory entry
// is durable: a directory-sync failure fails the unit commit, the driver's
// report is refused, and the run's durable coverage stays unchanged.
func TestXetCheckpointDoesNotAcknowledgeUnitOnDirectorySyncFailure(t *testing.T) {
	const size = 4096
	full := rangedTestPayload(size)
	staging := newXetCheckpointTestPair(t)
	c := openTestXetCheckpoint(t, staging, xetCheckpointTestItem(size), 2)

	var events []string
	oldRename := renameStagingClaimRecord
	renameStagingClaimRecord = func(oldpath, newpath string) error {
		events = append(events, "rename-record")
		return oldRename(oldpath, newpath)
	}
	t.Cleanup(func() { renameStagingClaimRecord = oldRename })
	injected := errors.New("injected directory sync failure")
	oldDirSync := syncStagingClaimDir
	syncStagingClaimDir = func(dir string) error {
		events = append(events, "sync-dir:"+dir)
		return injected
	}
	t.Cleanup(func() { syncStagingClaimDir = oldDirSync })

	driver := &fakeXetDriver{payload: full}
	err := c.run(context.Background(), driver, xetTestDescriptor(size))
	if !errors.Is(err, injected) {
		t.Fatalf("run error = %v, want the injected directory sync failure", err)
	}
	if len(driver.reports) != 0 {
		t.Fatalf("driver reports = %v, want none: a unit is acknowledged only after the directory sync", driver.reports)
	}
	if committed := c.committed(); committed != 0 {
		t.Fatalf("durable coverage after the failed directory sync = %d, want 0", committed)
	}
	dir := filepath.Dir(staging + ".meta")
	if want := []string{"rename-record", "sync-dir:" + dir}; !slices.Equal(events, want) {
		t.Fatalf("checkpoint events = %v, want %v", events, want)
	}
}

func TestXetCheckpointRejectsInvalidUnitReports(t *testing.T) {
	const size = 1000
	tests := []struct {
		name    string
		reports []xetUnit
	}{
		{"subrange", []xetUnit{{Start: 0, End: 100}}},
		{"spans two units", []xetUnit{{Start: 0, End: 999}}},
		{"out of bounds", []xetUnit{{Start: 0, End: 1000}}},
		{"overflow end", []xetUnit{{Start: 0, End: math.MaxInt64}}},
		{"negative start", []xetUnit{{Start: -1, End: 10}}},
		{"unassigned gap", []xetUnit{{Start: 200, End: 299}}},
		{"duplicate", []xetUnit{{Start: 0, End: 499}, {Start: 0, End: 499}}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			staging := newXetCheckpointTestPair(t)
			c := openTestXetCheckpoint(t, staging, xetCheckpointTestItem(size), 2)
			err := c.run(context.Background(), &reportingXetDriver{reports: tt.reports}, xetTestDescriptor(size))
			if !errors.Is(err, errXetUnitReport) {
				t.Fatalf("run error = %v, want errXetUnitReport", err)
			}
			if err := c.finish(); !errors.Is(err, errXetCoverageIncomplete) {
				t.Fatalf("finish error = %v, want incomplete coverage", err)
			}
			_ = c.close()
		})
	}
}

func TestXetCheckpointRequiresFullCoverageAndSize(t *testing.T) {
	const size = 1000
	full := rangedTestPayload(size)

	t.Run("unreported units never succeed", func(t *testing.T) {
		staging := newXetCheckpointTestPair(t)
		c := openTestXetCheckpoint(t, staging, xetCheckpointTestItem(size), 2)
		driver := &fakeXetDriver{payload: full, order: []int{0}}
		if err := c.run(context.Background(), driver, xetTestDescriptor(size)); !errors.Is(err, errXetCoverageIncomplete) {
			t.Fatalf("run error = %v, want incomplete coverage", err)
		}
		if err := c.finish(); !errors.Is(err, errXetCoverageIncomplete) {
			t.Fatalf("finish error = %v, want incomplete coverage", err)
		}
		_ = c.close()
	})

	t.Run("pre-start after a committed unit is not a fallback", func(t *testing.T) {
		staging := newXetCheckpointTestPair(t)
		c := openTestXetCheckpoint(t, staging, xetCheckpointTestItem(size), 2)
		err := c.run(context.Background(), xetDriverFunc(func(_ context.Context, req xetTransferRequest, completed func(xetUnit) error) error {
			f, oerr := os.OpenFile(req.Staging, os.O_RDWR, 0o644)
			if oerr != nil {
				return oerr
			}
			defer f.Close()
			u := req.Units[0]
			if _, werr := (&xetUnitWriter{f: f, u: u}).WriteAt(full[u.Start:u.End+1], u.Start); werr != nil {
				return werr
			}
			if cerr := completed(u); cerr != nil {
				return cerr
			}
			// The unit is durably committed, so a pre-start rejection of the
			// same assignment cannot be reported as "never started".
			return &xetPreStartError{cause: errXetHelperExited}
		}), xetTestDescriptor(size))
		if err == nil || errors.Is(err, errXetPreStart) {
			t.Fatalf("run error = %v, want a hard error that cannot authorize the HTTP fallback", err)
		}
		if done := doneXetUnits(readXetRecord(t, staging).XetUnits); len(done) != 1 {
			t.Fatalf("durable units = %v, want the one committed unit", done)
		}
		_ = c.close()
	})

	t.Run("nil driver return is not completion proof", func(t *testing.T) {
		staging := newXetCheckpointTestPair(t)
		c := openTestXetCheckpoint(t, staging, xetCheckpointTestItem(size), 2)
		if err := c.run(context.Background(), &reportingXetDriver{}, xetTestDescriptor(size)); !errors.Is(err, errXetCoverageIncomplete) {
			t.Fatalf("run error = %v, want incomplete coverage", err)
		}
		_ = c.close()
	})

	t.Run("wrong payload size never succeeds", func(t *testing.T) {
		staging := newXetCheckpointTestPair(t)
		c := openTestXetCheckpoint(t, staging, xetCheckpointTestItem(size), 2)
		driver := &fakeXetDriver{payload: full}
		if err := c.run(context.Background(), driver, xetTestDescriptor(size)); err != nil {
			t.Fatalf("run: %v", err)
		}
		if err := c.finish(); err != nil {
			t.Fatalf("finish: %v", err)
		}
		if err := c.close(); err != nil {
			t.Fatalf("close: %v", err)
		}
		if err := os.Truncate(staging, size-1); err != nil {
			t.Fatal(err)
		}
		if err := c.finish(); !errors.Is(err, errStagingPayloadSize) {
			t.Fatalf("finish error = %v, want errStagingPayloadSize", err)
		}
	})
}

// A fresh layout is the persisted work contract, so it is bounded by the full
// start_transfer frame: 2048 units cannot be assigned in one 64 KiB control
// line, and the record must never claim a layout the helper will reject.
func TestXetFreshLayoutIsBoundedByTheStartFrame(t *testing.T) {
	const size = 16 << 20
	staging := newXetCheckpointTestPair(t)
	it := xetCheckpointTestItem(size)

	first := openTestXetCheckpoint(t, staging, it, 2048)
	record := readXetRecord(t, staging)
	if len(record.XetUnits) >= 2048 {
		t.Fatalf("fresh layout has %d units, want it bounded below the requested 2048", len(record.XetUnits))
	}
	if _, ok := newXetLayout(record.XetUnits, size); !ok {
		t.Fatalf("bounded fresh layout is not an exact tiling: %d units", len(record.XetUnits))
	}
	if !xetStartFrameFits(size, staging, first.opts.Auth, record.XetUnits) {
		t.Fatalf("fresh layout of %d units cannot be framed in the start_transfer line", len(record.XetUnits))
	}
	if err := first.close(); err != nil {
		t.Fatalf("close: %v", err)
	}

	// A matching record is resumed as-is: lowering the concurrency never
	// re-partitions (or re-expands) the persisted layout.
	second := openTestXetCheckpoint(t, staging, it, 4)
	resumed := readXetRecord(t, staging)
	if len(resumed.XetUnits) != len(record.XetUnits) {
		t.Fatalf("reopening with concurrency 4 changed %d units into %d", len(record.XetUnits), len(resumed.XetUnits))
	}
	if err := second.close(); err != nil {
		t.Fatalf("close: %v", err)
	}
}

// A persisted Xet layout is the authoritative work contract, even when it
// cannot be assigned in one control line: resuming keeps the record exactly
// (same units, same Done flags, byte-identical record file) and every missing
// unit is requested exactly once (the client delivers the assignment in
// bounded batches).
func TestXetPersistedOversizedLayoutIsPreserved(t *testing.T) {
	const size = 8192
	full := rangedTestPayload(size)
	staging := newXetCheckpointTestPair(t)
	if err := os.WriteFile(staging, full, 0o644); err != nil {
		t.Fatalf("create the staging payload: %v", err)
	}
	units := buildRangeLayout(size, 4096)
	for i := range units {
		units[i].Done = true
		units[i].Committed = units[i].End - units[i].Start + 1
	}
	var wantMissing []xetUnit
	for _, i := range []int{100, 3000} {
		units[i].Done = false
		units[i].Committed = 0
		wantMissing = append(wantMissing, xetUnit{Start: units[i].Start, End: units[i].End})
	}

	// Seed the record exactly as this run's claim would rewrite it, so a
	// rewrite of any field is observable as a byte difference.
	domain := acquireTestDomain(t, strings.TrimSuffix(staging, ".incomplete"))
	meta := IncompleteMeta{
		PID:          os.Getpid(),
		Instance:     processInstanceToken,
		Host:         processHostname,
		StartedAt:    time.Now().UTC(),
		Size:         size,
		Version:      xetStagingMetaVersion,
		Transport:    transportXet,
		Repo:         "owner/repo",
		Commit:       xetTestCommit,
		CommitPinned: true,
		Path:         "model.bin",
		XetUnits:     units,
	}
	setStagingCurrentFence(&meta, domain)
	if err := writeStagingMetaFile(staging+".meta", &meta); err != nil {
		t.Fatalf("write the oversized record: %v", err)
	}
	if xetStartFrameFits(size, staging, xetAuthDescriptor{}, units) {
		t.Fatalf("the fixture must exceed one start_transfer line: %d units", len(units))
	}
	before, err := os.ReadFile(staging + ".meta")
	if err != nil {
		t.Fatalf("read the oversized record: %v", err)
	}

	c := openTestXetCheckpoint(t, staging, xetCheckpointTestItem(size), 4)
	after, err := os.ReadFile(staging + ".meta")
	if err != nil {
		t.Fatalf("read the resumed record: %v", err)
	}
	if !bytes.Equal(before, after) {
		t.Fatalf("resume rewrote the authoritative record: %d bytes before, %d after", len(before), len(after))
	}
	record := readXetRecord(t, staging)
	if !slices.Equal(record.XetUnits, units) {
		t.Fatalf("resumed units differ: %d units, want the exact %d persisted", len(record.XetUnits), len(units))
	}
	if done := doneXetUnits(record.XetUnits); len(done) != len(units)-len(wantMissing) {
		t.Fatalf("durable units = %d, want %d", len(done), len(units)-len(wantMissing))
	}

	// Every missing unit is requested, exactly once, in order.
	driver := &fakeXetDriver{payload: full}
	if err := c.run(context.Background(), driver, xetTestDescriptor(size)); err != nil {
		t.Fatalf("run: %v", err)
	}
	if len(driver.requests) != 1 || !slices.Equal(driver.requests[0], wantMissing) {
		t.Fatalf("driver requests = %v, want exactly %v", driver.requests, wantMissing)
	}
	if err := c.finish(); err != nil {
		t.Fatalf("finish: %v", err)
	}
	if err := c.close(); err != nil {
		t.Fatalf("close: %v", err)
	}
	assertExactFile(t, staging, full)
}

// The layout bound is defined for the extremes too: a tiny payload, a
// pathological concurrency and the single-unit floor all yield a framable
// layout without allocating the requested unit count.
func TestXetStartLayoutBoundExtremes(t *testing.T) {
	auth := xetAuthDescriptor{casURL: fakeXetCASURL, token: fakeXetToken, expiresAt: time.Now().Add(time.Hour).Unix()}
	const staging = "/tmp/model.bin.incomplete"
	for _, tt := range []struct {
		name string
		size int64
		want int
	}{
		{"tiny payload", 16, 2048},
		{"pathological concurrency", 1 << 30, math.MaxInt32},
		{"single unit", 1024, 1},
		{"no concurrency", 1024, 0},
	} {
		t.Run(tt.name, func(t *testing.T) {
			n := xetBoundUnitCount(tt.size, staging, auth, tt.want)
			if n < 1 {
				t.Fatalf("bound = %d, want at least one unit", n)
			}
			if tt.want > 0 && n > tt.want {
				t.Fatalf("bound = %d, exceeds the requested %d", n, tt.want)
			}
			if !xetStartFrameFits(tt.size, staging, auth, buildRangeLayout(tt.size, n)) {
				t.Fatalf("layout of %d units does not fit the control line", n)
			}
		})
	}
}

func TestXetCheckpointPreservesHTTPResumePair(t *testing.T) {
	const size = 1000
	full := rangedTestPayload(size)
	staging := newXetCheckpointTestPair(t)
	if err := os.WriteFile(staging, full, 0o644); err != nil {
		t.Fatal(err)
	}
	httpMeta := IncompleteMeta{
		PID:          os.Getpid(),
		Instance:     processInstanceToken,
		Host:         processHostname,
		StartedAt:    time.Now().UTC(),
		Size:         size,
		SHA256:       singleTestSHA(full),
		Version:      stagingMetaVersion,
		Repo:         "owner/repo",
		Commit:       xetTestCommit,
		CommitPinned: true,
		Path:         "model.bin",
		Ranges:       []RangeProgress{{Start: 0, End: size - 1, Committed: 500}},
	}
	if err := writeStagingMeta(staging+".meta", &httpMeta); err != nil {
		t.Fatal(err)
	}
	beforeMeta, err := os.ReadFile(staging + ".meta")
	if err != nil {
		t.Fatal(err)
	}
	beforePayload, err := os.ReadFile(staging)
	if err != nil {
		t.Fatal(err)
	}

	it := PlanItem{RelativePath: "model.bin", Size: size, SHA256: singleTestSHA(full), LFS: true}
	domain := acquireTestDomain(t, strings.TrimSuffix(staging, ".incomplete"))
	_, err = openXetCheckpoint(context.Background(), it, Job{Repo: "owner/repo"}, xetCheckpointOpts{
		Staging: staging, Meta: staging + ".meta", Commit: xetTestCommit,
		CommitPinned: true, Concurrency: 2, Domain: domain,
	})
	if !errors.Is(err, errStagingHTTPResume) {
		t.Fatalf("open error = %v, want errStagingHTTPResume", err)
	}
	afterMeta, _ := os.ReadFile(staging + ".meta")
	afterPayload, _ := os.ReadFile(staging)
	if !bytes.Equal(beforeMeta, afterMeta) || !bytes.Equal(beforePayload, afterPayload) {
		t.Fatal("the HTTP resume pair was mutated by the Xet checkpoint")
	}
}

func TestHTTPClaimPreservesXetResumePair(t *testing.T) {
	const size = 1000
	full := rangedTestPayload(size)
	staging := newXetCheckpointTestPair(t)
	if err := os.WriteFile(staging, full, 0o644); err != nil {
		t.Fatal(err)
	}
	xetMeta := IncompleteMeta{
		PID:          os.Getpid(),
		Instance:     processInstanceToken,
		Host:         processHostname,
		StartedAt:    time.Now().UTC(),
		Size:         size,
		SHA256:       singleTestSHA(full),
		Version:      xetStagingMetaVersion,
		Transport:    transportXet,
		Repo:         "owner/repo",
		Commit:       xetTestCommit,
		CommitPinned: true,
		Path:         "model.bin",
		XetUnits:     []RangeProgress{{Start: 0, End: 499, Done: true}, {Start: 500, End: size - 1}},
	}
	if err := writeStagingMeta(staging+".meta", &xetMeta); err != nil {
		t.Fatal(err)
	}
	beforeMeta, err := os.ReadFile(staging + ".meta")
	if err != nil {
		t.Fatal(err)
	}
	beforePayload, err := os.ReadFile(staging)
	if err != nil {
		t.Fatal(err)
	}

	it := PlanItem{RelativePath: "model.bin", Size: size, SHA256: singleTestSHA(full), LFS: true}
	domain := acquireTestDomain(t, strings.TrimSuffix(staging, ".incomplete"))
	_, err = claimStaging(context.Background(), staging, strings.TrimSuffix(staging, ".incomplete"), staging+".meta",
		it, Job{Repo: "owner/repo"}, xetTestCommit, true, Settings{}, false, domain)
	if !errors.Is(err, errStagingXetResume) {
		t.Fatalf("claim error = %v, want errStagingXetResume", err)
	}
	if _, ok := stagingMetaResumable(xetMeta, it, Job{Repo: "owner/repo"}, xetTestCommit, true); ok {
		t.Fatal("the HTTP resume rule inherited a Xet record")
	}
	afterMeta, _ := os.ReadFile(staging + ".meta")
	afterPayload, _ := os.ReadFile(staging)
	if !bytes.Equal(beforeMeta, afterMeta) || !bytes.Equal(beforePayload, afterPayload) {
		t.Fatal("the Xet resume pair was mutated by the HTTP claim")
	}
}

// heartbeatXetDriver writes and reports its units in order and scripts
// heartbeats around the reports through the assignment's OnProgress, so the
// checkpoint's progress composition is exercised without a helper.
type heartbeatXetDriver struct {
	payload []byte
	// before[i] is sent before unit i is written.
	before map[int][]int64
	// after is sent after every unit was reported.
	after []int64
	// late captures OnProgress so a test can prove a post-return call is
	// fenced.
	late func(int64)
}

func (d *heartbeatXetDriver) Transfer(ctx context.Context, req xetTransferRequest, completed func(xetUnit) error) error {
	d.late = req.OnProgress
	f, err := os.OpenFile(req.Staging, os.O_RDWR, 0o644)
	if err != nil {
		return err
	}
	defer f.Close()
	for i, u := range req.Units {
		for _, b := range d.before[i] {
			if req.OnProgress != nil {
				req.OnProgress(b)
			}
		}
		if d.payload != nil {
			if _, err := (&xetUnitWriter{f: f, u: u}).WriteAt(d.payload[u.Start:u.End+1], u.Start); err != nil {
				return err
			}
		}
		if err := completed(u); err != nil {
			return err
		}
	}
	for _, b := range d.after {
		if req.OnProgress != nil {
			req.OnProgress(b)
		}
	}
	return nil
}

// stallingXetDriver sends one heartbeat and then stays alive without writing
// until the run is cancelled.
type stallingXetDriver struct{ beat int64 }

func (d *stallingXetDriver) Transfer(ctx context.Context, req xetTransferRequest, completed func(xetUnit) error) error {
	if req.OnProgress != nil {
		req.OnProgress(d.beat)
	}
	<-ctx.Done()
	return ctx.Err()
}

// A helper heartbeat is surfaced between unit completions: Downloaded carries
// the active unit's written bytes on top of durable coverage, stays monotonic
// across a completion and bounded by the size. A callback that outlives its
// attempt is fenced.
func TestXetCheckpointProgressSurfacesHeartbeats(t *testing.T) {
	const size = 400
	payload := rangedTestPayload(size)
	staging := newXetCheckpointTestPair(t)
	it := xetCheckpointTestItem(size)
	var samples []int64
	c := openTestXetCheckpointProgress(t, staging, it, 4, func(downloaded int64) {
		samples = append(samples, downloaded)
	})
	driver := &heartbeatXetDriver{
		payload: payload,
		before:  map[int][]int64{0: {50}, 1: {150}, 2: {260}, 3: {300}},
		after:   []int64{350},
	}
	if err := c.run(context.Background(), driver, xetTestDescriptor(size)); err != nil {
		t.Fatalf("run: %v", err)
	}
	if len(samples) == 0 {
		t.Fatal("no progress samples")
	}
	var last int64
	inUnitSeen := false
	for i, s := range samples {
		if s < last {
			t.Fatalf("sample %d = %d moved backwards after %d", i, s, last)
		}
		if s > size {
			t.Fatalf("sample %d = %d exceeds the size %d", i, s, size)
		}
		if s > 0 && s%100 != 0 {
			inUnitSeen = true
		}
		last = s
	}
	if !inUnitSeen {
		t.Fatalf("samples = %v, want heartbeat-derived bytes between unit completions", samples)
	}
	if last != size {
		t.Fatalf("last sample = %d, want full durable coverage", last)
	}
	before := len(samples)
	driver.late(1 << 20)
	if len(samples) != before {
		t.Fatal("a heartbeat after the transfer returned produced a sample")
	}
}

// A helper that stops writing produces no advancing progress while it stays
// alive, and nothing after the cancelled run returns.
func TestXetCheckpointProgressStopsWithTheHeartbeat(t *testing.T) {
	const size = 400
	staging := newXetCheckpointTestPair(t)
	it := xetCheckpointTestItem(size)
	samples := make(chan int64, 16)
	c := openTestXetCheckpointProgress(t, staging, it, 4, func(downloaded int64) {
		samples <- downloaded
	})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- c.run(ctx, &stallingXetDriver{beat: 50}, xetTestDescriptor(size))
	}()
	select {
	case first := <-samples:
		if first != 50 {
			t.Fatalf("first sample = %d, want the heartbeat's in-unit bytes", first)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("no heartbeat sample")
	}
	select {
	case s := <-samples:
		t.Fatalf("a stalled transfer advanced progress to %d", s)
	case <-time.After(100 * time.Millisecond):
	}
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("run error = %v, want the caller's cancellation", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("run did not return after cancellation")
	}
	if len(samples) != 0 {
		t.Fatalf("progress after the run returned: %d", <-samples)
	}
}
