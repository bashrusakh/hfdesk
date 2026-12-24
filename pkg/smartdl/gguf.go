// Copyright 2025
// SPDX-License-Identifier: Apache-2.0

package smartdl

import (
	"encoding/base64"
	"fmt"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"unicode"
)

// GGUF quantization quality ratings (1-5 stars).
//
// Entries prefixed/suffixed with UD-style modifiers (e.g. Q4_K_XL) are unsloth's
// "Unsloth Dynamic" quants — same bit-budget family as the corresponding K
// variant but with improved layer-by-layer quantization, rated at or above the
// closest standard K_M equivalent.
var quantQuality = map[string]int{
	// 1-bit (unsloth dynamic only)
	"IQ1_S": 1,
	"IQ1_M": 1,

	// 2-bit
	"Q2_K":    1,
	"Q2_K_S":  1,
	"Q2_K_L":  1,
	"Q2_K_XL": 2, // unsloth dynamic, better than plain Q2_K
	"IQ2_S":   1,
	"IQ2_M":   1,
	"IQ2_XS":  1,
	"IQ2_XXS": 1,

	// 3-bit
	"Q3_K_S":  2,
	"Q3_K_M":  2,
	"Q3_K_L":  2,
	"Q3_K_XL": 3, // unsloth dynamic
	"IQ3_S":   2,
	"IQ3_XS":  2,
	"IQ3_XXS": 2,
	"IQ3_M":   2,

	// 4-bit
	"Q4_0":    3,
	"Q4_1":    3,
	"Q4_K_S":  3,
	"Q4_K_L":  4,
	"Q4_K_M":  4,
	"Q4_K_XL": 4, // unsloth dynamic, comparable to Q4_K_M
	"IQ4_NL":  3,
	"IQ4_XS":  3,

	// 5-bit
	"Q5_0":    4,
	"Q5_1":    4,
	"Q5_K_S":  4,
	"Q5_K_L":  5,
	"Q5_K_M":  5,
	"Q5_K_XL": 5, // unsloth dynamic

	// 6-bit
	"Q6_K":    5,
	"Q6_K_L":  5,
	"Q6_K_XL": 5, // unsloth dynamic

	// 8-bit
	"Q8_0":    5,
	"Q8_K_XL": 5, // unsloth dynamic

	// Full / half precision
	"F16":  5,
	"F32":  5,
	"BF16": 5,

	// Other native GGUF formats
	"MXFP4_MOE": 4,

	// PrismML ternary packings: custom GGUF types that require the PrismML
	// llama.cpp fork and are never auto-recommended.
	"PTQ1_0": 2,
	"PQ2_0":  2,

	// APEX MoE-aware mixed precision quantization profiles
	"APEX_QUALITY":    5,
	"APEX_I_QUALITY":  5,
	"APEX_BALANCED":   4,
	"APEX_I_BALANCED": 4,
	"APEX_COMPACT":    3,
	"APEX_I_COMPACT":  3,
	"APEX_MINI":       2,
	"APEX_I_MINI":     2,
}

