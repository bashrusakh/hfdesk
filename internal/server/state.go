// Copyright 2025
// SPDX-License-Identifier: Apache-2.0

package server

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"time"

	"github.com/bashrusakh/hfdesk/internal/runtimepaths"
)

// jobsStateFile is the on-disk format for jobs_state.json.
type jobsStateFile struct {
	Jobs []*Job `json:"jobs"`
}

// stateMu serializes reads and writes of jobs_state.json.
var stateMu sync.Mutex

// SaveJobsState writes all jobs to jobs_state.json in the run directory.
// Only non-active terminal states and paused jobs are persisted (running/queued
// jobs are serialized as paused so they can be resumed after restart).
func SaveJobsState(jobs []*Job) error {
	return saveJobsState(JobsStatePath(), jobs)
}

// saveJobsStateLocked persists jobs to path. stateMu must be held.
func saveJobsStateLocked(path string, jobs []*Job) error {
	// Snapshot: clamp running/queued → paused so they appear resumable on next start
	persisted := make([]*Job, 0, len(jobs))
	for _, j := range jobs {
		copy := *j
		copy.cancel = nil
		if copy.Status == JobStatusRunning || copy.Status == JobStatusQueued {
			copy.Status = JobStatusPaused
		}
		persisted = append(persisted, &copy)
	}

	data, err := json.MarshalIndent(jobsStateFile{Jobs: persisted}, "", "  ")
	if err != nil {
		return err
	}
	// The state directory is created with the mode the server owns: an
	// owner-only directory for a supervised instance, the historical mode
	// for an interactive run.
	if err := ensureStateDir(filepath.Dir(path), syncStateDir); err != nil {
		return err
	}
	return replaceJobsStateFile(path, data, defaultStateFileOps{})
}

// stateDirUnsynced records, per state directory, the parent entries whose sync
// failed on an earlier save. stateMu guards it, since ensureStateDir runs on
// the serialized save path. Those directories usually survive the failure: the
// state, history and targets files already live inside them, so they cannot be
// removed. A retry would then find them existing, sync nothing, and could
// acknowledge an admission whose parent entry is still not durable. Retrying
// the recorded parents keeps later saves from adding a directory sync of their
// own.
var stateDirUnsynced = map[string][]string{}

// ensureStateDir creates dir like os.MkdirAll and makes every directory it
// creates durable. Syncing a directory persists its entries, not the
// directory's own entry in its parent, so a state directory created by this
// save would otherwise be lost by power loss with the state file inside it.
// syncDir is the platform directory-sync primitive.
func ensureStateDir(dir string, syncDir func(string) error) error {
	var created []string
	for d := dir; ; d = filepath.Dir(d) {
		if _, err := os.Stat(d); err == nil {
			break
		} else if !errors.Is(err, os.ErrNotExist) {
			return err
		}
		created = append(created, d)
		if parent := filepath.Dir(d); parent == d {
			break
		}
	}
	if err := os.MkdirAll(dir, serverDirMode()); err != nil {
		return err
	}
	// Every created level needs its parent entry synced. Parents recorded from
	// an earlier failed save are retried as well: their directories may still
	// exist, so the loop above found nothing left to create or sync.
	parents := append([]string(nil), stateDirUnsynced[dir]...)
	for _, d := range created {
		if parent := filepath.Dir(d); !slices.Contains(parents, parent) {
			parents = append(parents, parent)
		}
	}
	for i, parent := range parents {
		if err := syncDir(parent); err != nil {
			stateDirUnsynced[dir] = parents[i:]
			syncErr := fmt.Errorf("sync state directory parent: %w", err)
			// Undoing this call's creation lets the retry repeat both the
			// creation and the sync. When that cleanup fails, for example
			// because a history append already wrote into the directory, the
			// recorded parents make the retry sync them anyway.
			var removeErr error
			for _, createdDir := range created {
				if err := os.Remove(createdDir); err != nil && !errors.Is(err, os.ErrNotExist) {
					removeErr = errors.Join(removeErr, fmt.Errorf("remove unsynced state directory %s: %w", createdDir, err))
				}
			}
			return errors.Join(syncErr, removeErr)
		}
	}
	delete(stateDirUnsynced, dir)
	return nil
}

