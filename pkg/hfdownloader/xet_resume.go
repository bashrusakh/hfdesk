// Copyright 2026
// SPDX-License-Identifier: Apache-2.0

package hfdownloader

// Xet resume state shares the logical <final-blob>.incomplete /
// .incomplete.meta pair with the HTTP ranged route, but not its semantics. A
// Xet record is a distinct typed record: Version 5 with Transport "xet".
// HTTP v4 Done ranges mean clean HTTP body framing; Xet units mean "this whole
// output unit was written, its payload synced, and this checkpoint durably
// replaced". The two meanings are never interchanged:
//
//   - an HTTP reader preserves a proven-owned Xet record instead of
//     discarding it as an unknown version or inheriting its units;
//   - the Xet checkpoint preserves a proven-owned HTTP v4 pair for the same
//     reason (#140: an existing valid HTTP pair keeps its HTTP resume);
//   - an older build that only knows HTTP v4 sees the unsupported version and
//     fails safe after ownership proof (no mixed-version support promise).
//
// Units are absolute, inclusive output ranges. A unit is either durably Done
// or re-requested whole: partial prefixes are never trusted, so a crash
// between a write and its checkpoint can only lose work, never claim bytes
// the record did not durably order.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"time"
)

const (
	// xetStagingMetaVersion is the Xet resume record format version. It is
	// deliberately different from the HTTP ranged version (4) so an older
	// HTTP-only build never reads Xet units as HTTP Done ranges.
	xetStagingMetaVersion = 5

	// transportXet is the explicit transport discriminator of a Xet record.
	transportXet = "xet"
)

// isXetStagingMeta reports whether meta belongs to the Xet transport. The
// discriminator alone decides: a record of any version carrying it is Xet
// state and must not be read or discarded as HTTP state.
func isXetStagingMeta(meta *IncompleteMeta) bool {
	return meta != nil && meta.Transport == transportXet
}

// isHTTPStagingMeta reports the HTTP ranged record family: the current v4
// record and the brief ownership-only window before its first layout flush.
func isHTTPStagingMeta(meta *IncompleteMeta) bool {
	return meta != nil && meta.Transport == "" && meta.Version == stagingMetaVersion
}

var (
	// errXetCoverageIncomplete means not every assigned unit is durably done.
	errXetCoverageIncomplete = errors.New("xet transfer coverage is incomplete")

	// errXetUnitReport means the driver reported a unit outside its assignment,
	// twice, or after it returned.
	errXetUnitReport = errors.New("xet driver reported an invalid unit")

	// errXetUnitOverflow means a write would leave its assigned unit.
	errXetUnitOverflow = errors.New("xet write exceeds the assigned unit")

	// errXetDriverUnavailable means no Xet driver is installed.
	errXetDriverUnavailable = errors.New("xet transfer driver is unavailable")

	// errStagingXetResume means an HTTP reader found Xet-owned resume state.
	errStagingXetResume = errors.New("staging pair holds Xet resume state")

	// errStagingHTTPResume means a Xet checkpoint found HTTP-owned resume
	// state, which it must preserve rather than switch transports.
	errStagingHTTPResume = errors.New("staging pair holds HTTP resume state")

	// errXetClaimRetry asks the checkpoint opener to evaluate the pair again.
	errXetClaimRetry = errors.New("xet staging claim needs a retry")

	// errXetCheckpointClosed means the assigned staging pair was already
	// closed; no further transfer attempt may write through it.
	errXetCheckpointClosed = errors.New("xet checkpoint is closed")

	// errXetLayoutUnframeable means a fresh unit layout cannot be assigned in
	// one control line even as a single unit. It is never a pre-start error:
	// the file keeps its pair and must not fall back to HTTP. A persisted
	// layout is never refused this way: it is delivered in batches.
	errXetLayoutUnframeable = errors.New("xet unit layout cannot be framed within the control line bound")
)

// newStagingXetResumeError is the actionable refusal of the HTTP route when
// the pair holds Xet state.
func newStagingXetResumeError(it PlanItem, staging, metaPath string) error {
	return fmt.Errorf("%w: %s: %s and %s are preserved; resume the file through the Xet transport, or remove the staging pair after establishing that no client is using it",
		errStagingXetResume, it.RelativePath, staging, metaPath)
}

// newStagingHTTPResumeError is the actionable refusal of the Xet checkpoint
// when the pair holds HTTP state.
func newStagingHTTPResumeError(it PlanItem, staging, metaPath string) error {
	return fmt.Errorf("%w: %s: %s and %s are preserved; resume the file through the HTTP ranged transport, or remove the staging pair after establishing that no client is using it",
		errStagingHTTPResume, it.RelativePath, staging, metaPath)
}

// xetUnit is one absolute, inclusive output range assigned to the driver.
type xetUnit struct {
	Start int64
	End   int64
}

// length is the unit's byte count. Callers validate the unit first; for a
// validated subrange of a positive size the subtraction cannot overflow.
func (u xetUnit) length() int64 { return u.End - u.Start + 1 }

// validWithin reports whether u is a well-formed subrange of [0,size).
func (u xetUnit) validWithin(size int64) bool {
	return size > 0 && u.Start >= 0 && u.End >= u.Start && u.End < size
}

// xetUnitWriter confines positional writes to one assigned unit. Xet
// reconstruction yields blocks out of order, so any offset inside the unit is
// allowed; a write that would escape it is refused, never clamped or
// truncated. A native helper writes through an inherited descriptor instead,
// and must enforce the same bound.
type xetUnitWriter struct {
	f *os.File
	u xetUnit
}