// quantDescriptions provides human-readable descriptions for quantization levels.
var quantDescriptions = map[string]string{
	// 1-bit
	"IQ1_S": "Unsloth dynamic 1-bit, small",
	"IQ1_M": "Unsloth dynamic 1-bit, medium",

	// 2-bit
	"Q2_K":    "Smallest, significant quality loss",
	"Q2_K_S":  "Smallest, significant quality loss",
	"Q2_K_L":  "Small 2-bit, noticeable quality loss",
	"Q2_K_XL": "Unsloth dynamic 2-bit, improved quality",
	"IQ2_S":   "Importance matrix 2-bit, small",
	"IQ2_M":   "Importance matrix 2-bit, medium",
	"IQ2_XS":  "Importance matrix 2-bit, extra small",
	"IQ2_XXS": "Importance matrix 2-bit, extra extra small",

	// 3-bit
	"Q3_K_S":  "Very small, noticeable quality loss",
	"Q3_K_M":  "Small, noticeable quality loss",
	"Q3_K_L":  "Small, noticeable quality loss",
	"Q3_K_XL": "Unsloth dynamic 3-bit, improved quality",
	"IQ3_S":   "Importance matrix 3-bit, small",
	"IQ3_XS":  "Importance matrix 3-bit, extra small",
	"IQ3_XXS": "Importance matrix 3-bit, extra extra small",
	"IQ3_M":   "Importance matrix 3-bit, medium",

	// 4-bit
	"Q4_0":    "Legacy 4-bit, good balance",
	"Q4_1":    "Legacy 4-bit with scales",
	"Q4_K_S":  "Small 4-bit, good quality",
	"Q4_K_L":  "Large 4-bit, recommended",
	"Q4_K_M":  "Medium 4-bit, recommended",
	"Q4_K_XL": "Unsloth dynamic 4-bit, recommended",
	"IQ4_NL":  "Importance matrix 4-bit, non-linear",
	"IQ4_XS":  "Importance matrix 4-bit, extra small",

	// 5-bit
	"Q5_0":    "Legacy 5-bit, very good quality",
	"Q5_1":    "Legacy 5-bit with scales",
	"Q5_K_S":  "Small 5-bit, excellent quality",
	"Q5_K_L":  "Large 5-bit, excellent quality",
	"Q5_K_M":  "Medium 5-bit, excellent quality",
	"Q5_K_XL": "Unsloth dynamic 5-bit, excellent quality",

	// 6-bit
	"Q6_K":    "6-bit, near-lossless",
	"Q6_K_L":  "Large 6-bit, near-lossless",
	"Q6_K_XL": "Unsloth dynamic 6-bit, near-lossless",

	// 8-bit
	"Q8_0":    "8-bit, minimal loss",
	"Q8_K_XL": "Unsloth dynamic 8-bit, minimal loss",

	// Full / half precision
	"F16":  "Half precision, full quality",
	"F32":  "Full precision, original quality",
	"BF16": "Brain float 16, full quality",

	// Other native GGUF formats
	"MXFP4_MOE": "MXFP4 MoE quantization",

	// PrismML ternary packings (custom runtime; never auto-recommended)
	"PTQ1_0": "PTQ1_0 — ternary g128, 1.75 bits/weight · requires the PrismML llama.cpp fork",
	"PQ2_0":  "PQ2_0 — ternary g128, 2.13 bits/weight · requires the PrismML llama.cpp fork",

	// APEX MoE-aware mixed precision quantization profiles
	"APEX_QUALITY":    "APEX Quality profile",
	"APEX_I_QUALITY":  "APEX importance-matrix Quality profile",
	"APEX_BALANCED":   "APEX Balanced profile",
	"APEX_I_BALANCED": "APEX importance-matrix Balanced profile",
	"APEX_COMPACT":    "APEX Compact profile",
	"APEX_I_COMPACT":  "APEX importance-matrix Compact profile",
	"APEX_MINI":       "APEX Mini profile",
	"APEX_I_MINI":     "APEX importance-matrix Mini profile",
}

// Regex patterns for parsing GGUF filenames.
//
// quantPattern captures the full quantization type from a filename segment.
// Supports:
//   - IQ1..IQ4 importance-matrix quants with XXS/XS/S/M/NL suffixes
//   - Q2..Q8 with legacy _0/_1 suffixes, plain _K, or _K with
//     S/M/L/XL/XXL suffixes (XL/XXL are unsloth "Unsloth Dynamic" quants)
//   - F16/F32/BF16 float precisions
//   - MXFP4_MOE and APEX profile-style GGUF quantizations
//   - PTQ1_0/PQ2_0 PrismML ternary packings (custom llama.cpp fork)
//   - space-delimited quant names as well as path/underscore delimiters
//
// Alternation order inside the _K suffix group puts longer literals first
// (XXL before XL before L) so the longest applicable suffix is always captured.
//
// Group 3 captures the standard token and group 4 the PrismML custom token.
// Keeping the custom token outside the optional UD prefix group means the
// Unsloth Dynamic modifier never combines with a custom-runtime type.
var (
	quantPattern = regexp.MustCompile(`(?i)(?:^|[-_./\s])((UD[-_])?(IQ[1-4]_(?:XXS|XS|S|M|NL)|Q[2-8]_(?:[01]|K(?:_(?:XXL|XL|L|M|S))?)|APEX[-_](?:I[-_])?(?:BALANCED|COMPACT|MINI|QUALITY)|MXFP4_MOE|BF16|F(?:16|32))|(PTQ1_0|PQ2_0))(?:\s|[-./]|$)`)

	// Match parameter count: 7B, 13B, 70B, 1.5B, etc.
	paramPattern = regexp.MustCompile(`(?i)(\d+(?:\.\d+)?)[Bb]`)

	// Match model name from filename (before quant type).
	modelNamePattern = regexp.MustCompile(`^(.+?)[-._](?:IQ|Q|BF|F)\d`)

	// Match the shard suffix of a split GGUF, e.g. "-00001-of-00003"
	// optionally followed by ".gguf" or the legacy ".gguf-split" extension.
	// Hyphen, underscore, and space delimiters are accepted around both the
	// shard index and "of" so names such as "model Q5_K_M 00001-of-00002" and
	// "model-Q4_K_M_00001_of_00002" share the same grouping/quant rules.
	// Shard indices accept one or more digits: HuggingFace/llama.cpp commonly
	// use 5-digit zero-padded indices, while other producers emit short indices
	// such as "model-Q4_K_M-1-of-2.gguf".
	// Used to group shards of the same quantization together.
	splitSuffixPattern = regexp.MustCompile(`(?i)[-_ ](\d+)[-_ ]of[-_ ](\d+)(?:\.gguf(?:-split)?)?$`)
)

