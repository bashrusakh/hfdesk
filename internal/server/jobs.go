// Copyright 2025
// SPDX-License-Identifier: Apache-2.0

package server

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"path/filepath"
	"reflect"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/bashrusakh/hfdesk/internal/logging"
	"github.com/bashrusakh/hfdesk/pkg/hfdownloader"
)

// jobsLog is the logger of the job manager subsystem. It resolves the current
// default logger on every call, so records reach whichever pipeline the
// application installed.
var jobsLog = logging.NewComponentLogger("jobs")

// JobStatus represents the state of a download job.
type JobStatus string

const (
	JobStatusQueued    JobStatus = "queued"
	JobStatusRunning   JobStatus = "running"
	JobStatusPaused    JobStatus = "paused"
	JobStatusCompleted JobStatus = "completed"
	JobStatusFailed    JobStatus = "failed"
	JobStatusCancelled JobStatus = "cancelled"
)

// Job represents a download job.
type Job struct {
	ID                 string            `json:"id"`
	Repo               string            `json:"repo"`
	Revision           string            `json:"revision"`
	IsDataset          bool              `json:"isDataset,omitempty"`
	Filters            []string          `json:"filters,omitempty"`
	Excludes           []string          `json:"excludes,omitempty"`
	OutputDir          string            `json:"outputDir"`
	HubDir             string            `json:"hubDir,omitempty"` // Exact frozen Hub; OutputDir remains the friendly/app root.
	DestinationWarning string            `json:"destinationWarning,omitempty"`
	Warnings           []string          `json:"warnings,omitempty"`      // The downloader's distinct non-fatal diagnostics (plan notices such as filters_unmatched among them), one entry each in first-arrival order, delivered through warning events and bounded at maxJobWarnings (distinct from the server-computed DestinationWarning).
	LocalDir           string            `json:"localDir,omitempty"`      // Effective local-dir for this job (per-request or server-global)
	LocalRepo          string            `json:"localRepo,omitempty"`     // Override destination folder name (used for upstream mmproj)
	ShardRanges        string            `json:"shardRanges,omitempty"`   // Shard-range selection narrowing the filters (see hfdownloader.Job.ShardRanges)
	BranchVariant      bool              `json:"branchVariant,omitempty"` // Whole EXL branch selected by revision
	Flat               bool              `json:"flat,omitempty"`          // Save real files (flat mode) instead of HF cache layout
	ExactMatch         bool              `json:"exactMatch,omitempty"`    // Match filters by whole name segment, not substring
	Status             JobStatus         `json:"status"`
	Phase              string            `json:"phase,omitempty"` // sub-state while running: "preparing", "writing" or "finalizing"
	Progress           JobProgress       `json:"progress"`
	Error              string            `json:"error,omitempty"`
	CreatedAt          time.Time         `json:"createdAt"`
	StartedAt          *time.Time        `json:"startedAt,omitempty"`
	EndedAt            *time.Time        `json:"endedAt,omitempty"`
	Files              []JobFileProgress `json:"files,omitempty"`

	// StrictFiles marks Filters as an exact manual file selection: each entry
	// is one complete repository-relative path and the job downloads exactly
	// those files (see DownloadRequest.StrictFiles). The normalized selection
	// and this flag are part of job identity, so an identical active strict
	// request deduplicates while a different selection stays an independent
	// job; both persist through the normal snapshot/state machinery so the UI
	// can render the selection ("N files") from /api/jobs.
	StrictFiles bool `json:"strictFiles,omitempty"`

	// AppendFilterSubdir is the request's appendFilterSubdir flag, frozen on
	// the job at creation; the <filter>/ prefix applies only to plan items
	// carrying a destination subdir — the layout invariant's canonical home
	// is jobPlannedWriteEntries.
	AppendFilterSubdir bool `json:"appendFilterSubdir,omitempty"`

	// RouteKey is the download route key requested at creation (internal/audit
	// only). The resolved destination lives in LocalDir; this field is never a
	// path and must not be re-resolved at run time.
	RouteKey string `json:"routeKey,omitempty"`

	cancel     context.CancelFunc `json:"-"`
	generation int                `json:"-"` // Tracks which runJob instance is current
	starting   bool               `json:"-"` // Dispatched to a runJob goroutine but not yet Running (scheduler gate)
	dispatchID uint64             `json:"-"` // Dispatch that owns starting; a worker resolves only its own

	// admission owns the tentative state until its durable write resolves.
	admission *jobAdmission `json:"-"`

	// resumeFloor is the monotonic floor on Progress.DownloadedBytes
	// during the recovery window that starts when ResumeJob re-queues a
	// paused job. While set, applyJobProgress only updates
	// DownloadedBytes when the freshly summed total exceeds the current
	// value, and clears the floor once the sum catches up. This keeps
	// the UI from dropping while the partial sum is dominated by files
	// the downloader has not yet processed, and is then released so a
	// genuine rollback (e.g. downloadSingle's 200 fallback truncating
	// the .part file) is reflected in real time. 0 means no floor.
	resumeFloor int64 `json:"-"`

	// Speed is a moving average over a short window of bytes actually
	// transferred this run (see the file_progress handler), so the reading is
	// steady and resuming a partial repo doesn't count already-present bytes.
	speedSamples []speedSample `json:"-"`
	// speedRunStart is when this run's first speed sample was taken; the
	// whole-run average rate measured from it anchors the ETA estimate.
	speedRunStart time.Time `json:"-"`

	// partialFilesPtr is a pointer to the per-job in-flight file
	// tracker map. Every read and write of the pointer, and every
	// mutation of the pointed-to map, happens under the per-job
	// partialFilesMu: runJob swaps in a fresh map at the start of a
	// run, OnPartialFile mutates that map, cleanupPausedJobPartFiles
	// nils the pointer, and cloneJobLocked holds the mutex across its
	// shallow struct copy and the deep copy of the map. The pointer
	// indirection still matters because cloneJobLocked's whole-struct
	// copy reads the pointer word; that read must happen under
	// partialFilesMu too, or it races runJob's swap (github issue
	// #77).
	//
	// partialFilesMu is a *sync.Mutex (not a value) so that
	// cloneJobLocked's shallow copy reads a single pointer word
	// instead of the mutex's internal state, which the runtime
	// mutates with atomics. Copying the mutex's internal state
	// concurrently with a Lock/Unlock would race with those
	// atomics; copying the pointer does not.
	partialFilesPtr *map[string]struct{}
	partialFilesMu  *sync.Mutex `json:"-"`
}

// jobAdmission is the ownership token of one in-flight durable admission
// (create, resume or retry): only the admission still referenced by
// Job.admission may resolve or roll back that transition.
type jobAdmission struct {
	// prev is the job's last durable state at installation (stand-in for saves).
	prev *Job
	// committed reports that this admission's own state reached disk; it is
	// set under m.mu before saveMu is released.
	committed bool
	// written is the owner's snapshot included in that successful write: the
	// exact state this transition committed, immutable once set.
	written *Job
	// done closes when the admission is resolved; create dedup waits on it.
	done chan struct{}
}

// speedSample is one (time, cumulative-transferred-bytes) point in a job's
// speed window.
type speedSample struct {
	t     time.Time
	bytes int64
}

// JobProgress holds aggregate progress info.
type JobProgress struct {
	TotalFiles      int   `json:"totalFiles"`
	CompletedFiles  int   `json:"completedFiles"`
	TotalBytes      int64 `json:"totalBytes"`
	DownloadedBytes int64 `json:"downloadedBytes"`
	BytesPerSecond  int64 `json:"bytesPerSecond"`
	// EtaSeconds is the server-computed remaining-time estimate; 0 means
	// unknown. It is anchored to the whole-run average rate rather than the
	// displayed speed, because remaining/currentSpeed multiplies any speed
	// wobble by the bytes left and makes the ETA jump.
	EtaSeconds int64 `json:"etaSeconds"`
}

// JobFileProgress holds per-file progress.
type JobFileProgress struct {
	Path       string `json:"path"`
	TotalBytes int64  `json:"totalBytes"`
	Downloaded int64  `json:"downloaded"`
	Status     string `json:"status"` // pending, active, preparing, writing, finalizing, complete, skipped, error

	// readBytes is the last cumulative response-body read count reported for
	// this file. Speed and ETA derive from it; it never includes resume bytes
	// already on disk.
	readBytes int64 `json:"-"`
}

const (
	// activityReadHold is how recently a response-body read must have delivered
	// bytes for the file to count as network-active. A transfer whose reads are
	// fresher than this is pulling data, so any disk write behind it is not the
	// current bottleneck.
	activityReadHold = 1500 * time.Millisecond
)

// classifyActivity decides a file's transfer state from the downloader's last
// read instant and its in-flight local-work flag. A recent read means the
// network is delivering, so the file is active. Local work that is blocked in
// right now means the file is writing. A completed write alone is not writing:
// silence with nothing in flight is a stalled transfer and holds active (a
// preparing file stays preparing for its claim window).
func classifyActivity(status string, lastRead time.Time, inFlight bool, now time.Time) string {
	if !lastRead.IsZero() && now.Sub(lastRead) <= activityReadHold {
		return "active"
	}
	if inFlight {
		return "writing"
	}
	if status == "preparing" {
		return "preparing"
	}
	if status == "writing" {
		// The in-flight local work ended and no read has arrived: the write is
		// no longer happening, so this is a stalled transfer, not local work.
		return "active"
	}
	return status
}

// JobManager manages download jobs.
type JobManager struct {
	mu                sync.RWMutex
	saveMu            sync.Locker
	jobs              map[string]*Job
	config            Config
	statePath         string
	persistStateFile  func(string, []*Job) error
	loadStateFile     func(string) ([]*Job, error)
	fenced            bool
	stopping          bool
	persistenceClosed bool
	opWG              sync.WaitGroup
	closeOnce         sync.Once
	closeDone         chan struct{}
	closeErr          error
	historyErr        error // guarded by mu; terminal history writes finish before runWG.Done
	stateLoadErr      error // guarded by mu; unreadable startup state is preserved, never overwritten
	appendHistory     func(*Job) error
	listeners         []chan *Job
	listenerMu        sync.RWMutex
	wsHub             *WSHub
	wsCoalescer       *jobCoalescer
	// speedLimiter is the process-wide token bucket shared by every running
	// job so the configured cap limits total bandwidth, not per-job. Always
	// non-nil; a 0 limit means unlimited.
	speedLimiter *hfdownloader.RateLimiter
	// runWG tracks in-flight runJob goroutines so shutdown paths (and
	// tests) can wait for every download to actually unwind — not just
	// for Status to flip to Cancelled. Without this a t.TempDir cleanup
	// can race a still-in-flight mkdir inside the downloader and fail
	// with "directory not empty".
	runWG sync.WaitGroup
	// runActivities outlive visible job state and retain each run's immutable
	// destination/plan until its downloader call has actually returned.
	runActivities        map[uint64]*jobWriteActivity
	deleteReservations   map[uint64][]frozenMutationPath
	hfRepoReservations   map[uint64][]frozenMutationPath
	mutationScopes       map[uint64][]frozenMutationPath
	mutationScopeKinds   map[uint64]writeScopeKind
	nextWriteID          uint64
	writeDecisionEpoch   uint64
	writeDecisionChanged chan struct{}
	writeInventory       func(string) (writableNamespaceInventory, bool)
	dispatchPending      bool
	dispatchRunning      bool
}

