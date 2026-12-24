// Copyright 2025
// SPDX-License-Identifier: Apache-2.0

package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"time"

	"github.com/bashrusakh/hfdesk/internal/runtimepaths"
	"github.com/bashrusakh/hfdesk/pkg/hfdownloader"
	"github.com/bashrusakh/hfdesk/pkg/smartdl"
)

// Version is the application version reported by the API and shown in the web
// UI. main() sets it from the build-time version, so bumping VERSION and
// rebuilding updates the UI automatically — no hardcoded numbers to edit.
var Version = "dev"

// Apply staging exclusion only inside blobs/.
var isBlobStagingArtifactName = func(name string) bool {
	return hfdownloader.IsStagingArtifactName(name)
}

// effectiveEndpointURL returns the configured Hugging Face endpoint in the
// normalized form exposed to clients: the public Hub when no custom endpoint is
// configured, without a trailing slash, and preserving any path prefix (for
// example a mirror served under /hf). Keeping this server-side lets surfaces
// that cannot wait for /api/settings (such as the startup health fetch) use the
// real configured endpoint instead of guessing huggingface.co.
func effectiveEndpointURL(endpoint string) string {
	endpoint = strings.TrimRight(strings.TrimSpace(endpoint), "/")
	if endpoint == "" {
		return "https://huggingface.co"
	}
	return endpoint
}

// handleHealth returns server health status.
func (s *Server) handleHealth(w http.ResponseWriter, r *http.Request) {
	cfg := s.snapshotConfig()
	writeJSON(w, http.StatusOK, map[string]any{
		"status":   "ok",
		"version":  Version,
		"time":     time.Now().UTC().Format(time.RFC3339),
		"endpoint": effectiveEndpointURL(cfg.Endpoint),
	})
}

// validateShardRangesRequest is the request-shape boundary for shard-range
// selections, mirroring validateBranchVariantRequest: one check shared by
// the download and plan endpoints so a dry run cannot accept a request the
// real download rejects, and a malformed range fails with a named 400 before
// any Hub contact. An absent (exactly empty) field is skipped; any other
// value must parse and must come with a non-empty filter selection, since
// ranges only narrow a selection.
func validateShardRangesRequest(req DownloadRequest) error {
	if req.ShardRanges == "" {
		return nil
	}
	return hfdownloader.ValidateShardRanges(req.ShardRanges, req.Filters)
}

// validateAppendFilterSubdirRequest is the real-download request-boundary
// gate for appendFilterSubdir. The path-shape rule has one owner,
// hfdownloader.ValidateAppendFilterSubdirFilters (the same check validate()
// enforces inside the download), and this boundary calls it so a path-shaped
// filter + flag request fails closed with the same
// ErrAppendFilterSubdirPathFilter family the plan and dry-run surfaces
// answer with through PlanRepo — before CreateJob admits a job and before
// any Hub contact, instead of the job dying inside runJob's validate at run
// time. Without the flag, path-shaped filters stay valid.
func validateAppendFilterSubdirRequest(req DownloadRequest) error {
	if !req.AppendFilterSubdir {
		return nil
	}
	return hfdownloader.ValidateAppendFilterSubdirFilters(req.Filters)
}

// writeAdmissionConflict answers a transition that was superseded before its
// state was persisted and reports whether it handled err.
func writeAdmissionConflict(w http.ResponseWriter, err error) bool {
	if !errors.Is(err, errJobAdmissionSuperseded) {
		return false
	}
	writeError(w, http.StatusConflict, "Job changed while the request was processed", err.Error())
	return true
}

// handleStartDownload starts a new download job.
func (s *Server) handleStartDownload(w http.ResponseWriter, r *http.Request) {
	var req DownloadRequest
	if err := readJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "Invalid request body", err.Error())
		return
	}

	if req.Repo == "" {
		writeError(w, http.StatusBadRequest, "Missing required field: repo", "")
		return
	}

	if strings.Contains(req.Repo, ":") && len(req.Filters) == 0 && !req.StrictFiles {
		parts := strings.SplitN(req.Repo, ":", 2)
		req.Repo = parts[0]
		if parts[1] != "" {
			for _, f := range strings.Split(parts[1], ",") {
				f = strings.TrimSpace(f)
				if f != "" {
					req.Filters = append(req.Filters, f)
				}
			}
		}
	} else if strings.Contains(req.Repo, ":") && !req.StrictFiles {
		// Non-strict, colon kept, filters sent explicitly: the shorthand
		// cannot be expanded, so reject it here with the same named pre-Hub
		// 400 class strict mode gives — instead of letting the colon leak
		// into the repo id and fail later at the Hub's repo lookup.
		writeAPIError(w, http.StatusBadRequest, "invalid_file_selection",
			"Invalid file selection",
			"the owner/name:file shorthand cannot be combined with explicit filters — send one or the other")
		return
	}

	if !hfdownloader.IsValidModelName(req.Repo) {
		writeError(w, http.StatusBadRequest, "Invalid repo format", "Expected owner/name")
		return
	}
	if admitStrictSelection(w, &req) {
		return
	}
	if err := validateBranchVariantRequest(req); err != nil {
		writeError(w, http.StatusBadRequest, "Invalid branch variant request", err.Error())
		return
	}
	// Fail closed before the dry-run/plan branch and before CreateJob, so a
	// bad range never reaches the Hub or becomes a queued job.
	if err := validateShardRangesRequest(req); err != nil {
		writeAPIError(w, http.StatusBadRequest, "invalid_shard_ranges",
			"Invalid shard ranges", err.Error())
		return
	}

	if req.DryRun {
		s.handlePlanInternal(w, req)
		return
	}

	// Precedence: every earlier request-boundary gate (repo shape, shorthand,
	// strict, branch variant, shard ranges) answers first; routeKey does not
	// — it resolves inside CreateJob below, after this gate. A real download
	// that is both routeKey-invalid and path-filter+flag-invalid answers
	// invalid_append_filter_subdir here, while plan and dry-run answer
	// "Invalid routeKey" first (the dry-run branch above exits into
	// handlePlanInternal, where validatedRouteKey runs before PlanRepo).
	if err := validateAppendFilterSubdirRequest(req); err != nil {
		writeAPIError(w, http.StatusBadRequest, "invalid_append_filter_subdir",
			"AppendFilterSubdir cannot be combined with path-shaped filters", err.Error())
		return
	}

	job, wasExisting, err := s.jobs.CreateJob(req)
	if err != nil {
		if errors.Is(err, errInvalidDestination) {
			writeError(w, http.StatusBadRequest, "Invalid destination", err.Error())
			return
		}
		if errors.Is(err, errInvalidRouteKey) {
			writeError(w, http.StatusBadRequest, "Invalid routeKey", "routeKey must be one of the configured route keys")
			return
		}
		if errors.Is(err, errSelectionWriterBusy) {
			writeError(w, http.StatusConflict, "Selected GGUF is being deleted", "Retry the download after the selected-file operation finishes")
			return
		}
		if writeAdmissionConflict(w, err) {
			return
		}
		writeError(w, http.StatusInternalServerError, "Failed to create job", err.Error())
		return
	}

	if wasExisting {
		writeJSON(w, http.StatusOK, map[string]any{
			"job":     job,
			"message": "Download already in progress",
		})
	} else {
		writeJSON(w, http.StatusAccepted, job)
	}
}

// handlePlan returns a download plan without starting the download.
func (s *Server) handlePlan(w http.ResponseWriter, r *http.Request) {
	var req DownloadRequest
	if err := readJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "Invalid request body", err.Error())
		return
	}

	req.DryRun = true
	s.handlePlanInternal(w, req)
}

func (s *Server) handlePlanInternal(w http.ResponseWriter, req DownloadRequest) {
	if req.Repo == "" {
		writeError(w, http.StatusBadRequest, "Missing required field: repo", "")
		return
	}

	if strings.Contains(req.Repo, ":") && len(req.Filters) == 0 && !req.StrictFiles {
		parts := strings.SplitN(req.Repo, ":", 2)
		req.Repo = parts[0]
		if parts[1] != "" {
			for _, f := range strings.Split(parts[1], ",") {
				f = strings.TrimSpace(f)
				if f != "" {
					req.Filters = append(req.Filters, f)
				}
			}
		}
	} else if strings.Contains(req.Repo, ":") && !req.StrictFiles {
		// Same unexpandable-shorthand guard as handleStartDownload.
		writeAPIError(w, http.StatusBadRequest, "invalid_file_selection",
			"Invalid file selection",
			"the owner/name:file shorthand cannot be combined with explicit filters — send one or the other")
		return
	}

	// Mirror handleStartDownload's repo format boundary after the shorthand
	// guard (which keeps invalid_file_selection precedence), so a malformed
	// repo id fails closed here: shapes that previously reached the scan no
	// longer surface its 500 error, and strict-corner shapes take this named
	// 400 before strict selection, matching handleStartDownload.
	if !hfdownloader.IsValidModelName(req.Repo) {
		writeError(w, http.StatusBadRequest, "Invalid repo format", "Expected owner/name")
		return
	}

	// The repo gates run before routeKey, matching handleStartDownload: a
	// request failing both answers the repo-side verdict — 400 Invalid repo
	// format for a malformed repo, 400 invalid_file_selection for the
	// unexpandable shorthand (each instead of Invalid routeKey), while a
	// missing repo keeps 400 Missing required field: repo as before.
	if _, err := validatedRouteKey(req); err != nil {
		writeError(w, http.StatusBadRequest, "Invalid routeKey", "routeKey must be one of the configured route keys")
		return
	}

	revision := req.Revision
	if revision == "" {
		revision = "main"
	}
	if admitStrictSelection(w, &req) {
		return
	}
	if err := validateBranchVariantRequest(req); err != nil {
		writeError(w, http.StatusBadRequest, "Invalid branch variant request", err.Error())
		return
	}
	if err := validateShardRangesRequest(req); err != nil {
		writeAPIError(w, http.StatusBadRequest, "invalid_shard_ranges",
			"Invalid shard ranges", err.Error())
		return
	}

	dlJob := hfdownloader.Job{
		Repo:               req.Repo,
		Revision:           revision,
		IsDataset:          req.Dataset,
		Filters:            req.Filters,
		Excludes:           req.Excludes,
		ExactMatch:         req.ExactMatch,
		StrictFiles:        req.StrictFiles,
		AppendFilterSubdir: req.AppendFilterSubdir,
		BranchVariant:      req.BranchVariant,
		ShardRanges:        req.ShardRanges,
	}

	// Take a snapshot of the server config; every read below uses it
	// instead of touching s.config directly to avoid racing a concurrent
	// settings update.
	cfg := s.snapshotConfig()

	// Use server-configured output directory (not from request for security)
	outputDir := cfg.ModelsDir
	if req.Dataset {
		outputDir = cfg.DatasetsDir
	}

	settings := hfdownloader.Settings{
		OutputDir: outputDir,
		Token:     cfg.Token,
		Endpoint:  cfg.Endpoint,
		Proxy:     cfg.Proxy,
	}

	var files []PlanFile
	var totalSize int64

	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	// PlanRepo returns the plan with its repository-relative item paths,
	// plus the plan's bounded notices, which the response carries in its
	// own field.
	plan, err := hfdownloader.PlanRepo(ctx, dlJob, settings)
	if err != nil {
		// A filtered request whose filters matched no file is a client-side
		// selection problem, not a server failure: report it as 400 so callers
		// can distinguish "nothing matched" from a broken scan.
		if errors.Is(err, hfdownloader.ErrNoFilterMatch) {
			writeAPIError(w, http.StatusBadRequest, "no_filter_match",
				"No files match the requested filters", err.Error())
			return
		}
		if errors.Is(err, hfdownloader.ErrAmbiguousSelection) {
			writeAPIError(w, http.StatusBadRequest, "ambiguous_selection",
				"Dataset selection is ambiguous", err.Error())
			return
		}
		if errors.Is(err, hfdownloader.ErrAppendFilterSubdirPathFilter) {
			writeAPIError(w, http.StatusBadRequest, "invalid_append_filter_subdir",
				"AppendFilterSubdir cannot be combined with path-shaped filters", err.Error())
			return
		}
		// Normally rejected at the request boundary above; the mapping keeps
		// the named 400 even if a future caller reaches PlanRepo directly.
		if errors.Is(err, hfdownloader.ErrInvalidShardRanges) {
			writeAPIError(w, http.StatusBadRequest, "invalid_shard_ranges",
				"Invalid shard ranges", err.Error())
			return
		}
		if errors.Is(err, hfdownloader.ErrInvalidFileSelection) {
			writeAPIError(w, http.StatusBadRequest, "invalid_file_selection",
				"Invalid file selection", err.Error())
			return
		}
		if errors.Is(err, hfdownloader.ErrNoFileMatch) {
			writeAPIError(w, http.StatusBadRequest, "no_file_match",
				"Selected files do not exist in the repository", err.Error())
			return
		}
		writeError(w, http.StatusInternalServerError, "Failed to scan repository", err.Error())
		return
	}

	for _, item := range plan.Items {
		files = append(files, PlanFile{
			Path: item.RelativePath,
			Size: item.Size,
			LFS:  item.LFS,
		})
		totalSize += item.Size
	}

	resp := PlanResponse{
		Repo:       req.Repo,
		Revision:   revision,
		Files:      files,
		TotalSize:  totalSize,
		TotalFiles: len(files),
		Notices:    plan.Notices,
	}

	writeJSON(w, http.StatusOK, resp)
}

// admitStrictSelection validates the strict file-selection request shape at
// the HTTP boundary, before any Hub contact, for both the download and plan
// endpoints. It canonicalizes the selection in place (normalization +
// exact-spelling dedup; entries differing only in case are rejected, so one
// spelling reaches job identity, the job snapshot, and the plan) and rejects
// the combinations that contradict exactness: an owner/name:file colon
// shorthand in repo (with or without filters), an empty selection,
// non-canonical paths, case-colliding entries, excludes, a branch variant,
// and appendFilterSubdir — every one surfaced as 400 invalid_file_selection
// with ErrInvalidFileSelection, checked in the same order as hfdownloader's
// validate so both layers name the same offending entry or field. It runs
// before validateBranchVariantRequest so a strict + branchVariant request
// gets the same named error at this layer and the library layer. A
// non-strict request is untouched. Returns true when it wrote the 400
// response.
func admitStrictSelection(w http.ResponseWriter, req *DownloadRequest) bool {
	if !req.StrictFiles {
		return false
	}
	var err error
	switch {
	case strings.Contains(req.Repo, ":"):
		// The owner/name:file shorthand expands into filters only for a
		// non-strict request with an empty filters list, so a strict request
		// whose repo kept the colon came from that shorthand — a client-side
		// shape error whether or not filters were also sent, rejected before
		// any Hub contact instead of failing later on the Hub's repo lookup.
		// (A non-strict colon request with explicit filters cannot expand
		// either; each handler's shorthand guard rejects it the same way.)
		err = fmt.Errorf("%w: the owner/name:file shorthand is not supported with strictFiles — send file paths in filters", hfdownloader.ErrInvalidFileSelection)
	default:
		var normalized []string
		if normalized, err = hfdownloader.ValidateFileSelection(req.Filters); err == nil {
			req.Filters = normalized
			switch {
			case len(req.Excludes) != 0:
				err = fmt.Errorf("%w: strict file selection cannot be combined with excludes", hfdownloader.ErrInvalidFileSelection)
			case req.BranchVariant:
				err = fmt.Errorf("%w: strict file selection cannot be combined with a branch variant", hfdownloader.ErrInvalidFileSelection)
			case req.AppendFilterSubdir:
				err = fmt.Errorf("%w: strict file selection cannot be combined with appendFilterSubdir", hfdownloader.ErrInvalidFileSelection)
			}
		}
	}
	if err != nil {
		writeAPIError(w, http.StatusBadRequest, "invalid_file_selection",
			"Invalid file selection", err.Error())
		return true
	}
	return false
}