// isGGUFFileName reports whether name carries a recognized GGUF suffix,
// including the legacy ".gguf-split" shard extension.
func isGGUFFileName(name string) bool {
	lower := strings.ToLower(name)
	return strings.HasSuffix(lower, ".gguf") || strings.HasSuffix(lower, ".gguf-split")
}

// IsGGUFFileName reports whether name carries a recognized GGUF suffix,
// including the legacy ".gguf-split" shard extension. It is the shared
// classifier for callers outside this package; callers must not maintain a
// separate suffix list.
func IsGGUFFileName(name string) bool {
	return isGGUFFileName(name)
}

// trimGGUFSuffix removes a recognized GGUF extension, including the legacy
// ".gguf-split" spelling, for legacy basename/filter derivation.
func trimGGUFSuffix(name string) string {
	lower := strings.ToLower(name)
	if strings.HasSuffix(lower, ".gguf-split") {
		return name[:len(name)-len(".gguf-split")]
	}
	if strings.HasSuffix(lower, ".gguf") {
		return name[:len(name)-len(".gguf")]
	}
	return name
}

// stripSplitSuffix removes the "-NNNNN-of-MMMMM[.gguf|.gguf-split]" shard
// suffix from a filename, returning the base used to group shards of one
// quantization.
func stripSplitSuffix(name string) string {
	return splitSuffixPattern.ReplaceAllString(name, "")
}

// GGUFSplitShard describes the recognized shard suffix of a split-GGUF
// filename. Start and End delimit the decimal shard index within the original
// name, so callers that group shards can replace only the variable part while
// retaining the shard total and extension spelling.
type GGUFSplitShard struct {
	Index int
	Total int
	Start int
	End   int
}

// ParseGGUFSplitShard reports whether name carries the recognized split-GGUF
// shard suffix and, when it does, returns its index/total plus the byte range
// of the index within name. The suffix grammar is the same one used by
// stripSplitSuffix.
func ParseGGUFSplitShard(name string) (GGUFSplitShard, bool) {
	loc := splitSuffixPattern.FindStringSubmatchIndex(name)
	if len(loc) != 6 {
		return GGUFSplitShard{}, false
	}
	index, err := strconv.Atoi(name[loc[2]:loc[3]])
	if err != nil {
		return GGUFSplitShard{}, false
	}
	total, err := strconv.Atoi(name[loc[4]:loc[5]])
	if err != nil {
		return GGUFSplitShard{}, false
	}
	return GGUFSplitShard{Index: index, Total: total, Start: loc[2], End: loc[3]}, true
}

// ggufQuantType extracts a quantization token from either the filename or its
// repo-relative path. Some GGUF repos put split shards under a quantized
// directory such as "UD-Q4_K_XL/" while the individual shard names omit the
// quant token, so checking only FileInfo.Name is not enough.
//
// A recognized split suffix is stripped before matching. Underscore-delimited
// shard names such as "model-Q4_K_M_00001-of-00002.gguf" (including the legacy
// ".gguf-split" spelling) otherwise hide the quant token behind the shard
// separator. Extended tokens without a recognized split suffix, such as
// "Q4_K_M_EXTRA", remain unclassified.
func ggufQuantType(f FileInfo) string {
	candidates := []string{f.Name, f.Path}
	for _, candidate := range candidates {
		if candidate == "" {
			continue
		}
		candidate = stripSplitSuffix(candidate)
		if m := quantPattern.FindStringSubmatch(strings.ToUpper(candidate)); len(m) >= 5 {
			quant := strings.ReplaceAll(strings.ToUpper(m[3]), "-", "_")
			if quant == "" {
				quant = strings.ToUpper(m[4])
			}
			if m[2] != "" {
				return "UD_" + quant
			}
			return quant
		}
	}
	return ""
}

// GGUFQuantType extracts the canonical quantization label for a GGUF artifact.
// name is the basename and relativePath is the repository-relative path; the
// latter lets directory-qualified quants be recognized when split shard names
// omit the token. A recognized split suffix is stripped before matching, and
// tokens that extend a known quant label without a recognized split suffix
// (for example "Q4_K_M_EXTRA") remain unclassified. It is the shared
// classifier for callers outside this package.
func GGUFQuantType(name, relativePath string) string {
	return ggufQuantType(FileInfo{Name: name, Path: relativePath})
}

