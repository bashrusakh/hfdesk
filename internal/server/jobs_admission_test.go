// Copyright 2025
// SPDX-License-Identifier: Apache-2.0

package server

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// admissionSaveQueue is a FIFO sync.Locker for the manager's save
// serialization: a test can observe queued saves and release them in call
// order, making an otherwise timing-dependent admission interleaving
// deterministic.
type admissionSaveQueue struct {
	mu      sync.Mutex
	held    bool
	waiters []chan struct{}
}

func (q *admissionSaveQueue) Lock() {
	q.mu.Lock()
	if !q.held {
		q.held = true
		q.mu.Unlock()
		return
	}
	ready := make(chan struct{})
	q.waiters = append(q.waiters, ready)
	q.mu.Unlock()
	<-ready
}

func (q *admissionSaveQueue) Unlock() {
	q.mu.Lock()
	if len(q.waiters) == 0 {
		q.held = false
		q.mu.Unlock()
		return
	}
	ready := q.waiters[0]
	q.waiters = q.waiters[1:]
	q.mu.Unlock()
	close(ready)
}

func (q *admissionSaveQueue) waiting() int {
	q.mu.Lock()
	defer q.mu.Unlock()
	return len(q.waiters)
}

func waitForCondition(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(time.Millisecond)
	}
}

// nextJobUpdate reads the next update a listener received, failing the test
// instead of blocking forever when none arrives.
func nextJobUpdate(t *testing.T, updates <-chan *Job) *Job {
	t.Helper()
	select {
	case job := <-updates:
		return job
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for a job update")
		return nil
	}
}

func newFencedJobManager(t *testing.T) *JobManager {
	t.Helper()
	m := newTestJobManager(t, Config{CacheDir: t.TempDir()}, nil)
	m.mu.Lock()
	m.fenced = true // Keep scheduler execution outside this admission test.
	m.mu.Unlock()
	return m
}

func unfence(m *JobManager) {
	m.mu.Lock()
	m.fenced = false
	m.mu.Unlock()
}

// newBlockingJobManager returns a manager whose Hub holds the transfer, the
// root its jobs use, the channel reporting the first transfer, and a release
// that is idempotent so a failing test cannot deadlock its cleanup.
func newBlockingJobManager(t *testing.T) (m *JobManager, root string, started <-chan struct{}, release func()) {
	t.Helper()
	root = t.TempDir()
	hf, started, releaseDownload := blockingPlanServer(t, "model.gguf")
	var once sync.Once
	release = func() { once.Do(func() { releaseDownload(); hf.Close() }) }
	t.Cleanup(release)
	m = newJobManagerWithStatePath(Config{CacheDir: root, Endpoint: hf.URL, MaxActive: 1}, nil, filepath.Join(root, "jobs_state.json"))
	registerTestJobManagerCleanup(t, m)
	return m, root, started, release
}

// installSaveQueue replaces the save serialization with an inspectable FIFO.
func installSaveQueue(m *JobManager) *admissionSaveQueue {
	queue := &admissionSaveQueue{}
	m.saveMu = queue
	return queue
}

// holdSaveQueue installs the queue and holds it until release is called.
func holdSaveQueue(t *testing.T, m *JobManager) (queue *admissionSaveQueue, release func()) {
	t.Helper()
	queue = installSaveQueue(m)
	queue.Lock()
	var once sync.Once
	release = func() { once.Do(queue.Unlock) }
	t.Cleanup(release)
	return queue, release
}

// holdAdmissionWrite parks the first state write (after handing its single job
// to the returned channel) until release is called.
func holdAdmissionWrite(t *testing.T, m *JobManager) (observed <-chan *Job, release func()) {
	t.Helper()
	observedCh := make(chan *Job, 1)
	releaseCh := make(chan struct{})
	var once sync.Once
	release = func() { once.Do(func() { close(releaseCh) }) }
	t.Cleanup(release)
	var persistOnce sync.Once
	m.persistStateFile = func(path string, jobs []*Job) error {
		persistOnce.Do(func() {
			if len(jobs) == 1 {
				observedCh <- jobs[0]
			}
			<-releaseCh
		})
		return saveJobsState(path, jobs)
	}
	return observedCh, release
}

