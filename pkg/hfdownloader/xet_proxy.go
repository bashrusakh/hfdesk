// Copyright 2026
// SPDX-License-Identifier: Apache-2.0

package hfdownloader

// The proxy policy of the native Xet helper process.
//
// The helper is a separate program (the pinned hf-xet 1.8.2 data plane), so
// Settings.Proxy reaches it only through the environment of that child
// process: the pinned xet-core has no native proxy configuration API
// (upstream feature request: huggingface/xet-core#909). This file maps the
// policy onto the variables the helper's HTTP stack actually reads
// (hyper-util 0.1.22's proxy matcher: ALL_PROXY, HTTP_PROXY, HTTPS_PROXY,
// NO_PROXY, each with a lowercase spelling) and decides when the mapping
// cannot be faithful. It never mutates the process environment of HFDesk and
// never puts the proxy credentials into a diagnostic.
//
// # Ambient settings
//
// The helper does not read the ambient variables like HFDesk's own client:
//
//   - Go's http.ProxyFromEnvironment ignores ALL_PROXY entirely (it uses
//     HTTPS_PROXY for https and HTTP_PROXY for http), while hyper-util uses
//     ALL_PROXY as the fallback for both schemes.
//   - hyper-util also consults the OS proxy configuration on Windows and
//     macOS (the pinned xet-client enables reqwest's "system-proxy" feature),
//     which Go's client never does.
//
// Forwarding the ambient environment unchanged could therefore route the
// helper through a proxy HFDesk does not use. The ambient branch instead
// derives Go's effective policy (its scheme-specific proxy URLs and its
// NO_PROXY interpretation) and writes only that, removing every other
// spelling. When Go has no effective proxy (neither scheme-specific variable
// set), the helper is put in the direct mode described below: Go connects
// directly and never consults the OS proxy configuration, while hyper-util's
// matcher would fall back to it on Windows and macOS. With an env proxy, the
// OS configuration can still fill the scheme slot the environment leaves
// empty; that mixed policy cannot be expressed from the environment (NO_PROXY
// is global) and remains a documented limit.
//
// # Direct connections
//
// "Connect directly" - NoEnvProxy without a proxy URL, or an ambient
// environment without an effective proxy - is expressed by removing the proxy
// variables and setting a NO_PROXY list that matches every destination.
// Removing the proxy variables alone is not enough on Windows and macOS:
// hyper-util's matcher falls back to the OS configuration for every slot the
// environment leaves empty. The matcher consults its no-proxy list before it
// selects a proxy for a destination, so the direct mode sets NO_PROXY to a
// list that matches every possible destination: "*" for host names, and the
// 0.0.0.0/0 and ::/0 networks for IP literals ("*" alone only matches hosts
// the matcher parses as domain names, not as IP addresses). That guarantees a
// direct connection even with a system proxy configured, on every platform.
//
// # NO_PROXY
//
// The bypass lists of the three matchers are not identical, so the list is
// translated entry by entry and a list that cannot be reproduced faithfully
// becomes a limitation: the caller then keeps HFDesk's HTTP transport instead
// of letting the helper bypass a proxy HFDesk would use. Go's matcher (used by
// HFDesk's ambient client) treats a leading-dot entry as a subdomain match
// only, while hyper-util also matches the apex; Go also allows a port on an
// entry, and applies IDNA to non-ASCII entries, neither of which hyper-util
// can express. HFDesk's own explicit-proxy matcher shares the leading-dot
// subdomain-only rule, but compares bare IPv6 entries textually where
// hyper-util parses them, so those are not forwarded either.
//
// The unconditional loopback bypass of Go's ambient matcher is the one rule
// with no exact spelling in hyper-util at all: Go bypasses the literal host
// "localhost" (case-sensitively) and loopback addresses, while hyper-util's
// "localhost" domain entry also matches every subdomain and case spelling.
// The environment alone cannot decide that case, so the CAS destination of a
// transfer is checked against both matchers (xetHelperCASRouteDiverges) and a
// destination whose bypass decision would differ keeps that file on HFDesk's
// HTTP transport.
//
// The credentials travel only inside the child environment values.

import (
	"net"
	"net/netip"
	"net/url"
	"strings"
)

