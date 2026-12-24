// Copyright 2025
// SPDX-License-Identifier: Apache-2.0

package smartdl

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"testing"
)

// The Analyzer 2 corpus fixtures under testdata/ are recorded Hub model
// listings (one "path|size" line per file, with the repository SHA and
// lastModified in the header). They are data generated from
// https://huggingface.co/api/models/<id>?blobs=true, not hand-written cases, so
// the structural parser is exercised against real-world naming shapes.

// ggufV2CorpusRepo is one recorded repository listing.
type ggufV2CorpusRepo struct {
	ID           string
	SHA          string
	LastModified string
	Files        []FileInfo
}

// loadGGUFV2Corpus reads every corpus fixture and returns them sorted by ID.
func loadGGUFV2Corpus(t *testing.T) []ggufV2CorpusRepo {
	t.Helper()
	entries, err := os.ReadDir("testdata")
	if err != nil {
		t.Fatalf("read testdata: %v", err)
	}
	var corpus []ggufV2CorpusRepo
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".txt") {
			continue
		}
		repo := ggufV2CorpusRepo{}
		file, err := os.Open(filepath.Join("testdata", entry.Name()))
		if err != nil {
			t.Fatalf("open fixture %s: %v", entry.Name(), err)
		}
		scanner := bufio.NewScanner(file)
		for scanner.Scan() {
			line := strings.TrimSpace(scanner.Text())
			switch {
			case line == "":
				continue
			case strings.HasPrefix(line, "# repo: "):
				repo.ID = strings.TrimPrefix(line, "# repo: ")
			case strings.HasPrefix(line, "# sha: "):
				repo.SHA = strings.TrimPrefix(line, "# sha: ")
			case strings.HasPrefix(line, "# lastModified: "):
				repo.LastModified = strings.TrimPrefix(line, "# lastModified: ")
			case strings.HasPrefix(line, "#"):
				continue
			default:
				path, sizeText, ok := strings.Cut(line, "|")
				if !ok {
					t.Fatalf("fixture %s: malformed line %q", entry.Name(), line)
				}
				size, err := strconv.ParseInt(sizeText, 10, 64)
				if err != nil {
					t.Fatalf("fixture %s: bad size in %q: %v", entry.Name(), line, err)
				}
				repo.Files = append(repo.Files, FileInfo{
					Path:      path,
					Name:      filepath.Base(path),
					Size:      size,
					SizeHuman: humanSize(size),
					Directory: filepath.Dir(path),
				})
			}
		}
		if err := scanner.Err(); err != nil {
			t.Fatalf("scan fixture %s: %v", entry.Name(), err)
		}
		if err := file.Close(); err != nil {
			t.Fatalf("close fixture %s: %v", entry.Name(), err)
		}
		if repo.ID == "" {
			t.Fatalf("fixture %s has no repo header", entry.Name())
		}
		sort.Slice(repo.Files, func(i, j int) bool { return repo.Files[i].Path < repo.Files[j].Path })
		corpus = append(corpus, repo)
	}
	sort.Slice(corpus, func(i, j int) bool { return corpus[i].ID < corpus[j].ID })
	if len(corpus) != 24 {
		t.Fatalf("loaded %d corpus repositories, want 24", len(corpus))
	}
	return corpus
}

// corpusRepo returns the fixture for id.
func corpusRepo(t *testing.T, corpus []ggufV2CorpusRepo, id string) ggufV2CorpusRepo {
	t.Helper()
	for _, repo := range corpus {
		if repo.ID == id {
			return repo
		}
	}
	t.Fatalf("corpus fixture %q missing", id)
	return ggufV2CorpusRepo{}
}

// quantLabels returns the quantization row labels of an analysis.
func quantLabels(info *GGUFInfo) []string {
	if info == nil {
		return nil
	}
	labels := make([]string, 0, len(info.Quantizations))
	for _, q := range info.Quantizations {
		labels = append(labels, q.Name)
	}
	return labels
}