type restartAction func(*JobManager, string) (bool, error)

// resumeJob and retryJob report only eligibility, for tests that do not
// inspect the admission failure.
func resumeJob(m *JobManager, id string) bool {
	ok, err := m.ResumeJobResult(id)
	return ok && err == nil
}

func retryJob(m *JobManager, id string) bool {
	ok, err := m.RetryJobResult(id)
	return ok && err == nil
}

// goRestart runs a resume/retry in the background; the channel yields its
// error, a rejection reported as an error too.
func goRestart(act restartAction, m *JobManager, id string) <-chan error {
	done := make(chan error, 1)
	go func() {
		ok, err := act(m, id)
		if !ok && err == nil {
			err = errors.New("restart was rejected")
		}
		done <- err
	}()
	return done
}

type createResult struct {
	job      *Job
	existing bool
	err      error
}

func goCreate(m *JobManager, req DownloadRequest) <-chan createResult {
	done := make(chan createResult, 1)
	go func() {
		job, existing, err := m.CreateJob(req)
		done <- createResult{job, existing, err}
	}()
	return done
}

func waitStatus(t *testing.T, m *JobManager, id string, want JobStatus) {
	t.Helper()
	waitForCondition(t, "job "+id+" to become "+string(want), func() bool {
		m.mu.RLock()
		defer m.mu.RUnlock()
		job, ok := m.jobs[id]
		return ok && job.Status == want
	})
}

func onlyJobID(t *testing.T, m *JobManager) string {
	t.Helper()
	m.mu.RLock()
	defer m.mu.RUnlock()
	for id := range m.jobs {
		return id
	}
	t.Fatal("no job is registered")
	return ""
}

// liveJob returns the registered job's current state, bypassing the durable
// projection GetJob applies.
func liveJob(m *JobManager, id string) *Job {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.cloneJobLocked(m.jobs[id])
}

// TestAdmissionPersistsBeforeDispatch pins the durable-admission contract: the
// queued/reset state reaches storage before the scheduler may start the
// transfer, and the transfer starts only after that write completes.
func TestAdmissionPersistsBeforeDispatch(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status JobStatus
		act    restartAction
	}{
		{"create", "", nil},
		{"resume", JobStatusPaused, (*JobManager).ResumeJobResult},
		{"retry", JobStatusFailed, (*JobManager).RetryJobResult},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m, root, started, _ := newBlockingJobManager(t)
			var id string
			if tc.act != nil {
				id = addRestartCandidate(m, root, tc.name, tc.status).ID
				unfence(m)
			}
			observed, releasePersist := holdAdmissionWrite(t, m)

			var done <-chan error
			if tc.act != nil {
				done = goRestart(tc.act, m, id)
			} else {
				errs := make(chan error, 1)
				created := goCreate(m, DownloadRequest{Repo: "owner/model"})
				go func() { errs <- (<-created).err }()
				done = errs
			}

			select {
			case p := <-observed:
				if p.Status != JobStatusQueued || p.starting {
					t.Fatalf("persisted admission state = %#v, want queued and not starting", p)
				}
				if got := liveJob(m, p.ID); got == nil || got.starting || got.Status == JobStatusRunning {
					t.Fatalf("job left the admission gate before its state was durable: %#v", got)
				}
				select {
				case <-started:
					t.Fatal("download started before its admission was persisted")
				default:
				}
			case <-time.After(5 * time.Second):
				t.Fatalf("%s did not reach its admission write", tc.name)
			}

			releasePersist()
			if err := <-done; err != nil {
				t.Fatalf("%s: %v", tc.name, err)
			}
			select {
			case <-started:
			case <-time.After(5 * time.Second):
				t.Fatalf("download did not start after the %s admission write completed", tc.name)
			}
		})
	}
}