// The fixed limitation phrases. They name the limitation and never a value of
// the configuration: the proxy URL can carry credentials.
const (
	xetProxyLimitationScheme  = "the helper's HTTP stack does not support the configured proxy scheme"
	xetProxyLimitationTLS     = "the helper cannot skip TLS certificate verification for the configured proxy"
	xetProxyLimitationCGI     = "the helper's HTTP stack ignores proxy variables when REQUEST_METHOD is set"
	xetProxyLimitationNoProxy = "the helper's no-proxy matcher cannot represent the configured bypass list"
)

const (
	// xetHelperDirectNoProxy matches every destination a helper can dial: any
	// domain host through "*", any IPv4 address through 0.0.0.0/0 and any IPv6
	// address through ::/0. It is what makes a direct connection exact on
	// platforms whose matcher also reads the OS proxy configuration.
	xetHelperDirectNoProxy = "*,0.0.0.0/0,::/0"

	// xetHelperLoopbackNoProxy mirrors the unconditional loopback bypass of
	// Go's http.ProxyFromEnvironment, which hyper-util does not have: Go never
	// proxies a host literally named "localhost" or a loopback address.
	// 127.0.0.0/8 and ::1/128 are Go's loopback ranges and
	// ::ffff:7f00:0/104 is the IPv4-mapped form net.IP.IsLoopback also
	// accepts. "localhost" is a domain entry, so the helper also bypasses its
	// subdomains (and every case spelling) where Go would proxy; that is the
	// one divergence the list cannot exclude, so it is checked per CAS
	// destination instead (xetHelperCASRouteDiverges).
	xetHelperLoopbackNoProxy = "localhost,127.0.0.0/8,::1/128,::ffff:7f00:0/104"

	// xetHelperNoBypassNoProxy is a non-empty NO_PROXY value that matches no
	// host: a URL host never contains "/". It is set when an explicit proxy is
	// configured and the policy has no bypass entry. Removing NO_PROXY would
	// let hyper-util adopt the OS ProxyOverride as its bypass list on Windows,
	// which would route around the explicit proxy for hosts HFDesk proxies; a
	// non-empty list keeps the OS configuration out of the matcher.
	xetHelperNoBypassNoProxy = "/"
)

// xetHelperProxyPolicy is the helper environment of one run plus the
// per-destination check that the environment alone cannot carry.
type xetHelperProxyPolicy struct {
	// env is the complete environment of the helper process.
	env []string
	// routeDiverges reports whether the helper's proxy matcher and HFDesk's
	// own would make a different bypass decision for the destination of a CAS
	// endpoint URL. It is nil when the two agree for every destination.
	routeDiverges func(casURL string) bool
}

// xetHelperProxyEnv builds the complete environment for one helper process
// from a copy of the parent environment and the explicit proxy policy.
//
// It never calls os.Setenv: the policy lives only in the returned child
// environment, which the caller hands to the helper process and drops
// afterwards.
//
// The policy is mapped exactly like HFDesk's own HTTP client resolves it:
//
//   - a nil ProxyConfig, or one without a URL and without NoEnvProxy, keeps
//     the ambient policy: the environment is translated into what Go's
//     http.ProxyFromEnvironment derives from it (see
//     xetHelperAmbientProxyPolicy);
//   - without a proxy URL and with NoEnvProxy, the helper is forced to connect
//     directly: every ambient proxy variable is removed and NO_PROXY is set to
//     a list that matches every destination, so an OS-configured proxy cannot
//     be used either;
//   - with an explicit proxy URL, the URL (with Username/Password applied when
//     the URL carries no userinfo) becomes HTTP_PROXY and HTTPS_PROXY, a
//     socks5:// URL is mapped to socks5h:// (HFDesk resolves both through the
//     proxy, reqwest resolves locally for socks5:// only), and NO_PROXY is the
//     explicit NoProxy, or the ambient NO_PROXY/no_proxy when NoProxy is empty
//     and NoEnvProxy is false; without a bypass list NO_PROXY is set to a value
//     that matches no host, so the OS bypass list stays out of the matcher.
//
// The second result is non-empty when the pinned helper cannot honor the
// policy: the caller must then keep the HTTP transport instead of letting the
// helper take a different route. A non-nil error is a proxy configuration
// failure whose message is already stripped of the URL and the credentials.
func xetHelperProxyEnv(proxy *ProxyConfig, parent []string) ([]string, string, error) {
	policy, limitation, err := xetHelperProxyPolicyFor(proxy, parent)
	return policy.env, limitation, err
}