// IsMMProjFile reports whether a GGUF filename is a multimodal projector
// (vision encoder) file. These files live alongside LLM quantizations in
// multimodal GGUF repos and must be downloaded as a companion to the chosen
// LLM quant — they are not user-selectable quantizations themselves.
//
// This predicate owns the artifact-role rule for vision-encoder companions:
// it recognises every known naming convention (a leading "mmproj-", the
// mradermacher dot-separated ".mmproj-", and the "-mmproj" suffix forms) by
// matching "mmproj" in the lowercased basename. Other packages that must
// classify the same artifact (for example the server's cache-selection and
// cache-metadata models) delegate here instead of keeping a divergent copy.
// The whole-folder deletion classifier uses a narrower explicit-shape rule
// (isModelCompanionFileName): an incidental interior "mmproj" substring must
// never suppress a model key there, while this artifact role must never lose
// a projector.
func IsMMProjFile(name string) bool {
	return strings.Contains(strings.ToLower(filepath.Base(name)), "mmproj")
}

func isGGUFImatrixFile(name string) bool {
	base := strings.ToLower(filepath.Base(name))
	return base == "imatrix.gguf" || strings.HasSuffix(base, "-imatrix.gguf") || strings.HasSuffix(base, ".imatrix.gguf")
}

// isGGUFMTPFile reports whether a GGUF filename is a Multi-Token Prediction
// (MTP) head companion file. These files sit alongside LLM quantizations in
// GGUF repos (e.g. mtp-gemma-4-26B-A4B-it.gguf) but are not user-selectable
// quantizations themselves. MTP files that carry a recognized quantization
// token (e.g. gemma-4-26B-A4B-it-BF16-MTP.gguf) are not caught here — they
// have proper quant labels and will still appear as quantization options.
func isGGUFMTPFile(name string) bool {
	return strings.HasPrefix(strings.ToLower(filepath.Base(name)), "mtp-")
}

// hasMTPMarker reports whether a GGUF filename carries an "MTP" segment marking
// it as a Multi-Token Prediction variant of an otherwise normal quantization
// (e.g. model-MTP-Q4_K_M.gguf or model-Q4_K_M-MTP.gguf). Unlike isGGUFMTPFile,
// which catches headless "mtp-*" companion files with no quant token, these
// files are full models that carry a recognized quantization token and must
// appear as their own quantization options — separate from the non-MTP twin
// that shares the same token. The marker is matched as a delimiter-bounded
// segment (hyphen, underscore, dot, or whitespace) so it never trips on
// substrings inside other tokens.
func hasMTPMarker(name string) bool {
	base := strings.ToLower(filepath.Base(name))
	base = trimGGUFSuffix(base)
	for _, seg := range strings.FieldsFunc(base, func(r rune) bool {
		return r == '-' || r == '_' || r == '.' || unicode.IsSpace(r)
	}) {
		if seg == "mtp" {
			return true
		}
	}
	return false
}

// analyzeGGUF analyzes GGUF files and extracts quantization information.
// Multimodal projector ("mmproj") files are detected and kept separate from
// LLM quantizations so the picker shows clean quant options while still
// knowing to bundle the vision encoder with any quant download. MTP
// (Multi-Token Prediction) companion files without a recognized quantization
// token are filtered out alongside imatrix files.
func analyzeGGUF(files []FileInfo) *GGUFInfo {
	info := &GGUFInfo{}

	// Partition GGUF files (including legacy ".gguf-split" shards) into LLM
	// quants vs mmproj vision encoders.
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
		llmFiles = append(llmFiles, f)
	}

	if len(llmFiles) == 0 && len(info.MMProjFiles) == 0 {
		return nil
	}

	// Extract model name and parameter count from the first LLM file (or the
	// first mmproj file if the repo is mmproj-only, which is rare).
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

	// Group LLM GGUF files into quantizations. Sharded/split quants (files named
	// like model-Q4_K_M-00001-of-00003.gguf) must be merged into one entry whose
	// size is the sum of all shards — otherwise each shard shows up as its own
	// option with only a fraction of the real size and wrong RAM estimate.
	type quantGroup struct {
		key   string
		files []FileInfo
	}
	var order []string
	groups := make(map[string]*quantGroup)

	for _, f := range llmFiles {
		// Artifact identity is the shard-normalized repository path, not the
		// human-readable quant label. Distinct artifacts may share a quant token
		// (for example a QAD variant and an ordinary Q4_0); splitting is based
		// only on the existing explicit shard-name convention.
		//
		// MTP (Multi-Token Prediction) variants carry the same quant token as
		// their non-MTP twin (model-MTP-Q4_K_M.gguf vs model-Q4_K_M.gguf) but are
		// distinct downloadable models, so they get a separate key — otherwise
		// the two would merge into one row with a bogus summed size. MTP-ness is
		// uniform across a quant's shards, so this still merges shards correctly.
		key := strings.ToLower(stripSplitSuffix(f.Path))
		if key == "" {
			key = strings.ToLower(stripSplitSuffix(f.Name))
		}
		if hasMTPMarker(f.Name) {
			key += "|MTP"
		}

		g := groups[key]
		if g == nil {
			g = &quantGroup{key: key}
			groups[key] = g
			order = append(order, key)
		}
		g.files = append(g.files, f)
	}

	for _, key := range order {
		if q := quantizationFromGroup(groups[key].files); q != nil {
			info.Quantizations = append(info.Quantizations, *q)
		}
	}

	// Sort with the least-compressed / largest variants first so the list reads
	// from full precision and heavier quants down toward smaller files. The
	// repository path is the final tie-breaker so artifacts with the same size
	// and quant label keep a deterministic order; that order also decides the
	// single default selection in recommendedQuantIndex.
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

