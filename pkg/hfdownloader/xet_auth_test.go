// Copyright 2026
// SPDX-License-Identifier: Apache-2.0

package hfdownloader

// CAS seed tests: the header and JSON forms, the classification of every auth
// route outcome, redaction of the secret, and the one wire path into the
// helper. Fake Hub and fake helper only; no real network or credentials.

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"testing/fstest"
	"time"
)

// xetSeedNow is the fixed clock of the parser tests.
var xetSeedNow = time.Unix(1_700_000_000, 0)

func xetSeedHeaders(casURL, token string, expiry int64) http.Header {
	h := http.Header{}
	h.Set(headerXetCASURL, casURL)
	h.Set(headerXetAccessToken, token)
	h.Set(headerXetTokenExpiry, strconv.FormatInt(expiry, 10))
	return h
}

func xetSeedJSON(casURL, token string, expiry int64) []byte {
	return []byte(fmt.Sprintf(`{"casUrl":%q,"accessToken":%q,"exp":%d}`, casURL, token, expiry))
}

// allowLocalXetCAS enables the local:// test seam for one test.
func allowLocalXetCAS(t *testing.T) {
	t.Helper()
	original := xetCASLocalAllowed
	xetCASLocalAllowed = true
	t.Cleanup(func() { xetCASLocalAllowed = original })
}

// withXetAuthTimeout lowers the seed request bound for one test.
func withXetAuthTimeout(t *testing.T, d time.Duration) {
	t.Helper()
	original := xetAuthTimeout
	xetAuthTimeout = d
	t.Cleanup(func() { xetAuthTimeout = original })
}

func TestParseXetAuthSeed(t *testing.T) {
	future := xetSeedNow.Add(time.Minute).Unix()
	valid := xetSeedHeaders(fakeXetSeedCASURL, fakeXetSeedToken, future)

	tests := []struct {
		name   string
		header http.Header
		body   []byte
		want   bool
	}{
		{"header form", valid, nil, true},
		{"json fallback when no header is present", http.Header{}, xetSeedJSON(fakeXetSeedCASURL, fakeXetSeedToken, future), true},
		{"json fallback tolerates unknown fields", http.Header{},
			[]byte(fmt.Sprintf(`{"casUrl":%q,"accessToken":%q,"exp":%d,"future":true}`, fakeXetSeedCASURL, fakeXetSeedToken, future)), true},
		{"partial headers are never completed from json", func() http.Header {
			h := valid.Clone()
			h.Del(headerXetAccessToken)
			return h
		}(), xetSeedJSON(fakeXetSeedCASURL, fakeXetSeedToken, future), false},
		{"malformed expiry header", xetSeedHeaders(fakeXetSeedCASURL, fakeXetSeedToken, 0), nil, false},
		{"expired header token", xetSeedHeaders(fakeXetSeedCASURL, fakeXetSeedToken, xetSeedNow.Unix()-1), nil, false},
		{"expiry exactly now is not future", xetSeedHeaders(fakeXetSeedCASURL, fakeXetSeedToken, xetSeedNow.Unix()), nil, false},
		{"expired json token", http.Header{}, xetSeedJSON(fakeXetSeedCASURL, fakeXetSeedToken, xetSeedNow.Unix()-1), false},
		{"json missing fields", http.Header{}, []byte(`{"casUrl":"https://cas.example.test/xet"}`), false},
		{"malformed json", http.Header{}, []byte(`{`), false},
		{"empty body", http.Header{}, nil, false},
		{"http cas url is rejected", xetSeedHeaders("http://cas.example.test/xet", fakeXetSeedToken, future), nil, false},
		{"https cas url without a host", xetSeedHeaders("https://", fakeXetSeedToken, future), nil, false},
		{"local cas url without the seam", xetSeedHeaders("local:///tmp/cas", fakeXetSeedToken, future), nil, false},
		{"ftp cas url", xetSeedHeaders("ftp://cas.example.test/xet", fakeXetSeedToken, future), nil, false},
		{"token with a control byte", xetSeedHeaders(fakeXetSeedCASURL, "abc\x00def", future), nil, false},
		{"empty token", xetSeedHeaders(fakeXetSeedCASURL, "", future), nil, false},
		{"whitespace in the cas url", xetSeedHeaders("https://cas.example.test/x et", fakeXetSeedToken, future), nil, false},
		{"oversized json body", http.Header{}, bytes.Repeat([]byte{' '}, xetAuthSeedMaxBody+1), false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			seed, ok := parseXetAuthSeed(tt.header, tt.body, xetSeedNow)
			if ok != tt.want {
				t.Fatalf("parseXetAuthSeed = %+v, %v; want ok=%v", seed, ok, tt.want)
			}
			if ok && (seed.casURL != fakeXetSeedCASURL || seed.token != fakeXetSeedToken || seed.expiresAt != future) {
				t.Fatalf("seed = %+v, want the parsed values", seed)
			}
		})
	}

	t.Run("local cas url under the test seam", func(t *testing.T) {
		allowLocalXetCAS(t)
		if _, ok := parseXetAuthSeed(xetSeedHeaders("local:///tmp/cas", fakeXetSeedToken, future), nil, xetSeedNow); !ok {
			t.Fatal("a local:// CAS URL was rejected under the test seam")
		}
	})
}

