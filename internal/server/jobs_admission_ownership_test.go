// Copyright 2025
// SPDX-License-Identifier: Apache-2.0

package server

import (
	"errors"
	"path/filepath"
	"testing"
	"time"
)

// TestStaleDispatchDoesNotClaimSupersededAdmission reproduces the worker-startup
// ownership defect: a worker dispatched for one queued state can still be parked
// when a newer transition retires it. Claiming would run a state that was never
// durable (or that a newer owner replaced). Each case changes exactly one stale
// dimension, so it fails independently when that guard is removed.
func TestStaleDispatchDoesNotClaimSupersededAdmission(t *testing.T) {
	for _, tc := range []struct {
		name  string
		stale func(*Job) *jobAdmission
	}{
		{"generation retired", func(job *Job) *jobAdmission {
			job.generation++ // resetAndQueueRestartLocked
			return nil
		}},
		{"dispatch superseded", func(job *Job) *jobAdmission {
			job.dispatchID++ // a newer dispatch now owns starting
			return nil
		}},
		{"admission pending", func(job *Job) *jobAdmission {
			adm := &jobAdmission{done: make(chan struct{})}
			job.admission = adm // resetAndQueueRestartLocked, not yet durable
			return adm
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m, root, started, _ := newBlockingJobManager(t)
			job := addRestartCandidate(m, root, "stale-dispatch", JobStatusFailed)
			// Occupy the only active slot: a stale worker that returns may
			// legitimately re-dispatch, and this keeps that fresh worker from
			// masking which dispatch actually claimed the job.
			addRestartCandidate(m, root, "slot-holder", JobStatusRunning)

			m.mu.Lock()
			m.fenced = false
			job.starting = true
			job.dispatchID = 7
			dispatchedGeneration := job.generation
			adm := tc.stale(job)
			staleGeneration := job.generation
			job.Status = JobStatusQueued
			m.mu.Unlock()

			m.runWG.Add(1)
			done := make(chan struct{})
			go func() {
				m.runJob(job, 0, dispatchedGeneration, 7)
				close(done)
			}()
			t.Cleanup(func() {
				m.CancelJob(job.ID)
				select {
				case <-done:
				case <-time.After(5 * time.Second):
					t.Error("stale worker did not finish")
				}
			})

			select {
			case <-done:
			case <-started:
				t.Fatal("a stale dispatch claimed the superseded state and started its transfer")
			case <-time.After(5 * time.Second):
				t.Fatal("stale worker did not resolve")
			}

			m.mu.RLock()
			status, admission, generation := job.Status, job.admission, job.generation
			m.mu.RUnlock()
			if status != JobStatusQueued || generation != staleGeneration {
				t.Fatalf("stale worker claimed the newer state: status=%s generation=%d, want queued/%d", status, generation, staleGeneration)
			}
			if admission != adm {
				t.Fatalf("stale worker detached the newer admission: %p, want %p", admission, adm)
			}
		})
	}
}

// TestSupersededCreateIsNotAcknowledged reproduces the snapshot/acknowledgment
// mismatch: while a create waits for its serialized write, the tentative job is
// cancelled and dismissed. The successful write never contains the job, so the
// create must not answer with a detached job as if it had been accepted.
func TestSupersededCreateIsNotAcknowledged(t *testing.T) {
	m := newFencedJobManager(t)
	_, release := holdSaveQueue(t, m)

	createDone := goCreate(m, DownloadRequest{Repo: "owner/model"})
	supersededCreate(t, m, createDone, release)
}

