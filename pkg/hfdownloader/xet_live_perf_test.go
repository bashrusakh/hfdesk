// Copyright 2026
// SPDX-License-Identifier: Apache-2.0

//go:build xet_live

// Opt-in live HTTP-vs-Xet performance comparison against the public Hub.
//
// The deterministic suite never runs it: the xet_live build tag excludes it,
// and it skips unless HF_XET_HELPER names a built native helper. One small
// pinned public Xet-backed file is downloaded through both transports into a
// fresh scratch HF cache per run - HTTP without any helper, Xet through the
// existing installed-helper seam - and each run records wall time, Go/child
// CPU, max RSS, /proc/self disk I/O, payload throughput, the Xet chunk-cache
// state and the lag from transfer completion to snapshot-link reachability.
// Public unauthenticated traffic only; the run count is fixed and bounded.
//
//	cargo build --release --locked --offline   # in cmd/hfdesk-xet
//	HF_XET_HELPER=$PWD/cmd/hfdesk-xet/target/release/hfdesk-xet \
//	  go test -tags xet_live -run TestDownloadTransportPerfLive ./pkg/hfdownloader -count=1 -v -timeout 30m
//
// Prerequisite: a direct connection. HTTP_PROXY, HTTPS_PROXY and ALL_PROXY
// must be unset (any case): the helper is never started under an active proxy
// policy.
//
// The numbers are single-host evidence, not a benchmark: six transfers of one
// ~8 MiB file cannot separate transport cost from Hub/CDN network variance.

package hfdownloader

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"
)

const (
	// The one small public Xet file both transports request. The revision is
	// a pinned commit, so the tree, resolve metadata and payload describe the
	// same immutable object; the expected size and SHA-256 are derived from
	// the Hub tree at runtime, never hardcoded.
	perfRepo   = "hf-internal-testing/tiny-random-gpt2"
	perfCommit = "71034c5d8bde858ff824298bdedc65515b97d2b9"
	perfFile   = "tf_model.h5"

	// perfPollInterval bounds how precisely snapshot-link reachability is
	// observed. A 5ms stat loop is negligible next to an ~8 MiB transfer.
	perfPollInterval = 5 * time.Millisecond

	// perfConcurrency is the Go-side per-file concurrency for both
	// transports. The helper's internal concurrency is its own.
	perfConcurrency = 2
)

// perfCase is one planned measurement: a transport and, for Xet, the chunk
// cache directory it runs against. "fresh" is a directory used for the first
// time; "reused" is the same directory after an earlier Xet run. Reuse is what
// the test can establish - whether the helper actually retained chunks is
// reported separately from the measured directory (hf-xet 1.8.2 keeps no disk
// chunk cache for downloads, so a reused directory is not proven warm).
type perfCase struct {
	order       int
	transport   string // "HTTP" or "Xet"
	cacheState  string // "fresh", "reused" or "" (HTTP)
	xetCacheDir string
}

func (c perfCase) cacheLabel() string {
	if c.cacheState == "" {
		return "-"
	}
	return c.cacheState
}

// perfRun records the evidence of one Download into one scratch cache.
type perfRun struct {
	perfCase

	wall    time.Duration
	payload int64

	selfCPU  time.Duration
	childCPU time.Duration
	selfRSS  int64 // platform peak-RSS value (KiB on Linux)
	childRSS int64
	rusageOK bool

	ioReadBytes  int64
	ioWriteBytes int64
	ioOK         bool

	startedAt    time.Time
	finalizingAt time.Time
	reachableAt  time.Time

	xetPrepared   bool
	helperReady   bool
	helperVersion string
	hfXetVersion  string

	xetCacheBytes int64
	xetCacheFiles int64
}

// throughput is payload bytes over the whole Download wall time, including
// planning, transfer, proof and publication.
func (r perfRun) throughput() float64 {
	if r.wall <= 0 || r.payload <= 0 {
		return 0
	}
	return float64(r.payload) / r.wall.Seconds()
}