// handleListJobs returns all jobs.
func (s *Server) handleListJobs(w http.ResponseWriter, r *http.Request) {
	jobs := s.jobs.ListJobs()
	writeJSON(w, http.StatusOK, map[string]any{
		"jobs":  jobs,
		"count": len(jobs),
	})
}

// handleGetJob returns a specific job.
func (s *Server) handleGetJob(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if id == "" {
		writeError(w, http.StatusBadRequest, "Missing job ID", "")
		return
	}

	job, ok := s.jobs.GetJob(id)
	if !ok {
		writeError(w, http.StatusNotFound, "Job not found", "")
		return
	}

	writeJSON(w, http.StatusOK, job)
}

// handleCancelJob cancels a job.
func (s *Server) handleCancelJob(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if id == "" {
		writeError(w, http.StatusBadRequest, "Missing job ID", "")
		return
	}

	if s.jobs.CancelJob(id) {
		writeJSON(w, http.StatusOK, SuccessResponse{
			Success: true,
			Message: "Job cancelled",
		})
	} else {
		writeError(w, http.StatusNotFound, "Job not found or already completed", "")
	}
}

// handlePauseJob pauses a running job.
func (s *Server) handlePauseJob(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if id == "" {
		writeError(w, http.StatusBadRequest, "Missing job ID", "")
		return
	}

	if s.jobs.PauseJob(id) {
		writeJSON(w, http.StatusOK, SuccessResponse{
			Success: true,
			Message: "Job paused",
		})
	} else {
		writeError(w, http.StatusNotFound, "Job not found or not running", "")
	}
}

// handleResumeJob resumes a paused job.
func (s *Server) handleResumeJob(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if id == "" {
		writeError(w, http.StatusBadRequest, "Missing job ID", "")
		return
	}

	ok, err := s.jobs.ResumeJobResult(id)
	if err != nil {
		if writeAdmissionConflict(w, err) {
			return
		}
		writeError(w, http.StatusInternalServerError, "Failed to resume job", err.Error())
		return
	}
	if ok {
		writeJSON(w, http.StatusOK, SuccessResponse{
			Success: true,
			Message: "Job resumed",
		})
	} else {
		writeError(w, http.StatusNotFound, "Job not found or not paused", "")
	}
}

// handleRetryJob restarts a failed or cancelled job using its original
// parameters, reusing the same job ID.
func (s *Server) handleRetryJob(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if id == "" {
		writeError(w, http.StatusBadRequest, "Missing job ID", "")
		return
	}

	ok, err := s.jobs.RetryJobResult(id)
	if err != nil {
		if writeAdmissionConflict(w, err) {
			return
		}
		writeError(w, http.StatusInternalServerError, "Failed to retry job", err.Error())
		return
	}
	if ok {
		writeJSON(w, http.StatusOK, SuccessResponse{
			Success: true,
			Message: "Job restarted",
		})
	} else {
		writeError(w, http.StatusNotFound, "Job not found or not retryable", "")
	}
}

// handleDismissJob permanently removes a finished job from the list so it
// doesn't reappear on page refresh (github issue #68 secondary ask). Only
// jobs in terminal states (completed, failed, cancelled, paused) can be
// dismissed — active downloads must be cancelled first.
func (s *Server) handleDismissJob(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if id == "" {
		writeError(w, http.StatusBadRequest, "Missing job ID", "")
		return
	}

	switch res, _ := s.jobs.DismissJobResult(id); res {
	case DismissJobOK:
		writeJSON(w, http.StatusOK, SuccessResponse{
			Success: true,
			Message: "Job dismissed",
		})
	case DismissJobStillActive:
		writeError(w, http.StatusConflict, "Cannot dismiss an active job; cancel it first", "")
	default:
		writeError(w, http.StatusNotFound, "Job not found", "")
	}
}

// handleGetSettings returns current settings.
func (s *Server) handleGetSettings(w http.ResponseWriter, r *http.Request) {
	runID := s.RunID()
	cfg, proxyGen := s.snapshotConfigWithProxyGen()

	// Don't expose full token, just indicate if set
	tokenStatus := ""
	if cfg.Token != "" {
		tokenStatus = tokenRedactionPrefix
		if len(cfg.Token) > 4 {
			tokenStatus += cfg.Token[len(cfg.Token)-4:]
		}
	}

	cacheDir := cfg.cacheRoot()

	storageMode := "cache"
	if cfg.LocalDir != "" {
		storageMode = "local"
	}

	resp := SettingsResponse{
		Token:              tokenStatus,
		CacheDir:           cacheDir,
		ConfiguredCacheDir: cfg.CacheDir,
		EffectiveHubDir:    cfg.cache().HubDir(),
		HubDirSource:       cfg.hubDirSource(),
		Concurrency:        cfg.Concurrency,
		MaxActive:          cfg.MaxActive,
		MultipartThreshold: cfg.MultipartThreshold,
		MaxSpeed:           cfg.MaxSpeed,
		Verify:             cfg.Verify,
		Retries:            cfg.Retries,
		StallTimeout:       cfg.StallTimeout,
		Endpoint:           cfg.Endpoint,
		StorageMode:        storageMode,
		LocalDir:           cfg.LocalDir,
		LocalScanDirs:      cfg.LocalScanDirs,
		DownloadRoutes:     cfg.DownloadRoutes,
		AvailableRAMBytes:  cfg.AvailableRAMBytes,
		ConfigFile:         ConfigPath(),
		TargetsFile:        runtimepaths.Current().TargetsFile(),
		ProxyRevision:      fmt.Sprintf("%s:%d", runID, proxyGen),
	}

	// Add proxy settings (without password for security)
	if cfg.Proxy != nil && cfg.Proxy.URL != "" {
		resp.Proxy = &ProxySettingsResponse{
			URL:                proxyURLForSettings(cfg.Proxy.URL),
			Username:           cfg.Proxy.Username,
			NoProxy:            cfg.Proxy.NoProxy,
			NoEnvProxy:         cfg.Proxy.NoEnvProxy,
			InsecureSkipVerify: cfg.Proxy.InsecureSkipVerify,
		}
	}

	writeJSON(w, http.StatusOK, resp)
}

// handleUpdateSettings updates settings and persists them to config file.
// Note: Output directories cannot be changed via API for security.
func (s *Server) handleUpdateSettings(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Token         *string  `json:"token,omitempty"`
		CacheDir      *string  `json:"cacheDir,omitempty"`
		LocalDir      *string  `json:"localDir,omitempty"`
		LocalScanDirs []string `json:"localScanDirs,omitempty"`
		// DownloadRoutes, when present, replaces the route map. Unknown keys
		// outside the closed set (routes.go) are dropped rather than rejected;
		// valid values are paths (trimmed/Cleaned) and an empty/missing map
		// clears all routes.
		DownloadRoutes     *map[string]string `json:"downloadRoutes,omitempty"`
		Concurrency        *int               `json:"connections,omitempty"`
		MaxActive          *int               `json:"maxActive,omitempty"`
		MultipartThreshold *string            `json:"multipartThreshold,omitempty"`
		MaxSpeed           *string            `json:"maxSpeed,omitempty"`
		Verify             *string            `json:"verify,omitempty"`
		Retries            *int               `json:"retries,omitempty"`
		StallTimeout       *string            `json:"stallTimeout,omitempty"`
		Endpoint           *string            `json:"endpoint,omitempty"`
		// AvailableRAMBytes is the RAM budget for the recommended GGUF
		// quantization; an explicit 0 clears the budget.
		AvailableRAMBytes *int64 `json:"availableRamBytes,omitempty"`
		// Proxy settings
		ProxyRevision *string `json:"proxyRevision,omitempty"`
		Proxy         *struct {
			URL                 *string `json:"url,omitempty"`
			Username            *string `json:"username,omitempty"`
			Password            *string `json:"password,omitempty"`
			URLPassword         *string `json:"urlPassword,omitempty"`
			PreserveURLPassword *bool   `json:"preserveURLPassword,omitempty"`
			ResetCredentials    *bool   `json:"resetCredentials,omitempty"`
			NoProxy             *string `json:"noProxy,omitempty"`
			NoEnvProxy          *bool   `json:"noEnvProxy,omitempty"`
			InsecureSkipVerify  *bool   `json:"insecureSkipVerify,omitempty"`
		} `json:"proxy,omitempty"`
		// Note: ModelsDir and DatasetsDir are NOT updatable via API for security
	}

	if err := readJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "Invalid request body", err.Error())
		return
	}

	// Phase 1: validate every field that can fail with 400. No s.config
	// mutations happen here, so a 400 leaves in-memory state consistent with
	// the persisted file.
	var (
		newMultipartThreshold   string
		newMaxSpeed             string
		newStallTimeout         string
		newDownloadRoutes       map[string]string
		invalidProxyURLPassword bool
	)
	if req.MultipartThreshold != nil && *req.MultipartThreshold != "" {
		trimmed := strings.TrimSpace(*req.MultipartThreshold)
		if _, err := hfdownloader.ParseSizeStrict(trimmed); err != nil {
			writeError(w, http.StatusBadRequest, "Invalid multipartThreshold", err.Error())
			return
		}
		newMultipartThreshold = trimmed
	}
	// StallTimeout accepts a duration string; an explicit "0"/"0s" disables
	// the watchdog. Empty is skipped (preserve), matching multipartThreshold.
	if req.StallTimeout != nil && strings.TrimSpace(*req.StallTimeout) != "" {
		trimmed := strings.TrimSpace(*req.StallTimeout)
		d, err := time.ParseDuration(trimmed)
		if err != nil || d < 0 {
			writeError(w, http.StatusBadRequest, "Invalid stallTimeout", "expected a non-negative duration such as \"20s\", \"2m\", or \"0\" to disable")
			return
		}
		newStallTimeout = trimmed
	}
	if req.MaxSpeed != nil {
		trimmed := strings.TrimSpace(*req.MaxSpeed)
		if _, err := hfdownloader.ParseSizeStrict(trimmed); err != nil {
			writeError(w, http.StatusBadRequest, "Invalid maxSpeed", err.Error())
			return
		}
		newMaxSpeed = trimmed
	}
	if req.AvailableRAMBytes != nil && *req.AvailableRAMBytes < 0 {
		writeError(w, http.StatusBadRequest, "Invalid availableRamBytes",
			"expected a non-negative number of bytes; 0 clears the RAM budget")
		return
	}
	if req.DownloadRoutes != nil {
		// Sanitize rather than reject: the UI echoes the loaded map on save, so
		// a legacy/hand-edited key (e.g. a reserved key the server no longer
		// knows) must not fail the whole settings save. Unknown keys are
		// dropped and valid keys are kept; an unknown key can never be stored
		// and its value is never interpreted as a path. An empty result clears
		// the map (nil), matching "empty value clears a key".
		newDownloadRoutes = sanitizeDownloadRoutes(*req.DownloadRoutes)
	}

	// Admit only validated updates, before Phase 2 can mutate live config.
	if !s.beginSettingsOperation() {
		writeError(w, http.StatusServiceUnavailable, "Server is shutting down", "settings cannot be changed during shutdown")
		return
	}
	defer s.settingsOps.Done()

	// Phase 2: build the new config on a local copy under withConfig (which
	// takes the write lock for the whole mutation, so a concurrent read sees
	// either the pre- or post-state, never a torn mix). The lock is released
	// before we touch the job manager or the file, so the critical section
	// stays short. myGen is the generation we just produced; the side
	// effects below drop themselves if a newer commit landed in between.
	runID := s.RunID()
	_, myGen, committed := s.withConfigIf(func(c *Config) bool {
		if req.Proxy != nil && req.ProxyRevision != nil &&
			*req.ProxyRevision != fmt.Sprintf("%s:%d", runID, s.proxyGen) {
			return false
		}
		if req.Token != nil && !isRedactedToken(*req.Token) {
			token := *req.Token
			c.Token = token
			c.tokenWrite = &token
			// A genuinely new explicit set/clear authors a fresh intent
			// identity so an older persister cannot clear it.
			c.tokenWriteGen++
		}
		if req.CacheDir != nil {
			c.CacheDir = strings.TrimSpace(*req.CacheDir)
		}
		if req.LocalDir != nil {
			c.LocalDir = strings.TrimSpace(*req.LocalDir)
		}
		if req.LocalScanDirs != nil {
			c.LocalScanDirs = cleanPathList(req.LocalScanDirs)
		}
		// DownloadRoutes is replaced wholesale (copy-on-write) so the current
		// map is never mutated in place while in-flight jobs read it.
		if req.DownloadRoutes != nil {
			c.DownloadRoutes = newDownloadRoutes
		}
		if req.Concurrency != nil && *req.Concurrency > 0 {
			c.Concurrency = *req.Concurrency
		}
		if req.MaxActive != nil && *req.MaxActive > 0 {
			c.MaxActive = *req.MaxActive
		}
		if newMultipartThreshold != "" {
			c.MultipartThreshold = newMultipartThreshold
		}
		if req.MaxSpeed != nil {
			c.MaxSpeed = newMaxSpeed
		}
		if req.Verify != nil && *req.Verify != "" {
			c.Verify = *req.Verify
		}
		if req.Retries != nil && *req.Retries >= 0 {
			c.Retries = *req.Retries
		}
		if newStallTimeout != "" {
			c.StallTimeout = newStallTimeout
		}
		if req.Endpoint != nil {
			c.Endpoint = *req.Endpoint
		}
		if req.AvailableRAMBytes != nil {
			c.AvailableRAMBytes = *req.AvailableRAMBytes
		}

		// Update proxy settings. Build a fresh ProxyConfig (copy-on-write)
		// rather than mutating the existing struct in place: the current
		// *ProxyConfig pointer is shared with the JobManager's config and
		// any in-flight job runner reading it, so an in-place write would
		// race with them. Replacing the pointer leaves the old struct
		// immutable for existing readers.
		if req.Proxy != nil {
			var newProxy hfdownloader.ProxyConfig
			if c.Proxy != nil && (req.Proxy.ResetCredentials == nil || !*req.Proxy.ResetCredentials) {
				newProxy = *c.Proxy
			}
			if req.Proxy.URL != nil {
				if req.Proxy.PreserveURLPassword != nil && *req.Proxy.PreserveURLPassword {
					newProxy.URL = restoreProxyURLPassword(*req.Proxy.URL, newProxy.URL)
				} else {
					newProxy.URL = *req.Proxy.URL
				}
			}
			if req.Proxy.URLPassword != nil {
				parsedURL, err := url.Parse(newProxy.URL)
				if err != nil || parsedURL.User == nil {
					invalidProxyURLPassword = true
					return false
				}
				newProxy.URL = withProxyURLPassword(newProxy.URL, *req.Proxy.URLPassword)
			}
			if req.Proxy.Username != nil {
				newProxy.Username = *req.Proxy.Username
			}
			if req.Proxy.Password != nil {
				newProxy.Password = *req.Proxy.Password
			}
			if req.Proxy.NoProxy != nil {
				newProxy.NoProxy = *req.Proxy.NoProxy
			}
			if req.Proxy.NoEnvProxy != nil {
				newProxy.NoEnvProxy = *req.Proxy.NoEnvProxy
			}
			if req.Proxy.InsecureSkipVerify != nil {
				newProxy.InsecureSkipVerify = *req.Proxy.InsecureSkipVerify
			}
			if newProxy.URL == "" {
				c.Proxy = nil
			} else {
				c.Proxy = &newProxy
			}
		}
		return true
	})
	if !committed {
		if invalidProxyURLPassword {
			writeError(w, http.StatusBadRequest, "Invalid proxy URL password", "urlPassword requires a proxy URL with userinfo")
			return
		}
		writeError(w, http.StatusConflict, "Proxy settings changed; reload settings before saving", "")
		return
	}

	// Side effects (job-manager update + file persistence) are serialized
	// under persistMu, and the generation is re-checked *after* acquiring it.
	// That ordering guarantees the snapshot sees every earlier commit, so
	// only the writer whose generation is still current persists; an older
	// writer drops its side effects instead of rolling state back.
	s.persistMu.Lock()
	defer s.persistMu.Unlock()

	finalCfg, currentGen := s.snapshotConfigWithGen()
	if currentGen != myGen {
		writeJSON(w, http.StatusOK, SuccessResponse{
			Success: true,
			Message: "Settings updated (a newer update was applied concurrently; this request's job-manager and file persistence were skipped to preserve the latest state)",
		})
		return
	}

	// Also update job manager config. UpdateConfig takes the manager lock and
	// re-runs the scheduler, so a raised max-active starts queued jobs now.
	s.jobs.UpdateConfig(finalCfg)

	if err := s.persistAdmittedSettings(finalCfg, currentGen); err != nil {
		// Log error but don't fail the request - settings are still applied in-memory
		writeJSON(w, http.StatusOK, SuccessResponse{
			Success: true,
			Message: "Settings updated (warning: could not persist to config file)",
		})
		return
	}

	writeJSON(w, http.StatusOK, SuccessResponse{
		Success: true,
		Message: "Settings saved",
	})
}

