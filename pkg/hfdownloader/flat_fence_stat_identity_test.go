// Copyright 2026
// SPDX-License-Identifier: Apache-2.0

package hfdownloader

// Resume proof across a reboot/remount/container recreation: the flat fence
// identifies the lock the predecessor held (realm identity plus item-path key),
// not the host-local dev:ino entry key. The former full-identity fence survives
// only as an exact-match legacy input.

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func requireOwnershipLock(t *testing.T) {
	t.Helper()
	if !ownershipOSLockAvailable {
		t.Skip("this platform has no OS ownership lock primitive")
	}
}

// flatFenceStatIdentity installs one participant's simulated host-local
// directory identity (the dev:ino dimension) and restores the production
// primitive when the (sub)test ends. Real paths are unchanged, so participants
// still resolve one shared realm and the same path-derived lock set.
func flatFenceStatIdentity(t *testing.T, tag string) {
	t.Helper()
	ownershipStatIdentity = func(path string) (string, error) {
		return tag + ":" + path, nil
	}
	t.Cleanup(func() { ownershipStatIdentity = nil })
}

type flatFenceFixture struct {
	out      string
	ownerDir string
	dst      string
	staging  string
	metaPath string
	full     []byte
	ranges   []RangeProgress
}

func newFlatFenceFixture(t *testing.T) *flatFenceFixture {
	t.Helper()
	base := t.TempDir()
	out := filepath.Join(base, "out")
	full := rangedTestPayload(12_000)
	dst := legacyOutputDst(t, out)
	return &flatFenceFixture{
		out:      out,
		ownerDir: filepath.Join(base, "hfdesk-ownership"),
		dst:      dst,
		staging:  dst + ".incomplete",
		metaPath: dst + ".incomplete.meta",
		full:     full,
		ranges: []RangeProgress{
			{Start: 0, End: 3999, Committed: 4000, Done: true},
			{Start: 4000, End: 7999, Committed: 2000},
			{Start: 8000, End: 11999},
		},
	}
}

func flatFenceRealm(t *testing.T, dir string) *ownershipRealm {
	t.Helper()
	realm, err := newOwnershipRealm(dir)
	if err != nil {
		t.Fatalf("resolve the flat ownership realm: %v", err)
	}
	return realm
}

func flatFenceProofs(t *testing.T, realm *ownershipRealm, path string) ownershipFenceProofs {
	t.Helper()
	proofs, err := realm.fenceProofs(path)
	if err != nil {
		t.Fatalf("resolve the fence proofs of %s: %v", filepath.Base(path), err)
	}
	return proofs
}

// mustFenceProof returns the current staging-record proof for path.
func mustFenceProof(t *testing.T, realm *ownershipRealm, path string) string {
	t.Helper()
	return flatFenceProofs(t, realm, path).current
}

// heldCoverage reports whether lease exclusively covers path in realm.
func heldCoverage(lease *ownershipLease, realm *ownershipRealm, path string) bool {
	resolved, err := realm.resolveHeldOwnershipPath(path)
	return err == nil && lease.coversResolvedPath(resolved)
}

// seedRecord writes a valid pinned v4 record with a 6000-byte committed prefix
// and an owner that is live but unrelated: a live foreign PID (death evidence
// fails), a foreign host (the host check fails) and a foreign instance token
// (self evidence fails). Only the ownership fence can prove it reclaimable.
func (f *flatFenceFixture) seedRecord(t *testing.T, fence string, mutate func(*IncompleteMeta)) {
	t.Helper()
	foreign := os.Getppid()
	if foreign == os.Getpid() || !isProcessAlive(foreign) {
		t.Skip("no live foreign PID available for this test process")
	}
	seedRangedState(t, f.staging, "o/r", "model.bin", int64(len(f.full)), f.ranges, f.full)
	meta, err := readStagingMeta(f.metaPath)
	if err != nil {
		t.Fatal(err)
	}
	meta.PID = foreign
	meta.Instance = "foreign-instance"
	meta.Host = "foreign-host.invalid"
	meta.Commit = rangedSeedCommit
	meta.CommitPinned = true
	meta.LockFenced = true
	meta.OwnershipFence = fence
	if mutate != nil {
		mutate(meta)
	}
	if err := writeStagingMeta(f.metaPath, meta); err != nil {
		t.Fatal(err)
	}
}