// TestAdmissionPersistFailureIsReported proves a failed admission write is an
// honest error: no job is left behind to run as an untracked transfer, an
// accepted restart rolls back to its previous visible state, and the HTTP
// surface reports the failure instead of claiming success.
func TestAdmissionPersistFailureIsReported(t *testing.T) {
	want := errors.New("disk full")
	restarts := []struct {
		name   string
		status JobStatus
		act    restartAction
		handle func(*Server, http.ResponseWriter, *http.Request)
	}{
		{"resume", JobStatusPaused, (*JobManager).ResumeJobResult, (*Server).handleResumeJob},
		{"retry", JobStatusFailed, (*JobManager).RetryJobResult, (*Server).handleRetryJob},
	}

	t.Run("create", func(t *testing.T) {
		m := newFencedJobManager(t)
		m.persistStateFile = func(string, []*Job) error { return want }
		t.Cleanup(func() { m.persistStateFile = saveJobsState })

		job, existing, err := m.CreateJob(DownloadRequest{Repo: "owner/model"})
		if job != nil || existing || !errors.Is(err, want) {
			t.Fatalf("CreateJob = (%v, %v, %v), want a wrapped %v", job, existing, err, want)
		}
		if jobs := m.ListJobs(); len(jobs) != 0 {
			t.Fatalf("failed admission left a job behind: %#v", jobs)
		}
		if running, queued := m.activeCounts(); running != 0 || queued != 0 {
			t.Fatalf("failed admission left active work: running=%d queued=%d", running, queued)
		}
	})

	for _, tc := range restarts {
		t.Run("manager/"+tc.name, func(t *testing.T) {
			m := newFencedJobManager(t)
			job := addRestartCandidate(m, t.TempDir(), "restart-"+tc.name, tc.status)
			m.persistStateFile = func(string, []*Job) error { return want }
			t.Cleanup(func() { m.persistStateFile = saveJobsState })

			accepted, err := tc.act(m, job.ID)
			if accepted || !errors.Is(err, want) {
				t.Fatalf("restart = (%v, %v), want (false, wrapped %v)", accepted, err, want)
			}
			got, ok := m.GetJob(job.ID)
			if !ok || got.Status != tc.status || got.admission != nil {
				t.Fatalf("failed admission did not roll back: %#v", got)
			}
			if got.Progress.DownloadedBytes != 17 || len(got.Files) != 1 {
				t.Fatalf("failed admission kept the reset progress: %#v", got)
			}
			if got.starting {
				t.Fatalf("failed admission dispatched the job: %#v", got)
			}
		})
		t.Run("api/"+tc.name, func(t *testing.T) {
			s := newTestServerWithConfig(t, Config{CacheDir: t.TempDir()})
			job := addRestartCandidate(s.jobs, t.TempDir(), "api-"+tc.name, tc.status)
			s.jobs.persistStateFile = func(string, []*Job) error { return want }
			t.Cleanup(func() { s.jobs.persistStateFile = saveJobsState })

			req := httptest.NewRequest(http.MethodPost, "/api/jobs/"+job.ID+"/"+tc.name, nil)
			req.SetPathValue("id", job.ID)
			w := httptest.NewRecorder()
			tc.handle(s, w, req)

			if w.Code != http.StatusInternalServerError {
				t.Fatalf("status = %d, want 500; body=%s", w.Code, w.Body.String())
			}
			if !strings.Contains(w.Body.String(), want.Error()) {
				t.Fatalf("response %s does not name the persistence failure", w.Body.String())
			}
		})
	}
}