func (w *xetUnitWriter) WriteAt(p []byte, off int64) (int, error) {
	// Compare against the remaining budget without computing off+len(p),
	// which could overflow for a huge offset or length.
	if off < w.u.Start || off > w.u.End || int64(len(p))-1 > w.u.End-off {
		return 0, fmt.Errorf("%w: write of %d bytes at offset %d for unit %d-%d",
			errXetUnitOverflow, len(p), off, w.u.Start, w.u.End)
	}
	n, err := w.f.WriteAt(p, off)
	if n > 0 {
		stagingWriteBytes.Add(int64(n))
	}
	return n, err
}

// xetLayout is a validated Xet unit layout: exact tiling of [0,size) with no
// gap, overlap or duplication, and no trusted partial prefix.
type xetLayout struct {
	units []RangeProgress
}

// newXetLayout validates and normalizes units. Done units are normalized to
// their full committed length; an undone unit must carry no committed prefix.
func newXetLayout(units []RangeProgress, size int64) (xetLayout, bool) {
	if len(units) == 0 || size <= 0 {
		return xetLayout{}, false
	}
	out := make([]RangeProgress, len(units))
	var off int64
	for i, u := range units {
		if u.Start != off || u.End < u.Start || u.End >= size {
			return xetLayout{}, false
		}
		want := u.End - u.Start + 1
		switch {
		case u.Done:
			out[i] = RangeProgress{Start: u.Start, End: u.End, Committed: want, Done: true}
		case u.Committed == 0:
			out[i] = RangeProgress{Start: u.Start, End: u.End}
		default:
			// A partial prefix is never trusted for Xet metadata: only whole
			// synced and checkpointed units are claimed.
			return xetLayout{}, false
		}
		off = u.End + 1
	}
	if off != size {
		return xetLayout{}, false
	}
	return xetLayout{units: out}, true
}

// missing returns the complement of durable coverage, in ascending order.
func (l xetLayout) missing() []xetUnit {
	var out []xetUnit
	for _, u := range l.units {
		if !u.Done {
			out = append(out, xetUnit{Start: u.Start, End: u.End})
		}
	}
	return out
}

// complete reports exact durable coverage of the tiled payload.
func (l xetLayout) complete() bool {
	if len(l.units) == 0 {
		return false
	}
	for _, u := range l.units {
		if !u.Done {
			return false
		}
	}
	return true
}

// index returns the layout position of u, or -1.
func (l xetLayout) index(u xetUnit) int {
	for i, v := range l.units {
		if v.Start == u.Start && v.End == u.End {
			return i
		}
	}
	return -1
}

// xetStartFrameLen returns the encoded length of the start_transfer control
// line that would carry units for this assignment. Transfer and file
// identities are probed at their wire bounds, while size, staging path and CAS
// session are the assignment's real values: those are the fields the
// checkpoint knows before the driver runs. This is the fresh-layout bound; a
// resumed layout is delivered in batches and is never bounded or rewritten.
func xetStartFrameLen(size int64, staging string, auth xetAuthDescriptor, units []RangeProgress) int {
	return xetStartFrameLenFor(
		strings.Repeat("t", xetControlMaxTransferID),
		strings.Repeat("f", xetControlMaxFileID),
		size, staging, auth, xetWireRangeUnits(units))
}

// xetStartFrameFits reports whether that line stays within the control
// protocol's framing bound.
func xetStartFrameFits(size int64, staging string, auth xetAuthDescriptor, units []RangeProgress) bool {
	return xetStartFrameLen(size, staging, auth, units) <= xetControlMaxLineBytes
}

// xetMinFramedUnitBytes is the shortest encoded unit member: two zero offsets
// plus the JSON members and the separating comma.
const xetMinFramedUnitBytes = len(`{"start":0,"end":0},`)

// xetBoundUnitCount returns the largest unit count <= want whose start_transfer
// frame fits the control line bound, or 0 when even one unit cannot be framed.
// A fresh layout is never persisted above this bound: the helper would reject
// the assignment line after the record already claimed the layout.
func xetBoundUnitCount(size int64, staging string, auth xetAuthDescriptor, want int) int {
	if want < 1 {
		want = 1
	}
	if size > 0 && int64(want) > size {
		// buildRangeLayout collapses to one unit past one unit per byte.
		want = int(size)
	}
	// No layout can hold more units than the line bound divided by the
	// shortest encoded unit: clamp a pathological concurrency before any
	// probe allocates its layout.
	if maxUnits := xetControlMaxLineBytes/xetMinFramedUnitBytes + 1; want > maxUnits {
		want = maxUnits
	}
	if !xetStartFrameFits(size, staging, auth, buildRangeLayout(size, 1)) {
		return 0
	}
	lo, hi := 1, want
	for lo < hi {
		mid := lo + (hi-lo+1)/2
		if xetStartFrameFits(size, staging, auth, buildRangeLayout(size, mid)) {
			lo = mid
		} else {
			hi = mid - 1
		}
	}
	return lo
}

// newXetLayoutUnframeableError is the hard refusal of a fresh unit layout that
// cannot be assigned even as one unit. It never applies to a persisted layout:
// that record is authoritative and is delivered in batches, not rewritten.
func newXetLayoutUnframeableError(it PlanItem, staging string) error {
	return fmt.Errorf("%w: %s: even one unit of %s cannot fit one control line; remove the staging pair after establishing that no client is using it",
		errXetLayoutUnframeable, it.RelativePath, staging)
}

