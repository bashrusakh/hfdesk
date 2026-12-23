// Copyright 2026
// SPDX-License-Identifier: Apache-2.0

package smartdl

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// TestGGUFHubTaskResolution covers the Hub task published on GGUFInfo: a
// declared pipeline_tag wins, a recognized task tag is the fallback, and
// neither leaves it empty. Both analyzer versions share the resolution, and
// the field must survive the no-lineage early return.
func TestGGUFHubTaskResolution(t *testing.T) {
	files := []FileInfo{{Name: "model-Q4_K_M.gguf", Path: "model-Q4_K_M.gguf", Size: 100}}
	tree := make([]map[string]any, 0, len(files))
	for _, f := range files {
		tree = append(tree, map[string]any{"type": "file", "path": f.Path, "size": f.Size})
	}

	cases := []struct {
		name      string
		modelInfo map[string]any
		wantTask  string
		wantChain int
	}{
		{
			name:      "pipeline_tag wins over a recognized tag",
			modelInfo: map[string]any{"id": "owner/model", "pipeline_tag": "text-to-speech", "tags": []string{"feature-extraction"}},
			wantTask:  "text-to-speech",
		},
		{
			name:      "tag fallback is case-insensitive",
			modelInfo: map[string]any{"id": "owner/model", "tags": []string{"text-generation", "Feature-Extraction"}},
			wantTask:  "feature-extraction",
		},
		{
			name:      "sentence-similarity stays its own task",
			modelInfo: map[string]any{"id": "owner/model", "tags": []string{"sentence-similarity"}},
			wantTask:  "sentence-similarity",
		},
		{
			name:      "audio tag fallback is published lowercased",
			modelInfo: map[string]any{"id": "owner/model", "tags": []string{"gguf", "Text-To-Speech"}},
			wantTask:  "text-to-speech",
		},
		{
			name:      "diffusion tag fallback",
			modelInfo: map[string]any{"id": "owner/model", "tags": []string{"text-to-image"}},
			wantTask:  "text-to-image",
		},
		{
			name:      "unrecognized tags leave it empty",
			modelInfo: map[string]any{"id": "owner/model", "tags": []string{"text-generation", "gguf"}},
			wantTask:  "",
		},
		{
			// The base_model early return must not drop the task.
			name:      "no lineage still publishes the task",
			modelInfo: map[string]any{"id": "owner/model", "pipeline_tag": "text-to-speech", "tags": []string{"gguf"}},
			wantTask:  "text-to-speech",
			wantChain: 0,
		},
		{
			name:      "lineage keeps the task and the chain",
			modelInfo: map[string]any{"id": "owner/model", "pipeline_tag": "feature-extraction", "cardData": map[string]any{"base_model": "owner/base"}},
			wantTask:  "feature-extraction",
			wantChain: 2,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				switch {
				case strings.Contains(r.URL.Path, "/datasets/"):
					http.NotFound(w, r)
				case r.URL.Path == "/api/models/owner/model":
					_ = json.NewEncoder(w).Encode(tc.modelInfo)
				case r.URL.Path == "/api/models/owner/base":
					_ = json.NewEncoder(w).Encode(map[string]any{"id": "owner/base"})
				case strings.Contains(r.URL.Path, "/tree/"):
					_ = json.NewEncoder(w).Encode(tree)
				case strings.HasSuffix(r.URL.Path, "/revision/main"):
					_ = json.NewEncoder(w).Encode(map[string]string{"sha": strings.Repeat("a", 40)})
				default:
					http.NotFound(w, r)
				}
			}))
			defer hub.Close()

			for _, version := range []int{1, 2} {
				analyzer := NewAnalyzer(AnalyzerOptions{Endpoint: hub.URL, HTTPClient: hub.Client(), AnalyzerVersion: version})
				info, err := analyzer.AnalyzeWithRevision(context.Background(), "owner/model", false, "main")
				if err != nil {
					t.Fatalf("analyzer %d: analyze: %v", version, err)
				}
				if info.GGUF == nil {
					t.Fatalf("analyzer %d: GGUF info is nil", version)
				}
				if info.GGUF.HubTask != tc.wantTask {
					t.Errorf("analyzer %d: HubTask = %q, want %q", version, info.GGUF.HubTask, tc.wantTask)
				}
				if len(info.GGUF.ModelChain) != tc.wantChain {
					t.Errorf("analyzer %d: model chain = %+v, want %d entries", version, info.GGUF.ModelChain, tc.wantChain)
				}
			}
		})
	}
}