const proxyPasswordMask = "REDACTED"

// proxyURLForSettings removes URL-embedded credentials from the settings
// response. Invalid URLs with userinfo are handled conservatively: if they
// cannot be parsed, do not return their authority.
func proxyURLForSettings(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		if i := strings.Index(raw, "://"); i >= 0 {
			rest := raw[i+3:]
			if at := strings.LastIndex(rest, "@"); at >= 0 {
				if slash := strings.IndexAny(rest[at+1:], "/?#"); slash >= 0 {
					rest = rest[at+1+slash:]
				} else {
					rest = ""
				}
				return raw[:i+3] + rest
			}
		}
		return ""
	}
	// A scheme-shaped string without an authority (for example
	// "alice:secret@proxy") is parsed as an opaque URL. Proxy settings are
	// consumed as URLs, but this representation cannot distinguish its
	// credential-like prefix from ordinary opaque data; never echo it.
	if u.Opaque != "" && u.User == nil {
		return ""
	}
	if u.User != nil {
		if _, hasPassword := u.User.Password(); hasPassword {
			u.User = url.UserPassword(u.User.Username(), proxyPasswordMask)
		}
	}
	return u.String()
}

// A masked GET value is a display placeholder, not a credential replacement.
// Retaining the stored userinfo keeps normal edits (including host changes)
// from losing URL-embedded authentication.
func restoreProxyURLPassword(incoming, current string) string {
	next, err := url.Parse(incoming)
	if err != nil || next.User == nil {
		return incoming
	}
	password, hasPassword := next.User.Password()
	if !hasPassword || password != proxyPasswordMask {
		return incoming
	}
	old, err := url.Parse(current)
	if err != nil || old.User == nil {
		return incoming
	}
	oldPassword, hadPassword := old.User.Password()
	if !hadPassword {
		return incoming
	}
	next.User = url.UserPassword(next.User.Username(), oldPassword)
	return next.String()
}

func withProxyURLPassword(raw, password string) string {
	u, err := url.Parse(raw)
	if err != nil || u.User == nil {
		return raw
	}
	u.User = url.UserPassword(u.User.Username(), password)
	return u.String()
}

// settingsFileProjection is the shared persisted projection for updates and handover.
func settingsFileProjection(cfg Config) *ConfigFile {
	retries := cfg.Retries
	fileCfg := &ConfigFile{
		CacheDir:           cfg.CacheDir,
		LocalDir:           cfg.LocalDir,
		LocalScanDirs:      cfg.LocalScanDirs,
		Connections:        cfg.Concurrency,
		MaxActive:          cfg.MaxActive,
		MultipartThreshold: cfg.MultipartThreshold,
		MaxSpeed:           cfg.MaxSpeed,
		Verify:             cfg.Verify,
		Retries:            &retries,
		StallTimeout:       cfg.StallTimeout,
		Endpoint:           cfg.Endpoint,
		DownloadRoutes:     cfg.DownloadRoutes,
		AvailableRAMBytes:  cfg.AvailableRAMBytes,
	}
	if cfg.Proxy != nil {
		fileCfg.Proxy = &ProxyConfig{
			URL:                cfg.Proxy.URL,
			Username:           cfg.Proxy.Username,
			Password:           cfg.Proxy.Password,
			NoProxy:            cfg.Proxy.NoProxy,
			NoEnvProxy:         cfg.Proxy.NoEnvProxy,
			InsecureSkipVerify: cfg.Proxy.InsecureSkipVerify,
		}
	}
	return fileCfg
}

func (s *Server) persistSettingsSnapshot(cfg Config) error {
	save := s.saveSettingsConfigFn
	if save == nil {
		save = saveSettingsConfig
	}
	return save(settingsFileProjection(cfg), cfg.tokenWrite)
}

// persistAdmittedSettings records only the result of an actual serialized
// settings write. The caller holds persistMu and has selected the current gen.
func (s *Server) persistAdmittedSettings(cfg Config, gen uint64) error {
	if err := s.persistSettingsSnapshot(cfg); err != nil {
		s.settingsPersistErrGen = gen
		s.settingsPersistErr = err
		return err
	}
	s.settingsPersistedGen = gen
	s.settingsPersistErrGen = 0
	s.settingsPersistErr = nil
	s.consumeTokenWrite(cfg.tokenWriteGen)
	return nil
}

// handleAnalyze analyzes a HuggingFace repository.
func (s *Server) handleAnalyze(w http.ResponseWriter, r *http.Request) {
	repo := r.PathValue("repo")
	if repo == "" {
		writeError(w, http.StatusBadRequest, "Missing repository", "Format: /api/analyze/owner/name")
		return
	}
	if !hfdownloader.IsValidModelName(repo) {
		writeError(w, http.StatusBadRequest, "Invalid repo format", "Expected owner/name")
		return
	}

	query := r.URL.Query()

	// The one explicit namespace selector is type=model|dataset. Values are
	// matched exactly (no trimming or case folding): an unknown or repeated
	// type is rejected instead of silently falling back to auto-detection, so a
	// client always knows which namespace it selected.
	selectedType := ""
	if typeValues, ok := query["type"]; ok {
		if len(typeValues) != 1 || (typeValues[0] != "model" && typeValues[0] != "dataset") {
			writeError(w, http.StatusBadRequest, "Invalid repository type",
				"Expected type=model or type=dataset; omit type for automatic detection")
			return
		}
		selectedType = typeValues[0]
	}

	// type takes precedence over the legacy dataset parameter, but a
	// contradictory pair is rejected rather than silently choosing one.
	// dataset=true is consistent with type=dataset.
	datasetTrue := query.Get("dataset") == "true"
	if selectedType == "model" && datasetTrue {
		writeError(w, http.StatusBadRequest, "Conflicting repository type selection",
			"type=model cannot be combined with dataset=true; choose one repository type")
		return
	}

	revision := query.Get("revision")
	if revision == "" {
		revision = "main"
	}

	// analyzer selects the analysis pipeline for GGUF model analysis. Values
	// are matched exactly like type: an unknown or repeated value is rejected
	// instead of silently falling back to the default. It is accepted on
	// dataset requests too (the UI switch stays visible there) but never
	// changes dataset analysis.
	analyzerVersion := 1
	if analyzerValues, ok := query["analyzer"]; ok {
		if len(analyzerValues) != 1 || (analyzerValues[0] != "1" && analyzerValues[0] != "2") {
			writeError(w, http.StatusBadRequest, "Invalid analyzer",
				"Expected analyzer=1 or analyzer=2; omit analyzer for the default analyzer")
			return
		}
		if analyzerValues[0] == "2" {
			analyzerVersion = 2
		}
	}

	// artifacts opts into Analyzer 2 extra rows; validation always runs.
	var artifacts []string
	if artifactValues, ok := query["artifacts"]; ok {
		valid := len(artifactValues) == 1
		if valid {
			switch artifactValues[0] {
			case "variant":
				artifacts = []string{"variant"}
			case "format":
				artifacts = []string{"format"}
			case "variant,format", "format,variant":
				artifacts = []string{"variant", "format"}
			default:
				valid = false
			}
		}
		if !valid {
			writeError(w, http.StatusBadRequest, "Invalid artifacts",
				"Expected artifacts=variant, artifacts=format, artifacts=variant,format or artifacts=format,variant; omit artifacts for no extra artifact rows")
			return
		}
	}

	cfg := s.snapshotConfig()
	client, err := hfdownloader.BuildHTTPClient(cfg.Proxy)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "Analysis failed", err.Error())
		return
	}
	opts := smartdl.AnalyzerOptions{
		Token:           cfg.Token,
		Endpoint:        cfg.Endpoint,
		HTTPClient:      client,
		AnalyzerVersion: analyzerVersion,
		Artifacts:       artifacts,
	}
	analyzer := smartdl.NewAnalyzer(opts)

	ctx, cancel := context.WithTimeout(r.Context(), 60*time.Second)
	defer cancel()

	var info *smartdl.RepoInfo
	switch {
	case selectedType == "model":
		info, err = analyzer.AnalyzeModelWithRevision(ctx, repo, revision)
	case selectedType == "dataset":
		info, err = analyzer.AnalyzeExplicitWithRevision(ctx, repo, true, revision)
	case datasetTrue:
		// Legacy dataset=true forces the dataset namespace even though every
		// other dataset value (including false and an empty value) still
		// auto-detects.
		info, err = analyzer.AnalyzeExplicitWithRevision(ctx, repo, true, revision)
	default:
		info, err = analyzer.AnalyzeWithRevision(ctx, repo, false, revision)
	}
	if err != nil {
		// Check if both model and dataset exist. AnalyzeWithRevision wraps
		// ErrBothExist with fetch context, so compare with errors.Is.
		if errors.Is(err, smartdl.ErrBothExist) {
			writeJSON(w, http.StatusOK, map[string]any{
				"needsSelection": true,
				"repo":           repo,
				"message":        "This repository exists as both a model and a dataset. Please select which one you want to analyze.",
				"options":        []string{"model", "dataset"},
			})
			return
		}
		// A gated repository is a user-actionable access state, not a server
		// failure: return the repository page and token availability so the UI
		// can guide the user without ever exposing the token.
		var gatedErr *smartdl.GatedRepoError
		if errors.As(err, &gatedErr) {
			details := gatedRepoAccessMessage(gatedErr.HasToken)
			repoType := "model"
			if gatedErr.IsDataset {
				repoType = "dataset"
			}
			hasToken := gatedErr.HasToken
			writeJSON(w, http.StatusForbidden, ErrorResponse{
				OK:      false,
				Error:   "Gated repository",
				Details: details,
				ErrorDetail: &APIErrorDetail{
					Code:    "gated_repo",
					Message: "Gated repository",
					Details: details,
				},
				Gated:     true,
				Repo:      gatedErr.Repo,
				RepoType:  repoType,
				AcceptURL: gatedErr.AcceptURL(),
				HasToken:  &hasToken,
			})
			return
		}
		writeError(w, http.StatusInternalServerError, "Analysis failed", err.Error())
		return
	}

	// Apply the configured RAM budget (0/absent = unset) to the recommended
	// GGUF quantization pick, then rebuild the derived recommendation fields.
	// With the setting unset this block does not run, so the analysis response
	// is byte-identical to the pre-setting behavior.
	if cfg.AvailableRAMBytes > 0 {
		smartdl.ApplyGGUFRAMBudget(info, cfg.AvailableRAMBytes)
		info.PopulateDownloadSelection()
	}

	writeJSON(w, http.StatusOK, info)
}

// gatedRepoAccessMessage returns concise, non-secret guidance for a repository
// that requires accepting an agreement or obtaining access.
func gatedRepoAccessMessage(hasToken bool) string {
	if hasToken {
		return "The configured Hugging Face token does not currently have access to this gated repository. Accept the repository agreement or request access on the repository page, check that the token has gated-repository access, then retry."
	}
	return "Configure a Hugging Face token in Settings, accept the repository agreement or request access on the repository page, then retry."
}