// xetTransferRequest is the complete assignment for one Xet transfer. Units
// are absolute file offsets and exactly the complement of durable coverage at
// request time. Staging is the assigned .incomplete payload; the driver never
// receives the record, final paths or cache links. Auth is the CAS session of
// this file; it is a secret and must only reach the helper's framed
// start_transfer message.
type xetTransferRequest struct {
	Descriptor xetFileDescriptor
	Staging    string
	Size       int64
	Units      []xetUnit
	Auth       xetAuthDescriptor
	// OnProgress, when non-nil, receives the helper's accepted progress
	// heartbeats of this transfer: cumulative bytes written, strictly
	// increasing and at most Size. It is advisory observability only: it
	// never reports a unit and never advances durable coverage. The driver
	// calls it from its Transfer goroutine and never after Transfer returned.
	OnProgress func(bytes int64)
}

// xetTransferDriver reconstructs the assigned units into the assigned staging
// payload. It writes only inside req.Units and calls completed for a unit only
// after every byte of it was written successfully. Go validates the report,
// syncs the payload and checkpoints the record; returning nil does not prove
// completion because the checkpoint requires every assigned unit to be
// reported exactly once.
type xetTransferDriver interface {
	Transfer(ctx context.Context, req xetTransferRequest, completed func(xetUnit) error) error
}

// xetCheckpointOpts describes one assigned staging pair for a Xet transfer.
type xetCheckpointOpts struct {
	Staging      string
	Meta         string
	Commit       string
	CommitPinned bool
	// ProofRequired is the current selection's known-digest proof requirement.
	// The claim persists it into a fresh record, or ORs it into a resumed one,
	// before the driver runs: a crash mid-transfer must not leave all-Done
	// units that a later size-mode run could publish without the proof.
	ProofRequired bool
	// Concurrency sizes a fresh unit layout only. A resumed layout is the
	// persisted work contract and is never re-partitioned.
	Concurrency int
	// Domain is the caller-held ownership domain covering the staging pair.
	Domain *blobDomain
	// Auth is this file's CAS session from the descriptor's auth route. It is
	// copied into the transfer request and never into the record.
	Auth xetAuthDescriptor
	// RenewAuth re-fetches this file's CAS session from its auth route after
	// the helper classified an auth error. It is consulted only while the
	// domain and the record claim are still held, once per auth failure: the
	// first may renew, every later one only after at least one more unit was
	// durably committed since the previous renewal, and never more than
	// xetMaxAuthRenewals times per transfer. ok=false means no usable seed was
	// granted; the classified auth error is then returned unchanged. A nil
	// callback disables renewal.
	RenewAuth func(ctx context.Context) (seed xetAuthDescriptor, ok bool, err error)
	// OnProgress, when non-nil, receives monotonic observability samples of
	// this file's Xet transfer: Downloaded is durable whole-unit coverage plus
	// at most the active unit's heartbeat-reported bytes (never above the
	// expected size), ReadBytes is the cumulative reconstructed byte activity
	// of this run (heartbeats; never reset by a unit completion or a renewed
	// attempt). A unit that was written without a durable checkpoint never
	// raises Downloaded, and a heartbeat never raises durable coverage. It
	// runs outside the checkpoint lock and never affects the transfer.
	OnProgress func(downloaded, readBytes int64)
}

// xetCheckpoint owns one assigned Xet staging pair. It is the Go-side
// checkpoint writer: bounded driver writes, payload sync, in-memory commit,
// record replace under the metadata gate, claim recheck.
type xetCheckpoint struct {
	ctx  context.Context
	it   PlanItem
	job  Job
	opts xetCheckpointOpts

	out *os.File

	// mu serializes reports, layout mutation and record replacement, and
	// guards closed. It is taken before the metadata gate, matching the
	// ranged route's lock order.
	mu           sync.Mutex
	layout       xetLayout
	startedAt    time.Time
	proofPending bool
	closed       bool

	// Progress observability: durable unit commits and the helper's advisory
	// heartbeats compose into monotonic samples for opts.OnProgress. It never
	// touches the layout or the record. progressGen fences the callbacks of one
	// driver attempt (runAttempt bumps it before and after Transfer), so a late
	// heartbeat of a returned attempt is dropped even if a driver reports from
	// another goroutine; progressAttemptAt is the durable baseline of the
	// current attempt, which keeps the in-unit derivation meaningful on a
	// resumed file.
	progressMu         sync.Mutex
	progressGen        uint64
	progressClosed     bool
	progressDurable    int64
	progressNext       int64
	progressAttemptAt  int64
	progressBase       int64
	progressSeen       int64
	progressRead       int64
	progressDownloaded int64
}

