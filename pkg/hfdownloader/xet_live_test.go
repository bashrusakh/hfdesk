// Copyright 2026
// SPDX-License-Identifier: Apache-2.0

//go:build xet_live

// Opt-in live end-to-end Xet test against the public Hub.
//
// The deterministic suite never runs it: the xet_live build tag excludes it,
// and it skips unless HF_XET_HELPER names a built native helper. Public
// unauthenticated traffic only: one small pinned file, bounded retries.
//
//	cargo build --release --locked --offline   # in cmd/hfdesk-xet
//	HF_XET_HELPER=$PWD/cmd/hfdesk-xet/target/release/hfdesk-xet \
//	  go test -tags xet_live -run TestDownloadXetLivePublicFile ./pkg/hfdownloader -count=1 -v
//
// Prerequisite: a direct connection. The helper is never started under an
// active proxy policy (see xet_proxy.go), so HTTP_PROXY, HTTPS_PROXY and
// ALL_PROXY must be unset (any case); the tests fail fast with that message
// instead of losing the helper later.

package hfdownloader

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"
	"testing/fstest"
	"time"
)

const (
	// The one small public Xet file this live test requests. The revision is a
	// pinned commit, so the tree, the resolve metadata and the payload all
	// describe the same immutable object.
	liveXetRepo   = "hf-internal-testing/tiny-random-bert"
	liveXetCommit = "f171d7baecaf37b5da5a3616d8833b9969753535"
	liveXetFile   = "onnx/model.onnx"

	// Pinned identities of that file from its resolve metadata: the linked
	// (reconstructed) size and the Xet file identity. The LFS SHA-256 is NOT
	// hardcoded: it is derived from the Hub tree at runtime.
	liveXetLinkedSize = 449599
	liveXetFileID     = "4ab6d9563551c5b72b2cb7a6829be6592ef34c0f1f6f8aa1f03863b5901c34ea"
)

// liveXetHelperPath returns the real helper named by HF_XET_HELPER, or skips.
func liveXetHelperPath(t *testing.T) string {
	t.Helper()
	helper := strings.TrimSpace(os.Getenv("HF_XET_HELPER"))
	if helper == "" {
		t.Skip("set HF_XET_HELPER to a built hfdesk-xet helper to run the live Xet test")
	}
	abs, err := filepath.Abs(helper)
	if err != nil {
		t.Fatalf("resolve HF_XET_HELPER %q: %v", helper, err)
	}
	resolved, err := filepath.EvalSymlinks(abs)
	if err != nil {
		t.Fatalf("HF_XET_HELPER %s: %v", abs, err)
	}
	fi, err := os.Stat(resolved)
	if err != nil {
		t.Fatalf("HF_XET_HELPER %s: %v", resolved, err)
	}
	if !fi.Mode().IsRegular() {
		t.Fatalf("HF_XET_HELPER %s is not a regular file", resolved)
	}
	if runtime.GOOS != "windows" && fi.Mode().Perm()&0o111 == 0 {
		t.Fatalf("HF_XET_HELPER %s is not executable", resolved)
	}
	return resolved
}

// liveXetDirectProxy is the proxy policy every live Xet test pins: the helper
// is never started under an active proxy policy (see xet_proxy.go), so an
// inherited HTTP_PROXY, HTTPS_PROXY or ALL_PROXY would only surface later as a
// confusing "helper was not resolved" failure. It fails fast with the
// actionable prerequisite instead, and returns the explicit direct policy for
// the Go side so one test never uses two different network paths.
func liveXetDirectProxy(t *testing.T) *ProxyConfig {
	t.Helper()
	if limitation := xetHelperProxyLimitation(nil, os.Environ()); limitation != "" {
		t.Fatalf("live Xet tests need a direct connection: %s; unset HTTP_PROXY, HTTPS_PROXY and ALL_PROXY (any case) for this run", limitation)
	}
	return &ProxyConfig{NoEnvProxy: true}
}