// TestAdmissionSavesSerialize proves admission writes share the manager's
// snapshot-through-commit serialization: a later cancellation cannot be
// overwritten by an older admission snapshot, and one admission's save
// serializes another in-flight admission at its last durable state.
func TestAdmissionSavesSerialize(t *testing.T) {
	t.Run("a later cancellation is not overwritten", func(t *testing.T) {
		m := newFencedJobManager(t)
		admissionStarted := make(chan string, 1)
		releasePersist := make(chan struct{})
		release := sync.OnceFunc(func() { close(releasePersist) })
		t.Cleanup(release)
		var calls atomic.Int32
		m.persistStateFile = func(path string, jobs []*Job) error {
			if calls.Add(1) == 1 {
				admissionStarted <- jobs[0].ID
				<-releasePersist
			}
			return saveJobsState(path, jobs)
		}

		createDone := goCreate(m, DownloadRequest{Repo: "owner/model"})
		var id string
		select {
		case id = <-admissionStarted:
		case <-time.After(5 * time.Second):
			t.Fatal("create did not reach its admission write")
		}

		cancelDone := make(chan bool, 1)
		go func() { cancelDone <- m.CancelJob(id) }()
		release()

		if res := <-createDone; res.err != nil {
			t.Fatalf("CreateJob: %v", res.err)
		}
		select {
		case ok := <-cancelDone:
			if !ok {
				t.Fatal("cancel of the admitted job failed")
			}
		case <-time.After(5 * time.Second):
			t.Fatal("cancel did not finish after the admission write")
		}

		loaded, err := loadJobsState(m.statePath)
		if err != nil {
			t.Fatal(err)
		}
		if len(loaded) != 1 || loaded[0].ID != id || loaded[0].Status != JobStatusCancelled {
			t.Fatalf("older admission snapshot overwrote the cancellation: %#v", loaded)
		}
	})

	t.Run("another admission's save persists only durable state", func(t *testing.T) {
		m := newFencedJobManager(t)
		first := addRestartCandidate(m, t.TempDir(), "first", JobStatusPaused)
		second := addRestartCandidate(m, t.TempDir(), "second", JobStatusFailed)
		queue, release := holdSaveQueue(t, m)

		want := errors.New("disk full")
		var saves atomic.Int32
		m.persistStateFile = func(path string, jobs []*Job) error {
			if saves.Add(1) == 2 {
				return want
			}
			return saveJobsState(path, jobs)
		}

		firstDone := goRestart((*JobManager).ResumeJobResult, m, first.ID)
		waitForCondition(t, "the first admission's save to queue", func() bool { return queue.waiting() == 1 })
		secondDone := goRestart((*JobManager).RetryJobResult, m, second.ID)
		waitForCondition(t, "the second admission's save to queue", func() bool { return queue.waiting() == 2 })

		release()
		if err := <-firstDone; err != nil {
			t.Fatalf("first admission: %v", err)
		}
		if err := <-secondDone; !errors.Is(err, want) {
			t.Fatalf("second admission = %v, want %v", err, want)
		}

		loaded, err := loadJobsState(m.statePath)
		if err != nil {
			t.Fatal(err)
		}
		var restored *Job
		for _, j := range loaded {
			if j.ID == second.ID {
				restored = j
			}
		}
		if restored == nil {
			t.Fatal("the second job vanished from the state file")
		}
		if restored.Progress.DownloadedBytes != 17 || len(restored.Files) != 1 {
			t.Fatalf("another job's save persisted the rejected admission: %#v", restored)
		}
	})
}

// TestCommittedButDismissedCreateIsNotAcknowledged pins the superseded-but-
// committed branch: the admission's write succeeded, but the job was cancelled
// and dismissed before the create returned. It must report an error, never
// (nil, nil), which would hand a nil snapshot to the listeners.
func TestCommittedButDismissedCreateIsNotAcknowledged(t *testing.T) {
	m := newFencedJobManager(t)

	persistEntered := make(chan struct{})
	releasePersist := make(chan struct{})
	release := sync.OnceFunc(func() { close(releasePersist) })
	t.Cleanup(release)
	var once sync.Once
	m.persistStateFile = func(path string, jobs []*Job) error {
		once.Do(func() {
			close(persistEntered)
			<-releasePersist
		})
		return saveJobsState(path, jobs)
	}

	createDone := goCreate(m, DownloadRequest{Repo: "owner/model"})
	<-persistEntered
	supersededCreate(t, m, createDone, release)
}