// openXetCheckpoint validates or creates the typed resume record under the
// caller-held domain, then opens and preallocates the payload.
func openXetCheckpoint(ctx context.Context, it PlanItem, job Job, opts xetCheckpointOpts) (*xetCheckpoint, error) {
	if opts.Domain == nil {
		return nil, errors.New("xet checkpoint requires the held destination ownership domain")
	}
	if !opts.Domain.coversStaging(opts.Staging) {
		return nil, fmt.Errorf("refuse to open Xet checkpoint %s: the held destination ownership domain does not cover it", opts.Staging)
	}
	currentFence := opts.Domain.ownershipFenceProof()
	if currentFence == "" {
		return nil, fmt.Errorf("refuse to open Xet checkpoint %s: a current external ownership fence is required", opts.Staging)
	}
	if it.Size <= 0 {
		return nil, fmt.Errorf("refuse to open Xet checkpoint %s: the expected size %d is not positive", opts.Staging, it.Size)
	}
	c := &xetCheckpoint{ctx: ctx, it: it, job: job, opts: opts}

	for round := 0; round < 8; round++ {
		resumed, err := c.claim(currentFence)
		if errors.Is(err, errXetClaimRetry) {
			continue
		}
		if err != nil {
			return nil, err
		}

		flags := os.O_RDWR
		if !resumed {
			flags |= os.O_CREATE
		}
		out, err := os.OpenFile(opts.Staging, flags, 0o644)
		if err != nil {
			return nil, err
		}
		if !resumed {
			if err := truncateStagingPayload(out, it.Size); err != nil {
				_ = out.Close()
				return nil, err
			}
		} else {
			// Recheck after open: the claim validated this size under the gate,
			// but never trust a unit layout over a payload that changed.
			fi, serr := out.Stat()
			if serr != nil || fi.Size() != it.Size {
				_ = out.Close()
				if err := c.discardOwned(); err != nil {
					return nil, err
				}
				continue
			}
		}
		c.out = out
		if err := c.flush(ctx); err != nil {
			_ = out.Close()
			c.out = nil
			return nil, err
		}
		return c, nil
	}
	return nil, fmt.Errorf("could not open Xet checkpoint %s: claim did not converge", opts.Staging)
}

// claim evaluates or transitions the record under the metadata gate. It
// returns resumed=true only for matching Xet state.
func (c *xetCheckpoint) claim(currentFence string) (resumed bool, err error) {
	lock := &stagingStateLock{path: stagingLockPath(c.opts.Meta)}
	if err := lock.acquire(c.ctx, stagingLockWait); err != nil {
		if cerr := c.ctx.Err(); cerr != nil {
			return false, cerr
		}
		if errors.Is(err, errStagingLockBusy) {
			return false, errBlobIncompleteOwned
		}
		return false, err
	}
	defer lock.release()

	raw, rerr := os.ReadFile(c.opts.Meta)
	if errors.Is(rerr, os.ErrNotExist) {
		meta := c.newMeta()
		// Persist the proof gate with the fresh claim, before any transfer
		// byte: mirroring the HTTP claim, a crash mid-transfer then cannot
		// leave all-Done units that a later size-mode run publishes unproven.
		meta.ProofPending = c.opts.ProofRequired
		// The fresh layout is the persisted work contract, so it is bounded
		// against the full start_transfer frame before it is committed: an
		// oversized assignment line would be rejected by the helper after the
		// record already claimed it.
		unitCount := xetBoundUnitCount(c.it.Size, c.opts.Staging, c.opts.Auth, c.opts.Concurrency)
		if unitCount == 0 {
			return false, newXetLayoutUnframeableError(c.it, c.opts.Staging)
		}
		meta.XetUnits = buildRangeLayout(c.it.Size, unitCount)
		if _, retry, err := createStagingClaim(c.opts.Meta, meta); err != nil {
			return false, err
		} else if retry {
			return false, errXetClaimRetry
		}
		layout, ok := newXetLayout(meta.XetUnits, c.it.Size)
		if !ok {
			return false, fmt.Errorf("xet checkpoint %s: fresh unit layout is invalid", c.opts.Meta)
		}
		c.mu.Lock()
		c.layout = layout
		c.startedAt = meta.StartedAt
		c.proofPending = meta.ProofPending
		c.mu.Unlock()
		return false, nil
	}
	if rerr != nil {
		// Preserve unreadable state and its cause: neither liveness nor safe
		// takeover can be established.
		return false, fmt.Errorf("%w: read staging record %s: %w",
			newStagingUnprovenOwnerError(c.it, c.opts.Staging, c.opts.Meta), c.opts.Meta, rerr)
	}
	var meta IncompleteMeta
	if json.Unmarshal(raw, &meta) != nil {
		return false, newStagingUnprovenOwnerError(c.it, c.opts.Staging, c.opts.Meta)
	}
	if !stagingMetaOwnershipProven(&meta, currentFence) {
		return false, newStagingUnprovenOwnerError(c.it, c.opts.Staging, c.opts.Meta)
	}
	if isHTTPStagingMeta(&meta) {
		// #140 invariant: a valid HTTP v4 pair keeps its HTTP resume for that
		// immutable object. Switching transports here would destroy committed
		// progress, so preserve the pair and refuse the Xet route.
		return false, newStagingHTTPResumeError(c.it, c.opts.Staging, c.opts.Meta)
	}
	layout, ok := xetMetaResumable(meta, c.it, c.job, c.opts.Commit, c.opts.CommitPinned)
	if !ok || !stagingPayloadSizeOK(c.opts.Staging, c.it.Size) {
		// Proven-reclaimable state that is not matching Xet resume is
		// discarded exactly like the HTTP route's unsupported versions.
		removeStagingArtifactsLocked(c.opts.Staging, c.opts.Meta)
		return false, errXetClaimRetry
	}
	// The persisted layout is the authoritative work contract: its exact
	// units and Done flags are kept, whatever their count. The client delivers
	// an assignment too large for one control line in bounded batches, so no
	// path here merges, drops or rewrites them coarser.
	//
	// Atomically replace the validated predecessor: until the rename installs
	// the complete successor, the old resume authority stays intact.
	take := c.newMeta()
	take.StartedAt = meta.StartedAt
	take.XetUnits = append([]RangeProgress(nil), layout.units...)
	// A resumed pending flag is never dropped, and the current selection's
	// requirement is added before the driver runs (see xetCheckpointOpts).
	take.ProofPending = meta.ProofPending || c.opts.ProofRequired
	if err := writeStagingMetaFile(c.opts.Meta, &take); err != nil {
		return false, err
	}
	if !claimRecordOurs(c.opts.Meta) {
		return false, errStagingClaimLost
	}
	c.mu.Lock()
	c.layout = layout
	c.startedAt = take.StartedAt
	c.proofPending = take.ProofPending
	c.mu.Unlock()
	return true, nil
}