// Every formatting directive, a struct embedding and the wire form redact the
// seed: a log or error line cannot expose it.
func TestXetAuthSeedFormattingIsRedacted(t *testing.T) {
	seed, ok := parseXetAuthSeed(xetSeedHeaders(fakeXetSeedCASURL, fakeXetSeedToken, xetSeedNow.Add(time.Minute).Unix()), nil, xetSeedNow)
	if !ok {
		t.Fatal("the fixture seed is invalid")
	}
	wire := xetWireAuth{CASURL: seed.casURL, AccessToken: seed.token, ExpiresAt: seed.expiresAt}
	surfaces := map[string]string{
		"descriptor": fmt.Sprintf("%v %+v %#v %s %q %d %x", seed, seed, seed, seed, seed, seed, seed),
		"embedded":   fmt.Sprintf("%+v", struct{ Auth xetAuthDescriptor }{seed}),
		"wire":       fmt.Sprintf("%v %+v %#v %s %q %d %x", wire, wire, wire, wire, wire, wire, wire),
	}
	for name, text := range surfaces {
		for _, secret := range []string{fakeXetSeedToken, fakeXetSeedCASURL} {
			if strings.Contains(text, secret) {
				t.Errorf("%s carries %q: %q", name, secret, text)
			}
		}
	}
}