// wsBroadcastMinGap is the minimum interval between consecutive WebSocket
// broadcasts for the same job. Progress events arriving inside this window
// are coalesced — only the latest job state is flushed when the window
// elapses. Terminal status changes (completed, failed, cancelled, paused)
// bypass this gate and are sent immediately. See github issue #62.
const wsBroadcastMinGap = 250 * time.Millisecond

var errJobManagerStopping = errors.New("job manager is stopping")
var errJobManagerPersistenceClosed = errors.New("job manager persistence is closed")

// errJobAdmissionSuperseded reports a transition replaced before its state was
// committed; the newer state wins.
var errJobAdmissionSuperseded = errors.New("job transition was superseded")

func supersededAdmissionError(jobID string) error {
	return fmt.Errorf("job %s was superseded before its state was persisted: %w", jobID, errJobAdmissionSuperseded)
}

func NewJobManager(cfg Config, wsHub *WSHub) *JobManager {
	return newJobManagerWithStatePath(cfg.captureCacheEnvironment(), wsHub, JobsStatePath())
}

func newJobManagerWithStatePath(cfg Config, wsHub *WSHub, statePath string) *JobManager {
	cfg = cfg.captureCacheEnvironment()
	m := &JobManager{
		saveMu:               &sync.Mutex{},
		jobs:                 make(map[string]*Job),
		runActivities:        make(map[uint64]*jobWriteActivity),
		deleteReservations:   make(map[uint64][]frozenMutationPath),
		hfRepoReservations:   make(map[uint64][]frozenMutationPath),
		mutationScopes:       make(map[uint64][]frozenMutationPath),
		mutationScopeKinds:   make(map[uint64]writeScopeKind),
		writeDecisionChanged: make(chan struct{}),
		config:               cfg,
		statePath:            statePath,
		persistStateFile:     saveJobsState,
		loadStateFile:        loadJobsState,
		appendHistory:        AppendHistory,
		closeDone:            make(chan struct{}),
		wsHub:                wsHub,
		speedLimiter:         hfdownloader.NewRateLimiter(hfdownloader.ParseSize(cfg.MaxSpeed)),
	}
	if wsHub != nil {
		m.wsCoalescer = newJobCoalescer(wsBroadcastMinGap, func(j *Job) {
			wsHub.BroadcastJob(j)
		})
	}
	return m
}

// LoadState restores jobs from jobs_state.json. Call once after NewJobManager,
// before accepting requests. Errors are non-fatal (logged but not returned).
func (m *JobManager) LoadState() {
	m.mu.Lock()
	if m.stopping {
		m.mu.Unlock()
		return
	}
	m.opWG.Add(1)
	m.mu.Unlock()
	defer m.opWG.Done()

	jobs, err := m.loadStateFile(m.statePath)
	if err != nil {
		m.mu.Lock()
		m.stateLoadErr = err
		m.mu.Unlock()
		jobsLog.Warn("could not load jobs state", "error", err)
		return
	}
	m.mu.Lock()
	if m.stopping {
		m.mu.Unlock()
		return
	}
	m.stateLoadErr = nil
	if len(jobs) == 0 {
		m.mu.Unlock()
		return
	}
	legacyResolved := false
	for _, j := range jobs {
		j.cancel = nil
		// Phase is a running-only sub-state; a restored job has no live run.
		j.Phase = ""
		if j.LocalDir == "" && j.HubDir == "" {
			cache := m.config.cacheForRoot(j.OutputDir)
			j.OutputDir, j.HubDir = cache.Root, cache.HubDir()
			j.DestinationWarning = "Legacy job: historical Hub directory is unknown; destination resolved once from recorded app root and startup environment. No files were moved."
			jobsLog.Warn("job destination warning", "job_id", j.ID, "detail", j.DestinationWarning)
			legacyResolved = true
		}
		// Ensure no zombie running/queued jobs survive a restart
		if j.Status == JobStatusRunning || j.Status == JobStatusQueued {
			j.Status = JobStatusPaused
		}
		// Allocate the in-flight tracker mutex. It isn't serialized
		// to JSON (json:"-") so it comes back nil after a round trip;
		// without this, cloneJobLocked would panic when listing or
		// cloning a restored job. The tracker map itself stays nil
		// — restored jobs have no live downloader goroutine that
		// would populate it.
		if j.partialFilesMu == nil {
			j.partialFilesMu = &sync.Mutex{}
		}
		m.jobs[j.ID] = j
	}
	m.mu.Unlock()
	if legacyResolved {
		m.saveStateAndLog()
	}
	jobsLog.Info("restored jobs from state file", "count", len(jobs))
}

// saveState serializes snapshot creation and commit so an older snapshot
// cannot overwrite a newer one. It must not be called while m.mu is held.
func (m *JobManager) saveState() error {
	return m.saveAdmissionState(nil)
}

// saveAdmissionState is saveState for an admission's own write: owner becomes
// durable while other in-flight admissions serialize as their last durable
// state, and owner is marked committed only if the snapshot included it.
func (m *JobManager) saveAdmissionState(owner *jobAdmission) error {
	m.saveMu.Lock()
	defer m.saveMu.Unlock()
	if m.persistenceClosed {
		return errJobManagerPersistenceClosed
	}

	m.mu.RLock()
	loadErr := m.stateLoadErr
	snapshot := make([]*Job, 0, len(m.jobs))
	ownerIncluded := false
	var ownerView *Job
	for _, j := range m.jobs {
		view := durableJobViewLocked(j, owner)
		if view == nil {
			continue
		}
		clone := m.cloneJobLocked(view)
		if owner != nil && j.admission == owner {
			ownerIncluded = true
			ownerView = clone
		}
		snapshot = append(snapshot, clone)
	}
	m.mu.RUnlock()

	if loadErr != nil {
		return unreadableStateError(loadErr)
	}
	if err := m.persistStateFile(m.statePath, snapshot); err != nil {
		return err
	}
	if owner != nil && ownerIncluded {
		// Mark durable before releasing saveMu so the next save sees it committed.
		m.mu.Lock()
		owner.committed = true
		owner.written = ownerView
		m.mu.Unlock()
	}
	return nil
}

// errJobsStateUnreadable marks an unreadable startup state file: saves refuse
// to replace it with a snapshot that omits its jobs.
var errJobsStateUnreadable = errors.New("jobs state is unreadable")

func unreadableStateError(loadErr error) error {
	return fmt.Errorf("%w: refusing to overwrite it: %w", errJobsStateUnreadable, loadErr)
}

// Quiesce fences scheduling while allowing already-admitted mutations to finish.
func (m *JobManager) Quiesce() {
	m.mu.Lock()
	m.quiesceLocked()
	m.mu.Unlock()
}

func (m *JobManager) quiesceLocked() {
	m.fenced = true
	m.signalWriteDecisionLocked()
}