// handleReadme returns a minimal README payload for the analysis panel.
func (s *Server) handleReadme(w http.ResponseWriter, r *http.Request) {
	repo := r.PathValue("repo")
	if repo == "" {
		writeError(w, http.StatusBadRequest, "Missing repository", "Format: /api/readme/owner/name")
		return
	}
	if !hfdownloader.IsValidModelName(repo) {
		writeError(w, http.StatusBadRequest, "Invalid repo format", "Expected owner/name")
		return
	}
	revision := r.URL.Query().Get("revision")
	if revision == "" {
		revision = "main"
	}
	isDataset := strings.EqualFold(r.URL.Query().Get("dataset"), "true")

	cfg := s.snapshotConfig()
	endpoint := strings.TrimRight(cfg.Endpoint, "/")
	if endpoint == "" {
		endpoint = "https://huggingface.co"
	}
	prefix := ""
	if isDataset {
		prefix = "datasets/"
	}

	client, err := hfdownloader.BuildHTTPClient(cfg.Proxy)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "Invalid proxy configuration", err.Error())
		return
	}
	client.Timeout = 20 * time.Second

	candidates := []string{"README.md", "readme.md", "Readme.md"}
	escapedRevision := url.PathEscape(revision)
	for _, name := range candidates {
		rawURL := fmt.Sprintf("%s/%s%s/raw/%s/%s", endpoint, prefix, repo, escapedRevision, name)
		req, err := http.NewRequestWithContext(r.Context(), http.MethodGet, rawURL, nil)
		if err != nil {
			continue
		}
		if cfg.Token != "" {
			req.Header.Set("Authorization", "Bearer "+cfg.Token)
		}
		req.Header.Set("User-Agent", "hfdesk/1")

		resp, err := client.Do(req)
		if err != nil {
			continue
		}
		body, readErr := io.ReadAll(io.LimitReader(resp.Body, 768<<10))
		resp.Body.Close()
		if resp.StatusCode == http.StatusOK && readErr == nil && len(body) > 0 {
			baseRaw := fmt.Sprintf("%s/%s%s/resolve/%s/", endpoint, prefix, repo, escapedRevision)
			baseBlob := fmt.Sprintf("%s/%s%s/blob/%s/", endpoint, prefix, repo, escapedRevision)
			writeJSON(w, http.StatusOK, map[string]any{
				"repo":        repo,
				"revision":    revision,
				"path":        name,
				"markdown":    string(body),
				"baseRawURL":  baseRaw,
				"baseBlobURL": baseBlob,
				"html":        renderReadmeHTML(string(body), baseRaw, baseBlob, readmeEndpointBase(cfg.Endpoint)),
			})
			return
		}
	}

	writeError(w, http.StatusNotFound, "README not found", "")
}

// CachedRepoInfo represents a cached repository for the API response.
type CachedRepoInfo struct {
	Repo           string           `json:"repo"`
	Owner          string           `json:"owner"`
	Name           string           `json:"name"`
	Type           string           `json:"type"` // "model" or "dataset"
	Path           string           `json:"path"`
	FriendlyPath   string           `json:"friendlyPath,omitempty"`
	Size           int64            `json:"size"`
	SizeHuman      string           `json:"sizeHuman"`
	FileCount      int              `json:"fileCount"`
	Branch         string           `json:"branch,omitempty"`
	Commit         string           `json:"commit,omitempty"`
	Downloaded     string           `json:"downloaded,omitempty"`
	DownloadStatus string           `json:"downloadStatus,omitempty"` // "complete", "filtered", "unknown"
	Snapshots      []string         `json:"snapshots,omitempty"`
	Files          []CachedFileInfo `json:"files,omitempty"`
	Manifest       *ManifestInfo    `json:"manifest,omitempty"`
	Source         string           `json:"source,omitempty"` // "HF cache", "Friendly view", "Local"
	Quantizations  []string         `json:"quantizations,omitempty"`
	HasMMProj      bool             `json:"hasMMProj,omitempty"`
	MMProjFiles    []string         `json:"mmprojFiles,omitempty"`
	Capabilities   []string         `json:"capabilities,omitempty"`
	// WholeFolderDeletable reports, for Local sources only, whether the
	// folder holds exactly one model's files and may be deleted as one
	// whole-folder unit; ineligible folders carry WholeFolderDeleteReason.
	// Other sources leave both fields unset (a pointer keeps an explicit
	// false distinguishable from an absent field).
	WholeFolderDeletable    *bool  `json:"wholeFolderDeletable,omitempty"`
	WholeFolderDeleteReason string `json:"wholeFolderDeleteReason,omitempty"`
}

// CachedFileInfo represents a file in the cache.
type CachedFileInfo struct {
	SHA256    string `json:"sha256,omitempty"`
	Name      string `json:"name"`
	Size      int64  `json:"size"`
	SizeHuman string `json:"sizeHuman"`
	IsLFS     bool   `json:"isLfs"`
}

// ManifestInfo contains manifest data if available.
type ManifestInfo struct {
	Branch     string `json:"branch"`
	Commit     string `json:"commit"`
	Downloaded string `json:"downloaded"`
	Command    string `json:"command,omitempty"`
	TotalSize  int64  `json:"totalSize"`
	TotalFiles int    `json:"totalFiles"`
	IsFiltered bool   `json:"isFiltered"`        // True if download used filters
	Filters    string `json:"filters,omitempty"` // The filter string if used
}

// CacheStats contains aggregate statistics about the cache.
type CacheStats struct {
	TotalModels    int    `json:"totalModels"`
	TotalDatasets  int    `json:"totalDatasets"`
	TotalSize      int64  `json:"totalSize"`
	TotalSizeHuman string `json:"totalSizeHuman"`
	TotalFiles     int    `json:"totalFiles"`
}

// localCacheRoot describes a single directory to scan for cached
// repos, with the Source label to display in the UI and a flag for
// whether to skip the HF-cache special subdirectories (hub, blobs,
// etc.) that aren't user-visible repos.
type localCacheRoot struct {
	Path        string
	Source      string
	SkipSpecial bool
}

// skipsOwner applies the root's exclusion policy only to a top-level owner.
func (root localCacheRoot) skipsOwner(owner string) bool {
	// The app-owned branch-variant space is a reserved top-level entry of
	// EVERY local root, not only of the HF cache root: it holds the
	// branch-variant payloads and completion records, not repositories. It is
	// skipped wherever a local root's top level is walked, so it is never
	// reported as an owner.
	if hfdownloader.IsBranchVariantReservedName(owner) {
		return true
	}
	if root.SkipSpecial {
		switch strings.ToLower(owner) {
		case "hub", "models", "datasets", "blobs", "snapshots", "refs":
			return true
		}
	}
	return false
}

// pathIdentityKey preserves case-sensitive paths except on Windows, where
// configured paths have historically been compared case-insensitively.
// It is a lexical comparison key, not symlink or filesystem canonicalization.
func pathIdentityKey(path string) string {
	path = filepath.Clean(path)
	if runtime.GOOS == "windows" {
		return strings.ToLower(path)
	}
	return path
}

// cleanPathList trims whitespace, filepath.Cleans each path, drops
// empties, and de-duplicates by platform path identity. Used to normalize
// the user-supplied LocalScanDirs list before it lands in s.config.
func cleanPathList(paths []string) []string {
	var cleaned []string
	seen := make(map[string]bool)
	for _, path := range paths {
		path = strings.TrimSpace(path)
		if path == "" {
			continue
		}
		path = filepath.Clean(path)
		key := pathIdentityKey(path)
		if seen[key] {
			continue
		}
		seen[key] = true
		cleaned = append(cleaned, path)
	}
	return cleaned
}

// localCacheRoots builds the list of directories to scan for cached
// repos: the Friendly-view <cache>/models tree, the user-supplied
// localDir, the user-supplied localScanDirs, every configured download-route
// destination, and the raw cache dir (with SkipSpecial because its hub/blobs
// layout is internal). Roots are deduped by lexical path identity, preserving
// the first path/source/order and merging SkipSpecial with OR.
func localCacheRoots(cacheDir, localDir string, localScanDirs []string, downloadRoutes map[string]string) []localCacheRoot {
	var roots []localCacheRoot
	seen := make(map[string]int)
	add := func(path, source string, skipSpecial bool) {
		if path == "" {
			return
		}
		cleaned := filepath.Clean(path)
		key := pathIdentityKey(cleaned)
		if index, ok := seen[key]; ok {
			roots[index].SkipSpecial = roots[index].SkipSpecial || skipSpecial
			return
		}
		seen[key] = len(roots)
		roots = append(roots, localCacheRoot{Path: cleaned, Source: source, SkipSpecial: skipSpecial})
	}

	cacheRoot := filepath.Clean(cacheDir)
	localSkipSpecial := localDir != "" && pathIdentityKey(localDir) == pathIdentityKey(cacheRoot)

	// The source labels are also the whole-folder delete request's routing
	// keys, so their spelling is defined once here.
	add(filepath.Join(cacheDir, "models"), cacheSourceFriendlyView, false)
	add(localDir, cacheSourceLocal, localSkipSpecial)
	for _, dir := range localScanDirs {
		add(dir, cacheSourceLocal, false)
	}
	for _, dir := range routeDirs(downloadRoutes) {
		add(dir, cacheSourceLocal, false)
	}
	add(cacheDir, cacheSourceLocal, true)
	return roots
}

// configuredRootIdentity resolves an existing configured directory through
// symlinks. For an ordinary missing suffix, it resolves the nearest existing
// directory and reconstructs the absent components so adding a missing scan
// root does not make unrelated selections unavailable. The returned paths are
// real filesystem paths; callers that compare them apply pathIdentityKey.
func configuredRootIdentity(name string) (lexical, physical string, ok bool) {
	lexical, err := filepath.Abs(filepath.Clean(name))
	if err != nil {
		return "", "", false
	}
	missing := []string{}
	for current := lexical; ; current = filepath.Dir(current) {
		info, statErr := os.Lstat(current)
		if statErr == nil {
			if info.Mode()&os.ModeSymlink == 0 && !info.IsDir() {
				return lexical, "", false
			}
			resolved, resolveErr := filepath.EvalSymlinks(current)
			if resolveErr != nil {
				return lexical, "", false
			}
			target, targetErr := os.Stat(current)
			if targetErr != nil || !target.IsDir() {
				return lexical, "", false
			}
			for i := len(missing) - 1; i >= 0; i-- {
				resolved = filepath.Join(resolved, missing[i])
			}
			return filepath.Clean(lexical), filepath.Clean(resolved), true
		}
		if !os.IsNotExist(statErr) {
			return lexical, "", false
		}
		parent := filepath.Dir(current)
		if parent == current {
			return lexical, "", false
		}
		missing = append(missing, filepath.Base(current))
	}
}

// excludedSubrootsWithStatus projects every known descendant boundary into
// the walker's lexical root namespace. Walking remains lexical (Walk does not
// follow symlinked directories), while overlap ownership is established from
// resolved configured directory identities.
func (root localCacheRoot) excludedSubrootsWithStatus(roots []localCacheRoot) ([]string, bool) {
	rootLexical, rootPhysical, rootOK := configuredRootIdentity(root.Path)
	if !rootOK {
		return nil, false
	}
	// Identity resolution returns real paths; comparison keys are derived here.
	rootLexical, rootPhysical = pathIdentityKey(rootLexical), pathIdentityKey(rootPhysical)
	var excluded []string
	seen := make(map[string]bool)
	complete := true
	add := func(candidate string) {
		key := pathIdentityKey(filepath.Clean(candidate))
		if !seen[key] {
			seen[key] = true
			excluded = append(excluded, key)
		}
	}
	for _, candidate := range roots {
		candidateLexical, candidatePhysical, candidateOK := configuredRootIdentity(candidate.Path)
		if !candidateOK {
			complete = false
			// Keep any provable lexical boundary for best-effort reads, but do not
			// claim that an unresolved configured root is physically disjoint.
			if abs, err := filepath.Abs(filepath.Clean(candidate.Path)); err == nil &&
				pathIdentityKey(abs) != rootLexical && withinLocalRoot(rootLexical, pathIdentityKey(abs)) {
				add(abs)
			}
			continue
		}
		// Key the resolved real paths only for this comparison.
		candidateLexical, candidatePhysical = pathIdentityKey(candidateLexical), pathIdentityKey(candidatePhysical)
		if candidateLexical != rootLexical && withinLocalRoot(rootLexical, candidateLexical) {
			add(candidateLexical)
		}
		if candidatePhysical != rootPhysical && withinLocalRoot(rootPhysical, candidatePhysical) {
			rel, err := filepath.Rel(rootPhysical, candidatePhysical)
			if err != nil || rel == "." || rel == ".." || filepath.IsAbs(rel) || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
				complete = false
				continue
			}
			add(filepath.Join(rootLexical, rel))
		}
	}
	return excluded, complete
}

// excludedSubroots is the best-effort boundary view used by metadata and
// qualification scans. Selected deletion also consumes the completeness bit.
func (root localCacheRoot) excludedSubroots(roots []localCacheRoot) []string {
	excluded, _ := root.excludedSubrootsWithStatus(roots)
	return excluded
}