// selectableByCategory filters selectable items by category.
func selectableByCategory(items []SelectableItem, category string) []SelectableItem {
	var out []SelectableItem
	for _, item := range items {
		if item.Category == category {
			out = append(out, item)
		}
	}
	return out
}

// TestGGUFV2CorpusNoUnknownQuantRows is corpus assertion (a): every GGUF
// repository parses into quantization rows with structured labels; the
// bare-model.gguf Unknown exception does not occur in this corpus.
func TestGGUFV2CorpusNoUnknownQuantRows(t *testing.T) {
	corpus := loadGGUFV2Corpus(t)
	analyzed := 0
	for _, repo := range corpus {
		info := analyzeGGUFV2(repo.Files)
		if info == nil {
			continue
		}
		analyzed++
		for _, label := range quantLabels(info) {
			if label == "Unknown" || label == "" {
				t.Errorf("%s: quantization row labeled %q", repo.ID, label)
			}
		}
	}
	if analyzed != 17 {
		t.Errorf("Analyzer 2 analyzed %d GGUF repositories, want 17", analyzed)
	}
}

// TestGGUFV2CorpusSpotExpectations is corpus assertion (b) for the label
// shapes that Analyzer 1 cannot express.
func TestGGUFV2CorpusSpotExpectations(t *testing.T) {
	corpus := loadGGUFV2Corpus(t)
	for _, tc := range []struct {
		repo   string
		labels []string
	}{
		{"Kujirachan/Muse-Glimmer-1.5-30B-CHiPS-Abliterated-GGUF", []string{"NVFP4"}},
		{"0xref/Nemotron-Labs-Cascade-3-30B-A3B-FiskQ-GGUF", []string{"MXFP4", "Q5_0_XL"}},
		{"bartowski/Meta-Llama-3.1-8B-Instruct-GGUF", []string{"Q4_0_4_4", "Q4_0_4_8", "Q4_0_8_8"}},
		{"strata-engine/Qwen4-35B-A3B-Strata", []string{"PLE_Q4", "PLE_Q8_0"}},
		{"microsoft/Phi-3-mini-4k-instruct-gguf", []string{"FP16", "Q4"}},
		{"AtomicChat/DeepSeek-V4.1-Flash-1214-Uncensored-GSQ-RCO-GGUF", []string{"DSPARK", "IQ2_XS_ENGRAM_Q2_K", "IQ2_XS"}},
	} {
		t.Run(tc.repo, func(t *testing.T) {
			labels := quantLabels(analyzeGGUFV2(corpusRepo(t, corpus, tc.repo).Files))
			have := make(map[string]bool, len(labels))
			for _, label := range labels {
				have[label] = true
			}
			for _, want := range tc.labels {
				if !have[want] {
					t.Errorf("missing label %q in %v", want, labels)
				}
			}
		})
	}
}

// TestGGUFV2CorpusMirroredShardsStaySeparateWithoutDigest is corpus assertion
// (b) for directory-agnostic grouping: the root and Q2_K-Fast/ copies of the
// same shards stay two rows because the recorded listing carries no SHA256.
// Each row counts its own shards once and publishes exactly one path per shard;
// copies with equal SHA256 digests collapse (covered by unit tests).
func TestGGUFV2CorpusMirroredShardsStaySeparateWithoutDigest(t *testing.T) {
	corpus := loadGGUFV2Corpus(t)
	repo := corpusRepo(t, corpus, "AtomicChat/DeepSeek-V4.1-Flash-1214-Uncensored-GSQ-RCO-GGUF")
	info := analyzeGGUFV2(repo.Files)
	if info == nil {
		t.Fatal("analyzeGGUFV2 returned nil")
	}
	var fast []GGUFQuantization
	for _, q := range info.Quantizations {
		if q.Name == "Q2_K_FAST" {
			fast = append(fast, q)
		}
	}
	if len(fast) != 2 {
		t.Fatalf("got %d Q2_K_FAST rows, want 2 without digests: %+v", len(fast), quantLabels(info))
	}
	sizes := make(map[string]int64, len(repo.Files))
	for _, f := range repo.Files {
		sizes[f.Path] = f.Size
	}
	dirs := map[string]bool{}
	for _, row := range fast {
		if row.Parts != 7 || len(row.Files) != 7 {
			t.Fatalf("row %+v, want 7 shards", row)
		}
		dir := filepath.Dir(row.Files[0])
		if dirs[dir] {
			t.Fatalf("duplicate row for directory %q", dir)
		}
		dirs[dir] = true
		var wantSize int64
		for _, path := range row.Files {
			if filepath.Dir(path) != dir {
				t.Fatalf("row %q mixes directories: %v", dir, row.Files)
			}
			wantSize += sizes[path]
		}
		if row.File.Size != wantSize {
			t.Fatalf("row size = %d, want its own shard sum %d", row.File.Size, wantSize)
		}
	}
}