// acquireDomain holds the flat item scope a downloader would hold for f.dst.
func (f *flatFenceFixture) acquireDomain(t *testing.T, realm *ownershipRealm) *blobDomain {
	t.Helper()
	domain, err := f.acquireDomainE(realm)
	if err != nil {
		t.Fatalf("acquire the flat item scope: %v", err)
	}
	return domain
}

// acquireDomainE is acquireDomain without the test-fatal wrapper, so a
// contention test can assert the refusal class.
func (f *flatFenceFixture) acquireDomainE(realm *ownershipRealm) (*blobDomain, error) {
	it := PlanItem{RelativePath: "model.bin", Size: int64(len(f.full))}
	key, domainDst, proofPath, paths, err := downloadOwnershipPaths(false, nil, f.dst, f.dst, it)
	if err != nil {
		return nil, err
	}
	return acquireBlobDomainScoped(context.Background(), key, domainDst, realm, paths, proofPath)
}

func (f *flatFenceFixture) claim(t *testing.T, domain *blobDomain) (*stagingClaimState, error) {
	t.Helper()
	return claimStaging(context.Background(), f.staging, f.dst, f.metaPath,
		PlanItem{RelativePath: "model.bin", Size: int64(len(f.full))},
		Job{Repo: "o/r"}, rangedSeedCommit, true, Settings{Verify: "size"}, false, domain)
}

func snapshotFiles(t *testing.T, paths ...string) map[string][]byte {
	t.Helper()
	snapshot := make(map[string][]byte, len(paths))
	for _, path := range paths {
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		snapshot[path] = data
	}
	return snapshot
}

func assertFilesUnchanged(t *testing.T, before map[string][]byte) {
	t.Helper()
	for path, want := range before {
		got, err := os.ReadFile(path)
		if err != nil || !bytes.Equal(got, want) {
			t.Errorf("%s changed while unproven: %v", filepath.Base(path), err)
		}
	}
}

// assertClaimUnproven claims with a mismatched fence and asserts that both
// recorded files are preserved.
func (f *flatFenceFixture) assertClaimUnproven(t *testing.T, realm *ownershipRealm) {
	t.Helper()
	before := snapshotFiles(t, f.staging, f.metaPath)
	domain := f.acquireDomain(t, realm)
	defer domain.release()
	if _, err := f.claim(t, domain); !errors.Is(err, ErrStagingOwnershipUnproven) {
		t.Fatalf("claim = %v, want ErrStagingOwnershipUnproven", err)
	}
	assertFilesUnchanged(t, before)
}

// The former flat fence hashed every resolved item key, the dev:ino-derived
// entry key included. Records carrying it are accepted only while that whole
// identity still resolves exactly; a changed identity preserves them unproven.
func TestFlatFenceLegacyRecordRequiresExactIdentity(t *testing.T) {
	requireOwnershipLock(t)

	t.Run("unchanged identity migrates on takeover", func(t *testing.T) {
		flatFenceStatIdentity(t, "identity-A")
		f := newFlatFenceFixture(t)
		realm := flatFenceRealm(t, f.ownerDir)
		proofs := flatFenceProofs(t, realm, f.dst)
		if proofs.current == "" || proofs.legacy == "" {
			t.Fatalf("resolved proofs = %+v, want a current and a legacy proof", proofs)
		}
		f.seedRecord(t, proofs.legacy, nil)
		domain := f.acquireDomain(t, realm)
		defer domain.release()

		state, err := f.claim(t, domain)
		if err != nil {
			t.Fatalf("claim of an exactly matching legacy record: %v", err)
		}
		if state == nil || committedTotal(state.ranges) != 6000 {
			t.Fatalf("resumed state = %+v, want the 6000 committed bytes inherited", state)
		}
		updated, err := readStagingMeta(f.metaPath)
		if err != nil {
			t.Fatal(err)
		}
		if !updated.LockFenced || updated.OwnershipFence != proofs.current {
			t.Fatalf("takeover record fence = %+v, want the current proof %q", updated, proofs.current)
		}
	})

	t.Run("drifted identity stays unproven and preserves both files", func(t *testing.T) {
		flatFenceStatIdentity(t, "identity-A")
		f := newFlatFenceFixture(t)
		realmA := flatFenceRealm(t, f.ownerDir)
		proofsA := flatFenceProofs(t, realmA, f.dst)
		f.seedRecord(t, proofsA.legacy, nil)

		flatFenceStatIdentity(t, "identity-B")
		realmB := flatFenceRealm(t, f.ownerDir)
		proofsB := flatFenceProofs(t, realmB, f.dst)
		if proofsA.legacy == proofsB.legacy {
			t.Fatal("the stat seam did not change the dev:ino-derived legacy proof; the scenario is not modelled")
		}
		f.assertClaimUnproven(t, realmB)
	})
}