// Close rejects new mutations, drains accepted operations and runners, then
// commits a fresh final state snapshot. A caller timeout does not stop the
// close coordinator; subsequent calls can wait for the same result.
func (m *JobManager) Close(ctx context.Context) error {
	m.closeOnce.Do(func() {
		m.mu.Lock()
		m.fenced = true
		m.stopping = true
		m.signalWriteDecisionLocked()
		var cancels []context.CancelFunc
		var snapshots []*Job
		for _, job := range m.jobs {
			if job.Status != JobStatusRunning {
				continue
			}
			job.Status = JobStatusPaused
			job.Phase = ""
			if job.cancel != nil {
				cancels = append(cancels, job.cancel)
			}
			snapshots = append(snapshots, m.cloneJobLocked(job))
		}
		m.mu.Unlock()

		for _, cancel := range cancels {
			cancel()
		}
		for _, snapshot := range snapshots {
			m.notifyListeners(snapshot)
		}
		go m.finishClose()
	})

	select {
	case <-m.closeDone:
		return m.closeErr
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (m *JobManager) finishClose() {
	m.opWG.Wait()
	m.runWG.Wait()

	m.saveMu.Lock()
	m.mu.RLock()
	historyErr := m.historyErr
	loadErr := m.stateLoadErr
	snapshot := make([]*Job, 0, len(m.jobs))
	for _, job := range m.jobs {
		snapshot = append(snapshot, m.cloneJobLocked(job))
	}
	m.mu.RUnlock()
	var err error
	if loadErr != nil {
		err = unreadableStateError(loadErr)
	} else {
		err = m.persistStateFile(m.statePath, snapshot)
	}
	m.persistenceClosed = true
	m.saveMu.Unlock()

	m.closeErr = errors.Join(historyErr, err)
	close(m.closeDone)
}

func (m *JobManager) saveStateAndLog() {
	if err := m.saveState(); err != nil {
		jobsLog.Warn("could not save jobs state", "error", err)
	}
}

func generateID() string {
	b := make([]byte, 6)
	rand.Read(b)
	return hex.EncodeToString(b)
}

// cloneJobLocked returns a fully-independent copy of a Job. Must be called
// while m.mu is held (any lock, read or write) so the fields being copied
// are stable. The returned *Job can be safely handed to JSON encoders or
// WebSocket broadcasters without racing against runJob's in-place mutations
// of the live Job stored in m.jobs. Slice fields are deep-copied so that
// subsequent mutations of the live job's slices can't leak through a shared
// backing array.
//
// The in-flight partial-file tracker is held via partialFilesPtr, a pointer
// that runJob reassigns (and cleanupPausedJobPartFiles nils) under the
// per-job partialFilesMu alone — not under m.mu. This function therefore
// holds partialFilesMu across both the shallow struct copy, whose read of
// partialFilesPtr would otherwise race those writers (github issue #77),
// and the deep copy of the pointed-to map. The downloader can keep mutating
// the live map concurrently; the clone gets an independent snapshot.
func (m *JobManager) cloneJobLocked(j *Job) *Job {
	if j == nil {
		return nil
	}

	// Acquire the per-job tracker mutex before the whole-struct copy:
	// `clone := *j` below reads partialFilesPtr, whose writers (runJob's
	// reset, cleanupPausedJobPartFiles' clear) hold only partialFilesMu.
	// partialFilesMu can be nil for jobs constructed in tests via
	// &Job{...} without going through CreateJob; in that case there is
	// no tracker and no writer to synchronize with.
	locked := j.partialFilesMu != nil
	if locked {
		j.partialFilesMu.Lock()
	}

	clone := *j
	clone.cancel = nil
	clone.admission = nil
	clone.partialFilesPtr = nil
	// clone.partialFilesMu still points at the live job's mutex.
	// Normal snapshot consumers do not need it; internal cleanup paths
	// may acquire it to protect the cloned tracker.

	// Deep-copy the in-flight tracker while partialFilesMu is still held
	// so the snapshot is atomic with respect to writers.
	if j.partialFilesPtr != nil {
		cloneMap := make(map[string]struct{}, len(*j.partialFilesPtr))
		for dst := range *j.partialFilesPtr {
			cloneMap[dst] = struct{}{}
		}
		clone.partialFilesPtr = &cloneMap
	}

	if locked {
		j.partialFilesMu.Unlock()
	}

	if j.Filters != nil {
		clone.Filters = append([]string(nil), j.Filters...)
	}
	if j.Excludes != nil {
		clone.Excludes = append([]string(nil), j.Excludes...)
	}
	if j.Files != nil {
		clone.Files = append([]JobFileProgress(nil), j.Files...)
	}
	if j.Warnings != nil {
		clone.Warnings = append([]string(nil), j.Warnings...)
	}
	if j.StartedAt != nil {
		t := *j.StartedAt
		clone.StartedAt = &t
	}
	if j.EndedAt != nil {
		t := *j.EndedAt
		clone.EndedAt = &t
	}
	return &clone
}

// supersedeAdmissionLocked detaches j's in-flight admission so its write result
// cannot clear the newer owner; the superseding operation owns resolution now,
// so the waiter channel is released here. m.mu must be held.
func supersedeAdmissionLocked(job *Job) {
	if adm := job.admission; adm != nil {
		job.admission = nil
		close(adm.done)
	}
}

// admissionPendingLocked reports whether j's visible state still waits for its
// durable write; a committed admission is already on disk and may dispatch.
func admissionPendingLocked(j *Job) bool {
	return j.admission != nil && !j.admission.committed
}

// durableJobViewLocked returns the state j contributes to a durable snapshot:
// itself, or its last durable state while an uncommitted admission other than
// owner (the admission this snapshot commits) is still writing. nil means j has
// no durable state yet. m.mu must be held.
func durableJobViewLocked(j *Job, owner *jobAdmission) *Job {
	if adm := j.admission; adm != nil && adm != owner && !adm.committed {
		// prev may be shared with the live job after a rollback.
		return adm.prev
	}
	return j
}

// stringSlicesEqual reports whether two string slices contain the same
// elements regardless of order.
func stringSlicesEqual(a, b []string) bool {
	if len(a) == 0 && len(b) == 0 {
		return true
	}
	if len(a) != len(b) {
		return false
	}
	seen := make(map[string]int, len(a))
	for _, s := range a {
		seen[s]++
	}
	for _, s := range b {
		seen[s]--
		if seen[s] < 0 {
			return false
		}
	}
	return true
}

// sameJobRequest reports whether an existing queued/running job already
// describes req under CreateJob's deduplication identity. It is the single
// owner of that comparison so the admission and re-run blocks cannot drift
// apart: repo, revision, dataset flag, frozen destination identity, LocalRepo,
// branch variant, appendFilterSubdir, strict selection, exact-match rule,
// shard ranges, the queued/running status gate, and the filter/exclude
// selections. appendFilterSubdir compares exactly (it now shapes where the
// job writes, so two requests differing in it are two layouts and two jobs),
// which also makes the ordered-Filters rule below unambiguous: it is only
// ever decisive for a same-flag pair — with the flag set on both sides, the
// planner attributes each file to its winning filter (longest match, ties to
// the first listed filter) and list order can therefore name different
// destination subdirectories; with it unset on both, Filters compare
// order-insensitively. Excludes compare as the pure matchers they are
// (order-insensitive, the slices themselves untouched); ShardRanges compares
// as sorted per-span spellings (segment order is inert per the shard parser's
// contract); and every scalar field compares byte-identically.
func sameJobRequest(existing *Job, req DownloadRequest, revision, reqDestKey, hubDir string, flat bool) bool {
	filtersMatch := stringSlicesEqual(existing.Filters, req.Filters)
	if req.AppendFilterSubdir {
		filtersMatch = slices.Equal(existing.Filters, req.Filters)
	}
	return existing.Repo == req.Repo &&
		existing.Revision == revision &&
		existing.IsDataset == req.Dataset &&
		pathIdentityKey(existing.OutputDir) == reqDestKey &&
		existing.Flat == flat &&
		pathIdentityKey(existing.HubDir) == pathIdentityKey(hubDir) &&
		existing.LocalRepo == req.LocalRepo &&
		existing.BranchVariant == req.BranchVariant &&
		existing.AppendFilterSubdir == req.AppendFilterSubdir &&
		existing.StrictFiles == req.StrictFiles &&
		((existing.StrictFiles && req.StrictFiles) || existing.ExactMatch == req.ExactMatch) &&
		sameShardRanges(existing.ShardRanges, req.ShardRanges) &&
		(existing.Status == JobStatusQueued || existing.Status == JobStatusRunning) &&
		filtersMatch &&
		stringSlicesEqual(existing.Excludes, req.Excludes)
}

// sameShardRanges reports whether two shardRanges expressions describe the
// same request. An expression equals itself byte-identically; otherwise both
// sides are non-empty and compare as sorted multisets of their per-span
// spelling: segment order is inert per parseShardRanges' contract, each span
// keeps its own spelling ("1-3" and "1,2,3" stay distinct), duplicate spans
// keep their multiplicity ("1-3,1-3" differs from "1-3"), and an empty
// expression never equals a non-empty one. A request-side value reached this
// comparison only after validation at the request boundary; a stored value
// may not have — loadJobsStateLocked decodes persisted jobs with zero
// validation — and neither side is re-validated here.
func sameShardRanges(a, b string) bool {
	if a == b {
		return true
	}
	if a == "" || b == "" {
		return false
	}
	return slices.Equal(shardRangeKeys(a), shardRangeKeys(b))
}

// shardRangeKeys renders expr as its sorted per-span spellings, mirroring
// parseShardRanges' segment handling (outer trim, comma split, per-segment
// trim) without re-validating: well-formedness belongs to validation.
func shardRangeKeys(expr string) []string {
	segments := strings.Split(strings.TrimSpace(expr), ",")
	keys := make([]string, len(segments))
	for i, segment := range segments {
		keys[i] = strings.TrimSpace(segment)
	}
	slices.Sort(keys)
	return keys
}

// CreateJob creates a new download job, or returns the existing one when
// repo, revision, dataset, destination, filters and shard ranges match an
// active job.
// Different filters on the same repo (e.g. Q4_K_M vs mmproj-f16) create
// independent jobs.
//
// The destination is resolved from the current settings at creation and
// frozen on the job: later settings changes never move an existing job's
// destination. Destination identity is the frozen OutputDir plus LocalRepo
// and ExactMatch, so the same repo requested with a different frozen
// destination, destination folder override, or matching mode creates a new
// job.
func (m *JobManager) CreateJob(req DownloadRequest) (*Job, bool, error) {
	reservationRetries := 0
resolveRequest:
	revision := req.Revision
	if revision == "" {
		revision = "main"
	}

	// Snapshot config under the lock so a concurrent settings update can't race
	// these reads (UpdateConfig replaces m.config under the write lock).
	cfg := m.snapshotConfig()

	routeKey, effectiveLocalDir, outputDir, err := resolveDownloadDestination(cfg, req)
	if err != nil {
		return nil, false, err
	}
	flat := effectiveLocalDir != ""
	hubDir := ""
	if flat {
		// Persist physical local destinations too: a restart from another
		// launch directory must not reinterpret a previously relative path.
		effectiveLocalDir, err = filepath.Abs(effectiveLocalDir)
		if err != nil {
			return nil, false, err
		}
		outputDir = effectiveLocalDir
	} else {
		cache := cfg.cache()
		outputDir, hubDir = cache.Root, cache.HubDir()
	}

	// The requested destination identity for dedup purposes: the frozen
	// output root (flat local dir when set, cache root otherwise), compared
	// with pathIdentityKey so platform case/clean semantics match how the
	// rest of the server compares configured paths.
	reqDestKey := pathIdentityKey(outputDir)

	// Check for existing active job with identical parameters.
	// Destination identity uses the frozen OutputDir (not LocalDir):
	// LocalDir changes meaning whenever the settings/routes change between
	// two creations — two cache-mode jobs created under different cache
	// roots are different destinations, and two jobs created under equal
	// LocalDir strings but frozen into different output roots must not be
	// collapsed when a settings change alters the effective path in
	// between. LocalRepo and ExactMatch are part of the identity too: the
	// former redirects where the files land (cache folder ID / subfolder),
	// the latter selects which files match, so two requests differing in
	// either are different downloads even when the rest matches — except
	// that ExactMatch is a documented no-op for a strict file selection, so
	// when both requests are strict it never splits their identity.
	m.mu.Lock()
	if m.stopping {
		m.mu.Unlock()
		return nil, false, errJobManagerStopping
	}
	// Deduplicate only against a durable job: an in-flight one may still fail and vanish.
	for {
		var pending <-chan struct{}
		for _, existing := range m.jobs {
			if !sameJobRequest(existing, req, revision, reqDestKey, hubDir, flat) {
				continue
			}
			if adm := existing.admission; adm != nil && !adm.committed {
				pending = adm.done
				break
			}
			snapshot := m.cloneJobLocked(existing)
			m.mu.Unlock()
			return snapshot, true, nil
		}
		if pending == nil {
			break
		}
		m.mu.Unlock()
		<-pending
		m.mu.Lock()
		if m.stopping {
			m.mu.Unlock()
			return nil, false, errJobManagerStopping
		}
	}

	job := &Job{
		ID:                 generateID(),
		Repo:               req.Repo,
		Revision:           revision,
		IsDataset:          req.Dataset,
		Filters:            req.Filters,
		Excludes:           req.Excludes,
		OutputDir:          outputDir,
		HubDir:             hubDir,
		LocalDir:           effectiveLocalDir,
		LocalRepo:          req.LocalRepo,
		BranchVariant:      req.BranchVariant,
		Flat:               flat,
		ExactMatch:         req.ExactMatch,
		ShardRanges:        req.ShardRanges,
		StrictFiles:        req.StrictFiles,
		RouteKey:           routeKey,
		AppendFilterSubdir: req.AppendFilterSubdir,
		Status:             JobStatusQueued,
		CreatedAt:          time.Now(),
		Progress:           JobProgress{},
		// partialFilesMu is allocated at job creation so cloneJobLocked
		// can read it without a nil check; the tracker map is left
		// nil until runJob wires it.
		partialFilesMu: &sync.Mutex{},
	}
	// Validate the exact frozen output base using the same pure constructor as
	// the downloader before any reservation check can inspect filesystem state.
	if jobDestinationBase(job) == "" {
		m.mu.Unlock()
		return nil, false, fmt.Errorf("%w: repository folder escapes its configured root", errInvalidDestination)
	}
	for _, scopes := range m.hfRepoReservations {
		if hfReservationConflictsJob(scopes, job) {
			m.mu.Unlock()
			return nil, false, errSelectionWriterBusy
		}
	}
	if len(m.deleteReservations) != 0 {
		start := m.captureWriteDecisionLocked()
		jobPointers := make(map[string]*Job, len(m.jobs))
		for id, existing := range m.jobs {
			jobPointers[id] = existing
		}
		// The candidate is immutable for this attempt and participates in the
		// same deduplicated namespace inventory as existing queued/starting jobs.
		candidate := decisionJob(job)
		inventorySnapshot := start
		inventorySnapshot.jobs = append(append([]writeDecisionJob(nil), start.jobs...), candidate)
		inventory := m.writeInventory
		if inventory == nil {
			inventory = inventoryWritableNamespace
		}
		m.opWG.Add(1)
		a := &cacheWriteAttempt{manager: m, start: start, evidence: make(map[string]selectedWriteEvidence), failed: make(map[string]bool), descriptors: make(map[string]writeDecisionJob), probes: make(map[string]writeIdentityProbe), targets: make(map[string]writeIdentityProbe), inventory: inventory}
		var targets []string
		for _, paths := range start.deletes {
			targets = append(targets, frozenPhysicalPaths(paths)...)
		}
		m.mu.Unlock()

		a.CollectSnapshot(inventorySnapshot)
		for _, target := range targets {
			probe, probeErr := captureWriteIdentityProbe(target, false)
			if probeErr != nil {
				a.failed["create-target"] = true
				break
			}
			a.targets[filepath.Clean(target)] = probe
		}
		blocked := a.failed["create-target"] || hfReservationsBlockSnapshot(start, job) || a.HasActiveBroadMutationFor(candidate, nil)
		for _, target := range targets {
			if a.MayWriteDescriptor(candidate, []string{target}) {
				blocked = true
				break
			}
		}
		probesOK := !a.failed["create-target"] && a.RevalidateProbes(targets)
		m.mu.Lock()
		if m.stopping {
			a.Close()
			m.mu.Unlock()
			return nil, false, errJobManagerStopping
		}
		// Re-run dedup while still holding the commit lock even when the
		// inventory snapshot changed; an equal concurrent admission wins.
		for _, existing := range m.jobs {
			if sameJobRequest(existing, req, revision, reqDestKey, hubDir, flat) {
				if adm := existing.admission; adm != nil && !adm.committed {
					// Not durable yet: wait for the outcome instead of
					// acknowledging a job that may disappear.
					a.Close()
					m.mu.Unlock()
					<-adm.done
					goto resolveRequest
				}
				a.Close()
				snapshot := m.cloneJobLocked(existing)
				m.mu.Unlock()
				return snapshot, true, nil
			}
		}
		unchanged := probesOK && reflect.DeepEqual(start, m.captureWriteDecisionLocked()) && reflect.DeepEqual(cfg, m.config)
		if unchanged {
			for id, existing := range jobPointers {
				if m.jobs[id] != existing {
					unchanged = false
					break
				}
			}
		}
		a.Close()
		if !unchanged {
			m.mu.Unlock()
			reservationRetries++
			if reservationRetries < 3 {
				goto resolveRequest
			}
			return nil, false, errSelectionWriterBusy
		}
		if blocked {
			m.mu.Unlock()
			return nil, false, errSelectionWriterBusy
		}
		m.opWG.Add(1)
		snapshot, view, err := m.admitCreatedJob(job)
		m.opWG.Done()
		if err != nil {
			return nil, false, err
		}
		m.notifyListeners(view)
		return snapshot, false, nil
	}

	m.opWG.Add(1)
	defer m.opWG.Done()
	// The scheduler holds the queued job until this state is durable.
	snapshot, view, err := m.admitCreatedJob(job)
	if err != nil {
		return nil, false, err
	}
	m.notifyListeners(view)

	return snapshot, false, nil
}

// admitCreatedJob registers a new job and returns only after its state is
// durable. The returned acknowledged snapshot is what the write committed;
// broadcast is a replacement durable view for listeners, non-nil only when a
// newer owner superseded the admission. The caller holds m.mu and the op lease;
// m.mu is released on return.
func (m *JobManager) admitCreatedJob(job *Job) (acknowledged, broadcast *Job, err error) {
	adm := &jobAdmission{done: make(chan struct{})}
	job.admission = adm
	m.jobs[job.ID] = job
	m.signalWriteDecisionLocked()
	acknowledged, broadcast, err = m.commitCreateAdmission(job, adm)
	if err != nil {
		return nil, nil, fmt.Errorf("job %s could not be persisted before it started: %w", job.ID, err)
	}
	return acknowledged, broadcast, nil
}

// settleAdmission resolves an admission after its own state write.
// acknowledged is exactly the state this admission's write committed;
// broadcast is the durable projection listeners should see and is non-nil only
// when a newer owner superseded this admission while it was writing. A
// superseded admission leaves the newer owner alone and succeeds only if its
// own state was committed; otherwise rollback runs under m.mu and err is
// returned. m.mu must be held on entry; it is released before returning.
func (m *JobManager) settleAdmission(job *Job, adm *jobAdmission, err error, rollback func()) (*Job, *Job, error) {
	m.mu.Lock()
	registered := m.jobs[job.ID] == job
	if !registered || job.admission != adm {
		// Superseded while writing: the newer owner is authoritative for
		// listeners, so broadcast its durable view. The caller is acknowledged
		// only with the state this admission actually wrote: the newer owner's
		// state may not be durable yet, and handing it out as this transition's
		// result would acknowledge a write that never happened.
		m.dispatchLocked()
		var acknowledged, broadcast *Job
		if registered {
			if view := durableJobViewLocked(job, nil); view != nil {
				broadcast = m.cloneJobLocked(view)
			}
			if adm.committed && adm.written != nil {
				acknowledged = m.cloneJobLocked(adm.written)
			}
		}
		m.mu.Unlock()
		if err != nil {
			return nil, nil, err
		}
		if acknowledged == nil {
			return nil, nil, supersededAdmissionError(job.ID)
		}
		if broadcast == nil {
			broadcast = acknowledged
		}
		return acknowledged, broadcast, nil
	}
	if err != nil {
		rollback()
		job.admission = nil
		close(adm.done)
		// The FIFO head is no longer gated: let a younger durable job start.
		m.dispatchLocked()
		m.mu.Unlock()
		return nil, nil, err
	}
	job.admission = nil
	close(adm.done)
	m.dispatchLocked()
	acknowledged := m.cloneJobLocked(job)
	m.mu.Unlock()
	return acknowledged, acknowledged, nil
}

// commitCreateAdmission makes a just-registered job durable before it may be
// dispatched: durable or honestly failed, never an untracked transfer. m.mu is
// held on entry and released on return.
func (m *JobManager) commitCreateAdmission(job *Job, adm *jobAdmission) (*Job, *Job, error) {
	m.mu.Unlock()
	err := m.saveAdmissionState(adm)
	return m.settleAdmission(job, adm, err, func() {
		// Still the owner and never durable: remove it.
		delete(m.jobs, job.ID)
		m.bumpWriteDecisionLocked()
	})
}

// GetJob retrieves a snapshot of a job by ID. The returned pointer is a
// standalone copy; the caller can read its fields without racing against
// the runJob goroutine that owns the live version in m.jobs. Like ListJobs, it
// reports durable state: a tentative admission is represented by its last
// durable state, and a job with none yet is not found.
func (m *JobManager) GetJob(id string) (*Job, bool) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	job, ok := m.jobs[id]
	if !ok {
		return nil, false
	}
	view := durableJobViewLocked(job, nil)
	if view == nil {
		return nil, false
	}
	return m.cloneJobLocked(view), true
}

// ListJobs returns snapshots of all jobs. Each returned *Job is an
// independent copy — safe to JSON-encode or hand to the WebSocket hub
// without holding any lock. A tentative admission is represented by its last durable state.
func (m *JobManager) ListJobs() []*Job {
	m.mu.RLock()
	defer m.mu.RUnlock()

	jobs := make([]*Job, 0, len(m.jobs))
	for _, job := range m.jobs {
		if view := durableJobViewLocked(job, nil); view != nil {
			jobs = append(jobs, m.cloneJobLocked(view))
		}
	}
	return jobs
}

// CancelJob cancels a running or queued job.
func (m *JobManager) CancelJob(id string) bool {
	m.mu.Lock()
	if m.stopping {
		m.mu.Unlock()
		return false
	}
	job, ok := m.jobs[id]
	if !ok {
		m.mu.Unlock()
		return false
	}

	if job.Status != JobStatusQueued && job.Status != JobStatusRunning && job.Status != JobStatusPaused {
		m.mu.Unlock()
		return false
	}
	m.opWG.Add(1)
	defer m.opWG.Done()

	// Only a claimed run (Running) owns its partial cleanup through the
	// downloader's cancellation callback: under m.mu a queued job cannot have
	// a claiming runner (the claim sets Running) and a paused one has exited,
	// so their tracked partials belong to an exited run and are cleaned here.
	cleanupPartials := job.Status == JobStatusQueued || job.Status == JobStatusPaused

	// A pending resume/retry may already have replaced the durable state with
	// a tentative reset (Files cleared, progress zeroed). Cancellation
	// supersedes that admission, so the cancelled record must describe the
	// last durable run instead of a reset that never reached disk.
	if adm := job.admission; adm != nil && !adm.committed && adm.prev != nil {
		restoreRestartStateLocked(job, adm.prev)
	}

	if job.cancel != nil {
		job.cancel()
	}
	job.Status = JobStatusCancelled
	job.Phase = ""
	// Cancellation supersedes an in-flight admission: its late write result
	// must not clear this ownership or dispatch the tentative entry.
	supersedeAdmissionLocked(job)
	m.signalWriteDecisionLocked()
	now := time.Now()
	job.EndedAt = &now
	snapshot := m.cloneJobLocked(job)
	m.mu.Unlock()

	// If the job was paused or queued, no runner owns its partial cleanup
	// (see cleanupPartials above). Clean up partial .part files here so a
	// pause → cancel or an unclaimed resume → cancel does not leak disk space.
	// Direct-cancel jobs are already handled by the in-flight callback in runJob.
	if cleanupPartials {
		m.cleanupPausedJobPartFiles(job)
	}

	m.notifyListeners(snapshot)
	m.saveStateAndLog()
	return true
}

// PauseJob pauses a running job.
func (m *JobManager) PauseJob(id string) bool {
	m.mu.Lock()
	if m.stopping {
		m.mu.Unlock()
		return false
	}
	job, ok := m.jobs[id]
	if !ok {
		m.mu.Unlock()
		return false
	}

	if job.Status != JobStatusRunning {
		m.mu.Unlock()
		return false
	}
	m.opWG.Add(1)
	defer m.opWG.Done()

	if job.cancel != nil {
		job.cancel()
	}
	job.Status = JobStatusPaused
	job.Phase = ""
	m.signalWriteDecisionLocked()
	snapshot := m.cloneJobLocked(job)
	m.mu.Unlock()

	m.notifyListeners(snapshot)
	m.saveStateAndLog()
	return true
}

// ResumeJobResult distinguishes an ineligible job (false, nil) from a resume
// that was accepted but could not be made durable (false, err).
func (m *JobManager) ResumeJobResult(id string) (bool, error) {
	return m.restartJob(id, false)
}

// RetryJobResult distinguishes an ineligible job (false, nil) from a retry
// that was accepted but could not be made durable (false, err).
func (m *JobManager) RetryJobResult(id string) (bool, error) {
	return m.restartJob(id, true)
}

// restartJob admits a resume/retry transition. Selected-delete reservations
// need filesystem inventory, gathered without m.mu and committed only if the
// decision is unchanged. A true result means the reset state is persisted.
func (m *JobManager) restartJob(id string, retry bool) (bool, error) {
	const maxAttempts = 3
	m.mu.Lock()
	if m.stopping {
		m.mu.Unlock()
		return false, nil
	}
	job, ok := m.jobs[id]
	if !ok || !restartStatusAllowed(job.Status, retry) || jobDestinationBase(job) == "" {
		m.mu.Unlock()
		return false, nil
	}
	// Register before unlocking: Close fences new work then drains this
	// operation, including inventory collection and any revalidation retry.
	m.opWG.Add(1)
	m.mu.Unlock()
	defer m.opWG.Done()

	for attempt := 0; attempt < maxAttempts; attempt++ {
		m.mu.Lock()
		if m.stopping {
			m.mu.Unlock()
			return false, nil
		}
		job, ok = m.jobs[id]
		if !ok || !restartStatusAllowed(job.Status, retry) || jobDestinationBase(job) == "" {
			m.mu.Unlock()
			return false, nil
		}
		if len(m.deleteReservations) == 0 {
			if m.jobBlockedByDeleteLocked(job) {
				m.mu.Unlock()
				return false, nil
			}
			_, view, err := m.commitRestartAdmission(job, retry)
			if err != nil {
				return false, fmt.Errorf("job %s could not be persisted before it restarted: %w", job.ID, err)
			}
			m.notifyListeners(view)
			return true, nil
		}

		start := m.captureWriteDecisionLocked()
		pointers := make(map[string]*Job, len(m.jobs))
		for jobID, existing := range m.jobs {
			pointers[jobID] = existing
		}
		cfg := m.config
		candidate := decisionJob(job)
		// resetAndQueueRestartLocked retires the current generation, so the
		// admitted retry will be queued under the next generation. Evaluate
		// admission against that upcoming identity; otherwise a complete plan
		// retained by the finished run could prove a negative for a destination
		// this restart may write.
		candidate.generation++
		candidate.status = JobStatusQueued
		candidate.starting = false
		inventorySnapshot := start
		inventorySnapshot.jobs = append(append([]writeDecisionJob(nil), start.jobs...), candidate)
		targets := make([]string, 0)
		for _, paths := range start.deletes {
			targets = append(targets, frozenPhysicalPaths(paths)...)
		}
		inventory := m.writeInventory
		if inventory == nil {
			inventory = inventoryWritableNamespace
		}
		// The attempt owns a separate reference because cacheWriteAttempt.Close
		// releases it on every success, rejection, and retry path.
		m.opWG.Add(1)
		m.mu.Unlock()

		a := &cacheWriteAttempt{manager: m, start: start, evidence: make(map[string]selectedWriteEvidence), failed: make(map[string]bool), descriptors: make(map[string]writeDecisionJob), probes: make(map[string]writeIdentityProbe), targets: make(map[string]writeIdentityProbe), inventory: inventory}
		a.CollectSnapshot(inventorySnapshot)
		blocked := a.HasActiveBroadMutationFor(candidate, nil) || hfReservationsBlockSnapshot(start, job)
		for _, target := range targets {
			if a.MayWriteDescriptor(candidate, []string{target}) {
				blocked = true
			}
		}
		probesOK := a.RevalidateProbes(targets)

		m.mu.Lock()
		if m.stopping {
			a.Close()
			m.mu.Unlock()
			return false, nil
		}
		current, exists := m.jobs[id]
		if !exists || !restartStatusAllowed(current.Status, retry) || jobDestinationBase(current) == "" {
			a.Close()
			m.mu.Unlock()
			return false, nil
		}
		if current != pointers[id] {
			a.Close()
			m.mu.Unlock()
			continue // The same eligible job was replaced; inventory its new state.
		}
		unchanged := probesOK && reflect.DeepEqual(start, m.captureWriteDecisionLocked()) && reflect.DeepEqual(cfg, m.config)
		if unchanged {
			for jobID, pointer := range pointers {
				if m.jobs[jobID] != pointer {
					unchanged = false
					break
				}
			}
		}
		a.Close()
		if !unchanged {
			m.mu.Unlock()
			continue // A fresh attempt gets fresh reservation and filesystem evidence.
		}
		if blocked {
			m.mu.Unlock()
			return false, nil
		}
		_, view, err := m.commitRestartAdmission(current, retry)
		if err != nil {
			return false, fmt.Errorf("job %s could not be persisted before it restarted: %w", current.ID, err)
		}
		m.notifyListeners(view)
		return true, nil
	}
	return false, nil
}

// commitRestartAdmission queues an already-validated resume/retry and persists
// it before dispatch, rolling the visible fields back on a failed write. A
// superseded admission leaves the newer owner alone and succeeds only if its
// own state was committed. m.mu is released while persisting.
func (m *JobManager) commitRestartAdmission(job *Job, retry bool) (*Job, *Job, error) {
	adm := &jobAdmission{prev: m.cloneJobLocked(job), done: make(chan struct{})}
	supersedeAdmissionLocked(job)
	job.admission = adm
	resetAndQueueRestartLocked(m, job, retry)
	m.mu.Unlock()

	err := m.saveAdmissionState(adm)
	return m.settleAdmission(job, adm, err, func() {
		// The queue reset is not durable: put the visible fields back.
		restoreRestartStateLocked(job, adm.prev)
		m.bumpWriteDecisionLocked()
	})
}

// restoreRestartStateLocked restores a rejected resume/retry to its pre-reset
// state, except the generation advance. Files is deep-copied to avoid aliasing.
func restoreRestartStateLocked(job, previous *Job) {
	job.Status = previous.Status
	job.Phase = previous.Phase
	job.Error = previous.Error
	job.EndedAt = previous.EndedAt
	job.Progress = previous.Progress
	job.resumeFloor = previous.resumeFloor
	job.Files = append([]JobFileProgress(nil), previous.Files...)
}

func restartStatusAllowed(status JobStatus, retry bool) bool {
	if retry {
		return status == JobStatusFailed || status == JobStatusCancelled
	}
	return status == JobStatusPaused
}

func resetAndQueueRestartLocked(m *JobManager, job *Job, retry bool) *Job {
	// Retire the finished run's identity before the job can be dispatched
	// again. A run activity retains the generation claimed by the run it
	// describes; leaving a retry/resume on that generation would let the
	// finished run's known complete plan prove a negative for destinations
	// the new run may still write. runJob advances again when it actually
	// claims the new generation.
	job.generation++
	job.Status = JobStatusQueued
	job.Phase = ""
	m.signalWriteDecisionLocked()
	if retry {
		job.Error = ""
		job.EndedAt = nil
		// Retry is a clean restart from zero; the downloader re-scans and
		// reports all files, so there is no resume floor.
		job.Progress = JobProgress{}
		job.resumeFloor = 0
	} else {
		// Keep the visible byte estimate until the next run reports its
		// on-disk progress while rebuilding file totals from a fresh scan.
		oldBytes := job.Progress.DownloadedBytes
		job.Progress = JobProgress{}
		job.Progress.DownloadedBytes = oldBytes
		job.resumeFloor = oldBytes
	}
	job.Files = nil
	snapshot := m.cloneJobLocked(job)
	m.dispatchLocked()
	return snapshot
}

// DismissJobResult distinguishes the three possible outcomes of a dismiss
// attempt so the HTTP layer can map them to appropriate status codes.
type DismissJobResult int

const (
	// DismissJobOK means the job was in a terminal state and has been removed.
	DismissJobOK DismissJobResult = iota
	// DismissJobNotFound means no job with that ID exists.
	DismissJobNotFound
	// DismissJobStillActive means the job is queued or running; it must be
	// cancelled first (or completed) before it can be dismissed.
	DismissJobStillActive
)

// DismissJobResult removes a job from the manager if and only if it is in a
// terminal state (completed, failed, cancelled, paused), and reports the
// reason a dismissal failed otherwise, for use by the HTTP handler. Dismissal
// is the user's way of hiding a finished job from the UI permanently, and the
// guarantee that matters for github issue #68 is that the job does not
// come back on the next page refresh — so the underlying storage drops it.
// Dismissing a queued or running job is rejected so a stray click can't
// wipe a live download.
func (m *JobManager) DismissJobResult(id string) (DismissJobResult, *Job) {
	m.mu.Lock()
	if m.stopping {
		m.mu.Unlock()
		return DismissJobNotFound, nil
	}
	job, ok := m.jobs[id]
	if !ok {
		m.mu.Unlock()
		return DismissJobNotFound, nil
	}
	if !isTerminalJobStatus(job.Status) {
		snapshot := m.cloneJobLocked(job)
		m.mu.Unlock()
		return DismissJobStillActive, snapshot
	}
	wasPaused := job.Status == JobStatusPaused
	m.opWG.Add(1)
	snapshot := m.cloneJobLocked(job)
	delete(m.jobs, id)
	m.signalWriteDecisionLocked()
	m.mu.Unlock()
	defer m.opWG.Done()

	// A dismissed paused job is a pure data-loss event: the runJob goroutine
	// has already exited, so no in-flight cleanup will run, and the user
	// can't resume a job that's no longer in the map. Remove partial
	// files now so they don't pile up across many dismissed jobs.
	if wasPaused {
		m.cleanupPausedJobPartFiles(snapshot)
	}

	return DismissJobOK, snapshot
}

// notifyListeners forwards an already-snapshotted job update to channel
// listeners and the WebSocket broadcast path. The caller MUST pass in a
// snapshot (produced by cloneJobLocked while holding m.mu) — this function
// does not take m.mu itself, so it is safe to call from sites that already
// hold m.mu.Lock() (like CancelJob / PauseJob with a deferred unlock).
func (m *JobManager) notifyListeners(snapshot *Job) {
	// Notify channel listeners (tests and other internal subscribers see
	// every raw update; only the WebSocket path is throttled).
	m.listenerMu.RLock()
	for _, ch := range m.listeners {
		select {
		case ch <- snapshot:
		default:
			// Listener is slow, skip
		}
	}
	m.listenerMu.RUnlock()

	// Broadcast to WebSocket clients through the per-job coalescer so the
	// browser isn't asked to re-render at 5Hz × file-count.
	if m.wsCoalescer != nil {
		m.wsCoalescer.schedule(snapshot)
	} else if m.wsHub != nil {
		m.wsHub.BroadcastJob(snapshot)
	}
}

// effectiveMaxActive returns the configured limit on how many download jobs
// may run at once, with a sane fallback when the setting is unset.
func (m *JobManager) effectiveMaxActive() int {
	if m.config.MaxActive > 0 {
		return m.config.MaxActive
	}
	return 3
}

// activeCounts returns how many jobs occupy an active slot and how many are
// waiting in the queue.
//
// It uses the same notion of an active job as the dispatcher: a job that was
// dispatched to a runner but is not marked running yet still occupies a slot,
// so counting only the running status would under-report the load while a
// download is starting up.
func (m *JobManager) activeCounts() (running, queued int) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	for _, j := range m.jobs {
		switch {
		case j.Status == JobStatusRunning || j.starting:
			running++
		case j.Status == JobStatusQueued:
			queued++
		}
	}
	return running, queued
}

