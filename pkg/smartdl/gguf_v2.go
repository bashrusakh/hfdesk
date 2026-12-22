// Copyright 2025
// SPDX-License-Identifier: Apache-2.0

package smartdl

import (
	"fmt"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"unicode"
)

// Analyzer 2 GGUF pipeline.
//
// Analyzer 2 is an additive, opt-in alternative to the Analyzer 1 GGUF
// pipeline (analyzeGGUF). Analyzer 1 enumerates exact quantization tokens with
// quantPattern and falls back to an "Unknown" row for anything else. Analyzer 2
// instead parses each artifact name structurally: the basename is split into
// segments and read right-to-left as a shard suffix, a quantization-descriptor
// chain, role segments, and the model identity remainder. Chain recognition is
// driven by segment shape and position, so an invented token such as
// "Q5_0_XL" or "NVFP4" keeps a structured label instead of "Unknown".
//
// Analyzer 2 owns only its own code path. The shared extractor in gguf.go, the
// Analyzer 1 entry points, and the server cache classifiers are untouched; the
// two pipelines produce the same types (GGUFInfo/SelectableItem) so every
// existing consumer keeps working.

// ggufV2Descriptor is the structural parse of one GGUF artifact name.
type ggufV2Descriptor struct {
	// Identity is the normalized model identity (segments outside the quant
	// chain, excluding MTP/role markers), used to group artifacts without
	// regard to their directory.
	Identity string
	// Chain is the normalized quantization-descriptor chain, e.g.
	// ["IQ2","XS","ENGRAM","Q2","K"]. It is empty only for a truly bare
	// artifact name.
	Chain []string
	// MTP marks a Multi-Token Prediction variant, matching Analyzer 1's
	// GGUFQuantization.IsMTP distinction.
	MTP bool
}

// Label returns the display label of the descriptor: the full normalized
// chain. A truly bare artifact name (for example model.gguf) stays "Unknown";
// any distinguishing segment produces a structured label.
func (d ggufV2Descriptor) Label() string {
	if len(d.Chain) == 0 {
		return "Unknown"
	}
	if len(d.Chain) == 1 && ggufV2GenericStem(d.Chain[0]) {
		return "Unknown"
	}
	return strings.Join(d.Chain, "_")
}

// ggufV2GenericStem reports whether a lone segment carries no distinguishing
// information, so a bare model.gguf keeps Analyzer 1's Unknown label.
func ggufV2GenericStem(seg string) bool {
	switch seg {
	case "MODEL", "GGUF", "WEIGHTS", "LM":
		return true
	}
	return false
}

// ggufV2Segments splits an artifact name into alphanumeric segments, dropping
// separator runs (hyphen, underscore, dot, whitespace).
func ggufV2Segments(name string) []string {
	return strings.FieldsFunc(name, func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r)
	})
}

// ggufV2PartSuffixPattern matches the "partN" / "partN-of-M" shard spellings
// that some producers use instead of the "N-of-M" form owned by
// splitSuffixPattern.
var ggufV2PartSuffixPattern = regexp.MustCompile(`(?i)[-_. ]part[-_]?(\d+)(?:[-_ ]of[-_ ](\d+))?$`)

// ggufV2ParamCountPattern matches parameter-count segments (7B, 1.5B, A3B).
// They bound the quant chain: a parameter count is model identity, never a
// quantization descriptor.
var ggufV2ParamCountPattern = regexp.MustCompile(`(?i)^A?\d+(?:\.\d+)?B$`)

// ggufV2ArtifactStem removes the shard suffix (the shared "N-of-M" grammar,
// the "partN" forms, and the legacy .gguf-split extension) and the GGUF
// extension, returning the name the structural parser reads. Stripping
// repeats because spellings can combine (a "partN" tail after an "N-of-M"
// group); every step only removes characters, so it terminates.
func ggufV2ArtifactStem(name string) string {
	base := filepath.Base(name)
	for {
		previous := base
		if stripped := stripSplitSuffix(base); stripped != base {
			base = stripped
		}
		base = trimGGUFSuffix(base)
		if loc := ggufV2PartSuffixPattern.FindStringIndex(base); loc != nil {
			base = base[:loc[0]]
		}
		if base == previous {
			return base
		}
	}
}