func TestXetAuthRouteTrusted(t *testing.T) {
	const (
		hubResolve      = "https://hub.example/owner/repo/resolve/deadbeef/model.bin"
		customResolve   = "https://mirror.example/owner/repo/resolve/deadbeef/model.bin"
		loopbackResolve = "http://127.0.0.1:8080/owner/repo/resolve/deadbeef/model.bin"
	)
	tests := []struct {
		name    string
		route   string
		resolve string
		want    bool
	}{
		{"same-origin https", "https://hub.example/xet-read-token", hubResolve, true},
		{"mixed-case host and explicit default port", "https://HUB.example:443/xet-read-token", hubResolve, true},
		{"cross-origin https", "https://evil.example/xet-read-token", hubResolve, false},
		{"scheme downgrade", "http://hub.example/xet-read-token", hubResolve, false},
		{"different port", "https://hub.example:8443/xet-read-token", hubResolve, false},
		{"userinfo", "https://user:secret@hub.example/xet-read-token", hubResolve, false},
		{"loopback http test endpoint", "http://127.0.0.1:8080/xet-read-token", loopbackResolve, true},
		{"loopback http route for an https resolve", "http://127.0.0.1:8080/xet-read-token", hubResolve, false},
		{"plain http non-loopback", "http://192.0.2.1/xet-read-token", "http://192.0.2.1/owner/repo/resolve/deadbeef/model.bin", false},
		{"custom endpoint same origin", "https://mirror.example/xet-read-token", customResolve, true},
		{"custom endpoint with the standard Hub route", "https://huggingface.co/xet-read-token", customResolve, false},
		{"standard Hub with a custom endpoint route", "https://mirror.example/xet-read-token", "https://huggingface.co/owner/repo/resolve/deadbeef/model.bin", false},
		{"ftp route", "ftp://hub.example/xet-read-token", hubResolve, false},
		{"route without a host", "https:///xet-read-token", hubResolve, false},
		{"missing resolve origin", "https://hub.example/xet-read-token", "", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := xetAuthRouteTrusted(tt.route, xetOrigin(tt.resolve)); got != tt.want {
				t.Errorf("xetAuthRouteTrusted = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestFetchXetAuthSeed(t *testing.T) {
	expiry := time.Now().Add(time.Hour).Unix()

	// serve starts a route server and returns a descriptor pointing at it.
	serve := func(t *testing.T, handler http.HandlerFunc) (*xetFileDescriptor, *httptest.Server) {
		t.Helper()
		srv := httptest.NewServer(handler)
		t.Cleanup(srv.Close)
		return &xetFileDescriptor{
			fileID:        xetTestFileID,
			size:          1,
			commit:        xetTestCommit,
			authRoute:     srv.URL + xetTestAuthPath,
			resolveOrigin: xetOrigin(srv.URL),
		}, srv
	}

	t.Run("header form carries the Hub authorization to the route", func(t *testing.T) {
		var method, auth, host string
		desc, srv := serve(t, func(w http.ResponseWriter, r *http.Request) {
			method, auth, host = r.Method, r.Header.Get("Authorization"), r.Host
			for name, values := range xetSeedHeaders(fakeXetSeedCASURL, fakeXetSeedToken, expiry) {
				for _, value := range values {
					w.Header().Add(name, value)
				}
			}
		})
		seed, ok, err := fetchXetAuthSeed(context.Background(), srv.Client(), "hf_hub_synthetic", desc)
		if err != nil || !ok {
			t.Fatalf("fetch = %+v, %v, %v; want a seed", seed, ok, err)
		}
		if seed.casURL != fakeXetSeedCASURL || seed.token != fakeXetSeedToken || seed.expiresAt != expiry {
			t.Fatalf("seed = %+v, want the served values", seed)
		}
		if method != http.MethodGet || auth != "Bearer hf_hub_synthetic" {
			t.Fatalf("request = %s auth %q, want GET with the Hub bearer", method, auth)
		}
		if want := strings.TrimPrefix(srv.URL, "http://"); host != want {
			t.Fatalf("request host = %q, want the route host %q", host, want)
		}
	})

	t.Run("json fallback", func(t *testing.T) {
		desc, srv := serve(t, func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write(xetSeedJSON(fakeXetSeedCASURL, fakeXetSeedToken, expiry))
		})
		seed, ok, err := fetchXetAuthSeed(context.Background(), srv.Client(), "", desc)
		if err != nil || !ok || seed.token != fakeXetSeedToken {
			t.Fatalf("fetch = %+v, %v, %v; want the JSON seed", seed, ok, err)
		}
	})

	status := func(code int) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(code) }
	}
	for _, tt := range []struct {
		name string
		code int
	}{
		{"not found is a capability miss", http.StatusNotFound},
		{"method not allowed is a capability miss", http.StatusMethodNotAllowed},
		{"unauthorized is hard", http.StatusUnauthorized},
		{"forbidden is hard", http.StatusForbidden},
		{"server error is hard", http.StatusInternalServerError},
		{"no content is a hard seed error", http.StatusNoContent},
		{"accepted is a hard seed error", http.StatusAccepted},
	} {
		t.Run(tt.name, func(t *testing.T) {
			desc, srv := serve(t, status(tt.code))
			seed, ok, err := fetchXetAuthSeed(context.Background(), srv.Client(), "", desc)
			switch tt.code {
			case http.StatusNotFound, http.StatusMethodNotAllowed:
				if err != nil || ok {
					t.Fatalf("fetch = %+v, %v, %v; want a capability miss", seed, ok, err)
				}
			case http.StatusUnauthorized, http.StatusForbidden:
				if !errors.Is(err, ErrUnauthorized) || ok {
					t.Fatalf("fetch = %+v, %v, %v; want a hard auth error", seed, ok, err)
				}
			case http.StatusNoContent, http.StatusAccepted:
				// A successful response without a usable seed is the concrete
				// errXetAuthSeed, never a typed-nil *APIError.
				if !errors.Is(err, errXetAuthSeed) || ok {
					t.Fatalf("fetch = %+v, %v, %v; want errXetAuthSeed", seed, ok, err)
				}
			default:
				if err == nil || ok {
					t.Fatalf("fetch = %+v, %v, %v; want a hard error", seed, ok, err)
				}
			}
		})
	}

	t.Run("malformed seed after a successful response is hard", func(t *testing.T) {
		desc, srv := serve(t, func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write([]byte("not a seed"))
		})
		seed, ok, err := fetchXetAuthSeed(context.Background(), srv.Client(), "", desc)
		if !errors.Is(err, errXetAuthSeed) || ok {
			t.Fatalf("fetch = %+v, %v, %v; want errXetAuthSeed", seed, ok, err)
		}
	})

	t.Run("expired seed is hard", func(t *testing.T) {
		desc, srv := serve(t, func(w http.ResponseWriter, r *http.Request) {
			for name, values := range xetSeedHeaders(fakeXetSeedCASURL, fakeXetSeedToken, time.Now().Add(-time.Minute).Unix()) {
				for _, value := range values {
					w.Header().Add(name, value)
				}
			}
		})
		seed, ok, err := fetchXetAuthSeed(context.Background(), srv.Client(), "", desc)
		if !errors.Is(err, errXetAuthSeed) || ok {
			t.Fatalf("fetch = %+v, %v, %v; want errXetAuthSeed", seed, ok, err)
		}
	})

	t.Run("transport failure is a capability miss", func(t *testing.T) {
		srv := httptest.NewServer(http.NotFoundHandler())
		route := srv.URL + xetTestAuthPath
		origin := xetOrigin(srv.URL)
		client := srv.Client()
		srv.Close()
		desc := &xetFileDescriptor{authRoute: route, resolveOrigin: origin}
		seed, ok, err := fetchXetAuthSeed(context.Background(), client, "", desc)
		if err != nil || ok {
			t.Fatalf("fetch = %+v, %v, %v; want a capability miss", seed, ok, err)
		}
	})

	t.Run("internal timeout is a capability miss", func(t *testing.T) {
		withXetAuthTimeout(t, 50*time.Millisecond)
		desc, srv := serve(t, func(w http.ResponseWriter, r *http.Request) {
			<-r.Context().Done()
		})
		start := time.Now()
		seed, ok, err := fetchXetAuthSeed(context.Background(), srv.Client(), "", desc)
		if err != nil || ok {
			t.Fatalf("fetch = %+v, %v, %v; want a capability miss", seed, ok, err)
		}
		if elapsed := time.Since(start); elapsed > 5*time.Second {
			t.Fatalf("the seed request was not bounded: %s", elapsed)
		}
	})

	t.Run("cancellation propagates", func(t *testing.T) {
		desc, srv := serve(t, func(w http.ResponseWriter, r *http.Request) {
			<-r.Context().Done()
		})
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		_, _, err := fetchXetAuthSeed(ctx, srv.Client(), "", desc)
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("fetch error = %v, want context.Canceled", err)
		}
	})

	t.Run("no descriptor makes no request", func(t *testing.T) {
		var calls atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { calls.Add(1) }))
		defer srv.Close()
		seed, ok, err := fetchXetAuthSeed(context.Background(), srv.Client(), "", nil)
		if err != nil || ok || calls.Load() != 0 {
			t.Fatalf("fetch = %+v, %v, %v after %d calls; want no request", seed, ok, err, calls.Load())
		}
	})

	t.Run("unreachable scheme is never contacted", func(t *testing.T) {
		desc := &xetFileDescriptor{authRoute: "http://192.0.2.1/xet-read-token", resolveOrigin: "http://192.0.2.1:80"}
		seed, ok, err := fetchXetAuthSeed(context.Background(), http.DefaultClient, "", desc)
		if err != nil || ok {
			t.Fatalf("fetch = %+v, %v, %v; want a capability miss without a request", seed, ok, err)
		}
	})

	// An auth route outside the resolve origin is a capability miss: the Hub
	// Authorization is never attached, so the target receives no request.
	countingTarget := func(t *testing.T) (*httptest.Server, *atomic.Int32) {
		t.Helper()
		var calls atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { calls.Add(1) }))
		t.Cleanup(srv.Close)
		return srv, &calls
	}
	assertUntrusted := func(t *testing.T, calls *atomic.Int32, client *http.Client, desc *xetFileDescriptor) {
		t.Helper()
		seed, ok, err := fetchXetAuthSeed(context.Background(), client, "hf_hub_synthetic", desc)
		if err != nil || ok {
			t.Fatalf("fetch = %+v, %v, %v; want a capability miss", seed, ok, err)
		}
		if got := calls.Load(); got != 0 {
			t.Fatalf("the untrusted target received %d requests; the Hub auth must not leave the trusted origin", got)
		}
	}
	t.Run("cross-origin https route is never contacted", func(t *testing.T) {
		var calls atomic.Int32
		foreign := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { calls.Add(1) }))
		t.Cleanup(foreign.Close)
		desc := &xetFileDescriptor{authRoute: foreign.URL + xetTestAuthPath, resolveOrigin: "https://hub.example:443"}
		assertUntrusted(t, &calls, foreign.Client(), desc)
	})
	t.Run("different port is never contacted", func(t *testing.T) {
		other, calls := countingTarget(t)
		trusted, _ := countingTarget(t)
		desc := &xetFileDescriptor{authRoute: other.URL + xetTestAuthPath, resolveOrigin: xetOrigin(trusted.URL)}
		assertUntrusted(t, calls, other.Client(), desc)
	})
	t.Run("scheme downgrade is never contacted", func(t *testing.T) {
		target, calls := countingTarget(t)
		desc := &xetFileDescriptor{
			authRoute:     target.URL + xetTestAuthPath,
			resolveOrigin: "https://" + strings.TrimPrefix(target.URL, "http://"),
		}
		assertUntrusted(t, calls, target.Client(), desc)
	})
	t.Run("userinfo is never contacted", func(t *testing.T) {
		target, calls := countingTarget(t)
		desc := &xetFileDescriptor{
			authRoute:     "http://user:secret@" + strings.TrimPrefix(target.URL, "http://") + xetTestAuthPath,
			resolveOrigin: xetOrigin(target.URL),
		}
		assertUntrusted(t, calls, target.Client(), desc)
	})

	t.Run("redirect is not followed off-origin", func(t *testing.T) {
		var stolen atomic.Int32
		other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			stolen.Add(1)
		}))
		defer other.Close()
		var auth string
		desc, srv := serve(t, func(w http.ResponseWriter, r *http.Request) {
			auth = r.Header.Get("Authorization")
			http.Redirect(w, r, other.URL+"/steal", http.StatusFound)
		})
		seed, ok, err := fetchXetAuthSeed(context.Background(), srv.Client(), "hf_hub_synthetic", desc)
		if err == nil || ok {
			t.Fatalf("fetch = %+v, %v, %v; want a hard error for a refused redirect", seed, ok, err)
		}
		if stolen.Load() != 0 {
			t.Fatalf("the redirect target received %d requests; the Hub auth must not leave the route", stolen.Load())
		}
		if auth != "Bearer hf_hub_synthetic" {
			t.Fatalf("the route received Authorization %q", auth)
		}
	})
}