// TestOverlappingAdmissionsKeepPerTransitionOwnership reproduces the shared
// admission-ownership defect: a resume admission is blocked in its save while
// the job is cancelled and retried. Each admission must resolve only its own
// transition, so a successful first write can never dispatch the second
// admission's tentative state and a failed first write can never roll it back.
func TestOverlappingAdmissionsKeepPerTransitionOwnership(t *testing.T) {
	want := errors.New("disk full")
	for _, tc := range []struct {
		name      string
		firstErr  error
		secondErr error
		wantStart bool
	}{
		{"first write succeeds", nil, want, false},
		{"first write fails", want, nil, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m, root, started, _ := newBlockingJobManager(t)
			job := addRestartCandidate(m, root, "overlap", JobStatusPaused)
			unfence(m)
			queue := installSaveQueue(m)
			updates := make(chan *Job, 32)
			m.listenerMu.Lock()
			m.listeners = append(m.listeners, updates)
			m.listenerMu.Unlock()

			firstSaveEntered := make(chan struct{})
			releaseFirstSave := make(chan struct{})
			releaseFirst := sync.OnceFunc(func() { close(releaseFirstSave) })
			t.Cleanup(releaseFirst)
			resumeFinished := make(chan struct{})
			finishResume := sync.OnceFunc(func() { close(resumeFinished) })
			t.Cleanup(finishResume)
			var saves atomic.Int32
			m.persistStateFile = func(string, []*Job) error {
				switch saves.Add(1) {
				case 1:
					close(firstSaveEntered)
					<-releaseFirstSave
					return tc.firstErr
				case 2:
					// The cancellation's save: hold it until the resume
					// admission resolved, so the retry's save lands last.
					<-resumeFinished
					return nil
				default:
					return tc.secondErr
				}
			}
			t.Cleanup(func() { m.persistStateFile = saveJobsState })

			resumeDone := goRestart((*JobManager).ResumeJobResult, m, job.ID)
			<-firstSaveEntered

			cancelDone := make(chan bool, 1)
			go func() { cancelDone <- m.CancelJob(job.ID) }()
			waitStatus(t, m, job.ID, JobStatusCancelled)
			waitForCondition(t, "the cancellation's save to queue", func() bool { return queue.waiting() == 1 })

			retryDone := make(chan struct {
				ok  bool
				err error
			}, 1)
			go func() {
				ok, err := m.RetryJobResult(job.ID)
				retryDone <- struct {
					ok  bool
					err error
				}{ok, err}
			}()
			waitForCondition(t, "the retry's save to queue", func() bool { return queue.waiting() == 2 })

			releaseFirst()
			resumeErr := <-resumeDone
			if tc.firstErr == nil {
				if resumeErr != nil {
					t.Fatalf("resume = %v, want success", resumeErr)
				}
				// CancelJob announces the cancellation before its save
				// queues; the superseded resume admission settles next.
				// Its update must describe durable state, never the retry's
				// tentative reset.
				if got := nextJobUpdate(t, updates); got.Status != JobStatusCancelled {
					t.Fatalf("first update = %s, want the cancellation", got.Status)
				}
				// The retry's tentative state is queued with its progress
				// reset; the durable view still carries the cancellation and
				// the recorded byte count.
				got := nextJobUpdate(t, updates)
				if got.Status != JobStatusCancelled || got.Progress.DownloadedBytes != 17 {
					t.Fatalf("superseded resume advertised a non-durable state: %#v", got)
				}
			} else if !errors.Is(resumeErr, tc.firstErr) {
				t.Fatalf("resume = %v, want %v", resumeErr, tc.firstErr)
			}
			finishResume()
			if !<-cancelDone {
				t.Fatal("cancel did not accept the queued job")
			}
			retry := <-retryDone
			if tc.secondErr == nil {
				if !retry.ok || retry.err != nil {
					t.Fatalf("retry = (%v, %v), want success", retry.ok, retry.err)
				}
			} else if retry.ok || !errors.Is(retry.err, tc.secondErr) {
				t.Fatalf("retry = (%v, %v), want (false, %v)", retry.ok, retry.err, tc.secondErr)
			}

			got, ok := m.GetJob(job.ID)
			if !ok {
				t.Fatal("job disappeared after the overlapping admissions")
			}
			if tc.wantStart {
				if !got.starting && got.Status != JobStatusRunning {
					t.Fatalf("the durable retry was not dispatched: %#v", got)
				}
				select {
				case <-started:
				case <-time.After(5 * time.Second):
					t.Fatal("the durable retry never transferred")
				}
				return
			}
			if got.starting || got.Status == JobStatusRunning {
				t.Fatalf("overlapping admission dispatched a transfer it did not persist: %#v", got)
			}
			if got.Status != JobStatusCancelled {
				t.Fatalf("job status = %s, want %s", got.Status, JobStatusCancelled)
			}
			select {
			case <-started:
				t.Fatal("a transfer started for an admission that was not durable")
			default:
			}
		})
	}

	// CreateJob returns its snapshot to the API (202), so the same ownership
	// rule must hold on the direct-return path, not only on the notification
	// path exercised above: the answer describes exactly the state its own
	// write committed, never a newer transition that has not been written.
	t.Run("create returns its own durable state", func(t *testing.T) {
		m := newFencedJobManager(t)
		queue := installSaveQueue(m)

		firstSaveEntered := make(chan struct{})
		releaseFirstSave := make(chan struct{})
		releaseFirst := sync.OnceFunc(func() { close(releaseFirstSave) })
		t.Cleanup(releaseFirst)
		settled := make(chan struct{})
		releaseSettled := sync.OnceFunc(func() { close(settled) })
		t.Cleanup(releaseSettled)

		var written []*Job
		var saves atomic.Int32
		m.persistStateFile = func(path string, jobs []*Job) error {
			if saves.Add(1) == 1 {
				written = jobs
				close(firstSaveEntered)
				<-releaseFirstSave
			} else {
				// Hold the cancellation and the retry until create has
				// settled, so the retry stays tentative while it does.
				<-settled
			}
			return saveJobsState(path, jobs)
		}
		t.Cleanup(func() { m.persistStateFile = saveJobsState })

		createDone := goCreate(m, DownloadRequest{Repo: "owner/model"})
		select {
		case <-firstSaveEntered:
		case <-time.After(5 * time.Second):
			t.Fatal("create did not reach its admission write")
		}
		id := onlyJobID(t, m)

		cancelDone := make(chan bool, 1)
		go func() { cancelDone <- m.CancelJob(id) }()
		waitStatus(t, m, id, JobStatusCancelled)
		waitForCondition(t, "the cancellation's save to queue", func() bool { return queue.waiting() == 1 })

		retryDone := goRestart((*JobManager).RetryJobResult, m, id)
		waitForCondition(t, "the retry's save to queue", func() bool { return queue.waiting() == 2 })

		releaseFirst()
		created := <-createDone
		releaseSettled()

		if created.err != nil {
			t.Fatalf("CreateJob: %v", created.err)
		}
		if created.job == nil || created.existing {
			t.Fatalf("CreateJob = (%v, existing=%v), want a new job", created.job, created.existing)
		}
		// The cancellation is visible in memory but its save is still queued:
		// acknowledging it would report a state that was never written. The
		// answer is the snapshot the create's own write committed.
		if len(written) != 1 || written[0].Status != JobStatusQueued {
			t.Fatalf("committed snapshot = %#v, want the queued create", written)
		}
		if !reflect.DeepEqual(created.job, written[0]) {
			t.Fatalf("CreateJob acknowledged %#v, want the committed snapshot %#v", created.job, written[0])
		}

		if !<-cancelDone {
			t.Fatal("cancel did not accept the queued job")
		}
		if err := <-retryDone; err != nil {
			t.Fatalf("retry: %v", err)
		}
	})
}