// ggufV2StrongQuant reports whether seg begins a recognizable quantization
// family (Q4, IQ2, BF16, FP16, MXFP4, NVFP4, APEX, PTQ1, PQ2, ...). It matches
// the family shape, not a full dictionary entry, so unknown members of a known
// family stay structured.
func ggufV2StrongQuant(seg string) bool {
	s := strings.ToUpper(seg)
	if s == "APEX" {
		return true
	}
	// Longest family prefixes first so MXFP4 is not read as MX + "FP4".
	for _, family := range []string{"MXFP", "NVFP", "PTQ", "PQ", "IQ", "BF", "FP", "MX", "NV", "Q", "F"} {
		if !strings.HasPrefix(s, family) {
			continue
		}
		rest := s[len(family):]
		if rest != "" && rest[0] >= '0' && rest[0] <= '9' {
			return true
		}
	}
	return false
}

// ggufV2ChainModifiers are word segments that belong to a quant chain even
// though they carry no digits: producer prefixes, profile names and the
// descriptors that qualifiers such as Engram/PLE/Fast add between quants.
var ggufV2ChainModifiers = map[string]bool{
	"UD":       true, // unsloth dynamic prefix
	"ENGRAM":   true,
	"PLE":      true,
	"FAST":     true,
	"QUALITY":  true,
	"BALANCED": true,
	"COMPACT":  true,
	"MINI":     true,
}

// ggufV2RoleSegment reports whether a segment is an artifact-role word that
// bounds the quant chain instead of joining it.
func ggufV2RoleSegment(seg string) bool {
	switch strings.ToUpper(seg) {
	case "MTP", "MMPROJ", "LORA", "ADAPTER", "IMATRIX":
		return true
	}
	return false
}

// ggufV2SuffixAtom reports whether seg may extend a chain on its right side:
// bit-width suffixes, K-quant size suffixes and numeric profile suffixes
// (Q4_0_4_4). Bare numbers are allowed only here, never to the left of an
// anchor, so "v1.0" before a quant never joins the chain.
func ggufV2SuffixAtom(seg string) bool {
	s := strings.ToUpper(seg)
	if allDigits([]byte(s)) {
		return true
	}
	switch s {
	case "K", "M", "S", "L", "XL", "XXL", "XS", "XXS", "NL", "MOE", "I":
		return true
	}
	return false
}

// ggufV2LeftAtom is the left-side counterpart: letter suffixes may precede an
// anchor (IQ2_XS) but bare numbers may not.
func ggufV2LeftAtom(seg string) bool {
	s := strings.ToUpper(seg)
	switch s {
	case "K", "M", "S", "L", "XL", "XXL", "XS", "XXS", "NL", "MOE", "I":
		return true
	}
	return false
}

// ggufV2HasLetterAndDigit reports whether seg mixes letters and digits.
func ggufV2HasLetterAndDigit(seg string) bool {
	hasLetter, hasDigit := false, false
	for _, r := range seg {
		if unicode.IsLetter(r) {
			hasLetter = true
		}
		if unicode.IsDigit(r) {
			hasDigit = true
		}
	}
	return hasLetter && hasDigit
}

// ggufV2RightChainSegment reports whether seg extends a chain to the right of
// an anchor.
func ggufV2RightChainSegment(seg string) bool {
	s := strings.ToUpper(seg)
	if ggufV2RoleSegment(seg) || ggufV2ParamCountPattern.MatchString(s) {
		return false
	}
	if ggufV2SuffixAtom(seg) || ggufV2ChainModifiers[s] || ggufV2StrongQuant(seg) {
		return true
	}
	return ggufV2HasLetterAndDigit(s)
}