// downloadXetTestConfig runs one download against a fake Hub with the given
// auth route handler and an injected compatible transport.
func downloadXetAuthTest(t *testing.T, authHandler http.HandlerFunc, driver xetTransferDriver, token string) (*xetHubCounters, error) {
	t.Helper()
	payload := []byte("xet auth route payload")
	srv, counters := newXetDownloadHubAuth(t, payload, xetMetadataHeader(payload), authHandler)
	return counters, Download(context.Background(), Job{Repo: "owner/repo", Revision: "main"}, Settings{
		OutputDir:    t.TempDir(),
		OwnershipDir: t.TempDir(),
		Endpoint:     srv.URL,
		Token:        token,
		Verify:       "size",
		xet:          xetTestTransport(driver),
	}, nil)
}

// The auth route classification is the same at the Download boundary: a
// missing route keeps HTTP, a rejected or malformed one never silently does.
func TestDownloadXetAuthRouteClassification(t *testing.T) {
	status := func(code int) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(code) }
	}
	expired := func(w http.ResponseWriter, r *http.Request) {
		for name, values := range xetSeedHeaders(fakeXetSeedCASURL, fakeXetSeedToken, time.Now().Add(-time.Minute).Unix()) {
			for _, value := range values {
				w.Header().Add(name, value)
			}
		}
	}
	tests := []struct {
		name       string
		handler    http.HandlerFunc
		wantErr    error
		wantHTTP   bool
		wantDriver bool
	}{
		{"404 keeps HTTP", status(http.StatusNotFound), nil, true, false},
		{"405 keeps HTTP", status(http.StatusMethodNotAllowed), nil, true, false},
		{"401 is not masked", status(http.StatusUnauthorized), ErrUnauthorized, false, false},
		{"403 is not masked", status(http.StatusForbidden), ErrUnauthorized, false, false},
		{"204 without a seed is hard", status(http.StatusNoContent), errXetAuthSeed, false, false},
		{"malformed seed is hard", func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write([]byte("nope")) }, errXetAuthSeed, false, false},
		{"expired seed is hard", expired, errXetAuthSeed, false, false},
		{"valid seed runs Xet", nil, nil, false, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			driver := &fakeXetDriver{payload: []byte("xet auth route payload")}
			counters, err := downloadXetAuthTest(t, tt.handler, driver, "")
			if tt.wantErr != nil {
				if !errors.Is(err, tt.wantErr) {
					t.Fatalf("Download error = %v, want %v", err, tt.wantErr)
				}
			} else if err != nil {
				t.Fatalf("Download: %v", err)
			}
			if got := counters.authCalls.Load(); got != 1 {
				t.Fatalf("auth requests = %d, want exactly 1", got)
			}
			if got := counters.resolveGet.Load() > 0; got != tt.wantHTTP {
				t.Fatalf("HTTP payload ran = %v, want %v", got, tt.wantHTTP)
			}
			if got := len(driver.requests) > 0; got != tt.wantDriver {
				t.Fatalf("Xet driver ran = %v, want %v", got, tt.wantDriver)
			}
		})
	}
}

