// Copyright 2025
// SPDX-License-Identifier: Apache-2.0

package smartdl

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
)

// TestGGUFV2SplitSuffixGrouping covers the shard spellings that must collapse
// into one artifact row: N-of-M with any digit count, partN, and the legacy
// .gguf-split extension.
func TestGGUFV2SplitSuffixGrouping(t *testing.T) {
	for _, tc := range []struct {
		name  string
		files []string
	}{
		{"N-of-M", []string{"model-Q4_K_M-00001-of-00002.gguf", "model-Q4_K_M-00002-of-00002.gguf"}},
		{"short indices", []string{"model-Q4_K_M-1-of-2.gguf", "model-Q4_K_M-2-of-2.gguf"}},
		{"partN", []string{"model-Q4_K_M-part1.gguf", "model-Q4_K_M-part2.gguf"}},
		{"legacy split", []string{"model-Q4_K_M-00001-of-00002.gguf-split", "model-Q4_K_M-00002-of-00002.gguf-split"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var files []FileInfo
			for i, name := range tc.files {
				files = append(files, FileInfo{Name: name, Path: name, Size: int64(100 + i)})
			}
			info := analyzeGGUFV2(files)
			if info == nil || len(info.Quantizations) != 1 {
				t.Fatalf("got %+v, want one grouped artifact", info)
			}
			q := info.Quantizations[0]
			if q.Name != "Q4_K_M" {
				t.Fatalf("label = %q, want Q4_K_M", q.Name)
			}
			if q.Parts != len(tc.files) || len(q.Files) != len(tc.files) {
				t.Fatalf("parts/files = %d/%d, want %d shards: %v", q.Parts, len(q.Files), len(tc.files), q.Files)
			}
		})
	}
}

// TestGGUFV2PreservesMTPImatrixAndHeadVisibility pins that Analyzer 2 keeps
// Analyzer 1's companion rules: imatrix files and headless mtp-* files stay
// hidden, while an MTP-marked full model remains a separate "(MTP)" row.
func TestGGUFV2PreservesMTPImatrixAndHeadVisibility(t *testing.T) {
	files := []FileInfo{
		{Name: "model-Q4_K_M.gguf", Path: "model-Q4_K_M.gguf", Size: 10},
		{Name: "model-MTP-Q4_K_M.gguf", Path: "model-MTP-Q4_K_M.gguf", Size: 11},
		{Name: "model-imatrix.gguf", Path: "model-imatrix.gguf", Size: 12},
		{Name: "mtp-head.gguf", Path: "mtp-head.gguf", Size: 13},
	}
	info := analyzeGGUFV2(files)
	if info == nil {
		t.Fatal("analyzeGGUFV2 returned nil")
	}
	if len(info.Quantizations) != 2 {
		t.Fatalf("got %d rows, want 2 (plain and MTP twin): %+v", len(info.Quantizations), info.Quantizations)
	}
	mtpRows := 0
	for _, q := range info.Quantizations {
		if !q.IsMTP {
			continue
		}
		mtpRows++
		if q.Name != "Q4_K_M" {
			t.Fatalf("MTP twin label = %q, want the shared Q4_K_M token", q.Name)
		}
	}
	if mtpRows != 1 {
		t.Fatalf("got %d MTP rows, want 1", mtpRows)
	}
	labels := make(map[string]bool)
	for _, item := range GGUFV2ToSelectableItems(info, files) {
		labels[item.Label] = true
	}
	if !labels["Q4_K_M (MTP)"] {
		t.Fatalf("missing (MTP) selectable label: %v", labels)
	}
}

// TestGGUFV2BareModelStaysUnknown covers the one permitted Unknown: a bare
// model.gguf with no distinguishing segment.
func TestGGUFV2BareModelStaysUnknown(t *testing.T) {
	info := analyzeGGUFV2([]FileInfo{{Name: "model.gguf", Path: "model.gguf", Size: 1}})
	if info == nil || len(info.Quantizations) != 1 {
		t.Fatalf("got %+v, want one row", info)
	}
	if got := info.Quantizations[0].Name; got != "Unknown" {
		t.Fatalf("label = %q, want Unknown for a bare model.gguf", got)
	}
}

// TestGGUFV2DirectoryQualifiedQuant covers split shards whose quant token lives
// in the containing directory instead of every shard basename.
func TestGGUFV2DirectoryQualifiedQuant(t *testing.T) {
	files := []FileInfo{
		{Name: "shard-00001-of-00002.gguf", Path: "variants/Q4_K_M/shard-00001-of-00002.gguf", Size: 1},
		{Name: "shard-00002-of-00002.gguf", Path: "variants/Q4_K_M/shard-00002-of-00002.gguf", Size: 2},
	}
	info := analyzeGGUFV2(files)
	if info == nil || len(info.Quantizations) != 1 {
		t.Fatalf("got %+v, want one grouped artifact", info)
	}
	if got := info.Quantizations[0].Name; got != "Q4_K_M" {
		t.Fatalf("label = %q, want Q4_K_M from the directory", got)
	}
	if got := info.Quantizations[0].Parts; got != 2 {
		t.Fatalf("parts = %d, want 2", got)
	}
}