// quantizationFromGroup builds a single GGUFQuantization from one or more files
// that belong to the same quantization. For split GGUFs the group holds every
// shard; sizes are summed and RAM is estimated from the combined total. The
// representative File keeps the (first shard's) metadata but carries the
// aggregated size so existing consumers see the real footprint.
func quantizationFromGroup(files []FileInfo) *GGUFQuantization {
	if len(files) == 0 {
		return nil
	}

	// Sort shards by name so part 00001 comes first and Files[] is ordered.
	sort.Slice(files, func(i, j int) bool { return files[i].Name < files[j].Name })

	var totalSize int64
	paths := make([]string, 0, len(files))
	for _, f := range files {
		totalSize += f.Size
		paths = append(paths, f.Path)
	}

	// Determine quant type from any file's name/path. Split repos sometimes put
	// the token in the containing directory rather than every shard filename.
	quantType := ""
	for _, f := range files {
		quantType = ggufQuantType(f)
		if quantType != "" {
			break
		}
	}

	rep := files[0]
	rep.Size = totalSize
	rep.SizeHuman = humanSize(totalSize)

	ram := estimateRAM(totalSize)

	// MTP-ness is uniform across a group's shards; the representative carries it.
	isMTP := hasMTPMarker(rep.Name)

	if quantType == "" {
		// No recognized quantization (split file or unknown format).
		return &GGUFQuantization{
			Name:              "Unknown",
			File:              rep,
			Quality:           3,
			QualityStars:      qualityToStars(3),
			EstimatedRAM:      ram,
			EstimatedRAMHuman: humanSize(ram),
			Description:       "Unknown quantization format",
			Parts:             len(files),
			Files:             paths,
			IsMTP:             isMTP,
		}
	}

	baseQuantType := strings.TrimPrefix(quantType, "UD_")
	quality := quantQuality[baseQuantType]
	if quality == 0 {
		quality = 3 // Default to medium if not found
	}

	desc := quantDescriptions[baseQuantType]
	if desc == "" {
		desc = "Quantized model"
	}
	if isMTP {
		desc += " · MTP (multi-token prediction) variant"
	}

	return &GGUFQuantization{
		Name:              quantType,
		File:              rep,
		Quality:           quality,
		QualityStars:      qualityToStars(quality),
		EstimatedRAM:      ram,
		EstimatedRAMHuman: humanSize(ram),
		Description:       desc,
		Parts:             len(files),
		Files:             paths,
		IsMTP:             isMTP,
	}
}

// qualityToStars converts a 1-5 quality rating to star representation.
func qualityToStars(quality int) string {
	filled := quality
	empty := 5 - quality
	return strings.Repeat("★", filled) + strings.Repeat("☆", empty)
}

// estimateRAM estimates RAM usage for a GGUF file.
// Formula: file_size * 1.1 + 500MB overhead
func estimateRAM(fileSize int64) int64 {
	const overhead = 500 * 1024 * 1024 // 500 MiB
	return int64(float64(fileSize)*1.1) + overhead
}

// preferredMMProj picks the preferred multimodal projector file from a set.
// Preference order by precision: F16 > BF16 > F32 > first file. Returns the
// chosen FileInfo and a narrow filter string (lowercased basename without
// .gguf extension) that matches only that file under the downloader's
// case-insensitive substring filter semantics.
func preferredMMProj(files []FileInfo) (FileInfo, string) {
	precedence := []string{"-f16", "-bf16", "-f32"}
	for _, p := range precedence {
		for i := range files {
			name := strings.ToLower(filepath.Base(files[i].Name))
			if strings.Contains(name, p) {
				return files[i], trimGGUFSuffix(name)
			}
		}
	}
	// Fallback: pick the first file and build a filter from its full basename
	// so the filter still matches exactly one file.
	name := strings.ToLower(filepath.Base(files[0].Name))
	return files[0], trimGGUFSuffix(name)
}

// artifactPath returns the repository-relative path used as an artifact's
// identity, falling back to the filename for callers that do not populate Path.
func artifactPath(f FileInfo) string {
	if f.Path != "" {
		return f.Path
	}
	return f.Name
}

// mmprojArtifactID returns the legacy deterministic basename ID for an mmproj
// artifact. Same-basename files in different directories are distinguished by
// disambiguateGGUFSelectableItems, which appends a path discriminator only when
// IDs actually collide.
func mmprojArtifactID(f FileInfo) string {
	filter := strings.ToLower(trimGGUFSuffix(filepath.Base(f.Name)))
	if filter == "" {
		filter = "mmproj"
	}
	return "mmproj-" + filter
}

