// Copyright 2025
// SPDX-License-Identifier: Apache-2.0

package hfdownloader

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

var (
	xetTestFileID    = strings.Repeat("ab", 32)
	xetTestCommit    = "deadbeefcafe"
	xetTestAuthRoute = "https://hub.example/api/models/owner/repo/xet-read-token/deadbeefcafe"

	// xetTestResolveURL is the pinned resolve request the test metadata is
	// served from; xetTestAuthRoute is bound to its origin.
	xetTestResolveURL = "https://hub.example/owner/repo/resolve/" + xetTestCommit + "/model.bin"

	// xetTestAuthPath is where the fake Hub serves the CAS seed.
	xetTestAuthPath = "/xet-read-token"

	// The synthetic CAS session the fake Hub grants. They are never real
	// credentials.
	fakeXetSeedCASURL = "https://cas.example.test/xet"
	fakeXetSeedToken  = "hf_synthetic_CAS_SEED_do_not_leak_9876543210"
)

// setXetMetadataHeaders writes the pinned resolve metadata headers of a
// Xet-backed file onto h.
func setXetMetadataHeaders(h http.Header, fileID, commit string, size int64, authRoute string) {
	h.Set(headerXetHash, fileID)
	h.Set(headerRepoCommit, commit)
	h.Set(headerXetLinkedSize, strconv.FormatInt(size, 10))
	h.Set(headerLink, fmt.Sprintf("<%s>; rel=%q", authRoute, xetAuthRel))
}

func TestParseXetFileDescriptor(t *testing.T) {
	base := func() http.Header {
		h := http.Header{}
		setXetMetadataHeaders(h, xetTestFileID, xetTestCommit, 4096, xetTestAuthRoute)
		return h
	}
	full := &xetFileDescriptor{
		fileID:        xetTestFileID,
		size:          4096,
		commit:        xetTestCommit,
		authRoute:     xetTestAuthRoute,
		resolveOrigin: xetOrigin(xetTestResolveURL),
	}

	tests := []struct {
		name   string
		mutate func(http.Header)
		pinned string
		want   *xetFileDescriptor
	}{
		{"direct metadata", func(http.Header) {}, xetTestCommit, full},
		{"unpinned commit is never capability", func(http.Header) {}, "", nil},
		{"uppercase hash is normalized", func(h http.Header) {
			h.Set(headerXetHash, strings.ToUpper(xetTestFileID))
		}, xetTestCommit, full},
		{"commit mismatch", func(h http.Header) {
			h.Set(headerRepoCommit, "feedface")
		}, xetTestCommit, nil},
		{"missing commit", func(h http.Header) {
			h.Del(headerRepoCommit)
		}, xetTestCommit, nil},
		{"missing hash", func(h http.Header) {
			h.Del(headerXetHash)
		}, xetTestCommit, nil},
		{"malformed hash", func(h http.Header) {
			h.Set(headerXetHash, "not-a-xet-hash")
		}, xetTestCommit, nil},
		{"short hex hash", func(h http.Header) {
			h.Set(headerXetHash, "abcd")
		}, xetTestCommit, nil},
		{"missing size", func(h http.Header) {
			h.Del(headerXetLinkedSize)
		}, xetTestCommit, nil},
		{"malformed size", func(h http.Header) {
			h.Set(headerXetLinkedSize, "many")
		}, xetTestCommit, nil},
		{"zero size", func(h http.Header) {
			h.Set(headerXetLinkedSize, "0")
		}, xetTestCommit, nil},
		{"missing auth route", func(h http.Header) {
			h.Del(headerLink)
		}, xetTestCommit, nil},
		{"malformed auth route", func(h http.Header) {
			h.Set(headerLink, `<not a url>; rel="xet-auth"`)
		}, xetTestCommit, nil},
		{"non-http auth route", func(h http.Header) {
			h.Set(headerLink, `<ftp://hub.example/token>; rel="xet-auth"`)
		}, xetTestCommit, nil},
		{"legacy refresh route fallback", func(h http.Header) {
			h.Del(headerLink)
			h.Set(headerXetRefreshRoute, xetTestAuthRoute)
		}, xetTestCommit, full},
		{"link is preferred over refresh route", func(h http.Header) {
			h.Set(headerXetRefreshRoute, "https://legacy.example/token")
		}, xetTestCommit, full},
		{"malformed link does not fall back to refresh route", func(h http.Header) {
			h.Set(headerLink, `<not a url>; rel="xet-auth"`)
			h.Set(headerXetRefreshRoute, xetTestAuthRoute)
		}, xetTestCommit, nil},
		{"unrelated link rel is skipped", func(h http.Header) {
			h.Set(headerLink, fmt.Sprintf(`<https://other.example/x>; rel="next", <%s>; rel="xet-auth"`, xetTestAuthRoute))
		}, xetTestCommit, full},
		{"rel with multiple relation types", func(h http.Header) {
			h.Set(headerLink, fmt.Sprintf(`<%s>; rel="xet-reconstruction-info xet-auth"`, xetTestAuthRoute))
		}, xetTestCommit, full},
		{"cross-origin https auth route", func(h http.Header) {
			h.Set(headerLink, `<https://evil.example/token>; rel="xet-auth"`)
		}, xetTestCommit, nil},
		{"scheme downgrade auth route", func(h http.Header) {
			h.Set(headerLink, `<http://hub.example/token>; rel="xet-auth"`)
		}, xetTestCommit, nil},
		{"different port auth route", func(h http.Header) {
			h.Set(headerLink, `<https://hub.example:8443/token>; rel="xet-auth"`)
		}, xetTestCommit, nil},
		{"userinfo auth route", func(h http.Header) {
			h.Set(headerLink, `<https://user:secret@hub.example/token>; rel="xet-auth"`)
		}, xetTestCommit, nil},
		{"cross-origin refresh route fallback", func(h http.Header) {
			h.Del(headerLink)
			h.Set(headerXetRefreshRoute, "https://evil.example/token")
		}, xetTestCommit, nil},
	}
	// Routes that are not literally xetTestAuthRoute but are still trusted are
	// expressed separately to keep the table's want values literal.
	t.Run("comma inside auth URL does not split the link", func(t *testing.T) {
		route := "https://hub.example/token?a=1,2"
		h := base()
		h.Set(headerLink, fmt.Sprintf(`<%s>; rel="xet-auth", <https://other.example/x>; rel="next"`, route))
		got := parseXetFileDescriptor(h, xetTestResolveURL, xetTestCommit, 4096)
		if got == nil || got.authRoute != route {
			t.Fatalf("auth route = %+v, want %q", got, route)
		}
	})
	t.Run("same-origin https with a default port and mixed-case host", func(t *testing.T) {
		route := "https://HUB.example:443/token"
		h := base()
		h.Set(headerLink, fmt.Sprintf(`<%s>; rel="xet-auth"`, route))
		got := parseXetFileDescriptor(h, xetTestResolveURL, xetTestCommit, 4096)
		if got == nil || got.authRoute != route {
			t.Fatalf("auth route = %+v, want %q", got, route)
		}
	})
	t.Run("custom endpoint trusts its own origin", func(t *testing.T) {
		resolveURL := "https://mirror.example/owner/repo/resolve/" + xetTestCommit + "/model.bin"
		route := "https://mirror.example/token"
		h := base()
		h.Set(headerLink, fmt.Sprintf(`<%s>; rel="xet-auth"`, route))
		got := parseXetFileDescriptor(h, resolveURL, xetTestCommit, 4096)
		if got == nil || got.authRoute != route {
			t.Fatalf("auth route = %+v, want %q", got, route)
		}
	})
	t.Run("custom endpoint rejects the standard Hub route", func(t *testing.T) {
		resolveURL := "https://mirror.example/owner/repo/resolve/" + xetTestCommit + "/model.bin"
		h := base()
		h.Set(headerLink, `<https://huggingface.co/token>; rel="xet-auth"`)
		if got := parseXetFileDescriptor(h, resolveURL, xetTestCommit, 4096); got != nil {
			t.Fatalf("descriptor = %+v, want nil for the standard Hub route on a custom endpoint", got)
		}
	})
	t.Run("standard Hub rejects a custom endpoint route", func(t *testing.T) {
		resolveURL := "https://huggingface.co/owner/repo/resolve/" + xetTestCommit + "/model.bin"
		h := base()
		h.Set(headerLink, `<https://mirror.example/token>; rel="xet-auth"`)
		if got := parseXetFileDescriptor(h, resolveURL, xetTestCommit, 4096); got != nil {
			t.Fatalf("descriptor = %+v, want nil for a custom route on the standard Hub", got)
		}
	})
	t.Run("loopback http test endpoint", func(t *testing.T) {
		resolveURL := "http://127.0.0.1:8080/owner/repo/resolve/" + xetTestCommit + "/model.bin"
		route := "http://127.0.0.1:8080/token"
		h := base()
		h.Set(headerLink, fmt.Sprintf(`<%s>; rel="xet-auth"`, route))
		got := parseXetFileDescriptor(h, resolveURL, xetTestCommit, 4096)
		if got == nil || got.authRoute != route {
			t.Fatalf("auth route = %+v, want %q", got, route)
		}
	})
	t.Run("planned size mismatch is not Xet", func(t *testing.T) {
		if got := parseXetFileDescriptor(base(), xetTestResolveURL, xetTestCommit, 8192); got != nil {
			t.Fatalf("descriptor = %+v, want nil for a size mismatch", got)
		}
	})
	t.Run("unknown planned size is not Xet", func(t *testing.T) {
		if got := parseXetFileDescriptor(base(), xetTestResolveURL, xetTestCommit, 0); got != nil {
			t.Fatalf("descriptor = %+v, want nil when the planned size is unknown", got)
		}
	})

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h := base()
			tt.mutate(h)
			got := parseXetFileDescriptor(h, xetTestResolveURL, tt.pinned, 4096)
			if tt.want == nil {
				if got != nil {
					t.Fatalf("descriptor = %+v, want nil", got)
				}
				return
			}
			if got == nil {
				t.Fatal("descriptor = nil, want a usable descriptor")
			}
			if *got != *tt.want {
				t.Fatalf("descriptor = %+v, want %+v", *got, *tt.want)
			}
		})
	}
}