// withinLocalRoot compares lexical path keys with a directory boundary, so
// GGUF-other is not within GGUF. Keys retain the platform's case semantics.
func withinLocalRoot(root, path string) bool {
	rel, err := filepath.Rel(root, path)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

// walkLocalCacheRepo uses the same subtree ownership for weight qualification,
// file accounting, and metadata. Check even the initial directory: a candidate
// repo may itself be a configured subroot or lie beneath one.
func walkLocalCacheRepo(dir string, excluded []string, walkFn filepath.WalkFunc) error {
	return filepath.Walk(dir, func(path string, info os.FileInfo, err error) error {
		if err == nil && len(excluded) > 0 {
			absolute, absErr := filepath.Abs(path)
			if absErr != nil {
				return absErr
			}
			key := pathIdentityKey(absolute)
			for _, subroot := range excluded {
				if withinLocalRoot(subroot, key) {
					if info.IsDir() {
						return filepath.SkipDir
					}
					return nil
				}
			}
		}
		return walkFn(path, info, err)
	})
}

// inCacheBlobsNamespace reports whether a walk-root-relative path lies in the
// repository-root blobs/ subtree: the one namespace where a reserved
// staging-name shape classifies a file as an artifact on every cache surface.
// A walk root that IS the blobs directory puts all of its files in the
// namespace, matching the surfaces that walk blobs/ directly.
func inCacheBlobsNamespace(walkRoot, rel string) bool {
	if filepath.Base(walkRoot) == "blobs" {
		return true
	}
	if i := strings.IndexByte(rel, filepath.Separator); i >= 0 {
		return rel[:i] == "blobs"
	}
	return rel == "blobs"
}

// hasLocalWeightFile reports whether dir (or any subdirectory) contains
// at least one recognized GGUF weight (including legacy ".gguf-split"
// shards) or .safetensors file. Used to decide whether an owner/name
// folder under a cache root is a real repo worth listing vs. an
// unrelated directory, without crossing configured subroots.
func hasLocalWeightFile(dir string, excluded []string) bool {
	found := false
	walkLocalCacheRepo(dir, excluded, func(path string, info os.FileInfo, err error) error {
		if err != nil || info.IsDir() {
			return nil
		}
		// In-namespace staging shapes are not weight content, whatever their
		// names read like (the tmp-<file> destination matches a GGUF suffix).
		if rel, relErr := filepath.Rel(dir, path); relErr == nil &&
			inCacheBlobsNamespace(dir, rel) && isBlobStagingArtifactName(info.Name()) {
			return nil
		}
		if smartdl.IsGGUFFileName(info.Name()) || strings.EqualFold(filepath.Ext(info.Name()), ".safetensors") {
			found = true
		}
		return nil
	})
	return found
}

// isCacheMMProjFile reports whether a GGUF filename is an mmproj companion
// (clip/projector for multimodal models). The artifact-role rule has a single
// owner in pkg/smartdl, where the "vision_encoder" role and the known naming
// conventions live; the server delegates instead of keeping a divergent copy,
// so a companion is classified identically by the download picker, the cache
// metadata, and the cache-selection model.
func isCacheMMProjFile(name string) bool {
	return smartdl.IsMMProjFile(name)
}

// cacheGGUFMetadata summarises the GGUF content of a cached repo:
// the set of distinct quantisation labels, whether any mmproj
// companion file is present, the relative paths of those companions
// (when includeMMProjFiles is true), and any inferred capabilities
// (e.g. "vision" for multimodal).
type cacheGGUFMetadata struct {
	Quantizations []string
	HasMMProj     bool
	MMProjFiles   []string
	Capabilities  []string
}

// collectCacheGGUFMetadata walks dir and gathers the GGUF quantisation
// summary (distinct labels, mmproj presence, capabilities) for the
// repo rooted there. When includeMMProjFiles is true, the relative
// paths of mmproj companions are also recorded.
func collectCacheGGUFMetadata(dir string, includeMMProjFiles bool, excluded []string) cacheGGUFMetadata {
	seen := make(map[string]bool)
	meta := cacheGGUFMetadata{}
	walkLocalCacheRepo(dir, excluded, func(path string, info os.FileInfo, err error) error {
		if err != nil || info.IsDir() || !smartdl.IsGGUFFileName(info.Name()) {
			return nil
		}
		relPath, relErr := filepath.Rel(dir, path)
		if relErr != nil {
			relPath = info.Name()
		}
		// Metadata classifies with the same namespace rule as every surface.
		if relErr == nil && inCacheBlobsNamespace(dir, relPath) && isBlobStagingArtifactName(info.Name()) {
			return nil
		}
		if isCacheMMProjFile(info.Name()) {
			meta.HasMMProj = true
			if includeMMProjFiles {
				meta.MMProjFiles = append(meta.MMProjFiles, relPath)
			}
			return nil
		}
		if q := smartdl.GGUFQuantType(info.Name(), filepath.ToSlash(relPath)); q != "" && !seen[q] {
			seen[q] = true
			meta.Quantizations = append(meta.Quantizations, q)
		}
		return nil
	})
	sort.Strings(meta.Quantizations)
	sort.Strings(meta.MMProjFiles)
	if meta.HasMMProj {
		meta.Capabilities = append(meta.Capabilities, "vision")
	}
	return meta
}

// collectHFFriendlyGGUFMetadata preserves the friendly projection's metadata,
// but applies the same configured-subroot ownership as local scans. Derive
// exclusions from the library root, not the repo: a configured root may equal
// or enclose the repo's friendly path and must then exclude the entire walk.
func collectHFFriendlyGGUFMetadata(cache *hfdownloader.HFCache, repo *hfdownloader.RepoDir, cfg Config, includeMMProjFiles bool) cacheGGUFMetadata {
	library := localCacheRoot{Path: cache.ModelsDir()}
	if repo.Type() == hfdownloader.RepoTypeDataset {
		library.Path = cache.DatasetsDir()
	}
	roots := localCacheRoots(cache.Root, cfg.LocalDir, cfg.LocalScanDirs, cfg.DownloadRoutes)
	return collectCacheGGUFMetadata(repo.FriendlyPath(), includeMMProjFiles, library.excludedSubroots(roots))
}

// buildLocalCacheRepo builds a CachedRepoInfo for a single owner/name
// folder under a local cache root. It walks the directory, computes
// total size / file count, gathers GGUF metadata, and (when
// includeFiles is true) enumerates the files. The source label
// (e.g. "HF cache", "Friendly view", "Local") is propagated to the
// result so the UI can group repos by origin.
func buildLocalCacheRepo(owner, name, repoDir, source string, includeFiles bool, excluded []string) (*CachedRepoInfo, error) {
	var totalSize int64
	var fileCount int
	var files []CachedFileInfo
	var newest time.Time
	seen := make(map[string]bool)
	type identity struct {
		info    os.FileInfo
		counted bool
	}
	type bucketKey struct {
		size  int64
		mtime int64
	}
	identities := make(map[bucketKey][]*identity)
	bucketOf := func(fi os.FileInfo) bucketKey {
		return bucketKey{fi.Size(), fi.ModTime().UnixNano()}
	}
	registerExcluded := func(fi os.FileInfo) {
		bkey := bucketOf(fi)
		for _, e := range identities[bkey] {
			if os.SameFile(fi, e.info) {
				if e.counted {
					totalSize -= e.info.Size()
					fileCount--
					e.counted = false
				}
				return
			}
		}
		identities[bkey] = append(identities[bkey], &identity{fi, false})
	}
	// Whole-folder eligibility is computed for Local sources along the same
	// walk and the same excluded-subroot view the listing already uses, so
	// the flag and the delete-time classifier see the same file set. The
	// collected folder-relative paths go to the folder-level classifier in
	// one call: per-file reductions, the pipeline-key rule for Diffusers
	// component directories, and fail-closed unclassifiable names.
	classifyFolder := source == cacheSourceLocal
	folderPaths := []string{}
	folderRelErr := false

	err := walkLocalCacheRepo(repoDir, excluded, func(path string, info os.FileInfo, err error) error {
		if err != nil || info.IsDir() {
			return nil
		}
		if classifyFolder {
			relPath, relErr := filepath.Rel(repoDir, path)
			if relErr != nil {
				folderRelErr = true
			} else {
				folderPaths = append(folderPaths, relPath)
			}
		}
		fileInfo := info
		identityPath := path
		if info.Mode()&os.ModeSymlink != 0 {
			identityPath = ""
			if target, evalErr := filepath.EvalSymlinks(path); evalErr == nil {
				if realInfo, statErr := os.Stat(target); statErr == nil {
					fileInfo = realInfo
					identityPath = target
				}
			}
		}
		if includeFiles {
			relPath, relErr := filepath.Rel(repoDir, path)
			if relErr != nil {
				relPath = info.Name()
			}
			files = append(files, CachedFileInfo{
				Name:      relPath,
				Size:      fileInfo.Size(),
				SizeHuman: humanSizeBytes(fileInfo.Size()),
				IsLFS:     fileInfo.Size() > 10*1024*1024,
			})
		}
		// Statistics count distinct published physical files: an in-namespace
		// staging identity counts nowhere (however it is projected), every
		// other physical file counts once — bucketed by (size, mtime), with
		// os.SameFile confirmation only inside a bucket.
		rel, relErr := filepath.Rel(repoDir, path)
		if relErr == nil && inCacheBlobsNamespace(repoDir, rel) && isBlobStagingArtifactName(info.Name()) {
			if info.Mode()&os.ModeSymlink == 0 {
				registerExcluded(fileInfo)
			}
			return nil
		}
		if identityPath == "" {
			return nil // a dangling link has no physical file to count
		}
		if info.Mode()&os.ModeSymlink != 0 {
			idRel, idRelErr := filepath.Rel(repoDir, identityPath)
			if idRelErr == nil && inCacheBlobsNamespace(repoDir, idRel) && isBlobStagingArtifactName(filepath.Base(identityPath)) {
				registerExcluded(fileInfo)
				return nil
			}
		}
		key := pathIdentityKey(identityPath)
		if seen[key] {
			return nil
		}
		seen[key] = true
		bkey := bucketOf(fileInfo)
		for _, e := range identities[bkey] {
			if os.SameFile(fileInfo, e.info) {
				return nil // counted duplicate, or a projection of an excluded identity
			}
		}
		identities[bkey] = append(identities[bkey], &identity{fileInfo, true})
		totalSize += fileInfo.Size()
		fileCount++
		return nil
	})
	if err != nil {
		return nil, err
	}

	// The downloaded date derives exactly from the identities that still
	// count after the whole walk: registerExcluded may un-count one
	// later, and an identity that counts nowhere never moves the date.
	for _, bucket := range identities {
		for _, e := range bucket {
			if e.counted && e.info.ModTime().After(newest) {
				newest = e.info.ModTime()
			}
		}
	}

	downloaded := ""
	if !newest.IsZero() {
		downloaded = newest.Format("2006-01-02")
	}
	ggufMeta := collectCacheGGUFMetadata(repoDir, includeFiles, excluded)

	info := &CachedRepoInfo{
		Repo:           owner + "/" + name,
		Owner:          owner,
		Name:           name,
		Type:           "model",
		Path:           repoDir,
		Size:           totalSize,
		SizeHuman:      humanSizeBytes(totalSize),
		FileCount:      fileCount,
		Downloaded:     downloaded,
		DownloadStatus: "unknown",
		Files:          files,
		Source:         source,
		Quantizations:  ggufMeta.Quantizations,
		HasMMProj:      ggufMeta.HasMMProj,
		MMProjFiles:    ggufMeta.MMProjFiles,
		Capabilities:   ggufMeta.Capabilities,
	}
	if classifyFolder {
		keys, unclassified := smartdl.SingleModelFolderKeys(folderPaths)
		unclassified = unclassified || folderRelErr
		// The nested-boundary factor is repo-scoped: only a configured root
		// nested UNDER THIS folder makes it ineligible, mirroring what the
		// DELETE endpoint's selectedDeleteExclusions computes for this repo —
		// a configured root under a sibling folder never affects this flag.
		nestedRepoRoot := false
		repoKey, absErr := filepath.Abs(repoDir)
		if absErr != nil {
			nestedRepoRoot = true // fail closed
		} else {
			repoKey = pathIdentityKey(repoKey)
			for _, sub := range excluded {
				if withinLocalRoot(repoKey, sub) {
					nestedRepoRoot = true
					break
				}
			}
		}
		reason := singleModelFolderReason(len(keys), unclassified, nestedRepoRoot)
		eligible := reason == ""
		info.WholeFolderDeletable = &eligible
		if !eligible {
			info.WholeFolderDeleteReason = reason
		}
	}
	return info, nil
}

// singleModelFolderReason returns why a local folder is not exactly one
// model's folder, or "" when it is. It is deliberately fail-closed in the
// established refusal direction: an unclassified weight name, a folder with
// no recognized model weight files, a nested configured scan-root boundary,
// or two or more distinct model keys all refuse — a shared pile is never a
// whole-folder target, and per-group deletion remains the way to remove one
// variant from it.
func singleModelFolderReason(keyCount int, unclassified, nestedRoot bool) string {
	switch {
	case unclassified:
		return "A weight file name in this folder could not be classified; whole-folder deletion is refused"
	case nestedRoot:
		return "A configured scan-root boundary is nested inside this model folder; whole-folder deletion is refused"
	case keyCount == 0:
		return "No recognizable model weight files were found in this folder"
	case keyCount > 1:
		return "This folder contains files of multiple models; use per-group deletion to remove one variant"
	}
	return ""
}

// scanLocalCachedRepos walks every local cache root (Friendly view,
// localDir, localScanDirs, raw cache) and returns the list of
// discovered repos. When includeFiles is true, each result includes
// the per-file list. Repos that look like HF-cache internals
// (hub/blobs/snapshots/refs) are skipped.
func scanLocalCachedRepos(cacheDir, localDir string, localScanDirs []string, downloadRoutes map[string]string, includeFiles bool) ([]CachedRepoInfo, error) {
	var repos []CachedRepoInfo
	roots := localCacheRoots(cacheDir, localDir, localScanDirs, downloadRoutes)
	for _, root := range roots {
		excluded := root.excludedSubroots(roots)
		if _, err := os.Stat(root.Path); os.IsNotExist(err) {
			continue
		}

		owners, err := os.ReadDir(root.Path)
		if err != nil {
			continue
		}
		for _, ownerEntry := range owners {
			if !ownerEntry.IsDir() {
				continue
			}
			owner := ownerEntry.Name()
			if root.skipsOwner(owner) {
				continue
			}
			ownerDir := filepath.Join(root.Path, owner)
			models, err := os.ReadDir(ownerDir)
			if err != nil {
				continue
			}
			for _, modelEntry := range models {
				if !modelEntry.IsDir() {
					continue
				}
				name := modelEntry.Name()
				repoDir := filepath.Join(ownerDir, name)
				if !hasLocalWeightFile(repoDir, excluded) {
					continue
				}
				repo, err := buildLocalCacheRepo(owner, name, repoDir, root.Source, includeFiles, excluded)
				if err == nil {
					repos = append(repos, *repo)
				}
			}
		}
	}
	return repos, nil
}

// findLocalCachedRepo resolves a single owner/name repo across every
// local cache root and returns its CachedRepoInfo. Returns
// os.ErrNotExist if the repo is not present in any root. The
// includeFiles flag controls whether the per-file list is filled in.
func findLocalCachedRepo(cacheDir, localDir string, localScanDirs []string, downloadRoutes map[string]string, repoID string, includeFiles bool) (*CachedRepoInfo, error) {
	parts := strings.SplitN(repoID, "/", 2)
	if len(parts) != 2 {
		return nil, os.ErrNotExist
	}
	roots := localCacheRoots(cacheDir, localDir, localScanDirs, downloadRoutes)
	for _, root := range roots {
		if root.skipsOwner(parts[0]) {
			continue
		}
		repoDir := filepath.Join(root.Path, parts[0], parts[1])
		excluded := root.excludedSubroots(roots)
		if !hasLocalWeightFile(repoDir, excluded) {
			continue
		}
		return buildLocalCacheRepo(parts[0], parts[1], repoDir, root.Source, includeFiles, excluded)
	}
	return nil, os.ErrNotExist
}

// handleCacheList lists all cached repositories with rich metadata.
func (s *Server) handleCacheList(w http.ResponseWriter, r *http.Request) {
	cfg := s.snapshotConfig()
	cacheDir := cfg.cacheRoot()

	repoType := r.URL.Query().Get("type") // "model" or "dataset"
	search := strings.ToLower(r.URL.Query().Get("search"))

	cache := cfg.cache()
	repoDirs, err := cache.ListRepos()
	if err != nil {
		writeError(w, http.StatusInternalServerError, "Failed to list cache", err.Error())
		return
	}

	var repos []CachedRepoInfo
	var stats CacheStats
	seenRepos := make(map[string]bool)

	for _, rd := range repoDirs {
		rdType := string(rd.Type())
		repoID := rd.RepoID()

		if repoType != "" {
			if repoType == "dataset" && rdType != "dataset" {
				continue
			}
			if repoType == "model" && rdType != "model" {
				continue
			}
		}

		if search != "" && !strings.Contains(strings.ToLower(repoID), search) {
			continue
		}

		blobsDir := rd.BlobsDir()
		var totalSize int64
		var fileCount int
		// The mtime-derived downloaded date comes from published files only.
		var blobsNewest time.Time
		// Interrupted-publication residue: blobs/<sha> hard-linked to its
		// staging sibling shares one inode. Stage the staging-named entries'
		// identities first — bucketed by (size, mtime), confirmed with
		// os.SameFile inside the bucket just like the local scan's identity
		// rule — then count only content-named files whose identity is
		// unclaimed, so the residue contributes nothing to count, size or
		// date and sibling walk order cannot matter.
		type blobKey struct {
			size  int64
			mtime int64
		}
		staged := make(map[blobKey][]os.FileInfo)
		filepath.Walk(blobsDir, func(path string, info os.FileInfo, err error) error {
			if err == nil && !info.IsDir() && isBlobStagingArtifactName(info.Name()) {
				k := blobKey{info.Size(), info.ModTime().UnixNano()}
				staged[k] = append(staged[k], info)
			}
			return nil
		})
		filepath.Walk(blobsDir, func(path string, info os.FileInfo, err error) error {
			if err != nil || info.IsDir() || isBlobStagingArtifactName(info.Name()) {
				return nil
			}
			for _, sibling := range staged[blobKey{info.Size(), info.ModTime().UnixNano()}] {
				if os.SameFile(info, sibling) {
					return nil // the residue identity counts nowhere, date included
				}
			}
			totalSize += info.Size()
			fileCount++
			if info.ModTime().After(blobsNewest) {
				blobsNewest = info.ModTime()
			}
			return nil
		})

		if rdType == "model" {
			stats.TotalModels++
		} else {
			stats.TotalDatasets++
		}
		stats.TotalSize += totalSize
		stats.TotalFiles += fileCount

		branch := "main"
		commit, _ := rd.ReadRef("main")
		if commit == "" {
			commit, _ = rd.ReadRef("master")
			if commit != "" {
				branch = "master"
			}
		}

		var downloaded string
		if !blobsNewest.IsZero() {
			downloaded = blobsNewest.Format("2006-01-02")
		}

		var manifest *ManifestInfo
		var downloadStatus string
		friendlyPath := rd.FriendlyPath()
		manifestPath := filepath.Join(friendlyPath, hfdownloader.ManifestFilename)
		if m, err := hfdownloader.ReadManifest(manifestPath); err == nil && manifestBelongsToRepo(cache, rd, m) {
			isFiltered, filters := parseCommandFilters(m.Command)

			manifest = &ManifestInfo{
				Branch:     m.Branch,
				Commit:     m.Commit,
				Downloaded: m.CompletedAt.Format("2006-01-02 15:04"),
				Command:    m.Command,
				TotalSize:  m.TotalSize,
				TotalFiles: m.TotalFiles,
				IsFiltered: isFiltered,
				Filters:    filters,
			}
			if m.Branch != "" {
				branch = m.Branch
			}
			if m.Commit != "" {
				commit = m.Commit
			}
			downloaded = m.CompletedAt.Format("2006-01-02")

			if isFiltered {
				downloadStatus = "filtered"
			} else {
				downloadStatus = "complete"
			}
		} else {
			// No manifest - either downloaded by Python or external tool
			downloadStatus = "unknown"
		}

		shortCommit := commit
		if len(shortCommit) > 7 {
			shortCommit = shortCommit[:7]
		}

		ggufMeta := collectHFFriendlyGGUFMetadata(cache, rd, cfg, false)

		repo := CachedRepoInfo{
			Repo:           repoID,
			Owner:          rd.Owner(),
			Name:           rd.Name(),
			Type:           rdType,
			Path:           rd.Path(),
			FriendlyPath:   friendlyPath,
			Size:           totalSize,
			SizeHuman:      humanSizeBytes(totalSize),
			FileCount:      fileCount,
			Branch:         branch,
			Commit:         shortCommit,
			Downloaded:     downloaded,
			DownloadStatus: downloadStatus,
			Manifest:       manifest,
			Source:         "HF cache",
			Quantizations:  ggufMeta.Quantizations,
			HasMMProj:      ggufMeta.HasMMProj,
			Capabilities:   ggufMeta.Capabilities,
		}
		repos = append(repos, repo)
		seenRepos[strings.ToLower(rdType+":"+repoID)] = true
	}

	localRepos, _ := scanLocalCachedRepos(cacheDir, cfg.LocalDir, cfg.LocalScanDirs, cfg.DownloadRoutes, false)
	for _, repo := range localRepos {
		if repoType != "" && repoType != repo.Type {
			continue
		}
		if search != "" && !strings.Contains(strings.ToLower(repo.Repo), search) {
			continue
		}
		key := strings.ToLower(repo.Type + ":" + repo.Repo)
		if seenRepos[key] {
			continue
		}
		seenRepos[key] = true
		repos = append(repos, repo)

		if repo.Type == "model" {
			stats.TotalModels++
		} else {
			stats.TotalDatasets++
		}
		stats.TotalSize += repo.Size
		stats.TotalFiles += repo.FileCount
	}

	stats.TotalSizeHuman = humanSizeBytes(stats.TotalSize)

	writeJSON(w, http.StatusOK, map[string]any{
		"repos":           repos,
		"stats":           stats,
		"cacheDir":        cacheDir,
		"effectiveHubDir": cache.HubDir(),
		"hubDirSource":    cfg.hubDirSource(),
	})
}

// handleCacheInfo returns details about a specific cached repository.
func (s *Server) handleCacheInfo(w http.ResponseWriter, r *http.Request) {
	if r.URL.Query().Get("branchVariant") == "true" {
		s.handleBranchVariantPresence(w, r)
		return
	}
	repo := r.PathValue("repo")
	if repo == "" {
		writeError(w, http.StatusBadRequest, "Missing repository", "Format: /api/cache/owner/name")
		return
	}
	if !hfdownloader.IsValidModelName(repo) {
		writeError(w, http.StatusBadRequest, "Invalid repo format", "Expected owner/name")
		return
	}

	repoTypeValue, suppliedType := r.URL.Query()["type"]
	repoType := hfdownloader.RepoTypeModel
	if suppliedType {
		if len(repoTypeValue) != 1 || (repoTypeValue[0] != string(hfdownloader.RepoTypeModel) && repoTypeValue[0] != string(hfdownloader.RepoTypeDataset)) {
			writeError(w, http.StatusBadRequest, "Invalid repository type", "Expected type=model or type=dataset")
			return
		}
		repoType = hfdownloader.RepoType(repoTypeValue[0])
	}
	cfg := s.snapshotConfig()
	if r.URL.Query().Get("destination") == "selected" {
		files, err := selectedCacheFiles(cfg, repo, repoType, r.URL.Query().Get("routeKey"))
		if err != nil {
			if errors.Is(err, errInvalidRouteKey) {
				writeError(w, http.StatusBadRequest, "Invalid download route", err.Error())
			} else {
				writeError(w, http.StatusInternalServerError, "Cannot inspect download destination", err.Error())
			}
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"files": files})
		return
	}
	cacheDir := cfg.cacheRoot()
	cache := cfg.cache()

	repoDir, err := cache.Repo(repo, repoType)
	if err != nil {
		writeError(w, http.StatusBadRequest, "Invalid repository format", err.Error())
		return
	}

	// Preserve the legacy untyped model-then-dataset lookup. Explicit type is authoritative.
	if _, err := os.Stat(repoDir.Path()); os.IsNotExist(err) && !suppliedType {
		repoDir, _ = cache.Repo(repo, hfdownloader.RepoTypeDataset)
		if _, err := os.Stat(repoDir.Path()); os.IsNotExist(err) {
			localRepo, localErr := findLocalCachedRepo(cacheDir, cfg.LocalDir, cfg.LocalScanDirs, cfg.DownloadRoutes, repo, true)
			if localErr == nil {
				writeJSON(w, http.StatusOK, localRepo)
				return
			}
			writeError(w, http.StatusNotFound, "Repository not found in cache", "")
			return
		}
	} else if _, statErr := os.Stat(repoDir.Path()); os.IsNotExist(statErr) && suppliedType {
		if repoType == hfdownloader.RepoTypeModel {
			localRepo, localErr := findLocalCachedRepo(cacheDir, cfg.LocalDir, cfg.LocalScanDirs, cfg.DownloadRoutes, repo, true)
			if localErr == nil {
				writeJSON(w, http.StatusOK, localRepo)
				return
			}
		}
		writeError(w, http.StatusNotFound, "Repository not found in cache", "")
		return
	}

	snapshots, _ := repoDir.ListSnapshots()

	blobsDir := repoDir.BlobsDir()
	var totalSize int64
	var files []CachedFileInfo

	// If we have snapshots, walk the latest one to get file names
	if len(snapshots) > 0 {
		snapshotDir, sderr := repoDir.SnapshotDir(snapshots[0])
		if sderr != nil {
			writeError(w, http.StatusBadRequest, "Invalid snapshot", sderr.Error())
			return
		}
		filepath.Walk(snapshotDir, func(path string, info os.FileInfo, err error) error {
			if err != nil || info.IsDir() {
				return nil
			}
			realPath, err := filepath.EvalSymlinks(path)
			if err != nil {
				return nil
			}
			realInfo, err := os.Stat(realPath)
			if err != nil {
				return nil
			}
			relPath, _ := filepath.Rel(snapshotDir, path)
			files = append(files, CachedFileInfo{
				Name:      relPath,
				Size:      realInfo.Size(),
				SizeHuman: humanSizeBytes(realInfo.Size()),
				IsLFS:     realInfo.Size() > 10*1024*1024, // Assume >10MB is LFS
			})
			totalSize += realInfo.Size()
			return nil
		})
	} else {
		filepath.Walk(blobsDir, func(path string, info os.FileInfo, err error) error {
			if err == nil && !info.IsDir() && !isBlobStagingArtifactName(info.Name()) {
				totalSize += info.Size()
				files = append(files, CachedFileInfo{
					Name:      filepath.Base(path),
					Size:      info.Size(),
					SizeHuman: humanSizeBytes(info.Size()),
					IsLFS:     info.Size() > 10*1024*1024,
				})
			}
			return nil
		})
	}

	branch := "main"
	commit, _ := repoDir.ReadRef("main")
	if commit == "" {
		commit, _ = repoDir.ReadRef("master")
		if commit != "" {
			branch = "master"
		}
	}

	var manifest *ManifestInfo
	var downloadStatus string
	friendlyPath := repoDir.FriendlyPath()
	manifestPath := filepath.Join(friendlyPath, hfdownloader.ManifestFilename)
	if m, err := hfdownloader.ReadManifest(manifestPath); err == nil && manifestBelongsToRepo(cache, repoDir, m) {
		isFiltered, filters := parseCommandFilters(m.Command)

		manifest = &ManifestInfo{
			Branch:     m.Branch,
			Commit:     m.Commit,
			Downloaded: m.CompletedAt.Format("2006-01-02 15:04"),
			Command:    m.Command,
			TotalSize:  m.TotalSize,
			TotalFiles: m.TotalFiles,
			IsFiltered: isFiltered,
			Filters:    filters,
		}
		if m.Branch != "" {
			branch = m.Branch
		}
		if m.Commit != "" {
			commit = m.Commit
		}

		if isFiltered {
			downloadStatus = "filtered"
		} else {
			downloadStatus = "complete"
		}
	} else {
		downloadStatus = "unknown"
	}

	shortCommit := commit
	if len(shortCommit) > 7 {
		shortCommit = shortCommit[:7]
	}

	ggufMeta := collectHFFriendlyGGUFMetadata(cache, repoDir, cfg, true)

	info := CachedRepoInfo{
		Repo:           repoDir.RepoID(),
		Owner:          repoDir.Owner(),
		Name:           repoDir.Name(),
		Type:           string(repoDir.Type()),
		Path:           repoDir.Path(),
		FriendlyPath:   friendlyPath,
		Size:           totalSize,
		SizeHuman:      humanSizeBytes(totalSize),
		FileCount:      len(files),
		Branch:         branch,
		Commit:         shortCommit,
		DownloadStatus: downloadStatus,
		Snapshots:      snapshots,
		Files:          files,
		Manifest:       manifest,
		Source:         "HF cache",
		Quantizations:  ggufMeta.Quantizations,
		HasMMProj:      ggufMeta.HasMMProj,
		MMProjFiles:    ggufMeta.MMProjFiles,
		Capabilities:   ggufMeta.Capabilities,
	}

	writeJSON(w, http.StatusOK, info)
}