// ggufV2TestShards builds one split shard set in dir with the given sizes.
func ggufV2TestShards(dir string, sizes ...int64) []FileInfo {
	files := make([]FileInfo, 0, len(sizes))
	for i, size := range sizes {
		name := fmt.Sprintf("model-Q4_K_M-%05d-of-%05d.gguf", i+1, len(sizes))
		files = append(files, FileInfo{Name: name, Path: dir + "/" + name, Size: size})
	}
	return files
}

// TestGGUFV2MirrorIdentityPartitionsArtifacts covers the mirror-identity rule:
// only files with equal (basename, size) are interchangeable copies. A shard
// set with a conflicting size for the same basename stays a separate row,
// while an exact mirror collapses into one row that publishes exactly one
// representative path per unique shard.
func TestGGUFV2MirrorIdentityPartitionsArtifacts(t *testing.T) {
	t.Run("same basename different size stays two rows", func(t *testing.T) {
		info := analyzeGGUFV2([]FileInfo{
			{Name: "model-Q4_K_M.gguf", Path: "ordinary/model-Q4_K_M.gguf", Size: 100},
			{Name: "model-Q4_K_M.gguf", Path: "revised/model-Q4_K_M.gguf", Size: 200},
		})
		if info == nil || len(info.Quantizations) != 2 {
			t.Fatalf("got %+v, want two independent rows", info)
		}
		if got, want := info.Quantizations[0].File.Size, int64(200); got != want {
			t.Fatalf("first row size = %d, want %d (largest first)", got, want)
		}
		if got, want := info.Quantizations[1].File.Size, int64(100); got != want {
			t.Fatalf("second row size = %d, want %d", got, want)
		}
		for _, q := range info.Quantizations {
			if q.Parts != 1 || len(q.Files) != 1 {
				t.Fatalf("row %+v should describe exactly one artifact", q)
			}
		}
	})

	t.Run("conflicting shard size keeps shard sets separate", func(t *testing.T) {
		files := append(ggufV2TestShards("a", 100, 150), ggufV2TestShards("b", 100, 250)...)
		info := analyzeGGUFV2(files)
		if info == nil || len(info.Quantizations) != 2 {
			t.Fatalf("got %+v, want two shard sets", info)
		}
		if got, want := info.Quantizations[0].File.Size, int64(350); got != want {
			t.Fatalf("first set size = %d, want %d", got, want)
		}
		if got, want := info.Quantizations[1].File.Size, int64(250); got != want {
			t.Fatalf("second set size = %d, want %d", got, want)
		}
		for _, q := range info.Quantizations {
			if q.Parts != 2 || len(q.Files) != 2 {
				t.Fatalf("set %+v should keep both shards", q)
			}
		}
	})

	t.Run("exact mirror publishes representative shards only", func(t *testing.T) {
		files := append(ggufV2TestShards("a", 100, 150), ggufV2TestShards("b", 100, 150)...)
		info := analyzeGGUFV2(files)
		if info == nil || len(info.Quantizations) != 1 {
			t.Fatalf("got %+v, want one mirrored shard set", info)
		}
		q := info.Quantizations[0]
		if q.Parts != 2 {
			t.Fatalf("Parts = %d, want 2 unique shards", q.Parts)
		}
		if got, want := q.File.Size, int64(250); got != want {
			t.Fatalf("size = %d, want one copy of the set %d", got, want)
		}
		want := []string{
			"a/model-Q4_K_M-00001-of-00002.gguf",
			"a/model-Q4_K_M-00002-of-00002.gguf",
		}
		if strings.Join(q.Files, ",") != strings.Join(want, ",") {
			t.Fatalf("Files = %v, want representative shards %v", q.Files, want)
		}
		repo := &RepoInfo{Repo: "owner/repo", Type: TypeGGUF, GGUF: info, Files: files, SelectableItems: GGUFV2ToSelectableItems(info, files)}
		repo.PopulateDownloadSelection()
		if strings.Join(repo.RecommendedFilters, ",") != strings.Join(want, ",") {
			t.Fatalf("recommended filters = %v, want the same representative shards %v", repo.RecommendedFilters, want)
		}
	})
}