// The reported failure: only the host-local stat identity changed between the
// run that wrote the record and the run that reclaims it. The path lock is the
// same lock, so the record's committed prefix must be reused, not refused.
func TestFlatFenceResumesAcrossStatIdentityChange(t *testing.T) {
	requireOwnershipLock(t)
	f := newFlatFenceFixture(t)
	srv, gotRanges := rangedTestServer(t, f.full)

	// Before the restart: the record is bound to the proof of the scope held
	// under identity A.
	flatFenceStatIdentity(t, "identity-A")
	firstProofs := flatFenceProofs(t, flatFenceRealm(t, f.ownerDir), f.dst)
	f.seedRecord(t, firstProofs.current, nil)

	// The reboot/remount/container recreation: only the host-local identity
	// changed. The persisted realm ID and the realm-relative path key - and
	// therefore the held path lock - did not.
	flatFenceStatIdentity(t, "identity-B")
	secondRealm := flatFenceRealm(t, f.ownerDir)
	secondProofs := flatFenceProofs(t, secondRealm, f.dst)
	if secondProofs.current != firstProofs.current {
		t.Fatalf("the current fence changed with host-local stat identity: %q != %q", secondProofs.current, firstProofs.current)
	}
	// Cause of the reported refusal: the former fence hashed the entry key too,
	// and the old matcher accepted only exact equality with the single proof
	// recomputed under the new identity.
	if secondProofs.legacy == firstProofs.legacy {
		t.Fatal("the stat seam did not change the dev:ino-derived proof; the regression scenario is not modelled")
	}

	domain := f.acquireDomain(t, secondRealm)
	defer domain.release()

	it := PlanItem{RelativePath: "model.bin", URL: srv.URL + "/model.bin", Size: int64(len(f.full)), AcceptRanges: true}
	cfg := Settings{Concurrency: 3, Retries: 0, StallTimeout: "0"}
	if _, err := downloadMultipart(context.Background(), srv.Client(), "", Job{Repo: "o/r"}, cfg, it, f.dst,
		multipartOpts{Domain: domain, Commit: rangedSeedCommit, CommitPinned: true}, func(ProgressEvent) {}); err != nil {
		t.Fatalf("downloadMultipart after the identity change: %v", err)
	}
	assertExactFile(t, f.dst, f.full)

	ranges := *gotRanges
	for _, want := range []string{"bytes=6000-7999", "bytes=8000-11999"} {
		if !containsRange(ranges, want) {
			t.Errorf("missing interval %q was not requested exactly; got %v", want, ranges)
		}
	}
	if len(ranges) != 2 {
		t.Errorf("range requests = %v, want exactly the two missing intervals", ranges)
	}
	if _, err := os.Stat(f.metaPath); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the claimed record survived publication, stat err=%v", err)
	}
}