// newMeta builds this run's typed Xet record identity, ownership proof and
// diagnostics; callers add layout and lifecycle state.
func (c *xetCheckpoint) newMeta() IncompleteMeta {
	meta := newClaimMeta(c.it, c.job, c.opts.Commit, c.opts.CommitPinned)
	meta.Version = xetStagingMetaVersion
	meta.Transport = transportXet
	setStagingCurrentFence(&meta, c.opts.Domain)
	return meta
}

// discardOwned removes a pair this run has claimed, under the gate. It is used
// only when the payload no longer matches the validated claim.
func (c *xetCheckpoint) discardOwned() error {
	lock := &stagingStateLock{path: stagingLockPath(c.opts.Meta)}
	if err := lock.acquire(context.Background(), stagingLockCleanupWait); err != nil {
		return err
	}
	defer lock.release()
	if !claimRecordOwnedLocked(c.opts.Meta) {
		return errStagingClaimLost
	}
	removeStagingArtifactsLocked(c.opts.Staging, c.opts.Meta)
	return nil
}

// flush syncs the payload and persists the current layout.
func (c *xetCheckpoint) flush(ctx context.Context) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.flushLocked(ctx)
}

// flushLocked orders payload durability before the record that claims it.
// The caller holds c.mu.
func (c *xetCheckpoint) flushLocked(ctx context.Context) error {
	if c.out != nil {
		if err := syncStagingPayload(c.out); err != nil {
			return fmt.Errorf("sync Xet staging payload of %s before its checkpoint: %w", c.it.RelativePath, err)
		}
	}
	return c.writeRecordLocked(ctx)
}

// writeRecordLocked atomically replaces the record under the metadata gate and
// rechecks the claim afterwards. The caller holds c.mu and must have synced
// every byte the layout claims: metadata never leads data.
func (c *xetCheckpoint) writeRecordLocked(ctx context.Context) error {
	meta := c.newMeta()
	meta.StartedAt = c.startedAt
	meta.ProofPending = c.proofPending
	meta.XetUnits = append([]RangeProgress(nil), c.layout.units...)
	lock := &stagingStateLock{path: stagingLockPath(c.opts.Meta)}
	if err := lock.acquire(ctx, stagingLockWait); err != nil {
		return err
	}
	defer lock.release()
	if err := writeStagingMetaOwnedLocked(c.opts.Meta, &meta); err != nil {
		return err
	}
	if !claimRecordOurs(c.opts.Meta) {
		return errStagingClaimLost
	}
	return nil
}

// xetMaxAuthRenewals bounds the CAS-session renewals of one Xet transfer.
// Renewal beyond the first also requires a unit committed since the previous
// renewal, so the cap is defense in depth against a peer that keeps failing
// auth while making minimal progress. It is a package variable (not a public
// API) so tests can lower it deterministically.
var xetMaxAuthRenewals = 64

// run asks the driver for exactly the missing units and commits each reported
// unit with the #140 ordering. When the helper classifies an AUTH error and a
// renewal source is configured, the CAS session is renewed and the transfer
// retried for the units still missing; durably committed units are never
// reset. Renewal is bounded: the first auth error may renew once, every later
// one only after at least one more unit was durably committed since the
// previous renewal, and never more than xetMaxAuthRenewals times. A failed
// renewal, an auth error without new durable progress, an exhausted bound or
// an unavailable auth route surfaces its own classified error instead of an
// HTTP fallback. It succeeds only when every assigned unit was reported
// exactly once and durably checkpointed.
//
// A pre-start rejection is a "never started" verdict only while this run sent
// no assignment and committed no unit. Once one did, the pair may hold
// committed units and the caller's HTTP fallback would be wrong, so the last
// classified started-transfer error (the auth error after a renewal) is
// returned instead of errXetPreStart.
func (c *xetCheckpoint) run(ctx context.Context, driver xetTransferDriver, desc xetFileDescriptor) error {
	if driver == nil {
		return errXetDriverUnavailable
	}
	// Samples fence here: once run returns, a late driver heartbeat can never
	// produce an event after the caller's final flush or full-coverage event.
	defer c.progressClose()
	renewals := 0
	committedAtRenewal := int64(-1) // no renewal yet: the first needs no progress
	committedAtStart := c.committed()
	// started records that the transfer is no longer "never started": an
	// earlier attempt returned a classified started-transfer error (so an
	// assignment was sent) or a unit was durably committed by this run.
	// classified is the last such error; after a renewal it is the auth error
	// that justified the renewal.
	started := false
	var classified error
	for {
		err := c.runAttempt(ctx, driver, desc)
		if c.committed() > committedAtStart {
			started = true
		}
		if err != nil && !errors.Is(err, errXetPreStart) {
			started = true
			classified = err
		}
		if errors.Is(err, errXetPreStart) && started {
			// A caller cancellation that coincides with the buffered
			// rejection is the outcome: it never authorizes the HTTP
			// fallback either, and the pair stays for a later resume.
			if cerr := ctx.Err(); cerr != nil {
				return cerr
			}
			if classified != nil {
				return classified
			}
			// A unit was committed without a classified error: keep the
			// rejection's own message, never the pre-start fallback verdict.
			return fmt.Errorf("xet transfer of %s cannot fall back to HTTP after committing units: %v", c.it.RelativePath, err)
		}
		if !isXetAuthError(err) || c.opts.RenewAuth == nil || desc.authRoute == "" {
			return err
		}
		// Cancellation is the caller's outcome, never a reason to fetch a seed.
		if cerr := ctx.Err(); cerr != nil {
			return cerr
		}
		if renewals >= xetMaxAuthRenewals {
			return err
		}
		// A renewed session must be justified by durable progress: the first
		// renewal keeps the single-retry behavior, every later one requires at
		// least one unit committed since the previous renewal.
		committed := c.committed()
		if committedAtRenewal >= 0 && committed <= committedAtRenewal {
			return err
		}
		// A renewed session may only be used for a pair this run still owns.
		if lerr := c.verifyClaimHeld(); lerr != nil {
			return lerr
		}
		seed, ok, rerr := c.opts.RenewAuth(ctx)
		if rerr != nil {
			return rerr
		}
		if !ok {
			return err
		}
		c.opts.Auth = seed
		renewals++
		committedAtRenewal = committed
	}
}