// transferThroughput is payload bytes over the span from the first transfer
// event to transfer completion, excluding post-transfer verification and
// publication. Zero when those events were not observed.
func (r perfRun) transferThroughput() float64 {
	if r.startedAt.IsZero() || r.finalizingAt.IsZero() || !r.finalizingAt.After(r.startedAt) {
		return 0
	}
	return float64(r.payload) / r.finalizingAt.Sub(r.startedAt).Seconds()
}

// publishLag is transfer completion -> snapshot-link reachability, or zero
// when either timestamp is unavailable.
func (r perfRun) publishLag() time.Duration {
	if r.finalizingAt.IsZero() || r.reachableAt.IsZero() {
		return 0
	}
	return r.reachableAt.Sub(r.finalizingAt)
}

// returnLag is snapshot-link reachability -> Download return, i.e. the
// post-link metadata work still inside the call.
func (r perfRun) returnLag() time.Duration {
	if r.reachableAt.IsZero() {
		return 0
	}
	return r.startedAt.Add(r.wall).Sub(r.reachableAt)
}

// rusageSample is one getrusage reading: CPU (user+sys) and the platform peak
// RSS value. Maxrss is a per-process high-water mark, not a per-run delta.
type rusageSample struct {
	cpu    time.Duration
	maxRSS int64
	ok     bool
}

// readProcSelfIO reads the Go process's block-layer I/O counters from
// /proc/self/io. It reports false off Linux and when the file is unreadable.
// The Xet helper is a separate child process, so its cache I/O is not here.
func readProcSelfIO() (readBytes, writeBytes int64, ok bool) {
	if runtime.GOOS != "linux" {
		return 0, 0, false
	}
	data, err := os.ReadFile("/proc/self/io")
	if err != nil {
		return 0, 0, false
	}
	for _, line := range strings.Split(string(data), "\n") {
		fields := strings.Fields(line)
		if len(fields) != 2 {
			continue
		}
		n, err := parsePerfInt(fields[1])
		if err != nil {
			continue
		}
		switch strings.TrimSuffix(fields[0], ":") {
		case "read_bytes":
			readBytes = n
		case "write_bytes":
			writeBytes = n
		}
	}
	return readBytes, writeBytes, true
}

func parsePerfInt(s string) (int64, error) {
	var n int64
	_, err := fmt.Sscan(s, &n)
	return n, err
}

// perfDirStats sums the retained bytes and file count of a cache directory.
func perfDirStats(t *testing.T, dir string) (bytes, files int64) {
	t.Helper()
	err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		bytes += info.Size()
		files++
		return nil
	})
	if err != nil {
		t.Fatalf("measure Xet chunk cache %s: %v", dir, err)
	}
	return bytes, files
}

var (
	perfHelperVersionRE = regexp.MustCompile(`helper_version=([^\s]+)`)
	perfHFXetVersionRE  = regexp.MustCompile(`hf_xet_version=([^\s]+)`)
)

// parseXetHelperVersions extracts the versions the helper announced in its
// handshake log line, so the evidence names the actual helper build behavior.
func parseXetHelperVersions(log string) (helper, hfXet string) {
	if m := perfHelperVersionRE.FindStringSubmatch(log); m != nil {
		helper = strings.Trim(m[1], `"`)
	}
	if m := perfHFXetVersionRE.FindStringSubmatch(log); m != nil {
		hfXet = strings.Trim(m[1], `"`)
	}
	return helper, hfXet
}

// perfFileIdentity returns the SHA-256, size and mtime of a built binary.
func perfFileIdentity(t *testing.T, path string) (sha string, size int64, mod time.Time) {
	t.Helper()
	fi, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat %s: %v", path, err)
	}
	f, err := os.Open(path)
	if err != nil {
		t.Fatalf("open %s: %v", path, err)
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		t.Fatalf("hash %s: %v", path, err)
	}
	return hex.EncodeToString(h.Sum(nil)), fi.Size(), fi.ModTime()
}