// A live writer holding the shared path lock still excludes claim and cleanup
// even though the alias (dev:ino) identities diverge.
func TestFlatFenceHeldPathLockExcludesAliasIdentities(t *testing.T) {
	requireOwnershipLock(t)
	restoreWait := stagingLockCleanupWait
	stagingLockCleanupWait = 50 * time.Millisecond
	t.Cleanup(func() { stagingLockCleanupWait = restoreWait })

	f := newFlatFenceFixture(t)
	flatFenceStatIdentity(t, "identity-A")
	realmA := flatFenceRealm(t, f.ownerDir)
	resolvedA, err := realmA.resolveOwnershipPath(f.dst, false)
	if err != nil {
		t.Fatal(err)
	}
	writer, err := realmA.acquire(context.Background(),
		[]ownershipLockRequest{{key: resolvedA.itemKeys[0], mode: ownershipExclusive}}, 0)
	if err != nil {
		t.Fatalf("hold the shared path lock: %v", err)
	}
	defer writer.Release()

	// The record matches the current proof, so a free path lock would make it
	// stale and cleanup would remove it. Only the held lock may preserve it.
	flatFenceStatIdentity(t, "identity-B")
	realmB := flatFenceRealm(t, f.ownerDir)
	f.seedRecord(t, flatFenceProofs(t, realmB, f.dst).current, nil)

	shortBlobOwnershipWait(t, 50*time.Millisecond)
	domain, err := f.acquireDomainE(realmB)
	if err == nil {
		domain.release()
		t.Fatal("the alias identity acquired the item scope while the shared path lock was held")
	}
	if !errors.Is(err, errStagingOwnershipBusy) {
		t.Fatalf("contended acquisition = %v, want errStagingOwnershipBusy", err)
	}

	cfg := Settings{OutputDir: f.out, OwnershipDir: f.ownerDir}
	if err := CleanupJobPartFiles(cfg, []string{f.dst}); err != nil {
		t.Fatalf("CleanupJobPartFiles: %v", err)
	}
	for _, path := range []string{f.staging, f.metaPath} {
		if _, err := os.Stat(path); err != nil {
			t.Errorf("cleanup removed %s while the shared path lock was held: %v", filepath.Base(path), err)
		}
	}

	writer.Release()
	if err := CleanupJobPartFiles(cfg, []string{f.dst}); err != nil {
		t.Fatalf("CleanupJobPartFiles after release: %v", err)
	}
	for _, path := range []string{f.staging, f.metaPath} {
		if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("the stale pair %s survived cleanup after the lock was released, stat err=%v", filepath.Base(path), err)
		}
	}
}

// A fence must come from the exact resolution its coverage check accepted.
// Coverage and proof derivation were once separate lookups, so a parent
// identity that changed in between let the proof describe a destination the
// held scope never checked. The seam changes the parent's identity on its
// second lookup: a second resolution inside one proof derivation would derive
// the aliased legacy proof, while the returned proofs must be the first,
// covered resolution's.
func TestFlatFenceProofComesFromCoveredResolution(t *testing.T) {
	requireOwnershipLock(t)
	f := newFlatFenceFixture(t)
	canonicalDst, err := canonicalOwnershipPath(f.dst, false)
	if err != nil {
		t.Fatal(err)
	}
	parent := filepath.Dir(canonicalDst)

	armed := false
	lookups := 0
	ownershipStatIdentity = func(path string) (string, error) {
		if armed && path == parent {
			lookups++
			if lookups > 1 {
				return "identity-B:" + path, nil
			}
		}
		return "identity-A:" + path, nil
	}
	t.Cleanup(func() { ownershipStatIdentity = nil })

	realm := flatFenceRealm(t, f.ownerDir)
	lease, err := realm.acquireWriterWithWait(context.Background(), appendPartialOwnershipPaths(nil, f.dst), 0, nil)
	if err != nil {
		t.Fatalf("acquire the flat writer scope: %v", err)
	}
	defer lease.Release()

	armed = true
	proofs, err := lease.fenceProofsForCoveredPath(realm, f.dst)
	if err != nil {
		t.Fatalf("derive the fence from the covered resolution: %v", err)
	}
	if lookups != 1 {
		t.Fatalf("the proof path was resolved %d times, want one shared resolution", lookups)
	}

	ownershipStatIdentity = func(path string) (string, error) { return "identity-A:" + path, nil }
	covered := flatFenceProofs(t, realm, f.dst)
	ownershipStatIdentity = func(path string) (string, error) { return "identity-B:" + path, nil }
	aliased := flatFenceProofs(t, realm, f.dst)
	if covered.legacy == aliased.legacy {
		t.Fatal("the identity seam did not change the legacy proof; the scenario is not modelled")
	}
	if proofs != covered {
		t.Fatalf("proofs = %+v, want the covered resolution's %+v (the aliased resolution gives %+v)", proofs, covered, aliased)
	}
}

