// Copyright 2026
// SPDX-License-Identifier: Apache-2.0

package server

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/bashrusakh/hfdesk/pkg/hfdownloader"
)

func proxyRevision(t *testing.T, s *Server) string {
	t.Helper()
	w := httptest.NewRecorder()
	s.handleGetSettings(w, httptest.NewRequest(http.MethodGet, "/api/settings", nil))
	if strings.Contains(w.Body.String(), "secret-password") {
		t.Fatal("GET revealed proxy password")
	}
	var response SettingsResponse
	if err := json.Unmarshal(w.Body.Bytes(), &response); err != nil || response.ProxyRevision == "" {
		t.Fatalf("missing proxy revision: %v", err)
	}
	return response.ProxyRevision
}

func TestProxyRevisionConflict(t *testing.T) {
	initial := &hfdownloader.ProxyConfig{
		URL: "http://proxy.example:8080", Username: "alice", Password: "secret-password",
		NoProxy: "old.internal", NoEnvProxy: true, InsecureSkipVerify: true,
	}
	s := newTestServerWithConfig(t, Config{CacheDir: t.TempDir(), Proxy: initial, Concurrency: 2})
	var saved *ConfigFile
	s.saveSettingsConfigFn = func(cfg *ConfigFile, _ *string) error { saved = cfg; return nil }
	revision := proxyRevision(t, s)
	if postTokenSettings(s, `{"connections":4}`).Code != http.StatusOK || proxyRevision(t, s) != revision {
		t.Fatal("unrelated update changed proxy revision")
	}
	if postTokenSettings(s, `{"proxy":{"password":"replacement"}}`).Code != http.StatusOK {
		t.Fatal("legacy update failed")
	}
	w := postTokenSettings(s, fmt.Sprintf(`{"connections":13,"proxyRevision":%q,"proxy":{"url":"http://other.example"}}`, revision))
	if w.Code != http.StatusConflict || strings.Contains(w.Body.String(), "secret-password") ||
		s.snapshotConfig().Concurrency != 4 || s.snapshotConfig().Proxy.Password != "replacement" ||
		s.snapshotConfig().Proxy.URL != initial.URL || saved.Proxy.Password != "replacement" {
		t.Fatalf("conflict was not atomic: status=%d", w.Code)
	}
	revision = proxyRevision(t, s)
	w = postTokenSettings(s, fmt.Sprintf(`{"proxyRevision":%q,"proxy":{"url":"http://edited.example"}}`, revision))
	if w.Code != http.StatusOK || s.snapshotConfig().Proxy.Password != "replacement" || !s.snapshotConfig().Proxy.InsecureSkipVerify {
		t.Fatal("ordinary URL edit failed to preserve hidden fields")
	}
	client, err := hfdownloader.BuildHTTPClient(s.snapshotConfig().Proxy)
	if err != nil {
		t.Fatal(err)
	}
	if tr, ok := client.Transport.(*http.Transport); !ok || tr.TLSClientConfig == nil || !tr.TLSClientConfig.InsecureSkipVerify {
		t.Fatal("ordinary URL edit changed the effective proxy TLS setting")
	}
	client.CloseIdleConnections()

	revision = proxyRevision(t, s)
	body := fmt.Sprintf(`{"proxyRevision":%q,"proxy":{"resetCredentials":true,"url":"https://new.example:8443","username":"new-user","password":"new-pass","noProxy":"new.internal","noEnvProxy":false,"insecureSkipVerify":false}}`, revision)
	if w = postTokenSettings(s, body); w.Code != http.StatusOK {
		t.Fatalf("Reset with explicit new proxy values: %d %s", w.Code, w.Body.String())
	}
	got := s.snapshotConfig().Proxy
	if got == nil || *got != (hfdownloader.ProxyConfig{
		URL: "https://new.example:8443", Username: "new-user", Password: "new-pass",
		NoProxy: "new.internal",
	}) {
		t.Fatalf("Reset retained stale proxy fields or lost new values: %+v", got)
	}
	client, err = hfdownloader.BuildHTTPClient(got)
	if err != nil {
		t.Fatal(err)
	}
	if tr, ok := client.Transport.(*http.Transport); !ok || (tr.TLSClientConfig != nil && tr.TLSClientConfig.InsecureSkipVerify) {
		t.Fatal("Reset left TLS certificate verification disabled for the new proxy")
	}
	client.CloseIdleConnections()
	other := newTestServerWithConfig(t, Config{CacheDir: t.TempDir(), Proxy: s.snapshotConfig().Proxy})
	other.saveSettingsConfigFn = func(*ConfigFile, *string) error { return nil }
	if postTokenSettings(other, fmt.Sprintf(`{"proxyRevision":%q,"proxy":{"url":""}}`, revision)).Code != http.StatusConflict {
		t.Fatal("revision from a different server run was accepted")
	}
}

