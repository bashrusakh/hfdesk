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
		switch r.URL.Path {
		case "/api/models/owner/tiny/tree/main":
			io.WriteString(w, `[{"type":"file","path":"tiny-NVFP4.gguf","size":100}]`)
		case "/api/models/owner/mixed/tree/main":
			io.WriteString(w, `[
				{"type":"file","path":"model-NVFP4.gguf","size":100},
				{"type":"file","path":"model-Q4_K_M-lora.gguf","size":20},
				{"type":"file","path":"model-Q4_K_M-draft.gguf","size":30},
				{"type":"file","path":"weights.bin","size":5}
			]`)
		case "/api/models/owner/plain/tree/main":
			io.WriteString(w, `[
				{"type":"file","path":"config.json","size":10},
				{"type":"file","path":"model.safetensors","size":100}
			]`)
		case "/api/models/owner/mirror/tree/main":
			io.WriteString(w, `[
				{"type":"file","path":"a/model-Q4_K_M.gguf","size":100,"lfs":{"size":100,"sha256":"quant-sha"}},
				{"type":"file","path":"b/model-Q4_K_M.gguf","size":100,"lfs":{"size":100,"sha256":"quant-sha"}},
				{"type":"file","path":"a/model.bin","size":50,"lfs":{"size":50,"sha256":"format-sha"}},
				{"type":"file","path":"b/model.bin","size":50,"lfs":{"size":50,"sha256":"format-sha"}}
			]`)
		case "/api/datasets/owner/data/tree/main":
			io.WriteString(w, `[{"type":"file","path":"train.parquet","size":20}]`)
		default:
			if strings.HasSuffix(r.URL.Path, "/refs") {
				io.WriteString(w, `{"branches":[]}`)
				return
			}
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
	extraCounts := func(info *smartdl.RepoInfo) (variants, formats int) {
		for _, item := range info.SelectableItems {
			switch item.Category {
			case "variant":
				variants++
			case "format":
				formats++
			}
		}
		return variants, formats
	}
	sameAnalysis := func(t *testing.T, label string, a, b *smartdl.RepoInfo) {
		t.Helper()
		if !reflect.DeepEqual(a.SelectableItems, b.SelectableItems) ||
			!reflect.DeepEqual(a.RecommendedDownload, b.RecommendedDownload) {
			t.Fatalf("%s differs:\n%+v\n%+v", label, a.SelectableItems, b.SelectableItems)
		}
	}
	assertEqual := func(t *testing.T, label string, got, want any) {
		t.Helper()
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("%s = %#v, want %#v", label, got, want)
		}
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

	t.Run("invalid artifacts values are rejected", func(t *testing.T) {
		for _, query := range []string{
			"?artifacts=",
			"?artifacts=variant,",
			"?artifacts=variant,variant",
			"?artifacts=Variant",
			"?artifacts=unknown",
			"?artifacts=variant&artifacts=format",
			"?analyzer=1&artifacts=bogus",
			"?type=dataset&artifacts=bogus",
		} {
			repo := "owner/mixed"
			if strings.HasPrefix(query, "?type=dataset") {
				repo = "owner/data"
			}
			w := run(t, repo, query)
			if w.Code != http.StatusBadRequest {
				t.Fatalf("%q: status = %d, want 400; body=%s", query, w.Code, w.Body.String())
			}
			var resp struct {
				Error   string `json:"error"`
				Details string `json:"details"`
			}
			if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
				t.Fatalf("%q: decode error: %v", query, err)
			}
			if resp.Error != "Invalid artifacts" || !strings.Contains(resp.Details, "variant,format") ||
				!strings.Contains(resp.Details, "format,variant") {
				t.Fatalf("%q: error = %q details = %q, want Invalid artifacts with accepted values", query, resp.Error, resp.Details)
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

	t.Run("analyzer 2 extras are opt-in through artifacts", func(t *testing.T) {
		for _, tc := range []struct {
			query        string
			wantVariants int
			wantFormats  int
		}{
			{"?analyzer=2", 0, 0},
			{"?analyzer=2&artifacts=variant", 2, 0},
			{"?analyzer=2&artifacts=format", 0, 1},
			{"?analyzer=2&artifacts=variant,format", 2, 1},
		} {
			info := decode(t, run(t, "owner/mixed", tc.query))
			assertEqual(t, tc.query+" labels", quantLabels(info), []string{"NVFP4"})
			variants, formats := extraCounts(info)
			if variants != tc.wantVariants || formats != tc.wantFormats {
				t.Fatalf("%q: variant/format rows = %d/%d, want %d/%d", tc.query, variants, formats, tc.wantVariants, tc.wantFormats)
			}
		}
		both := decode(t, run(t, "owner/mixed", "?analyzer=2&artifacts=variant,format"))
		reversed := decode(t, run(t, "owner/mixed", "?analyzer=2&artifacts=format,variant"))
		assertEqual(t, "reversed artifacts items", both.SelectableItems, reversed.SelectableItems)
	})

	t.Run("artifacts are ignored outside Analyzer 2 GGUF model analysis", func(t *testing.T) {
		one := decode(t, run(t, "owner/mixed", "?analyzer=1"))
		oneArtifacts := decode(t, run(t, "owner/mixed", "?analyzer=1&artifacts=variant,format"))
		sameAnalysis(t, "Analyzer 1 with artifacts", one, oneArtifacts)
		if variants, formats := extraCounts(oneArtifacts); variants != 0 || formats != 0 {
			t.Fatalf("Analyzer 1 emitted extra rows with artifacts: %d/%d", variants, formats)
		}

		plain := decode(t, run(t, "owner/plain", "?analyzer=2"))
		plainArtifacts := decode(t, run(t, "owner/plain", "?analyzer=2&artifacts=variant,format"))
		sameAnalysis(t, "non-GGUF with artifacts", plain, plainArtifacts)
	})

	t.Run("dataset analysis ignores the analyzer", func(t *testing.T) {
		one := decode(t, run(t, "owner/data", "?type=dataset&analyzer=1"))
		two := decode(t, run(t, "owner/data", "?type=dataset&analyzer=2"))
		if !one.IsDataset || !two.IsDataset {
			t.Fatalf("dataset namespace not selected: %v/%v", one.IsDataset, two.IsDataset)
		}
		sameAnalysis(t, "dataset analyzer 1 vs 2", one, two)
		withArtifacts := decode(t, run(t, "owner/data", "?type=dataset&analyzer=2&artifacts=variant,format"))
		sameAnalysis(t, "dataset with artifacts", two, withArtifacts)
	})

	t.Run("mirror alternates are exposed only by Analyzer 2", func(t *testing.T) {
		rec := run(t, "owner/mirror", "?analyzer=2&artifacts=format")
		if !strings.Contains(rec.Body.String(), `"alternate_files"`) {
			t.Fatalf("Analyzer 2 response omits alternate_files: %s", rec.Body.String())
		}
		two := decode(t, rec)
		if len(two.GGUF.Quantizations) != 1 {
			t.Fatalf("quantizations = %d, want 1 mirrored row: %+v", len(two.GGUF.Quantizations), two.GGUF.Quantizations)
		}
		quant := two.GGUF.Quantizations[0]
		wantFiles := []string{"a/model-Q4_K_M.gguf"}
		wantAlternates := [][]string{{"b/model-Q4_K_M.gguf"}}
		assertEqual(t, "quant files", quant.Files, wantFiles)
		assertEqual(t, "quant alternate_files", quant.AlternateFiles, wantAlternates)
		var quantItem, formatItem *smartdl.SelectableItem
		for i := range two.SelectableItems {
			item := &two.SelectableItems[i]
			switch item.Category {
			case "quantization":
				quantItem = item
			case "format":
				formatItem = item
			}
		}
		if quantItem == nil || formatItem == nil {
			t.Fatalf("missing items: quant=%+v format=%+v", quantItem, formatItem)
		}
		assertEqual(t, "quant item files", quantItem.Files, wantFiles)
		assertEqual(t, "quant item alternate_files", quantItem.AlternateFiles, wantAlternates)
		assertEqual(t, "format item files", formatItem.Files, []string{"a/model.bin"})
		assertEqual(t, "format item alternate_files", formatItem.AlternateFiles, [][]string{{"b/model.bin"}})
		oneWriter := run(t, "owner/mirror", "?analyzer=1")
		one := decode(t, oneWriter)
		if strings.Contains(oneWriter.Body.String(), "alternate_files") {
			t.Fatalf("Analyzer 1 response includes alternate_files: %s", oneWriter.Body.String())
		}
		for _, q := range one.GGUF.Quantizations {
			if q.AlternateFiles != nil {
				t.Fatalf("Analyzer 1 quantization has alternates: %+v", q)
			}
		}
	})
}
