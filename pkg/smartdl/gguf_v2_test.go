// Copyright 2025
// SPDX-License-Identifier: Apache-2.0

package smartdl

import (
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
