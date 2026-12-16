// Copyright 2026
// SPDX-License-Identifier: Apache-2.0

package hfdownloader

// Xet at the Download boundary: the injected driver fills the typed staging
// pair through the checkpoint engine, and this file hands the completed
// payload to the same Go publication owners the HTTP routes use. The driver
// never sees final paths, cache links or the record; no model payload crosses
// the helper boundary and no second reconstructed copy is made.

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"
)

// xetProgressInterval bounds the rate of Xet file_progress events: the first
// sample is reported immediately, later ones at most once per interval with the
// latest values. A layout of tiny units or a fast heartbeat stream therefore
// cannot flood the job's progress channel, and a coalesced event is never
// stale: every field only ever moves forward.
const xetProgressInterval = 200 * time.Millisecond

// xetProgressSample is one coalesced progress observation. readAt is the
// instant the newest reconstructed bytes were reported, so it stays zero until
// the helper sends a heartbeat.
type xetProgressSample struct {
	downloaded int64
	readBytes  int64
	readAt     time.Time
}

// xetProgressEmitter turns Xet progress samples into rate-bounded
// file_progress events. Downloaded comes from durable whole-unit coverage plus
// the helper's heartbeat-reported bytes of the active unit, and ReadBytes from
// the reconstructed byte activity of the run; neither is Go-side network
// traffic, and the server's existing speed/ETA derivation is the only consumer
// that may interpret ReadBytes as a rate. Values stay monotonic even when
// samples arrive from several goroutines, because every field is merged with
// its previous maximum.
type xetProgressEmitter struct {
	emit     func(ProgressEvent)
	path     string
	total    int64
	interval time.Duration
	now      func() time.Time

	mu             sync.Mutex
	lastDownloaded int64
	lastReadBytes  int64
	lastReadAt     time.Time
	lastAt         time.Time
	pending        xetProgressSample
	hasPending     bool
}

func newXetProgressEmitter(path string, total int64, emit func(ProgressEvent)) *xetProgressEmitter {
	return &xetProgressEmitter{emit: emit, path: path, total: total, interval: xetProgressInterval, now: time.Now}
}

// sample records one observability observation and emits it when the rate
// bound allows; otherwise the latest values stay pending. Downloaded is capped
// at Total and never moves back; ReadBytes never moves back and a genuinely
// new value stamps LastReadAt.
func (p *xetProgressEmitter) sample(downloaded, readBytes int64) {
	p.mu.Lock()
	if !p.noteLocked(downloaded, readBytes) {
		p.mu.Unlock()
		return
	}
	now := p.now()
	if !p.lastAt.IsZero() && now.Sub(p.lastAt) < p.interval {
		p.mu.Unlock()
		return
	}
	ev := p.takeLocked(now)
	p.mu.Unlock()
	p.emit(ev)
}

// committed records one durably checkpointed cumulative value with no new read
// activity; it is the durable-only form of sample.
func (p *xetProgressEmitter) committed(committed int64) {
	p.mu.Lock()
	readBytes := p.lastReadBytes
	p.mu.Unlock()
	p.sample(committed, readBytes)
}

// noteLocked merges one observation into the pending maximum and reports
// whether it advanced anything. The caller holds p.mu.
func (p *xetProgressEmitter) noteLocked(downloaded, readBytes int64) bool {
	if downloaded > p.total {
		downloaded = p.total
	}
	if downloaded < p.lastDownloaded {
		downloaded = p.lastDownloaded
	}
	if p.hasPending && downloaded < p.pending.downloaded {
		downloaded = p.pending.downloaded
	}

	// ReadBytes is reconstructed byte activity: it never moves back and is
	// never reset. The instant belongs to the newest value: a genuinely new
	// count is now, a coalesced older one keeps the instant it was reported.
	readAt := p.lastReadAt
	if p.hasPending && p.pending.readAt.After(readAt) {
		readAt = p.pending.readAt
	}
	if readBytes > p.lastReadBytes {
		readAt = p.now()
	}
	if p.hasPending && p.pending.readBytes > readBytes {
		readBytes = p.pending.readBytes
	}
	if readBytes < p.lastReadBytes {
		readBytes = p.lastReadBytes
	}

	if downloaded == p.lastDownloaded && readBytes == p.lastReadBytes {
		return false
	}
	p.pending = xetProgressSample{downloaded: downloaded, readBytes: readBytes, readAt: readAt}
	p.hasPending = true
	return true
}

// takeLocked converts the pending sample into an event and advances the
// emitted maxima. The caller holds p.mu and has a pending sample.
func (p *xetProgressEmitter) takeLocked(now time.Time) ProgressEvent {
	s := p.pending
	p.pending, p.hasPending = xetProgressSample{}, false
	p.lastDownloaded = s.downloaded
	p.lastReadBytes = s.readBytes
	if s.readAt.After(p.lastReadAt) {
		p.lastReadAt = s.readAt
	}
	p.lastAt = now
	return p.event(s)
}