// installLiveHelper places the real helper under its installed file name in
// dir, so the existing installed-helper seam discovers exactly that binary.
//
// The embedded payload seam is emptied first: otherwise a build that carries a
// release helper would launch the embedded copy instead of the helper named by
// HF_XET_HELPER (selection never uses the adjacent file when a payload exists),
// and the live test would silently exercise a different binary than the one it
// was pointed at. The selection is asserted by path and, when the helper could
// be linked, by file identity; a copied helper is a different file, so its
// content is compared instead.
func installLiveHelper(t *testing.T, dir, helper string) {
	t.Helper()
	link := filepath.Join(dir, xetHelperExecutableName())
	linked := true
	if err := os.Symlink(helper, link); err != nil {
		linked = false
		// Platforms without symlink support copy the helper instead.
		in, err := os.Open(helper)
		if err != nil {
			t.Fatalf("open HF_XET_HELPER: %v", err)
		}
		defer in.Close()
		out, err := os.OpenFile(link, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o755)
		if err != nil {
			t.Fatalf("create the installed helper: %v", err)
		}
		if _, err := io.Copy(out, in); err != nil {
			_ = out.Close()
			t.Fatalf("copy the installed helper: %v", err)
		}
		if err := out.Close(); err != nil {
			t.Fatalf("close the installed helper: %v", err)
		}
	}

	previous := xetEmbeddedHelperFS
	xetEmbeddedHelperFS = fstest.MapFS{}
	t.Cleanup(func() { xetEmbeddedHelperFS = previous })

	selected := selectXetHelperExecutable(dir)
	want := filepath.Join(dir, xetHelperExecutableName())
	if selected != want {
		t.Fatalf("helper selection = %q, want the installed helper at %q", selected, want)
	}
	if !linked {
		installed, err := os.ReadFile(selected)
		if err != nil {
			t.Fatalf("read the installed helper: %v", err)
		}
		reference, err := os.ReadFile(helper)
		if err != nil {
			t.Fatalf("read HF_XET_HELPER: %v", err)
		}
		if sha256.Sum256(installed) != sha256.Sum256(reference) {
			t.Fatalf("the installed helper copy differs from HF_XET_HELPER %q", helper)
		}
		return
	}
	selectedInfo, err := os.Stat(selected)
	if err != nil {
		t.Fatalf("stat the selected helper: %v", err)
	}
	helperInfo, err := os.Stat(helper)
	if err != nil {
		t.Fatalf("stat HF_XET_HELPER: %v", err)
	}
	if !os.SameFile(selectedInfo, helperInfo) {
		t.Fatalf("the selected helper is not HF_XET_HELPER %q", helper)
	}
}

// liveHelperMarkerEnv is inherited by every helper process a live test starts.
// The marker names one run, so the reap check follows a copied helper that an
// executable-path match would miss and never attributes another run's helper.
const liveHelperMarkerEnv = "HFDESK_XET_LIVE_HELPER_MARKER"

const (
	// liveHelperPollInterval bounds how soon a started helper is observed.
	// The scan reads /proc, so it is coarser than the record poll.
	liveHelperPollInterval = 25 * time.Millisecond
	// liveHelperReapWait bounds the proof that an observed helper was reaped.
	liveHelperReapWait = 10 * time.Second
)

// newLiveHelperMarker returns a marker value unique to one run.
func newLiveHelperMarker(t *testing.T) string {
	t.Helper()
	return fmt.Sprintf("%s-%d-%d", t.Name(), os.Getpid(), time.Now().UnixNano())
}

// liveHelperProcess identifies one helper process by PID and /proc start time,
// so a reused PID is never mistaken for the original process.
type liveHelperProcess struct {
	pid   int
	start uint64
}

// procStartTime reads field 22 (starttime) of /proc/<pid>/stat.
func procStartTime(pid int) (uint64, bool) {
	raw, err := os.ReadFile(filepath.Join("/proc", strconv.Itoa(pid), "stat"))
	if err != nil {
		return 0, false
	}
	// The comm field may contain spaces and parentheses; fields resume after
	// the last ')' with field 3 (state).
	end := bytes.LastIndexByte(raw, ')')
	if end < 0 {
		return 0, false
	}
	fields := strings.Fields(string(raw[end+1:]))
	if len(fields) < 20 {
		return 0, false
	}
	start, err := strconv.ParseUint(fields[19], 10, 64)
	if err != nil {
		return 0, false
	}
	return start, true
}