// A seed request happens only after a Xet descriptor and a compatible helper
// were established.
func TestDownloadXetAuthRequestsOnlyAfterSelection(t *testing.T) {
	payload := []byte("selection gating payload")
	t.Run("no helper", func(t *testing.T) {
		srv, counters := newXetDownloadHub(t, payload, xetMetadataHeader(payload))
		if err := runXetDownload(t, srv.URL, t.TempDir(), nil); err != nil {
			t.Fatalf("Download: %v", err)
		}
		if counters.authCalls.Load() != 0 {
			t.Fatalf("auth requests = %d without a helper", counters.authCalls.Load())
		}
	})
	t.Run("no Xet descriptor", func(t *testing.T) {
		srv, counters := newXetDownloadHub(t, payload, nil)
		if err := runXetDownload(t, srv.URL, t.TempDir(), xetTestTransport(&fakeXetDriver{payload: payload})); err != nil {
			t.Fatalf("Download: %v", err)
		}
		if counters.resolveHead.Load() != 1 {
			t.Fatalf("metadata requests = %d, want 1", counters.resolveHead.Load())
		}
		if counters.authCalls.Load() != 0 {
			t.Fatalf("auth requests = %d without a Xet descriptor", counters.authCalls.Load())
		}
	})
}

// The seed the Hub grants is the one the driver receives, and it never reaches
// the log.
func TestDownloadXetAuthSeedReachesTheDriver(t *testing.T) {
	rawLog := installRawLogger(t)
	payload := []byte("seed reaches the driver")
	driver := &fakeXetDriver{payload: payload}
	counters, err := downloadXetAuthTest(t, nil, driver, "")
	if err != nil {
		t.Fatalf("Download: %v", err)
	}
	if len(driver.auths) != 1 {
		t.Fatalf("driver auth records = %d, want 1", len(driver.auths))
	}
	got := driver.auths[0]
	if got.casURL != counters.seed.casURL || got.token != counters.seed.token || got.expiresAt != counters.seed.expiry {
		t.Fatalf("driver auth = %+v, want the Hub's seed", got)
	}
	for _, secret := range xetAuthSecrets(got) {
		if strings.Contains(rawLog.String(), secret) {
			t.Errorf("the log carries %q: %s", secret, rawLog.String())
		}
	}
}

