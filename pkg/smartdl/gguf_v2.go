// Copyright 2025
// SPDX-License-Identifier: Apache-2.0

package smartdl

import (
	"fmt"
	"path/filepath"
	"regexp"
	"slices"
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
	// strong reports whether a quantization-family anchor justified Chain;
	// an unanchored chain is display-only and never auto-recommended.
	strong bool
	// customRuntime reports whether the artifact stem or the directory
	// segments contributing to an accepted directory-derived descriptor name a
	// custom-runtime packing family, whether or not Chain kept the marker.
	customRuntime bool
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

// ggufV2ParamCountPattern matches parameter-count segments (7B, 1.5B, A3B,
// 8x7B). They bound the quant chain: a parameter count is model identity, never
// a quantization descriptor.
var ggufV2ParamCountPattern = regexp.MustCompile(`(?i)^(?:A?\d+(?:\.\d+)?|\d+x\d+)B$`)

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

// ggufV2ModelQualifiers are natural-language words that qualify a model (its
// tuning stage or conversational variant) rather than its weight encoding. The
// anchorless fallback must never turn one of them into a quantization label.
var ggufV2ModelQualifiers = map[string]bool{
	"INSTRUCT":  true,
	"CHAT":      true,
	"BASE":      true,
	"IT":        true,
	"SFT":       true,
	"DPO":       true,
	"RLHF":      true,
	"THINKING":  true,
	"REASONING": true,
}

// ggufV2RoleSegment reports whether a segment is an artifact-role word that
// bounds the quant chain instead of joining it.
func ggufV2RoleSegment(seg string) bool {
	switch strings.ToUpper(seg) {
	case "MTP", "MMPROJ", "LORA", "ADAPTER", "IMATRIX", "DRAFT":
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
// an anchor. Version markers (v2, V0) and digit-leading non-numeric tokens
// (8k, 4bit) describe the model, not its weights, so they stay identity. Bare
// numbers remain chain atoms: they are the numeric profile of Q4_0_4_4.
func ggufV2RightChainSegment(seg string) bool {
	s := strings.ToUpper(seg)
	if ggufV2RoleSegment(seg) || ggufV2ParamCountPattern.MatchString(s) || ggufV2VersionSegment(seg) {
		return false
	}
	if s != "" && s[0] >= '0' && s[0] <= '9' && !allDigits([]byte(s)) {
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

// ggufV2FallbackSegment reports whether seg can start an anchorless chain. A
// descriptor is letter+digit mixed (ZZ9), a known chain modifier (FAST), a
// quant-family or suffix atom, or an alphabetic format word (DSpark). Pure
// numbers (2024), parameter counts (8B, 8x7B), role words and model qualifiers
// (INSTRUCT) are identity, never descriptors.
func ggufV2FallbackSegment(seg string) bool {
	s := strings.ToUpper(seg)
	if allDigits([]byte(s)) || ggufV2ParamCountPattern.MatchString(s) || ggufV2RoleSegment(seg) || ggufV2ModelQualifiers[s] {
		return false
	}
	if ggufV2HasLetterAndDigit(s) || ggufV2ChainModifiers[s] || ggufV2StrongQuant(seg) || ggufV2SuffixAtom(seg) {
		return true
	}
	for _, r := range s {
		if !unicode.IsLetter(r) {
			return false
		}
	}
	return s != ""
}

// ggufV2VersionSegment reports whether seg is a version marker: a "v" followed
// only by digits (v0, V2). A version qualifies model identity, never a weight
// encoding.
func ggufV2VersionSegment(seg string) bool {
	s := strings.ToUpper(seg)
	return len(s) > 1 && s[0] == 'V' && allDigits([]byte(s[1:]))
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
		// A trailing number is a chain suffix, not a descriptor on its own: it
		// extends the run only when a descriptor stands to its left (ZZ9_0),
		// so a number-only tail (model-2024) stays identity.
		head := end
		for head > 0 && allDigits([]byte(segs[head-1])) {
			head--
		}
		if head == 0 || !ggufV2FallbackSegment(segs[head-1]) {
			return 0, 0, false
		}
		start = head - 1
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
		// The whole run must carry a distinguishing segment. A parameter
		// count, model qualifier, version marker, generic stem or bare number
		// is identity, so "Llama-3.1-8B", "Mixtral-8x7B-v0.1", "model-2024"
		// and "...-Instruct" stay Unknown.
		for _, seg := range segs[start:end] {
			s := strings.ToUpper(seg)
			if allDigits([]byte(s)) || ggufV2VersionSegment(s) || ggufV2GenericStem(s) {
				continue
			}
			if ggufV2FallbackSegment(seg) {
				return start, end, false
			}
		}
		return 0, 0, false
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
// already tried. Custom-runtime detection reads every directory segment that
// contributes to the accepted chain or identity, so a marker outside the
// extracted chain (variants/PQ2_0-Q4_K_M/...) is not lost.
func ggufV2ChainFromDirectory(f FileInfo, segs []string, start, end int) (ggufV2Descriptor, bool) {
	dirSegs := ggufV2Segments(filepath.Dir(f.Path))
	dirStart, dirEnd, strong := ggufV2QuantChain(dirSegs)
	if !strong {
		return ggufV2Descriptor{}, false
	}
	identitySegs := append([]string{}, dirSegs[:dirStart]...)
	identitySegs = append(identitySegs, segs[:start]...)
	identitySegs = append(identitySegs, segs[end:]...)
	chain := ggufV2NormalizeChain(dirSegs[dirStart:dirEnd])
	return ggufV2Descriptor{
		Identity:      ggufV2Identity(identitySegs),
		Chain:         chain,
		MTP:           hasMTPMarker(f.Name),
		strong:        true,
		customRuntime: ggufV2CustomRuntime(segs) || ggufV2CustomRuntime(dirSegs[:dirEnd]),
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
	customRuntime := ggufV2CustomRuntime(segs)
	start, end, strong := ggufV2QuantChain(segs)
	if !strong {
		if desc, ok := ggufV2ChainFromDirectory(f, segs, start, end); ok {
			return desc
		}
	}
	identitySegs := append([]string{}, segs[:start]...)
	identitySegs = append(identitySegs, segs[end:]...)
	return ggufV2Descriptor{
		Identity:      ggufV2Identity(identitySegs),
		Chain:         ggufV2NormalizeChain(segs[start:end]),
		MTP:           hasMTPMarker(f.Name),
		strong:        strong,
		customRuntime: customRuntime,
	}
}

// ggufV2StrongFamilyCount counts the chain segments that anchor a
// quantization family. A chain mixing families (IQ2_XS_ENGRAM_Q2_K) has no
// single quality to inherit, so enrichment only applies when the count is 1.
func ggufV2StrongFamilyCount(chain []string) int {
	count := 0
	for _, seg := range chain {
		if ggufV2StrongQuant(seg) {
			count++
		}
	}
	return count
}

// ggufV2QualityAndDescription enriches a structured chain from the existing
// Analyzer 1 maps. Only the longest known prefix of a single-family chain can
// lend a rating: a suffix or qualifier never does. Unknown chains get a neutral
// rating and a generic description, never the literal "Unknown" one.
func ggufV2QualityAndDescription(chain []string) (int, string) {
	const neutralQuality = 3
	const genericDescription = "GGUF quantization"
	if ggufV2StrongFamilyCount(chain) != 1 {
		return neutralQuality, genericDescription
	}
	atoms := strings.Split(strings.TrimPrefix(strings.Join(chain, "_"), "UD_"), "_")
	for i := len(atoms); i >= 1; i-- {
		key := strings.Join(atoms[:i], "_")
		quality, ok := quantQuality[key]
		if !ok {
			continue
		}
		desc := quantDescriptions[key]
		if desc == "" {
			desc = genericDescription
		}
		return quality, desc
	}
	return neutralQuality, genericDescription
}

// ggufV2FileIdentity is the content identity of one file: its basename plus
// the SHA256 when the tree provides it, otherwise its size. A hash identifies
// content independently of a possibly stale size, so copies with equal hashes
// collapse while differing hashes never merge.
func ggufV2FileIdentity(f FileInfo) string {
	if f.SHA256 != "" {
		return f.Name + "\x00sha256:" + strings.ToLower(f.SHA256)
	}
	return f.Name + "\x00size:" + strconv.FormatInt(f.Size, 10)
}

// ggufV2DedupFiles returns one representative per mirror identity and the
// deduplicated total size. Callers publish only these representatives in the
// artifact's Files list, so Files describes exactly the set that Parts and the
// displayed size count.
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
		key := ggufV2FileIdentity(f)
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

// ggufV2ShardKey describes how one file belongs to an artifact: the stem with
// every recognized shard suffix removed, whether the file is a split shard, and
// the shard total declared by an N-of-M or partN-of-M suffix. The stem keeps
// the original spelling (separators, case), so same-directory files that
// normalize to one quant label but are different artifacts never share a
// candidate. The suffix grammar is applied after removing the extension, so
// non-GGUF shards such as model-00001-of-00002.safetensors group like GGUF
// ones.
func ggufV2ShardKey(name string) (stem string, split bool, total int) {
	base := filepath.Base(name)
	stem = strings.TrimSuffix(base, filepath.Ext(base))
	if isGGUFFileName(base) {
		stem = ggufV2ArtifactStem(base)
	}
	for {
		previous := stem
		stem = stripSplitSuffix(stem)
		if loc := ggufV2PartSuffixPattern.FindStringIndex(stem); loc != nil {
			stem = stem[:loc[0]]
		}
		if stem == previous {
			break
		}
	}
	trimmed := strings.TrimSuffix(base, filepath.Ext(base))
	if shard, ok := ParseGGUFSplitShard(trimmed); ok {
		return stem, true, shard.Total
	}
	if m := ggufV2PartSuffixPattern.FindStringSubmatch(trimmed); m != nil {
		// The declared total of a "partN-of-M" suffix keeps distinct shard
		// sets apart; a plain "partN" declares none and stays 0.
		total := 0
		if m[2] != "" {
			if n, err := strconv.Atoi(m[2]); err == nil {
				total = n
			}
		}
		return stem, true, total
	}
	return stem, false, 0
}

// ggufV2MirrorPartition is one merged row's files plus the complete candidate
// path sets preserved for alternate mirror reporting.
type ggufV2MirrorPartition struct {
	files      []FileInfo
	candidates [][]string
}

// ggufV2MirrorAlternates returns sorted non-canonical complete candidate sets.
func (p ggufV2MirrorPartition) ggufV2MirrorAlternates(canonical []string) [][]string {
	if len(p.candidates) <= 1 {
		return nil
	}
	seen := make(map[string]bool, len(p.candidates))
	seen[strings.Join(canonical, "\x00")] = true
	alternates := make([][]string, 0, len(p.candidates)-1)
	for _, candidate := range p.candidates {
		key := strings.Join(candidate, "\x00")
		if seen[key] {
			continue
		}
		seen[key] = true
		alternates = append(alternates, candidate)
	}
	if len(alternates) == 0 {
		return nil
	}
	sort.Slice(alternates, func(i, j int) bool {
		return slices.Compare(alternates[i], alternates[j]) < 0
	})
	return alternates
}

// ggufV2MirrorPartitions splits one structural group into artifact rows. Files
// form a candidate artifact per directory, raw artifact stem and shard shape (a
// complete single file is not the same artifact as a split form, two split sets
// with different shard totals are different artifacts, and same-directory
// spellings such as model-Q4_K_M.gguf and model_Q4_K_M.gguf are different
// artifacts even when they normalize to one descriptor), and candidates merge
// only when their sorted unique file identities agree and every file in them is
// identified by SHA256. Exact mirrors therefore collapse into one row only with
// matching digests; copies without one stay separate rows (Analyzer 1 parity),
// as do same-named copies with different content or size.
func ggufV2MirrorPartitions(files []FileInfo) []ggufV2MirrorPartition {
	if len(files) == 0 {
		return nil
	}

	var order []string
	sets := make(map[string][]FileInfo)
	for _, f := range files {
		dir := filepath.Dir(f.Path)
		if f.Path == "" {
			dir = filepath.Dir(f.Name)
		}
		stem, split, total := ggufV2ShardKey(f.Name)
		key := dir + "\x00" + strconv.FormatBool(split) + "\x00" + stem + "\x00" + strconv.Itoa(total)
		if _, ok := sets[key]; !ok {
			order = append(order, key)
		}
		sets[key] = append(sets[key], f)
	}

	merged := make(map[string]int, len(sets))
	partitions := make([]ggufV2MirrorPartition, 0, len(sets))
	for _, key := range order {
		set := sets[key]
		identities := make([]string, 0, len(set))
		sha256Identified := true
		for _, f := range set {
			if f.SHA256 == "" {
				sha256Identified = false
			}
			identities = append(identities, ggufV2FileIdentity(f))
		}
		sort.Strings(identities)
		var signature strings.Builder
		for i, identity := range identities {
			if i > 0 && identities[i-1] == identity {
				continue
			}
			signature.WriteString(identity)
			signature.WriteByte('\x00')
		}
		sig := signature.String()
		paths := ggufV2FilePaths(set)
		if idx, ok := merged[sig]; ok {
			// A cross-directory merge needs content identity on every file:
			// without a SHA256 the size is only a guess, so identical-looking
			// copies stay separate rows exactly as in Analyzer 1.
			if sha256Identified {
				partitions[idx].files = append(partitions[idx].files, set...)
				partitions[idx].candidates = append(partitions[idx].candidates, paths)
				continue
			}
			partitions = append(partitions, ggufV2MirrorPartition{
				files:      set,
				candidates: [][]string{paths},
			})
			continue
		}
		merged[sig] = len(partitions)
		partitions = append(partitions, ggufV2MirrorPartition{
			files:      set,
			candidates: [][]string{paths},
		})
	}
	for i := range partitions {
		files := partitions[i].files
		sort.Slice(files, func(i, j int) bool {
			if files[i].Name != files[j].Name {
				return files[i].Name < files[j].Name
			}
			return files[i].Path < files[j].Path
		})
	}
	sort.Slice(partitions, func(i, j int) bool { return partitions[i].files[0].Path < partitions[j].files[0].Path })
	return partitions
}

// ggufV2Quantization assembles one quantization row from a merged partition.
func ggufV2Quantization(desc ggufV2Descriptor, partition ggufV2MirrorPartition) GGUFQuantization {
	unique, totalSize := ggufV2DedupFiles(partition.files)
	rep := unique[0]
	rep.Size = totalSize
	rep.SizeHuman = humanSize(totalSize)

	label := desc.Label()
	quality, description := ggufV2QualityAndDescription(desc.Chain)
	if desc.MTP {
		description += " · MTP (multi-token prediction) variant"
	}
	ram := estimateRAM(totalSize)
	files := ggufV2FilePaths(unique)
	return GGUFQuantization{
		Name:              label,
		File:              rep,
		Quality:           quality,
		QualityStars:      qualityToStars(quality),
		EstimatedRAM:      ram,
		EstimatedRAMHuman: humanSize(ram),
		Description:       description,
		Parts:             len(unique),
		Files:             files,
		AlternateFiles:    partition.ggufV2MirrorAlternates(files),
		IsMTP:             desc.MTP,
		CustomRuntime:     desc.customRuntime,
		evidenceFree:      !desc.strong,
	}
}

// ggufV2CustomRuntime reports whether segments carry a delimiter-bounded
// custom-runtime packing base (the PrismML PTQ*/PQ* ternary families). It
// reads the complete artifact stem, not the extracted chain: chain extraction
// may drop the marker (model-PQ2_0-FAST-Q4_K_M yields FAST_Q4_K_M) while the
// artifact still needs the custom llama.cpp fork. The same shape check applies
// to the directory segments contributing to a directory-derived chain or
// identity. The display label stays exactly as parsed.
func ggufV2CustomRuntime(segments []string) bool {
	for _, seg := range segments {
		s := strings.ToUpper(seg)
		for _, family := range []string{"PTQ", "PQ"} {
			if strings.HasPrefix(s, family) && len(s) > len(family) && s[len(family)] >= '0' && s[len(family)] <= '9' {
				return true
			}
		}
	}
	return false
}

// ggufV2BaseRole reports whether f's basename carries one of the
// delimiter-bounded role words (case-insensitive). Like the mmproj, imatrix and
// MTP classifiers, it reads only the basename: a directory named draft/ must
// not hide an ordinary quantization.
func ggufV2BaseRole(f FileInfo, roles ...string) bool {
	for _, seg := range ggufV2Segments(filepath.Base(f.Name)) {
		for _, role := range roles {
			if strings.EqualFold(seg, role) {
				return true
			}
		}
	}
	return false
}

// ggufV2AdapterFile reports whether a GGUF artifact is a LoRA/adapter
// companion, recognized by a "lora"/"adapter" segment in its basename.
func ggufV2AdapterFile(f FileInfo) bool {
	return ggufV2BaseRole(f, "lora", "adapter")
}

// ggufV2DraftFile reports whether a GGUF artifact is a speculative-decoding
// draft model, recognized by a "draft" segment in its basename. Drafts are
// separate artifacts, never quantization choices of the main model.
func ggufV2DraftFile(f FileInfo) bool {
	return ggufV2BaseRole(f, "draft")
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

// ggufV2GroupKey identifies the structural group of a descriptor. Every
// per-file descriptor property is included so one file's parse cannot decide
// another file's label, evidence state or custom-runtime state.
func ggufV2GroupKey(desc ggufV2Descriptor) string {
	return desc.Identity + "\x00" +
		strings.Join(desc.Chain, "\x00") + "\x00" +
		strconv.FormatBool(desc.MTP) + "\x00" +
		strconv.FormatBool(desc.strong) + "\x00" +
		strconv.FormatBool(desc.customRuntime)
}

// analyzeGGUFV2 is the Analyzer 2 counterpart of analyzeGGUF: a pure function
// over the repository file list. It keeps today's mmproj/imatrix/MTP-head
// visibility rules, groups artifacts directory-agnostically by model identity
// plus quant chain, and never emits a quantization row labeled "Unknown" for a
// distinguishable artifact.
func analyzeGGUFV2(files []FileInfo) *GGUFInfo {
	info := &GGUFInfo{}

	var llmFiles []FileInfo
	var adapterFiles []FileInfo
	var draftFiles []FileInfo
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
			adapterFiles = append(adapterFiles, f)
			continue
		}
		if ggufV2DraftFile(f) {
			draftFiles = append(draftFiles, f)
			continue
		}
		llmFiles = append(llmFiles, f)
	}

	// Role-only repositories (adapter or draft GGUFs without ordinary weights)
	// still produce GGUF info: the model-provenance chain and upstream
	// discovery are gated on it, and those artifacts never become quantization
	// rows (they are extra variant items).
	if len(llmFiles) == 0 && len(info.MMProjFiles) == 0 && len(adapterFiles) == 0 && len(draftFiles) == 0 {
		return nil
	}

	var nameSource string
	switch {
	case len(llmFiles) > 0:
		nameSource = llmFiles[0].Name
	case len(info.MMProjFiles) > 0:
		nameSource = info.MMProjFiles[0].Name
	case len(adapterFiles) > 0:
		nameSource = adapterFiles[0].Name
	default:
		nameSource = draftFiles[0].Name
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
		key := ggufV2GroupKey(desc)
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
		for _, partition := range ggufV2MirrorPartitions(g.files) {
			info.Quantizations = append(info.Quantizations, ggufV2Quantization(g.desc, partition))
		}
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

// ggufV2AuxiliaryFile reports whether a non-GGUF companion is auxiliary state
// rather than model weights: tokenizer vocabularies, training arguments,
// optimizer state and the checkpoint bookkeeping files of a training run
// (scheduler, scaler, RNG state, trainer state) share weight-like extensions
// (.bin/.pt/.pth) but are not downloadable weight choices. Segments are
// delimiter-bounded, so a real weight named model.bin or weights.pt stays
// listed.
func ggufV2AuxiliaryFile(name string) bool {
	for _, seg := range ggufV2Segments(filepath.Base(name)) {
		switch strings.ToLower(seg) {
		case "tokenizer", "training", "optimizer", "optim", "args",
			"scheduler", "scaler", "rng", "trainer":
			return true
		}
	}
	return false
}

// ggufV2ExtraItems builds the non-quantization selectable rows that Analyzer 2
// adds: LoRA/adapter and draft GGUF artifacts and weight-like non-GGUF formats.
func ggufV2ExtraItems(files []FileInfo) []SelectableItem {
	type extraGroup struct {
		category    string
		label       string
		format      string
		description string
		files       []FileInfo
	}
	var order []string
	groups := make(map[string]*extraGroup)

	add := func(key, category, label, format, description string, f FileInfo) {
		g := groups[key]
		if g == nil {
			g = &extraGroup{category: category, label: label, format: format, description: description}
			groups[key] = g
			order = append(order, key)
		}
		g.files = append(g.files, f)
	}

	for _, f := range files {
		if isGGUFFileName(f.Name) {
			if IsMMProjFile(f.Name) || isGGUFImatrixFile(f.Name) || isGGUFMTPFile(f.Name) {
				continue
			}
			stem := ggufV2ArtifactStem(f.Name)
			switch {
			case ggufV2AdapterFile(f):
				add("adapter\x00"+strings.ToLower(stem), "variant", stem, "gguf", "LoRA/adapter GGUF artifact", f)
			case ggufV2DraftFile(f):
				add("draft\x00"+strings.ToLower(stem), "variant", stem, "gguf", "Draft GGUF artifact", f)
			}
			continue
		}
		ext := strings.ToLower(strings.TrimPrefix(filepath.Ext(f.Name), "."))
		if !ggufV2WeightExtension(ext) || ggufV2AuxiliaryFile(f.Name) {
			continue
		}
		// Group split shards by their shard-stable stem while each row keeps the
		// exact repository paths of its files.
		stem, _, _ := ggufV2ShardKey(f.Name)
		add("format\x00"+ext+"\x00"+strings.ToLower(stem), "format", stem, ext, "", f)
	}

	items := make([]SelectableItem, 0, len(order))
	for _, key := range order {
		g := groups[key]
		for _, partition := range ggufV2MirrorPartitions(g.files) {
			unique, totalSize := ggufV2DedupFiles(partition.files)
			label := g.label
			description := g.description
			id := "variant-" + strings.ToLower(label)
			if g.category == "format" {
				label = fmt.Sprintf("%s (%s)", g.label, g.format)
				description = strings.ToUpper(g.format) + " weight file"
				id = "format-" + g.format + "-" + strings.ToLower(g.label)
			}
			files := ggufV2FilePaths(unique)
			items = append(items, SelectableItem{
				ID:             id,
				Label:          label,
				Description:    description,
				Size:           totalSize,
				SizeHuman:      humanSize(totalSize),
				Category:       g.category,
				FilterValue:    strings.ToLower(g.label),
				Files:          files,
				AlternateFiles: partition.ggufV2MirrorAlternates(files),
			})
		}
	}
	sort.SliceStable(items, func(i, j int) bool {
		if items[i].Category != items[j].Category {
			return items[i].Category < items[j].Category
		}
		return items[i].Label < items[j].Label
	})
	return items
}

// ggufV2RequestedExtraItems selects requested Analyzer 2 extra rows; unknown
// library tokens are ignored.
func ggufV2RequestedExtraItems(files []FileInfo, artifacts []string) []SelectableItem {
	wanted := make(map[string]bool, len(artifacts))
	for _, artifact := range artifacts {
		switch artifact {
		case "variant", "format":
			wanted[artifact] = true
		}
	}
	if len(wanted) == 0 {
		return nil
	}
	items := ggufV2ExtraItems(files)
	if len(wanted) == 2 {
		return items
	}
	filtered := make([]SelectableItem, 0, len(items))
	for _, item := range items {
		if wanted[item.Category] {
			filtered = append(filtered, item)
		}
	}
	return filtered
}

// GGUFV2ToSelectableItems converts an Analyzer 2 GGUF analysis (plus raw files)
// into selectable items. Quantization and vision rows reuse the Analyzer 1
// builder; extras are opt-in through artifacts ("variant", "format") and the
// combined list is disambiguated once more when extras exist.
func GGUFV2ToSelectableItems(info *GGUFInfo, files []FileInfo, artifacts ...string) []SelectableItem {
	items := GGUFToSelectableItems(info)
	items = append(items, ggufV2RequestedExtraItems(files, artifacts)...)
	return disambiguateGGUFSelectableItems(items)
}

// populateSelectableItemsForVersion dispatches on the requested analyzer. Only
// the exact value 2 selects Analyzer 2 for GGUF repositories; other versions
// keep Analyzer 1.
func populateSelectableItemsForVersion(info *RepoInfo, analyzerVersion int, artifacts ...string) {
	if analyzerVersion == 2 && info.Type == TypeGGUF {
		info.SelectableItems = GGUFV2ToSelectableItems(info.GGUF, info.Files, artifacts...)
		return
	}
	populateSelectableItems(info)
}