func TestDiscoverXetFileDescriptor(t *testing.T) {
	t.Run("direct 200 form", func(t *testing.T) {
		var requests atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			requests.Add(1)
			if r.Method != http.MethodHead {
				t.Errorf("method = %s, want HEAD", r.Method)
			}
			if got := r.Header.Get("Accept"); got != xetFileInfoAccept {
				t.Errorf("Accept = %q, want %q", got, xetFileInfoAccept)
			}
			if got := r.Header.Get("Accept-Encoding"); got != "identity" {
				t.Errorf("Accept-Encoding = %q, want identity", got)
			}
			if got := r.Header.Get("Authorization"); got != "Bearer tok" {
				t.Errorf("Authorization = %q, want bearer token", got)
			}
			setXetMetadataHeaders(w.Header(), xetTestFileID, xetTestCommit, 1234, "http://"+r.Host+xetTestAuthPath)
			w.WriteHeader(http.StatusOK)
		}))
		defer srv.Close()

		desc, err := discoverXetFileDescriptor(context.Background(), srv.Client(), "tok", srv.URL+"/resolve", xetTestCommit, 1234)
		if err != nil || desc == nil {
			t.Fatalf("discover = %+v, %v; want a descriptor", desc, err)
		}
		if wantRoute := srv.URL + xetTestAuthPath; desc.fileID != xetTestFileID || desc.size != 1234 || desc.commit != xetTestCommit || desc.authRoute != wantRoute {
			t.Fatalf("descriptor = %+v", *desc)
		}
		if got := requests.Load(); got != 1 {
			t.Fatalf("metadata requests = %d, want exactly 1", got)
		}
	})

	t.Run("legacy 302 form without following the CDN redirect", func(t *testing.T) {
		var cdnHits atomic.Int32
		cdn := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			cdnHits.Add(1)
			w.WriteHeader(http.StatusOK)
		}))
		defer cdn.Close()
		var requests atomic.Int32
		hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			requests.Add(1)
			setXetMetadataHeaders(w.Header(), xetTestFileID, xetTestCommit, 4321, "http://"+r.Host+xetTestAuthPath)
			w.Header().Set("Location", cdn.URL+"/blob")
			w.WriteHeader(http.StatusFound)
		}))
		defer hub.Close()

		desc, err := discoverXetFileDescriptor(context.Background(), hub.Client(), "", hub.URL+"/resolve", xetTestCommit, 4321)
		if err != nil || desc == nil {
			t.Fatalf("discover = %+v, %v; want a descriptor from the 302 headers", desc, err)
		}
		if desc.size != 4321 {
			t.Fatalf("size = %d, want 4321", desc.size)
		}
		if got := requests.Load(); got != 1 {
			t.Fatalf("metadata requests = %d, want exactly 1", got)
		}
		if got := cdnHits.Load(); got != 0 {
			t.Fatalf("CDN redirect followed %d times, want 0", got)
		}
	})

	t.Run("plain LFS resolve has no Xet metadata", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("ETag", `"etag"`)
			w.WriteHeader(http.StatusOK)
		}))
		defer srv.Close()
		desc, err := discoverXetFileDescriptor(context.Background(), srv.Client(), "", srv.URL+"/resolve", xetTestCommit, 1)
		if desc != nil || err != nil {
			t.Fatalf("discover = %+v, %v; want no capability and no error", desc, err)
		}
	})

	t.Run("custom endpoint without the metadata endpoint", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusMethodNotAllowed)
		}))
		defer srv.Close()
		desc, err := discoverXetFileDescriptor(context.Background(), srv.Client(), "", srv.URL+"/resolve", xetTestCommit, 1)
		if desc != nil || err != nil {
			t.Fatalf("discover = %+v, %v; want no capability and no error", desc, err)
		}
	})

	t.Run("authentication reject is not Xet capability", func(t *testing.T) {
		// The metadata probe establishes no transfer capability: the ordinary
		// payload request reports its own authorization error authoritatively,
		// and the trusted CAS auth route keeps its reject hard (xet_auth.go).
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusUnauthorized)
		}))
		defer srv.Close()
		desc, err := discoverXetFileDescriptor(context.Background(), srv.Client(), "", srv.URL+"/resolve", xetTestCommit, 1)
		if desc != nil || err != nil {
			t.Fatalf("discover = %+v, %v; want no capability and no error", desc, err)
		}
	})

	t.Run("caller cancellation surfaces", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		desc, err := discoverXetFileDescriptor(ctx, http.DefaultClient, "", "http://127.0.0.1:1/resolve", xetTestCommit, 1)
		if desc != nil || !errors.Is(err, context.Canceled) {
			t.Fatalf("discover = %+v, %v; want nil descriptor and context.Canceled", desc, err)
		}
	})

	t.Run("internal metadata timeout is a capability miss", func(t *testing.T) {
		orig := xetMetadataTimeout
		xetMetadataTimeout = 50 * time.Millisecond
		t.Cleanup(func() { xetMetadataTimeout = orig })

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			<-r.Context().Done()
		}))
		defer srv.Close()

		start := time.Now()
		desc, err := discoverXetFileDescriptor(context.Background(), srv.Client(), "", srv.URL+"/resolve", xetTestCommit, 1)
		if desc != nil || err != nil {
			t.Fatalf("discover = %+v, %v; want no capability and no error", desc, err)
		}
		if elapsed := time.Since(start); elapsed > 5*time.Second {
			t.Fatalf("metadata request was not bounded: %s", elapsed)
		}
	})
}