// runPerfCase performs one instrumented Download of the planned file.
func runPerfCase(t *testing.T, ctx context.Context, plan *Plan, item PlanItem, helperDir, emptyDir string, base Settings, c perfCase, rawLog *logCapture) perfRun {
	t.Helper()
	run := perfRun{perfCase: c, payload: item.Size}

	scratch := t.TempDir()
	if c.transport == "Xet" {
		withXetHelperSearchDir(t, helperDir)
		t.Setenv("HF_XET_CACHE", c.xetCacheDir)
	} else {
		// An empty search directory is the shipped no-helper configuration:
		// Download keeps the HTTP transport and never starts a helper.
		withXetHelperSearchDir(t, emptyDir)
	}
	cfg := base
	cfg.CacheDir = scratch

	repoDir, err := NewHFCache(scratch).Repo(perfRepo, RepoTypeModel)
	if err != nil {
		t.Fatalf("open the scratch cache repository: %v", err)
	}
	snapshot, err := repoDir.SnapshotPath(plan.Commit, perfFile)
	if err != nil {
		t.Fatalf("resolve the snapshot path: %v", err)
	}
	friendly := filepath.Join(repoDir.FriendlyPath(), filepath.FromSlash(perfFile))
	blob := repoDir.BlobPath(item.SHA256)

	// Reachability poller: the first time the snapshot entry resolves is the
	// published-artifact observation. It records only a timestamp; it never
	// touches the download.
	var (
		reachMu     sync.Mutex
		reachableAt time.Time
	)
	stopPoll := make(chan struct{})
	pollStopped := make(chan struct{})
	go func() {
		defer close(pollStopped)
		tick := time.NewTicker(perfPollInterval)
		defer tick.Stop()
		for {
			select {
			case <-stopPoll:
				return
			case now := <-tick.C:
				if _, err := os.Stat(snapshot); err == nil {
					reachMu.Lock()
					reachableAt = now
					reachMu.Unlock()
					return
				}
			}
		}
	}()

	var (
		evMu         sync.Mutex
		startedAt    time.Time
		finalizingAt time.Time
		xetPrepared  bool
	)
	progress := func(ev ProgressEvent) {
		now := time.Now()
		evMu.Lock()
		defer evMu.Unlock()
		switch ev.Event {
		case "file_preparing":
			if startedAt.IsZero() {
				startedAt = now
			}
			if strings.Contains(ev.Message, "Xet") {
				xetPrepared = true
			}
		case "file_start":
			if startedAt.IsZero() {
				startedAt = now
			}
		case "file_finalizing":
			if finalizingAt.IsZero() {
				finalizingAt = now
			}
		}
	}

	selfBefore := readRusage(perfRusageSelf)
	childBefore := readRusage(perfRusageChildren)
	ioReadBefore, ioWriteBefore, ioBeforeOK := readProcSelfIO()
	logOffset := len(rawLog.String())

	job := Job{Repo: perfRepo, Revision: perfCommit, StrictFiles: true, Filters: []string{perfFile}}
	started := time.Now()
	dlErr := Download(ctx, job, cfg, progress)
	run.wall = time.Since(started)

	close(stopPoll)
	<-pollStopped

	selfAfter := readRusage(perfRusageSelf)
	childAfter := readRusage(perfRusageChildren)
	ioReadAfter, ioWriteAfter, ioAfterOK := readProcSelfIO()

	if dlErr != nil {
		t.Fatalf("live %s download: %v", c.transport, dlErr)
	}

	run.selfCPU = selfAfter.cpu - selfBefore.cpu
	run.childCPU = childAfter.cpu - childBefore.cpu
	run.selfRSS = selfAfter.maxRSS
	run.childRSS = childAfter.maxRSS
	run.rusageOK = selfBefore.ok && selfAfter.ok
	if ioBeforeOK && ioAfterOK {
		run.ioReadBytes = ioReadAfter - ioReadBefore
		run.ioWriteBytes = ioWriteAfter - ioWriteBefore
		run.ioOK = true
	}
	evMu.Lock()
	run.startedAt, run.finalizingAt, run.xetPrepared = startedAt, finalizingAt, xetPrepared
	evMu.Unlock()
	reachMu.Lock()
	run.reachableAt = reachableAt
	reachMu.Unlock()
	if run.reachableAt.IsZero() {
		// The poller may have lost the race with the stop just as the link
		// appeared; a link reachable now was reachable no later than return.
		if _, err := os.Stat(snapshot); err == nil {
			run.reachableAt = started.Add(run.wall)
		}
	}

	// Prove which transport actually ran. A helper handshake alone is not
	// proof of the Xet transfer path, and an HTTP run must not have touched
	// the helper at all.
	segment := rawLog.String()[logOffset:]
	run.helperReady = strings.Contains(segment, "xet helper ready")
	run.helperVersion, run.hfXetVersion = parseXetHelperVersions(segment)
	switch c.transport {
	case "Xet":
		if !run.helperReady || !run.xetPrepared {
			t.Fatalf("the Xet run never used the real helper transfer path: helper_ready=%v xet_preparing=%v\n%s", run.helperReady, run.xetPrepared, segment)
		}
	case "HTTP":
		if run.helperReady || run.xetPrepared {
			t.Fatalf("the HTTP run used the Xet path: helper_ready=%v xet_preparing=%v\n%s", run.helperReady, run.xetPrepared, segment)
		}
	}

	// Correct bytes and reachable links are the precondition of every number.
	assertLiveFile(t, "cache blob", blob, item.Size, item.SHA256)
	assertLiveFile(t, "snapshot entry", snapshot, item.Size, item.SHA256)
	assertLiveFile(t, "friendly entry", friendly, item.Size, item.SHA256)

	if c.transport == "Xet" {
		run.xetCacheBytes, run.xetCacheFiles = perfDirStats(t, c.xetCacheDir)
	}
	t.Logf("run %d %s cache=%s verified: %s size=%d sha256=%s", c.order, c.transport, c.cacheLabel(), perfFile, item.Size, item.SHA256)
	return run
}

