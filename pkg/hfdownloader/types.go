// Copyright 2025
// SPDX-License-Identifier: Apache-2.0

package hfdownloader

import (
	"os"
	"time"
)

// Job defines what to download from the HuggingFace Hub.
//
// A Job specifies the repository, revision, and optional filters for selecting
// which files to download. The Repo field is required and must be in
// "owner/name" format (e.g., "TheBloke/Mistral-7B-Instruct-v0.2-GGUF").
//
// Example:
//
//	job := hfdownloader.Job{
//	    Repo:     "TheBloke/Mistral-7B-Instruct-v0.2-GGUF",
//	    Revision: "main",
//	    Filters:  []string{"q4_k_m"},
//	}
type Job struct {
	// Repo is the repository ID in "owner/name" format.
	// This field is required.
	//
	// Examples:
	//   - "TheBloke/Mistral-7B-Instruct-v0.2-GGUF"
	//   - "meta-llama/Llama-2-7b"
	//   - "facebook/flores" (dataset)
	Repo string

	// IsDataset indicates this is a dataset repo, not a model.
	// When true, the HuggingFace datasets API is used instead of the models API.
	IsDataset bool

	// Revision is the branch, tag, or commit SHA to download.
	// If empty, defaults to "main".
	//
	// Examples:
	//   - "main" (default branch)
	//   - "v1.0" (tag)
	//   - "abc123" (commit SHA)
	Revision string

	// BranchVariant marks an analyzer-recognized EXL2/EXL3 quantization branch.
	// The download covers the whole branch named by Revision (filters are not
	// allowed) and is stored in an isolated location keyed by the resolved
	// commit (HF cache) or by the revision in an app-owned payload directory
	// (local/flat mode), so two variants with identical file names cannot
	// overwrite each other. A completed variant manifest is written for
	// presence checks.
	BranchVariant bool

	// Filters define case-insensitive direct selection matches against the full
	// repository-relative path for any file type (not only LFS blobs). Recognized
	// dataset group filters may also select files by dataset membership. If empty,
	// all files are downloaded.
	//
	// Each filter is matched against repository-relative paths: a file is a direct
	// match if its path contains any filter string (substring mode, the default) or,
	// when ExactMatch is set, if the filter matches the path by the exact-mode
	// component and path forms described on ExactMatch. Exact filters can use
	// "./name" to select only the literal root-level basename; nested artifacts
	// use their full relative path. Excludes are applied before selection: a file
	// that matches a filter but is excluded does not confirm selection. After
	// Excludes are applied, at least one file must directly match or be selected
	// by recognized dataset membership, or the scan fails with ErrNoFilterMatch.
	//
	// The planner may additionally retain companion/metadata files in the plan
	// after a successful direct selection (e.g., mmproj companions for GGUF,
	// or config/tokenizer JSON for non-GGUF downloads).
	//
	// Examples:
	//   - []string{"q4_0"} matches "model.Q4_0.gguf"
	//   - []string{"q4_k_m", "q5_k_m"} matches either quantization
	//   - []string{"config.json"} matches a plain (non-LFS) config file
	Filters []string

	// Excludes specify patterns to exclude from download, matched case-insensitively.
	// Files matching any exclude pattern will be skipped, even if they match a filter.
	// Excludes are applied after filters.
	//
	// Examples:
	//   - []string{".md"} excludes all markdown files
	//   - []string{"fp16", "fp32"} excludes full precision models
	//   - []string{"onnx"} excludes ONNX format files
	//
	// Credits: Feature suggested by jeroenkroese (#41)
	Excludes []string

	// ExactMatch controls how Filters are matched. When false (the default),
	// each filter is matched as a case-insensitive substring of the complete
	// repository-relative path (see Filters). When true, filters select by
	// repository-relative path form:
	//
	//   - a filter ending in "/" selects descendants of that directory at a
	//     path-component boundary;
	//   - a filter beginning with "." and containing no "/" is an extension
	//     selector (for example ".safetensors");
	//   - "./name" is an additive selector for the literal root-level basename,
	//     so it does not match a same-named file in a subdirectory;
	//   - a filter containing "/" is a complete repository-relative path;
	//   - any other filter matches a directory component or the basename as a
	//     whole delimiter-bounded segment (segments are split on '-', '.', and
	//     spaces; underscores stay within a segment).
	//
	// The segment form lets a filter like "q6_k" select "model-Q6_K.gguf"
	// without also matching "model-UD-Q6_K_XL.gguf". A directory-component
	// filter such as "unet" selects files below a unet/ directory, and a full
	// slash path such as "weights/model.gguf" matches only that path. The "./"
	// form is reserved for exact mode; without ExactMatch, filters retain their
	// existing substring behavior.
	//
	// Excludes are always matched as substrings, regardless of this setting.
	ExactMatch bool

	// StrictFiles reinterprets Filters as a strict manual file selection: each
	// filter is one complete repository-relative file path, matched against
	// the walked tree by exact spelling (case-sensitive). Nothing else may
	// select: no substring widening, no basename aliasing (a single-segment
	// entry names the root-level file only), no companion or metadata
	// retention, no GGUF inference, and no dataset-membership selection.
	// ExactMatch has no effect in this mode and never splits job identity
	// for a strict request. A leading "./" is stripped from any entry and
	// "\" separators are normalized away, matching the established
	// "./name" request spelling; after that, repeated spellings collapse to
	// one entry and two entries differing only in case are rejected (they
	// are one file on case-insensitive filesystems).
	//
	// The selection is all-or-nothing: Filters must be non-empty, every
	// selected path must exist at the resolved revision spelled exactly that
	// way (otherwise ErrNoFileMatch names the missing paths), and the
	// canonical-path rule of ValidateFileSelection applies to every entry.
	// StrictFiles cannot be combined with Excludes, AppendFilterSubdir, or a
	// branch variant (ErrInvalidFileSelection from validate, before any
	// network work). Storage, verification, resume, and revision isolation
	// are unchanged: this flag only narrows plan composition.
	StrictFiles bool

	// AppendFilterSubdir puts each filter's matched files in a subdirectory
	// named after the filter. Useful for organizing multiple quantizations.
	//
	// When true, a file matching filter "q4_0" would be saved as:
	//   <output>/<repo>/q4_0/<filename>
	// Instead of:
	//   <output>/<repo>/<filename>
	//
	// Only single-component group/token filters are supported because the
	// filter becomes a destination directory name. Path-shaped filters (any
	// filter containing "/" or "\", including a "./" prefix or trailing
	// separator, or the "."/".." components) must use
	// AppendFilterSubdir=false and cause PlanRepo and Download to return
	// ErrAppendFilterSubdirPathFilter before any network or plan work.
	AppendFilterSubdir bool

	// LocalRepo overrides the destination folder path when set.
	// Files are fetched from Repo but stored as if they belong to LocalRepo.
	// Use when downloading from an upstream repo (e.g. mmproj from a base
	// model) but wanting the files saved alongside a different model's files.
	// When empty, Repo is used for the destination path (default behaviour).
	LocalRepo string

	// ShardRanges narrows a filtered selection to specific shards of split
	// files. The value is a comma-separated list of 1-based inclusive spans
	// such as "1-100,120-185" (a bare "N" selects the single index N); it is
	// only meaningful together with a non-empty Filters selection. Within
	// each matched shard family — files named in the established split form
	// "<prefix>-NNNNN-of-MMMMM.<ext>" — shards are ordered by their written
	// shard number and indexed 1..M in that order, and only shards whose
	// index falls inside the spans are planned. Ranges therefore address
	// POSITIONS in written-number order, not the written numbers themselves:
	// for a family whose written shard numbers contain gaps the positions and
	// the numbers differ (for complete families they coincide). Files that
	// are not shard-shaped (configs, index files, unsharded weights) are
	// never affected, and ranges only narrow: a filter naming an absent path
	// keeps its established ErrNoFilterMatch behavior. A malformed expression
	// or ranges without filters fail validation with ErrInvalidShardRanges
	// before any network work; ranges that empty the selection fail with
	// ErrNoFilterMatch even when retained companion files that matched
	// nothing remain planned, and ineffective ranges surface as
	// Plan.Notices instead of failing.
	ShardRanges string
}