func TestSelectTransferBackend(t *testing.T) {
	valid := &xetFileDescriptor{
		fileID:        xetTestFileID,
		size:          32,
		commit:        xetTestCommit,
		authRoute:     xetTestAuthRoute,
		resolveOrigin: xetOrigin(xetTestResolveURL),
	}
	tests := []struct {
		name       string
		desc       *xetFileDescriptor
		pinned     string
		expected   int64
		capability xetHelperCapability
		want       transferBackend
	}{
		{"valid metadata and compatible helper", valid, xetTestCommit, 32, xetHelperCompatible, transferBackendXet},
		{"helper unavailable", valid, xetTestCommit, 32, xetHelperUnavailable, transferBackendHTTP},
		{"helper incompatible", valid, xetTestCommit, 32, xetHelperIncompatible, transferBackendHTTP},
		{"no descriptor", nil, xetTestCommit, 32, xetHelperCompatible, transferBackendHTTP},
		{"commit mismatch", valid, "feedface", 32, xetHelperCompatible, transferBackendHTTP},
		{"no pinned commit", valid, "", 32, xetHelperCompatible, transferBackendHTTP},
		{"planned size mismatch", valid, xetTestCommit, 64, xetHelperCompatible, transferBackendHTTP},
		{"unknown planned size", valid, xetTestCommit, 0, xetHelperCompatible, transferBackendHTTP},
		{"invalid descriptor", &xetFileDescriptor{fileID: xetTestFileID, size: 32, commit: xetTestCommit}, xetTestCommit, 32, xetHelperCompatible, transferBackendHTTP},
		{"cross-origin auth route", &xetFileDescriptor{
			fileID:        xetTestFileID,
			size:          32,
			commit:        xetTestCommit,
			authRoute:     "https://evil.example/token",
			resolveOrigin: xetOrigin(xetTestResolveURL),
		}, xetTestCommit, 32, xetHelperCompatible, transferBackendHTTP},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := selectTransferBackend(tt.desc, tt.pinned, tt.expected, tt.capability); got != tt.want {
				t.Fatalf("selectTransferBackend = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestChooseXetBackend(t *testing.T) {
	newMetadataServer := func(t *testing.T, metadata bool) (*httptest.Server, *atomic.Int32) {
		t.Helper()
		var heads atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodHead {
				heads.Add(1)
			}
			if metadata {
				setXetMetadataHeaders(w.Header(), xetTestFileID, xetTestCommit, 64, "http://"+r.Host+xetTestAuthPath)
			}
			w.WriteHeader(http.StatusOK)
		}))
		t.Cleanup(srv.Close)
		return srv, &heads
	}

	t.Run("nil probe keeps HTTP and makes no request", func(t *testing.T) {
		srv, heads := newMetadataServer(t, true)
		backend, desc, err := chooseXetBackend(context.Background(), srv.Client(), "", srv.URL, xetTestCommit, 64, nil)
		if backend != transferBackendHTTP || desc != nil || err != nil {
			t.Fatalf("choose = %v, %+v, %v", backend, desc, err)
		}
		if heads.Load() != 0 {
			t.Fatalf("metadata requests = %d, want 0", heads.Load())
		}
	})

	t.Run("unavailable helper keeps HTTP and makes no request", func(t *testing.T) {
		srv, heads := newMetadataServer(t, true)
		probe := func(context.Context) (xetHelperCapability, error) { return xetHelperUnavailable, nil }
		backend, desc, err := chooseXetBackend(context.Background(), srv.Client(), "", srv.URL, xetTestCommit, 64, probe)
		if backend != transferBackendHTTP || desc != nil || err != nil {
			t.Fatalf("choose = %v, %+v, %v", backend, desc, err)
		}
		if heads.Load() != 0 {
			t.Fatalf("metadata requests = %d, want 0", heads.Load())
		}
	})

	t.Run("incompatible helper keeps HTTP and makes no request", func(t *testing.T) {
		srv, heads := newMetadataServer(t, true)
		probe := func(context.Context) (xetHelperCapability, error) { return xetHelperIncompatible, nil }
		backend, desc, err := chooseXetBackend(context.Background(), srv.Client(), "", srv.URL, xetTestCommit, 64, probe)
		if backend != transferBackendHTTP || desc != nil || err != nil {
			t.Fatalf("choose = %v, %+v, %v", backend, desc, err)
		}
		if heads.Load() != 0 {
			t.Fatalf("metadata requests = %d, want 0", heads.Load())
		}
	})

	t.Run("compatible helper and metadata select Xet", func(t *testing.T) {
		srv, heads := newMetadataServer(t, true)
		probe := func(context.Context) (xetHelperCapability, error) { return xetHelperCompatible, nil }
		backend, desc, err := chooseXetBackend(context.Background(), srv.Client(), "", srv.URL, xetTestCommit, 64, probe)
		if backend != transferBackendXet || desc == nil || err != nil {
			t.Fatalf("choose = %v, %+v, %v", backend, desc, err)
		}
		if heads.Load() != 1 {
			t.Fatalf("metadata requests = %d, want 1", heads.Load())
		}
	})

	t.Run("compatible helper without metadata keeps HTTP", func(t *testing.T) {
		srv, _ := newMetadataServer(t, false)
		probe := func(context.Context) (xetHelperCapability, error) { return xetHelperCompatible, nil }
		backend, desc, err := chooseXetBackend(context.Background(), srv.Client(), "", srv.URL, xetTestCommit, 64, probe)
		if backend != transferBackendHTTP || desc != nil || err != nil {
			t.Fatalf("choose = %v, %+v, %v", backend, desc, err)
		}
	})

	t.Run("metadata size mismatch keeps HTTP without error", func(t *testing.T) {
		srv, heads := newMetadataServer(t, true)
		probe := func(context.Context) (xetHelperCapability, error) { return xetHelperCompatible, nil }
		backend, desc, err := chooseXetBackend(context.Background(), srv.Client(), "", srv.URL, xetTestCommit, 65, probe)
		if backend != transferBackendHTTP || desc != nil || err != nil {
			t.Fatalf("choose = %v, %+v, %v; want HTTP fallback on a size mismatch", backend, desc, err)
		}
		if heads.Load() != 1 {
			t.Fatalf("metadata requests = %d, want 1", heads.Load())
		}
	})

	t.Run("probe error is not converted into HTTP fallback", func(t *testing.T) {
		srv, heads := newMetadataServer(t, true)
		integrity := errors.New("xet integrity: reconstructed size mismatch")
		probe := func(context.Context) (xetHelperCapability, error) { return xetHelperUnavailable, integrity }
		backend, desc, err := chooseXetBackend(context.Background(), srv.Client(), "", srv.URL, xetTestCommit, 64, probe)
		if backend != transferBackendHTTP || desc != nil || !errors.Is(err, integrity) {
			t.Fatalf("choose = %v, %+v, %v; want the probe error preserved", backend, desc, err)
		}
		if heads.Load() != 0 {
			t.Fatalf("metadata requests = %d, want 0", heads.Load())
		}
	})
}