// TestDownloadTransportPerfLive compares HTTP and Xet on the same pinned
// public Xet-backed file. It is opt-in through the xet_live build tag and
// HF_XET_HELPER, and it is skipped in short mode.
func TestDownloadTransportPerfLive(t *testing.T) {
	helper := liveXetHelperPath(t)
	if testing.Short() {
		t.Skip("live transport performance test is skipped in short mode")
	}
	proxy := liveXetDirectProxy(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Minute)
	defer cancel()

	job := Job{Repo: perfRepo, Revision: perfCommit, StrictFiles: true, Filters: []string{perfFile}}
	plan, err := PlanRepo(ctx, job, Settings{Proxy: proxy})
	if err != nil {
		t.Fatalf("plan %s@%s: %v", perfRepo, perfCommit, err)
	}
	if plan.Commit != perfCommit || !plan.CommitPinned {
		t.Fatalf("plan identity = %q pinned=%v, want the pinned commit %q", plan.Commit, plan.CommitPinned, perfCommit)
	}
	if len(plan.Items) != 1 || plan.Items[0].RelativePath != perfFile {
		t.Fatalf("plan items = %+v, want exactly %q", plan.Items, perfFile)
	}
	item := plan.Items[0]
	if !item.LFS || !canonicalSHA256(item.SHA256) || item.Size <= 0 {
		t.Fatalf("planned item is not a sized LFS file with a canonical SHA-256: lfs=%v sha256=%q size=%d", item.LFS, item.SHA256, item.Size)
	}

	// The file must really be Xet-backed, or every "Xet" run would silently
	// measure HTTP and the comparison would be meaningless.
	httpc, err := BuildHTTPClient(proxy)
	if err != nil {
		t.Fatalf("build the live HTTP client: %v", err)
	}
	desc, err := discoverXetFileDescriptor(ctx, httpc, "", item.URL, plan.Commit, item.Size)
	if err != nil {
		t.Fatalf("discover the Xet descriptor of %s: %v", perfFile, err)
	}
	if desc == nil || desc.size != item.Size {
		t.Fatalf("%s carries no usable Xet descriptor of the planned size %d: %+v", perfFile, item.Size, desc)
	}

	helperDir := t.TempDir()
	installLiveHelper(t, helperDir, helper)
	emptyDir := t.TempDir()
	xetCache1 := t.TempDir()
	xetCache2 := t.TempDir()

	base := Settings{
		Proxy:              proxy,
		Concurrency:        perfConcurrency,
		MaxActiveDownloads: 1,
		Verify:             "sha256",
		Retries:            2,
		BackoffInitial:     "1s",
		BackoffMax:         "10s",
		StallTimeout:       "60s",
	}

	rawLog := installRawLogger(t)

	// Two rounds, each HTTP first, so drift between rounds is shared and the
	// Xet cache-directory order is reversed in the second round. Six runs of
	// ~8 MiB keep the live traffic bounded.
	cases := []perfCase{
		{order: 1, transport: "HTTP"},
		{order: 2, transport: "Xet", cacheState: "fresh", xetCacheDir: xetCache1},
		{order: 3, transport: "Xet", cacheState: "reused", xetCacheDir: xetCache1},
		{order: 4, transport: "HTTP"},
		{order: 5, transport: "Xet", cacheState: "reused", xetCacheDir: xetCache1},
		{order: 6, transport: "Xet", cacheState: "fresh", xetCacheDir: xetCache2},
	}

	runs := make([]perfRun, 0, len(cases))
	for _, c := range cases {
		runs = append(runs, runPerfCase(t, ctx, plan, item, helperDir, emptyDir, base, c, rawLog))
	}

	reportPerfRuns(t, plan, item, desc.fileID, helper, runs)
}