func TestSettingsProxyURLUserinfoIsRedactedAndRoundTrips(t *testing.T) {
	const secret = "url-embedded-secret"
	initial := &hfdownloader.ProxyConfig{
		URL:      "http://alice:" + secret + "@proxy.example:8080",
		Username: "separate-user", Password: "explicit-password",
	}
	s := newTestServerWithConfig(t, Config{CacheDir: t.TempDir(), Proxy: initial})
	s.saveSettingsConfigFn = func(*ConfigFile, *string) error { return nil }

	revision := proxyRevision(t, s)
	w := httptest.NewRecorder()
	s.handleGetSettings(w, httptest.NewRequest(http.MethodGet, "/api/settings", nil))
	var response SettingsResponse
	if err := json.Unmarshal(w.Body.Bytes(), &response); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(w.Body.String(), secret) || strings.Contains(w.Body.String(), "explicit-password") || response.Proxy == nil ||
		response.Proxy.URL != "http://alice:REDACTED@proxy.example:8080" {
		t.Fatalf("GET did not safely redact URL credentials: %s", w.Body.String())
	}

	body := fmt.Sprintf(`{"proxyRevision":%q,"proxy":{"url":"http://alice:REDACTED@other.example:8080","preserveURLPassword":true}}`, revision)
	if got := postTokenSettings(s, body); got.Code != http.StatusOK {
		t.Fatalf("masked URL edit status=%d body=%s", got.Code, got.Body.String())
	}
	got := s.snapshotConfig().Proxy
	if got == nil || got.URL != "http://alice:"+secret+"@other.example:8080" {
		t.Fatalf("URL edit lost stored credentials: %+v", got)
	}
	if got := proxyRevision(t, s); got == revision {
		t.Fatal("proxy edit did not advance revision")
	}
}

func TestSettingsOpaqueProxyURLDoesNotExposeCredentialLikeText(t *testing.T) {
	s := newTestServerWithConfig(t, Config{
		CacheDir: t.TempDir(),
		Proxy:    &hfdownloader.ProxyConfig{URL: "alice:secret@proxy"},
	})
	w := httptest.NewRecorder()
	s.handleGetSettings(w, httptest.NewRequest(http.MethodGet, "/api/settings", nil))
	if w.Code != http.StatusOK || strings.Contains(w.Body.String(), "secret") {
		t.Fatalf("GET exposed opaque proxy text: status=%d body=%s", w.Code, w.Body.String())
	}
	var response SettingsResponse
	if err := json.Unmarshal(w.Body.Bytes(), &response); err != nil {
		t.Fatal(err)
	}
	if response.Proxy == nil || response.Proxy.URL != "" {
		t.Fatalf("unlocatable proxy URL should not be echoed: %+v", response.Proxy)
	}
}

func TestProxyURLPasswordIntentAndLegacyLiteral(t *testing.T) {
	s := newTestServerWithConfig(t, Config{
		CacheDir: t.TempDir(),
		Proxy:    &hfdownloader.ProxyConfig{URL: "http://alice:old@proxy.example"},
	})
	s.saveSettingsConfigFn = func(*ConfigFile, *string) error { return nil }
	revision := proxyRevision(t, s)

	// Legacy clients have no preservation signal: every URL value is literal.
	if w := postTokenSettings(s, fmt.Sprintf(`{"proxyRevision":%q,"proxy":{"url":"http://alice:REDACTED@legacy.example"}}`, revision)); w.Code != http.StatusOK {
		t.Fatalf("legacy literal update: %d %s", w.Code, w.Body.String())
	}
	if got := s.snapshotConfig().Proxy.URL; got != "http://alice:REDACTED@legacy.example" {
		t.Fatalf("legacy URL password = %q", got)
	}

	s.withConfig(func(c *Config) {
		c.Proxy.URL = "http://alice:old@proxy.example"
	})
	revision = proxyRevision(t, s)
	body := fmt.Sprintf(`{"proxyRevision":%q,"proxy":{"url":"http://alice:REDACTED@edited.example","preserveURLPassword":true}}`, revision)
	if w := postTokenSettings(s, body); w.Code != http.StatusOK {
		t.Fatalf("new preserve update: %d %s", w.Code, w.Body.String())
	}
	if got := s.snapshotConfig().Proxy.URL; got != "http://alice:old@edited.example" {
		t.Fatalf("new UI-style edit lost stored password: %q", got)
	}
	revision = proxyRevision(t, s)
	body = fmt.Sprintf(`{"proxyRevision":%q,"proxy":{"urlPassword":"REDACTED"}}`, revision)
	if w := postTokenSettings(s, body); w.Code != http.StatusOK {
		t.Fatalf("explicit new URL password: %d %s", w.Code, w.Body.String())
	}
	if got := s.snapshotConfig().Proxy.URL; got != "http://alice:REDACTED@edited.example" {
		t.Fatalf("explicit literal password = %q", got)
	}
}

func TestProxyRevisionConcurrentWriters(t *testing.T) {
	s := newTestServerWithConfig(t, Config{CacheDir: t.TempDir(), Proxy: &hfdownloader.ProxyConfig{URL: "http://old.example", Password: "secret-password"}})
	var saved *ConfigFile
	s.saveSettingsConfigFn = func(cfg *ConfigFile, _ *string) error { saved = cfg; return nil }
	revision := proxyRevision(t, s)
	start := make(chan struct{})
	codes := make(chan int, 2)
	var wg sync.WaitGroup
	for _, host := range []string{"a", "b"} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			body := fmt.Sprintf(`{"proxyRevision":%q,"proxy":{"url":"http://%s.example"}}`, revision, host)
			codes <- postTokenSettings(s, body).Code
		}()
	}
	close(start)
	wg.Wait()
	close(codes)
	counts := map[int]int{}
	for code := range codes {
		counts[code]++
	}
	p := s.snapshotConfig().Proxy
	if counts[http.StatusOK] != 1 || counts[http.StatusConflict] != 1 || p.Password != "secret-password" ||
		saved == nil || saved.Proxy.URL != p.URL || saved.Proxy.Password != p.Password || s.jobs.snapshotConfig().Proxy.URL != p.URL {
		t.Fatalf("concurrent writers did not serialize: statuses=%v", counts)
	}
}