// xetHubSeed is the CAS session the fake Hub's auth route grants by default.
type xetHubSeed struct {
	casURL string
	token  string
	expiry int64
}

// xetHubCounters observes which requests a Download test hub receives.
type xetHubCounters struct {
	resolveHead atomic.Int32
	resolveGet  atomic.Int32
	// authCalls counts requests to the Xet auth route.
	authCalls atomic.Int32

	// seed is served by the default auth route.
	seed xetHubSeed

	mu       sync.Mutex
	ranges   []string
	authAuth []string
	authHost []string
}

// recordRange keeps the Range headers of payload GETs, in order.
func (c *xetHubCounters) recordRange(r *http.Request) {
	rng := r.Header.Get("Range")
	if rng == "" {
		return
	}
	c.mu.Lock()
	c.ranges = append(c.ranges, rng)
	c.mu.Unlock()
}

// recordedRanges returns an independent copy of the recorded Range headers.
func (c *xetHubCounters) recordedRanges() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]string(nil), c.ranges...)
}

// recordAuth keeps the Authorization header and Host of every auth request.
func (c *xetHubCounters) recordAuth(r *http.Request) {
	c.mu.Lock()
	c.authAuth = append(c.authAuth, r.Header.Get("Authorization"))
	c.authHost = append(c.authHost, r.Host)
	c.mu.Unlock()
}

// recordedAuth returns independent copies of the recorded auth requests.
func (c *xetHubCounters) recordedAuth() (auth, host []string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]string(nil), c.authAuth...), append([]string(nil), c.authHost...)
}

// xetHubFile is one repository file served by the Xet test hub: its payload
// and the resolve metadata a HEAD carries for it (nil means no Xet metadata).
// headStatus and getStatus override the resolve HEAD/GET status (0 serves the
// metadata / payload), modelling a mirror that rejects only part of the route.
type xetHubFile struct {
	path       string
	payload    []byte
	metadata   http.Header
	headStatus int
	getStatus  int
}

// newXetDownloadHub serves a one-file LFS repository whose resolve endpoint
// answers HEAD with metadata (when non-nil) and GET with payload. A Xet auth
// route in the metadata is rewritten to this server, which serves the default
// CAS seed, so Xet selection exercises a real auth round trip.
func newXetDownloadHub(t *testing.T, payload []byte, metadata http.Header) (*httptest.Server, *xetHubCounters) {
	t.Helper()
	return newXetDownloadHubAuth(t, payload, metadata, nil)
}

// newXetDownloadHubAuth is newXetDownloadHub with an override for the auth
// route handler; nil serves the default seed.
func newXetDownloadHubAuth(t *testing.T, payload []byte, metadata http.Header, authHandler http.HandlerFunc) (*httptest.Server, *xetHubCounters) {
	t.Helper()
	return newXetDownloadHubFiles(t, []xetHubFile{{path: "model.bin", payload: payload, metadata: metadata}}, authHandler)
}