// TestGGUFV2SameDirectoryDistinctArtifactsStaySeparate pins the candidate-key
// refinement: files in one directory form one candidate only when they belong
// to the same artifact (same raw stem and, for split sets, same shard total).
func TestGGUFV2SameDirectoryDistinctArtifactsStaySeparate(t *testing.T) {
	t.Run("dash and underscore spellings", func(t *testing.T) {
		info := analyzeGGUFV2([]FileInfo{
			{Name: "model-Q4_K_M.gguf", Path: "model-Q4_K_M.gguf", Size: 100},
			{Name: "model_Q4_K_M.gguf", Path: "model_Q4_K_M.gguf", Size: 100},
		})
		if info == nil || len(info.Quantizations) != 2 {
			t.Fatalf("got %+v, want two rows: one normalized descriptor is not one artifact", info)
		}
		for _, q := range info.Quantizations {
			if q.Parts != 1 || len(q.Files) != 1 || q.File.Size != 100 {
				t.Fatalf("row %+v merged distinct same-directory artifacts", q)
			}
		}
	})

	t.Run("two split totals", func(t *testing.T) {
		var files []FileInfo
		for _, total := range []int{2, 3} {
			for i := 1; i <= total; i++ {
				name := fmt.Sprintf("model-Q4_K_M-%05d-of-%05d.gguf", i, total)
				files = append(files, FileInfo{Name: name, Path: name, Size: 100})
			}
		}
		info := analyzeGGUFV2(files)
		if info == nil || len(info.Quantizations) != 2 {
			t.Fatalf("got %+v, want one row per shard set", info)
		}
		// Largest first: the 3-shard set (300) precedes the 2-shard set (200).
		if got := info.Quantizations[0]; got.Parts != 3 || got.File.Size != 300 {
			t.Fatalf("first row = %+v, want the 3-shard set", got)
		}
		if got := info.Quantizations[1]; got.Parts != 2 || got.File.Size != 200 {
			t.Fatalf("second row = %+v, want the 2-shard set", got)
		}
	})
}

// TestGGUFV2ExtraGroupsKeepMirrorIdentity covers the same partition rule for
// the non-quantization (format/adapter) rows.
func TestGGUFV2ExtraGroupsKeepMirrorIdentity(t *testing.T) {
	t.Run("adapter copies with conflicting sizes stay separate", func(t *testing.T) {
		items := ggufV2ExtraItems([]FileInfo{
			{Name: "adapter.gguf", Path: "lora/adapter.gguf", Size: 100},
			{Name: "adapter.gguf", Path: "lora-revised/adapter.gguf", Size: 200},
		})
		if len(items) != 2 {
			t.Fatalf("got %d adapter rows, want 2: %+v", len(items), items)
		}
		sizes := map[int64]int{}
		for _, item := range items {
			sizes[item.Size]++
			if len(item.Files) != 1 {
				t.Fatalf("row %q files = %v, want one representative", item.Label, item.Files)
			}
		}
		if sizes[100] != 1 || sizes[200] != 1 || sizes[300] != 0 {
			t.Fatalf("row sizes = %v, want separate 100 and 200 rows", sizes)
		}
	})

	t.Run("format copies with conflicting sizes stay separate", func(t *testing.T) {
		items := ggufV2ExtraItems([]FileInfo{
			{Name: "model.bin", Path: "a/model.bin", Size: 100},
			{Name: "model.bin", Path: "b/model.bin", Size: 200},
		})
		if len(items) != 2 {
			t.Fatalf("got %d format rows, want 2: %+v", len(items), items)
		}
		for _, item := range items {
			if len(item.Files) != 1 {
				t.Fatalf("row %q files = %v, want one representative", item.Label, item.Files)
			}
			if item.Size == 300 {
				t.Fatalf("row %q summed non-mirror copies: %+v", item.Label, item)
			}
		}
	})
}

// TestGGUFV2DraftGGUFIsVariantNotQuantization pins issue #300: a draft GGUF is
// a non-quantization variant row, never a quantization member and never part of
// the recommended selection.
func TestGGUFV2DraftGGUFIsVariantNotQuantization(t *testing.T) {
	for _, tc := range []struct{ name, path string }{
		{"leading draft", "draft-Q4_K_M.gguf"},
		{"nested draft directory", "draft/model-Q4_K_M-draft.gguf"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			files := []FileInfo{
				{Name: "model-Q4_K_M.gguf", Path: "model-Q4_K_M.gguf", Size: 4_000_000_000},
				{Name: filepath.Base(tc.path), Path: tc.path, Size: 1_000_000_000},
			}
			info := analyzeGGUFV2(files)
			if info == nil {
				t.Fatal("analyzeGGUFV2 returned nil")
			}
			for _, q := range info.Quantizations {
				for _, path := range q.Files {
					if path == tc.path {
						t.Fatalf("draft file %q became part of quantization %q", path, q.Name)
					}
				}
			}
			items := GGUFV2ToSelectableItems(info, files)
			var draftRows []SelectableItem
			for _, item := range items {
				for _, path := range item.Files {
					if path == tc.path {
						draftRows = append(draftRows, item)
					}
				}
			}
			if len(draftRows) != 1 {
				t.Fatalf("got %d selectable rows for %q, want 1: %+v", len(draftRows), tc.path, items)
			}
			if got, want := draftRows[0].Category, "variant"; got != want {
				t.Fatalf("draft row category = %q, want %q", got, want)
			}
			repo := &RepoInfo{Repo: "owner/repo", Type: TypeGGUF, GGUF: info, Files: files, SelectableItems: items}
			repo.PopulateDownloadSelection()
			for _, filter := range repo.RecommendedFilters {
				if strings.Contains(filter, filepath.Base(tc.path)) {
					t.Fatalf("draft file leaked into recommended filters: %v", repo.RecommendedFilters)
				}
			}
			recommended := 0
			for _, item := range items {
				if item.Category == "quantization" && item.Recommended {
					recommended++
				}
			}
			if recommended != 1 {
				t.Fatalf("got %d recommended quantization rows, want 1", recommended)
			}
		})
	}
}