// ggufV2LeftChainSegment reports whether seg extends a chain to the left of an
// anchor.
func ggufV2LeftChainSegment(seg string) bool {
	s := strings.ToUpper(seg)
	if ggufV2RoleSegment(seg) || ggufV2ParamCountPattern.MatchString(s) {
		return false
	}
	return ggufV2StrongQuant(seg) || ggufV2ChainModifiers[s] || ggufV2LeftAtom(seg)
}

// ggufV2QuantChain locates the quant-descriptor chain inside segs. It returns
// the half-open segment range and whether a strong quant family anchored it.
// Without an anchor it falls back to the trailing descriptor-shaped run so a
// name like "model-ZZ9_XL.gguf" still yields a structured label instead of
// Unknown.
func ggufV2QuantChain(segs []string) (start, end int, strong bool) {
	anchor := -1
	for i := len(segs) - 1; i >= 0; i-- {
		if ggufV2StrongQuant(segs[i]) {
			anchor = i
			break
		}
	}
	if anchor < 0 {
		// Role words (MTP) are never chain members: trim them from the tail
		// first so a name like "...-MTP.gguf" does not label itself MTP.
		end := len(segs)
		for end > 0 && ggufV2RoleSegment(segs[end-1]) {
			end--
		}
		if end == 0 {
			return 0, 0, false
		}
		start = end - 1
		for start > 0 {
			prev := segs[start-1]
			s := strings.ToUpper(prev)
			if ggufV2RoleSegment(prev) || ggufV2ParamCountPattern.MatchString(s) {
				break
			}
			if ggufV2LeftAtom(prev) || ggufV2ChainModifiers[s] || ggufV2HasLetterAndDigit(s) {
				start--
				continue
			}
			break
		}
		return start, end, false
	}
	start, end = anchor, anchor+1
	for end < len(segs) && ggufV2RightChainSegment(segs[end]) {
		end++
	}
	for start > 0 && ggufV2LeftChainSegment(segs[start-1]) {
		start--
	}
	return start, end, true
}

// ggufV2ChainFromDirectory retries chain recognition on the directory segments
// for split shards whose quantization token lives in the containing folder
// (variants/Q4_K_M/shard-00001-of-00002.gguf), mirroring Analyzer 1's path
// candidate. Only a strong anchor is accepted; the basename fallback was
// already tried.
func ggufV2ChainFromDirectory(f FileInfo, segs []string, start, end int) (ggufV2Descriptor, bool) {
	dirSegs := ggufV2Segments(filepath.Dir(f.Path))
	dirStart, dirEnd, strong := ggufV2QuantChain(dirSegs)
	if !strong {
		return ggufV2Descriptor{}, false
	}
	identitySegs := append([]string{}, dirSegs[:dirStart]...)
	identitySegs = append(identitySegs, segs[:start]...)
	identitySegs = append(identitySegs, segs[end:]...)
	return ggufV2Descriptor{
		Identity: ggufV2Identity(identitySegs),
		Chain:    ggufV2NormalizeChain(dirSegs[dirStart:dirEnd]),
		MTP:      hasMTPMarker(f.Name),
	}, true
}

// ggufV2Identity normalizes identity segments for directory-agnostic grouping.
func ggufV2Identity(segs []string) string {
	parts := make([]string, 0, len(segs))
	for _, seg := range segs {
		if ggufV2RoleSegment(seg) {
			continue
		}
		parts = append(parts, strings.ToLower(seg))
	}
	return strings.Join(parts, "_")
}

// ggufV2NormalizeChain uppercases chain segments.
func ggufV2NormalizeChain(segs []string) []string {
	out := make([]string, 0, len(segs))
	for _, seg := range segs {
		out = append(out, strings.ToUpper(seg))
	}
	return out
}