// The auth route request carries the Hub Authorization to the route's host.
func TestDownloadXetAuthCarriesHubAuthorization(t *testing.T) {
	const hubToken = "hf_hub_synthetic_TOKEN"
	counters, err := downloadXetAuthTest(t, nil, &fakeXetDriver{payload: []byte("xet auth route payload")}, hubToken)
	if err != nil {
		t.Fatalf("Download: %v", err)
	}
	auth, host := counters.recordedAuth()
	if len(auth) != 1 || auth[0] != "Bearer "+hubToken {
		t.Fatalf("auth request Authorization = %q, want the Hub bearer", auth)
	}
	if len(host) != 1 || host[0] == "" {
		t.Fatalf("auth request host = %q, want the route host", host)
	}
}

// The installed helper receives the exact seed over start_transfer, and the
// seed appears in no log record.
func TestInstalledXetHelperReceivesTheCASSeed(t *testing.T) {
	clearXetProxyEnv(t)
	// No embedded payload: a packed checkout must still launch the adjacent
	// fake helper, not its own embedded copy.
	withEmbeddedXetFiles(t, fstest.MapFS{})
	rawLog := installRawLogger(t)
	payload := []byte("installed helper seed payload")
	server, counters := newXetDownloadHub(t, payload, xetMetadataHeader(payload))
	helperDir := t.TempDir()
	_, marker := installFakeXetHelper(t, helperDir, "record_auth")
	withXetHelperSearchDir(t, helperDir)

	if err := runXetDownload(t, server.URL, t.TempDir(), nil); err != nil {
		t.Fatalf("Download: %v", err)
	}
	waitXetMarker(t, marker, "auth:")
	data, err := os.ReadFile(marker)
	if err != nil {
		t.Fatalf("read the helper marker: %v", err)
	}
	want := fmt.Sprintf("auth:%s|%s|%d", counters.seed.casURL, counters.seed.token, counters.seed.expiry)
	if !strings.Contains(string(data), want) {
		t.Fatalf("the helper did not receive the seed; marker: %s", data)
	}
	for _, secret := range []string{counters.seed.token, counters.seed.casURL} {
		if strings.Contains(rawLog.String(), secret) {
			t.Errorf("the log carries %q: %s", secret, rawLog.String())
		}
	}
}