// TestGGUFV2AuxiliaryFilesAreNotWeights pins the filename-role exclusion: a
// tokenizer/training/optimizer companion is not a weight-format choice even
// when its extension is weight-like, while real .bin/.pt/.pth weights stay.
func TestGGUFV2AuxiliaryFilesAreNotWeights(t *testing.T) {
	items := ggufV2ExtraItems([]FileInfo{
		{Name: "tokenizer.bin", Path: "tokenizer.bin", Size: 1},
		{Name: "training_args.bin", Path: "training_args.bin", Size: 2},
		{Name: "optimizer.pt", Path: "optimizer.pt", Size: 3},
		{Name: "model.bin", Path: "model.bin", Size: 10},
		{Name: "weights.pt", Path: "weights.pt", Size: 20},
		{Name: "weights.pth", Path: "weights.pth", Size: 30},
	})
	listed := map[string]bool{}
	for _, item := range items {
		if item.Category != "format" {
			t.Errorf("unexpected category %q for %+v", item.Category, item)
		}
		for _, path := range item.Files {
			listed[path] = true
		}
	}
	for _, want := range []string{"model.bin", "weights.pt", "weights.pth"} {
		if !listed[want] {
			t.Errorf("weight file %q was not listed: %+v", want, items)
		}
	}
	for _, unwanted := range []string{"tokenizer.bin", "training_args.bin", "optimizer.pt"} {
		if listed[unwanted] {
			t.Errorf("auxiliary file %q became a weight row: %+v", unwanted, items)
		}
	}
}

// TestGGUFV2TrainingStateFilesAreNotWeights pins the checkpoint-bookkeeping
// family: scheduler, scaler, RNG, optimizer and trainer state share weight-like
// extensions but are never downloadable weight choices, while real weight names
// stay listed.
func TestGGUFV2TrainingStateFilesAreNotWeights(t *testing.T) {
	for _, name := range []string{
		"scheduler.pt", "scaler.pt", "rng_state.pth", "rng_state_0.pth",
		"optim.pt", "trainer_state.bin",
	} {
		t.Run(name, func(t *testing.T) {
			if !ggufV2AuxiliaryFile(name) {
				t.Fatalf("ggufV2AuxiliaryFile(%q) = false, want training state excluded", name)
			}
			for _, item := range ggufV2ExtraItems([]FileInfo{{Name: name, Path: name, Size: 1}}) {
				for _, path := range item.Files {
					if path == name {
						t.Fatalf("training-state file %q became a weight row %+v", name, item)
					}
				}
			}
		})
	}
	for _, name := range []string{"model.bin", "weights.pt", "weights.pth"} {
		if ggufV2AuxiliaryFile(name) {
			t.Fatalf("real weight %q was classified as auxiliary state", name)
		}
	}
}

// TestGGUFV2CustomRuntimeNeverAutoRecommended pins the runtime exclusion for a
// structured label: a chain carrying a PTQ*/PQ* base keeps its full display
// label but is never recommended, with or without a RAM budget. A standard
// chain with the same FAST qualifier stays recommendable.
func TestGGUFV2CustomRuntimeNeverAutoRecommended(t *testing.T) {
	t.Run("PTQ1_0_FAST", func(t *testing.T) {
		info := analyzeGGUFV2([]FileInfo{
			{Name: "model-PTQ1_0-FAST.gguf", Path: "model-PTQ1_0-FAST.gguf", Size: 4_000_000_000},
		})
		if info == nil || len(info.Quantizations) != 1 {
			t.Fatalf("got %+v, want one row", info)
		}
		q := info.Quantizations[0]
		if got, want := q.Name, "PTQ1_0_FAST"; got != want {
			t.Fatalf("label = %q, want the full %q", got, want)
		}
		if !q.CustomRuntime {
			t.Fatalf("CustomRuntime = false for %q", q.Name)
		}
		const budget = int64(1 << 40)
		if got := recommendedQuantIndex(info.Quantizations, budget); got != -1 {
			t.Fatalf("recommended index = %d, want -1 for a custom-runtime packing", got)
		}
		repo := &RepoInfo{Repo: "owner/repo", Type: TypeGGUF, GGUF: info, SelectableItems: GGUFToSelectableItems(info)}
		ApplyGGUFRAMBudget(repo, budget)
		for _, item := range repo.SelectableItems {
			if item.Recommended {
				t.Fatalf("custom-runtime row was recommended: %+v", item)
			}
		}
	})

	t.Run("standard FAST chain stays recommendable", func(t *testing.T) {
		info := analyzeGGUFV2([]FileInfo{
			{Name: "model-Q4_K_M-FAST.gguf", Path: "model-Q4_K_M-FAST.gguf", Size: 4_000_000_000},
		})
		if info == nil || len(info.Quantizations) != 1 {
			t.Fatalf("got %+v, want one row", info)
		}
		q := info.Quantizations[0]
		if q.Name != "Q4_K_M_FAST" || q.CustomRuntime {
			t.Fatalf("row = %+v, want a standard Q4_K_M_FAST chain", q)
		}
		if got := recommendedQuantIndex(info.Quantizations, 1<<40); got != 0 {
			t.Fatalf("recommended index = %d, want 0", got)
		}
	})
}