// xetResolveFilePath extracts the repository-relative path of a
// /<repo>/resolve/<revision>/<path> request.
func xetResolveFilePath(urlPath string) string {
	const marker = "/resolve/"
	i := strings.Index(urlPath, marker)
	if i < 0 {
		return ""
	}
	rest := urlPath[i+len(marker):]
	j := strings.IndexByte(rest, '/')
	if j < 0 {
		return ""
	}
	rel, err := url.PathUnescape(rest[j+1:])
	if err != nil {
		return ""
	}
	return rel
}

// newXetDownloadHubFiles is the shared multi-file Xet hub: the tree lists
// every file in order, and each resolve request is answered for its own file
// (HEAD metadata, GET payload). Every other endpoint behaves as
// newXetDownloadHubAuth documents.
func newXetDownloadHubFiles(t *testing.T, files []xetHubFile, authHandler http.HandlerFunc) (*httptest.Server, *xetHubCounters) {
	t.Helper()
	counters := &xetHubCounters{seed: xetHubSeed{
		casURL: fakeXetSeedCASURL,
		token:  fakeXetSeedToken,
		expiry: time.Now().Add(time.Hour).Unix(),
	}}
	byPath := make(map[string]xetHubFile, len(files))
	nodes := make([]string, 0, len(files))
	for _, f := range files {
		sha := singleTestSHA(f.payload)
		nodes = append(nodes, fmt.Sprintf(`{"type":"file","path":%q,"size":%d,"lfs":{"oid":%q,"size":%d,"sha256":%q}}`,
			f.path, len(f.payload), sha, len(f.payload), sha))
		byPath[f.path] = f
	}
	nodeList := "[" + strings.Join(nodes, ",") + "]"
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/revision/main"):
			_, _ = w.Write([]byte(fmt.Sprintf(`{"sha":%q}`, xetTestCommit)))
		case strings.Contains(r.URL.Path, "/tree/"):
			_, _ = w.Write([]byte(nodeList))
		case strings.HasSuffix(r.URL.Path, xetTestAuthPath):
			counters.authCalls.Add(1)
			counters.recordAuth(r)
			if authHandler != nil {
				authHandler(w, r)
				return
			}
			w.Header().Set(headerXetCASURL, counters.seed.casURL)
			w.Header().Set(headerXetAccessToken, counters.seed.token)
			w.Header().Set(headerXetTokenExpiry, strconv.FormatInt(counters.seed.expiry, 10))
			w.WriteHeader(http.StatusOK)
		case strings.Contains(r.URL.Path, "/resolve/"):
			file, ok := byPath[xetResolveFilePath(r.URL.Path)]
			if !ok {
				http.NotFound(w, r)
				return
			}
			if r.Method == http.MethodHead {
				counters.resolveHead.Add(1)
				if file.headStatus != 0 {
					w.WriteHeader(file.headStatus)
					return
				}
				served := file.metadata.Clone()
				rewriteXetAuthRoute(served, srv.URL+xetTestAuthPath)
				for name, values := range served {
					for _, value := range values {
						w.Header().Add(name, value)
					}
				}
				w.WriteHeader(http.StatusOK)
				return
			}
			if r.Header.Get("X-HFDesk-Addressing-Probe") != "1" {
				counters.resolveGet.Add(1)
			}
			if file.getStatus != 0 {
				w.WriteHeader(file.getStatus)
				return
			}
			counters.recordRange(r)
			http.ServeContent(w, r, "", time.Time{}, bytes.NewReader(file.payload))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return srv, counters
}

// rewriteXetAuthRoute points the metadata's Xet auth route at the test Hub so
// selection reaches a served seed instead of an external host.
func rewriteXetAuthRoute(h http.Header, route string) {
	if h == nil {
		return
	}
	if len(h.Values(headerLink)) > 0 {
		var links []string
		for _, line := range h.Values(headerLink) {
			for _, lv := range splitLinkValues(line) {
				if linkRelMatches(lv.params, xetAuthRel) {
					links = append(links, fmt.Sprintf("<%s>; rel=%q", route, xetAuthRel))
				} else {
					links = append(links, fmt.Sprintf("<%s>;%s", lv.target, lv.params))
				}
			}
		}
		h.Del(headerLink)
		for _, link := range links {
			h.Add(headerLink, link)
		}
	}
	if h.Get(headerXetRefreshRoute) != "" {
		h.Set(headerXetRefreshRoute, route)
	}
}

func runXetDownload(t *testing.T, endpoint, out string, xet *xetTransport) error {
	t.Helper()
	return Download(context.Background(), Job{Repo: "owner/repo", Revision: "main"}, Settings{
		OutputDir:    out,
		OwnershipDir: t.TempDir(),
		Endpoint:     endpoint,
		Verify:       "size",
		xet:          xet,
	}, nil)
}

// xetDriverFunc adapts a function to xetTransferDriver in tests.
type xetDriverFunc func(ctx context.Context, req xetTransferRequest, completed func(xetUnit) error) error

func (f xetDriverFunc) Transfer(ctx context.Context, req xetTransferRequest, completed func(xetUnit) error) error {
	return f(ctx, req, completed)
}

