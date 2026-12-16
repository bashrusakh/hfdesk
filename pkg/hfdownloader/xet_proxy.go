// Copyright 2026
// SPDX-License-Identifier: Apache-2.0

package hfdownloader

// The proxy policy of the native Xet helper process.
//
// The helper is a separate program (the pinned hf-xet 1.8.2 data plane), and
// the only way to hand it a proxy would be the environment of that child
// process: the pinned xet-core has no native proxy configuration API
// (upstream feature request: huggingface/xet-core#909).
//
// # The rule
//
// The helper is selected only when the run's effective proxy policy is
// provably DIRECT for the whole helper transport: no explicit proxy URL, and
// no ambient proxy setting in effect (NoEnvProxy true, or no HTTP_PROXY,
// HTTPS_PROXY or ALL_PROXY in either case). Any active proxy policy - an
// explicit URL, or ambient proxy variables without NoEnvProxy - is a
// capability miss for that run: the file uses HFDesk's HTTP transport and one
// bounded warning names the limitation.
//
// The rule exists because the helper's HTTP stack resolves proxies
// differently than HFDesk's Go client: it is reqwest with hyper-util's proxy
// matcher, where ALL_PROXY is a fallback Go ignores, and the pinned build
// enables reqwest's "system-proxy" feature, which fills every scheme slot the
// environment leaves empty from the OS proxy configuration on Windows and
// macOS. Xet data-plane connections also span more destinations than the CAS
// endpoint (reconstruction and signed CDN URLs), so checking one destination
// cannot prove the route of the whole transport. HFDesk therefore does not
// emulate the Rust matcher; it activates the helper only when there is no
// proxy decision to reproduce.
//
// # Direct mode
//
// A provably direct policy is expressed by removing every proxy variable, in
// any letter case, from a private copy of the parent environment and setting
// NO_PROXY to a list that matches every destination: "*" for host names, and
// the 0.0.0.0/0 and ::/0 networks for IP literals ("*" alone only matches
// hosts the matcher parses as domain names, not as IP addresses). Removing
// the variables alone is not enough on Windows and macOS: the system matcher
// would fall back to the OS configuration for every empty slot. It consults
// its no-proxy list before it selects a proxy, so the marker forces a direct
// connection on every platform.
//
// No helper environment is ever built for an active proxy policy: the helper
// never receives a proxy URL or a credential, so no diagnostic can carry one
// either. HFDesk's own process environment is never mutated.

import "strings"

const (
	// xetHelperDirectNoProxy matches every destination a helper can dial: any
	// domain host through "*", any IPv4 address through 0.0.0.0/0 and any IPv6
	// address through ::/0. It is what makes a direct connection exact on
	// platforms whose matcher also reads the OS proxy configuration.
	xetHelperDirectNoProxy = "*,0.0.0.0/0,::/0"

	// xetProxyLimitationActive is the fixed limitation phrase of an active
	// proxy policy. It names the limitation, never a proxy URL or a
	// credential.
	xetProxyLimitationActive = "the helper cannot guarantee the proxy policy for all Xet data-plane connections"
)

// xetHelperProxyLimitation reports the fixed limitation phrase when the run's
// effective proxy policy is not provably direct for the whole helper
// transport, or "" when the helper may run.
//
// An explicit proxy URL is a policy whatever else is configured, and ambient
// proxy variables are a policy unless NoEnvProxy disables them. An empty
// variable value is not a policy: both HTTP stacks ignore it.
func xetHelperProxyLimitation(proxy *ProxyConfig, parent []string) string {
	if proxy != nil && proxy.URL != "" {
		return xetProxyLimitationActive
	}
	if (proxy == nil || !proxy.NoEnvProxy) && xetAmbientProxyConfigured(parent) {
		return xetProxyLimitationActive
	}
	return ""
}

// xetAmbientProxyConfigured reports whether any ambient proxy variable the
// helper's stack reads has a non-empty value. Both letter cases count: the
// lowercase spelling is a separate variable on Unix and the same one on
// Windows.
func xetAmbientProxyConfigured(parent []string) bool {
	for _, names := range [][2]string{
		{"HTTP_PROXY", "http_proxy"},
		{"HTTPS_PROXY", "https_proxy"},
		{"ALL_PROXY", "all_proxy"},
	} {
		if firstEnvValue(parent, names[0], names[1]) != "" {
			return true
		}
	}
	return false
}

// xetHelperDirectEnv returns the complete environment for the helper under a
// provably direct policy: a private copy of parent with every proxy variable
// removed and the every-destination NO_PROXY marker. The parent slice is
// never mutated.
func xetHelperDirectEnv(parent []string) []string {
	env := stripXetProxyEnv(append([]string(nil), parent...))
	return append(env, "NO_PROXY="+xetHelperDirectNoProxy)
}

// stripXetProxyEnv removes every proxy variable, in any letter case, from an
// environment copy. The slice is filtered in place: it is already private.
func stripXetProxyEnv(env []string) []string {
	kept := env[:0]
	for _, entry := range env {
		name, _, _ := strings.Cut(entry, "=")
		if isXetProxyEnvName(name) {
			continue
		}
		kept = append(kept, entry)
	}
	return kept
}

// isXetProxyEnvName reports whether name is one of the variables the helper's
// proxy matcher reads. The comparison is case-insensitive because the
// lowercase spellings are separate entries on Unix and the same variable on
// Windows.
func isXetProxyEnvName(name string) bool {
	switch {
	case strings.EqualFold(name, "ALL_PROXY"),
		strings.EqualFold(name, "HTTP_PROXY"),
		strings.EqualFold(name, "HTTPS_PROXY"),
		strings.EqualFold(name, "NO_PROXY"):
		return true
	}
	return false
}

// envValue returns the value of the first exact name match, mirroring the
// os.Getenv lookups HFDesk's own client performs.
func envValue(env []string, name string) string {
	for _, entry := range env {
		if key, value, ok := strings.Cut(entry, "="); ok && key == name {
			return value
		}
	}
	return ""
}

// firstEnvValue returns the first non-empty value among names, like Go's
// httpproxy getEnvAny.
func firstEnvValue(env []string, names ...string) string {
	for _, name := range names {
		if value := envValue(env, name); value != "" {
			return value
		}
	}
	return ""
}