// TestDuplicateCreateWaitsForAdmissionOutcome proves a duplicate POST cannot
// acknowledge a job whose admission may still fail: it waits for the outcome
// and, when the first write is rejected, admits a fresh job instead of
// reporting the rolled-back one.
func TestDuplicateCreateWaitsForAdmissionOutcome(t *testing.T) {
	m := newFencedJobManager(t)

	want := errors.New("disk full")
	saveEntered := make(chan string, 1)
	releaseSave := make(chan struct{})
	release := sync.OnceFunc(func() { close(releaseSave) })
	t.Cleanup(release)
	var saves atomic.Int32
	m.persistStateFile = func(path string, jobs []*Job) error {
		if saves.Add(1) == 1 {
			saveEntered <- jobs[0].ID
			<-releaseSave
			return want
		}
		return saveJobsState(path, jobs)
	}

	firstDone := goCreate(m, DownloadRequest{Repo: "owner/model"})
	firstID := <-saveEntered
	duplicateDone := goCreate(m, DownloadRequest{Repo: "owner/model"})

	// The admission is unresolved, so the duplicate must not answer yet; a
	// bounded wait distinguishes "waiting on the admission" from "returned the
	// unpersisted job".
	select {
	case duplicate := <-duplicateDone:
		t.Fatalf("duplicate create acknowledged the unpersisted admission: %+v", duplicate)
	case <-time.After(200 * time.Millisecond):
	}

	release()
	if res := <-firstDone; !errors.Is(res.err, want) {
		t.Fatalf("first create = %v, want %v", res.err, want)
	}
	duplicate := <-duplicateDone
	if duplicate.err != nil || duplicate.existing || duplicate.job == nil {
		t.Fatalf("duplicate create = (%v, %v, %v), want a fresh admitted job", duplicate.job, duplicate.existing, duplicate.err)
	}
	if duplicate.job.ID == firstID {
		t.Fatalf("duplicate acknowledged the unpersisted job %s", firstID)
	}
	if _, ok := m.GetJob(firstID); ok {
		t.Fatalf("first admission was not rolled back: %s", firstID)
	}
	if got, ok := m.GetJob(duplicate.job.ID); !ok || got.Status != JobStatusQueued || got.admission != nil {
		t.Fatalf("duplicate job = %#v, %v; want an admitted queued job", got, ok)
	}
}