// TestGGUFV2ParameterCountNeverBecomesQuantLabel pins that a parameter count is
// model identity: the no-anchor fallback must yield Unknown instead of a
// quantization row labeled "8B" for a base-model artifact name.
func TestGGUFV2ParameterCountNeverBecomesQuantLabel(t *testing.T) {
	for _, name := range []string{
		"Llama-3.1-8B.gguf",
		"model-8B.gguf",
		"Qwen2.5-1.5B.gguf",
		"model-A3B-MTP.gguf",
	} {
		t.Run(name, func(t *testing.T) {
			info := analyzeGGUFV2([]FileInfo{{Name: name, Path: name, Size: 1}})
			if info == nil || len(info.Quantizations) != 1 {
				t.Fatalf("analyzeGGUFV2(%q) = %+v, want one row", name, info)
			}
			if got := info.Quantizations[0].Name; got != "Unknown" {
				t.Fatalf("label = %q, want Unknown: a parameter count is never a quant descriptor", got)
			}
		})
	}
}

// TestGGUFV2AnchorlessFallbackNeedsDescriptorShape pins the fallback contract:
// a trailing segment is a descriptor only when it is descriptor-shaped. Model
// qualifiers, parameter counts (including the MoE 8x7B form) and pure numbers
// stay Unknown, while invented format tokens keep a structured label.
func TestGGUFV2AnchorlessFallbackNeedsDescriptorShape(t *testing.T) {
	for _, tc := range []struct{ name, want string }{
		{"Qwen3-30B-A3B-Instruct.gguf", "Unknown"},
		{"Mixtral-8x7B-v0.1.gguf", "Unknown"},
		{"Mixtral-8x7B.gguf", "Unknown"},
		{"model-2024.gguf", "Unknown"},
		{"model.gguf", "Unknown"},
		{"model-ZZ9_XL.gguf", "ZZ9_XL"},
		{"DeepSeek-V4.1-Flash-1214-DSpark.gguf", "DSPARK"},
		{"model-NVFP4.gguf", "NVFP4"},
		{"model-Q5_0_XL.gguf", "Q5_0_XL"},
		{"model-FAST.gguf", "FAST"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			info := analyzeGGUFV2([]FileInfo{{Name: tc.name, Path: tc.name, Size: 1}})
			if info == nil || len(info.Quantizations) != 1 {
				t.Fatalf("analyzeGGUFV2(%q) = %+v, want one row", tc.name, info)
			}
			if got := info.Quantizations[0].Name; got != tc.want {
				t.Fatalf("label = %q, want %q", got, tc.want)
			}
		})
	}
}

// TestGGUFV2AnchorlessNumericSuffixKeepsDescriptor pins the anchorless run
// rule: a trailing number extends a descriptor run (ZZ9_0) instead of erasing
// it, while a number-only tail (2024), a parameter count (8B) and a model
// qualifier (Instruct) stay identity.
func TestGGUFV2AnchorlessNumericSuffixKeepsDescriptor(t *testing.T) {
	for _, tc := range []struct{ name, want string }{
		{"model-ZZ9_0.gguf", "ZZ9_0"},
		{"model-ZZ9_XL.gguf", "ZZ9_XL"},
		{"model-ZZ9_0_4.gguf", "ZZ9_0_4"},
		{"model-ZZ9-v0.gguf", "ZZ9_V0"},
		{"model-2024.gguf", "Unknown"},
		{"Llama-3.1-8B.gguf", "Unknown"},
		{"Meta-Llama-3.1-8B-Instruct.gguf", "Unknown"},
		{"Mixtral-8x7B-v0.1.gguf", "Unknown"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			info := analyzeGGUFV2([]FileInfo{{Name: tc.name, Path: tc.name, Size: 1}})
			if info == nil || len(info.Quantizations) != 1 {
				t.Fatalf("analyzeGGUFV2(%q) = %+v, want one row", tc.name, info)
			}
			if got := info.Quantizations[0].Name; got != tc.want {
				t.Fatalf("label = %q, want %q", got, tc.want)
			}
		})
	}
}

// TestGGUFV2PartSuffixKeepsDeclaredTotal pins that a "partN-of-M" suffix keeps
// its declared total in the shard key: a two-shard set and a three-shard set
// in one directory stay two rows instead of merging into one five-file row.
func TestGGUFV2PartSuffixKeepsDeclaredTotal(t *testing.T) {
	var files []FileInfo
	for _, total := range []int{2, 3} {
		for i := 1; i <= total; i++ {
			name := fmt.Sprintf("model-Q4_K_M-part%d-of-%d.gguf", i, total)
			files = append(files, FileInfo{Name: name, Path: name, Size: 100})
		}
	}
	info := analyzeGGUFV2(files)
	if info == nil || len(info.Quantizations) != 2 {
		t.Fatalf("got %+v, want one row per declared total", info)
	}
	totals := map[int]bool{}
	for _, q := range info.Quantizations {
		totals[q.Parts] = true
		for _, path := range q.Files {
			if !strings.HasSuffix(path, fmt.Sprintf("-of-%d.gguf", q.Parts)) {
				t.Errorf("row with %d parts holds shard %q", q.Parts, path)
			}
		}
	}
	if !totals[2] || !totals[3] {
		t.Fatalf("rows = %+v, want separate 2-shard and 3-shard sets", info.Quantizations)
	}
}