// runAttempt is one driver assignment over the current complement. Renewal is
// decided by run, so one attempt never loops.
func (c *xetCheckpoint) runAttempt(ctx context.Context, driver xetTransferDriver, desc xetFileDescriptor) error {
	c.mu.Lock()
	if c.out == nil {
		c.mu.Unlock()
		return errXetCheckpointClosed
	}
	missing := c.layout.missing()
	if len(missing) > 0 {
		// The previous attempt returned its driver; this attempt accepts
		// reports until its own driver returns.
		c.closed = false
	}
	assigned := make(map[xetUnit]bool, len(missing))
	for _, u := range missing {
		assigned[u] = true
	}
	done := make(map[xetUnit]bool, len(missing))
	durable := c.committedLocked()
	c.mu.Unlock()
	if len(missing) == 0 {
		// A resumed pair may already be complete; the same success gate still
		// applies before this counts as a transfer success.
		return c.finish()
	}
	next := missing[0].length()
	gen := c.progressBeginAttempt(durable, next)

	req := xetTransferRequest{Descriptor: desc, Staging: c.opts.Staging, Size: c.it.Size, Units: missing, Auth: c.opts.Auth}
	if c.opts.OnProgress != nil {
		req.OnProgress = func(bytes int64) { c.progressHeartbeat(gen, bytes) }
	}
	report := func(u xetUnit) error {
		committed, next, err := c.commitUnit(u, assigned, done)
		if err != nil {
			return err
		}
		// Outside c.mu: the observer is a caller callback and must never
		// delay another unit's validation or checkpoint.
		c.progressCommitted(committed, next)
		return nil
	}

	derr := driver.Transfer(ctx, req, report)

	// Fence this attempt's callbacks before the outcome is decided.
	c.progressEndAttempt()

	c.mu.Lock()
	c.closed = true
	covered := len(done) == len(assigned)
	if covered {
		for u := range assigned {
			if !done[u] {
				covered = false
				break
			}
		}
	}
	c.mu.Unlock()

	if derr != nil {
		return derr
	}
	if !covered {
		return fmt.Errorf("%w: %d of %d assigned units were checkpointed", errXetCoverageIncomplete, len(done), len(assigned))
	}
	// Exact coverage alone is not transfer success: the payload must have the
	// expected size and the claim must still be ours with no other active
	// record writer.
	return c.finish()
}

// commitUnit validates one driver report and commits it with the #140
// ordering: payload sync, in-memory layout, durable record replacement, claim
// recheck. It returns the cumulative durable committed bytes and the length of
// the first still-missing unit only after the record accepted the unit; a
// failed checkpoint rolls the live layout back.
func (c *xetCheckpoint) commitUnit(u xetUnit, assigned, done map[xetUnit]bool) (committed, next int64, err error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed || c.out == nil {
		return 0, 0, fmt.Errorf("%w: unit %d-%d reported after the driver returned", errXetUnitReport, u.Start, u.End)
	}
	if !u.validWithin(c.it.Size) || !assigned[u] {
		return 0, 0, fmt.Errorf("%w: unit %d-%d is not one of the assigned missing units", errXetUnitReport, u.Start, u.End)
	}
	if done[u] {
		return 0, 0, fmt.Errorf("%w: unit %d-%d was reported twice", errXetUnitReport, u.Start, u.End)
	}
	idx := c.layout.index(u)
	if idx < 0 {
		return 0, 0, fmt.Errorf("%w: unit %d-%d is absent from the layout", errXetUnitReport, u.Start, u.End)
	}
	if err := syncStagingPayload(c.out); err != nil {
		return 0, 0, fmt.Errorf("sync Xet staging payload of %s before committing unit %d-%d: %w", c.it.RelativePath, u.Start, u.End, err)
	}
	c.layout.units[idx].Done = true
	c.layout.units[idx].Committed = u.length()
	// Persist the checkpoint even after cancellation: the next run must
	// resume the unit this run already wrote. The gate wait is bounded and
	// independent of the transfer context.
	if err := c.writeRecordLocked(context.Background()); err != nil {
		// The record did not durably accept the unit: keep the live layout
		// honest so a later check cannot treat it as claimed.
		c.layout.units[idx].Done = false
		c.layout.units[idx].Committed = 0
		return 0, 0, err
	}
	done[u] = true
	for _, v := range c.layout.units {
		if !v.Done {
			next = v.End - v.Start + 1
			break
		}
	}
	return c.committedLocked(), next, nil
}