// TestFailedAdmissionKeepsQueueLive proves a rejected admission does not park
// the FIFO queue: the next durable queued job starts once the head rolls back.
func TestFailedAdmissionKeepsQueueLive(t *testing.T) {
	m, root, started, _ := newBlockingJobManager(t)
	head := addRestartCandidate(m, root, "head", JobStatusPaused)
	addRestartCandidate(m, root, "younger", JobStatusQueued)
	unfence(m)

	want := errors.New("disk full")
	saveEntered := make(chan struct{})
	releaseSave := make(chan struct{})
	release := sync.OnceFunc(func() { close(releaseSave) })
	t.Cleanup(release)
	var once sync.Once
	m.persistStateFile = func(string, []*Job) error {
		once.Do(func() {
			close(saveEntered)
			<-releaseSave
		})
		return want
	}
	t.Cleanup(func() { m.persistStateFile = saveJobsState })

	done := goRestart((*JobManager).ResumeJobResult, m, head.ID)
	<-saveEntered
	release()
	if err := <-done; !errors.Is(err, want) {
		t.Fatalf("resume = %v, want %v", err, want)
	}

	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("a younger durable job was never dispatched after the admission rollback")
	}
	if got, _ := m.GetJob(head.ID); got.Status != JobStatusPaused {
		t.Fatalf("failed admission left the head %#v, want paused", got)
	}
}