// recommendedQuantIndex returns the index of the single quantization artifact
// that the default/recommended GGUF selection should include. Quantizations are
// ordered by descending size, then name, then path (see analyzeGGUF).
//
// With budget <= 0 (unset) the rule is deterministic and unchanged:
//
//  1. the first auto-recommendable Q4_K_M/UD_Q4_K_M artifact (the conventional
//     default);
//  2. otherwise the first auto-recommendable artifact with quality >= 4 and
//     size < 10 GiB.
//
// With budget > 0 the candidate set is restricted to auto-recommendable
// artifacts whose EstimatedRAM fits the budget, then the same two rules run in
// order over that set (rule 2 keeps its size guard). When some artifacts fit
// but neither rule matches, the fittest candidate is the highest-quality
// fitting artifact (smaller size wins a quality tie; list order breaks exact
// ties). When NOTHING fits, the fallback is the auto-recommendable artifact
// with the smallest EstimatedRAM (list order breaks ties); a repository with no
// auto-recommendable artifact still returns -1.
//
// Auto-recommendable means non-MTP and not a custom-runtime packing: MTP
// variants and the PrismML ternary types (PTQ1_0, PQ2_0) are offered as
// explicit choices but never auto-recommended in any mode.
//
// Exactly one index is returned, so a repository containing several artifacts
// with the same quant token cannot put all of them in one recommended request.
func recommendedQuantIndex(quants []GGUFQuantization, budget int64) int {
	if budget <= 0 {
		for i := range quants {
			q := &quants[i]
			if autoRecommendable(q) && (q.Name == "Q4_K_M" || q.Name == "UD_Q4_K_M") {
				return i
			}
		}
		for i := range quants {
			q := &quants[i]
			if autoRecommendable(q) && q.Quality >= 4 && q.File.Size < 10*1024*1024*1024 { // < 10 GiB
				return i
			}
		}
		return -1
	}

	fitting := make([]int, 0, len(quants))
	for i := range quants {
		q := &quants[i]
		if autoRecommendable(q) && q.EstimatedRAM <= budget {
			fitting = append(fitting, i)
		}
	}
	if len(fitting) == 0 {
		// Nothing fits: fall back to the smallest-RAM auto-recommendable artifact.
		best := -1
		for i := range quants {
			q := &quants[i]
			if !autoRecommendable(q) {
				continue
			}
			if best == -1 || q.EstimatedRAM < quants[best].EstimatedRAM {
				best = i
			}
		}
		return best
	}
	for _, i := range fitting {
		q := &quants[i]
		if q.Name == "Q4_K_M" || q.Name == "UD_Q4_K_M" {
			return i
		}
	}
	for _, i := range fitting {
		q := &quants[i]
		if q.Quality >= 4 && q.File.Size < 10*1024*1024*1024 { // < 10 GiB
			return i
		}
	}
	// Fits, but no established rule matches: highest quality, then smallest
	// size, then earliest in the analyzer's deterministic order.
	best := fitting[0]
	for _, i := range fitting[1:] {
		q, b := &quants[i], &quants[best]
		if q.Quality > b.Quality || (q.Quality == b.Quality && q.File.Size < b.File.Size) {
			best = i
		}
	}
	return best
}

// ApplyGGUFRAMBudget re-picks the single recommended GGUF quantization row
// under an optional RAM budget (bytes; <= 0 means unset and is a no-op).
// Callers apply it to an analyzed repository after selectable items were built
// and then re-run RepoInfo.PopulateDownloadSelection so the recommended
// download follows the new pick. Only rows derived from this repository's
// quantization artifacts are re-picked: branch-variant rows and every other
// category keep their existing recommendation state. Vision-encoder rows are
// reconciled with the new pick so a projector is recommended exactly when a
// quant row is (or when the repository has no LLM quant rows at all).
func ApplyGGUFRAMBudget(info *RepoInfo, budget int64) {
	if info == nil || budget <= 0 || info.Type != TypeGGUF || info.GGUF == nil {
		return
	}
	quants := info.GGUF.Quantizations
	idx := recommendedQuantIndex(quants, budget)
	keys := make(map[string]int, len(quants))
	for i := range quants {
		keys[quantArtifactsKey(quants[i])] = i
	}
	for i := range info.SelectableItems {
		item := &info.SelectableItems[i]
		if item.Category != "quantization" {
			continue
		}
		j, ok := keys[quantArtifactsKeyOfFiles(item.Files)]
		if !ok {
			continue
		}
		item.Recommended = j == idx
	}
	setPreferredMMProjRecommendation(info.SelectableItems, info.GGUF.MMProjFiles, ggufProjectorRecommended(quants, idx))
}