func saveJobsState(path string, jobs []*Job) error {
	stateMu.Lock()
	defer stateMu.Unlock()
	return saveJobsStateLocked(path, jobs)
}

// loadJobsState reads jobs_state.json. Returns empty slice (not error) if the
// file does not exist yet.
func loadJobsState(path string) ([]*Job, error) {
	stateMu.Lock()
	defer stateMu.Unlock()
	return loadJobsStateLocked(path)
}

// loadJobsStateLocked reads jobs from path. stateMu must be held.
func loadJobsStateLocked(path string) ([]*Job, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			// A missing entry is empty state; an existing one that cannot be
			// resolved (a dangling symlink) is unreadable, never absent.
			if _, lerr := os.Lstat(path); lerr == nil {
				return nil, fmt.Errorf("jobs state %s exists but cannot be read: %w", path, err)
			} else if !os.IsNotExist(lerr) {
				return nil, lerr
			}
			return nil, nil
		}
		return nil, err
	}

	var sf jobsStateFile
	if err := json.Unmarshal(data, &sf); err != nil {
		return nil, err
	}
	return sf.Jobs, nil
}

type stateFileOps interface {
	createTemp(dir string) (stateTempFile, error)
	rename(oldpath, newpath string) error
	remove(path string) error
	stat(path string) (os.FileInfo, error)
}

type stateTempFile interface {
	Name() string
	Write([]byte) (int, error)
	Chmod(os.FileMode) error
	Sync() error
	Close() error
}

type defaultStateFileOps struct{}

func (defaultStateFileOps) createTemp(dir string) (stateTempFile, error) {
	for range 10 {
		var random [12]byte
		if _, err := rand.Read(random[:]); err != nil {
			return nil, err
		}
		name := filepath.Join(dir, ".jobs_state-"+hex.EncodeToString(random[:])+".tmp")
		file, err := os.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
		if errors.Is(err, os.ErrExist) {
			continue
		}
		return file, err
	}
	return nil, fmt.Errorf("could not allocate unique jobs state temp file")
}
func (defaultStateFileOps) rename(oldpath, newpath string) error {
	return renameStateFile(oldpath, newpath)
}
func (defaultStateFileOps) remove(path string) error              { return os.Remove(path) }
func (defaultStateFileOps) stat(path string) (os.FileInfo, error) { return os.Stat(path) }

// errStateReplaceUnsynced marks a state file already replaced but not confirmed durable.
var errStateReplaceUnsynced = errors.New("jobs state replaced but not confirmed durable")

// replaceJobsStateFile commits a complete state file without truncating the old one.
func replaceJobsStateFile(path string, data []byte, ops stateFileOps) (retErr error) {
	tmp, err := ops.createTemp(filepath.Dir(path))
	if err != nil {
		return fmt.Errorf("create jobs state temp file: %w", err)
	}
	tmpPath := tmp.Name()
	renamed := false
	defer func() {
		if !renamed {
			if err := ops.remove(tmpPath); err != nil && !errors.Is(err, os.ErrNotExist) {
				retErr = errors.Join(retErr, fmt.Errorf("remove jobs state temp file: %w", err))
			}
		}
	}()

	mode := os.FileMode(0)
	preserveMode := false
	if info, err := ops.stat(path); err == nil {
		mode = info.Mode().Perm()
		preserveMode = true
	} else if !errors.Is(err, os.ErrNotExist) {
		return errors.Join(fmt.Errorf("stat jobs state file: %w", err), wrapStateErr("close jobs state temp file", tmp.Close()))
	}
	if preserveMode {
		if err := tmp.Chmod(mode); err != nil {
			return errors.Join(fmt.Errorf("set jobs state temp permissions: %w", err), wrapStateErr("close jobs state temp file", tmp.Close()))
		}
	}
	n, writeErr := tmp.Write(data)
	if writeErr == nil && n != len(data) {
		writeErr = fmt.Errorf("short write: wrote %d of %d bytes", n, len(data))
	}
	var syncErr error
	if writeErr == nil {
		syncErr = tmp.Sync()
	}
	closeErr := tmp.Close()
	if writeErr != nil || syncErr != nil || closeErr != nil {
		return errors.Join(wrapStateErr("write jobs state temp file", writeErr), wrapStateErr("sync jobs state temp file", syncErr), wrapStateErr("close jobs state temp file", closeErr))
	}
	if err := ops.rename(tmpPath, path); err != nil {
		if !errors.Is(err, errStateReplaceUnsynced) {
			return fmt.Errorf("replace jobs state file: %w", err)
		}
		// Already replaced: keep memory consistent and report the durability limit.
		jobsLog.Warn("jobs state replaced but not confirmed durable", "path", path, "error", err)
	}
	renamed = true
	return nil
}

