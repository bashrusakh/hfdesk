// Copyright 2026
// SPDX-License-Identifier: Apache-2.0

package server

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"github.com/bashrusakh/hfdesk/pkg/hfdownloader"
	"github.com/bashrusakh/hfdesk/pkg/smartdl"
)

// TestAnalyzeAnalyzerParam pins the /api/analyze analyzer selector: exact
// values 1|2, absent means 1, invalid or repeated values are rejected, and the
// parameter changes only GGUF model analysis (dataset analysis ignores it).
func TestAnalyzeAnalyzerParam(t *testing.T) {
	hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/api/models/owner/tiny/tree/main":
			io.WriteString(w, `[{"type":"file","path":"tiny-NVFP4.gguf","size":100}]`)
		case r.URL.Path == "/api/datasets/owner/data/tree/main":
			io.WriteString(w, `[{"type":"file","path":"train.parquet","size":20}]`)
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
	decode := func(t *testing.T, w *httptest.ResponseRecorder) *smartdl.RepoInfo {
		t.Helper()
		if w.Code != http.StatusOK {
			t.Fatalf("status = %d; body=%s", w.Code, w.Body.String())
		}
		var info smartdl.RepoInfo
		if err := json.Unmarshal(w.Body.Bytes(), &info); err != nil {
			t.Fatalf("decode response: %v; body=%s", err, w.Body.String())
		}
		return &info
	}
	quantLabels := func(info *smartdl.RepoInfo) []string {
		var labels []string
		for _, item := range info.SelectableItems {
			if item.Category == "quantization" {
				labels = append(labels, item.Label)
			}
		}
		return labels
	}

	t.Run("invalid values are rejected", func(t *testing.T) {
		for _, query := range []string{"?analyzer=3", "?analyzer=", "?analyzer=1&analyzer=2", "?analyzer=Analyzer2"} {
			w := run(t, "owner/tiny", query)
			if w.Code != http.StatusBadRequest {
				t.Fatalf("%q: status = %d, want 400; body=%s", query, w.Code, w.Body.String())
			}
			if !strings.Contains(w.Body.String(), "Invalid analyzer") {
				t.Fatalf("%q: body = %s, want an Invalid analyzer error", query, w.Body.String())
			}
		}
	})

	t.Run("absent means analyzer 1", func(t *testing.T) {
		absent := decode(t, run(t, "owner/tiny", ""))
		one := decode(t, run(t, "owner/tiny", "?analyzer=1"))
		if !reflect.DeepEqual(absent.SelectableItems, one.SelectableItems) {
			t.Fatalf("absent vs analyzer=1 items differ:\n%+v\n%+v", absent.SelectableItems, one.SelectableItems)
		}
	})

	t.Run("analyzer 2 selects the structural GGUF pipeline", func(t *testing.T) {
		one := decode(t, run(t, "owner/tiny", "?analyzer=1"))
		two := decode(t, run(t, "owner/tiny", "?analyzer=2"))
		if labels := quantLabels(one); !reflect.DeepEqual(labels, []string{"Unknown"}) {
			t.Fatalf("analyzer 1 labels = %v, want the existing Unknown row", labels)
		}
		if labels := quantLabels(two); !reflect.DeepEqual(labels, []string{"NVFP4"}) {
			t.Fatalf("analyzer 2 labels = %v, want NVFP4", labels)
		}
	})

	t.Run("dataset analysis ignores the analyzer", func(t *testing.T) {
		one := decode(t, run(t, "owner/data", "?type=dataset&analyzer=1"))
		two := decode(t, run(t, "owner/data", "?type=dataset&analyzer=2"))
		if !one.IsDataset || !two.IsDataset {
			t.Fatalf("dataset namespace not selected: %v/%v", one.IsDataset, two.IsDataset)
		}
		if !reflect.DeepEqual(one.SelectableItems, two.SelectableItems) {
			t.Fatalf("dataset items differ:\n%+v\n%+v", one.SelectableItems, two.SelectableItems)
		}
		if !reflect.DeepEqual(one.RecommendedDownload, two.RecommendedDownload) {
			t.Fatalf("dataset recommendations differ: %+v vs %+v", one.RecommendedDownload, two.RecommendedDownload)
		}
	})
}