// ggufProjectorRecommended reports whether the preferred mmproj belongs in the
// recommended selection. An mmproj-only repository recommends its projector;
// a repository with LLM quantizations recommends the projector only alongside
// a recommended quant, never as the lone selection.
func ggufProjectorRecommended(quants []GGUFQuantization, quantIndex int) bool {
	return len(quants) == 0 || quantIndex >= 0
}

// setPreferredMMProjRecommendation marks only the preferred vision-encoder item
// as Recommended when recommended is true, and clears every vision-encoder row
// otherwise. Rows are matched by the repository path used to build them.
func setPreferredMMProjRecommendation(items []SelectableItem, mmprojFiles []FileInfo, recommended bool) {
	if len(mmprojFiles) == 0 {
		return
	}
	preferred, _ := preferredMMProj(mmprojFiles)
	preferredPath := artifactPath(preferred)
	for i := range items {
		if items[i].Category != "vision_encoder" {
			continue
		}
		items[i].Recommended = recommended && len(items[i].Files) > 0 && items[i].Files[0] == preferredPath
	}
}

// quantArtifactsKey builds the identity key of one quantization artifact's
// file set: sorted repo-relative paths joined by a separator that cannot
// occur in a path.
func quantArtifactsKey(q GGUFQuantization) string {
	files := q.Files
	if len(files) == 0 {
		files = []string{q.File.Path}
	}
	return quantArtifactsKeyOfFiles(files)
}

func quantArtifactsKeyOfFiles(files []string) string {
	sorted := append([]string(nil), files...)
	sort.Strings(sorted)
	return strings.Join(sorted, "\x00")
}

// isCustomRuntimeQuant reports whether a canonical quant label is a custom
// packing that stock llama.cpp cannot load. Such artifacts stay selectable but
// must never be chosen by the automatic recommendation.
func isCustomRuntimeQuant(name string) bool {
	return name == "PTQ1_0" || name == "PQ2_0"
}

// autoRecommendable reports whether a quantization may be chosen by
// recommendedQuantIndex. MTP variants, custom-runtime packings and
// evidence-free labels (a chain with no strong quantization-family anchor) are
// offered as explicit choices but never auto-recommended. CustomRuntime is the
// analyzer-reported form of the runtime exclusion for structured labels such as
// PTQ1_0_FAST that the exact-name check cannot recognize; Analyzer 1 always
// leaves it and evidenceFree false, so its behavior is unchanged.
func autoRecommendable(q *GGUFQuantization) bool {
	return !q.IsMTP && !q.CustomRuntime && !q.evidenceFree && !isCustomRuntimeQuant(q.Name)
}

