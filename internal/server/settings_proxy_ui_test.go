// Copyright 2025
// SPDX-License-Identifier: Apache-2.0

package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bashrusakh/hfdesk/pkg/hfdownloader"
)

// Node's built-in VM drives the shipped app.js settings save path with DOM and
// fetch stubs. The harness clicks the real Save handler and inspects the POST
// body it produces, so the WebUI's proxy-clear wire contract is verified against
// the shipped script rather than a reimplementation of its rules.
func TestSettingsProxyUI(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node unavailable: run testdata/settings-proxy-ui.cjs with Node to verify proxy clearing")
	}

	cmd := exec.Command(node, "testdata/settings-proxy-ui.cjs")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("settings proxy UI regression: %v\n%s", err, out)
	}
	t.Log(string(out))
}

func TestSettingsProxyUIRealServer(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node unavailable")
	}
	s := newTestServerWithConfig(t, Config{
		CacheDir: t.TempDir(), Concurrency: 9, Retries: 6,
		Endpoint: "https://hub.example",
		Proxy:    &hfdownloader.ProxyConfig{NoEnvProxy: true},
	})
	hiddenPreserved := false
	s.saveSettingsConfigFn = func(cfg *ConfigFile, _ *string) error {
		hiddenPreserved = hiddenPreserved || (cfg.Proxy != nil && cfg.Proxy.URL == "" && cfg.Proxy.NoEnvProxy)
		return nil
	}
	mux := http.NewServeMux()
	var delayInitial atomic.Bool
	delayInitial.Store(true)
	mux.HandleFunc("GET /api/settings", func(w http.ResponseWriter, r *http.Request) {
		if delayInitial.CompareAndSwap(true, false) {
			time.Sleep(150 * time.Millisecond)
		}
		s.handleGetSettings(w, r)
	})
	mux.HandleFunc("POST /api/settings", s.handleUpdateSettings)
	mux.HandleFunc("GET /test/proxy", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(s.snapshotConfig().Proxy)
	})
	mux.HandleFunc("GET /test/proxy-auth", func(w http.ResponseWriter, _ *http.Request) {
		cfg := s.snapshotConfig().Proxy
		proxyURL, err := cfg.GetProxyURL()
		if err != nil {
			http.Error(w, "proxy parse failed", http.StatusInternalServerError)
			return
		}
		var username, password string
		if proxyURL != nil && proxyURL.User != nil {
			username = proxyURL.User.Username()
			password, _ = proxyURL.User.Password()
		}
		_ = json.NewEncoder(w).Encode(map[string]string{"username": username, "password": password})
	})
	server := httptest.NewServer(mux)
	defer server.Close()
	cmd := exec.Command(node, "testdata/settings-proxy-ui.cjs")
	cmd.Env = append(os.Environ(), "SETTINGS_PROXY_UI_BASE="+server.URL)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("real settings integration: %v\n%s", err, out)
	}
	s.persistMu.Lock()
	defer s.persistMu.Unlock()
	if !hiddenPreserved {
		t.Fatal("unrelated save did not persist the hidden proxy")
	}
	t.Log(string(out))
}