// TestGGUFV2CorpusAdapterRowsStayNonQuantization is corpus assertion (b) for
// LoRA GGUF companions: a non-quantization row, never Unknown.
func TestGGUFV2CorpusAdapterRowsStayNonQuantization(t *testing.T) {
	corpus := loadGGUFV2Corpus(t)
	repo := corpusRepo(t, corpus, "AtomicChat/DeepSeek-V4.1-Flash-1214-Uncensored-GSQ-RCO-GGUF")
	const loraPath = "lora/DeepSeek-V4.1-Flash-1214-Uncensored-LoRA.gguf"
	items := GGUFV2ToSelectableItems(analyzeGGUFV2(repo.Files), repo.Files, "variant")

	var adapterRows []SelectableItem
	for _, item := range items {
		if item.Category == "quantization" && strings.Contains(strings.ToUpper(item.Label), "LORA") {
			t.Errorf("LoRA GGUF classified as quantization row %q", item.Label)
		}
		for _, file := range item.Files {
			if file == loraPath {
				adapterRows = append(adapterRows, item)
			}
		}
	}
	if len(adapterRows) != 1 {
		t.Fatalf("got %d selectable rows for the LoRA GGUF, want 1: %+v", len(adapterRows), items)
	}
	if adapterRows[0].Category == "quantization" {
		t.Fatalf("LoRA GGUF row category = %q, want a non-quantization category", adapterRows[0].Category)
	}
}

