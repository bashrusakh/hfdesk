// Copyright 2026
// SPDX-License-Identifier: Apache-2.0

package hfdownloader

// Auth-renewal tests for the Xet transfer: the helper's AUTH classification
// renews the CAS session at most once, the retry reuses the durable record
// (complement only), every failure keeps its classified error, and the renewed
// session is redacted everywhere. Fake Hub and fake helper only; no real
// network or credentials.

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// The synthetic CAS sessions of the renewal tests. They are never real
// credentials.
var (
	renewFirstCAS    = "https://cas-first.example.test/xet"
	renewFirstToken  = "hf_synthetic_RENEW_FIRST_do_not_leak_111111"
	renewSecondCAS   = "https://cas-second.example.test/xet"
	renewSecondToken = "hf_synthetic_RENEW_SECOND_do_not_leak_222222"
)

// xetSeedHandler serves one CAS seed in the header form.
func xetSeedHandler(casURL, token string) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set(headerXetCASURL, casURL)
		w.Header().Set(headerXetAccessToken, token)
		w.Header().Set(headerXetTokenExpiry, strconv.FormatInt(time.Now().Add(time.Hour).Unix(), 10))
		w.WriteHeader(http.StatusOK)
	}
}

// xetSeedSequence serves handlers in order; requests past the end reuse the
// last one, so a test asserting an exact request count still observes extras.
func xetSeedSequence(handlers ...http.HandlerFunc) http.HandlerFunc {
	var next atomic.Int32
	return func(w http.ResponseWriter, r *http.Request) {
		i := int(next.Add(1)) - 1
		if i >= len(handlers) {
			i = len(handlers) - 1
		}
		handlers[i](w, r)
	}
}

// xetRenewFixture is one Download-level renewal scenario: a fake Hub, the fake
// helper installed in mode, and flat-download settings.
type xetRenewFixture struct {
	counters *xetHubCounters
	marker   string
	cfg      Settings
}

func (f xetRenewFixture) finalPath() string {
	return filepath.Join(f.cfg.OutputDir, "owner", "repo", "model.bin")
}

func (f xetRenewFixture) stagingPath() string { return f.finalPath() + ".incomplete" }

func (f xetRenewFixture) download(ctx context.Context) error {
	return Download(ctx, Job{Repo: "owner/repo", Revision: "main"}, f.cfg, nil)
}

func newXetRenewFixture(t *testing.T, payload []byte, authHandler http.HandlerFunc, mode string) xetRenewFixture {
	t.Helper()
	srv, counters := newXetDownloadHubAuth(t, payload, xetMetadataHeader(payload), authHandler)
	helperDir := t.TempDir()
	_, marker := installFakeXetHelper(t, helperDir, mode)
	withXetHelperSearchDir(t, helperDir)
	return xetRenewFixture{
		counters: counters,
		marker:   marker,
		cfg: Settings{
			OutputDir:    t.TempDir(),
			OwnershipDir: t.TempDir(),
			Endpoint:     srv.URL,
			Verify:       "size",
			Concurrency:  4,
		},
	}
}

// fakeRecordedAuthTokens returns the CAS tokens of every start_transfer the
// fake helper received, in order.
func fakeRecordedAuthTokens(t *testing.T, marker string) []string {
	t.Helper()
	data, err := os.ReadFile(marker)
	if err != nil {
		t.Fatalf("read the helper marker: %v", err)
	}
	var out []string
	for _, line := range strings.Split(string(data), "\n") {
		if !strings.HasPrefix(line, "auth:") {
			continue
		}
		parts := strings.Split(strings.TrimPrefix(line, "auth:"), "|")
		if len(parts) != 3 {
			t.Fatalf("malformed recorded auth line %q", line)
		}
		out = append(out, parts[1])
	}
	return out
}

