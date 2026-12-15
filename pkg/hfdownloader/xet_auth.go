// Copyright 2026
// SPDX-License-Identifier: Apache-2.0

package hfdownloader

// The CAS session seed of one Xet file. A pinned resolve response names the
// Hub's own token endpoint (the descriptor's auth route); a bounded request to
// it, carrying the same Hub Authorization as the metadata request, grants a
// short-lived CAS endpoint and access token. The route is used only when it is
// same-origin with the resolve request that produced the metadata
// (xetAuthRouteTrusted); Hub metadata never redirects the Hub token to another
// origin. The seed is a secret: it travels only into the helper's framed
// start_transfer message (xet_client.go) and is never logged, formatted,
// persisted or put into a public shape.
//
// The seed itself is never refreshed proactively. A token that expires
// mid-transfer is reported by the helper as its classified auth error; the
// checkpoint then re-fetches the seed through this same path, bounded by
// durable progress, and retries only the units still missing (see
// xet_resume.go). hf-xet's native token refresher would run inside the helper:
// its refresh GET carries only the headers the helper is given
// (xet-client-1.8.2 cas_client/auth.rs, DirectRefreshRouteTokenRefresher), so
// matching this route's authenticated behavior would put the Hub token inside
// the helper. The Hub token therefore stays in Go.

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

const (
	// The documented header form of the auth route's CAS seed.
	headerXetCASURL      = "X-Xet-Cas-Url"
	headerXetAccessToken = "X-Xet-Access-Token"
	headerXetTokenExpiry = "X-Xet-Token-Expiration"

	// xetAuthSeedMaxBody bounds the JSON fallback body of the auth route.
	xetAuthSeedMaxBody = 64 * 1024
)

// xetAuthTimeout bounds the one optional CAS seed request. It is a package
// variable (not a public API) so tests can lower it deterministically,
// mirroring xetMetadataTimeout.
var xetAuthTimeout = 10 * time.Second

// xetCASLocalAllowed permits a local:// CAS endpoint in a seed. It is a test
// seam for offline helper experiments; a Hub-served seed must name an https
// CAS endpoint.
var xetCASLocalAllowed = false

// errXetAuthSeed means the auth route answered successfully but its seed was
// missing, malformed or unusable. It is a hard error: it is never converted
// into a silent HTTP fallback.
var errXetAuthSeed = errors.New("the xet auth route returned no usable CAS session")

// xetAuthSeedJSON is the documented JSON fallback shape of the auth route.
// It is local to the parser: only the redacted xetAuthDescriptor escapes.
type xetAuthSeedJSON struct {
	CasURL      string `json:"casUrl"`
	AccessToken string `json:"accessToken"`
	Exp         int64  `json:"exp"`
}

// xetSeedHeaderPresent reports whether the response carries any of the header
// form's fields. When any is present the header form is authoritative and the
// body is not consulted, so a partial header set is invalid, never silently
// completed from JSON.
func xetSeedHeaderPresent(h http.Header) bool {
	return strings.TrimSpace(h.Get(headerXetCASURL)) != "" ||
		strings.TrimSpace(h.Get(headerXetAccessToken)) != "" ||
		strings.TrimSpace(h.Get(headerXetTokenExpiry)) != ""
}

// parseXetAuthSeed parses and validates one seed from the auth route's
// response. Headers win when present; the JSON fallback applies only when all
// three are absent. The CAS URL must be https (local:// only under the test
// seam), the token non-empty and printable, and the expiry a positive future
// Unix time.
func parseXetAuthSeed(h http.Header, body []byte, now time.Time) (xetAuthDescriptor, bool) {
	if xetSeedHeaderPresent(h) {
		expiry, err := strconv.ParseInt(strings.TrimSpace(h.Get(headerXetTokenExpiry)), 10, 64)
		if err != nil {
			return xetAuthDescriptor{}, false
		}
		return newXetAuthSeed(h.Get(headerXetCASURL), h.Get(headerXetAccessToken), expiry, now)
	}
	if len(body) == 0 {
		return xetAuthDescriptor{}, false
	}
	var payload xetAuthSeedJSON
	if err := json.Unmarshal(body, &payload); err != nil {
		return xetAuthDescriptor{}, false
	}
	return newXetAuthSeed(payload.CasURL, payload.AccessToken, payload.Exp, now)
}

// newXetAuthSeed validates one candidate seed. The descriptor's shape check
// covers non-empty bounded values and a printable token; this adds the
// endpoint scheme and the future expiry that only the seed policy requires.
func newXetAuthSeed(casURL, token string, expiresAt int64, now time.Time) (xetAuthDescriptor, bool) {
	seed := xetAuthDescriptor{
		casURL:    strings.TrimSpace(casURL),
		token:     strings.TrimSpace(token),
		expiresAt: expiresAt,
	}
	if !seed.valid() {
		return xetAuthDescriptor{}, false
	}
	if !xetSeedCASURLValid(seed.casURL) {
		return xetAuthDescriptor{}, false
	}
	if seed.expiresAt <= now.Unix() {
		return xetAuthDescriptor{}, false
	}
	return seed, true
}

// xetSeedCASURLValid accepts an https CAS endpoint with a host, or local://
// only under the test seam. Plain http is never a seed endpoint.
func xetSeedCASURLValid(value string) bool {
	if !validXetCASURL(value) {
		return false
	}
	if strings.HasPrefix(value, "https://") {
		u, err := url.Parse(value)
		return err == nil && u.Scheme == "https" && u.Host != ""
	}
	return xetCASLocalAllowed && strings.HasPrefix(value, "local://")
}