// dispatchLocked starts queued jobs (oldest first) until the number of
// running-or-starting jobs reaches the max-active limit. It is the single
// gate through which jobs become active, so the concurrent-download count
// always respects the setting. Caller MUST hold m.mu.
func (m *JobManager) dispatchLocked() {
	if m.fenced {
		return
	}
	limit := m.effectiveMaxActive()

	active := 0
	var queued []*Job
	for _, j := range m.jobs {
		if j.Status == JobStatusRunning || j.starting {
			active++
		} else if j.Status == JobStatusQueued {
			queued = append(queued, j)
		}
	}
	if active >= limit || len(queued) == 0 {
		return
	}
	// Namespace inventories can walk large cache trees. Keep those walks off
	// the manager lock while a selected-delete lease is present.
	if len(m.deleteReservations) != 0 {
		m.dispatchPending = true
		if !m.dispatchRunning && !m.stopping {
			m.dispatchRunning = true
			m.opWG.Add(1)
			go m.dispatchWithReservations()
		} else if m.dispatchRunning {
			// A request can arrive after the worker's final locked check but
			// before it parks on the captured change channel.
			m.signalWriteDecisionLocked()
		}
		return
	}

	// Oldest first, so downloads start in the order they were added.
	sort.Slice(queued, func(a, b int) bool {
		return queued[a].CreatedAt.Before(queued[b].CreatedAt)
	})

	for _, j := range queued {
		if active >= limit {
			break
		}
		// A pending admission holds the FIFO queue: never start it before its
		// state is durable, and let no younger job route around it.
		if admissionPendingLocked(j) {
			break
		}
		// Restored legacy state can contain destinations that new requests
		// reject. Do not inspect or dispatch such a job; keep FIFO ordering and
		// leave its saved state available for explicit repair.
		if jobDestinationBase(j) == "" {
			break
		}
		// Preserve FIFO: a reservation can hold its matching oldest queued job,
		// but the scheduler must not route around it to start a younger job.
		if m.jobBlockedByDeleteLocked(j) {
			break
		}
		j.starting = true
		j.dispatchID++
		m.runWG.Add(1)
		activityID := m.registerRunActivityLocked(j)
		go m.runJob(j, activityID, j.generation, j.dispatchID)
		active++
	}
}