// The auth route classification drives one bounded renewal at the Download
// boundary: the retry carries the new seed and only the complement of the
// durable record.
func TestDownloadXetAuthRenewal(t *testing.T) {
	payload := rangedTestPayload(4096)
	helperPayload := bytes.Repeat([]byte{0x5A}, len(payload))
	rotatingSeeds := func() http.HandlerFunc {
		return xetSeedSequence(
			xetSeedHandler(renewFirstCAS, renewFirstToken),
			xetSeedHandler(renewSecondCAS, renewSecondToken),
		)
	}

	t.Run("auth error then success renews once", func(t *testing.T) {
		rawLog := installRawLogger(t)
		f := newXetRenewFixture(t, payload, rotatingSeeds(), "auth_once")
		if err := f.download(context.Background()); err != nil {
			t.Fatalf("Download: %v", err)
		}
		if got := f.counters.authCalls.Load(); got != 2 {
			t.Fatalf("auth route requests = %d, want the initial fetch plus exactly one renewal", got)
		}
		starts := fakeRecordedStarts(t, f.marker)
		if len(starts) != 2 {
			t.Fatalf("start_transfer assignments = %d, want 2 (failed attempt and retry)", len(starts))
		}
		first := wireUnits(starts[0])
		if len(first) < 2 {
			t.Fatalf("first assignment = %v, want several units", first)
		}
		if got, want := wireUnits(starts[1]), first[1:]; !slices.Equal(got, want) {
			t.Fatalf("retry requested %v, want only the complement %v", got, want)
		}
		if tokens := fakeRecordedAuthTokens(t, f.marker); len(tokens) != 2 || tokens[0] != renewFirstToken || tokens[1] != renewSecondToken {
			t.Fatalf("helper CAS tokens = %v, want the original then the renewed one", tokens)
		}
		assertExactFile(t, f.finalPath(), helperPayload)
		assertXetPairGone(t, f.stagingPath())
		if got := f.counters.resolveGet.Load(); got != 0 {
			t.Fatalf("HTTP payload requests = %d, want 0 (no HTTP fallback)", got)
		}
		for _, secret := range []string{renewFirstToken, renewSecondToken, renewFirstCAS, renewSecondCAS} {
			if strings.Contains(rawLog.String(), secret) {
				t.Errorf("the log carries the CAS secret %q: %s", secret, rawLog.String())
			}
		}
	})

	t.Run("second auth error surfaces", func(t *testing.T) {
		f := newXetRenewFixture(t, payload, rotatingSeeds(), "auth_always")
		err := f.download(context.Background())
		var helperErr *xetHelperError
		if !errors.As(err, &helperErr) || helperErr.class != xetAuthErrorClass {
			t.Fatalf("Download error = %v, want the helper's auth classification", err)
		}
		if got := f.counters.authCalls.Load(); got != 2 {
			t.Fatalf("auth route requests = %d, want exactly 2 (one renewal, no loop)", got)
		}
		for _, secret := range []string{renewFirstToken, renewSecondToken, renewFirstCAS, renewSecondCAS} {
			if strings.Contains(err.Error(), secret) {
				t.Errorf("the surfaced error carries the CAS secret %q: %v", secret, err)
			}
		}
		assertXetPairPresent(t, f.stagingPath())
		if got := f.counters.resolveGet.Load(); got != 0 {
			t.Fatalf("HTTP payload requests = %d, want 0 (no HTTP fallback)", got)
		}
	})

	for _, code := range []int{http.StatusUnauthorized, http.StatusForbidden} {
		t.Run(fmt.Sprintf("refresh %d surfaces", code), func(t *testing.T) {
			reject := func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(code) }
			f := newXetRenewFixture(t, payload,
				xetSeedSequence(xetSeedHandler(renewFirstCAS, renewFirstToken), reject), "auth_once")
			err := f.download(context.Background())
			if !errors.Is(err, ErrUnauthorized) {
				t.Fatalf("Download error = %v, want the refresh's unauthorized classification", err)
			}
			if got := f.counters.authCalls.Load(); got != 2 {
				t.Fatalf("auth route requests = %d, want the initial fetch plus the failed renewal", got)
			}
			assertXetPairPresent(t, f.stagingPath())
			if got := f.counters.resolveGet.Load(); got != 0 {
				t.Fatalf("HTTP payload requests = %d, want 0 (no HTTP fallback)", got)
			}
		})
	}

	t.Run("refresh malformed surfaces", func(t *testing.T) {
		malformed := func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("not a seed")) }
		f := newXetRenewFixture(t, payload,
			xetSeedSequence(xetSeedHandler(renewFirstCAS, renewFirstToken), malformed), "auth_once")
		err := f.download(context.Background())
		if !errors.Is(err, errXetAuthSeed) {
			t.Fatalf("Download error = %v, want errXetAuthSeed", err)
		}
		if got := f.counters.authCalls.Load(); got != 2 {
			t.Fatalf("auth route requests = %d, want the initial fetch plus the failed renewal", got)
		}
		assertXetPairPresent(t, f.stagingPath())
	})

	t.Run("network error does not renew", func(t *testing.T) {
		f := newXetRenewFixture(t, payload, rotatingSeeds(), "network_event")
		err := f.download(context.Background())
		var helperErr *xetHelperError
		if !errors.As(err, &helperErr) || helperErr.class != "network" {
			t.Fatalf("Download error = %v, want the helper's network classification", err)
		}
		if got := f.counters.authCalls.Load(); got != 1 {
			t.Fatalf("auth route requests = %d, want only the initial fetch", got)
		}
		assertXetPairPresent(t, f.stagingPath())
	})

	t.Run("cancel during renewal propagates", func(t *testing.T) {
		renewStarted := make(chan struct{}, 1)
		blocking := func(w http.ResponseWriter, r *http.Request) {
			select {
			case renewStarted <- struct{}{}:
			default:
			}
			<-r.Context().Done()
		}
		f := newXetRenewFixture(t, payload,
			xetSeedSequence(xetSeedHandler(renewFirstCAS, renewFirstToken), blocking), "auth_once")
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		result := make(chan error, 1)
		go func() { result <- f.download(ctx) }()
		select {
		case <-renewStarted:
		case <-time.After(60 * time.Second):
			t.Fatal("the renewal request never reached the auth route")
		}
		cancel()
		select {
		case err := <-result:
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("Download error = %v, want cancellation", err)
			}
		case <-time.After(60 * time.Second):
			t.Fatal("Download did not return after the renewal was cancelled")
		}
		if got := f.counters.authCalls.Load(); got != 2 {
			t.Fatalf("auth route requests = %d, want the initial fetch plus the cancelled renewal", got)
		}
		if starts := fakeRecordedStarts(t, f.marker); len(starts) != 1 {
			t.Fatalf("start_transfer assignments = %d, want only the failed first attempt", len(starts))
		}
	})
}