// flush emits the latest coalesced value, if it is newer than the last event.
// A failed run still reports its durable coverage accurately.
func (p *xetProgressEmitter) flush() {
	p.mu.Lock()
	if !p.hasPending {
		p.mu.Unlock()
		return
	}
	ev := p.takeLocked(p.now())
	p.mu.Unlock()
	p.emit(ev)
}

// finish emits the full-coverage event that precedes a success report. It is
// only called after the checkpoint established exact durable coverage, so
// Downloaded is exactly Total.
func (p *xetProgressEmitter) finish() {
	p.mu.Lock()
	p.pending, p.hasPending = xetProgressSample{}, false
	p.lastDownloaded = p.total
	p.lastAt = p.now()
	ev := p.event(xetProgressSample{downloaded: p.total, readBytes: p.lastReadBytes, readAt: p.lastReadAt})
	p.mu.Unlock()
	p.emit(ev)
}

func (p *xetProgressEmitter) event(s xetProgressSample) ProgressEvent {
	return ProgressEvent{
		Event:      "file_progress",
		Path:       p.path,
		Downloaded: s.downloaded,
		Total:      p.total,
		ReadBytes:  s.readBytes,
		LastReadAt: s.readAt,
	}
}

// xetDownloadOpts is one assigned Xet transfer at the Download boundary.
type xetDownloadOpts struct {
	// Staging is the assigned .incomplete payload; Publish is where the
	// completed bytes belong: the content-addressed blob for a cache item, the
	// flat destination (a branch variant's staging path included) otherwise.
	Staging string
	Publish string
	// CacheBlob selects the blob no-replace publication; the caller's existing
	// post-transfer link branch then runs for the published blob.
	CacheBlob    bool
	Commit       string
	CommitPinned bool
	Domain       *blobDomain
	Descriptor   xetFileDescriptor
	// Auth is this file's CAS session from its auth route. It travels only to
	// the helper's start_transfer message.
	Auth xetAuthDescriptor
	// Driver reconstructs the assigned units into the staging payload. The
	// caller resolved it for this item; nil is a wiring error reported as
	// unavailable, never an HTTP fallback.
	Driver xetTransferDriver
	// HTTPClient is the Hub client used to re-fetch the CAS session after the
	// helper classified an auth error. It carries no Xet value; the seed
	// request is bounded and never logged.
	HTTPClient *http.Client
}

// xetPrePublishHook lets tests cancel in the window after the staging payload
// is closed and before the pre-publication check. Production leaves it nil.
var xetPrePublishHook func()