func TestDownloadXetTransportBoundary(t *testing.T) {
	payload := []byte("xet transport boundary payload")
	metadata := func() http.Header {
		h := http.Header{}
		setXetMetadataHeaders(h, xetTestFileID, xetTestCommit, int64(len(payload)), xetTestAuthRoute)
		return h
	}

	t.Run("no injected helper keeps the HTTP path", func(t *testing.T) {
		srv, counters := newXetDownloadHub(t, payload, metadata())
		out := t.TempDir()
		if err := runXetDownload(t, srv.URL, out, nil); err != nil {
			t.Fatalf("Download: %v", err)
		}
		if counters.resolveHead.Load() != 0 {
			t.Fatalf("metadata requests = %d, want 0 without a helper", counters.resolveHead.Load())
		}
		if counters.resolveGet.Load() == 0 {
			t.Fatal("HTTP payload was never requested")
		}
		got, err := os.ReadFile(filepath.Join(out, "owner", "repo", "model.bin"))
		if err != nil || !bytes.Equal(got, payload) {
			t.Fatalf("downloaded file = %q, %v", got, err)
		}
	})

	t.Run("compatible helper transfers through the injected driver", func(t *testing.T) {
		srv, counters := newXetDownloadHub(t, payload, metadata())
		out := t.TempDir()
		driver := &fakeXetDriver{payload: payload}
		xet := &xetTransport{
			probe:  func(context.Context) (xetHelperCapability, error) { return xetHelperCompatible, nil },
			driver: driver,
		}
		if err := runXetDownload(t, srv.URL, out, xet); err != nil {
			t.Fatalf("Download: %v", err)
		}
		if counters.resolveHead.Load() != 1 {
			t.Fatalf("metadata requests = %d, want 1", counters.resolveHead.Load())
		}
		if counters.resolveGet.Load() != 0 {
			t.Fatalf("HTTP payload requests = %d, want 0 when the Xet driver ran", counters.resolveGet.Load())
		}
		if len(driver.requests) != 1 {
			t.Fatalf("driver calls = %d, want 1", len(driver.requests))
		}
		gotDesc := driver.descs[0]
		if gotDesc.fileID != xetTestFileID || gotDesc.commit != xetTestCommit || gotDesc.authRoute != srv.URL+xetTestAuthPath || gotDesc.size != int64(len(payload)) {
			t.Fatalf("descriptor handed to the driver = %+v", gotDesc)
		}
		got, err := os.ReadFile(filepath.Join(out, "owner", "repo", "model.bin"))
		if err != nil || !bytes.Equal(got, payload) {
			t.Fatalf("downloaded file = %q, %v", got, err)
		}
	})

	t.Run("metadata size mismatch keeps the HTTP path", func(t *testing.T) {
		mismatched := http.Header{}
		setXetMetadataHeaders(mismatched, xetTestFileID, xetTestCommit, int64(len(payload))+1, xetTestAuthRoute)
		srv, counters := newXetDownloadHub(t, payload, mismatched)
		out := t.TempDir()
		var transferCalls int
		xet := &xetTransport{
			probe: func(context.Context) (xetHelperCapability, error) { return xetHelperCompatible, nil },
			driver: xetDriverFunc(func(context.Context, xetTransferRequest, func(xetUnit) error) error {
				transferCalls++
				return errors.New("xet transfer must not run for inconsistent metadata")
			}),
		}
		if err := runXetDownload(t, srv.URL, out, xet); err != nil {
			t.Fatalf("Download: %v", err)
		}
		if counters.resolveHead.Load() != 1 {
			t.Fatalf("metadata requests = %d, want 1", counters.resolveHead.Load())
		}
		if counters.resolveGet.Load() == 0 {
			t.Fatal("HTTP payload was never requested after the size mismatch")
		}
		if transferCalls != 0 {
			t.Fatalf("transfer calls = %d, want 0", transferCalls)
		}
		got, err := os.ReadFile(filepath.Join(out, "owner", "repo", "model.bin"))
		if err != nil || !bytes.Equal(got, payload) {
			t.Fatalf("downloaded file = %q, %v", got, err)
		}
	})

	t.Run("skipped file performs no metadata discovery", func(t *testing.T) {
		srv, counters := newXetDownloadHub(t, payload, metadata())
		out := t.TempDir()
		base, err := DestinationBase(out, "owner/repo")
		if err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(base, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(base, "model.bin"), payload, 0o644); err != nil {
			t.Fatal(err)
		}
		var probeCalls, transferCalls int
		xet := &xetTransport{
			probe: func(context.Context) (xetHelperCapability, error) {
				probeCalls++
				return xetHelperCompatible, nil
			},
			driver: xetDriverFunc(func(context.Context, xetTransferRequest, func(xetUnit) error) error {
				transferCalls++
				return nil
			}),
		}
		var events []ProgressEvent
		err = Download(context.Background(), Job{Repo: "owner/repo", Revision: "main"}, Settings{
			OutputDir:    out,
			OwnershipDir: t.TempDir(),
			Endpoint:     srv.URL,
			Verify:       "size",
			xet:          xet,
		}, func(ev ProgressEvent) { events = append(events, ev) })
		if err != nil {
			t.Fatalf("Download: %v", err)
		}
		if counters.resolveHead.Load() != 0 || counters.resolveGet.Load() != 0 {
			t.Fatalf("resolve requests = head %d, get %d; want none for a skipped file", counters.resolveHead.Load(), counters.resolveGet.Load())
		}
		if probeCalls != 0 || transferCalls != 0 {
			t.Fatalf("probe/transfer calls = %d/%d, want 0/0", probeCalls, transferCalls)
		}
		var skipped bool
		for _, ev := range events {
			if ev.Event == "file_done" && strings.HasPrefix(ev.Message, "skip") {
				skipped = true
			}
			if ev.Event == "file_start" {
				t.Fatalf("skipped file started a transfer: %+v", ev)
			}
		}
		if !skipped {
			t.Fatal("no skip event emitted")
		}
	})

	t.Run("metadata authentication reject keeps the HTTP route", func(t *testing.T) {
		// The mirror rejects only the Xet metadata HEAD; the ordinary payload
		// GET succeeds, so the file completes over HTTP with no Xet work. The
		// payload request is the authoritative auth check.
		sha := singleTestSHA(payload)
		var resolveGets atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch {
			case strings.HasSuffix(r.URL.Path, "/revision/main"):
				_, _ = w.Write([]byte(fmt.Sprintf(`{"sha":%q}`, xetTestCommit)))
			case strings.Contains(r.URL.Path, "/tree/"):
				_, _ = w.Write([]byte(fmt.Sprintf(
					`[{"type":"file","path":"model.bin","size":%d,"lfs":{"oid":%q,"size":%d,"sha256":%q}}]`,
					len(payload), sha, len(payload), sha)))
			case strings.Contains(r.URL.Path, "/resolve/"):
				if r.Method == http.MethodHead {
					w.WriteHeader(http.StatusUnauthorized)
					return
				}
				if r.Header.Get("X-HFDesk-Addressing-Probe") != "1" {
					resolveGets.Add(1)
				}
				http.ServeContent(w, r, "", time.Time{}, bytes.NewReader(payload))
			default:
				http.NotFound(w, r)
			}
		}))
		defer srv.Close()

		var transfers int
		xet := &xetTransport{
			probe: func(context.Context) (xetHelperCapability, error) { return xetHelperCompatible, nil },
			driver: xetDriverFunc(func(context.Context, xetTransferRequest, func(xetUnit) error) error {
				transfers++
				return nil
			}),
		}
		out := t.TempDir()
		if err := runXetDownload(t, srv.URL, out, xet); err != nil {
			t.Fatalf("Download: %v", err)
		}
		if transfers != 0 {
			t.Fatalf("transfer calls = %d, want 0: the metadata reject establishes no Xet capability", transfers)
		}
		if resolveGets.Load() == 0 {
			t.Fatal("the ordinary payload request never ran")
		}
		got, err := os.ReadFile(filepath.Join(out, "owner", "repo", "model.bin"))
		if err != nil || !bytes.Equal(got, payload) {
			t.Fatalf("downloaded file = %q, %v", got, err)
		}
	})
}