// xetHelperProxyPolicyFor is the single implementation behind
// xetHelperProxyEnv: it maps the policy onto the helper environment and, where
// the environment cannot express a rule exactly, onto a destination check the
// transfer applies before the helper starts.
func xetHelperProxyPolicyFor(proxy *ProxyConfig, parent []string) (xetHelperProxyPolicy, string, error) {
	if proxy == nil || (proxy.URL == "" && !proxy.NoEnvProxy) {
		return xetHelperAmbientProxyPolicy(parent)
	}
	if proxy.URL == "" {
		// Explicit direct connection: no ambient proxy, and no OS proxy
		// either (the no-proxy list matches every destination).
		env := stripXetProxyEnv(append([]string(nil), parent...))
		return xetHelperProxyPolicy{env: append(env, "NO_PROXY="+xetHelperDirectNoProxy)}, "", nil
	}

	proxyURL, err := proxy.GetProxyURL()
	if err != nil {
		return xetHelperProxyPolicy{}, "", err
	}
	scheme := strings.ToLower(proxyURL.Scheme)
	if !xetHelperProxySchemeSupported(scheme) {
		return xetHelperProxyPolicy{}, xetProxyLimitationScheme, nil
	}
	if proxy.InsecureSkipVerify {
		return xetHelperProxyPolicy{}, xetProxyLimitationTLS, nil
	}
	// hyper-util ignores every proxy variable when REQUEST_METHOD marks a
	// CGI process, so the helper would silently connect directly. The helper
	// never serves CGI requests, but the variable is inherited context, and
	// an explicit policy must not be dropped without a warning.
	if hasEnv(parent, "REQUEST_METHOD") {
		return xetHelperProxyPolicy{}, xetProxyLimitationCGI, nil
	}
	if scheme == "socks5" {
		// HFDesk's SOCKS5 dialer always sends the destination host name to the
		// proxy (remote resolution), for socks5:// as well as socks5h://;
		// reqwest 0.13.5 resolves locally for socks5:// and through the proxy
		// for socks5h://. The mapped URL keeps the helper on HFDesk's route.
		proxyURL.Scheme = "socks5h"
	}

	env := stripXetProxyEnv(append([]string(nil), parent...))
	proxyValue := proxyURL.String()
	env = append(env, "HTTP_PROXY="+proxyValue, "HTTPS_PROXY="+proxyValue)
	noProxy := proxy.NoProxy
	if noProxy == "" && !proxy.NoEnvProxy {
		// Same fallback as HFDesk's own client: NO_PROXY first, then its
		// lowercase spelling.
		noProxy = firstEnvValue(parent, "NO_PROXY", "no_proxy")
	}
	translated, ok := translateXetNoProxy(noProxy, xetNoProxyHFDesk)
	if !ok {
		return xetHelperProxyPolicy{}, xetProxyLimitationNoProxy, nil
	}
	if translated == "" {
		translated = xetHelperNoBypassNoProxy
	}
	env = append(env, "NO_PROXY="+translated)
	return xetHelperProxyPolicy{env: env}, "", nil
}

