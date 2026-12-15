// Copyright 2025
// SPDX-License-Identifier: Apache-2.0

package hfdownloader

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// This file is the internal Xet transport boundary. It keeps Xet capability at
// the file-metadata/transport layer: a descriptor parsed from one pinned
// resolve metadata response, and a selection rule that chooses Xet only when
// that descriptor is usable AND an injected helper-capability probe reports a
// compatible helper. Nothing here leaks into PlanItem, Job, the API or the UI,
// and no Hub token, Xet header or CAS credential is exported.
//
// The native helper and its reconstruction/CAS session live in a separate
// binary and process; this package owns the boundary, the typed resume record
// and the Go sidecar client (xet_resume.go and xet_client.go).

const (
	// xetFileInfoAccept asks the resolve endpoint for the direct 200
	// file-info form instead of the legacy 302 CDN redirect.
	xetFileInfoAccept = "application/vnd.xet-fileinfo+json"

	headerXetHash         = "X-Xet-Hash"
	headerXetLinkedSize   = "X-Linked-Size"
	headerXetRefreshRoute = "X-Xet-Refresh-Route"
	headerRepoCommit      = "X-Repo-Commit"
	headerLink            = "Link"
	xetAuthRel            = "xet-auth"
)

// xetFileDescriptor is the Xet capability descriptor for one planned file,
// retained from a pinned resolve metadata response. It stays at the
// file-metadata/transport boundary and is never part of a public shape.
type xetFileDescriptor struct {
	fileID    string // X-Xet-Hash: the Xet file identity
	size      int64  // X-Linked-Size: the actual file size
	commit    string // X-Repo-Commit: the commit the metadata describes
	authRoute string // Link rel="xet-auth", else X-Xet-Refresh-Route
	// resolveOrigin is the canonical origin (xetOrigin) of the pinned resolve
	// request that produced this descriptor. The auth route is usable only
	// when it is same-origin with it: Hub metadata is not a trust anchor for
	// another origin, and the Hub Authorization must never travel there.
	resolveOrigin string
}

// validFor reports whether the descriptor describes pinnedCommit, matches the
// planned file's expected size, and carries every field a Xet transfer needs. A
// descriptor alone is never capability: the helper probe must also be
// compatible (see selectTransferBackend).
//
// The size agreement is an invariant, not a capability hint: a wrong-length
// reconstruction stored under the expected blob key would be indistinguishable
// from the planned file, so a mismatch -- and an unknown (zero) planned size --
// means "not Xet", never an error.
//
// The file identity shares the canonical 64-hex shape with SHA-256 names but is
// a Xet Merkle hash, not a SHA-256 digest; canonicalSHA256 is used only as that
// shape check. A size of zero (or absent) is rejected because an empty file has
// nothing for a Xet transfer to reconstruct.
func (d *xetFileDescriptor) validFor(pinnedCommit string, expectedSize int64) bool {
	if d == nil || pinnedCommit == "" {
		return false
	}
	if d.commit == "" || !strings.EqualFold(d.commit, pinnedCommit) {
		return false
	}
	if !canonicalSHA256(d.fileID) {
		return false
	}
	if d.size <= 0 || expectedSize <= 0 || d.size != expectedSize {
		return false
	}
	return xetAuthRouteTrusted(d.authRoute, d.resolveOrigin)
}

// parseXetFileDescriptor builds a descriptor from resolve response headers. It
// returns nil unless every retained field is present and usable for
// pinnedCommit and expectedSize: a missing/mismatched commit, a missing or
// malformed Xet hash, a missing or inconsistent size, and an auth route that is
// missing, malformed or not bound to the origin of resolveURL all mean "not
// Xet". Binding at parse time makes an unsafe route indistinguishable from
// absent capability, so no later stage can send the Hub Authorization to it.
func parseXetFileDescriptor(header http.Header, resolveURL, pinnedCommit string, expectedSize int64) *xetFileDescriptor {
	desc := &xetFileDescriptor{
		fileID:        strings.ToLower(strings.TrimSpace(header.Get(headerXetHash))),
		commit:        strings.TrimSpace(header.Get(headerRepoCommit)),
		authRoute:     xetAuthRoute(header),
		resolveOrigin: xetOrigin(resolveURL),
	}
	if size, err := strconv.ParseInt(strings.TrimSpace(header.Get(headerXetLinkedSize)), 10, 64); err == nil {
		desc.size = size
	}
	if !desc.validFor(pinnedCommit, expectedSize) {
		return nil
	}
	return desc
}