// TestGGUFV2CorpusNonGGUFWeightFormatsAreVisible is corpus assertion (b) for
// multi-format visibility: weight-like non-GGUF files become non-quantization
// rows, mirror copies without SHA256 digests stay separate, and media/text
// assets stay unlisted.
func TestGGUFV2CorpusNonGGUFWeightFormatsAreVisible(t *testing.T) {
	corpus := loadGGUFV2Corpus(t)

	t.Run("strata", func(t *testing.T) {
		repo := corpusRepo(t, corpus, "strata-engine/Qwen4-35B-A3B-Strata")
		items := GGUFV2ToSelectableItems(analyzeGGUFV2(repo.Files), repo.Files, "format")
		strataRows := 0
		for _, item := range selectableByCategory(items, "format") {
			if len(item.Files) > 0 && strings.HasSuffix(item.Files[0], ".strata") {
				strataRows++
			}
		}
		if strataRows != 8 {
			t.Errorf("got %d .strata rows, want 8 (one per variant)", strataRows)
		}
		for _, item := range items {
			if item.Category == "quantization" && strings.Contains(strings.ToLower(item.Label), "strata") {
				t.Errorf("Strata file became a quantization row: %q", item.Label)
			}
		}
	})

	t.Run("mirrored safetensors stay separate without digests", func(t *testing.T) {
		repo := corpusRepo(t, corpus, "unsloth/MiniMax-H3-GGUF")
		items := GGUFV2ToSelectableItems(analyzeGGUFV2(repo.Files), repo.Files, "format")
		var audioRows []*SelectableItem
		for i := range items {
			for _, file := range items[i].Files {
				if strings.HasSuffix(file, "minimax_h3_audio_vae_fp32.safetensors") {
					audioRows = append(audioRows, &items[i])
				}
			}
		}
		if len(audioRows) != 2 {
			t.Fatalf("got %d VAE safetensors rows, want 2 (one per directory without digests): %+v", len(audioRows), items)
		}
		dirs := map[string]bool{}
		for _, row := range audioRows {
			if row.Category == "quantization" {
				t.Fatalf("VAE weights row category = %q", row.Category)
			}
			if len(row.Files) != 1 {
				t.Fatalf("row files = %v, want one path per copy", row.Files)
			}
			dir := filepath.Dir(row.Files[0])
			if dirs[dir] {
				t.Fatalf("duplicate row for directory %q", dir)
			}
			dirs[dir] = true
			if row.Size != 605254808 {
				t.Fatalf("row size = %d, want one copy 605254808", row.Size)
			}
		}
	})

	t.Run("media assets stay unlisted", func(t *testing.T) {
		repo := corpusRepo(t, corpus, "unsloth/MiniMax-H3-GGUF")
		items := GGUFV2ToSelectableItems(analyzeGGUFV2(repo.Files), repo.Files, "format")
		for _, item := range items {
			for _, file := range item.Files {
				switch {
				case strings.HasSuffix(file, ".gif"), strings.HasSuffix(file, ".mp4"),
					strings.HasSuffix(file, ".png"), strings.HasSuffix(file, ".svg"),
					strings.HasSuffix(file, ".json"), strings.HasSuffix(file, ".jinja"),
					strings.HasSuffix(file, ".model"):
					t.Errorf("asset %q became selectable in %q", file, item.Label)
				}
			}
		}
	})
}

// TestGGUFV2CorpusMMProjStaysVision is corpus assertion (b) for projector
// companions: mmproj files remain vision_encoder rows and never quantization
// rows.
func TestGGUFV2CorpusMMProjStaysVision(t *testing.T) {
	corpus := loadGGUFV2Corpus(t)
	for _, id := range []string{
		"google/gemma-3-4b-it-qat-q4_0-gguf",
		"lmstudio-community/Qwen2.5-VL-7B-Instruct-GGUF",
		"AtomicChat/DeepSeek-V4.1-Flash-1214-Uncensored-GSQ-RCO-GGUF",
	} {
		t.Run(id, func(t *testing.T) {
			repo := corpusRepo(t, corpus, id)
			items := GGUFV2ToSelectableItems(analyzeGGUFV2(repo.Files), repo.Files)
			vision := selectableByCategory(items, "vision_encoder")
			if len(vision) == 0 {
				t.Fatalf("no vision_encoder row: %+v", items)
			}
			for _, item := range vision {
				for _, file := range item.Files {
					if !strings.Contains(strings.ToLower(file), "mmproj") {
						t.Errorf("vision_encoder row holds non-mmproj file %q", file)
					}
				}
			}
			for _, item := range selectableByCategory(items, "quantization") {
				if strings.Contains(strings.ToUpper(item.Label), "MMPROJ") {
					t.Errorf("mmproj became a quantization row: %q", item.Label)
				}
			}
		})
	}
}

// TestGGUFV2CorpusLabelSetMatchesV1 is corpus assertion (c): on standard
// repositories Analyzer 2's label set equals Analyzer 1's, so the opt-in
// pipeline differs only where Analyzer 1 lost structure.
func TestGGUFV2CorpusLabelSetMatchesV1(t *testing.T) {
	corpus := loadGGUFV2Corpus(t)
	for _, id := range []string{"Qwen/Qwen3-32B-GGUF", "unsloth/Qwen3-32B-GGUF"} {
		t.Run(id, func(t *testing.T) {
			files := corpusRepo(t, corpus, id).Files
			v1 := quantLabels(analyzeGGUF(files))
			v2 := quantLabels(analyzeGGUFV2(files))
			sort.Strings(v1)
			sort.Strings(v2)
			if !reflect.DeepEqual(v1, v2) {
				t.Fatalf("label sets differ:\nv1 = %v\nv2 = %v", v1, v2)
			}
		})
	}
}