// The renewal bound, the claim precondition and the complement retry at the
// checkpoint level, independent of the Hub.
func TestXetCheckpointAuthRenewalBounds(t *testing.T) {
	const size = 4096
	full := rangedTestPayload(size)
	firstSeed := xetAuthDescriptor{casURL: renewFirstCAS, token: renewFirstToken, expiresAt: time.Now().Add(time.Hour).Unix()}
	secondSeed := xetAuthDescriptor{casURL: renewSecondCAS, token: renewSecondToken, expiresAt: time.Now().Add(time.Hour).Unix()}

	openWithRenew := func(t *testing.T, renew func(context.Context) (xetAuthDescriptor, bool, error)) *xetCheckpoint {
		t.Helper()
		c := openTestXetCheckpoint(t, newXetCheckpointTestPair(t), xetCheckpointTestItem(size), 4)
		c.opts.Auth = firstSeed
		c.opts.RenewAuth = renew
		return c
	}

	t.Run("no renewal without an auth route", func(t *testing.T) {
		var renewCalls int
		c := openWithRenew(t, func(context.Context) (xetAuthDescriptor, bool, error) {
			renewCalls++
			return secondSeed, true, nil
		})
		desc := xetTestDescriptor(size)
		desc.authRoute = ""
		err := c.run(context.Background(), xetDriverFunc(func(context.Context, xetTransferRequest, func(xetUnit) error) error {
			return &xetHelperError{class: xetAuthErrorClass}
		}), desc)
		var helperErr *xetHelperError
		if !errors.As(err, &helperErr) || helperErr.class != xetAuthErrorClass {
			t.Fatalf("run error = %v, want the helper's auth classification", err)
		}
		if renewCalls != 0 {
			t.Fatalf("renewal calls = %d, want 0 without an auth route", renewCalls)
		}
	})

	t.Run("lost claim is not renewed", func(t *testing.T) {
		var renewCalls int
		c := openWithRenew(t, func(context.Context) (xetAuthDescriptor, bool, error) {
			renewCalls++
			return secondSeed, true, nil
		})
		err := c.run(context.Background(), xetDriverFunc(func(_ context.Context, req xetTransferRequest, _ func(xetUnit) error) error {
			if rerr := os.Remove(req.Staging + ".meta"); rerr != nil {
				t.Fatalf("remove the record: %v", rerr)
			}
			return &xetHelperError{class: xetAuthErrorClass}
		}), xetTestDescriptor(size))
		if !errors.Is(err, errStagingClaimLost) {
			t.Fatalf("run error = %v, want errStagingClaimLost", err)
		}
		if renewCalls != 0 {
			t.Fatalf("renewal calls = %d, want 0 after the claim was lost", renewCalls)
		}
	})

	t.Run("renewed seed retries only the complement", func(t *testing.T) {
		c := openWithRenew(t, func(context.Context) (xetAuthDescriptor, bool, error) {
			return secondSeed, true, nil
		})
		var requests [][]xetUnit
		var seeds []xetAuthDescriptor
		attempt := 0
		err := c.run(context.Background(), xetDriverFunc(func(_ context.Context, req xetTransferRequest, completed func(xetUnit) error) error {
			attempt++
			requests = append(requests, append([]xetUnit(nil), req.Units...))
			seeds = append(seeds, req.Auth)
			f, oerr := os.OpenFile(req.Staging, os.O_RDWR, 0o644)
			if oerr != nil {
				return oerr
			}
			defer f.Close()
			limit := len(req.Units)
			if attempt == 1 {
				limit = 1
			}
			for _, u := range req.Units[:limit] {
				if _, werr := (&xetUnitWriter{f: f, u: u}).WriteAt(full[u.Start:u.End+1], u.Start); werr != nil {
					return werr
				}
				if cerr := completed(u); cerr != nil {
					return cerr
				}
			}
			if attempt == 1 {
				return &xetHelperError{class: xetAuthErrorClass}
			}
			return nil
		}), xetTestDescriptor(size))
		if err != nil {
			t.Fatalf("run: %v", err)
		}
		if len(requests) != 2 {
			t.Fatalf("driver assignments = %d, want 2", len(requests))
		}
		if !slices.Equal(requests[1], requests[0][1:]) {
			t.Fatalf("retry requested %v, want only the complement %v", requests[1], requests[0][1:])
		}
		if len(seeds) != 2 || seeds[0] != firstSeed || seeds[1] != secondSeed {
			t.Fatalf("assignment seeds = %v, want the original then the renewed one", seeds)
		}
		record := readXetRecord(t, c.opts.Staging)
		if done := doneXetUnits(record.XetUnits); len(done) != len(record.XetUnits) || len(done) != 4 {
			t.Fatalf("durable units after renewal = %v, want the complete tiling", done)
		}
		assertExactFile(t, c.opts.Staging, full)
	})
}