// xetAuthRoute extracts the Xet auth route: the Link rel="xet-auth" target is
// preferred, and the legacy X-Xet-Refresh-Route header is used only when no
// such link is present.
func xetAuthRoute(header http.Header) string {
	if route := linkRelTarget(header.Values(headerLink), xetAuthRel); route != "" {
		return route
	}
	return strings.TrimSpace(header.Get(headerXetRefreshRoute))
}

// linkValue is one "<target>; params" entry of a Link header.
type linkValue struct {
	target string
	params string
}

// linkRelTarget returns the target of the first Link value whose rel parameter
// names rel.
func linkRelTarget(headerValues []string, rel string) string {
	for _, line := range headerValues {
		for _, lv := range splitLinkValues(line) {
			if linkRelMatches(lv.params, rel) {
				return lv.target
			}
		}
	}
	return ""
}

// splitLinkValues splits one Link header line into its link-values. Commas
// inside a "<...>" URI reference do not start a new value; a comma starts one
// only when the next non-space character is "<".
func splitLinkValues(line string) []linkValue {
	var out []linkValue
	for {
		lt := strings.IndexByte(line, '<')
		if lt < 0 {
			return out
		}
		gt := strings.IndexByte(line[lt+1:], '>')
		if gt < 0 {
			return out
		}
		gt += lt + 1
		target := strings.TrimSpace(line[lt+1 : gt])
		rest := line[gt+1:]
		end := len(rest)
		for i := 0; i < len(rest); i++ {
			if rest[i] != ',' {
				continue
			}
			j := i + 1
			for j < len(rest) && (rest[j] == ' ' || rest[j] == '\t') {
				j++
			}
			if j < len(rest) && rest[j] == '<' {
				end = i
				break
			}
		}
		out = append(out, linkValue{target: target, params: rest[:end]})
		if end == len(rest) {
			return out
		}
		line = rest[end+1:]
	}
}

// linkRelMatches reports whether a link-value's parameters carry rel with one
// of its (space-separated, case-insensitive) relation types equal to want.
func linkRelMatches(params, want string) bool {
	for _, param := range strings.Split(params, ";") {
		kv := strings.SplitN(param, "=", 2)
		if len(kv) != 2 || !strings.EqualFold(strings.TrimSpace(kv[0]), "rel") {
			continue
		}
		value := strings.Trim(strings.TrimSpace(kv[1]), `"`)
		for _, token := range strings.Fields(value) {
			if strings.EqualFold(token, want) {
				return true
			}
		}
	}
	return false
}

// xetMetadataTimeout bounds the one optional Xet metadata request. It is a
// package variable (not a public API) so tests can lower it deterministically,
// mirroring headForETagTimeout.
var xetMetadataTimeout = 10 * time.Second

// discoverXetFileDescriptor performs at most ONE bounded resolve metadata
// request and returns the Xet descriptor it carries. Both established forms are
// read from the response headers without following the CDN redirect: the
// direct 200 file-info response and the legacy 302 redirect.
//
// A nil descriptor with a nil error means "no Xet capability" (a non-Xet file,
// a mirror/endpoint without the metadata, a malformed response, or metadata
// that disagrees with the pinned commit or the planned size), so the caller
// keeps HTTP. The same holds for every non-success metadata status, including
// 401/403: this probe establishes no transfer capability, and the ordinary
// payload request reports its own authorization error authoritatively. An
// error is reserved for outcomes that must not be silently converted into an
// HTTP fallback: caller cancellation.
func discoverXetFileDescriptor(parentCtx context.Context, httpc *http.Client, token, resolveURL, pinnedCommit string, expectedSize int64) (*xetFileDescriptor, error) {
	if pinnedCommit == "" {
		// Unpinned metadata may describe different bytes than the planned
		// revision; it is never Xet capability.
		return nil, nil
	}
	reqCtx, cancel := context.WithTimeout(parentCtx, xetMetadataTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodHead, resolveURL, nil)
	if err != nil {
		return nil, nil
	}
	addAuth(req, token)
	req.Header.Set("Accept", xetFileInfoAccept)
	req.Header.Set("Accept-Encoding", "identity")

	// Read metadata from a redirect response itself; never contact the CDN
	// location before a transport has actually been chosen.
	noRedirect := *httpc
	noRedirect.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	resp, err := noRedirect.Do(req)
	if err != nil {
		// Check the CALLER's context: the internal metadata timeout is a
		// capability miss, only genuine cancellation is an error.
		if cerr := parentCtx.Err(); cerr != nil {
			return nil, cerr
		}
		return nil, nil
	}
	defer resp.Body.Close()

	switch resp.StatusCode {
	case http.StatusOK, http.StatusFound:
	default:
		// A reject of this optional metadata probe establishes no Xet
		// capability: a mirror may refuse only this HEAD while serving the
		// ordinary payload, so the HTTP route stays available and the
		// payload request's own authorization error is authoritative. The
		// trusted CAS auth route is different: once capability is
		// established, its 401/403 stays a hard failure (xet_auth.go).
		return nil, nil
	}
	return parseXetFileDescriptor(resp.Header, resolveURL, pinnedCommit, expectedSize), nil
}