// TestSupersededRestartIsNotAcknowledged reproduces the restart half of the
// same defect, plus the partial-file boundary: the resume's write is serialized
// after a cancellation that superseded it, so it must not report success for a
// transition it never wrote, and the cancellation must still clean up the
// partials the already-exited paused runner left behind.
func TestSupersededRestartIsNotAcknowledged(t *testing.T) {
	m := newFencedJobManager(t)
	job := addRestartCandidate(m, t.TempDir(), "superseded-restart", JobStatusPaused)
	partials := map[string]struct{}{filepath.Join(t.TempDir(), "partial.part"): {}}
	job.partialFilesMu.Lock()
	job.partialFilesPtr = &partials
	job.partialFilesMu.Unlock()

	_, release := holdSaveQueue(t, m)
	resumeDone := goRestart((*JobManager).ResumeJobResult, m, job.ID)
	waitStatus(t, m, job.ID, JobStatusQueued)

	cancelDone := make(chan bool, 1)
	go func() { cancelDone <- m.CancelJob(job.ID) }()
	waitStatus(t, m, job.ID, JobStatusCancelled)
	release()

	if err := <-resumeDone; !errors.Is(err, errJobAdmissionSuperseded) {
		t.Fatalf("resume error = %v, want %v", err, errJobAdmissionSuperseded)
	}
	if !<-cancelDone {
		t.Fatal("cancel did not accept the job")
	}
	job.partialFilesMu.Lock()
	tracked := job.partialFilesPtr
	job.partialFilesMu.Unlock()
	if tracked != nil {
		t.Fatalf("cancel during a pending resume left paused partials tracked: %#v", *tracked)
	}
}

// TestListJobsShowsOnlyDurableState reproduces the tentative-state boundary
// leak: a WebSocket init (ListJobs) during a pending create advertises a job
// that may never become durable, and during a pending restart advertises the
// not-yet-written reset instead of the last durable state.
func TestListJobsShowsOnlyDurableState(t *testing.T) {
	m := newFencedJobManager(t)

	t.Run("create", func(t *testing.T) {
		_, release := holdSaveQueue(t, m)
		createDone := goCreate(m, DownloadRequest{Repo: "owner/tentative"})
		waitForCondition(t, "the tentative create", func() bool {
			m.mu.RLock()
			defer m.mu.RUnlock()
			return len(m.jobs) == 1
		})
		if jobs := m.ListJobs(); len(jobs) != 0 {
			t.Fatalf("list exposed an unpersisted create: %#v", jobs)
		}
		release()
		if res := <-createDone; res.err != nil {
			t.Fatalf("create: %v", res.err)
		}
		if jobs := m.ListJobs(); len(jobs) != 1 || jobs[0].Status != JobStatusQueued {
			t.Fatalf("committed create not listed: %#v", jobs)
		}
	})

	t.Run("restart", func(t *testing.T) {
		_, release := holdSaveQueue(t, m)
		job := addRestartCandidate(m, t.TempDir(), "restart-list", JobStatusPaused)
		resumeDone := goRestart((*JobManager).ResumeJobResult, m, job.ID)
		waitStatus(t, m, job.ID, JobStatusQueued)
		var listed *Job
		for _, candidate := range m.ListJobs() {
			if candidate.ID == job.ID {
				listed = candidate
			}
		}
		if listed == nil || listed.Status != JobStatusPaused {
			t.Fatalf("list exposed the tentative restart instead of the durable state: %#v", listed)
		}
		release()
		if err := <-resumeDone; err != nil {
			t.Fatalf("resume: %v", err)
		}
	})
}