// analyzeCorpusRepo runs the public analysis pipeline over a recorded listing
// through a fake Hub endpoint.
func analyzeCorpusRepo(t *testing.T, repo ggufV2CorpusRepo, version int, artifacts ...string) *RepoInfo {
	t.Helper()
	tree := make([]map[string]any, 0, len(repo.Files))
	for _, f := range repo.Files {
		tree = append(tree, map[string]any{"type": "file", "path": f.Path, "size": f.Size})
	}
	hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.Contains(r.URL.Path, "/tree/"):
			w.Header().Set("Content-Type", "application/json")
			if err := json.NewEncoder(w).Encode(tree); err != nil {
				t.Errorf("encode tree for %s: %v", r.URL.Path, err)
			}
		case strings.HasSuffix(r.URL.Path, "/refs"):
			if _, err := io.WriteString(w, `{"branches":[]}`); err != nil {
				t.Errorf("write refs for %s: %v", r.URL.Path, err)
			}
		default:
			// auth-check and optional metadata fetches are not implemented by
			// this fake mirror.
			http.NotFound(w, r)
		}
	}))
	defer hub.Close()

	analyzer := NewAnalyzer(AnalyzerOptions{
		Endpoint:        hub.URL,
		HTTPClient:      hub.Client(),
		AnalyzerVersion: version,
		Artifacts:       artifacts,
	})
	info, err := analyzer.AnalyzeExplicitWithRevision(context.Background(), repo.ID, false, "main")
	if err != nil {
		t.Fatalf("analyze %s (version %d): %v", repo.ID, version, err)
	}
	return info
}

// TestGGUFV2CorpusNonGGUFReposMatchV1 is corpus assertion (d): for every
// non-GGUF corpus repository the full Analyzer 2 pipeline output equals
// Analyzer 1's.
func TestGGUFV2CorpusNonGGUFReposMatchV1(t *testing.T) {
	corpus := loadGGUFV2Corpus(t)
	checked := 0
	for _, repo := range corpus {
		probe := NewAnalyzer(AnalyzerOptions{})
		if probe.detectType(repo.Files, false) == TypeGGUF {
			continue
		}
		checked++
		v1 := analyzeCorpusRepo(t, repo, 1)
		v2 := analyzeCorpusRepo(t, repo, 2)
		if v1.Type != v2.Type {
			t.Errorf("%s: type v1=%q v2=%q", repo.ID, v1.Type, v2.Type)
		}
		if !reflect.DeepEqual(v1.SelectableItems, v2.SelectableItems) {
			t.Errorf("%s: selectable items differ:\nv1=%+v\nv2=%+v", repo.ID, v1.SelectableItems, v2.SelectableItems)
		}
		if !reflect.DeepEqual(v1.RecommendedFilters, v2.RecommendedFilters) {
			t.Errorf("%s: recommended filters differ: v1=%v v2=%v", repo.ID, v1.RecommendedFilters, v2.RecommendedFilters)
		}
	}
	if checked != 7 {
		t.Errorf("checked %d non-GGUF repositories, want 7", checked)
	}
}

// TestGGUFV2InventedTokenIsStructured is the property-style case: an invented
// quant token yields a structured label instead of Unknown.
func TestGGUFV2InventedTokenIsStructured(t *testing.T) {
	for _, name := range []string{"model-ZZ9_XL.gguf", "model-NVFP4.gguf", "model-Q5_0_XL.gguf"} {
		t.Run(name, func(t *testing.T) {
			info := analyzeGGUFV2([]FileInfo{{Name: name, Path: name, Size: 1}})
			if info == nil || len(info.Quantizations) != 1 {
				t.Fatalf("analyzeGGUFV2(%q) = %+v, want one row", name, info)
			}
			if label := info.Quantizations[0].Name; label == "Unknown" || label == "" {
				t.Fatalf("label = %q, want a structured label", label)
			}
		})
	}
}