// xetHelperCapability is the injected native Xet helper's reported state.
type xetHelperCapability int

const (
	// xetHelperUnavailable means no helper is installed.
	xetHelperUnavailable xetHelperCapability = iota
	// xetHelperIncompatible means a helper exists but cannot serve this build.
	xetHelperIncompatible
	// xetHelperCompatible means the helper can serve Xet transfers.
	xetHelperCompatible
)

// xetHelperProbe reports the native Xet helper capability. Capability misses
// return a capability value and no error. A non-nil error is reserved for
// failures that must not be masked by an HTTP fallback (authentication,
// integrity, ownership, local I/O); it is propagated unchanged.
type xetHelperProbe func(context.Context) (xetHelperCapability, error)

// transferBackend is the transport chosen for one file transfer.
type transferBackend int

const (
	transferBackendHTTP transferBackend = iota
	transferBackendXet
)

// xetTransport is the injected native-Xet boundary: the helper capability
// probe plus the reconstruction driver the Go checkpoint engine assigns units
// to. The helper binary and its CAS session are external; xet_client.go is the
// Go side of the control protocol. Download resolves the installed helper into
// this transport when Settings.xet is nil (xet_install.go); without an
// installed helper every transfer keeps the HTTP path. Tests inject a fake to
// exercise selection and the transfer boundary without spawning a process, or
// the real client against a fake helper process.
type xetTransport struct {
	probe  xetHelperProbe
	driver xetTransferDriver
	// close releases the helper this run owns. It is called exactly once by
	// Download, after every item goroutine stopped; nil means the driver owns
	// its own lifecycle. A close failure is a warning, never a transfer
	// failure.
	close func() error
	// startCancelled marks a transport that carries only the start failure of
	// the caller's cancelled context. It is one item's outcome, not a
	// capability verdict for the run, so the resolver must not memoize it: the
	// probe still surfaces the cancellation to that item, while a later item
	// retries the start with its own context.
	startCancelled bool
}

// errXetTransferUnavailable reports an injected compatible helper without a
// transfer implementation. It is a wiring error, never a capability miss, so
// it is not converted into an HTTP fallback.
var errXetTransferUnavailable = errors.New("xet helper is compatible but no transfer driver is installed")

// selectTransferBackend is the single backend-selection rule for one file: Xet
// only when the descriptor is valid for the pinned commit and the planned size
// AND the helper capability is compatible; every other combination stays on
// HTTP. It is pure and deterministic.
func selectTransferBackend(desc *xetFileDescriptor, pinnedCommit string, expectedSize int64, capability xetHelperCapability) transferBackend {
	if !desc.validFor(pinnedCommit, expectedSize) {
		return transferBackendHTTP
	}
	if capability != xetHelperCompatible {
		return transferBackendHTTP
	}
	return transferBackendXet
}

// chooseXetBackend is the transport decision Download uses for one file. The
// injected probe runs BEFORE metadata discovery, so an absent or incompatible
// helper costs no request. Capability/setup misses (no helper, incompatible
// helper, no usable metadata, metadata inconsistent with the pinned commit or
// planned size, endpoint without the metadata or rejecting the probe) return
// the HTTP backend; probe errors and caller cancellation are returned.
func chooseXetBackend(ctx context.Context, httpc *http.Client, token, resolveURL, pinnedCommit string, expectedSize int64, probe xetHelperProbe) (transferBackend, *xetFileDescriptor, error) {
	if probe == nil {
		return transferBackendHTTP, nil, nil
	}
	capability, err := probe(ctx)
	if err != nil {
		return transferBackendHTTP, nil, err
	}
	if capability != xetHelperCompatible {
		return transferBackendHTTP, nil, nil
	}
	desc, err := discoverXetFileDescriptor(ctx, httpc, token, resolveURL, pinnedCommit, expectedSize)
	if err != nil {
		return transferBackendHTTP, nil, err
	}
	if selectTransferBackend(desc, pinnedCommit, expectedSize, capability) != transferBackendXet {
		return transferBackendHTTP, nil, nil
	}
	return transferBackendXet, desc, nil
}