// committed returns the layout's current durable coverage. It is the progress
// baseline of the renewal guard.
func (c *xetCheckpoint) committed() int64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.committedLocked()
}

// committedLocked is the layout's durable coverage: Done units carry their
// whole length and an undone unit carries no trusted prefix. The caller holds
// c.mu.
func (c *xetCheckpoint) committedLocked() int64 {
	var committed int64
	for _, u := range c.layout.units {
		committed += u.Committed
	}
	return committed
}

// progressBeginAttempt starts the observability samples of one driver attempt.
// The heartbeat maximum of the previous attempt is folded into the
// reconstructed total so ReadBytes never resets across a renewed attempt, and
// the durable baseline of this attempt keeps the in-unit derivation meaningful
// on a resumed file. It returns the generation that fences this attempt's
// callbacks.
func (c *xetCheckpoint) progressBeginAttempt(durable, next int64) uint64 {
	c.progressMu.Lock()
	defer c.progressMu.Unlock()
	if durable > c.progressDurable {
		c.progressDurable = durable
	}
	c.progressNext = next
	c.progressBase += c.progressSeen
	c.progressSeen = 0
	c.progressAttemptAt = c.progressDurable
	c.progressGen++
	return c.progressGen
}

// progressEndAttempt fences the callbacks of the attempt that just returned:
// a late heartbeat of it can never become an event after the attempt's own
// reports.
func (c *xetCheckpoint) progressEndAttempt() {
	c.progressMu.Lock()
	c.progressGen++
	c.progressMu.Unlock()
}

// progressHeartbeat folds one accepted helper heartbeat of attempt gen into the
// samples. It is advisory only: it never touches the layout, the record or a
// checkpoint, and a heartbeat of a returned attempt or a cancelled run is
// dropped.
func (c *xetCheckpoint) progressHeartbeat(gen uint64, bytes int64) {
	c.progressMu.Lock()
	defer c.progressMu.Unlock()
	if c.progressClosed || gen != c.progressGen {
		return
	}
	if c.ctx != nil && c.ctx.Err() != nil {
		return
	}
	if bytes > c.progressSeen {
		c.progressSeen = bytes
	}
	c.emitProgressLocked()
}

// progressCommitted folds one durable unit commit into the samples.
func (c *xetCheckpoint) progressCommitted(committed, next int64) {
	c.progressMu.Lock()
	defer c.progressMu.Unlock()
	if c.progressClosed {
		return
	}
	c.progressDurable = committed
	c.progressNext = next
	c.emitProgressLocked()
}

// progressClose stops every later sample: after the run returned, only the
// caller's final flush or full-coverage event may be emitted.
func (c *xetCheckpoint) progressClose() {
	c.progressMu.Lock()
	c.progressClosed = true
	c.progressMu.Unlock()
}

// emitProgressLocked composes and reports one monotonic sample. Downloaded is
// durable coverage plus at most the active unit's heartbeat-reported bytes
// (never above the expected size); ReadBytes is the cumulative reconstructed
// activity of the run. The caller holds progressMu.
func (c *xetCheckpoint) emitProgressLocked() {
	if c.opts.OnProgress == nil {
		return
	}
	inUnit := c.progressSeen - (c.progressDurable - c.progressAttemptAt)
	if inUnit < 0 {
		inUnit = 0
	}
	if c.progressNext > 0 && inUnit > c.progressNext {
		inUnit = c.progressNext
	}
	downloaded := c.progressDurable + inUnit
	if downloaded > c.it.Size {
		downloaded = c.it.Size
	}
	if downloaded < c.progressDownloaded {
		downloaded = c.progressDownloaded
	}
	c.progressDownloaded = downloaded
	read := c.progressBase + c.progressSeen
	if read < c.progressRead {
		read = c.progressRead
	}
	c.progressRead = read
	c.opts.OnProgress(downloaded, read)
}

// finish requires exact live coverage, the expected payload size, the still-held
// domain and no other active record writer. Publication and content
// verification stay in the caller path.
func (c *xetCheckpoint) finish() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.verifyCompleteLocked()
}

// verifyCompleteLocked is the transfer-success gate. The caller holds c.mu.
func (c *xetCheckpoint) verifyCompleteLocked() error {
	if !c.layout.complete() {
		return fmt.Errorf("%w: the durable unit layout still has missing units", errXetCoverageIncomplete)
	}
	if err := checkStagingPayloadSize(c.opts.Staging, c.it.Size); err != nil {
		return err
	}
	return c.verifyClaimHeld()
}

// verifyClaimHeld requires the preconditions a retry shares with the success
// gate: the destination domain is still held over the pair and the record
// still names this run, with no other local writer mid-transition.
func (c *xetCheckpoint) verifyClaimHeld() error {
	if !c.opts.Domain.lockHeld() || !c.opts.Domain.coversStaging(c.opts.Staging) {
		return errStagingClaimLost
	}
	// Taking the metadata gate proves no other local writer is mid-transition;
	// the record check proves it still names this run.
	lock := &stagingStateLock{path: stagingLockPath(c.opts.Meta)}
	if err := lock.acquire(context.Background(), stagingLockWait); err != nil {
		return err
	}
	defer lock.release()
	if !claimRecordOwnedLocked(c.opts.Meta) {
		return errStagingClaimLost
	}
	return nil
}