// Settings configures download behavior.
//
// All fields have sensible defaults. CacheDir specifies where the
// HuggingFace cache structure will be created.
//
// Example with defaults:
//
//	cfg := hfdownloader.Settings{
//	    CacheDir: "~/.cache/huggingface",
//	}
//
// Example with full configuration:
//
//	cfg := hfdownloader.Settings{
//	    CacheDir:           "~/.cache/huggingface",
//	    Concurrency:        8,
//	    MaxActiveDownloads: 4,
//	    MultipartThreshold: "32MiB",
//	    Verify:             "sha256",
//	    Retries:            4,
//	    Token:              os.Getenv("HF_TOKEN"),
//	}
type Settings struct {
	// OwnershipDir selects the external ownership realm for flat OutputDir mode.
	// Cache mode derives independent control roots from frozen HubDir and CacheDir;
	// a non-empty OwnershipDir is rejected rather than selecting another namespace.
	OwnershipDir string

	// CacheDir is the HuggingFace cache root directory.
	// Downloads use the official HF Hub cache structure:
	//   <CacheDir>/hub/models--<owner>--<repo>/blobs/
	//   <CacheDir>/hub/models--<owner>--<repo>/snapshots/<commit>/
	// With a friendly view at:
	//   <CacheDir>/models/<owner>/<repo>/
	//
	// If empty, defaults to ~/.cache/huggingface (or HF_HOME env var).
	CacheDir string
	// HubDir freezes the exact Hub storage directory when nonempty. Empty
	// retains normal ENV resolution at cache construction, even with CacheDir.
	HubDir string

	// OutputDir is DEPRECATED. Use CacheDir instead.
	// If set, falls back to legacy flat directory structure for compatibility.
	// Will be removed in a future version.
	OutputDir string

	// Concurrency is the number of parallel HTTP connections per file
	// when using multipart downloads. Higher values can improve speed
	// on fast networks but increase memory usage.
	// If <= 0, defaults to 8.
	Concurrency int

	// MaxActiveDownloads limits simultaneous transfers, not ownership waiters.
	// A waiter returns its slot and reacquires it before transfer; failed
	// acquisition leaves the slot returned. If <= 0, defaults to GOMAXPROCS.
	MaxActiveDownloads int

	// MultipartThreshold is the minimum file size to use multipart downloads.
	// Files smaller than this are downloaded in a single request.
	// Accepts human-readable sizes: "32MiB", "256MB", "1GiB", etc.
	// If empty, defaults to "256MiB".
	MultipartThreshold string

	// Verify selects integrity checks for all files, including LFS:
	//   - "none": no content hash; HTTP/range validation still applies.
	//   - "size" (default): exact size and validated coverage, normally without
	//     a full-file reread. Existing-file skip checks, inherited .part bytes,
	//     unpinned identities, known digests with unknown size, and resumed
	//     ProofPending records may still require hashing.
	//   - "sha256": known digests are proved before publication with at most one
	//     full-file read; eligible fresh sequential ranged transfers hash while
	//     writing. With no known digest, HEAD-ETag checks remain post-publication.
	//   - "etag": known digests use the same pre-publication proof; non-LFS
	//     ETag-only files retain their historical no-post-check behavior.
	// Known digests are never hashed only after publication. ProofPending
	// preserves required proof across crashes/mode changes; "none" opts out.
	// See doc.go for resume/framing rules and mode exceptions.
	Verify string

	// Retries is the maximum number of retry attempts per HTTP request.
	// Each retry uses exponential backoff with jitter.
	// If <= 0, defaults to 4.
	Retries int

	// BackoffInitial is the initial delay before the first retry.
	// Accepts duration strings: "400ms", "1s", "2s", etc.
	// If empty, defaults to "400ms".
	BackoffInitial string

	// BackoffMax is the maximum delay between retries.
	// The actual delay grows exponentially but caps at this value.
	// If empty, defaults to "10s".
	BackoffMax string

	// StallTimeout aborts a body-read attempt that stops delivering bytes for
	// this long, then retries from the current on-disk offset. Without it a
	// stalled-but-open connection hangs the download forever.
	//
	// Accepts duration strings: "20s", "2m", etc. An empty value (library
	// callers that leave it unset) uses the protective default of 20s; an
	// explicit "0" or "0s" disables the watchdog.
	StallTimeout string

	// Token is the HuggingFace access token for private or gated repos.
	// Get yours at: https://huggingface.co/settings/tokens
	// The Settings struct does not read the environment itself; library
	// callers pass the token explicitly (e.g. os.Getenv("HF_TOKEN")). The
	// hfdesk server resolves tokens in this order: --token flag, HF_TOKEN
	// environment variable, then config-file token.
	Token string

	// Endpoint is the base URL for HuggingFace Hub API.
	// Use this to specify a custom mirror or enterprise endpoint.
	// If empty, defaults to "https://huggingface.co".
	//
	// Examples:
	//   - "https://huggingface.co" (default)
	//   - "https://hf-mirror.com" (China mirror)
	//   - "https://your-enterprise.com/hf" (enterprise)
	//
	// Credits: Feature suggested by windtail (#38)
	Endpoint string

	// NoManifest disables writing the optional friendly-view hfd.yaml manifest
	// file after download. A branch variant's completion manifest is the
	// downloaded-status record, so it is always written.
	NoManifest bool

	// DisableXet turns the native Xet transport off for this run. The zero
	// value keeps the capability-gated selection: when the hfdesk-xet helper
	// is installed next to the executable, an eligible file may transfer
	// through it; otherwise every file keeps the HTTP path. A run with an
	// active speed limit (MaxSpeed) also keeps new files on HTTP; see MaxSpeed.
	//
	// When set, the run performs no Xet work at all: no helper discovery or
	// capability probe, no Xet metadata request and no helper process. Every
	// file then runs the unchanged HTTP path. The setting is an explicit
	// opt-out, never a capability verdict: it does not fail a download that
	// would otherwise have used the helper.
	DisableXet bool

	// NoFriendlyView disables creating the friendly view symlinks (models/, datasets/).
	// When set, only the HF cache structure (hub/) is created.
	// This also skips writing the rebuild.sh script since there's nothing to rebuild.
	NoFriendlyView bool

	// Command is the CLI command string used to initiate this download.
	// If set, it will be included in the manifest file (hfd.yaml).
	// The token is automatically stripped from the command for security.
	// Used internally by the CLI; library users typically don't set this.
	Command string

	// Proxy configures HTTP/HTTPS/SOCKS5 proxy settings for downloads.
	// If nil or empty, falls back to environment variables (HTTP_PROXY, etc).
	//
	// Example configurations:
	//   - HTTP proxy: &ProxyConfig{URL: "http://proxy:8080"}
	//   - SOCKS5 proxy: &ProxyConfig{URL: "socks5://proxy:1080"}
	//   - With auth: &ProxyConfig{URL: "http://proxy:8080", Username: "user", Password: "pass"}
	//   - Disable env proxy: &ProxyConfig{NoEnvProxy: true}
	Proxy *ProxyConfig

	// MaxSpeed caps the aggregate download throughput, as a human-readable
	// bytes-per-second value: "2MB", "500KB", "1.5MiB", etc. Empty or "0"
	// means unlimited. The cap is global across every file and connection in
	// the download, so concurrent transfers share the budget instead of each
	// getting the full rate.
	//
	// While a positive cap is active, a new Xet selection is not activated:
	// the cap cannot bound the Xet helper's transfer, so the file stays on
	// the paced HTTP path and one bounded warning per run explains it. A
	// transfer that already started is never interrupted. See doc.go.
	MaxSpeed string

	// SpeedLimiter, when non-nil, is the shared token-bucket used to pace
	// downloads, taking precedence over MaxSpeed. The server sets this to a
	// single process-wide limiter so the cap applies across all running jobs;
	// library callers can leave it nil and just set MaxSpeed.
	SpeedLimiter *RateLimiter

	// CleanupPartialsOnCancel, when non-nil, decides whether explicit cancel
	// removes this run's partials. Pause/internal abort preserves resumable
	// state; the persistent destination lock is never removed. A ranged cancel
	// in the pre-placement window also retains its complete staging pair. When
	// nil, partial files are preserved for resume.
	CleanupPartialsOnCancel func() bool

	// OnPartialFile, when non-nil, is called for every per-file
	// destination the downloader touches during a run. The downloader
	// calls it with finalize=false once a per-file goroutine has
	// computed its destination path and decided to download (not
	// skip), and again with finalize=true once the file is fully
	// assembled and renamed to its final location. A cancel/pause that
	// lands between those two calls leaves the dst in the caller's
	// tracking set, which is exactly the set of partial files that
	// belong to this run and are safe to remove if the run ends in a
	// terminal non-resumable state.
	//
	// The callback runs from per-file downloader goroutines. Callers
	// are responsible for serializing access to whatever state they
	// maintain.
	//
	// The downloader does not interpret the callback's return; it is
	// fire-and-forget. The downloader still calls
	// CleanupPartialsOnCancel for the in-flight direct-cancel cleanup
	// path; OnPartialFile is for callers that need per-job scoping
	// after the run ends (e.g. the server's pause → cancel cleanup).
	OnPartialFile func(dst string, finalize bool)

	// OnPlanComplete is called once after the repository plan has been
	// successfully built and before any planned file is skipped or modified.
	// The callback receives an independent copy, including the resolved commit
	// used for snapshot paths. It is intended for callers that must reserve the
	// concrete destinations for the full plan lifecycle.
	OnPlanComplete func(plan Plan)

	// xet is the native-Xet transport boundary: the helper capability probe
	// and the reconstruction driver. It is unexported on purpose: Xet headers,
	// CAS credentials and the helper are internal transport details, never
	// public configuration. Nil lets Download resolve the installed helper
	// (xet_install.go) and otherwise keeps every transfer on the HTTP path;
	// tests inject a fake to exercise selection without spawning a process, or
	// the sidecar client against a fake helper process. DisableXet wins over
	// this seam: a disabled run never consults or closes an injected transport.
	xet *xetTransport
}