func wrapStateErr(operation string, err error) error {
	if err == nil {
		return nil
	}
	return fmt.Errorf("%s: %w", operation, err)
}

// HistoryEntry is a completed download recorded in download_history.json.
type HistoryEntry struct {
	ID        string    `json:"id"`
	Repo      string    `json:"repo"`
	Revision  string    `json:"revision"`
	IsDataset bool      `json:"isDataset,omitempty"`
	OutputDir string    `json:"outputDir"`
	HubDir    string    `json:"hubDir,omitempty"`
	Status    JobStatus `json:"status"` // completed or failed
	Error     string    `json:"error,omitempty"`
	StartedAt time.Time `json:"startedAt"`
	EndedAt   time.Time `json:"endedAt"`
	// Aggregate totals at end of run
	TotalFiles int   `json:"totalFiles"`
	TotalBytes int64 `json:"totalBytes"`
}

// historyFile is the on-disk shape of download_history.json: a flat
// list of HistoryEntry records, one per completed or failed job.
type historyFile struct {
	Entries []HistoryEntry `json:"entries"`
}

// historyMu serializes reads and writes of download_history.json.
var historyMu sync.Mutex

// AppendHistory appends a completed/failed job to download_history.json.
func AppendHistory(job *Job) error {
	historyMu.Lock()
	defer historyMu.Unlock()

	hf, err := loadHistoryLocked()
	if err != nil {
		return err
	}

	entry := HistoryEntry{
		ID:         job.ID,
		Repo:       job.Repo,
		Revision:   job.Revision,
		IsDataset:  job.IsDataset,
		OutputDir:  job.OutputDir,
		HubDir:     job.HubDir,
		Status:     job.Status,
		Error:      job.Error,
		TotalFiles: job.Progress.TotalFiles,
		TotalBytes: job.Progress.TotalBytes,
	}
	if job.StartedAt != nil {
		entry.StartedAt = *job.StartedAt
	}
	if job.EndedAt != nil {
		entry.EndedAt = *job.EndedAt
	}

	hf.Entries = append(hf.Entries, entry)

	data, err := json.MarshalIndent(hf, "", "  ")
	if err != nil {
		return err
	}
	// The state directory comes from the effective runtime path model, so a
	// supervised instance writes its history into its own state root. The
	// directory is created with the mode the server owns.
	if err := os.MkdirAll(runtimepaths.StateDir(), serverDirMode()); err != nil {
		return err
	}
	return os.WriteFile(HistoryPath(), data, 0o644)
}

// LoadHistory reads download_history.json. Returns empty slice if file absent.
func LoadHistory() ([]HistoryEntry, error) {
	historyMu.Lock()
	defer historyMu.Unlock()
	hf, err := loadHistoryLocked()
	if err != nil {
		return nil, err
	}
	return hf.Entries, nil
}

// loadHistoryLocked reads download_history.json. Caller MUST hold
// historyMu. Returns an empty historyFile if the file does not yet
// exist.
func loadHistoryLocked() (*historyFile, error) {
	data, err := os.ReadFile(HistoryPath())
	if err != nil {
		if os.IsNotExist(err) {
			return &historyFile{}, nil
		}
		return nil, err
	}
	var hf historyFile
	if err := json.Unmarshal(data, &hf); err != nil {
		return nil, err
	}
	return &hf, nil
}