// RebuildResponse represents the result of a cache rebuild operation.
type RebuildResponse struct {
	Success         bool     `json:"success"`
	ReposScanned    int      `json:"reposScanned"`
	SymlinksCreated int      `json:"symlinksCreated"`
	SymlinksUpdated int      `json:"symlinksUpdated"`
	OrphansRemoved  int      `json:"orphansRemoved,omitempty"`
	Errors          []string `json:"errors,omitempty"`
	Message         string   `json:"message,omitempty"`
}

// handleCacheRebuild regenerates the friendly view symlinks from the hub cache.
func (s *Server) handleCacheRebuild(w http.ResponseWriter, r *http.Request) {
	cfg := s.snapshotConfig()
	release, ok := s.jobs.beginCacheMutation(
		filepath.Join(cfg.cacheRoot(), "models"),
		filepath.Join(cfg.cacheRoot(), "datasets"),
	)
	if !ok {
		writeError(w, http.StatusConflict, "Cache is busy", "An active download or another cache operation is using the cache view; retry when it finishes")
		return
	}
	defer release()

	var req struct {
		Clean bool `json:"clean"` // Remove orphaned symlinks
	}
	_ = readJSON(r, &req) // Ignore errors, use defaults

	cache := cfg.cache()
	if _, err := cache.WriteRebuildScript(); err != nil {
		writeError(w, http.StatusInternalServerError, "Failed to write rebuild script", err.Error())
		return
	}

	opts := hfdownloader.SyncOptions{
		Clean:   req.Clean,
		Verbose: false,
	}

	result, err := cache.Sync(opts)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "Rebuild failed", err.Error())
		return
	}

	resp := RebuildResponse{
		Success:         true,
		ReposScanned:    result.ReposScanned,
		SymlinksCreated: result.SymlinksCreated,
		SymlinksUpdated: result.SymlinksUpdated,
		OrphansRemoved:  result.OrphansRemoved,
	}

	for _, e := range result.Errors {
		resp.Errors = append(resp.Errors, e.Error())
	}

	if resp.SymlinksCreated == 0 && resp.SymlinksUpdated == 0 {
		resp.Message = "Friendly view is up to date"
	} else {
		resp.Message = fmt.Sprintf("Created %d links, updated %d", resp.SymlinksCreated, resp.SymlinksUpdated)
	}

	writeJSON(w, http.StatusOK, resp)
}