// xetHelperAmbientProxyPolicy translates the ambient proxy environment into
// the policy Go's http.ProxyFromEnvironment derives from it, which is the
// policy HFDesk's own client follows when no explicit ProxyConfig is given.
//
// Only the canonical uppercase HTTP_PROXY and HTTPS_PROXY survive (Go ignores
// ALL_PROXY, hyper-util would not). When Go has no effective proxy, every proxy
// variable is removed and NO_PROXY is set to a list that matches every
// destination: Go connects directly and never consults the OS proxy
// configuration, while hyper-util's matcher would fall back to it on Windows
// and macOS for every empty slot. With a proxy, NO_PROXY is the translated
// ambient list plus Go's unconditional loopback bypass, and routeDiverges
// covers the loopback case the helper's matcher cannot spell exactly.
func xetHelperAmbientProxyPolicy(parent []string) (xetHelperProxyPolicy, string, error) {
	httpProxy, httpOK := xetAmbientProxyValue(firstEnvValue(parent, "HTTP_PROXY", "http_proxy"))
	httpsProxy, httpsOK := xetAmbientProxyValue(firstEnvValue(parent, "HTTPS_PROXY", "https_proxy"))
	if !httpOK || !httpsOK {
		return xetHelperProxyPolicy{}, xetProxyLimitationScheme, nil
	}
	// Go's client still uses HTTPS_PROXY in a CGI process (and refuses
	// HTTP_PROXY); hyper-util ignores everything there. Any effective proxy is
	// therefore unrepresentable.
	if hasEnv(parent, "REQUEST_METHOD") && (httpProxy != "" || httpsProxy != "") {
		return xetHelperProxyPolicy{}, xetProxyLimitationCGI, nil
	}

	env := stripXetProxyEnv(append([]string(nil), parent...))
	if httpProxy != "" {
		env = append(env, "HTTP_PROXY="+httpProxy)
	}
	if httpsProxy != "" {
		env = append(env, "HTTPS_PROXY="+httpsProxy)
	}
	if httpProxy == "" && httpsProxy == "" {
		// Go has no effective proxy: it connects directly, whatever the OS
		// configuration says. The direct marker keeps hyper-util's system
		// proxy fallback out of the matcher.
		return xetHelperProxyPolicy{env: append(env, "NO_PROXY="+xetHelperDirectNoProxy)}, "", nil
	}
	goNoProxy := firstEnvValue(parent, "NO_PROXY", "no_proxy")
	translated, ok := translateXetNoProxy(goNoProxy, xetNoProxyGo)
	if !ok {
		return xetHelperProxyPolicy{}, xetProxyLimitationNoProxy, nil
	}
	helperNoProxy := joinXetNoProxy(translated, xetHelperLoopbackNoProxy)
	env = append(env, "NO_PROXY="+helperNoProxy)
	// The direct expansion matches every destination in both matchers, so a
	// wildcard list can never diverge.
	if translated == xetHelperDirectNoProxy {
		return xetHelperProxyPolicy{env: env}, "", nil
	}
	return xetHelperProxyPolicy{
		env: env,
		routeDiverges: func(casURL string) bool {
			u, err := url.Parse(casURL)
			if err != nil {
				return false
			}
			// Go consults its bypass list only when a proxy applies to the
			// destination's scheme; without one the route is direct whatever
			// the lists say (the OS proxy of the empty slot is the documented
			// mixed-scheme limit).
			if (u.Scheme == "https" && httpsProxy == "") || (u.Scheme == "http" && httpProxy == "") {
				return false
			}
			return xetHelperCASRouteDiverges(u, goNoProxy, helperNoProxy)
		},
	}, "", nil
}