// TestAnalyzerVersionDefaultsToV1 pins that an omitted option keeps the
// Analyzer 1 behavior and only an explicit 2 selects the structural pipeline.
func TestAnalyzerVersionDefaultsToV1(t *testing.T) {
	if got := NewAnalyzer(AnalyzerOptions{}).analyzerVersion; got != 0 {
		t.Fatalf("default analyzerVersion = %d, want 0 (Analyzer 1)", got)
	}
	if got := NewAnalyzer(AnalyzerOptions{AnalyzerVersion: 2}).analyzerVersion; got != 2 {
		t.Fatalf("explicit analyzerVersion = %d, want 2", got)
	}
	files := []FileInfo{{Name: "model-Q4_K_M.gguf", Path: "model-Q4_K_M.gguf", Size: 1}}
	info := &RepoInfo{Type: TypeGGUF, Files: files, GGUF: analyzeGGUF(files)}
	populateSelectableItems(info)
	want := append([]SelectableItem(nil), info.SelectableItems...)
	info.SelectableItems = nil
	populateSelectableItemsForVersion(info, 1)
	if !reflect.DeepEqual(info.SelectableItems, want) {
		t.Fatalf("version 1 items = %+v, want the Analyzer 1 output %+v", info.SelectableItems, want)
	}
}

// TestAnalyzerVersionExactDispatchAndArtifacts pins that only exact version 2
// selects Analyzer 2 (later versions keep Analyzer 1 output) and that library
// artifacts carry through only for Analyzer 2 GGUF analysis.
func TestAnalyzerVersionExactDispatchAndArtifacts(t *testing.T) {
	repo := ggufV2CorpusRepo{
		ID: "owner/exact",
		Files: []FileInfo{
			{Name: "model-NVFP4.gguf", Path: "model-NVFP4.gguf", Size: 100},
			{Name: "model-Q4_K_M-lora.gguf", Path: "model-Q4_K_M-lora.gguf", Size: 50},
			{Name: "weights.bin", Path: "weights.bin", Size: 10},
		},
	}
	v1 := analyzeCorpusRepo(t, repo, 1)
	v3 := analyzeCorpusRepo(t, repo, 3)
	assertDeepEqual(t, "version 3 quantizations", v3.GGUF.Quantizations, v1.GGUF.Quantizations)
	assertDeepEqual(t, "version 3 selectable items", v3.SelectableItems, v1.SelectableItems)
	v1Artifacts := analyzeCorpusRepo(t, repo, 1, "variant", "format")
	v3Artifacts := analyzeCorpusRepo(t, repo, 3, "variant", "format")
	assertDeepEqual(t, "Analyzer 1 with artifacts", v1Artifacts.SelectableItems, v1.SelectableItems)
	assertDeepEqual(t, "version 3 with artifacts", v3Artifacts.SelectableItems, v1.SelectableItems)

	extras := func(info *RepoInfo) (variants, formats int) {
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
	v2 := analyzeCorpusRepo(t, repo, 2)
	assertDeepEqual(t, "Analyzer 2 labels", quantLabels(v2.GGUF), []string{"NVFP4"})
	if variants, formats := extras(v2); variants != 0 || formats != 0 {
		t.Fatalf("default Analyzer 2 extras = %d/%d, want none", variants, formats)
	}
	if variants, formats := extras(analyzeCorpusRepo(t, repo, 2, "variant")); variants != 1 || formats != 0 {
		t.Fatalf("variant extras = %d/%d, want 1/0", variants, formats)
	}
	if variants, formats := extras(analyzeCorpusRepo(t, repo, 2, "format")); variants != 0 || formats != 1 {
		t.Fatalf("format extras = %d/%d, want 0/1", variants, formats)
	}
	if variants, formats := extras(analyzeCorpusRepo(t, repo, 2, "variant", "format")); variants != 1 || formats != 1 {
		t.Fatalf("both extras = %d/%d, want 1/1", variants, formats)
	}
}