// A mirror may reject the optional Xet metadata probe while serving the
// ordinary payload: the reject establishes no Xet capability, so the HTTP
// route stays available and the payload's own authorization error is
// authoritative. The trusted CAS auth route keeps its reject hard.
func TestXetMetadataProbeRejectKeepsHTTP(t *testing.T) {
	payload := []byte("mirror payload that the metadata HEAD does not describe")
	metadata := xetMetadataHeader(payload)
	rejectAuth := func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusUnauthorized) }

	tests := []struct {
		name        string
		headStatus  int
		getStatus   int
		authHandler http.HandlerFunc
		wantErr     error
		wantHTTP    bool
		wantDriver  bool
	}{
		{"metadata HEAD 403 with a working payload completes over HTTP", http.StatusForbidden, 0, nil, nil, true, false},
		{"metadata HEAD 403 and payload 401 surfaces the payload auth error", http.StatusForbidden, http.StatusUnauthorized, nil, ErrUnauthorized, true, false},
		{"auth route 401 stays hard after capability", 0, 0, rejectAuth, ErrUnauthorized, false, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			srv, counters := newXetDownloadHubFiles(t, []xetHubFile{{
				path:       "model.bin",
				payload:    payload,
				metadata:   metadata,
				headStatus: tt.headStatus,
				getStatus:  tt.getStatus,
			}}, tt.authHandler)
			out := t.TempDir()
			driver := &fakeXetDriver{payload: payload}
			err := runXetDownload(t, srv.URL, out, xetTestTransport(driver))
			if tt.wantErr != nil {
				if !errors.Is(err, tt.wantErr) {
					t.Fatalf("Download error = %v, want %v", err, tt.wantErr)
				}
			} else if err != nil {
				t.Fatalf("Download: %v", err)
			}
			if got := counters.resolveHead.Load(); got != 1 {
				t.Fatalf("metadata requests = %d, want exactly 1", got)
			}
			if got := counters.resolveGet.Load() > 0; got != tt.wantHTTP {
				t.Fatalf("HTTP payload ran = %v, want %v", got, tt.wantHTTP)
			}
			if got := len(driver.requests) > 0; got != tt.wantDriver {
				t.Fatalf("Xet driver ran = %v, want %v", got, tt.wantDriver)
			}
			if tt.wantHTTP && tt.getStatus == 0 {
				got, rerr := os.ReadFile(filepath.Join(out, "owner", "repo", "model.bin"))
				if rerr != nil || !bytes.Equal(got, payload) {
					t.Fatalf("downloaded file = %q, %v", got, rerr)
				}
			}
		})
	}
}

// TestDownloadDisableXet guards the explicit opt-out: its zero value keeps the
// capability-gated selection, while a disabled run performs no Xet work at all
// - no helper discovery, no capability probe, no metadata request - and still
// downloads the file over HTTP.
func TestDownloadDisableXet(t *testing.T) {
	payload := []byte("xet opt-out payload")
	metadata := http.Header{}
	setXetMetadataHeaders(metadata, xetTestFileID, xetTestCommit, int64(len(payload)), xetTestAuthRoute)

	tests := []struct {
		name         string
		disable      bool
		wantProbe    int
		wantMetadata int32
		wantTransfer int
	}{
		{
			name:         "zero value keeps the capability-gated selection",
			wantProbe:    1,
			wantMetadata: 1,
			wantTransfer: 1,
		},
		{
			name:    "disabled performs no Xet work and stays on HTTP",
			disable: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			srv, counters := newXetDownloadHub(t, payload, metadata)
			out := t.TempDir()
			var probeCalls int
			driver := &fakeXetDriver{payload: payload}
			xet := &xetTransport{
				probe: func(context.Context) (xetHelperCapability, error) {
					probeCalls++
					return xetHelperCompatible, nil
				},
				driver: driver,
			}
			if tt.disable {
				// A disabled run must not even look for the installed helper.
				original := xetHelperSearchDir
				xetHelperSearchDir = func() (string, error) {
					t.Error("xet helper discovery ran despite DisableXet")
					return "", errors.New("helper discovery must not run")
				}
				t.Cleanup(func() { xetHelperSearchDir = original })
			}
			err := Download(context.Background(), Job{Repo: "owner/repo", Revision: "main"}, Settings{
				OutputDir:    out,
				OwnershipDir: t.TempDir(),
				Endpoint:     srv.URL,
				Verify:       "size",
				DisableXet:   tt.disable,
				xet:          xet,
			}, nil)
			if err != nil {
				t.Fatalf("Download: %v", err)
			}
			if probeCalls != tt.wantProbe {
				t.Errorf("probe calls = %d, want %d", probeCalls, tt.wantProbe)
			}
			if got := counters.resolveHead.Load(); got != tt.wantMetadata {
				t.Errorf("metadata requests = %d, want %d", got, tt.wantMetadata)
			}
			if got := len(driver.requests); got != tt.wantTransfer {
				t.Errorf("driver calls = %d, want %d", got, tt.wantTransfer)
			}
			if got := counters.authCalls.Load(); got != tt.wantMetadata {
				t.Errorf("auth requests = %d, want %d", got, tt.wantMetadata)
			}
			if tt.disable && counters.resolveGet.Load() == 0 {
				t.Error("HTTP payload was never requested for a disabled run")
			}
			if !tt.disable && counters.resolveGet.Load() != 0 {
				t.Errorf("HTTP payload requests = %d, want 0 when the Xet driver ran", counters.resolveGet.Load())
			}
			got, err := os.ReadFile(filepath.Join(out, "owner", "repo", "model.bin"))
			if err != nil || !bytes.Equal(got, payload) {
				t.Fatalf("downloaded file = %q, %v", got, err)
			}
		})
	}
}