// The renewed seed enters the same redaction capture as the original: errors,
// logs, stderr, argv and the helper environment never carry a CAS value.
func TestXetAuthRenewalRedactsEverySurface(t *testing.T) {
	rawLog := installRawLogger(t)
	const size = 4096
	firstSeed := xetAuthDescriptor{casURL: renewFirstCAS, token: renewFirstToken, expiresAt: time.Now().Add(time.Hour).Unix()}
	secondSeed := xetAuthDescriptor{casURL: renewSecondCAS, token: renewSecondToken, expiresAt: time.Now().Add(time.Hour).Unix()}

	client, marker := newFakeXetClient(t, "auth_once", func(o *xetHelperClientOptions) {
		o.Auth = firstSeed
		o.Env = append(o.Env, xetFakeEchoAuthEnv+"=1")
		o.StderrLimit = 4096
	})
	c := openTestXetCheckpoint(t, newXetCheckpointTestPair(t), xetCheckpointTestItem(size), 4)
	c.opts.Auth = firstSeed
	c.opts.RenewAuth = func(context.Context) (xetAuthDescriptor, bool, error) {
		return secondSeed, true, nil
	}
	if err := c.run(context.Background(), client, xetTestDescriptor(size)); err != nil {
		t.Fatalf("run: %v", err)
	}
	if err := c.close(); err != nil {
		t.Fatalf("close: %v", err)
	}
	if err := client.Close(context.Background()); err != nil {
		t.Fatalf("close helper: %v", err)
	}

	starts := fakeRecordedStarts(t, marker)
	if len(starts) != 2 {
		t.Fatalf("start_transfer assignments = %d, want 2", len(starts))
	}
	if tokens := fakeRecordedAuthTokens(t, marker); len(tokens) != 2 || tokens[1] != secondSeed.token {
		t.Fatalf("helper CAS tokens = %v, want the renewed token on the retry", tokens)
	}
	captured := client.stderrText()
	if !strings.Contains(captured, xetRedactedText) {
		t.Fatalf("the stderr capture carries no redaction: %q", captured)
	}
	surfaces := map[string]string{
		"stderr":           captured,
		"log":              rawLog.String(),
		"renewed auth fmt": fmt.Sprintf("%v %+v %#v %s %q %d %x", secondSeed, secondSeed, secondSeed, secondSeed, secondSeed, secondSeed, secondSeed),
	}
	client.mu.Lock()
	cmd := client.proc.cmd
	client.mu.Unlock()
	if cmd != nil {
		surfaces["argv"] = strings.Join(cmd.Args, " ")
		surfaces["environment"] = strings.Join(cmd.Env, " ")
	}
	for name, text := range surfaces {
		for _, secret := range append(xetAuthSecrets(firstSeed), xetAuthSecrets(secondSeed)...) {
			if strings.Contains(text, secret) {
				t.Errorf("%s carries the auth value %q: %q", name, secret, text)
			}
		}
	}
}
