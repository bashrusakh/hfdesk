// Copyright 2026
// SPDX-License-Identifier: Apache-2.0

//go:build xet_live

// Opt-in live proof that the native Xet helper's traffic really traverses the
// proxy policy carried by its environment.
//
// The deterministic suite never runs it: the xet_live build tag excludes it,
// and it skips unless HF_XET_HELPER names a built native helper. Public
// unauthenticated traffic only: one small pinned file.
//
// The helper is injected with a local HTTP CONNECT proxy as its explicit
// policy while the Go HTTP client stays direct, so every tunnel the proxy
// records was opened by the helper process itself. A successful transfer with
// at least one CONNECT to a remote host is the proof that the environment
// policy is actually honored by the pinned hf-xet stack - the unit tests only
// pin the environment mapping.
//
//	cargo build --release --locked --offline   # in cmd/hfdesk-xet
//	HF_XET_HELPER=$PWD/cmd/hfdesk-xet/target/release/hfdesk-xet \
//	  go test -tags xet_live -run '^TestDownloadXetLiveTraversesConfiguredProxy$' ./pkg/hfdownloader -count=1 -v -timeout 15m

package hfdownloader

import (
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

// connectProxy is a minimal HTTP CONNECT tunnel for the live test. It records
// every tunnel target and pipes bytes both ways; it never inspects the TLS it
// forwards.
type connectProxy struct {
	server *httptest.Server

	mu      sync.Mutex
	targets []string
}

func newConnectProxy(t *testing.T) *connectProxy {
	t.Helper()
	p := &connectProxy{}
	p.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodConnect {
			http.Error(w, "the live test proxy only tunnels CONNECT", http.StatusMethodNotAllowed)
			return
		}
		upstream, err := net.DialTimeout("tcp", r.Host, 30*time.Second)
		if err != nil {
			http.Error(w, "upstream dial failed", http.StatusBadGateway)
			return
		}
		hijacker, ok := w.(http.Hijacker)
		if !ok {
			_ = upstream.Close()
			http.Error(w, "hijacking is unsupported", http.StatusInternalServerError)
			return
		}
		client, _, err := hijacker.Hijack()
		if err != nil {
			_ = upstream.Close()
			return
		}
		p.mu.Lock()
		p.targets = append(p.targets, r.Host)
		p.mu.Unlock()
		_, _ = client.Write([]byte("HTTP/1.1 200 Connection Established\r\n\r\n"))
		go func() {
			_, _ = io.Copy(upstream, client)
			_ = upstream.Close()
		}()
		_, _ = io.Copy(client, upstream)
		_ = client.Close()
	}))
	t.Cleanup(p.server.Close)
	return p
}

// url is the proxy URL handed to ProxyConfig.URL.
func (p *connectProxy) url() string { return p.server.URL }

// recordedTargets returns the CONNECT authorities seen so far.
func (p *connectProxy) recordedTargets() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]string(nil), p.targets...)
}

// TestDownloadXetLiveTraversesConfiguredProxy proves the pinned helper honors
// the proxy policy of its environment: a real Xet transfer succeeds while the
// helper alone is routed through a local CONNECT proxy, and the proxy records
// at least one remote tunnel.
func TestDownloadXetLiveTraversesConfiguredProxy(t *testing.T) {
	helper := liveXetHelperPath(t)
	if testing.Short() {
		t.Skip("live Xet test is skipped in short mode")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()

	job := Job{
		Repo:        liveXetRepo,
		Revision:    liveXetCommit,
		StrictFiles: true,
		Filters:     []string{liveXetFile},
	}
	// The Go side must not inherit an ambient proxy: the local CONNECT proxy
	// is the helper's explicit policy only, so every tunnel it records was
	// opened by the helper process.
	directProxy := &ProxyConfig{NoEnvProxy: true}
	plan, err := PlanRepo(ctx, job, Settings{Proxy: directProxy})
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

	helperDir := t.TempDir()
	installLiveHelper(t, helperDir, helper)
	// Keep the helper's own cache out of the user's home.
	t.Setenv("HF_XET_CACHE", t.TempDir())

	proxy := newConnectProxy(t)
	rawLog := installRawLogger(t)
	transport := newInstalledXetTransport(ctx, helperDir, &ProxyConfig{URL: proxy.url(), NoEnvProxy: true})
	if transport == nil {
		t.Fatal("the installed helper was not resolved with a representable proxy policy")
	}

	cacheDir := t.TempDir()
	cfg := Settings{
		CacheDir:           cacheDir,
		Concurrency:        2,
		MaxActiveDownloads: 1,
		Verify:             "sha256",
		Retries:            2,
		BackoffInitial:     "1s",
		BackoffMax:         "10s",
		StallTimeout:       "60s",
		// The helper carries the proxy policy of its environment; the Go
		// HTTP client stays direct (NoEnvProxy), so every CONNECT the proxy
		// saw came from the helper process.
		Proxy: directProxy,
		xet:   transport,
	}
	if err := Download(ctx, job, cfg, nil); err != nil {
		t.Fatalf("live Xet Download through the proxy: %v (log: %s)", err, rawLog.String())
	}
	if !strings.Contains(rawLog.String(), "xet helper ready") {
		t.Fatalf("the real helper never completed its handshake: %s", rawLog.String())
	}

	targets := proxy.recordedTargets()
	if len(targets) == 0 {
		t.Fatal("the helper opened no CONNECT tunnel: its traffic did not traverse the configured proxy")
	}
	remote := false
	for _, target := range targets {
		host := target
		if h, _, err := net.SplitHostPort(target); err == nil {
			host = h
		}
		if host == "localhost" {
			continue
		}
		if ip := net.ParseIP(host); ip != nil && ip.IsLoopback() {
			continue
		}
		remote = true
	}
	if !remote {
		t.Fatalf("the proxy only saw local targets %v; the helper's CAS traffic was expected to tunnel to a remote host", targets)
	}

	hfCache := NewHFCache(cacheDir)
	repoDir, err := hfCache.Repo(liveXetRepo, RepoTypeModel)
	if err != nil {
		t.Fatalf("open the live cache repository: %v", err)
	}
	assertLiveFile(t, "cache blob", repoDir.BlobPath(item.SHA256), item.Size, item.SHA256)

	t.Logf("live Xet transfer traversed the proxy: CONNECT targets %v", targets)
}
