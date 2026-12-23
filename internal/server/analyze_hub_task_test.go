// Copyright 2026
// SPDX-License-Identifier: Apache-2.0

package server

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/bashrusakh/hfdesk/pkg/hfdownloader"
	"github.com/bashrusakh/hfdesk/pkg/smartdl"
)

// TestAnalyzePublishesGGUFHubTask pins the analyze JSON: GGUF analysis
// publishes the resolved Hub task for both analyzer pipelines and omits it
// when the Hub metadata carries no task.
func TestAnalyzePublishesGGUFHubTask(t *testing.T) {
	hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/api/models/owner/embed/tree/main":
			io.WriteString(w, `[{"type":"file","path":"embed-Q4_K_M.gguf","size":100}]`)
		case r.URL.Path == "/api/models/owner/plain/tree/main":
			io.WriteString(w, `[{"type":"file","path":"plain-Q4_K_M.gguf","size":100}]`)
		case r.URL.Path == "/api/models/owner/embed":
			io.WriteString(w, `{"id":"owner/embed","pipeline_tag":"feature-extraction","tags":["gguf"]}`)
		case r.URL.Path == "/api/models/owner/plain":
			io.WriteString(w, `{"id":"owner/plain","tags":["text-generation","gguf"]}`)
		case strings.HasSuffix(r.URL.Path, "/refs"):
			io.WriteString(w, `{"branches":[]}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer hub.Close()

	s := newTestServerWithConfig(t, Config{
		Endpoint: hub.URL,
		CacheDir: t.TempDir(),
		Proxy:    &hfdownloader.ProxyConfig{NoEnvProxy: true},
	})

	run := func(t *testing.T, repo, query string) *httptest.ResponseRecorder {
		t.Helper()
		r := httptest.NewRequest("GET", "/api/analyze/"+repo+query, nil)
		r.SetPathValue("repo", repo)
		w := httptest.NewRecorder()
		s.handleAnalyze(w, r)
		return w
	}

	for _, analyzer := range []string{"1", "2"} {
		t.Run("analyzer "+analyzer, func(t *testing.T) {
			w := run(t, "owner/embed", "?analyzer="+analyzer)
			if w.Code != http.StatusOK {
				t.Fatalf("status = %d; body=%s", w.Code, w.Body.String())
			}
			if !strings.Contains(w.Body.String(), `"hub_task":"feature-extraction"`) {
				t.Fatalf("analyze JSON lacks the resolved Hub task: %s", w.Body.String())
			}
			var info smartdl.RepoInfo
			if err := json.Unmarshal(w.Body.Bytes(), &info); err != nil {
				t.Fatalf("decode response: %v; body=%s", err, w.Body.String())
			}
			if info.GGUF == nil || info.GGUF.HubTask != "feature-extraction" {
				t.Fatalf("GGUF.HubTask = %+v, want feature-extraction", info.GGUF)
			}
		})
	}

	t.Run("omitted without a task", func(t *testing.T) {
		w := run(t, "owner/plain", "")
		if w.Code != http.StatusOK {
			t.Fatalf("status = %d; body=%s", w.Code, w.Body.String())
		}
		if strings.Contains(w.Body.String(), "hub_task") {
			t.Fatalf("analyze JSON must omit an unresolved Hub task: %s", w.Body.String())
		}
	})
}