// TestCancelOfUncommittedRestartKeepsDurableRunState reproduces the
// cancellation-view leak: a resume has already replaced the paused state with
// its tentative reset (Files cleared, progress zeroed) but its write has not
// committed when the job is cancelled. The cancellation supersedes that
// admission, so the persisted cancelled record must describe the last durable
// run instead of the abandoned reset.
func TestCancelOfUncommittedRestartKeepsDurableRunState(t *testing.T) {
	m := newFencedJobManager(t)
	job := addRestartCandidate(m, t.TempDir(), "cancel-uncommitted", JobStatusPaused)
	_, release := holdSaveQueue(t, m)

	resumeDone := goRestart((*JobManager).ResumeJobResult, m, job.ID)
	waitStatus(t, m, job.ID, JobStatusQueued)

	cancelDone := make(chan bool, 1)
	go func() { cancelDone <- m.CancelJob(job.ID) }()
	waitStatus(t, m, job.ID, JobStatusCancelled)
	release()

	if err := <-resumeDone; !errors.Is(err, errJobAdmissionSuperseded) {
		t.Fatalf("resume error = %v, want %v", err, errJobAdmissionSuperseded)
	}
	if !<-cancelDone {
		t.Fatal("cancel did not accept the job")
	}

	loaded, err := loadJobsState(m.statePath)
	if err != nil {
		t.Fatal(err)
	}
	if len(loaded) != 1 {
		t.Fatalf("persisted jobs = %d, want 1", len(loaded))
	}
	got := loaded[0]
	if got.Status != JobStatusCancelled {
		t.Fatalf("persisted status = %s, want %s", got.Status, JobStatusCancelled)
	}
	if len(got.Files) != 1 || got.Files[0].Path != "old" || got.Progress.TotalBytes != 29 {
		t.Fatalf("cancelled record lost the durable run state: %#v", got)
	}
}

// TestCancelOfDispatchedButUnclaimedRunCleansPartials reproduces the cleanup
// ownership gap: a resumed job is dispatched (starting) but its worker has not
// claimed it. Under m.mu a queued job cannot have a claiming runner (the claim
// sets Running under the same lock), so the cancellation must clean the exited
// run's partials itself: the dispatched worker returns without entering the
// downloader, and a committed admission may still be attached when it happens.
func TestCancelOfDispatchedButUnclaimedRunCleansPartials(t *testing.T) {
	for _, tc := range []struct {
		name      string
		admission func(*Job) *jobAdmission
	}{
		{"dispatched", func(*Job) *jobAdmission { return nil }},
		{"committed admission", func(job *Job) *jobAdmission {
			prev := &Job{ID: job.ID, Status: JobStatusPaused}
			return &jobAdmission{prev: prev, committed: true, done: make(chan struct{})}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := newFencedJobManager(t)
			job := addRestartCandidate(m, t.TempDir(), "unclaimed", JobStatusPaused)
			partials := map[string]struct{}{filepath.Join(t.TempDir(), "partial.part"): {}}
			job.partialFilesMu.Lock()
			job.partialFilesPtr = &partials
			job.partialFilesMu.Unlock()

			m.mu.Lock()
			job.Status = JobStatusQueued
			job.starting = true // dispatched; the worker cannot have claimed it
			job.admission = tc.admission(job)
			m.mu.Unlock()

			if !m.CancelJob(job.ID) {
				t.Fatal("cancel did not accept the dispatched job")
			}
			job.partialFilesMu.Lock()
			tracked := job.partialFilesPtr
			job.partialFilesMu.Unlock()
			if tracked != nil {
				t.Fatalf("cancel of an unclaimed dispatch left partials tracked: %#v", *tracked)
			}
		})
	}
}

// TestRestartRollbackDoesNotAliasPreviousFiles reproduces the rollback aliasing
// defect: restoring the previous state by assigning its Files slice makes the
// live job share elements with the admission's durable record, so a later
// progress update mutates the record another save may still encode.
func TestRestartRollbackDoesNotAliasPreviousFiles(t *testing.T) {
	m := &JobManager{jobs: map[string]*Job{}}
	job := &Job{ID: "alias", Files: []JobFileProgress{{Path: "old", Downloaded: 1}}}
	previous := m.cloneJobLocked(job)

	restoreRestartStateLocked(job, previous)

	// applyJobProgress updates file entries in place.
	job.Files[0].Downloaded = 99
	if previous.Files[0].Downloaded != 1 {
		t.Fatalf("rollback aliased the durable record: previous file = %#v", previous.Files[0])
	}
}