// TestDownloadXetNotSelectedWhileSpeedLimited guards the speed-limit gate: an
// active MaxSpeed keeps a new Xet selection on HTTP - no helper probe, no Xet
// metadata or auth request, no driver transfer - while the established
// unlimited spellings ("" and "0") keep the capability-gated selection.
func TestDownloadXetNotSelectedWhileSpeedLimited(t *testing.T) {
	payload := []byte("xet speed limit payload")
	metadata := http.Header{}
	setXetMetadataHeaders(metadata, xetTestFileID, xetTestCommit, int64(len(payload)), xetTestAuthRoute)

	tests := []struct {
		name         string
		maxSpeed     string
		disable      bool
		wantProbe    int
		wantMetadata int32
		wantTransfer int
		wantWarning  int
	}{
		{name: "active limit keeps HTTP", maxSpeed: "2MB", wantWarning: 1},
		{name: "zero is unlimited", maxSpeed: "0", wantProbe: 1, wantMetadata: 1, wantTransfer: 1},
		{name: "empty is unlimited", maxSpeed: "", wantProbe: 1, wantMetadata: 1, wantTransfer: 1},
		// A run that disabled Xet already performs no Xet work: the speed
		// limit must not add its own warning on top.
		{name: "disabled run stays silent about the speed limit", maxSpeed: "2MB", disable: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			srv, counters := newXetDownloadHub(t, payload, metadata)
			out := t.TempDir()
			var probeCalls int
			driver := &fakeXetDriver{payload: payload}
			xet := &xetTransport{
				probe: func(context.Context) (xetHelperCapability, error) {
					probeCalls++
					return xetHelperCompatible, nil
				},
				driver: driver,
			}
			var (
				mu       sync.Mutex
				warnings []string
			)
			err := Download(context.Background(), Job{Repo: "owner/repo", Revision: "main"}, Settings{
				OutputDir:    out,
				OwnershipDir: t.TempDir(),
				Endpoint:     srv.URL,
				Verify:       "size",
				MaxSpeed:     tt.maxSpeed,
				DisableXet:   tt.disable,
				xet:          xet,
			}, func(ev ProgressEvent) {
				if ev.Event == "warning" {
					mu.Lock()
					warnings = append(warnings, ev.Message)
					mu.Unlock()
				}
			})
			if err != nil {
				t.Fatalf("Download: %v", err)
			}
			if probeCalls != tt.wantProbe {
				t.Errorf("probe calls = %d, want %d", probeCalls, tt.wantProbe)
			}
			if got := counters.resolveHead.Load(); got != tt.wantMetadata {
				t.Errorf("metadata requests = %d, want %d", got, tt.wantMetadata)
			}
			if got := counters.authCalls.Load(); got != tt.wantMetadata {
				t.Errorf("auth requests = %d, want %d", got, tt.wantMetadata)
			}
			if got := len(driver.requests); got != tt.wantTransfer {
				t.Errorf("driver calls = %d, want %d", got, tt.wantTransfer)
			}
			if tt.wantTransfer > 0 {
				if got := counters.resolveGet.Load(); got != 0 {
					t.Errorf("HTTP payload requests = %d, want 0 when the Xet driver ran", got)
				}
			} else if counters.resolveGet.Load() == 0 {
				t.Error("HTTP payload was never requested while the speed limit kept Xet off")
			}
			mu.Lock()
			if len(warnings) != tt.wantWarning {
				t.Errorf("warning events = %d (%q), want %d", len(warnings), warnings, tt.wantWarning)
			} else if tt.wantWarning == 1 && warnings[0] != formatXetSpeedLimitNotice() {
				t.Errorf("warning = %q, want %q", warnings[0], formatXetSpeedLimitNotice())
			}
			mu.Unlock()
			got, err := os.ReadFile(filepath.Join(out, "owner", "repo", "model.bin"))
			if err != nil || !bytes.Equal(got, payload) {
				t.Fatalf("downloaded file = %q, %v", got, err)
			}
		})
	}
}

// TestDownloadXetSpeedLimitWarnsOnce pins the bound of the speed-limit gate's
// diagnostic: several Xet-eligible files under an active limit produce exactly
// ONE warning for the run (not one per file), no helper probe and no Xet
// metadata request, and every file still completes over HTTP.
func TestDownloadXetSpeedLimitWarnsOnce(t *testing.T) {
	payload := []byte("xet speed limit payload")
	names := []string{"a.bin", "b.bin", "c.bin"}
	files := make([]xetHubFile, 0, len(names))
	for _, name := range names {
		metadata := http.Header{}
		setXetMetadataHeaders(metadata, xetTestFileID, xetTestCommit, int64(len(payload)), xetTestAuthRoute)
		files = append(files, xetHubFile{path: name, payload: payload, metadata: metadata})
	}
	srv, counters := newXetDownloadHubFiles(t, files, nil)
	out := t.TempDir()
	var probeCalls int
	xet := &xetTransport{
		probe: func(context.Context) (xetHelperCapability, error) {
			probeCalls++
			return xetHelperCompatible, nil
		},
		driver: &fakeXetDriver{payload: payload},
	}
	var (
		mu       sync.Mutex
		warnings []string
	)
	err := Download(context.Background(), Job{Repo: "owner/repo", Revision: "main"}, Settings{
		OutputDir:    out,
		OwnershipDir: t.TempDir(),
		Endpoint:     srv.URL,
		Verify:       "size",
		MaxSpeed:     "2MB",
		xet:          xet,
	}, func(ev ProgressEvent) {
		if ev.Event == "warning" {
			mu.Lock()
			warnings = append(warnings, ev.Message)
			mu.Unlock()
		}
	})
	if err != nil {
		t.Fatalf("Download: %v", err)
	}
	if probeCalls != 0 {
		t.Errorf("probe calls = %d, want 0 while a speed limit is active", probeCalls)
	}
	if got := counters.resolveHead.Load(); got != 0 {
		t.Errorf("metadata requests = %d, want 0 while a speed limit is active", got)
	}
	if got := counters.authCalls.Load(); got != 0 {
		t.Errorf("auth requests = %d, want 0 while a speed limit is active", got)
	}
	if got := counters.resolveGet.Load(); got == 0 {
		t.Error("HTTP payload was never requested")
	}
	mu.Lock()
	if len(warnings) != 1 {
		t.Fatalf("warning events = %d (%q), want exactly one for the run", len(warnings), warnings)
	}
	if want := formatXetSpeedLimitNotice(); warnings[0] != want {
		t.Errorf("warning = %q, want %q", warnings[0], want)
	}
	mu.Unlock()
	for _, name := range names {
		got, err := os.ReadFile(filepath.Join(out, "owner", "repo", name))
		if err != nil || !bytes.Equal(got, payload) {
			t.Fatalf("%s = %q, %v; want the HTTP payload", name, got, err)
		}
	}
}
