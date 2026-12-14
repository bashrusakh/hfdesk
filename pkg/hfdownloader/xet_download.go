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
)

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
	// HTTPClient is the Hub client used to re-fetch the CAS session after the
	// helper classified an auth error. It carries no Xet value; the seed
	// request is bounded and never logged.
	HTTPClient *http.Client
}

// downloadXet runs one Xet transfer through the typed checkpoint and publishes
// the result. Exact durable coverage, the expected payload size, the still-held
// claim and the absence of another active writer are established by the
// checkpoint; the required known-digest proof is established here before any
// placement. A transfer failure or cancellation preserves the pair for resume
// and returns the real error. The bool reports a completed known-digest proof.
func downloadXet(ctx context.Context, cfg Settings, job Job, it PlanItem, opts xetDownloadOpts, emit func(ProgressEvent)) (contentVerified bool, err error) {
	emit(ProgressEvent{Event: "file_preparing", Path: it.RelativePath, Message: "preparing Xet staging file"})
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
		// One renewal per transfer: the same bounded, no-redirect seed
		// request the selection used, with the same Hub token. It keeps the
		// token in Go; the helper only ever receives the resulting CAS seed.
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

	if err := ck.run(ctx, cfg.xet.driver, opts.Descriptor); err != nil {
		// An explicit cancel follows the caller's cleanup policy; an internal
		// abort or a pause preserves the pair. The checkpoint is closed before
		// removal so the payload can be unlinked.
		ck.applyCancelCleanup(cfg)
		return false, err
	}
	emit(ProgressEvent{Event: "file_progress", Path: it.RelativePath, Downloaded: it.Size, Total: it.Size})

	// The transfer finished; the known-digest proof and placement are local
	// finalization and may be long I/O. Emit the documented finalizing phase
	// exactly once, before the proof, and never again after publication.
	emit(ProgressEvent{Event: "file_finalizing", Path: it.RelativePath, Message: "verifying"})

	// Xet completion is not permission to publish. The same proof the HTTP
	// routes require still runs here, over the Xet staging payload, and the
	// durable ProofPending gate covers a crash before it succeeds.
	if ck.requiresPrePublicationProof(cfg) {
		if err := ck.setProofPending(ctx); err != nil {
			return false, err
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
			return false, err
		}
		contentVerified = true
	}

	if err := closeCheckpoint(); err != nil {
		return contentVerified, fmt.Errorf("close the Xet staging payload of %s before publication: %w", it.RelativePath, err)
	}
	// A cancellation before placement preserves the pair for resume; completed
	// bytes are never published under a cancelled item.
	if err := ctx.Err(); err != nil {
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