// markedHelperProcesses returns the identities of live processes that
// inherited marker. observable is false where /proc cannot be inspected
// (non-Linux). The scanning test process carries the marker itself and is
// excluded; an entry that vanished or cannot be read is not this run's helper.
func markedHelperProcesses(marker string) (procs []liveHelperProcess, observable bool) {
	if runtime.GOOS != "linux" {
		return nil, false
	}
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return nil, false
	}
	want := []byte(liveHelperMarkerEnv + "=" + marker)
	self := os.Getpid()
	for _, entry := range entries {
		pid, err := strconv.Atoi(entry.Name())
		if err != nil || pid == self {
			continue
		}
		environ, err := os.ReadFile(filepath.Join("/proc", entry.Name(), "environ"))
		if err != nil {
			continue
		}
		marked := false
		for _, kv := range bytes.Split(environ, []byte{0}) {
			if bytes.Equal(kv, want) {
				marked = true
				break
			}
		}
		if !marked {
			continue
		}
		if start, ok := procStartTime(pid); ok {
			procs = append(procs, liveHelperProcess{pid: pid, start: start})
		}
	}
	return procs, true
}

// liveHelperTracker polls for this run's helper while it runs. Recording the
// identity during the run is what lets the post-run check prove that process
// was reaped, not merely that no process matches a path afterwards.
type liveHelperTracker struct {
	marker string
	stop   chan struct{}
	done   chan struct{}

	// stopOnce makes the stop-and-join idempotent: assertReaped and the
	// registered cleanup may both run.
	stopOnce sync.Once

	mu         sync.Mutex
	seen       map[liveHelperProcess]bool
	observable bool
}

// startLiveHelperTracker begins observing the helper processes of one run. The
// caller must call assertReaped after that run's Download returns; a test that
// fails before it does still stops and joins the observer through its cleanup.
func startLiveHelperTracker(t *testing.T, marker string) *liveHelperTracker {
	t.Helper()
	tr := &liveHelperTracker{
		marker: marker,
		stop:   make(chan struct{}),
		done:   make(chan struct{}),
		seen:   make(map[liveHelperProcess]bool),
	}
	go func() {
		defer close(tr.done)
		tick := time.NewTicker(liveHelperPollInterval)
		defer tick.Stop()
		for {
			tr.scan()
			select {
			case <-tr.stop:
				return
			case <-tick.C:
			}
		}
	}()
	t.Cleanup(tr.stopTracking)
	return tr
}

// stopTracking stops the observer and waits for its goroutine and ticker to
// exit. It is idempotent so the success-path assertion and the cleanup can both
// call it.
func (tr *liveHelperTracker) stopTracking() {
	tr.stopOnce.Do(func() {
		close(tr.stop)
		<-tr.done
	})
}

func (tr *liveHelperTracker) scan() {
	procs, observable := markedHelperProcesses(tr.marker)
	tr.mu.Lock()
	defer tr.mu.Unlock()
	tr.observable = tr.observable || observable
	for _, p := range procs {
		tr.seen[p] = true
	}
}

// helperProcessDone returns the run's process-completion signal: the wait
// goroutine closes it once the helper exited and was reaped. nil means no
// helper process is reachable, so the /proc poll stays as the fallback.
func helperProcessDone(tr *xetTransport) <-chan struct{} {
	if tr == nil {
		return nil
	}
	client, ok := tr.driver.(*xetHelperClient)
	if !ok {
		return nil
	}
	client.mu.Lock()
	defer client.mu.Unlock()
	if client.proc == nil {
		return nil
	}
	return client.proc.waitDone
}

// assertReaped stops the tracker and verifies the run's helper exited and was
// reaped. processDone is the run's process-completion signal: when it is
// reachable the helper's own reaping is checked immediately - a regression that
// reaps late fails instead of passing a poll. The bounded /proc poll is kept
// only as the explicit fallback when no process signal is reachable, and an
// unobservable run is reported as unavailable instead of asserting a weaker
// path match.
func (tr *liveHelperTracker) assertReaped(t *testing.T, processDone <-chan struct{}) {
	t.Helper()
	tr.stopTracking()
	tr.mu.Lock()
	observable := tr.observable
	seen := make([]liveHelperProcess, 0, len(tr.seen))
	for p := range tr.seen {
		seen = append(seen, p)
	}
	tr.mu.Unlock()
	if processDone != nil {
		select {
		case <-processDone:
			return
		default:
			t.Fatalf("helper process was not reaped when Download returned")
		}
	}
	// No process-completion signal was reachable: poll the observed /proc
	// identities, explicitly as the fallback path.
	if !observable {
		t.Logf("helper reap check unavailable on %s: /proc cannot be inspected", runtime.GOOS)
		return
	}
	if len(seen) == 0 {
		t.Logf("helper reap check unavailable: no helper process was observed during the run")
		return
	}
	deadline := time.Now().Add(liveHelperReapWait)
	for _, p := range seen {
		for {
			start, alive := procStartTime(p.pid)
			if !alive || start != p.start {
				break // exited and reaped, or the PID now belongs to another process
			}
			if time.Now().After(deadline) {
				t.Fatalf("helper process %d (starttime %d) survived Download: not reaped", p.pid, p.start)
			}
			time.Sleep(liveHelperPollInterval)
		}
	}
}