// dispatchWithReservations serializes reservation-sensitive scheduler scans.
// It claims only the oldest FIFO prefix after collecting evidence off-lock.
func (m *JobManager) dispatchWithReservations() {
	defer m.opWG.Done()
	retries := 0
	lastChance := false
	for {
		m.mu.Lock()
		if m.stopping || m.fenced {
			m.finishDispatchLocked()
			m.mu.Unlock()
			return
		}
		m.dispatchPending = false
		change := m.writeDecisionChanged
		jobPointers := make(map[string]*Job, len(m.jobs))
		for id, job := range m.jobs {
			jobPointers[id] = job
		}
		m.opWG.Add(1)
		inventory := m.writeInventory
		if inventory == nil {
			inventory = inventoryWritableNamespace
		}
		a := &cacheWriteAttempt{manager: m, start: m.captureWriteDecisionLocked(), evidence: make(map[string]selectedWriteEvidence), failed: make(map[string]bool), descriptors: make(map[string]writeDecisionJob), probes: make(map[string]writeIdentityProbe), targets: make(map[string]writeIdentityProbe), inventory: inventory}
		snapshot := a.start
		var targets []string
		for _, scopes := range snapshot.deletes {
			targets = append(targets, frozenPhysicalPaths(scopes)...)
		}
		m.mu.Unlock()

		a.CollectSnapshot(snapshot)
		for _, target := range targets {
			probe, err := captureWriteIdentityProbe(target, false)
			if err != nil {
				a.failed["dispatch-target"] = true
				break
			}
			a.targets[filepath.Clean(target)] = probe
		}
		blocked := make(map[string]bool)
		for _, job := range snapshot.jobs {
			if job.status == JobStatusQueued {
				if a.HasActiveBroadMutationFor(job, nil) {
					blocked[job.id] = true
					continue
				}
				for _, target := range targets {
					if a.MayWriteDescriptor(job, []string{target}) {
						blocked[job.id] = true
						break
					}
				}
			}
		}
		probesOK := !a.failed["dispatch-target"] && a.RevalidateProbes(targets)
		select {
		case <-change:
			retries = 0
			lastChance = false
		default:
		}
		a.Close()

		m.mu.Lock()
		if m.stopping || m.fenced {
			m.finishDispatchLocked()
			m.mu.Unlock()
			return
		}
		current := m.captureWriteDecisionLocked()
		unchanged := probesOK && reflect.DeepEqual(snapshot, current)
		if unchanged {
			for _, descriptor := range snapshot.jobs {
				if m.jobs[descriptor.id] != jobPointers[descriptor.id] {
					unchanged = false
					break
				}
			}
		}
		if unchanged && len(current.deletes) == 0 {
			// The final selected-delete lease was released during collection.
			// Return to the ordinary locked path, which also enforces HF leases.
			m.finishDispatchLocked()
			m.dispatchPending = false
			m.dispatchLocked()
			m.mu.Unlock()
			return
		}
		if unchanged {
			retries = 0
			lastChance = false
			// All requests observed before this locked snapshot are represented
			// by the complete ordered queue captured above.
			m.dispatchPending = false
			limit := m.effectiveMaxActive()
			active := 0
			var queued []*Job
			for _, j := range m.jobs {
				if j.Status == JobStatusRunning || j.starting {
					active++
				} else if j.Status == JobStatusQueued {
					queued = append(queued, j)
				}
			}
			sort.Slice(queued, func(i, j int) bool { return queued[i].CreatedAt.Before(queued[j].CreatedAt) })
			for _, j := range queued {
				if active >= limit {
					break
				}
				if admissionPendingLocked(j) || jobDestinationBase(j) == "" || blocked[j.ID] || hfReservationsBlockSnapshot(current, j) {
					break
				}
				j.starting = true
				j.dispatchID++
				m.runWG.Add(1)
				activityID := m.registerRunActivityLocked(j)
				go m.runJob(j, activityID, j.generation, j.dispatchID)
				active++
			}
		}
		if !unchanged && !m.stopping && !m.fenced {
			m.dispatchPending = false
			// A signaled transition was captured atomically with this snapshot;
			// stale manager state or probe-only mismatch gets bounded retries.
			retries++
			if retries < 3 {
				m.mu.Unlock()
				continue
			}
			if !lastChance {
				// One final scan from the newest state handles a burst of
				// changes without allowing unbounded revalidation spinning.
				lastChance = true
				retries = 0
				m.mu.Unlock()
				continue
			}
			waitForChange := m.writeDecisionChanged
			m.mu.Unlock()
			<-waitForChange
			retries = 0
			lastChance = false
			continue
		}
		m.finishDispatchLocked()
		m.mu.Unlock()
		return
	}
}