// parseGGUFV2Descriptor parses one GGUF file name into identity, chain and MTP
// flag. The shard suffix is parsed first (and removed), then the chain is read
// right-to-left, leaving the identity remainder to its left (and any role
// marker to its right).
func parseGGUFV2Descriptor(f FileInfo) ggufV2Descriptor {
	segs := ggufV2Segments(ggufV2ArtifactStem(f.Name))
	start, end, strong := ggufV2QuantChain(segs)
	if !strong {
		if desc, ok := ggufV2ChainFromDirectory(f, segs, start, end); ok {
			return desc
		}
	}
	identitySegs := append([]string{}, segs[:start]...)
	identitySegs = append(identitySegs, segs[end:]...)
	return ggufV2Descriptor{
		Identity: ggufV2Identity(identitySegs),
		Chain:    ggufV2NormalizeChain(segs[start:end]),
		MTP:      hasMTPMarker(f.Name),
	}
}

// ggufV2QualityAndDescription enriches a structured chain from the existing
// Analyzer 1 maps when a known base is recognizable, and otherwise returns a
// neutral rating and a generic description. It never returns the literal
// "Unknown" description.
func ggufV2QualityAndDescription(label string) (int, string) {
	base := strings.TrimPrefix(label, "UD_")
	if quality, ok := quantQuality[base]; ok {
		desc := quantDescriptions[base]
		if desc == "" {
			desc = "GGUF quantization"
		}
		return quality, desc
	}
	atoms := strings.Split(base, "_")
	for i := len(atoms); i >= 1; i-- {
		if quality, ok := quantQuality[strings.Join(atoms[:i], "_")]; ok {
			desc := quantDescriptions[strings.Join(atoms[:i], "_")]
			if desc == "" {
				desc = "GGUF quantization"
			}
			return quality, desc
		}
	}
	for i := 1; i < len(atoms); i++ {
		if quality, ok := quantQuality[strings.Join(atoms[i:], "_")]; ok {
			desc := quantDescriptions[strings.Join(atoms[i:], "_")]
			if desc == "" {
				desc = "GGUF quantization"
			}
			return quality, desc
		}
	}
	return 3, "GGUF quantization"
}

// ggufV2DedupFiles returns one representative per exact (basename, size)
// mirror and the deduplicated total size. Callers keep every path for the
// artifact's Files list but must not double-count mirrored copies in Parts or
// the displayed size.
func ggufV2DedupFiles(files []FileInfo) ([]FileInfo, int64) {
	sorted := append([]FileInfo(nil), files...)
	sort.Slice(sorted, func(i, j int) bool {
		if sorted[i].Name != sorted[j].Name {
			return sorted[i].Name < sorted[j].Name
		}
		return sorted[i].Path < sorted[j].Path
	})
	seen := make(map[string]bool, len(sorted))
	unique := make([]FileInfo, 0, len(sorted))
	var total int64
	for _, f := range sorted {
		key := f.Name + "\x00" + strconv.FormatInt(f.Size, 10)
		if seen[key] {
			continue
		}
		seen[key] = true
		unique = append(unique, f)
		total += f.Size
	}
	return unique, total
}

// ggufV2FilePaths returns every repository path of a file set, sorted.
func ggufV2FilePaths(files []FileInfo) []string {
	paths := make([]string, 0, len(files))
	for _, f := range files {
		paths = append(paths, f.Path)
	}
	sort.Strings(paths)
	return paths
}