// handleCacheDelete deletes a repository from the cache.
// SECURITY: This endpoint requires extensive validation to prevent:
// - Path traversal attacks (../, encoded variants)
// - Symlink attacks (symlinks pointing outside cache)
// - TOCTOU race conditions
// - Directory escape via prefix manipulation
func (s *Server) handleCacheDelete(w http.ResponseWriter, r *http.Request) {
	repo := r.PathValue("repo")
	if repo == "" {
		writeError(w, http.StatusBadRequest, "Missing repo path", "")
		return
	}

	// Security Layer 1: Validate repo format strictly (owner/name)
	if !hfdownloader.IsValidModelName(repo) {
		writeError(w, http.StatusBadRequest, "Invalid repository ID format", "Expected format: owner/name")
		return
	}

	// Security Layer 2: Check for path traversal attempts (multiple encodings)
	// Check raw string for obvious traversal patterns
	if strings.Contains(repo, "..") || strings.Contains(repo, "//") {
		writeError(w, http.StatusBadRequest, "Invalid repository ID", "Path traversal not allowed")
		return
	}

	// Security Layer 3: Check for backslashes (Windows path traversal)
	if strings.Contains(repo, "\\") {
		writeError(w, http.StatusBadRequest, "Invalid repository ID", "Backslashes not allowed")
		return
	}

	// Security Layer 4: Validate characters in owner/name are safe
	// Only allow alphanumeric, dash, underscore, and period (standard HF naming)
	parts := strings.SplitN(repo, "/", 2)
	if !isValidRepoComponent(parts[0]) || !isValidRepoComponent(parts[1]) {
		writeError(w, http.StatusBadRequest, "Invalid repository ID", "Invalid characters in repository name")
		return
	}

	// Determine type from query param
	repoTypeStr := r.URL.Query().Get("type")
	repoType := hfdownloader.RepoTypeModel
	if repoTypeStr == "dataset" {
		repoType = hfdownloader.RepoTypeDataset
	}

	// Optional whole-model-folder scope for local sources. An absent or empty
	// body keeps the established Hub-repository behavior byte-for-byte: the
	// request discriminator never changes how the legacy path executes.
	var delReq cacheDeleteRequest
	if r.ContentLength != 0 {
		if err := json.NewDecoder(r.Body).Decode(&delReq); err != nil && !errors.Is(err, io.EOF) {
			writeError(w, http.StatusBadRequest, "Invalid request body", err.Error())
			return
		}
	}
	if delReq.Source != "" || delReq.Path != "" {
		if delReq.Source == "" || delReq.Path == "" {
			writeError(w, http.StatusBadRequest, "Invalid deletion request", "source and path are required together")
			return
		}
		if repoType != hfdownloader.RepoTypeModel {
			writeError(w, http.StatusBadRequest, "Invalid deletion scope", "Whole-folder deletion is only available for models")
			return
		}
		switch delReq.Source {
		case cacheSourceLocal:
			s.handleLocalModelFolderDelete(w, r, repo, parts, delReq)
			return
		case cacheSourceFriendlyView:
			cfg := s.snapshotConfig()
			cache := cfg.cache()
			rd, err := cache.Repo(repo, hfdownloader.RepoTypeModel)
			if err != nil {
				writeError(w, http.StatusBadRequest, "Invalid repository ID", err.Error())
				return
			}
			absCacheDir, err := filepath.Abs(cfg.cacheRoot())
			if err != nil {
				writeError(w, http.StatusInternalServerError, "Failed to resolve cache path", err.Error())
				return
			}
			absFriendly, err := filepath.Abs(rd.FriendlyPath())
			if err != nil {
				writeError(w, http.StatusInternalServerError, "Failed to resolve path", err.Error())
				return
			}
			clientPath, err := filepath.Abs(delReq.Path)
			if err != nil || pathIdentityKey(clientPath) != pathIdentityKey(absFriendly) {
				writeError(w, http.StatusBadRequest, "Invalid path", "Path does not match this model's friendly view folder")
				return
			}
			if _, hubErr := os.Lstat(rd.Path()); hubErr != nil && os.IsNotExist(hubErr) {
				// Friendly-only presence: the friendly tree is the model's
				// complete cache and is removed by the friendly leg's own
				// safety layers below.
				s.handleFriendlyViewOnlyCacheDelete(w, r, repo, parts, absCacheDir, absFriendly)
				return
			}
			// The repository resolves as an HF cache item (or its Hub state
			// cannot be established): the established Hub+friendly pair flow
			// below applies unchanged, exactly like the HF-cache button.
		default:
			writeError(w, http.StatusBadRequest, "Invalid deletion scope", `Expected source "Local" or "Friendly view"`)
			return
		}
	}

	cfg := s.snapshotConfig()
	cacheDir := cfg.cacheRoot()
	cache := cfg.cache()

	// Find the repo directory
	repoDir, err := cache.Repo(repo, repoType)
	if err != nil {
		writeError(w, http.StatusBadRequest, "Invalid repository ID", err.Error())
		return
	}

	hubPath := repoDir.Path()
	friendlyPath := repoDir.FriendlyPath()

	// Security Layer 5: Resolve absolute paths
	absCacheDir, err := filepath.Abs(cacheDir)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "Failed to resolve cache path", err.Error())
		return
	}
	// Ensure cache dir ends with separator to prevent /cache/huggingface-evil matching /cache/huggingface
	absCacheDirWithSep := absCacheDir + string(filepath.Separator)
	absHubDir, err := filepath.Abs(cache.HubDir())
	if err != nil {
		writeError(w, http.StatusInternalServerError, "Failed to resolve Hub path", err.Error())
		return
	}

	absHubPath, err := filepath.Abs(hubPath)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "Failed to resolve path", err.Error())
		return
	}

	// Security Layer 6: Check if path exists and is not a symlink (TOCTOU mitigation)
	hubInfo, err := os.Lstat(absHubPath)
	if os.IsNotExist(err) {
		writeError(w, http.StatusNotFound, "Repository not found in cache", repo)
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "Failed to check path", err.Error())
		return
	}

	// Security Layer 7: Reject if the hub path itself is a symlink (symlink attack prevention)
	if hubInfo.Mode()&os.ModeSymlink != 0 {
		writeError(w, http.StatusBadRequest, "Invalid path", "Cannot delete symlinked directories")
		return
	}

	// Security Layer 8: Verify path is within cache (using cleaned absolute path)
	if !hfdownloader.PathInside(absHubDir, absHubPath) || absHubPath == absHubDir {
		writeError(w, http.StatusBadRequest, "Invalid path", "Path outside cache directory")
		return
	}

	// Security Layer 9: Verify path follows expected HF cache structure
	// Must be exactly H/{models|datasets}--{owner}--{name}; H's parent
	// is not trusted, even when it happens to contain the friendly root.
	expectedPrefix := "models--"
	if repoType == hfdownloader.RepoTypeDataset {
		expectedPrefix = "datasets--"
	}
	hubSubpath, err := filepath.Rel(absHubDir, absHubPath)
	if err != nil || hubSubpath != expectedPrefix+parts[0]+"--"+parts[1] {
		writeError(w, http.StatusBadRequest, "Invalid path", "Path does not match expected cache structure")
		return
	}

	// Security Layer 10: Resolve symlinks to verify final destination is also within cache
	// This catches symlinks inside the directory structure
	realHubPath, err := filepath.EvalSymlinks(absHubPath)
	if err != nil {
		writeError(w, http.StatusBadRequest, "Invalid path", "Cannot resolve repository path safely")
		return
	}
	if realHubPath != absHubPath {
		// Keep the existing escape guard: a Hub/ancestor link must not
		// redefine the trusted deletion root. Compare to selected H, not
		// its parent and not a freshly trusted symlink target.
		if !hfdownloader.PathInside(absHubDir, realHubPath) || realHubPath == absHubDir {
			writeError(w, http.StatusBadRequest, "Invalid path", "Resolved path outside cache directory")
			return
		}
	}

	// All security checks passed - proceed with deletion
	release, ok := s.jobs.beginCacheMutation(absHubPath, friendlyPath)
	if !ok {
		writeError(w, http.StatusConflict, "Repository is busy", "An active download or another cache operation is using this repository; retry when it finishes")
		return
	}
	defer release()

	// The in-process reservation cannot see writers in other processes sharing this cache: take the
	// downloader's cache-owned tree admission for both removals before any removal; refusal rolls back.
	// A vanished target is admitted only by the shared re-verified-vanish rule: the admission itself
	// re-verifies the target is gone while holding the missing target's creator-side keys, so a
	// creator racing the removal holds admission while RemoveAll runs, and an ENOENT from anywhere
	// else fails closed here instead of proceeding without exclusion.
	hubAdmission, err := hfdownloader.OpenCacheAdmission(r.Context(), absHubDir)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "Failed to delete cache", err.Error())
		return
	}
	hubRelease, err := hubAdmission.AdmitTreeRemoval(r.Context(), absHubPath)
	if err != nil {
		writeCacheDeleteAdmission(w, err)
		return
	}
	defer hubRelease()
	if friendlyPath != "" {
		friendlyAdmission, err := hfdownloader.OpenCacheAdmission(r.Context(), absCacheDir)
		if err != nil {
			writeError(w, http.StatusInternalServerError, "Failed to delete cache", err.Error())
			return
		}
		friendlyRelease, err := friendlyAdmission.AdmitTreeRemoval(r.Context(), friendlyPath)
		if err != nil {
			writeCacheDeleteAdmission(w, err)
			return
		}
		defer friendlyRelease()
	}
	if err := os.RemoveAll(absHubPath); err != nil {
		writeError(w, http.StatusInternalServerError, "Failed to delete cache", err.Error())
		return
	}

	// Delete the friendly view directory (symlinks) with same security checks
	if friendlyPath != "" {
		if err := safeDeleteFriendlyPath(friendlyPath, absCacheDirWithSep); err != nil {
			if !os.IsNotExist(err) {
				writeJSON(w, http.StatusOK, map[string]any{"success": false, "message": "Hub repository deleted; friendly view removal failed", "errors": []string{err.Error()}})
				return
			}
		}
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"success": true,
		"message": fmt.Sprintf("Deleted %s from cache", repo),
	})
}

// Source labels for cache listings. They double as the whole-folder delete
// request's routing keys, so their spelling is defined once here.
const (
	cacheSourceLocal        = "Local"
	cacheSourceFriendlyView = "Friendly view"
)

// cacheDeleteRequest is the optional JSON body that scopes
// DELETE /api/cache/{owner}/{repo} to a whole model folder of a local source.
// Source names the listing surface the confirmation was shown on; Path is the
// exact folder Details displayed. The server never trusts Path: it only
// matches it against folders it derives from its own registered roots or from
// its own cache-repo derivation, and otherwise refuses.
type cacheDeleteRequest struct {
	Source string `json:"source"`
	Path   string `json:"path"`
}