// downloadXet runs one Xet transfer through the typed checkpoint and publishes
// the result. Exact durable coverage, the expected payload size, the still-held
// claim and the absence of another active writer are established by the
// checkpoint; the required known-digest proof is established here before any
// placement. A transfer failure or cancellation preserves the pair for resume
// and returns the real error. The bool reports a completed known-digest proof.
func downloadXet(ctx context.Context, cfg Settings, job Job, it PlanItem, opts xetDownloadOpts, emit func(ProgressEvent)) (contentVerified bool, err error) {
	emit(ProgressEvent{Event: "file_preparing", Path: it.RelativePath, Message: "preparing Xet staging file"})
	// Progress is observability, never proof: Downloaded combines durable
	// whole-unit coverage with at most the helper's heartbeat-reported bytes
	// of the active unit, and ReadBytes carries reconstructed byte activity
	// (not network traffic) for the server's existing speed derivation. A unit
	// the driver wrote without a committed record never raises durable
	// coverage.
	progress := newXetProgressEmitter(it.RelativePath, it.Size, emit)
	ck, err := openXetCheckpoint(ctx, it, job, xetCheckpointOpts{
		Staging:      opts.Staging,
		Meta:         opts.Staging + ".meta",
		Commit:       opts.Commit,
		CommitPinned: opts.CommitPinned,
		// The current selection's proof requirement is persisted by the claim
		// before the driver runs; a resumed pending flag is kept on top.
		ProofRequired: requiresKnownDigestProof(it, cfg, opts.CommitPinned, false),
		Concurrency:   cfg.Concurrency,
		Domain:        opts.Domain,
		Auth:          opts.Auth,
		OnProgress:    progress.sample,
		// Bounded renewals per transfer: the same no-redirect seed request the
		// selection used, with the same Hub token. It keeps the token in Go;
		// the helper only ever receives the resulting CAS seed. The checkpoint
		// decides when another renewal is justified (durable progress since
		// the previous one) and caps how many may happen (xet_resume.go).
		RenewAuth: func(ctx context.Context) (xetAuthDescriptor, bool, error) {
			return fetchXetAuthSeed(ctx, opts.HTTPClient, cfg.Token, &opts.Descriptor)
		},
	})
	if err != nil {
		return false, err
	}
	open := true
	closeCheckpoint := func() error {
		if !open {
			return nil
		}
		open = false
		return ck.close()
	}
	defer func() { _ = closeCheckpoint() }()

	if err := ck.run(ctx, opts.Driver, opts.Descriptor); err != nil {
		// Report the last durable coverage even when the run fails, then let
		// the cancel policy decide the pair's fate.
		progress.flush()
		// An explicit cancel follows the caller's cleanup policy; an internal
		// abort or a pause preserves the pair. The checkpoint is closed before
		// removal so the payload can be unlinked.
		ck.applyCancelCleanup(cfg)
		return false, err
	}
	// The transfer succeeded, so the durable layout covers the payload: the
	// last progress event before finalizing carries full coverage.
	progress.finish()

	// The transfer finished; the known-digest proof and placement are local
	// finalization and may be long I/O. Emit the documented finalizing phase
	// exactly once, before the proof, and never again after publication.
	emit(ProgressEvent{Event: "file_finalizing", Path: it.RelativePath, Message: "verifying"})

	// cancelCleanup follows the explicit-cancel policy when a finalization step
	// returns because the context is done, exactly as the transfer and proof
	// phases do: an owned pair is removed under its claim, while a disabled
	// policy, an internal abort, a pause or a foreign record preserves it. A
	// non-cancellation error with a live context leaves the pair untouched.
	cancelCleanup := func(err error) error {
		if ctx.Err() != nil {
			ck.applyCancelCleanup(cfg)
		}
		return err
	}

	// Xet completion is not permission to publish. The same proof the HTTP
	// routes require still runs here, over the Xet staging payload, and the
	// durable ProofPending gate covers a crash before it succeeds.
	if ck.requiresPrePublicationProof(cfg) {
		if err := ck.setProofPending(ctx); err != nil {
			return false, cancelCleanup(err)
		}
		sum, herr := computeSHA256Ctx(ctx, opts.Staging)
		if herr != nil {
			// A cancellation during the proof applies the same policy as
			// during the transfer; a real I/O error preserves the pair.
			ck.applyCancelCleanup(cfg)
			if cerr := ctx.Err(); cerr != nil {
				return false, cerr
			}
			return false, fmt.Errorf("sha256 verify: %w", herr)
		}
		if !strings.EqualFold(sum, it.SHA256) {
			_ = closeCheckpoint()
			if derr := ck.discardOwned(); derr != nil {
				downloadLog.Warn("Xet staging data survived a known-digest mismatch; its durable ProofPending flag forces the next run to re-prove or discard it",
					"path", it.RelativePath, "error", derr)
			}
			return false, fmt.Errorf("sha256 verify failed: %s: expected %s got %s", it.RelativePath, it.SHA256, sum)
		}
		if err := ck.clearProofPending(ctx); err != nil {
			return contentVerified, cancelCleanup(err)
		}
		contentVerified = true
	}

	if err := closeCheckpoint(); err != nil {
		return contentVerified, fmt.Errorf("close the Xet staging payload of %s before publication: %w", it.RelativePath, err)
	}
	if xetPrePublishHook != nil {
		xetPrePublishHook()
	}
	// A cancellation before placement never publishes completed bytes. It
	// follows the same explicit-cancel policy as any other cancelled stage;
	// an internal abort or a pause preserves the pair for resume.
	if err := ctx.Err(); err != nil {
		ck.applyCancelCleanup(cfg)
		return contentVerified, err
	}

	if opts.CacheBlob {
		switch perr := blobPublishPlace(opts.Staging, opts.Publish, opts.Domain); {
		case perr == nil:
		case errors.Is(perr, errBlobTargetExists):
			// The content-addressed target is completion proof. Drop our owned
			// record and let the caller take the existing-blob path.
			if rerr := ck.removeRecordAfterPublication(); rerr != nil {
				return contentVerified, fmt.Errorf("remove the Xet record of %s after an existing blob won: %w", it.RelativePath, rerr)
			}
			return contentVerified, errBlobAlreadyComplete
		default:
			return contentVerified, fmt.Errorf("publish %s: %w", opts.Publish, perr)
		}
	} else if rerr := os.Rename(opts.Staging, opts.Publish); rerr != nil {
		return contentVerified, rerr
	}

	if err := ck.removeRecordAfterPublication(); err != nil {
		return contentVerified, fmt.Errorf("remove the Xet record of %s after publication: %w", it.RelativePath, err)
	}
	return contentVerified, nil
}