// TestUnreadableJobsStateIsPreserved proves an existing but unreadable state
// entry is distinguished from an absent one: later saves and shutdown refuse
// to replace it with an empty baseline, whether it is a malformed file or a
// directory entry that cannot be resolved.
func TestUnreadableJobsStateIsPreserved(t *testing.T) {
	for _, tc := range []struct {
		name  string
		setup func(*testing.T) (path string, preserved func())
	}{
		{"malformed file", func(t *testing.T) (string, func()) {
			path := filepath.Join(t.TempDir(), "jobs_state.json")
			original := []byte(`{"jobs":[{"id":"kept","repo":"owner/model","status":"paused"`)
			if err := os.WriteFile(path, original, 0o600); err != nil {
				t.Fatal(err)
			}
			return path, func() {
				got, err := os.ReadFile(path)
				if err != nil {
					t.Fatal(err)
				}
				if !bytes.Equal(got, original) {
					t.Fatalf("unreadable state was overwritten:\n got %q\nwant %q", got, original)
				}
			}
		}},
		{"dangling symlink", func(t *testing.T) (string, func()) {
			root := t.TempDir()
			path := filepath.Join(root, "jobs_state.json")
			symlinkOrSkip(t, filepath.Join(root, "unavailable", "jobs.json"), path)
			return path, func() {
				info, err := os.Lstat(path)
				if err != nil {
					t.Fatalf("state entry was removed: %v", err)
				}
				if info.Mode()&os.ModeSymlink == 0 {
					t.Fatal("unreadable state entry was replaced by a writable baseline")
				}
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			statePath, checkPreserved := tc.setup(t)
			m := newJobManagerWithStatePath(Config{CacheDir: t.TempDir()}, nil, statePath)
			registerTestJobManagerCleanup(t, m)
			m.LoadState()
			if jobs := m.ListJobs(); len(jobs) != 0 {
				t.Fatalf("unreadable state produced jobs: %#v", jobs)
			}

			if _, _, err := m.CreateJob(DownloadRequest{Repo: "owner/new"}); !errors.Is(err, errJobsStateUnreadable) {
				t.Fatalf("CreateJob over unreadable state = %v, want %v", err, errJobsStateUnreadable)
			}

			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			if err := m.Close(ctx); !errors.Is(err, errJobsStateUnreadable) {
				t.Fatalf("Close over unreadable state = %v, want %v", err, errJobsStateUnreadable)
			}
			checkPreserved()
		})
	}
}

// supersededCreate cancels and dismisses a create that is still waiting for
// its admission write, then releases that write. It asserts the superseded
// acknowledgment contract shared by the committed and uncommitted outcomes.
func supersededCreate(t *testing.T, m *JobManager, createDone <-chan createResult, release func()) {
	t.Helper()
	waitForCondition(t, "the tentative create", func() bool {
		m.mu.RLock()
		defer m.mu.RUnlock()
		return len(m.jobs) == 1
	})
	id := onlyJobID(t, m)

	cancelDone := make(chan bool, 1)
	go func() { cancelDone <- m.CancelJob(id) }()
	waitStatus(t, m, id, JobStatusCancelled)
	if result, _ := m.DismissJobResult(id); result != DismissJobOK {
		t.Fatalf("dismiss of the cancelled job = %v, want OK", result)
	}
	release()

	created := <-createDone
	if !errors.Is(created.err, errJobAdmissionSuperseded) {
		t.Fatalf("create error = %v, want %v", created.err, errJobAdmissionSuperseded)
	}
	if created.job != nil || created.existing {
		t.Fatalf("superseded create returned (%#v, existing=%v), want no job", created.job, created.existing)
	}
	if !<-cancelDone {
		t.Fatal("cancel did not accept the tentative job")
	}
	if _, ok := m.GetJob(id); ok {
		t.Fatal("dismissed job is still registered")
	}
}

type unsyncedRenameOps struct{ stateFileOps }

func (ops unsyncedRenameOps) rename(oldpath, newpath string) error {
	if err := ops.stateFileOps.rename(oldpath, newpath); err != nil {
		return err
	}
	return errStateReplaceUnsynced
}

// TestStateReplaceUnconfirmedDurabilityDoesNotRollBack proves a parent-directory
// sync failure after the rename is not reported as a failed replacement: the
// file is already the new one, so callers must not roll memory back.
func TestStateReplaceUnconfirmedDurabilityDoesNotRollBack(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "jobs.json")
	if err := os.WriteFile(path, []byte("old"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := replaceJobsStateFile(path, []byte("new"), unsyncedRenameOps{defaultStateFileOps{}}); err != nil {
		t.Fatalf("replace = %v, want success after the rename", err)
	}
	got, err := os.ReadFile(path)
	if err != nil || string(got) != "new" {
		t.Fatalf("replacement content = %q, %v; want new", got, err)
	}
	assertNoStateTemps(t, dir)
}