// GGUFToSelectableItems converts GGUF quantizations to SelectableItems.
// This provides a unified interface for the web UI.
//
// Exactly one auto-recommendable quantization artifact is Recommended when
// recommendedQuantIndex finds a suitable one, following that deterministic
// rule; a repository whose artifacts are all MTP variants, custom-runtime
// packings or evidence-free labels has no recommended quant row. A configured
// RAM budget does not change this build step: ApplyGGUFRAMBudget re-picks the
// recommended row afterwards for callers whose setting is set. When the repo
// contains mmproj vision-encoder files
// (multimodal models), an additional SelectableItem with
// Category="vision_encoder" is emitted for the preferred mmproj file. It is
// Recommended only when a quant row is also Recommended (or the repository has
// no LLM quantizations at all), so the projector always accompanies a chosen
// model instead of becoming the recommended download on its own.
func GGUFToSelectableItems(info *GGUFInfo) []SelectableItem {
	if info == nil {
		return nil
	}
	if len(info.Quantizations) == 0 && len(info.MMProjFiles) == 0 {
		return nil
	}

	items := make([]SelectableItem, 0, len(info.Quantizations)+1)

	recommendedIndex := recommendedQuantIndex(info.Quantizations, 0)
	projectorRecommended := ggufProjectorRecommended(info.Quantizations, recommendedIndex)

	// Keep FilterValue compatible as a legacy label, but derive row uniqueness
	// from artifact paths below; a quant token or basename is not identity.
	repoHasMTP := false
	for _, q := range info.Quantizations {
		if q.IsMTP {
			repoHasMTP = true
		}
	}

	for i, q := range info.Quantizations {
		// Only the deterministic default artifact is recommended. MTP variants
		// and custom-runtime packings are specialist options and are never
		// auto-recommended; recommendedQuantIndex already excludes them.
		recommended := i == recommendedIndex

		// Files to download for this quant: all shards when split, else the one
		// file. Fall back to the representative path if Files wasn't populated.
		files := q.Files
		if len(files) == 0 {
			files = []string{q.File.Path}
		}

		// FilterValue remains a legacy human/filter label. Smart GGUF request
		// builders should use Files as the exact artifact identity instead.
		filterValue := strings.ToLower(strings.TrimPrefix(q.Name, "UD_"))
		if strings.HasPrefix(q.Name, "APEX_") {
			filterValue = strings.ToLower(strings.ReplaceAll(q.Name, "_", "-"))
		}
		if q.Name == "Unknown" {
			filterValue = strings.ToLower(stripSplitSuffix(filepath.Base(q.File.Name)))
		}
		// When MTP twins exist, the bare quant token matches both the MTP and
		// non-MTP file. Use the representative file's full base name (shard suffix
		// stripped so every shard still matches) as the filter - it uniquely
		// identifies this quant's files because the "-MTP-" segment is part of it.
		if repoHasMTP {
			filterValue = strings.ToLower(stripSplitSuffix(filepath.Base(q.File.Name)))
		}

		// Annotate multi-part quants so the user sees they are sharded.
		desc := q.Description
		if q.Parts > 1 {
			desc = fmt.Sprintf("%s · %d files", desc, q.Parts)
		}

		label, id := ggufSelectableIdentity(q)

		item := SelectableItem{
			ID:             id,
			Label:          label,
			Description:    desc,
			Size:           q.File.Size,
			SizeHuman:      q.File.SizeHuman,
			Quality:        q.Quality,
			QualityStars:   q.QualityStars,
			Recommended:    recommended,
			Category:       "quantization",
			FilterValue:    filterValue,
			Files:          files,
			AlternateFiles: q.AlternateFiles,
			RAM:            q.EstimatedRAM,
			RAMHuman:       q.EstimatedRAMHuman,
		}
		items = append(items, item)
	}

	// Append a vision-encoder companion item for EVERY mmproj file present, so
	// the user can pick the precision they want (f16 / bf16 / f32 / …) instead
	// of being limited to one. Files are compared by repository path, not
	// basename: two directories may each contain "mmproj-F16.gguf", and those
	// are distinct artifacts. The preferred file (preferredMMProj precedence)
	// is the only one marked Recommended, and only alongside a recommended
	// quant, so the recommended selection auto-bundles a sensible mmproj with
	// the chosen quant (issue #76) without ever recommending a lone projector.
	// FilterValue stays a legacy basename token; Files carries the exact
	// artifact identity (including the directory).
	if len(info.MMProjFiles) > 0 {
		preferred, _ := preferredMMProj(info.MMProjFiles)
		preferredPath := artifactPath(preferred)
		// Emit the preferred file first (default/recommended pick), then the
		// rest, so the recommended mmproj appears at the top of the list.
		ordered := make([]FileInfo, 0, len(info.MMProjFiles))
		ordered = append(ordered, preferred)
		for _, f := range info.MMProjFiles {
			if artifactPath(f) != preferredPath {
				ordered = append(ordered, f)
			}
		}

		// Build the description once; it is shared across all mmproj items.
		mmDesc := "Multimodal projector"
		if info.MMProjUpstreamRepo != "" {
			mmDesc += " · upstream: " + info.MMProjUpstreamRepo
		}

		for _, f := range ordered {
			base := filepath.Base(f.Name)
			filter := strings.ToLower(trimGGUFSuffix(base))
			items = append(items, SelectableItem{
				ID:           mmprojArtifactID(f),
				Label:        base,
				Description:  mmDesc,
				Size:         f.Size,
				SizeHuman:    f.SizeHuman,
				Category:     "vision_encoder",
				FilterValue:  filter,
				Files:        []string{artifactPath(f)},
				UpstreamRepo: info.MMProjUpstreamRepo,
			})
		}
		setPreferredMMProjRecommendation(items, info.MMProjFiles, projectorRecommended)
	}

	return disambiguateGGUFSelectableItems(items)
}

// disambiguateGGUFSelectableItems appends a reversible, collision-free path
// identity only when existing labels or IDs collide. This applies uniformly to
// quantizations, MTP variants, and vision-encoder files.
func disambiguateGGUFSelectableItems(items []SelectableItem) []SelectableItem {
	idCounts, labelCounts := make(map[string]int), make(map[string]int)
	for _, item := range items {
		idCounts[item.ID]++
		labelCounts[item.Label]++
	}
	for i := range items {
		files := append([]string(nil), items[i].Files...)
		sort.Strings(files)
		identity := strings.Join(files, "\x00")
		if idCounts[items[i].ID] > 1 {
			items[i].ID += "-artifact-" + base64.RawURLEncoding.EncodeToString([]byte(identity))
		}
		if labelCounts[items[i].Label] > 1 {
			items[i].Label += " · " + strings.Join(files, ", ")
		}
	}
	return items
}

// ggufSelectableIdentity returns stable display and UI identities derived from
// the quant label plus the existing MTP distinction. Callers add a path
// discriminator only when multiple artifacts would otherwise collide.
func ggufSelectableIdentity(q GGUFQuantization) (label, id string) {
	label, id = q.Name, strings.ToLower(q.Name)
	if q.IsMTP {
		label += " (MTP)"
		id += "-mtp"
	}
	return label, id
}