// xetAmbientProxyValue normalizes one ambient proxy value the way Go's
// httpproxy parses it and reports whether the helper can honor the result.
//
// Go accepts a value with a scheme and a host as is, retries a bare
// "host[:port]" as http://, and ignores a value that parses neither way. The
// helper's matcher understands http, https, socks5 and socks5h (socks5 is
// mapped to socks5h because Go resolves through the proxy for both), so any
// other effective scheme is a limitation rather than a silent direct
// connection. A value Go keeps but that names no host is a limitation too:
// Go's transport would fail every request through it, while the helper would
// silently connect directly.
func xetAmbientProxyValue(raw string) (string, bool) {
	if raw == "" {
		return "", true
	}
	u, err := url.Parse(raw)
	if err != nil || u.Scheme == "" || u.Host == "" {
		fallback, fallbackErr := url.Parse("http://" + raw)
		switch {
		case fallbackErr == nil:
			u = fallback
		case err != nil:
			// Go ignores a value that cannot be parsed either way.
			return "", true
		default:
			// Go keeps the scheme-less value it parsed; the helper would
			// ignore it.
			return "", false
		}
	}
	if u.Hostname() == "" || strings.HasSuffix(u.Host, ":") {
		return "", false
	}
	switch strings.ToLower(u.Scheme) {
	case "http", "https":
		return u.String(), true
	case "socks5":
		u.Scheme = "socks5h"
		return u.String(), true
	case "socks5h":
		return u.String(), true
	default:
		return "", false
	}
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

// xetNoProxySemantics selects whose bypass matching the helper's NO_PROXY list
// must reproduce.
type xetNoProxySemantics int

const (
	// xetNoProxyGo is net/http's http.ProxyFromEnvironment matching, used for
	// the ambient environment.
	xetNoProxyGo xetNoProxySemantics = iota
	// xetNoProxyHFDesk is shouldBypassProxy, HFDesk's own matching for an
	// explicit proxy configuration.
	xetNoProxyHFDesk
)

// translateXetNoProxy rewrites a NO_PROXY list into entries with the same
// meaning under hyper-util's matcher, or reports false when an entry cannot be
// reproduced.
func translateXetNoProxy(list string, semantics xetNoProxySemantics) (string, bool) {
	var translated []string
	for _, entry := range strings.Split(list, ",") {
		entry = strings.TrimSpace(entry)
		if entry == "" {
			continue
		}
		if strings.ToLower(entry) == "*" {
			// Both matchers bypass every host for "*", and both stop
			// evaluating the list there. The helper's "*" only matches
			// domain hosts, so the IP networks are added.
			return xetHelperDirectNoProxy, true
		}
		var entries []string
		var ok bool
		if semantics == xetNoProxyGo {
			entries, ok = translateXetNoProxyEntryGo(entry)
		} else {
			entries, ok = translateXetNoProxyEntryHFDesk(entry)
		}
		if !ok {
			return "", false
		}
		translated = append(translated, entries...)
	}
	return joinXetNoProxy(translated...), true
}

// translateXetNoProxyEntryGo reproduces one entry of Go's httpproxy matching.
func translateXetNoProxyEntryGo(entry string) ([]string, bool) {
	p := strings.ToLower(entry)
	if _, _, err := net.ParseCIDR(p); err == nil {
		return []string{p}, true
	}
	phost, pport, err := net.SplitHostPort(p)
	if err == nil {
		if phost == "" {
			// Go ignores a malformed entry without a host part.
			return nil, true
		}
		phost = strings.TrimSuffix(strings.TrimPrefix(phost, "["), "]")
	} else {
		phost = p
	}
	if ip := net.ParseIP(phost); ip != nil {
		if pport != "" {
			// Go scopes this entry to one destination port; hyper-util has no
			// port matching.
			return nil, false
		}
		// Go compares parsed addresses, like hyper-util: the canonical
		// spelling carries the same meaning ("[::1]:" is ::1 with no port
		// constraint).
		return []string{ip.String()}, true
	}
	if phost == "" {
		return nil, true
	}
	if strings.HasPrefix(phost, "*.") {
		// Go treats "*.example.com" like ".example.com".
		phost = phost[1:]
	}
	if strings.HasPrefix(phost, ".") {
		// Go matches subdomains only; hyper-util also matches the apex.
		return nil, false
	}
	if pport != "" {
		return nil, false
	}
	if !isASCIIHost(phost) {
		// Go converts the entry (and the destination) with IDNA before
		// matching; hyper-util compares the raw strings.
		return nil, false
	}
	// Without a leading dot Go matches the apex and every subdomain, exactly
	// like hyper-util's domain matching.
	return []string{phost}, true
}

// translateXetNoProxyEntryHFDesk reproduces one entry of shouldBypassProxy.
func translateXetNoProxyEntryHFDesk(entry string) ([]string, bool) {
	p := strings.ToLower(entry)
	if p == "*" {
		// HFDesk's "*" bypasses every host, IP literals included; hyper-util
		// needs the networks for the addresses.
		return []string{"*", "0.0.0.0/0", "::/0"}, true
	}
	if strings.HasPrefix(p, ".") {
		// HFDesk matches subdomains only; hyper-util also matches the apex.
		return nil, false
	}
	if ip := net.ParseIP(p); ip != nil && strings.Contains(p, ":") {
		// HFDesk compares the destination host textually and hyper-util parses
		// it, so a non-canonical IPv6 spelling of the destination could bypass
		// the proxy in the helper but not in HFDesk.
		return nil, false
	}
	// A plain domain, a bare IPv4 address, a CIDR entry and an entry that
	// never matches in either matcher are reproduced as written.
	return []string{p}, true
}

// joinXetNoProxy joins the non-empty parts of a NO_PROXY list.
func joinXetNoProxy(parts ...string) string {
	kept := parts[:0]
	for _, part := range parts {
		if part != "" {
			kept = append(kept, part)
		}
	}
	return strings.Join(kept, ",")
}

// xetHelperCASRouteDiverges reports whether the helper's proxy matcher and
// Go's would make a different bypass decision for the destination of u.
//
// The helper dials the CAS endpoint of a transfer, so that endpoint is the
// destination whose route must agree with HFDesk's own policy. Both matchers
// are modeled from the pinned sources: xetGoBypassesURL after Go's httpproxy
// (the vendored golang.org/x/net/http/httpproxy of the pinned toolchain), and
// xetHelperNoProxyBypasses after hyper-util 0.1.22's NoProxy::contains. A
// non-network endpoint (local://) has no destination to compare.
//
// A non-ASCII destination host is reported as divergent: Go converts it with
// IDNA before matching while hyper-util compares the raw bytes, so the two
// decisions cannot be proven equal (the conversion would also need a module
// outside this package). Keeping the file on HTTP is the safe bound.
func xetHelperCASRouteDiverges(u *url.URL, goNoProxy, helperNoProxy string) bool {
	if u == nil || u.Hostname() == "" || (u.Scheme != "http" && u.Scheme != "https") {
		return false
	}
	if !isASCIIHost(u.Hostname()) {
		return true
	}
	return xetGoBypassesURL(u, goNoProxy) != xetHelperNoProxyBypasses(u.Hostname(), helperNoProxy)
}

// xetGoBypassesURL mirrors useProxy of Go's httpproxy for one destination URL:
// the unconditional "localhost"/loopback bypass followed by the NO_PROXY
// matchers. It models the bypass decision only, not whether a proxy applies to
// the scheme (Go consults useProxy only when one does). The host and the
// entries are ASCII: Go's IDNA conversion of anything else is not modeled here
// (xetHelperCASRouteDiverges refuses such a destination).
func xetGoBypassesURL(u *url.URL, noProxy string) bool {
	host := u.Hostname()
	if host == "localhost" {
		return true
	}
	var ip net.IP
	if addr, err := netip.ParseAddr(host); err == nil {
		ip = net.IP(addr.AsSlice())
		if ip.IsLoopback() {
			return true
		}
	}
	host = strings.ToLower(strings.TrimSpace(host))
	port := u.Port()
	if port == "" {
		port = xetDefaultProxyPort(u.Scheme)
	}
	for _, entry := range strings.Split(noProxy, ",") {
		entry = strings.ToLower(strings.TrimSpace(entry))
		if entry == "" {
			continue
		}
		if entry == "*" {
			return true
		}
		if _, network, err := net.ParseCIDR(entry); err == nil {
			if ip != nil && network.Contains(ip) {
				return true
			}
			continue
		}
		entryHost, entryPort, err := net.SplitHostPort(entry)
		if err == nil {
			if entryHost == "" {
				continue
			}
			if entryHost[0] == '[' && entryHost[len(entryHost)-1] == ']' {
				entryHost = entryHost[1 : len(entryHost)-1]
			}
		} else {
			entryHost = entry
		}
		if entryIP := net.ParseIP(entryHost); entryIP != nil {
			if ip != nil && entryIP.Equal(ip) && (entryPort == "" || entryPort == port) {
				return true
			}
			continue
		}
		if entryHost == "" {
			continue
		}
		if strings.HasPrefix(entryHost, "*.") {
			entryHost = entryHost[1:]
		}
		matchHost := false
		if entryHost[0] != '.' {
			matchHost = true
			entryHost = "." + entryHost
		}
		if ip != nil {
			// A domain entry never matches an IP-literal destination.
			continue
		}
		if (strings.HasSuffix(host, entryHost) || (matchHost && host == entryHost[1:])) &&
			(entryPort == "" || entryPort == port) {
			return true
		}
	}
	return false
}

// xetDefaultProxyPort is the port Go's canonicalAddr assumes for a destination
// URL without one.
func xetDefaultProxyPort(scheme string) string {
	switch scheme {
	case "http":
		return "80"
	case "https":
		return "443"
	case "socks5":
		return "1080"
	}
	return ""
}

// xetHelperNoProxyBypasses mirrors NoProxy::contains of hyper-util 0.1.22:
// entries parse as an IP network, an IP address or a domain, and a host that
// parses as an IP address is matched only against the IP entries while a
// domain host is matched only against the domain entries. host is the URI host
// (IPv6 may carry brackets); a port is not part of it, like the real matcher.
func xetHelperNoProxyBypasses(host, noProxy string) bool {
	if trimmed, ok := strings.CutPrefix(host, "["); ok {
		if inner, ok := strings.CutSuffix(trimmed, "]"); ok {
			host = inner
		}
	}
	if ip, ok := xetParseRustIP(host); ok {
		for _, entry := range strings.Split(noProxy, ",") {
			entry = strings.TrimSpace(entry)
			if entry == "" {
				continue
			}
			if network, err := netip.ParsePrefix(entry); err == nil {
				if xetIPNetContains(network, ip) {
					return true
				}
				continue
			}
			if entryIP, ok := xetParseRustIP(entry); ok && entryIP == ip {
				return true
			}
		}
		return false
	}
	for _, entry := range strings.Split(noProxy, ",") {
		entry = strings.TrimSpace(entry)
		if entry == "" {
			continue
		}
		if _, err := netip.ParsePrefix(entry); err == nil {
			continue
		}
		if _, ok := xetParseRustIP(entry); ok {
			continue
		}
		if xetHelperDomainMatches(entry, host) {
			return true
		}
	}
	return false
}

// xetParseRustIP parses an address like Rust's IpAddr::from_str: no zone.
func xetParseRustIP(s string) (netip.Addr, bool) {
	if strings.Contains(s, "%") {
		return netip.Addr{}, false
	}
	addr, err := netip.ParseAddr(s)
	return addr, err == nil
}

// xetIPNetContains mirrors ipnet's IpNet::contains(IpAddr): a network matches
// only addresses of the same family, and an IPv4-mapped IPv6 address is IPv6.
func xetIPNetContains(network netip.Prefix, addr netip.Addr) bool {
	if network.Addr().Is4() != addr.Is4() {
		return false
	}
	return network.Contains(addr)
}

// xetHelperDomainMatches mirrors DomainMatcher::contains: an entry matches the
// host itself and every subdomain, case-insensitively (ASCII only, like Rust's
// eq_ignore_ascii_case), with or without a leading dot; "*" matches every
// domain host.
func xetHelperDomainMatches(entry, host string) bool {
	if xetASCIIEqualFold(entry, host) {
		return true
	}
	if trimmed, ok := strings.CutPrefix(entry, "."); ok && xetASCIIEqualFold(trimmed, host) {
		return true
	}
	if len(host) >= len(entry) && xetASCIIEqualFold(host[len(host)-len(entry):], entry) {
		if strings.HasPrefix(entry, ".") {
			return true
		}
		if len(host) > len(entry) && host[len(host)-len(entry)-1] == '.' {
			return true
		}
		return false
	}
	return entry == "*"
}

// xetASCIIEqualFold is Rust's eq_ignore_ascii_case over strings: only ASCII
// letters fold, every other byte compares exactly.
func xetASCIIEqualFold(a, b string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := 0; i < len(a); i++ {
		ca, cb := a[i], b[i]
		if 'A' <= ca && ca <= 'Z' {
			ca += 'a' - 'A'
		}
		if 'A' <= cb && cb <= 'Z' {
			cb += 'a' - 'A'
		}
		if ca != cb {
			return false
		}
	}
	return true
}

// isASCIIHost reports whether every byte of host is ASCII. Entries that are
// not are subject to Go's IDNA conversion, which the helper does not perform.
func isASCIIHost(host string) bool {
	for i := 0; i < len(host); i++ {
		if host[i] >= 0x80 {
			return false
		}
	}
	return true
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