// close releases the payload handle; it does not remove the pair.
func (c *xetCheckpoint) close() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.closed = true
	if c.out == nil {
		return nil
	}
	err := c.out.Close()
	c.out = nil
	return err
}

// applyCancelCleanup mirrors the HTTP route's explicit-cancel rule: when the
// checkpoint context is done, an internal abort or a disabled cleanup policy
// preserves the pair, while an explicit cancellation with cleanup enabled
// closes the payload and removes the owned Xet pair under the metadata gate.
// Foreign or unproven records are never removed.
func (c *xetCheckpoint) applyCancelCleanup(cfg Settings) {
	if c.ctx == nil || c.ctx.Err() == nil {
		return
	}
	if abortPartAttempt(c.ctx) {
		return
	}
	_ = c.close()
	if cfg.CleanupPartialsOnCancel == nil || !cfg.CleanupPartialsOnCancel() {
		return
	}
	removeXetStagingIfOwned(c.opts.Staging, c.opts.Meta, c.opts.Domain)
	// The removed staging may leave its directory chain completely empty;
	// the chain is pruned when the destination scope is released.
	c.opts.Domain.scheduleEmptyChainPrune(c.opts.Staging, cfg)
}

// requiresPrePublicationProof applies the shared known-digest rule to the Xet
// pair: sha256/etag, an unpinned identity, or a ProofPending record require one
// full-file proof before publication. Verify="none" explicitly opts out. The
// Xet file identity is never a substitute for the SHA-256.
func (c *xetCheckpoint) requiresPrePublicationProof(cfg Settings) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return requiresKnownDigestProof(c.it, cfg, c.opts.CommitPinned, c.proofPending)
}

// setProofPending durably marks the record before a known-digest proof starts,
// so a crash mid-proof cannot publish unproven all-Done units on a later run.
func (c *xetCheckpoint) setProofPending(ctx context.Context) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.proofPending {
		return nil
	}
	c.proofPending = true
	if err := c.flushLocked(ctx); err != nil {
		c.proofPending = false
		return err
	}
	return nil
}

// clearProofPending durably records a successful known-digest proof before the
// publication placement. A failed flush restores the in-memory flag and fails
// finalization instead of publishing.
func (c *xetCheckpoint) clearProofPending(ctx context.Context) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.proofPending {
		return nil
	}
	c.proofPending = false
	if err := c.flushLocked(ctx); err != nil {
		c.proofPending = true
		return fmt.Errorf("record successful known-digest proof for %s: %w", c.it.RelativePath, err)
	}
	return nil
}

// xetPublishedRecordRemove is replaceable in tests to exercise the crash
// window between payload publication and typed-record removal.
var xetPublishedRecordRemove = os.Remove

// removeRecordAfterPublication removes the typed record of a pair whose
// payload was already placed at its final path. It runs under the same claim
// that published: the metadata gate is held and the record must still be this
// run's. A removal failure leaves the published payload in place for a later
// run to reuse.
func (c *xetCheckpoint) removeRecordAfterPublication() error {
	lock := &stagingStateLock{path: stagingLockPath(c.opts.Meta)}
	if err := lock.acquire(context.Background(), stagingLockWait); err != nil {
		return err
	}
	defer lock.release()
	if !claimRecordOwnedLocked(c.opts.Meta) {
		return errStagingClaimLost
	}
	tmp := c.opts.Meta + stagingRecordTempSuffix
	if err := xetPublishedRecordRemove(tmp); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("remove staged Xet record temp %s: %w", tmp, err)
	}
	if err := xetPublishedRecordRemove(c.opts.Meta); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("remove Xet record %s: %w", c.opts.Meta, err)
	}
	// The published payload is a hard link (or was renamed); remove any
	// remnant without failing the already-published item.
	if err := os.Remove(c.opts.Staging); err != nil && !errors.Is(err, os.ErrNotExist) {
		downloadLog.Warn("could not remove the published Xet staging payload", "path", c.opts.Staging, "error", err)
	}
	return nil
}

// xetMetaResumable checks the Xet record version, discriminator, shared pinned
// identity, digest consistency and unit layout before authorizing resume.
func xetMetaResumable(meta IncompleteMeta, it PlanItem, job Job, commit string, commitPinned bool) (xetLayout, bool) {
	if !isXetStagingMeta(&meta) || meta.Version != xetStagingMetaVersion || meta.Size <= 0 {
		return xetLayout{}, false
	}
	if !meta.identity().matches(resumeIdentity{
		Repo:   job.Repo,
		Commit: commit,
		Path:   it.RelativePath,
		Size:   it.Size,
		Pinned: commitPinned,
	}) {
		return xetLayout{}, false
	}
	// Digest identity must be present on both sides or neither, and equal when present.
	if (meta.SHA256 == "") != (it.SHA256 == "") {
		return xetLayout{}, false
	}
	if meta.SHA256 != "" && !strings.EqualFold(meta.SHA256, it.SHA256) {
		return xetLayout{}, false
	}
	return newXetLayout(meta.XetUnits, meta.Size)
}

// xetStagingRecordPresent reports whether metaPath holds a Xet-typed record.
// It establishes no ownership: routing uses it only to keep the HTTP route off
// that staging pair, and the claim re-checks under the held domain.
func xetStagingRecordPresent(metaPath string) bool {
	meta, err := readStagingMeta(metaPath)
	return err == nil && isXetStagingMeta(meta)
}