// TestGGUFV2ArtifactSignaturePartitions covers the full artifact-signature
// partition: a single-file form and a split form of one quant stay separate,
// SHA256 separates equal name+size files with different content, and equal
// hashes collapse copies even when a size is stale.
func TestGGUFV2ArtifactSignaturePartitions(t *testing.T) {
	t.Run("single file and split form stay separate", func(t *testing.T) {
		info := analyzeGGUFV2([]FileInfo{
			{Name: "model-Q4_K_M.gguf", Path: "model-Q4_K_M.gguf", Size: 100},
			{Name: "model-Q4_K_M-00001-of-00002.gguf", Path: "model-Q4_K_M-00001-of-00002.gguf", Size: 100},
			{Name: "model-Q4_K_M-00002-of-00002.gguf", Path: "model-Q4_K_M-00002-of-00002.gguf", Size: 100},
		})
		if info == nil || len(info.Quantizations) != 2 {
			t.Fatalf("got %+v, want one single-file row and one split row", info)
		}
		if got, want := info.Quantizations[0].Parts, 2; got != want {
			t.Fatalf("first row Parts = %d, want %d (the split form)", got, want)
		}
		if got, want := info.Quantizations[0].File.Size, int64(200); got != want {
			t.Fatalf("first row size = %d, want %d (the split form)", got, want)
		}
		if got, want := info.Quantizations[1].Parts, 1; got != want {
			t.Fatalf("second row Parts = %d, want %d (the single file)", got, want)
		}
	})

	t.Run("equal name and size with different hashes stay separate", func(t *testing.T) {
		info := analyzeGGUFV2([]FileInfo{
			{Name: "model-Q4_K_M.gguf", Path: "a/model-Q4_K_M.gguf", Size: 100, SHA256: "aaaa"},
			{Name: "model-Q4_K_M.gguf", Path: "b/model-Q4_K_M.gguf", Size: 100, SHA256: "bbbb"},
		})
		if info == nil || len(info.Quantizations) != 2 {
			t.Fatalf("got %+v, want two rows: equal size does not make different content a mirror", info)
		}
		for _, q := range info.Quantizations {
			if q.Parts != 1 || len(q.Files) != 1 {
				t.Fatalf("row %+v should describe exactly one artifact", q)
			}
		}
	})

	t.Run("content-equal copies with a stale size collapse", func(t *testing.T) {
		info := analyzeGGUFV2([]FileInfo{
			{Name: "model-Q4_K_M.gguf", Path: "a/model-Q4_K_M.gguf", Size: 100, SHA256: "same"},
			{Name: "model-Q4_K_M.gguf", Path: "b/model-Q4_K_M.gguf", Size: 200, SHA256: "same"},
		})
		if info == nil || len(info.Quantizations) != 1 {
			t.Fatalf("got %+v, want one artifact: equal hashes are one content", info)
		}
		if q := info.Quantizations[0]; q.Parts != 1 || len(q.Files) != 1 {
			t.Fatalf("row %+v should publish one representative", q)
		}
		if got := info.Quantizations[0].File.Size; got == 300 {
			t.Fatalf("size = %d, summed stale mirror copies", got)
		}
	})
}

// TestGGUFV2QualityAliases pins the enrichment-only alias map: a parsed
// spelling borrows the quality of its canonical table key while the display
// label stays exactly as parsed.
func TestGGUFV2QualityAliases(t *testing.T) {
	for _, tc := range []struct{ label, canonical string }{
		{"FP16", "F16"},
		{"FP32", "F32"},
		{"MXFP4", "MXFP4_MOE"},
	} {
		t.Run(tc.label, func(t *testing.T) {
			wantQuality, _ := ggufV2QualityAndDescription(tc.canonical)
			gotQuality, _ := ggufV2QualityAndDescription(tc.label)
			if gotQuality != wantQuality {
				t.Fatalf("quality(%q) = %d, want %d from %q", tc.label, gotQuality, wantQuality, tc.canonical)
			}
			name := "model-" + tc.label + ".gguf"
			info := analyzeGGUFV2([]FileInfo{{Name: name, Path: name, Size: 1}})
			if info == nil || len(info.Quantizations) != 1 {
				t.Fatalf("analyzeGGUFV2(%q) = %+v, want one row", name, info)
			}
			if got := info.Quantizations[0].Name; got != tc.label {
				t.Fatalf("label = %q, want the parsed spelling %q", got, tc.label)
			}
		})
	}
}