func (m *JobManager) finishDispatchLocked() {
	m.dispatchRunning = false
	m.signalWriteDecisionLocked()
}

// enforceLimitLocked re-queues the most-recently-started running jobs when the
// active count exceeds a lowered max-active limit, so reducing the setting
// actually reduces the number of concurrent downloads. Older (more-progressed)
// downloads are kept running; the rest go back to 'queued' and the dispatcher
// restarts them automatically as slots free up. Caller MUST hold m.mu.
func (m *JobManager) enforceLimitLocked() ([]context.CancelFunc, []*Job) {
	limit := m.effectiveMaxActive()

	var running []*Job
	for _, j := range m.jobs {
		if j.Status == JobStatusRunning {
			running = append(running, j)
		}
	}
	if len(running) <= limit {
		return nil, nil
	}

	// Newest-started first, so the longest-running downloads keep going.
	sort.Slice(running, func(a, b int) bool {
		ta, tb := running[a].StartedAt, running[b].StartedAt
		if ta == nil || tb == nil {
			return false
		}
		return ta.After(*tb)
	})

	var cancels []context.CancelFunc
	var snapshots []*Job
	for i := 0; i < len(running)-limit; i++ {
		j := running[i]
		if j.cancel != nil {
			cancels = append(cancels, j.cancel)
		}
		// Re-queue (not pause) so the dispatcher auto-starts it again once a
		// slot frees. Bump the generation so the in-flight runJob recognizes
		// it has been superseded and stops without marking a terminal status.
		j.generation++
		j.starting = false
		j.Status = JobStatusQueued
		snapshots = append(snapshots, m.cloneJobLocked(j))
	}
	return cancels, snapshots
}

// UpdateConfig replaces the manager's config (called when settings change),
// re-queues any running jobs above a lowered max-active limit, then starts any
// queued jobs that a raised limit now allows.
func (m *JobManager) UpdateConfig(cfg Config) {
	m.mu.Lock()
	if m.stopping {
		m.mu.Unlock()
		jobsLog.Warn("ignoring job manager config update while stopping")
		return
	}
	// Startup storage ENV/defaults are immutable across config snapshots;
	// preserve them so a settings update never re-reads ambient ENV.
	cfg.cacheEnv = m.config.cacheEnv
	m.opWG.Add(1)
	m.config = cfg
	m.bumpWriteDecisionLocked()
	if m.speedLimiter != nil {
		m.speedLimiter.SetLimit(hfdownloader.ParseSize(cfg.MaxSpeed))
	}
	cancels, snapshots := m.enforceLimitLocked()
	m.dispatchLocked()
	m.mu.Unlock()
	defer m.opWG.Done()
	for _, cancel := range cancels {
		cancel()
	}
	for _, snapshot := range snapshots {
		m.notifyListeners(snapshot)
	}
}