// ProgressEvent represents a progress update during download.
//
// Events are emitted throughout the download process to allow for
// progress display, logging, or integration with other systems.
//
// The Event field indicates the type of event:
//   - "scan_start": Repository scanning has begun
//   - "plan_item": A file has been added to the download plan
//   - "file_start": Download of a file has started
//   - "file_preparing": Local preparation before transfer is running
//   - "file_progress": Periodic progress update during download, including
//     the last response-read and local-write activity, the cumulative bytes
//     read this run, and whether local work is in flight
//   - "file_done": File download complete (check Message for "skip" info)
//   - "retry": A retry attempt is being made
//   - "error": An error occurred
//   - "done": All downloads complete
type ProgressEvent struct {
	// Time is when the event occurred (UTC).
	Time time.Time `json:"time"`

	// Level is the log level: "debug", "info", "warn", "error".
	// Empty defaults to "info".
	Level string `json:"level,omitempty"`

	Event string `json:"event"`

	Repo string `json:"repo,omitempty"`

	// Revision is the branch/tag/commit being downloaded.
	Revision string `json:"revision,omitempty"`

	// Path is the relative file path within the repository.
	Path string `json:"path,omitempty"`

	// Used in "file_progress" events.
	Bytes int64 `json:"bytes,omitempty"`

	// Total is the total expected size in bytes.
	Total int64 `json:"total,omitempty"`

	// Downloaded is the cumulative bytes downloaded so far.
	Downloaded int64 `json:"downloaded,omitempty"`

	// LastReadAt is when a successful response-body read last delivered bytes
	// for this file. The server compares it with the current time to tell a
	// transfer that is waiting on the network from one blocked on local writes.
	LastReadAt time.Time `json:"lastReadAt,omitempty"`

	// LastLocalWriteAt is when the file last made local progress: staging
	// creation, claim record I/O, preallocation, a checkpoint fsync, or a
	// completed payload write. It is reported for activity context; a
	// completed write alone does not select the writing phase.
	LastLocalWriteAt time.Time `json:"lastLocalWriteAt,omitempty"`

	// ReadBytes is the cumulative bytes this run has read from the response
	// body. Download speed and ETA derive from it; already-present resume
	// bytes are never counted.
	ReadBytes int64 `json:"readBytes,omitempty"`

	// LocalWorkInFlight is true while a staging creation/preallocation call or
	// a payload WriteAt is blocked in progress. The server keeps the file
	// writing for as long as this is set, regardless of the last completed
	// write's age.
	LocalWorkInFlight bool `json:"localWorkInFlight,omitempty"`

	// ActivityOnly marks a file_progress emitted during local preparation. It
	// carries activity timestamps but no transfer-byte progress, so the server
	// classifies the file without touching downloaded bytes.
	ActivityOnly bool `json:"activityOnly,omitempty"`

	// Attempt is the retry attempt number (1-based).
	// Only set in "retry" events.
	Attempt int `json:"attempt,omitempty"`

	// Message contains additional context or error details.
	// For "file_done" events, may contain "skip (reason)" if skipped.
	Message string `json:"message,omitempty"`

	IsLFS bool `json:"isLfs,omitempty"`
}

// ProgressFunc is a callback for receiving progress events.
//
// Implement this to display progress in a UI, log events, or track downloads.
// The callback is invoked from multiple goroutines and should be thread-safe.
//
// Example:
//
//	progress := func(e hfdownloader.ProgressEvent) {
//	    switch e.Event {
//	    case "file_start":
//	        fmt.Printf("Downloading: %s\n", e.Path)
//	    case "file_done":
//	        fmt.Printf("Complete: %s\n", e.Path)
//	    case "error":
//	        fmt.Printf("Error: %s\n", e.Message)
//	    }
//	}
type ProgressFunc func(ProgressEvent)

// BuildHFCache creates an HFCache from Settings.
// This is the recommended way to get a cache instance.
func (s Settings) BuildHFCache() (*HFCache, error) {
	if s.OwnershipDir != "" {
		return nil, errCacheOwnershipDirNotSupported
	}
	root := s.CacheDir
	if root == "" {
		root = DefaultCacheDir()
	}
	hub := s.HubDir
	if hub == "" {
		hub = os.Getenv("HF_HUB_CACHE")
	}
	return NewHFCacheResolved(root, hub), nil
}
