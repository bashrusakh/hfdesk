// Copyright 2026
// SPDX-License-Identifier: Apache-2.0

package smartdl

import (
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func assertDeepEqual(t *testing.T, label string, got, want any) {
	t.Helper()
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("%s = %#v, want %#v", label, got, want)
	}
}

// TestGGUFV2ArtifactsOptIn pins that Analyzer 2 emits only quantization and
// vision rows by default and includes variant/format rows only when requested;
// unknown library artifact tokens are ignored.
func TestGGUFV2ArtifactsOptIn(t *testing.T) {
	files := []FileInfo{
		{Name: "model-NVFP4.gguf", Path: "model-NVFP4.gguf", Size: 100},
		{Name: "model-Q4_K_M-lora.gguf", Path: "model-Q4_K_M-lora.gguf", Size: 20},
		{Name: "model-Q4_K_M-draft.gguf", Path: "model-Q4_K_M-draft.gguf", Size: 30},
		{Name: "weights.bin", Path: "weights.bin", Size: 5},
	}
	info := analyzeGGUFV2(files)
	if info == nil {
		t.Fatal("analyzeGGUFV2 returned nil")
	}
	for _, tc := range []struct {
		name        string
		artifacts   []string
		wantVariant int
		wantFormat  int
	}{
		{"default", nil, 0, 0},
		{"variant", []string{"variant"}, 2, 0},
		{"format", []string{"format"}, 0, 1},
		{"both", []string{"variant", "format"}, 2, 1},
		{"both reversed", []string{"format", "variant"}, 2, 1},
		{"unknown ignored", []string{"bogus"}, 0, 0},
		{"unknown beside variant", []string{"variant", "bogus"}, 2, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			items := GGUFV2ToSelectableItems(info, files, tc.artifacts...)
			counts := map[string]int{}
			var quantLabels []string
			for _, item := range items {
				counts[item.Category]++
				if item.Category == "quantization" {
					quantLabels = append(quantLabels, item.Label)
				}
			}
			if counts["quantization"] != 1 || strings.Join(quantLabels, ",") != "NVFP4" {
				t.Fatalf("quantization rows = %v, want NVFP4", quantLabels)
			}
			if counts["variant"] != tc.wantVariant || counts["format"] != tc.wantFormat {
				t.Fatalf("variant/format rows = %d/%d, want %d/%d: %+v",
					counts["variant"], counts["format"], tc.wantVariant, tc.wantFormat, items)
			}
		})
	}
}