// A transfer-supplied session is redacted everywhere: stderr capture, errors,
// formatting, argv and the helper environment.
func TestXetClientPerTransferAuthIsRedacted(t *testing.T) {
	rawLog := installRawLogger(t)
	client, _ := newFakeXetClient(t, "stderr_secret", func(o *xetHelperClientOptions) {
		o.Auth = xetAuthDescriptor{} // the transfer supplies the session
		o.StderrLimit = 512
	})
	auth := xetAuthDescriptor{
		casURL:    "https://cas-transfer.example.test/xet",
		token:     "hf_synthetic_TRANSFER_TOKEN_do_not_leak",
		expiresAt: time.Now().Add(time.Hour).Unix(),
	}
	req := fakeXetTransferRequest(t)
	req.Auth = auth
	err := client.Transfer(context.Background(), req, func(xetUnit) error { return nil })
	if err == nil {
		t.Fatal("expected the helper's error")
	}
	if closeErr := client.Close(context.Background()); closeErr != nil {
		t.Fatalf("close: %v", closeErr)
	}
	captured := client.stderrText()
	if !strings.Contains(captured, xetRedactedText) {
		t.Fatalf("stderr capture carries no redaction: %q", captured)
	}
	surfaces := map[string]string{
		"error":                 err.Error(),
		"formatted auth":        fmt.Sprintf("%v %+v %#v %s %q %d %x", req.Auth, req.Auth, req.Auth, req.Auth, req.Auth, req.Auth, req.Auth),
		"stderr":                captured,
		"log records":           rawLog.String(),
		"installed auth option": fmt.Sprintf("%v %+v %#v", client.opts.Auth, client.opts.Auth, client.opts.Auth),
	}
	client.mu.Lock()
	cmd := client.proc.cmd
	client.mu.Unlock()
	if cmd != nil {
		surfaces["argv"] = strings.Join(cmd.Args, " ")
		surfaces["environment"] = strings.Join(cmd.Env, " ")
	}
	for name, text := range surfaces {
		for _, secret := range []string{auth.token, auth.casURL} {
			if strings.Contains(text, secret) {
				t.Errorf("%s carries the auth value %q: %q", name, secret, text)
			}
		}
	}
}