// TestGGUFV2ExtraGroupsUseArtifactSignature covers the same partition rule for
// the non-quantization (format/adapter) rows.
func TestGGUFV2ExtraGroupsUseArtifactSignature(t *testing.T) {
	t.Run("equal name and size with different hashes stay separate", func(t *testing.T) {
		items := ggufV2ExtraItems([]FileInfo{
			{Name: "adapter.gguf", Path: "a/adapter.gguf", Size: 100, SHA256: "aaaa"},
			{Name: "adapter.gguf", Path: "b/adapter.gguf", Size: 100, SHA256: "bbbb"},
		})
		if len(items) != 2 {
			t.Fatalf("got %d adapter rows, want 2: %+v", len(items), items)
		}
		for _, item := range items {
			if len(item.Files) != 1 {
				t.Fatalf("row %q files = %v, want one representative", item.Label, item.Files)
			}
		}
	})

	t.Run("content-equal copies with a stale size collapse", func(t *testing.T) {
		items := ggufV2ExtraItems([]FileInfo{
			{Name: "adapter.gguf", Path: "a/adapter.gguf", Size: 100, SHA256: "same"},
			{Name: "adapter.gguf", Path: "b/adapter.gguf", Size: 200, SHA256: "same"},
		})
		if len(items) != 1 {
			t.Fatalf("got %d adapter rows, want 1: %+v", len(items), items)
		}
		if len(items[0].Files) != 1 || items[0].Size == 300 {
			t.Fatalf("row = %+v, want one representative and no summed stale copies", items[0])
		}
	})
}

// TestGGUFV2FormatShardsGroupByArtifact pins that split non-GGUF weight shards
// form one row per artifact (the shard suffix is stripped from the grouping
// stem) while the row keeps every exact shard path.
func TestGGUFV2FormatShardsGroupByArtifact(t *testing.T) {
	for _, ext := range []string{"safetensors", "bin"} {
		t.Run(ext, func(t *testing.T) {
			first := fmt.Sprintf("model-00001-of-00002.%s", ext)
			second := fmt.Sprintf("model-00002-of-00002.%s", ext)
			items := ggufV2ExtraItems([]FileInfo{
				{Name: first, Path: first, Size: 100},
				{Name: second, Path: second, Size: 200},
			})
			if len(items) != 1 {
				t.Fatalf("got %d format rows, want 1: %+v", len(items), items)
			}
			item := items[0]
			if item.Category != "format" {
				t.Fatalf("category = %q, want format", item.Category)
			}
			if item.Size != 300 {
				t.Fatalf("size = %d, want both shards 300", item.Size)
			}
			if got, want := strings.Join(item.Files, ","), first+","+second; got != want {
				t.Fatalf("Files = %v, want the exact shard paths %v", item.Files, want)
			}
		})
	}
}

// TestGGUFV2AdapterOnlyRepoKeepsModelInfo pins that a repo holding only adapter
// GGUFs still yields GGUF info (the gate for model-chain building) with the
// model name derived from the adapter name, and no adapter quantization rows.
func TestGGUFV2AdapterOnlyRepoKeepsModelInfo(t *testing.T) {
	files := []FileInfo{
		{Name: "MyModel-7B-Q4_K_M-lora.gguf", Path: "lora/MyModel-7B-Q4_K_M-lora.gguf", Size: 100},
	}
	info := analyzeGGUFV2(files)
	if info == nil {
		t.Fatal("analyzeGGUFV2 returned nil for an adapter-only repository")
	}
	if got, want := info.ModelName, "MyModel 7B"; got != want {
		t.Fatalf("ModelName = %q, want %q", got, want)
	}
	if got, want := info.ParameterCount, "7B"; got != want {
		t.Fatalf("ParameterCount = %q, want %q", got, want)
	}
	for _, q := range info.Quantizations {
		for _, path := range q.Files {
			if path == files[0].Path {
				t.Fatalf("adapter %q became quantization %q", path, q.Name)
			}
		}
	}
	items := GGUFV2ToSelectableItems(info, files)
	adapterRows := 0
	for _, item := range items {
		for _, path := range item.Files {
			if path != files[0].Path {
				continue
			}
			adapterRows++
			if item.Category == "quantization" {
				t.Fatalf("adapter row category = %q, want a non-quantization category", item.Category)
			}
		}
	}
	if adapterRows != 1 {
		t.Fatalf("got %d selectable rows for the adapter, want 1: %+v", adapterRows, items)
	}
}

// TestGGUFV2AdapterOnlyRepoBuildsModelChain proves the adapter-only info keeps
// the lineage path alive: the chain is populated from card metadata exactly as
// it would be for a repo with ordinary weights.
func TestGGUFV2AdapterOnlyRepoBuildsModelChain(t *testing.T) {
	files := []FileInfo{
		{Name: "MyModel-7B-Q4_K_M-lora.gguf", Path: "lora/MyModel-7B-Q4_K_M-lora.gguf", Size: 100},
	}
	tree := make([]map[string]any, 0, len(files))
	for _, f := range files {
		tree = append(tree, map[string]any{"type": "file", "path": f.Path, "size": f.Size})
	}
	hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.Contains(r.URL.Path, "/datasets/"):
			http.NotFound(w, r)
		case r.URL.Path == "/api/models/owner/adapter":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":       "owner/adapter",
				"tags":     []string{"base_model:adapter:owner/base"},
				"cardData": map[string]any{"base_model": "owner/base"},
			})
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

	analyzer := NewAnalyzer(AnalyzerOptions{Endpoint: hub.URL, HTTPClient: hub.Client(), AnalyzerVersion: 2})
	info, err := analyzer.AnalyzeWithRevision(context.Background(), "owner/adapter", false, "main")
	if err != nil {
		t.Fatalf("analyze: %v", err)
	}
	if info.GGUF == nil {
		t.Fatal("GGUF info is nil, so the model chain was never built")
	}
	chain := info.GGUF.ModelChain
	if len(chain) != 2 {
		t.Fatalf("model chain = %+v, want base and current", chain)
	}
	if chain[0].Repo != "owner/base" || chain[1].Repo != "owner/adapter" || !chain[1].IsCurrent || chain[1].Relation != "adapter" {
		t.Fatalf("model chain = %+v, want owner/base then the current adapter repo", chain)
	}
}