// snapshotConfig returns a copy of the manager's config taken under the read
// lock. Job runners use this instead of touching m.config directly: a settings
// update (UpdateConfig) replaces m.config under the write lock, so an unguarded
// read from a runJob goroutine would be a data race. The copy shares the
// *ProxyConfig pointer, which is safe because handleUpdateSettings replaces that
// pointer (copy-on-write) rather than mutating its target.
func (m *JobManager) snapshotConfig() Config {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.config
}

// speedWindow is how far back the windowed average looks. Progress at the
// application level is bursty (part-file stats, chunked reads), so the window
// must be long enough to average the bursts out, the way the OS smooths its
// network-adapter graph.
const speedWindow = 10 * time.Second

// updateJobSpeed recomputes BytesPerSecond from the cumulative bytes read from
// the response bodies this run (already-present resume bytes never count and
// local writes never contribute). The first sample is taken only once a read
// has delivered bytes — the caller skips this before then — so creation and
// preparation time never start the transfer clock. The rate is averaged over a
// sliding speedWindow, then blended into the previous reading with a mild EMA —
// the windowed average alone still jitters as old samples fall off the window,
// and that jitter makes the displayed speed (and any ETA derived from it) jump
// around. Samples are throttled to a few per second so the window stays small.
// now is passed in for deterministic testing.
func updateJobSpeed(job *Job, readBytes int64, now time.Time) {
	if n := len(job.speedSamples); n > 0 && now.Sub(job.speedSamples[n-1].t) < 400*time.Millisecond {
		return
	}
	if len(job.speedSamples) == 0 {
		job.speedRunStart = now
	}
	// Drop samples older than the window, then add the current one.
	cutoff := now.Add(-speedWindow)
	kept := make([]speedSample, 0, len(job.speedSamples)+1)
	for _, s := range job.speedSamples {
		if s.t.After(cutoff) {
			kept = append(kept, s)
		}
	}
	kept = append(kept, speedSample{t: now, bytes: readBytes})
	job.speedSamples = kept

	oldest := kept[0]
	span := now.Sub(oldest.t).Seconds()
	if span >= 1.0 {
		rate := float64(readBytes-oldest.bytes) / span
		if rate < 0 {
			rate = 0
		}
		if prev := job.Progress.BytesPerSecond; prev > 0 {
			rate = 0.7*float64(prev) + 0.3*rate
		}
		job.Progress.BytesPerSecond = int64(rate)
	}
	updateJobETA(job, readBytes, now)
}

// updateJobETA recomputes EtaSeconds from the read-based transfer rate while
// remaining work stays the committed bytes left. The predictor is mostly the
// whole-run average rate (readBytes / elapsed) — for remaining-time estimation
// the long-run average is far steadier than the displayed speed, the way curl
// and rsync compute their ETAs — blended with a little of the current smoothed
// speed so a genuine, lasting throughput change still pulls the estimate over.
func updateJobETA(job *Job, readBytes int64, now time.Time) {
	remaining := job.Progress.TotalBytes - job.Progress.DownloadedBytes
	elapsed := now.Sub(job.speedRunStart).Seconds()
	if remaining <= 0 || elapsed < 1.0 || readBytes <= 0 {
		job.Progress.EtaSeconds = 0
		return
	}
	runAvg := float64(readBytes) / elapsed
	predictor := 0.7*runAvg + 0.3*float64(job.Progress.BytesPerSecond)
	if predictor <= 0 {
		job.Progress.EtaSeconds = 0
		return
	}
	job.Progress.EtaSeconds = int64(float64(remaining)/predictor + 0.5)
}

// maxJobWarnings bounds a job's Warnings list: one entry per distinct
// diagnostic, kept in first-arrival order, up to this many entries; once
// full the list stops growing — the bounded-diagnostic pattern of
// pkg/smartdl's analysis_warnings.
const maxJobWarnings = 20

// refreshLocalPhase projects per-file local I/O onto the job-wide phase. A
// writing file (at least one is blocking on the disk) wins over a preparing
// one; a file still transferring from the network keeps the job in its plain
// running state so the aggregate speed stays visible and only the file line
// names the writing file.
func refreshLocalPhase(job *Job) {
	preparing := false
	writing := false
	transferring := false
	for i := range job.Files {
		switch job.Files[i].Status {
		case "preparing":
			preparing = true
		case "writing":
			writing = true
		case "active":
			transferring = true
		}
	}
	if transferring {
		if job.Phase == "preparing" || job.Phase == "writing" {
			job.Phase = ""
		}
		return
	}
	switch {
	case writing:
		// bytesPerSecond/etaSeconds stay truthful: bytes are still advancing,
		// and the UI hides both pills while the writing phase is shown.
		job.Phase = "writing"
	case preparing:
		job.Phase = "preparing"
		job.Progress.BytesPerSecond = 0
		job.Progress.EtaSeconds = 0
	default:
		if job.Phase == "preparing" || job.Phase == "writing" {
			job.Phase = ""
		}
	}
}

// applyJobProgress folds one downloader progress event into the job's
// aggregate state. The caller must hold the manager lock. now feeds the
// speed/ETA estimators and is passed in for deterministic testing.
func applyJobProgress(job *Job, evt hfdownloader.ProgressEvent, now time.Time) {
	switch evt.Event {
	case "plan_item":
		job.Progress.TotalFiles++
		job.Progress.TotalBytes += evt.Total
		job.Files = append(job.Files, JobFileProgress{
			Path:       evt.Path,
			TotalBytes: evt.Total,
			Status:     "pending",
		})

	case "file_start":
		for i := range job.Files {
			if job.Files[i].Path == evt.Path {
				job.Files[i].Status = "active"
				break
			}
		}
		refreshLocalPhase(job)

	case "file_preparing":
		// Local preparation (staging creation/preallocation or resume
		// validation) runs before the first byte. Mark the file so the job can
		// expose the preparing phase instead of plain running at 0 B/s.
		matched := false
		for i := range job.Files {
			if job.Files[i].Path == evt.Path {
				job.Files[i].Status = "preparing"
				matched = true
				break
			}
		}
		if matched {
			refreshLocalPhase(job)
		}

	case "file_progress":
		for i := range job.Files {
			if job.Files[i].Path == evt.Path {
				switch job.Files[i].Status {
				case "pending":
					job.Files[i].Status = classifyActivity("active", evt.LastReadAt, evt.LocalWorkInFlight, now)
				case "preparing", "active", "writing":
					job.Files[i].Status = classifyActivity(job.Files[i].Status, evt.LastReadAt, evt.LocalWorkInFlight, now)
				}
				job.Files[i].readBytes = evt.ReadBytes
				if !evt.ActivityOnly {
					job.Files[i].Downloaded = evt.Downloaded
				}
				break
			}
		}
		refreshLocalPhase(job)
		// total drives the progress bar (includes skipped/already-present
		// bytes); readTotal drives speed and ETA (only bytes actually read this
		// run, so already-present resume bytes never count). During the
		// resume-recovery window (resumeFloor > 0) the running sum under-counts
		// because plan_item has already added the full file list but only the
		// one processed file has Downloaded > 0, which would clobber the value
		// ResumeJob preserved. The monotonic guard keeps the preserved value on
		// screen until the sum catches up, at which point the floor is released
		// and a genuine rollback (e.g. downloadSingle's 200 fallback on a range
		// request truncating the .part file) propagates immediately.
		var total, readTotal int64
		for _, f := range job.Files {
			total += f.Downloaded
			readTotal += f.readBytes
		}
		if job.resumeFloor > 0 {
			if total > job.Progress.DownloadedBytes {
				job.Progress.DownloadedBytes = total
			}
			if total >= job.resumeFloor {
				job.resumeFloor = 0
			}
		} else {
			job.Progress.DownloadedBytes = total
		}
		if readTotal <= 0 {
			// No response byte has been read yet this run. Creation/prep time
			// must not start the transfer clock or seed the ETA average.
			job.Progress.BytesPerSecond = 0
			job.Progress.EtaSeconds = 0
		} else {
			updateJobSpeed(job, readTotal, now)
		}

	case "file_finalizing":
		// The file's bytes are all on disk; part assembly, hash verification
		// and the cache store are running — minutes of local I/O for a large
		// model, with no further file_progress events.
		for i := range job.Files {
			if job.Files[i].Path == evt.Path {
				job.Files[i].Status = "finalizing"
				break
			}
		}
		// A file still preparing keeps the preparing phase while no transfer
		// is running; only once preparation ends can the job be finalizing.
		refreshLocalPhase(job)
		if job.Phase == "preparing" {
			break
		}
		// Once no file is left downloading, the whole job is in local
		// post-processing: surface the phase and stop showing the stale
		// speed/ETA from the last transfer window. A writing file is still
		// transferring, just disk-bound, so it counts as downloading here.
		downloading := false
		for _, f := range job.Files {
			if f.Status == "active" || f.Status == "pending" || f.Status == "writing" {
				downloading = true
				break
			}
		}
		if !downloading {
			job.Phase = "finalizing"
			job.Progress.BytesPerSecond = 0
			job.Progress.EtaSeconds = 0
		}

	case "file_done":
		for i := range job.Files {
			if job.Files[i].Path == evt.Path {
				job.Files[i].Status = "complete"
				job.Files[i].Downloaded = job.Files[i].TotalBytes
				break
			}
		}
		refreshLocalPhase(job)
		job.Progress.CompletedFiles++
		// Recalculate total downloaded (skipped/completed files included).
		// Speed is intentionally not updated here: a skipped file emits only
		// file_done, and counting its full size would spike the reading.
		// Monotonic guard is scoped to the resume-recovery window — see
		// file_progress for the rationale.
		var total int64
		for _, f := range job.Files {
			total += f.Downloaded
		}
		if job.resumeFloor > 0 {
			if total > job.Progress.DownloadedBytes {
				job.Progress.DownloadedBytes = total
			}
			if total >= job.resumeFloor {
				job.resumeFloor = 0
			}
		} else {
			job.Progress.DownloadedBytes = total
		}

	case "finalizing":
		// Download is done; post-processing (friendly view, manifest) runs.
		job.Phase = "finalizing"
		job.Progress.BytesPerSecond = 0
		job.Progress.EtaSeconds = 0

	case "done", "error":
		// Terminal downloader events must not leave a running-only sub-state
		// (preparing or finalizing) on the job's final snapshot.
		job.Phase = ""

	case "warning":
		// Keep the downloader's non-fatal diagnostics (unpinned revision,
		// plan notices, unusable resume state, best-effort metadata
		// writes) in the job state — one entry per distinct diagnostic: a
		// resume or retry re-runs the plan and the downloader re-emits the
		// identical messages, and a repeat is the same fact, so it must
		// not duplicate in the snapshot nor consume the bounded cap that
		// would otherwise fill with duplicates and drop a later, distinct
		// diagnostic. First arrival wins: an existing entry keeps its
		// position. The snapshot broadcast right after this event carries
		// the list to listeners and the API, so no new transport is
		// needed.
		if evt.Message != "" && len(job.Warnings) < maxJobWarnings && !slices.Contains(job.Warnings, evt.Message) {
			job.Warnings = append(job.Warnings, evt.Message)
		}
	}
}