// TestGGUFV2MirrorAlternateFiles pins that collapsed SHA256 mirror copies keep
// the canonical file set in Files and expose every other complete candidate set
// in AlternateFiles, deterministically, for quantizations and opt-in extras.
func TestGGUFV2MirrorAlternateFiles(t *testing.T) {
	shardPaths := func(dir string) []string {
		return []string{
			dir + "/model-Q4_K_M-00001-of-00002.gguf",
			dir + "/model-Q4_K_M-00002-of-00002.gguf",
		}
	}
	withDigests := func(files []FileInfo) []FileInfo {
		for i := range files {
			files[i].SHA256 = "sha-" + filepath.Base(files[i].Name)
		}
		return files
	}

	t.Run("quant shard mirrors", func(t *testing.T) {
		for _, tc := range []struct {
			name      string
			dirs      []string
			sizes     []int64
			wantFiles []string
			wantAlt   [][]string
			wantSize  int64
		}{
			{"two copies", []string{"a", "b"}, []int64{100, 150}, shardPaths("a"), [][]string{shardPaths("b")}, 250},
			{"three copies deterministic", []string{"c", "a", "b"}, []int64{10, 20}, shardPaths("a"), [][]string{shardPaths("b"), shardPaths("c")}, 30},
		} {
			t.Run(tc.name, func(t *testing.T) {
				var files []FileInfo
				for _, dir := range tc.dirs {
					files = append(files, ggufV2TestShards(dir, tc.sizes...)...)
				}
				files = withDigests(files)
				info := analyzeGGUFV2(files)
				if info == nil || len(info.Quantizations) != 1 {
					t.Fatalf("got %+v, want one mirrored shard row", info)
				}
				q := info.Quantizations[0]
				assertDeepEqual(t, "files", q.Files, tc.wantFiles)
				assertDeepEqual(t, "alternate_files", q.AlternateFiles, tc.wantAlt)
				if q.Parts != 2 || q.File.Size != tc.wantSize {
					t.Fatalf("parts/size = %d/%d, want 2/%d", q.Parts, q.File.Size, tc.wantSize)
				}
				items := GGUFV2ToSelectableItems(info, files)
				var quant *SelectableItem
				for i := range items {
					if items[i].Category == "quantization" {
						quant = &items[i]
					}
				}
				if quant == nil {
					t.Fatalf("missing quantization item in %+v", items)
				}
				assertDeepEqual(t, "item files", quant.Files, tc.wantFiles)
				assertDeepEqual(t, "item alternate_files", quant.AlternateFiles, tc.wantAlt)
				if quant.Size != tc.wantSize {
					t.Fatalf("item size = %d, want %d", quant.Size, tc.wantSize)
				}
			})
		}
	})

	t.Run("single artifact and missing digests have no alternates", func(t *testing.T) {
		singleFiles := []FileInfo{{
			Name: "model-Q4_K_M.gguf", Path: "model-Q4_K_M.gguf", Size: 100, SHA256: "sha",
		}}
		single := analyzeGGUFV2(singleFiles)
		if single == nil || len(single.Quantizations) != 1 || single.Quantizations[0].AlternateFiles != nil {
			t.Fatalf("single artifact = %+v, want nil alternates", single)
		}
		for _, item := range GGUFV2ToSelectableItems(single, singleFiles) {
			if item.AlternateFiles != nil {
				t.Fatalf("single item has alternates: %+v", item)
			}
		}

		files := append(ggufV2TestShards("a", 100, 150), ggufV2TestShards("b", 100, 150)...)
		info := analyzeGGUFV2(files)
		if info == nil || len(info.Quantizations) != 2 {
			t.Fatalf("got %+v, want two separate rows without digests", info)
		}
		for _, q := range info.Quantizations {
			if q.AlternateFiles != nil {
				t.Fatalf("row %+v has alternates without digests", q)
			}
		}
	})

	t.Run("format and variant extras expose alternates", func(t *testing.T) {
		for _, tc := range []struct {
			name      string
			files     []FileInfo
			artifact  string
			wantFiles []string
			wantAlt   [][]string
			wantSize  int64
		}{
			{
				name: "format",
				files: []FileInfo{
					{Name: "model-00001-of-00002.bin", Path: "a/model-00001-of-00002.bin", Size: 100, SHA256: "one"},
					{Name: "model-00002-of-00002.bin", Path: "a/model-00002-of-00002.bin", Size: 200, SHA256: "two"},
					{Name: "model-00001-of-00002.bin", Path: "b/model-00001-of-00002.bin", Size: 100, SHA256: "one"},
					{Name: "model-00002-of-00002.bin", Path: "b/model-00002-of-00002.bin", Size: 200, SHA256: "two"},
				},
				artifact:  "format",
				wantFiles: []string{"a/model-00001-of-00002.bin", "a/model-00002-of-00002.bin"},
				wantAlt:   [][]string{{"b/model-00001-of-00002.bin", "b/model-00002-of-00002.bin"}},
				wantSize:  300,
			},
			{
				name: "variant",
				files: []FileInfo{
					{Name: "adapter.gguf", Path: "a/adapter.gguf", Size: 100, SHA256: "same"},
					{Name: "adapter.gguf", Path: "b/adapter.gguf", Size: 100, SHA256: "same"},
				},
				artifact:  "variant",
				wantFiles: []string{"a/adapter.gguf"},
				wantAlt:   [][]string{{"b/adapter.gguf"}},
				wantSize:  100,
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				items := GGUFV2ToSelectableItems(&GGUFInfo{}, tc.files, tc.artifact)
				if len(items) != 1 {
					t.Fatalf("items = %+v, want one %s row", items, tc.artifact)
				}
				item := items[0]
				if item.Category != tc.artifact || item.Size != tc.wantSize {
					t.Fatalf("item category/size = %q/%d, want %q/%d", item.Category, item.Size, tc.artifact, tc.wantSize)
				}
				assertDeepEqual(t, "files", item.Files, tc.wantFiles)
				assertDeepEqual(t, "alternate_files", item.AlternateFiles, tc.wantAlt)
			})
		}
	})

	t.Run("analyzer 1 rows have no alternates", func(t *testing.T) {
		files := []FileInfo{
			{Name: "model-Q4_K_M.gguf", Path: "a/model-Q4_K_M.gguf", Size: 100, SHA256: "same"},
			{Name: "model-Q4_K_M.gguf", Path: "b/model-Q4_K_M.gguf", Size: 100, SHA256: "same"},
		}
		info := analyzeGGUF(files)
		if info == nil || len(info.Quantizations) != 2 {
			t.Fatalf("got %+v, want two Analyzer 1 rows", info)
		}
		for _, q := range info.Quantizations {
			if q.AlternateFiles != nil {
				t.Fatalf("Analyzer 1 quantization has alternates: %+v", q)
			}
		}
		for _, item := range GGUFToSelectableItems(info) {
			if item.AlternateFiles != nil {
				t.Fatalf("Analyzer 1 item has alternates: %+v", item)
			}
		}
	})
}