// reportPerfRuns prints the conditions, the per-run table and per-class
// medians in one compact block.
func reportPerfRuns(t *testing.T, plan *Plan, item PlanItem, xetFileID, helperPath string, runs []perfRun) {
	t.Helper()
	helperSHA, helperSize, helperMod := perfFileIdentity(t, helperPath)
	var helperVersion, hfXetVersion string
	for _, r := range runs {
		if r.helperVersion != "" {
			helperVersion = r.helperVersion
			hfXetVersion = r.hfXetVersion
		}
	}
	proxy := "unset"
	for _, key := range []string{"HTTPS_PROXY", "https_proxy", "HTTP_PROXY", "http_proxy"} {
		if os.Getenv(key) != "" {
			proxy = "set"
			break
		}
	}
	t.Logf("PERF-CONDITIONS date=%s repo=%s commit=%s file=%s size=%d sha256=%s xet_file_id=%s endpoint=https://huggingface.co auth=unauthenticated proxy=%s concurrency=%d max_active=1 verify=sha256 helper=%s helper_sha256=%s helper_bytes=%d helper_mtime=%s helper_version=%s hf_xet_version=%s go=%s os=%s arch=%s cpus=%d",
		time.Now().UTC().Format(time.RFC3339), perfRepo, plan.Commit, perfFile, item.Size, item.SHA256, xetFileID,
		proxy, perfConcurrency, helperPath, helperSHA, helperSize, helperMod.UTC().Format(time.RFC3339),
		helperVersion, hfXetVersion, runtime.Version(), runtime.GOOS, runtime.GOARCH, runtime.NumCPU())
	t.Logf("PERF-NOTE fresh=a never-used HF_XET_CACHE; reused=the same cache directory after an earlier Xet run (retained_KiB shows whether the helper actually kept chunks; if it retained nothing, reused is not warm); every run uses a fresh scratch HF cache; maxRSS is the getrusage high-water mark (%s), not a per-run delta; rd/wr are /proc/self/io block counters of the Go process (the helper child is not attributed); pub=transfer completion to snapshot-link reachability (5ms poll), ret=reachability to Download return", perfRSSUnit())

	t.Logf("%-3s %-4s %-4s %9s %9s %9s %9s %9s %8s %8s %8s %8s %8s %8s",
		"run", "xprt", "cach", "wall_ms", "selfCPU", "chldCPU", "selfRSS", "chldRSS", "rd_KiB", "wr_KiB", "MiB/s", "xMiB/s", "pub_ms", "ret_ms")
	for _, r := range runs {
		// A run that started no helper has no child of its own: the children
		// Maxrss is the high-water mark of earlier helpers, so it is shown
		// only where a helper actually ran. The CPU delta stays 0.0.
		childRSS := "-"
		if r.helperReady {
			childRSS = perfRSS(r.childRSS, r.rusageOK)
		}
		t.Logf("%-3d %-4s %-4s %9s %9s %9s %9s %9s %8s %8s %8.2f %8.2f %8s %8s",
			r.order, r.transport, r.cacheLabel(),
			perfMillis(r.wall), perfMillis(r.selfCPU), perfMillis(r.childCPU),
			perfRSS(r.selfRSS, r.rusageOK), childRSS,
			perfBytesOrDash(r.ioReadBytes, r.ioOK), perfBytesOrDash(r.ioWriteBytes, r.ioOK),
			r.throughput()/(1<<20), r.transferThroughput()/(1<<20),
			perfMillisOrDash(r.publishLag()), perfMillisOrDash(r.returnLag()))
	}
	for _, r := range runs {
		if r.transport != "Xet" {
			continue
		}
		t.Logf("PERF-XET-CACHE run=%d state=%s retained_KiB=%d retained_files=%d",
			r.order, r.cacheLabel(), r.xetCacheBytes/1024, r.xetCacheFiles)
	}

	// Per-class median and range: with two samples per class this is a
	// location and a spread, not a confidence statement.
	type group struct {
		key   string
		walls []time.Duration
		rates []float64
	}
	var groups []*group
	byKey := map[string]*group{}
	for _, r := range runs {
		key := r.transport + "/" + r.cacheLabel()
		g := byKey[key]
		if g == nil {
			g = &group{key: key}
			byKey[key] = g
			groups = append(groups, g)
		}
		g.walls = append(g.walls, r.wall)
		g.rates = append(g.rates, r.throughput()/(1<<20))
	}
	for _, g := range groups {
		wallMed := perfMedianDuration(g.walls)
		rateMed := perfMedianFloat(g.rates)
		t.Logf("PERF-SUMMARY class=%s n=%d wall_ms_median=%s wall_ms_min=%s wall_ms_max=%s mib_s_median=%.2f",
			g.key, len(g.walls), perfMillis(wallMed), perfMillis(perfMinDuration(g.walls)), perfMillis(perfMaxDuration(g.walls)), rateMed)
	}
}

