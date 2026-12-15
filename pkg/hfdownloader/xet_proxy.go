// Copyright 2026
// SPDX-License-Identifier: Apache-2.0

package hfdownloader

// The proxy policy of the native Xet helper process.
//
// The helper is a separate program (the pinned hf-xet 1.8.2 data plane), so
// Settings.Proxy reaches it only through the environment of that child
// process: the pinned xet-core has no native proxy configuration API
// (upstream feature request: huggingface/xet-core#909). This file maps the
// explicit policy onto the variables the helper's HTTP stack actually reads
// (hyper-util's proxy matcher: ALL_PROXY, HTTP_PROXY, HTTPS_PROXY, NO_PROXY)
// and decides when the mapping cannot be faithful. It never mutates the
// process environment of HFDesk and never puts the proxy credentials into a
// diagnostic.

import "strings"

// The fixed limitation phrases. They name the limitation and never a value of
// the configuration: the proxy URL can carry credentials.
const (
	xetProxyLimitationScheme = "the helper's HTTP stack does not support the configured proxy scheme"
	xetProxyLimitationTLS    = "the helper cannot skip TLS certificate verification for the configured proxy"
	xetProxyLimitationCGI    = "the helper's HTTP stack ignores proxy variables when REQUEST_METHOD is set"
)

// xetHelperProxyEnv builds the complete environment for one helper process
// from a copy of the parent environment and the explicit proxy policy.
//
// It never calls os.Setenv: the policy lives only in the returned child
// environment, which the caller hands to the helper process and drops
// afterwards.
//
// The policy is mapped exactly like HFDesk's own HTTP client resolves it:
//
//   - with an explicit proxy URL, the URL (with Username/Password applied when
//     the URL carries no userinfo) becomes HTTP_PROXY and HTTPS_PROXY, and
//     NO_PROXY is the explicit NoProxy, or the ambient NO_PROXY/no_proxy when
//     NoProxy is empty and NoEnvProxy is false;
//   - without a proxy URL and with NoEnvProxy, every ambient proxy variable is
//     removed, so the helper cannot take a route HFDesk's own client would
//     not;
//   - without a proxy URL and without NoEnvProxy, the ambient variables are
//     kept unchanged, like http.ProxyFromEnvironment.
//
// The credentials travel only inside the child environment values. The second
// result is non-empty when the pinned helper cannot honor the policy: the
// caller must then keep the HTTP transport instead of letting the helper
// connect directly. A non-nil error is a proxy configuration failure whose
// message is already stripped of the URL and the credentials.
func xetHelperProxyEnv(proxy *ProxyConfig, parent []string) (env []string, limitation string, err error) {
	env = append([]string(nil), parent...)
	if proxy == nil {
		return env, "", nil
	}

	if proxy.URL == "" {
		if !proxy.NoEnvProxy {
			// HFDesk's own client uses http.ProxyFromEnvironment here: the
			// ambient variables decide, including their own precedence.
			return env, "", nil
		}
		// Explicit direct connection: no ambient proxy may reach the helper.
		return stripXetProxyEnv(env), "", nil
	}

	proxyURL, err := proxy.GetProxyURL()
	if err != nil {
		return nil, "", err
	}
	if !xetHelperProxySchemeSupported(proxyURL.Scheme) {
		return nil, xetProxyLimitationScheme, nil
	}
	if proxy.InsecureSkipVerify {
		return nil, xetProxyLimitationTLS, nil
	}
	// hyper-util ignores every proxy variable when REQUEST_METHOD marks a
	// CGI process, so the helper would silently connect directly. The helper
	// never serves CGI requests, but the variable is inherited context, and
	// an explicit policy must not be dropped without a warning.
	if hasEnv(parent, "REQUEST_METHOD") {
		return nil, xetProxyLimitationCGI, nil
	}

	env = stripXetProxyEnv(env)
	proxyValue := proxyURL.String()
	env = append(env, "HTTP_PROXY="+proxyValue, "HTTPS_PROXY="+proxyValue)
	noProxy := proxy.NoProxy
	if noProxy == "" && !proxy.NoEnvProxy {
		// Same fallback as HFDesk's own client: NO_PROXY first, then its
		// lowercase spelling.
		if noProxy = envValue(parent, "NO_PROXY"); noProxy == "" {
			noProxy = envValue(parent, "no_proxy")
		}
	}
	if noProxy != "" {
		env = append(env, "NO_PROXY="+noProxy)
	}
	return env, "", nil
}

// xetHelperProxySchemeSupported reports whether the pinned helper's HTTP
// stack can use a proxy of this scheme.
//
// The pinned build is hf-xet 1.8.2 over reqwest 0.13 and hyper-util's proxy
// matcher. xet-client 1.8.2 enables reqwest's socks feature, and reqwest 0.13
// implements SOCKS5 itself over hyper-util, so socks5 (local DNS) and socks5h
// (DNS through the proxy) are representable; http and https are the ordinary
// proxy schemes. Nothing else is: socks4 is not a scheme HFDesk's own client
// supports either.
func xetHelperProxySchemeSupported(scheme string) bool {
	switch strings.ToLower(scheme) {
	case "http", "https", "socks5", "socks5h":
		return true
	default:
		return false
	}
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

// hasEnv reports whether a variable is present, even with an empty value:
// hyper-util treats the presence of REQUEST_METHOD as the CGI marker.
func hasEnv(env []string, name string) bool {
	for _, entry := range env {
		if key, _, ok := strings.Cut(entry, "="); ok && strings.EqualFold(key, name) {
			return true
		}
	}
	return false
}