// ggufV2Quantization assembles one quantization row from every file of a
// structural group.
func ggufV2Quantization(desc ggufV2Descriptor, files []FileInfo) GGUFQuantization {
	unique, totalSize := ggufV2DedupFiles(files)
	rep := unique[0]
	rep.Size = totalSize
	rep.SizeHuman = humanSize(totalSize)

	label := desc.Label()
	quality, description := ggufV2QualityAndDescription(label)
	if desc.MTP {
		description += " · MTP (multi-token prediction) variant"
	}
	ram := estimateRAM(totalSize)
	return GGUFQuantization{
		Name:              label,
		File:              rep,
		Quality:           quality,
		QualityStars:      qualityToStars(quality),
		EstimatedRAM:      ram,
		EstimatedRAMHuman: humanSize(ram),
		Description:       description,
		Parts:             len(unique),
		Files:             ggufV2FilePaths(files),
		IsMTP:             desc.MTP,
	}
}

// ggufV2AdapterFile reports whether a GGUF artifact is a LoRA/adapter
// companion, recognized by a "lora"/"adapter" segment in its basename or path.
func ggufV2AdapterFile(f FileInfo) bool {
	for _, seg := range ggufV2Segments(f.Path) {
		switch strings.ToLower(seg) {
		case "lora", "adapter":
			return true
		}
	}
	return false
}

// ggufV2WeightExtension reports whether ext (without dot, lowercase) is a
// weight-like non-GGUF format that Analyzer 2 surfaces in a GGUF repository.
// Media, text, config and tokenizer assets stay unlisted.
func ggufV2WeightExtension(ext string) bool {
	switch ext {
	case "safetensors", "strata", "bin", "onnx", "pt", "pth":
		return true
	}
	return false
}

// analyzeGGUFV2 is the Analyzer 2 counterpart of analyzeGGUF: a pure function
// over the repository file list. It keeps today's mmproj/imatrix/MTP-head
// visibility rules, groups artifacts directory-agnostically by model identity
// plus quant chain, and never emits a quantization row labeled "Unknown" for a
// distinguishable artifact.
func analyzeGGUFV2(files []FileInfo) *GGUFInfo {
	info := &GGUFInfo{}

	var llmFiles []FileInfo
	for _, f := range files {
		if !isGGUFFileName(f.Name) {
			continue
		}
		if IsMMProjFile(f.Name) {
			info.MMProjFiles = append(info.MMProjFiles, f)
			continue
		}
		if isGGUFImatrixFile(f.Name) {
			continue
		}
		if isGGUFMTPFile(f.Name) {
			continue
		}
		if ggufV2AdapterFile(f) {
			continue
		}
		llmFiles = append(llmFiles, f)
	}

	if len(llmFiles) == 0 && len(info.MMProjFiles) == 0 {
		return nil
	}

	var nameSource string
	if len(llmFiles) > 0 {
		nameSource = llmFiles[0].Name
	} else {
		nameSource = info.MMProjFiles[0].Name
	}
	if matches := modelNamePattern.FindStringSubmatch(nameSource); len(matches) > 1 {
		info.ModelName = strings.ReplaceAll(matches[1], "-", " ")
		info.ModelName = strings.ReplaceAll(info.ModelName, "_", " ")
	}
	if matches := paramPattern.FindStringSubmatch(nameSource); len(matches) > 1 {
		info.ParameterCount = matches[1] + "B"
	}

	type quantGroup struct {
		desc  ggufV2Descriptor
		files []FileInfo
	}
	var order []string
	groups := make(map[string]*quantGroup)
	for _, f := range llmFiles {
		desc := parseGGUFV2Descriptor(f)
		key := desc.Identity + "\x00" + desc.Label() + "\x00" + strconv.FormatBool(desc.MTP)
		g := groups[key]
		if g == nil {
			g = &quantGroup{desc: desc}
			groups[key] = g
			order = append(order, key)
		}
		g.files = append(g.files, f)
	}

	for _, key := range order {
		g := groups[key]
		info.Quantizations = append(info.Quantizations, ggufV2Quantization(g.desc, g.files))
	}

	// Same ordering contract as Analyzer 1 (largest first, then label, then
	// path) so recommendedQuantIndex stays deterministic.
	sort.SliceStable(info.Quantizations, func(i, j int) bool {
		a, b := info.Quantizations[i], info.Quantizations[j]
		if a.File.Size != b.File.Size {
			return a.File.Size > b.File.Size
		}
		if a.Name != b.Name {
			return a.Name < b.Name
		}
		return a.File.Path < b.File.Path
	})

	return info
}