// handleLocalModelFolderDelete deletes the whole model folder a local-source
// listing showed. The folder is the model unit. Every safety layer of the
// established deletion paths applies here: strict repo-ID validation (layers
// 1-4), registered-roots-only resolution, owner/model symlink-component
// rejection through the anchored open, configured-descendant fail-closed
// refusal, the in-process destructive window, cross-process exclusive
// flat-realm tree admission over the model folder through
// writeCacheDeleteAdmission, repeated SameFile binding rechecks, and a final
// removal confined to an os.Root anchored at the folder's owner directory.
// Partial removal answers with the established whole-repository
// 200-with-errors shape instead of hiding the failure.
func (s *Server) handleLocalModelFolderDelete(w http.ResponseWriter, r *http.Request, repo string, parts []string, delReq cacheDeleteRequest) {
	if !hfdownloader.IsValidModelName(repo) || !filepath.IsLocal(repo) {
		writeError(w, http.StatusBadRequest, "Invalid repository ID", "Path traversal not allowed")
		return
	}
	// Keep the configured-root identity stable through the whole operation,
	// exactly like the established selected-delete path: settings updates take
	// the write lock and cannot retarget the folder mid-deletion.
	s.configMu.RLock()
	defer s.configMu.RUnlock()
	cfg := s.config

	clientPath, err := filepath.Abs(delReq.Path)
	if err != nil {
		writeError(w, http.StatusBadRequest, "Invalid path", "Path is not a configured local model folder")
		return
	}
	clientKey := pathIdentityKey(clientPath)
	candidate := ""
	registered := false
	for _, root := range localCacheRoots(cfg.cacheRoot(), cfg.LocalDir, cfg.LocalScanDirs, cfg.DownloadRoutes) {
		// The listing's own rules decide which roots may present this folder
		// as "Local": friendly-view roots route through their own branch, and
		// skipped owners (reserved names such as hub/models under the cache
		// root) are never repositories.
		if root.Source != cacheSourceLocal || root.skipsOwner(parts[0]) {
			continue
		}
		expected, absErr := filepath.Abs(filepath.Join(root.Path, parts[0], parts[1]))
		if absErr == nil && pathIdentityKey(expected) == clientKey {
			candidate = filepath.Join(root.Path, parts[0], parts[1])
			registered = isRegisteredLocalSelectionRoot(cfg, root.Path)
			break
		}
	}
	if candidate == "" {
		writeError(w, http.StatusBadRequest, "Invalid path", "Path is not a configured local model folder")
		return
	}
	if !registered {
		writeError(w, http.StatusConflict, "Location is not eligible for local deletion", "This location is not a currently configured local scan or download root")
		return
	}

	// Anchored scope with symlink-component rejection and alias-race binding
	// checks — the established selected-delete opener, unchanged.
	repoRoot, physicalRepo, err := openSelectedLocalRepo(candidate, s.selectedDeleteHooks.beforeRootOpen)
	if err != nil {
		writeError(w, http.StatusConflict, "Selection is unsafe", err.Error())
		return
	}
	defer repoRoot.Close()
	if s.selectedDeleteHooks.afterRootOpen != nil {
		s.selectedDeleteHooks.afterRootOpen()
	}
	opened, openedErr := repoRoot.Stat(".")
	bound, boundErr := os.Stat(candidate)
	if openedErr != nil || boundErr != nil || !os.SameFile(opened, bound) {
		writeError(w, http.StatusConflict, "Selection is stale", "The configured location changed while deletion was being admitted")
		return
	}

	// Configured-descendant protection with the established semantics: an
	// unresolved or repo-owning boundary refuses (selectedDeleteExclusions
	// returns !ok), and a configured root nested inside this folder also
	// refuses, because removing the whole folder would remove that other
	// registered root with it.
	selected := &cacheSelectionLocation{ID: "local-folder", Source: cacheSourceLocal, Path: candidate, kind: "local"}
	excluded, boundariesComplete := selectedDeleteExclusions(cfg, selected, physicalRepo, filepath.Dir(filepath.Dir(physicalRepo)))
	if !boundariesComplete {
		writeError(w, http.StatusConflict, "Location could not be verified", "A configured descendant boundary could not be safely resolved")
		return
	}
	if len(excluded) > 0 {
		writeError(w, http.StatusConflict, "Location could not be verified", "A configured scan-root boundary is nested inside this model folder; whole-folder deletion is refused")
		return
	}

	// In-process destructive window over the whole folder: conflicts with any
	// active or queued writer inside it and holds the dispatch gate, the same
	// directory-scope primitive the whole-repository endpoint uses.
	release, ok := s.jobs.beginCacheMutation(physicalRepo)
	if !ok {
		writeError(w, http.StatusConflict, "Repository is busy", "An active download or another cache operation is using this repository; retry when it finishes")
		return
	}
	defer release()
	if s.selectedDeleteHooks.afterReservation != nil {
		s.selectedDeleteHooks.afterReservation()
	}
	opened, openedErr = repoRoot.Stat(".")
	bound, boundErr = os.Stat(candidate)
	if openedErr != nil || boundErr != nil || !os.SameFile(opened, bound) {
		writeError(w, http.StatusConflict, "Selection is stale", "The configured location changed while deletion was being admitted")
		return
	}

	// Cross-process admission against live writers in other processes sharing
	// this local root: exclusive tree admission over the whole model folder —
	// shared on ancestors, exclusive on the folder before any descent — so a
	// flat writer under or above the tree, including one already admitted for
	// a file inside it that does not exist yet, refuses with the established
	// 409 family, and the ownerRoot-confined removal below runs inside the
	// held tree lease. The lease scales with the tree's directories, not its
	// files, and the tree path raises the ownership file-descriptor limit for
	// its window the same way the cache twin does.
	flatAdmission, err := hfdownloader.OpenFlatAdmission(r.Context(), "")
	if err != nil {
		writeCacheDeleteAdmission(w, err)
		return
	}
	treeRelease, err := flatAdmission.AdmitTreeRemoval(r.Context(), physicalRepo)
	if err != nil {
		writeCacheDeleteAdmission(w, err)
		return
	}
	defer treeRelease()

	// Single-model gate (additive, fail-closed): the whole-folder unit is
	// available only while the folder holds exactly one model's files. The
	// classification runs under the held tree lease — admitted writers cannot
	// change the contents — and refuses before anything is removed.
	names, err := localFolderFileNames(repoRoot)
	if err != nil {
		writeError(w, http.StatusConflict, "Location could not be verified", err.Error())
		return
	}
	keys, unclassified := smartdl.SingleModelFolderKeys(names)
	if reason := singleModelFolderReason(len(keys), unclassified, false); reason != "" {
		writeError(w, http.StatusConflict, "Folder is not a single model", reason)
		return
	}

	ownerRoot, modelName, err := openLocalFolderOwner(repoRoot, physicalRepo)
	if err != nil {
		writeError(w, http.StatusConflict, "Selection is stale", err.Error())
		return
	}
	defer ownerRoot.Close()
	opened, openedErr = repoRoot.Stat(".")
	bound, boundErr = os.Stat(candidate)
	if openedErr != nil || boundErr != nil || !os.SameFile(opened, bound) {
		writeError(w, http.StatusConflict, "Selection is stale", "The configured location changed while deletion was being admitted")
		return
	}

	// The whole folder is the removal unit. The owner-anchored Root confines
	// the recursive removal to this single entry of the validated owner
	// directory: Root.RemoveAll unlinks symlink entries without following
	// them and refuses any component that would escape the root.
	if err := ownerRoot.RemoveAll(modelName); err != nil {
		writeJSON(w, http.StatusOK, map[string]any{"success": false, "message": "Model folder was only partially removed", "errors": []string{err.Error()}})
		return
	}
	if _, err := ownerRoot.Lstat(modelName); err == nil {
		writeJSON(w, http.StatusOK, map[string]any{"success": false, "message": "Model folder was only partially removed", "errors": []string{"the model folder is still present after removal"}})
		return
	} else if !os.IsNotExist(err) {
		writeJSON(w, http.StatusOK, map[string]any{"success": false, "message": "Model folder was only partially removed", "errors": []string{err.Error()}})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"success": true,
		"message": fmt.Sprintf("Deleted the whole model folder for %s", repo),
	})
}

// handleFriendlyViewOnlyCacheDelete removes the friendly-view tree of a model
// whose Hub repository is absent, applying the established friendly leg's
// safety layers: server-derived path only, cache containment, expected
// structure, symlink rejection, resolved-path confinement, the in-process
// destructive window, cache-owned tree admission, and safeDeleteFriendlyPath
// for the removal itself. Partial removal answers with the established
// 200-with-errors shape.
func (s *Server) handleFriendlyViewOnlyCacheDelete(w http.ResponseWriter, r *http.Request, repo string, parts []string, absCacheDir, absFriendly string) {
	friendlyInfo, err := os.Lstat(absFriendly)
	if os.IsNotExist(err) {
		writeError(w, http.StatusNotFound, "Repository not found in cache", repo)
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "Failed to check path", err.Error())
		return
	}
	if friendlyInfo.Mode()&os.ModeSymlink != 0 {
		writeError(w, http.StatusBadRequest, "Invalid path", "Cannot delete symlinked directories")
		return
	}
	if !friendlyInfo.IsDir() {
		writeError(w, http.StatusBadRequest, "Invalid path", "Friendly view entry is not a directory")
		return
	}
	absCacheDirWithSep := absCacheDir + string(filepath.Separator)
	if !hfdownloader.PathInside(absCacheDir, absFriendly) || absFriendly == absCacheDir {
		writeError(w, http.StatusBadRequest, "Invalid path", "Path outside cache directory")
		return
	}
	rel, relErr := filepath.Rel(absCacheDir, absFriendly)
	if relErr != nil || rel != filepath.Join("models", parts[0], parts[1]) {
		writeError(w, http.StatusBadRequest, "Invalid path", "Path does not match expected cache structure")
		return
	}
	realFriendly, err := filepath.EvalSymlinks(absFriendly)
	if err != nil {
		writeError(w, http.StatusBadRequest, "Invalid path", "Cannot resolve repository path safely")
		return
	}
	if realFriendly != absFriendly && (!hfdownloader.PathInside(absCacheDir, realFriendly) || realFriendly == absCacheDir) {
		writeError(w, http.StatusBadRequest, "Invalid path", "Resolved path outside cache directory")
		return
	}

	release, ok := s.jobs.beginCacheMutation(absFriendly)
	if !ok {
		writeError(w, http.StatusConflict, "Repository is busy", "An active download or another cache operation is using this repository; retry when it finishes")
		return
	}
	defer release()
	admission, err := hfdownloader.OpenCacheAdmission(r.Context(), absCacheDir)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "Failed to delete cache", err.Error())
		return
	}
	friendlyRelease, err := admission.AdmitTreeRemoval(r.Context(), absFriendly)
	if err != nil {
		writeCacheDeleteAdmission(w, err)
		return
	}
	defer friendlyRelease()

	if err := safeDeleteFriendlyPath(absFriendly, absCacheDirWithSep); err != nil && !os.IsNotExist(err) {
		writeJSON(w, http.StatusOK, map[string]any{"success": false, "message": "Friendly view removal failed", "errors": []string{err.Error()}})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"success": true,
		"message": fmt.Sprintf("Deleted %s from cache", repo),
	})
}

// openLocalFolderOwner anchors the validated model folder's owner directory
// the same way openSelectedLocalRepo anchors the folder itself: open the
// resolved path, then require the opened handle to match every observed
// binding, so a swapped alias cannot retarget the final directory removal.
// The returned Root confines RemoveAll to this single entry of the original
// owner directory.
func openLocalFolderOwner(repoRoot *os.Root, physicalRepo string) (*os.Root, string, error) {
	ownerDir, name := filepath.Dir(physicalRepo), filepath.Base(physicalRepo)
	ownerRoot, err := os.OpenRoot(ownerDir + string(filepath.Separator) + ".")
	if err != nil {
		return nil, "", fmt.Errorf("model folder owner could not be opened: %w", err)
	}
	opened, err := ownerRoot.Stat(".")
	if err != nil {
		ownerRoot.Close()
		return nil, "", fmt.Errorf("model folder owner could not be inspected: %w", err)
	}
	bound, err := os.Stat(ownerDir)
	if err != nil || !os.SameFile(opened, bound) {
		ownerRoot.Close()
		return nil, "", fmt.Errorf("model folder owner changed while deletion was being admitted")
	}
	entry, err := ownerRoot.Lstat(name)
	if err != nil || !entry.IsDir() || entry.Mode()&os.ModeSymlink != 0 {
		ownerRoot.Close()
		return nil, "", fmt.Errorf("model folder changed while deletion was being admitted")
	}
	anchor, err := repoRoot.Stat(".")
	if err != nil || !os.SameFile(entry, anchor) {
		ownerRoot.Close()
		return nil, "", fmt.Errorf("model folder changed while deletion was being admitted")
	}
	return ownerRoot, name, nil
}

// localFolderFileNames enumerates every non-directory entry's
// folder-relative name (slash-separated, per the fs.WalkDir contract) inside
// the admitted folder through the same rooted walk the selected-delete path
// uses: directory opens stay anchored, symlinked directories are never
// descended (their contents are also never removed), and any read failure
// aborts the enumeration instead of yielding a partial list. The relative
// path — not just the base name — feeds the single-model classifier, so
// parent directories stay part of the key.
func localFolderFileNames(root *os.Root) ([]string, error) {
	var names []string
	err := fs.WalkDir(localSelectionWalkFS{root: root}, ".", func(name string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if name == "." || entry.IsDir() {
			return nil
		}
		names = append(names, name)
		return nil
	})
	if err != nil {
		return nil, err
	}
	return names, nil
}

// writeCacheDeleteAdmission reports a refused or failed cache-tree admission before anything
// is removed: a conflict keeps the endpoint's accepted 409; any other failure stops the
// deletion rather than proceeding without cross-process exclusion.
func writeCacheDeleteAdmission(w http.ResponseWriter, err error) {
	if errors.Is(err, hfdownloader.ErrOwnershipBusy) {
		writeError(w, http.StatusConflict, "Repository is busy", "An active download or another cache operation is using this repository; retry when it finishes")
		return
	}
	writeError(w, http.StatusInternalServerError, "Failed to delete cache", err.Error())
}

// isValidRepoComponent checks if a repository owner or name contains only safe characters.
// Allows: alphanumeric, dash (-), underscore (_), and period (.)
// This matches HuggingFace's naming conventions.
func isValidRepoComponent(s string) bool {
	if s == "" {
		return false
	}
	for _, r := range s {
		if !((r >= 'a' && r <= 'z') ||
			(r >= 'A' && r <= 'Z') ||
			(r >= '0' && r <= '9') ||
			r == '-' || r == '_' || r == '.') {
			return false
		}
	}
	// Additional check: component must not be "." or ".."
	if s == "." || s == ".." {
		return false
	}
	return true
}

// safeDeleteFriendlyPath safely deletes the friendly view path with security checks.
func safeDeleteFriendlyPath(friendlyPath, absCacheDirWithSep string) error {
	absFriendlyPath, err := filepath.Abs(friendlyPath)
	if err != nil {
		return err
	}

	// Check it's within cache
	if !strings.HasPrefix(absFriendlyPath+string(filepath.Separator), absCacheDirWithSep) {
		return fmt.Errorf("friendly path outside cache")
	}

	// Check it's not a symlink at the top level
	info, err := os.Lstat(absFriendlyPath)
	if err != nil {
		return err // Doesn't exist, that's fine
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("friendly path is a symlink")
	}

	// Resolve symlinks and verify again
	realPath, err := filepath.EvalSymlinks(absFriendlyPath)
	if err == nil && realPath != absFriendlyPath {
		if !strings.HasPrefix(realPath+string(filepath.Separator), absCacheDirWithSep) {
			return fmt.Errorf("resolved friendly path outside cache")
		}
	}

	return os.RemoveAll(absFriendlyPath)
}

// parseCommandFilters extracts filter information from a manifest command string.
// Returns isFiltered (bool) and the filter string.
func parseCommandFilters(command string) (bool, string) {
	if command == "" {
		return false, ""
	}

	// Look for filter flags: -f, -F, --filters
	// Format examples:
	//   -f "q4_k_m,q5_k_m"
	//   -F q4_k_m
	//   --filters "q4_k_m"
	filters := ""
	isFiltered := false

	parts := splitCommand(command)

	for i := 0; i < len(parts); i++ {
		part := parts[i]
		if part == "-f" || part == "-F" || part == "--filters" || part == "--include" {
			isFiltered = true
			// Next part is the filter value
			if i+1 < len(parts) {
				filters = parts[i+1]
				i++
			}
		} else if strings.HasPrefix(part, "-f=") || strings.HasPrefix(part, "-F=") || strings.HasPrefix(part, "--filters=") || strings.HasPrefix(part, "--include=") {
			isFiltered = true
			// Filter value is after =
			idx := strings.Index(part, "=")
			if idx != -1 {
				filters = part[idx+1:]
			}
		}
	}

	return isFiltered, filters
}

// splitCommand splits a command string into parts, respecting quoted strings.
func splitCommand(command string) []string {
	var parts []string
	var current strings.Builder
	inQuote := false
	quoteChar := rune(0)

	for _, r := range command {
		switch {
		case (r == '"' || r == '\'') && !inQuote:
			inQuote = true
			quoteChar = r
		case r == quoteChar && inQuote:
			inQuote = false
			quoteChar = 0
		case r == ' ' && !inQuote:
			if current.Len() > 0 {
				parts = append(parts, current.String())
				current.Reset()
			}
		default:
			current.WriteRune(r)
		}
	}
	if current.Len() > 0 {
		parts = append(parts, current.String())
	}

	return parts
}

// humanSizeBytes converts bytes to human-readable format.
func humanSizeBytes(b int64) string {
	const unit = 1024
	if b < unit {
		return fmt.Sprintf("%d B", b)
	}
	div, exp := int64(unit), 0
	for n := b / unit; n >= unit; n /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %ciB", float64(b)/float64(div), "KMGTPE"[exp])
}