// One over-broad lock set must not collapse distinct destinations onto one
// resume proof: the proof follows the exact canonical destination.
func TestFlatFenceBindsToExactDestination(t *testing.T) {
	requireOwnershipLock(t)
	f := newFlatFenceFixture(t)
	realm := flatFenceRealm(t, f.ownerDir)
	dstProofs := flatFenceProofs(t, realm, f.dst)
	stagingProofs := flatFenceProofs(t, realm, f.staging)
	siblingProofs := flatFenceProofs(t, realm, filepath.Join(filepath.Dir(f.dst), "other.bin"))
	if dstProofs.current == stagingProofs.current {
		t.Error("the destination and its staging sibling shared one resume proof")
	}
	if dstProofs.current == siblingProofs.current {
		t.Error("sibling destinations sharing directory locks shared one resume proof")
	}
}

func TestFlatFenceWrongRealmOrChangedCommitNeverInheritsBytes(t *testing.T) {
	requireOwnershipLock(t)

	t.Run("a record from another realm stays unproven", func(t *testing.T) {
		f := newFlatFenceFixture(t)
		realm := flatFenceRealm(t, f.ownerDir)
		foreignRealm := flatFenceRealm(t, filepath.Join(t.TempDir(), "other-ownership"))
		foreignProofs := flatFenceProofs(t, foreignRealm, f.dst)
		if foreignProofs.current == "" {
			t.Fatal("the foreign realm resolved no current proof")
		}
		f.seedRecord(t, foreignProofs.current, nil)
		f.assertClaimUnproven(t, realm)
	})

	t.Run("a changed pinned commit discards the pair and fetches from zero", func(t *testing.T) {
		f := newFlatFenceFixture(t)
		realm := flatFenceRealm(t, f.ownerDir)
		f.seedRecord(t, flatFenceProofs(t, realm, f.dst).current, func(meta *IncompleteMeta) {
			meta.Commit = strings.Repeat("9", 40)
		})
		// Corrupt the committed prefix after seeding: a resume that inherited
		// it would produce a wrong file, a from-zero fetch overwrites it.
		payload, err := os.ReadFile(f.staging)
		if err != nil {
			t.Fatal(err)
		}
		for _, span := range [][2]int{{0, 100}, {4000, 4100}} {
			for i := span[0]; i < span[1]; i++ {
				payload[i] = 0
			}
		}
		if err := os.WriteFile(f.staging, payload, 0o644); err != nil {
			t.Fatal(err)
		}

		srv, gotRanges := rangedTestServer(t, f.full)
		domain := f.acquireDomain(t, realm)
		defer domain.release()
		it := PlanItem{RelativePath: "model.bin", URL: srv.URL + "/model.bin", Size: int64(len(f.full)), AcceptRanges: true}
		cfg := Settings{Concurrency: 3, Retries: 0, StallTimeout: "0"}
		if _, err := downloadMultipart(context.Background(), srv.Client(), "", Job{Repo: "o/r"}, cfg, it, f.dst,
			multipartOpts{Domain: domain, Commit: rangedSeedCommit, CommitPinned: true}, func(ProgressEvent) {}); err != nil {
			t.Fatalf("downloadMultipart: %v", err)
		}
		assertExactFile(t, f.dst, f.full)
		fetchedFromZero := false
		for _, rh := range *gotRanges {
			if strings.HasPrefix(rh, "bytes=0-") {
				fetchedFromZero = true
			}
		}
		if !fetchedFromZero {
			t.Errorf("no request started at byte 0; the corrupted committed prefix may have been inherited: %v", *gotRanges)
		}
	})
}