// ggufV2ExtraItems builds the non-quantization selectable rows that Analyzer 2
// adds: LoRA/adapter GGUF artifacts and weight-like non-GGUF formats.
func ggufV2ExtraItems(files []FileInfo) []SelectableItem {
	type extraGroup struct {
		category string
		label    string
		format   string
		files    []FileInfo
	}
	var order []string
	groups := make(map[string]*extraGroup)

	add := func(key, category, label, format string, f FileInfo) {
		g := groups[key]
		if g == nil {
			g = &extraGroup{category: category, label: label, format: format}
			groups[key] = g
			order = append(order, key)
		}
		g.files = append(g.files, f)
	}

	for _, f := range files {
		if isGGUFFileName(f.Name) {
			if !ggufV2AdapterFile(f) || IsMMProjFile(f.Name) || isGGUFImatrixFile(f.Name) || isGGUFMTPFile(f.Name) {
				continue
			}
			stem := ggufV2ArtifactStem(f.Name)
			add("adapter\x00"+strings.ToLower(stem), "variant", stem, "gguf", f)
			continue
		}
		ext := strings.ToLower(strings.TrimPrefix(filepath.Ext(f.Name), "."))
		if !ggufV2WeightExtension(ext) {
			continue
		}
		stem := strings.TrimSuffix(f.Name, filepath.Ext(f.Name))
		add("format\x00"+ext+"\x00"+strings.ToLower(stem), "format", stem, ext, f)
	}

	items := make([]SelectableItem, 0, len(order))
	for _, key := range order {
		g := groups[key]
		_, totalSize := ggufV2DedupFiles(g.files)
		label := g.label
		description := "LoRA/adapter GGUF artifact"
		id := "variant-" + strings.ToLower(label)
		if g.category == "format" {
			label = fmt.Sprintf("%s (%s)", g.label, g.format)
			description = strings.ToUpper(g.format) + " weight file"
			id = "format-" + g.format + "-" + strings.ToLower(g.label)
		}
		items = append(items, SelectableItem{
			ID:          id,
			Label:       label,
			Description: description,
			Size:        totalSize,
			SizeHuman:   humanSize(totalSize),
			Category:    g.category,
			FilterValue: strings.ToLower(g.label),
			Files:       ggufV2FilePaths(g.files),
		})
	}
	sort.SliceStable(items, func(i, j int) bool {
		if items[i].Category != items[j].Category {
			return items[i].Category < items[j].Category
		}
		return items[i].Label < items[j].Label
	})
	return items
}

// GGUFV2ToSelectableItems converts an Analyzer 2 GGUF analysis (plus the raw
// repository files) into selectable items. Quantization and vision-encoder rows
// reuse the Analyzer 1 builder so recommendation, MTP labelling and mmproj
// bundling stay identical; the Analyzer 2 extras are appended and the combined
// list is disambiguated once more (the first pass only saw quant/vision rows).
func GGUFV2ToSelectableItems(info *GGUFInfo, files []FileInfo) []SelectableItem {
	items := GGUFToSelectableItems(info)
	items = append(items, ggufV2ExtraItems(files)...)
	return disambiguateGGUFSelectableItems(items)
}

// populateSelectableItemsForVersion dispatches on the requested analyzer. Only
// the GGUF pipeline differs; every other repository type keeps Analyzer 1's
// output exactly.
func populateSelectableItemsForVersion(info *RepoInfo, analyzerVersion int) {
	if analyzerVersion >= 2 && info.Type == TypeGGUF {
		info.SelectableItems = GGUFV2ToSelectableItems(info.GGUF, info.Files)
		return
	}
	populateSelectableItems(info)
}