// xetAuthRouteReachable reports whether the Hub Authorization may be sent to
// route on transport grounds: https anywhere, plain http only to a loopback
// test endpoint.
func xetAuthRouteReachable(route *url.URL) bool {
	switch route.Scheme {
	case "https":
		return true
	case "http":
		return isLoopbackHost(route.Hostname())
	default:
		return false
	}
}

// xetAuthRouteTrusted reports whether the Hub Authorization may be sent to
// route. Hub metadata is not a trust anchor: the route must be same-origin
// with the pinned resolve request that produced it (scheme, host and effective
// port; host case-insensitive, default port normalized), carry no userinfo,
// and be reachable. Any other route is a capability miss, never a request
// carrying the Hub token. resolveOrigin is the canonical origin from xetOrigin.
func xetAuthRouteTrusted(route, resolveOrigin string) bool {
	u, err := url.Parse(route)
	if err != nil || u.Host == "" || u.User != nil {
		return false
	}
	if !xetAuthRouteReachable(u) {
		return false
	}
	return resolveOrigin != "" && xetOrigin(route) == resolveOrigin
}

// xetOrigin returns the canonical origin of rawURL -- lowercased scheme and
// host with the scheme's default port made explicit -- or "" when rawURL has
// no http(s) host. Two URLs are same-origin exactly when their canonical
// origins are equal.
func xetOrigin(rawURL string) string {
	u, err := url.Parse(rawURL)
	if err != nil || u.Host == "" {
		return ""
	}
	scheme := strings.ToLower(u.Scheme)
	var port string
	switch scheme {
	case "http":
		port = "80"
	case "https":
		port = "443"
	default:
		return ""
	}
	if p := u.Port(); p != "" {
		port = p
	}
	host := strings.ToLower(u.Hostname())
	if host == "" {
		return ""
	}
	return scheme + "://" + net.JoinHostPort(host, port)
}

// isLoopbackHost reports whether host names this machine.
func isLoopbackHost(host string) bool {
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// fetchXetAuthSeed performs at most ONE bounded request to the descriptor's
// auth route and returns the CAS session it grants.
//
// Classification: 401/403 and every other non-2xx status keep their HTTP
// error; 404/405 mean the endpoint has no such route, so Xet is a capability
// miss and the caller keeps HTTP. A successful response with a missing,
// malformed or unusable seed is a hard error, never a silent HTTP fallback.
// A transport error or the internal timeout is a capability miss under the
// same policy as the metadata discovery; genuine caller cancellation
// propagates. Redirects are never followed: the Hub Authorization must not
// reach another origin than the route itself.
//
// Defense in depth: parse-time validity already binds the route to the
// resolve origin (xetAuthRouteTrusted), and this check repeats that same rule
// before any Authorization is attached, so a descriptor built by another path
// can never redirect the Hub token to a different origin.
func fetchXetAuthSeed(parentCtx context.Context, httpc *http.Client, token string, desc *xetFileDescriptor) (xetAuthDescriptor, bool, error) {
	if desc == nil || desc.authRoute == "" || httpc == nil {
		return xetAuthDescriptor{}, false, nil
	}
	if !xetAuthRouteTrusted(desc.authRoute, desc.resolveOrigin) {
		return xetAuthDescriptor{}, false, nil
	}

	reqCtx, cancel := context.WithTimeout(parentCtx, xetAuthTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, desc.authRoute, nil)
	if err != nil {
		return xetAuthDescriptor{}, false, nil
	}
	addAuth(req, token)

	noRedirect := *httpc
	noRedirect.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	resp, err := noRedirect.Do(req)
	if err != nil {
		// Check the CALLER's context: the internal timeout is a capability
		// miss, only genuine cancellation is an error.
		if cerr := parentCtx.Err(); cerr != nil {
			return xetAuthDescriptor{}, false, cerr
		}
		return xetAuthDescriptor{}, false, nil
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusNotFound || resp.StatusCode == http.StatusMethodNotAllowed {
		return xetAuthDescriptor{}, false, nil
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		// 401/403 and every other non-success keep their HTTP error.
		// classifyFileResponse is non-nil for every non-2xx response, so no
		// nil *APIError can become a non-nil error interface here.
		return xetAuthDescriptor{}, false, classifyFileResponse(resp, desc.authRoute)
	}
	// Any successful response is a grant attempt. A response without a usable
	// seed -- 204 No Content carries none at all -- is the concrete
	// errXetAuthSeed, never a typed-nil error.

	// The header form needs no body read: a slow or endless body must not
	// turn a granted session into a timeout.
	var body []byte
	if !xetSeedHeaderPresent(resp.Header) {
		body, err = io.ReadAll(io.LimitReader(resp.Body, xetAuthSeedMaxBody+1))
		if err != nil {
			if cerr := parentCtx.Err(); cerr != nil {
				return xetAuthDescriptor{}, false, cerr
			}
			return xetAuthDescriptor{}, false, nil
		}
		if len(body) > xetAuthSeedMaxBody {
			return xetAuthDescriptor{}, false, errXetAuthSeed
		}
	}
	seed, ok := parseXetAuthSeed(resp.Header, body, time.Now())
	if !ok {
		return xetAuthDescriptor{}, false, errXetAuthSeed
	}
	return seed, true, nil
}