// assertLiveFile proves one reachable path carries exactly the expected bytes.
func assertLiveFile(t *testing.T, what, path string, size int64, sha string) {
	t.Helper()
	fi, err := os.Stat(path) // follows the snapshot/friendly link
	if err != nil {
		t.Fatalf("%s %s is not reachable: %v", what, path, err)
	}
	if !fi.Mode().IsRegular() {
		t.Fatalf("%s %s is not a regular file: mode %s", what, path, fi.Mode())
	}
	if fi.Size() != size {
		t.Fatalf("%s %s size = %d, want %d", what, path, fi.Size(), size)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s %s: %v", what, path, err)
	}
	sum := sha256.Sum256(data)
	if got := hex.EncodeToString(sum[:]); got != sha {
		t.Fatalf("%s %s sha256 = %s, want %s", what, path, got, sha)
	}
}

// TestDownloadXetLivePublicFile runs the real chain end to end: the installed
// native helper, the Go control protocol and checkpoint engine, the Hub's Xet
// metadata/auth route, and the cache publication with its links. It is opt-in
// through the xet_live build tag and HF_XET_HELPER.
func TestDownloadXetLivePublicFile(t *testing.T) {
	helper := liveXetHelperPath(t)
	if testing.Short() {
		t.Skip("live Xet test is skipped in short mode")
	}
	proxy := liveXetDirectProxy(t)

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()

	job := Job{
		Repo:        liveXetRepo,
		Revision:    liveXetCommit,
		StrictFiles: true,
		Filters:     []string{liveXetFile},
	}

	// Derive the expected LFS size and SHA-256 from the Hub tree at runtime;
	// only the pinned Xet metadata identities are checked against constants.
	plan, err := PlanRepo(ctx, job, Settings{Proxy: proxy})
	if err != nil {
		t.Fatalf("plan %s@%s: %v", liveXetRepo, liveXetCommit, err)
	}
	if plan.Commit != liveXetCommit || !plan.CommitPinned {
		t.Fatalf("plan identity = %q pinned=%v, want the pinned commit %q", plan.Commit, plan.CommitPinned, liveXetCommit)
	}
	if len(plan.Items) != 1 || plan.Items[0].RelativePath != liveXetFile {
		t.Fatalf("plan items = %+v, want exactly %q", plan.Items, liveXetFile)
	}
	item := plan.Items[0]
	if !item.LFS || !canonicalSHA256(item.SHA256) {
		t.Fatalf("planned item is not an LFS file with a canonical SHA-256: lfs=%v sha256=%q", item.LFS, item.SHA256)
	}
	if item.Size != liveXetLinkedSize {
		t.Fatalf("Hub tree size = %d, want the pinned X-Linked-Size %d", item.Size, liveXetLinkedSize)
	}
	t.Logf("Hub tree: %s size=%d lfs_sha256=%s", liveXetFile, item.Size, item.SHA256)

	// The file must really be Xet-backed, or Download would keep the HTTP
	// transfer and this test would pass without exercising the Xet chain.
	httpc, err := BuildHTTPClient(proxy)
	if err != nil {
		t.Fatalf("build the live HTTP client: %v", err)
	}
	desc, err := discoverXetFileDescriptor(ctx, httpc, "", item.URL, plan.Commit, item.Size)
	if err != nil {
		t.Fatalf("discover the Xet descriptor of %s: %v", liveXetFile, err)
	}
	if desc == nil {
		t.Fatalf("the pinned file carries no usable Xet descriptor; Download would use HTTP")
	}
	if desc.fileID != liveXetFileID || desc.size != liveXetLinkedSize {
		t.Fatalf("Xet descriptor = %+v, want the pinned file identity %s and size %d", desc, liveXetFileID, liveXetLinkedSize)
	}
	t.Logf("Xet metadata: file_id=%s linked_size=%d auth_route=%s", desc.fileID, desc.size, desc.authRoute)

	helperDir := t.TempDir()
	installLiveHelper(t, helperDir, helper)

	cacheDir := t.TempDir()
	cfg := Settings{
		CacheDir:           cacheDir,
		Proxy:              proxy,
		Concurrency:        2,
		MaxActiveDownloads: 1,
		Verify:             "sha256",
		Retries:            2,
		BackoffInitial:     "1s",
		BackoffMax:         "10s",
		StallTimeout:       "60s",
	}

	rawLog := installRawLogger(t)
	var mu sync.Mutex
	var events []ProgressEvent
	progress := func(ev ProgressEvent) {
		mu.Lock()
		events = append(events, ev)
		mu.Unlock()
		if ev.Event != "file_progress" {
			t.Logf("event: %s path=%q message=%q", ev.Event, ev.Path, ev.Message)
		}
	}

	marker := newLiveHelperMarker(t)
	t.Setenv(liveHelperMarkerEnv, marker)
	tracker := startLiveHelperTracker(t, marker)

	// The transport is built here, from the same selection Download would use,
	// so this test owns the run's helper process and can check its
	// process-completion signal the moment Download returns.
	tr := newInstalledXetTransport(ctx, helperDir, proxy)
	if tr == nil {
		t.Fatal("the installed helper was not resolved")
	}
	cfg.xet = tr

	if err := Download(ctx, job, cfg, progress); err != nil {
		t.Fatalf("live Xet Download: %v (log: %s)", err, rawLog.String())
	}

	// The per-run owner must have shut the helper down and reaped it before
	// Download returned. Checked first, before any other assertion: a late reap
	// must fail here, not pass a later poll.
	tracker.assertReaped(t, helperProcessDone(tr))

	mu.Lock()
	got := append([]ProgressEvent(nil), events...)
	mu.Unlock()

	// The real helper must have started, and the Xet transfer path - not just
	// the handshake - must have run before the HTTP fallback could take over.
	if !strings.Contains(rawLog.String(), "xet helper ready") {
		t.Fatalf("the real helper never completed its handshake: %s", rawLog.String())
	}
	xetRan := false
	for _, ev := range got {
		if ev.Event == "file_preparing" && strings.Contains(ev.Message, "Xet") {
			xetRan = true
		}
		if ev.Event == "file_done" && strings.HasPrefix(ev.Message, "skip") {
			t.Fatalf("the live file was skipped instead of transferred: %+v", ev)
		}
	}
	if !xetRan {
		t.Fatalf("the Xet transfer path never ran (a helper handshake alone is not proof): %+v", got)
	}

	hfCache := NewHFCache(cacheDir)
	repoDir, err := hfCache.Repo(liveXetRepo, RepoTypeModel)
	if err != nil {
		t.Fatalf("open the live cache repository: %v", err)
	}

	blob := repoDir.BlobPath(item.SHA256)
	assertLiveFile(t, "cache blob", blob, item.Size, item.SHA256)

	snap, err := repoDir.SnapshotPath(liveXetCommit, liveXetFile)
	if err != nil {
		t.Fatalf("resolve the snapshot entry: %v", err)
	}
	assertLiveFile(t, "snapshot entry", snap, item.Size, item.SHA256)

	friendly := filepath.Join(repoDir.FriendlyPath(), filepath.FromSlash(liveXetFile))
	assertLiveFile(t, "friendly entry", friendly, item.Size, item.SHA256)

	// A successful transfer removes its typed staging pair; anything left in
	// blobs/ with a staging shape is residue the next run would have to
	// reconcile.
	for _, p := range []string{repoDir.IncompletePath(item.SHA256), repoDir.IncompletePath(item.SHA256) + ".meta"} {
		if _, err := os.Lstat(p); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("Xet staging residue %s survived, stat err = %v", p, err)
		}
	}
	entries, err := os.ReadDir(repoDir.BlobsDir())
	if err != nil {
		t.Fatalf("list the live cache blobs: %v", err)
	}
	for _, entry := range entries {
		name := entry.Name()
		if strings.Contains(name, ".incomplete") || strings.HasSuffix(name, ".meta") || strings.HasSuffix(name, ".meta.tmp") {
			t.Errorf("blobs residue after a successful Xet download: %s", name)
		}
	}

	t.Logf("live Xet download verified: %s size=%d sha256=%s", liveXetFile, item.Size, item.SHA256)
}