// runJob executes one dispatch. dispatchGeneration and dispatchID identify its
// queued state: a later transition may retire it while the goroutine is parked,
// and the worker must then neither claim the newer state nor clear its gate.
func (m *JobManager) runJob(job *Job, activityID uint64, dispatchGeneration int, dispatchID uint64) {
	ctx, cancel := context.WithCancel(context.Background())
	defer func() {
		cancel()
		if activityID != 0 {
			m.mu.Lock()
			delete(m.runActivities, activityID)
			m.bumpWriteDecisionLocked()
			m.dispatchLocked()
			m.mu.Unlock()
		}
		m.runWG.Done()
	}()

	m.mu.Lock()
	ownsDispatch := job.dispatchID == dispatchID
	if ownsDispatch {
		job.starting = false
	}
	if m.fenced || !ownsDispatch || job.generation != dispatchGeneration ||
		job.Status != JobStatusQueued || admissionPendingLocked(job) {
		// This dispatch no longer owns the job (cancelled, retried, re-limited
		// or closed): claiming would run a state whose admission never committed.
		m.dispatchLocked()
		m.mu.Unlock()
		return
	}
	job.cancel = cancel
	job.generation++
	myGeneration := job.generation // Track which generation we are
	job.Status = JobStatusRunning
	m.signalWriteDecisionLocked()
	job.Phase = ""
	now := time.Now()
	job.StartedAt = &now
	// Reset the speed window so this run measures only its own throughput.
	job.speedSamples = nil
	startSnap := m.cloneJobLocked(job)
	m.mu.Unlock()
	m.notifyListeners(startSnap)

	dlJob := hfdownloader.Job{
		Repo:               job.Repo,
		Revision:           job.Revision,
		IsDataset:          job.IsDataset,
		Filters:            job.Filters,
		Excludes:           job.Excludes,
		ExactMatch:         job.ExactMatch,
		StrictFiles:        job.StrictFiles,
		AppendFilterSubdir: job.AppendFilterSubdir,
		LocalRepo:          job.LocalRepo,
		BranchVariant:      job.BranchVariant,
		ShardRanges:        job.ShardRanges,
	}

	// Snapshot the manager config under the lock: a concurrent POST /api/settings
	// (UpdateConfig) replaces m.config, so reading the fields directly here would
	// be a data race.
	cfg := m.snapshotConfig()

	cache := jobCache(cfg, job)

	settings := hfdownloader.Settings{
		CacheDir:           cache.Root,
		HubDir:             cache.HubDir(),
		Concurrency:        cfg.Concurrency,
		MaxActiveDownloads: cfg.MaxActive,
		Token:              cfg.Token,
		MultipartThreshold: cfg.MultipartThreshold,
		Verify:             cfg.Verify,
		Retries:            cfg.Retries,
		StallTimeout:       cfg.StallTimeout,
		Endpoint:           cfg.Endpoint,
		Proxy:              cfg.Proxy,
		MaxSpeed:           cfg.MaxSpeed,
		SpeedLimiter:       m.speedLimiter,
	}

	// When the downloader's context is cancelled, check whether this was
	// an explicit cancel (user clicked Cancel) vs a pause or limit-enforce.
	// Only explicit cancels and deleted jobs should delete partial .part
	// files; pauses and re-queues must preserve them for resume.
	settings.CleanupPartialsOnCancel = func() bool {
		m.mu.RLock()
		defer m.mu.RUnlock()
		_, active := m.jobs[job.ID]
		return job.Status == JobStatusCancelled || !active
	}

	// Reset the per-job in-flight file set for this run. The downloader
	// calls this back from per-file goroutines to register every dst it
	// touches and to deregister each one once the file is finalized.
	// After Download() returns, the set contains exactly the dsts of
	// files that are still partial on disk for this job — which is the
	// set cleanupPausedJobPartFiles needs to remove precisely, without
	// disturbing a concurrent job that is downloading into the same
	// blobs directory or output subtree.
	//
	// We lock partialFilesMu (not m.mu) to swap the pointer, because
	// the callback captures the same mutex and any concurrent
	// allocate or finalize call from a still-running per-file
	// goroutine is using the same lock. The pointer indirection
	// (partialFilesPtr) lets cloneJobLocked snapshot the pointer
	// under partialFilesMu and then deep-copy the pointed-to map
	// under the same lock, while the downloader callback can
	// continue to mutate the same map through the pointer.
	//
	// partialFilesMu is allocated in CreateJob and in the
	// state-restore path, so by the time runJob runs the pointer
	// is stable — we don't write it here. The callback (and the
	// cleanupPausedJobPartFiles path) treat a nil pointer as
	// "stale, ignore", so a race where the cleanup runs after
	// runJob has finished is benign.
	newMap := make(map[string]struct{})
	job.partialFilesMu.Lock()
	job.partialFilesPtr = &newMap
	job.partialFilesMu.Unlock()
	settings.OnPartialFile = func(dst string, finalize bool) {
		job.partialFilesMu.Lock()
		defer job.partialFilesMu.Unlock()
		if job.partialFilesPtr == nil {
			// Defensive: if a stale callback fires after the pointer
			// was cleared (e.g. cleanupPausedJobPartFiles nilled it,
			// or a goroutine that started before this run's reset
			// finishes its allocate/finalize call), ignore it.
			return
		}
		if finalize {
			delete(*job.partialFilesPtr, dst)
		} else {
			(*job.partialFilesPtr)[dst] = struct{}{}
		}
	}

	// Local mode: write real files into job.LocalDir instead of the HF cache
	// layout. job.LocalDir is already resolved (per-request or server-global).
	// Clearing CacheDir forces flat-file output.
	if job.LocalDir != "" {
		settings.OutputDir = job.LocalDir
		settings.CacheDir = ""
		settings.HubDir = ""
	}
	settings.OnPlanComplete = func(plan hfdownloader.Plan) {
		paths, complete := jobPlannedWriteEntries(job, plan)
		planned, frozenComplete := plannedDestinationSet(paths)
		complete = complete && frozenComplete
		m.mu.Lock()
		if activity := m.runActivities[activityID]; activity != nil {
			activity.planned = planned
			activity.planKnown = true
			activity.planComplete = complete
			m.signalWriteDecisionLocked()
		}
		m.mu.Unlock()
	}

	// Progress callback - NOTE: must not hold lock when calling notifyListeners
	progressFunc := func(evt hfdownloader.ProgressEvent) {
		m.mu.Lock()
		applyJobProgress(job, evt, time.Now())
		progressSnap := m.cloneJobLocked(job)
		m.mu.Unlock() // Unlock BEFORE notifying to avoid deadlock
		m.notifyListeners(progressSnap)
	}

	err := hfdownloader.Run(ctx, dlJob, settings, progressFunc)

	m.mu.Lock()
	// Don't update status if:
	// 1. Job was paused (user intentionally stopped it)
	// 2. We're a stale goroutine (a newer runJob has started)
	if job.Status == JobStatusPaused || job.generation != myGeneration {
		// A paused job has freed its slot, so let the next queued job start.
		// On a generation mismatch a newer runJob owns the slot — don't.
		if job.generation == myGeneration {
			m.dispatchLocked()
		}
		m.mu.Unlock()
		return
	}
	endTime := time.Now()
	job.EndedAt = &endTime
	if ctx.Err() != nil {
		job.Status = JobStatusCancelled
	} else if err != nil {
		job.Status = JobStatusFailed
		job.Error = err.Error()
	} else {
		job.Status = JobStatusCompleted
	}
	// Phase is a running-only sub-state; a finished job must not retain it.
	job.Phase = ""
	m.signalWriteDecisionLocked()
	endSnap := m.cloneJobLocked(job)
	// This job finished and freed a slot; start the next queued job.
	m.dispatchLocked()
	m.mu.Unlock()

	m.notifyListeners(endSnap)

	// Persist state and record completed/failed jobs in history
	m.saveStateAndLog()
	if endSnap.Status == JobStatusCompleted || endSnap.Status == JobStatusFailed {
		if err := m.appendHistory(endSnap); err != nil {
			jobsLog.Warn("could not append history", "error", err, "job_id", endSnap.ID)
			m.mu.Lock()
			m.historyErr = errors.Join(m.historyErr, fmt.Errorf("append history for job %s: %w", endSnap.ID, err))
			m.mu.Unlock()
		}
	}
}

// cleanupPausedJobPartFiles cleans tracked partials after the job's runJob has exited.
// CancelJob uses it for a paused job and for a queued job whose dispatch never
// claimed the run; DismissJobResult uses it for paused jobs. Destinations come
// from Settings.OnPartialFile in the last run. An empty tracker is a no-op.
// CleanupJobPartFiles logs and skips missing paths and removal failures.
func (m *JobManager) cleanupPausedJobPartFiles(job *Job) {
	dsts := m.snapshotPartialFiles(job)
	// Clear the tracker before deleting the files so a stale callback
	// (one that fires from a goroutine that was still mid-call when we
	// snapshotted) cannot add the dst back to the map after we've
	// already decided to delete it. The downloader guard inside the
	// callback treats a nil pointer as "stale, ignore". nil
	// partialFilesMu (e.g. for jobs constructed in tests without
	// going through CreateJob) is a no-op.
	if job.partialFilesMu != nil {
		job.partialFilesMu.Lock()
		job.partialFilesPtr = nil
		job.partialFilesMu.Unlock()
	}
	if len(dsts) == 0 {
		return
	}
	cfg := m.snapshotConfig()
	cache := jobCache(cfg, job)
	settings := hfdownloader.Settings{
		CacheDir: cache.Root,
		HubDir:   cache.HubDir(),
	}
	if job.LocalDir != "" {
		settings.OutputDir = job.LocalDir
		settings.CacheDir = ""
		settings.HubDir = ""
	}
	endObservedMutation := m.beginObservedMutation(dsts)
	defer endObservedMutation()
	if err := hfdownloader.CleanupJobPartFiles(settings, dsts); err != nil {
		jobsLog.Warn("cleanup part files for paused job", "job_id", job.ID, "error", err)
	}
}

// snapshotPartialFiles returns a stable copy of the job's in-flight
// dst set under the per-job mutex. Callers (cleanupPausedJobPartFiles)
// use this to capture the set at the moment of cancel/dismiss, so the
// downloader can keep mutating the set on a future resume without
// racing the cleanup.
func (m *JobManager) snapshotPartialFiles(job *Job) []string {
	if job.partialFilesMu == nil {
		return nil
	}
	job.partialFilesMu.Lock()
	defer job.partialFilesMu.Unlock()
	if job.partialFilesPtr == nil {
		return nil
	}
	if len(*job.partialFilesPtr) == 0 {
		return nil
	}
	out := make([]string, 0, len(*job.partialFilesPtr))
	for dst := range *job.partialFilesPtr {
		out = append(out, dst)
	}
	return out
}