// TestGGUFV2DraftOnlyRepoKeepsModelInfo pins that a repo holding only draft
// GGUFs still yields GGUF info with model name and parameter count derived
// from the draft name, and keeps the draft as a variant row without
// quantization membership.
func TestGGUFV2DraftOnlyRepoKeepsModelInfo(t *testing.T) {
	files := []FileInfo{
		{Name: "MyModel-7B-Q4_K_M-draft.gguf", Path: "draft/MyModel-7B-Q4_K_M-draft.gguf", Size: 100},
	}
	info := analyzeGGUFV2(files)
	if info == nil {
		t.Fatal("analyzeGGUFV2 returned nil for a draft-only repository")
	}
	if got, want := info.ModelName, "MyModel 7B"; got != want {
		t.Fatalf("ModelName = %q, want %q", got, want)
	}
	if got, want := info.ParameterCount, "7B"; got != want {
		t.Fatalf("ParameterCount = %q, want %q", got, want)
	}
	for _, q := range info.Quantizations {
		for _, path := range q.Files {
			if path == files[0].Path {
				t.Fatalf("draft %q became quantization %q", path, q.Name)
			}
		}
	}
	variantRows := 0
	for _, item := range GGUFV2ToSelectableItems(info, files) {
		for _, path := range item.Files {
			if path != files[0].Path {
				continue
			}
			variantRows++
			if item.Category == "quantization" {
				t.Fatalf("draft row category = %q, want a non-quantization category", item.Category)
			}
		}
	}
	if variantRows != 1 {
		t.Fatalf("got %d selectable rows for the draft, want 1", variantRows)
	}
}

// TestGGUFV2DraftOnlyRepoBuildsModelChain proves the draft-only info keeps the
// lineage path alive: the chain is populated from card metadata exactly as it
// would be for a repo with ordinary weights.
func TestGGUFV2DraftOnlyRepoBuildsModelChain(t *testing.T) {
	files := []FileInfo{
		{Name: "MyModel-7B-Q4_K_M-draft.gguf", Path: "draft/MyModel-7B-Q4_K_M-draft.gguf", Size: 100},
	}
	tree := make([]map[string]any, 0, len(files))
	for _, f := range files {
		tree = append(tree, map[string]any{"type": "file", "path": f.Path, "size": f.Size})
	}
	hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.Contains(r.URL.Path, "/datasets/"):
			http.NotFound(w, r)
		case r.URL.Path == "/api/models/owner/draft":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":       "owner/draft",
				"tags":     []string{"base_model:finetune:owner/base"},
				"cardData": map[string]any{"base_model": "owner/base"},
			})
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

	analyzer := NewAnalyzer(AnalyzerOptions{Endpoint: hub.URL, HTTPClient: hub.Client(), AnalyzerVersion: 2})
	info, err := analyzer.AnalyzeWithRevision(context.Background(), "owner/draft", false, "main")
	if err != nil {
		t.Fatalf("analyze: %v", err)
	}
	if info.GGUF == nil {
		t.Fatal("GGUF info is nil, so the model chain was never built")
	}
	chain := info.GGUF.ModelChain
	if len(chain) != 2 {
		t.Fatalf("model chain = %+v, want base and current", chain)
	}
	if chain[0].Repo != "owner/base" || chain[1].Repo != "owner/draft" || !chain[1].IsCurrent {
		t.Fatalf("model chain = %+v, want owner/base then the current draft repo", chain)
	}
}

// TestGGUFV2ChainStopsAtIdentityWords guards the chain boundary against
// absorbing adjacent model-identity words.
func TestGGUFV2ChainStopsAtIdentityWords(t *testing.T) {
	for _, tc := range []struct{ name, want string }{
		{"qwen3vl_32b_minimax_h3-Q2_K_M.gguf", "Q2_K_M"},
		{"gemma-3-4b-it-q4_0.gguf", "Q4_0"},
		{"tinyllama-1.1b-chat-v1.0.Q4_K_M.gguf", "Q4_K_M"},
		{"Meta-Llama-3.1-8B-Instruct-f32.gguf", "F32"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			desc := parseGGUFV2Descriptor(FileInfo{Name: tc.name, Path: tc.name})
			if got := desc.Label(); got != tc.want {
				t.Fatalf("label = %q, want %q", got, tc.want)
			}
			if strings.Contains(desc.Identity, "q2_k") {
				t.Fatalf("identity %q absorbed the quant chain", desc.Identity)
			}
		})
	}
}