// perfRSSUnit is the unit of getrusage Maxrss on this platform.
func perfRSSUnit() string {
	if runtime.GOOS == "darwin" {
		return "B"
	}
	return "KiB"
}

func perfMillis(d time.Duration) string {
	return fmt.Sprintf("%.1f", float64(d)/float64(time.Millisecond))
}

func perfMillisOrDash(d time.Duration) string {
	if d <= 0 {
		return "-"
	}
	return perfMillis(d)
}

func perfRSS(v int64, ok bool) string {
	if !ok {
		return "-"
	}
	return fmt.Sprintf("%d", v)
}

func perfBytesOrDash(v int64, ok bool) string {
	if !ok {
		return "-"
	}
	return fmt.Sprintf("%d", v/1024)
}

func perfMedianDuration(values []time.Duration) time.Duration {
	if len(values) == 0 {
		return 0
	}
	sorted := append([]time.Duration(nil), values...)
	for i := 1; i < len(sorted); i++ {
		for j := i; j > 0 && sorted[j] < sorted[j-1]; j-- {
			sorted[j], sorted[j-1] = sorted[j-1], sorted[j]
		}
	}
	n := len(sorted)
	if n%2 == 1 {
		return sorted[n/2]
	}
	return (sorted[n/2-1] + sorted[n/2]) / 2
}

func perfMedianFloat(values []float64) float64 {
	if len(values) == 0 {
		return 0
	}
	sorted := append([]float64(nil), values...)
	for i := 1; i < len(sorted); i++ {
		for j := i; j > 0 && sorted[j] < sorted[j-1]; j-- {
			sorted[j], sorted[j-1] = sorted[j-1], sorted[j]
		}
	}
	n := len(sorted)
	if n%2 == 1 {
		return sorted[n/2]
	}
	return (sorted[n/2-1] + sorted[n/2]) / 2
}

func perfMinDuration(values []time.Duration) time.Duration {
	if len(values) == 0 {
		return 0
	}
	min := values[0]
	for _, v := range values[1:] {
		if v < min {
			min = v
		}
	}
	return min
}

func perfMaxDuration(values []time.Duration) time.Duration {
	if len(values) == 0 {
		return 0
	}
	max := values[0]
	for _, v := range values[1:] {
		if v > max {
			max = v
		}
	}
	return max
}
