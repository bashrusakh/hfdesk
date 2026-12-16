// Copyright 2026
// SPDX-License-Identifier: Apache-2.0

package hfdownloader

// Proxy policy of the native Xet helper process. The helper honors proxies
// only through its environment (the pinned xet-core has no proxy API), so
// these tests pin the mapping, the precedence and the capability misses. No
// network is involved: the policy layer is a pure environment transformation,
// and the installed-helper cases use the re-exec fake helper.

import (
	"context"
	"errors"
	"net/url"
	"os"
	"slices"
	"strings"
	"testing"
	"testing/fstest"
	"time"
)

// hasExactEnv reports whether the environment contains this exact variable
// name. Unlike hasEnv it does not fold case, so it can tell the ambient
// lowercase spelling from the uppercase entry the policy sets.
func hasExactEnv(env []string, name string) bool {
	for _, entry := range env {
		if key, _, ok := strings.Cut(entry, "="); ok && key == name {
			return true
		}
	}
	return false
}

// xetProxyParent is a parent environment with every ambient proxy spelling
// plus an unrelated variable that must always survive.
func xetProxyParent() []string {
	return []string{
		"PATH=/usr/bin",
		"KEEP=1",
		"HTTP_PROXY=http://ambient-http.example:1111",
		"http_proxy=http://ambient-http-lower.example:1111",
		"HTTPS_PROXY=http://ambient-https.example:2222",
		"ALL_PROXY=http://ambient-all.example:3333",
		"NO_PROXY=ambient-bypass.example",
		"no_proxy=ambient-bypass-lower.example",
	}
}

// The ambient environment is translated into the policy Go's own client
// derives from it: only the canonical uppercase HTTP(S)_PROXY survive (Go
// ignores ALL_PROXY), and NO_PROXY carries the translated list plus Go's
// unconditional loopback bypass.
func TestXetHelperProxyEnvAmbientPolicy(t *testing.T) {
	parent := xetProxyParent()
	env, limitation, err := xetHelperProxyEnv(nil, parent)
	if err != nil || limitation != "" {
		t.Fatalf("xetHelperProxyEnv(nil) = %q, %v; want no limitation and no error", limitation, err)
	}
	want := map[string]string{
		"HTTP_PROXY":  "http://ambient-http.example:1111",
		"HTTPS_PROXY": "http://ambient-https.example:2222",
		"NO_PROXY":    "ambient-bypass.example," + xetHelperLoopbackNoProxy,
	}
	for name, value := range want {
		if got := envValue(env, name); got != value {
			t.Errorf("%s = %q, want %q", name, got, value)
		}
	}
	for _, name := range []string{"ALL_PROXY", "all_proxy", "http_proxy", "https_proxy", "no_proxy"} {
		if hasExactEnv(env, name) {
			t.Errorf("the ambient %s survived; only Go's effective policy may reach the helper", name)
		}
	}
	if got := envValue(env, "KEEP"); got != "1" {
		t.Errorf("KEEP = %q, want the unrelated variable preserved", got)
	}
	if got := envValue(env, "PATH"); got != "/usr/bin" {
		t.Errorf("PATH = %q, want the unrelated variable preserved", got)
	}
}

// An ambient environment without an effective proxy is the direct mode: Go
// connects directly and never consults the OS proxy configuration, so every
// proxy variable (ALL_PROXY, which Go ignores, included) is removed and
// NO_PROXY is set to a list that matches every destination - otherwise
// hyper-util would fall back to the OS proxy on macOS and Windows.
func TestXetHelperProxyEnvAmbientNoEffectiveProxyIsDirect(t *testing.T) {
	cases := map[string][]string{
		"ALL_PROXY alone routes nothing in Go": {"ALL_PROXY=socks5://ambient-all.example:1080"},
		"lowercase all_proxy alone":            {"all_proxy=socks5://ambient-all.example:1080"},
		"NO_PROXY without a proxy":             {"NO_PROXY=ambient.example", "no_proxy=lower.example"},
	}
	for name, extra := range cases {
		t.Run(name, func(t *testing.T) {
			parent := append([]string{"PATH=/usr/bin"}, extra...)
			env, limitation, err := xetHelperProxyEnv(nil, parent)
			if err != nil || limitation != "" {
				t.Fatalf("limitation = %q, err = %v; want a representable policy", limitation, err)
			}
			for _, name := range []string{"ALL_PROXY", "all_proxy", "HTTP_PROXY", "HTTPS_PROXY", "http_proxy", "no_proxy"} {
				if hasExactEnv(env, name) {
					t.Errorf("%s reached the helper, want %q", name, envValue(env, name))
				}
			}
			if got := envValue(env, "NO_PROXY"); got != xetHelperDirectNoProxy {
				t.Errorf("NO_PROXY = %q, want the every-destination list %q", got, xetHelperDirectNoProxy)
			}
			if got := envValue(env, "PATH"); got != "/usr/bin" {
				t.Errorf("PATH = %q, want the unrelated variable preserved", got)
			}
		})
	}
}

// A scheme-specific proxy overrides ALL_PROXY in both clients: the explicit
// HTTPS_PROXY is kept (canonicalized) and ALL_PROXY is not forwarded. The
// loopback bypass is still added, since a proxy is in effect.
func TestXetHelperProxyEnvAmbientSchemeProxyWins(t *testing.T) {
	parent := []string{
		"https_proxy=http://ambient-https.example:2222",
		"ALL_PROXY=http://ambient-all.example:3333",
	}
	env, limitation, err := xetHelperProxyEnv(nil, parent)
	if err != nil || limitation != "" {
		t.Fatalf("limitation = %q, err = %v; want a representable policy", limitation, err)
	}
	if got := envValue(env, "HTTPS_PROXY"); got != "http://ambient-https.example:2222" {
		t.Errorf("HTTPS_PROXY = %q, want the lowercase ambient value canonicalized", got)
	}
	if hasEnv(env, "ALL_PROXY") || hasEnv(env, "HTTP_PROXY") {
		t.Errorf("ALL_PROXY or HTTP_PROXY reached the helper: %q", env)
	}
	if got := envValue(env, "NO_PROXY"); got != xetHelperLoopbackNoProxy {
		t.Errorf("NO_PROXY = %q, want the loopback bypass %q", got, xetHelperLoopbackNoProxy)
	}
}

// Go's NO_PROXY treats a leading-dot entry as a subdomain match, hyper-util
// also matches the apex, so the ambient policy cannot be forwarded.
func TestXetHelperProxyEnvAmbientNoProxyMismatch(t *testing.T) {
	for _, noProxy := range []string{".internal.example", "*.internal.example", "example.com:8080"} {
		parent := []string{"HTTPS_PROXY=http://ambient-https.example:2222", "NO_PROXY=" + noProxy}
		env, limitation, err := xetHelperProxyEnv(nil, parent)
		if err != nil {
			t.Fatalf("%s: unexpected error: %v", noProxy, err)
		}
		if env != nil || limitation != xetProxyLimitationNoProxy {
			t.Errorf("%s: env = %q limitation = %q; want the no-proxy capability miss", noProxy, env, limitation)
		}
	}
}

// A wildcard bypass matches every host in Go, IP literals included; the helper's
// "*" only matches domain hosts, so the translation adds the networks.
func TestXetHelperProxyEnvAmbientNoProxyWildcard(t *testing.T) {
	parent := []string{"HTTPS_PROXY=http://ambient-https.example:2222", "NO_PROXY=*"}
	env, limitation, err := xetHelperProxyEnv(nil, parent)
	if err != nil || limitation != "" {
		t.Fatalf("limitation = %q, err = %v; want a representable policy", limitation, err)
	}
	want := xetHelperDirectNoProxy + "," + xetHelperLoopbackNoProxy
	if got := envValue(env, "NO_PROXY"); got != want {
		t.Errorf("NO_PROXY = %q, want %q", got, want)
	}
}

// Go bypasses the literal host "localhost" (case-sensitively) and loopback
// addresses, while hyper-util's "localhost" domain entry matches subdomains and
// any case. The environment cannot express that difference, so the policy
// carries a per-destination check instead: it reports exactly the destinations
// whose bypass decision differs.
func TestXetHelperProxyPolicyCASRoute(t *testing.T) {
	proxy := []string{"HTTPS_PROXY=http://proxy.example:3128"}
	withNoProxy := func(noProxy string) []string {
		return []string{"HTTPS_PROXY=http://proxy.example:3128", "NO_PROXY=" + noProxy}
	}
	cases := []struct {
		name   string
		parent []string
		casURL string
		want   bool
	}{
		{"exact localhost agrees", proxy, "https://localhost:8443/cas", false},
		{"loopback address agrees", proxy, "https://127.0.0.1:8443/cas", false},
		{"loopback network agrees", proxy, "https://127.9.9.9:8443/cas", false},
		{"ipv6 loopback agrees", proxy, "https://[::1]:8443/cas", false},
		{"mapped loopback agrees", proxy, "https://[::ffff:127.0.0.1]:8443/cas", false},
		{"localhost subdomain diverges", proxy, "https://cas.localhost:8443/cas", true},
		{"localhost case variant diverges", proxy, "https://LOCALHOST:8443/cas", true},
		{"localhost subdomain case variant diverges", proxy, "https://CAS.LocalHost/cas", true},
		{"listed subdomain agrees", withNoProxy("cas.localhost"), "https://cas.localhost:8443/cas", false},
		{"listed localhost agrees", withNoProxy("localhost"), "https://cas.localhost:8443/cas", false},
		{"ordinary host agrees", proxy, "https://cas.example.com/cas", false},
		{"listed ordinary host agrees", withNoProxy("example.com"), "https://cas.example.com/cas", false},
		// Go folds a mapped address into a v4 network, ipnet does not.
		{"mapped address against a v4 network diverges", withNoProxy("10.0.0.0/8"), "https://[::ffff:10.1.2.3]:8443/cas", true},
		// Without a proxy for the destination's scheme Go is direct whatever
		// the bypass list says, so there is no route to compare.
		{"scheme without a proxy has no route to compare", proxy, "http://cas.localhost:8443/cas", false},
		{"local endpoint has no destination", proxy, "local:///var/cache/cas", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			policy, limitation, err := xetHelperProxyPolicyFor(nil, tc.parent)
			if err != nil || limitation != "" {
				t.Fatalf("limitation = %q, err = %v; want a representable policy", limitation, err)
			}
			if policy.routeDiverges == nil {
				t.Fatal("the policy carries no destination check")
			}
			if got := policy.routeDiverges(tc.casURL); got != tc.want {
				t.Errorf("routeDiverges(%q) = %v, want %v", tc.casURL, got, tc.want)
			}
		})
	}
	// A direct policy matches every destination in both matchers, so it needs
	// no check at all.
	for _, parent := range [][]string{
		{"ALL_PROXY=http://ambient-all.example:3333"},
		{"PATH=/usr/bin"},
	} {
		policy, limitation, err := xetHelperProxyPolicyFor(nil, parent)
		if err != nil || limitation != "" {
			t.Fatalf("parent %q: limitation = %q, err = %v; want a direct policy", parent, limitation, err)
		}
		if policy.routeDiverges != nil {
			t.Errorf("parent %q: the direct policy carries a destination check", parent)
		}
	}
}

// The two matcher models are pinned to their sources - Go's httpproxy and
// hyper-util 0.1.22's NoProxy::contains - including the cases where they
// disagree. urlHost is the destination host as a URL spells it (IPv6 in
// brackets).
func TestXetProxyMatcherModels(t *testing.T) {
	cases := []struct {
		name         string
		urlHost      string
		noProxy      string
		goBypass     bool
		helperBypass bool
	}{
		// Go bypasses exact "localhost" unconditionally; the helper only does
		// through the entry the policy appends.
		{"exact localhost without a bypass list", "localhost", "", true, false},
		{"exact localhost with the loopback entry", "localhost", "localhost", true, true},
		{"a localhost entry matches any case in both", "LOCALHOST", "localhost", true, true},
		{"a localhost entry matches subdomains in both", "cas.localhost", "localhost", true, true},
		{"loopback address with the loopback entry", "127.0.0.1", xetHelperLoopbackNoProxy, true, true},
		{"loopback network with the loopback entry", "127.9.9.9", xetHelperLoopbackNoProxy, true, true},
		{"ipv6 loopback with the loopback entry", "[::1]", xetHelperLoopbackNoProxy, true, true},
		{"mapped loopback with the loopback entry", "[::ffff:127.0.0.1]", xetHelperLoopbackNoProxy, true, true},
		{"ordinary domain", "example.com", "", false, false},
		{"domain entry matches apex and subdomain", "sub.example.com", "example.com", true, true},
		{"leading dot matches subdomains only in Go", "example.com", ".example.com", false, true},
		{"ip network", "10.1.2.3", "10.0.0.0/8", true, true},
		{"ipv6 network", "[::1]", "::1/128", true, true},
		{"Go folds a mapped host into a v4 network", "[::ffff:10.1.2.3]", "10.0.0.0/8", true, false},
		{"a mapped v6 network is a v4 network in Go", "[::ffff:10.1.2.3]", "::ffff:10.0.0.0/104", true, true},
		{"wildcard matches a domain", "example.com", "*", true, true},
		{"wildcard matches an IP address only in Go", "10.1.2.3", "*", true, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			u, err := url.Parse("https://" + tc.urlHost + "/cas")
			if err != nil {
				t.Fatalf("parse %q: %v", tc.urlHost, err)
			}
			if got := xetGoBypassesURL(u, tc.noProxy); got != tc.goBypass {
				t.Errorf("Go matcher = %v, want %v", got, tc.goBypass)
			}
			if got := xetHelperNoProxyBypasses(u.Hostname(), tc.noProxy); got != tc.helperBypass {
				t.Errorf("helper matcher = %v, want %v", got, tc.helperBypass)
			}
		})
	}
}

// The CAS route check refuses a divergent destination before the helper starts,
// with the standard pre-start outcome (so the file keeps the HTTP transport) and
// a fixed phrase that names no host or credential. An agreeing destination is
// not refused: the start is attempted normally.
func TestXetHelperClientRefusesDivergentCASRoute(t *testing.T) {
	rawLog := installRawLogger(t)
	policy, limitation, err := xetHelperProxyPolicyFor(nil, []string{
		"HTTPS_PROXY=http://" + proxyFixtureUser + ":" + proxyFixturePass + "@proxy.example:3128",
	})
	if err != nil || limitation != "" {
		t.Fatalf("limitation = %q, err = %v; want a representable policy", limitation, err)
	}
	client, err := newXetHelperClient(xetHelperClientOptions{
		// The check runs before the executable is inspected; this path never
		// exists.
		Executable: "/nonexistent/hfdesk-xet",
		CASRoute:   policy.routeDiverges,
	})
	if err != nil {
		t.Fatalf("newXetHelperClient: %v", err)
	}
	cases := []struct {
		casURL string
		want   string
	}{
		{"https://cas.localhost:8443/cas", errXetProxyRoute.Error()},
		{"https://cas.example.com/cas", "xet helper is unavailable"},
	}
	for _, tc := range cases {
		req := fakeXetTransferRequest(t)
		req.Auth = xetAuthDescriptor{casURL: tc.casURL, token: fakeXetToken, expiresAt: time.Now().Add(time.Hour).Unix()}
		err := client.Transfer(context.Background(), req, func(xetUnit) error { return nil })
		if !errors.Is(err, errXetPreStart) {
			t.Fatalf("%s: Transfer = %v, want the pre-start outcome", tc.casURL, err)
		}
		if !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: Transfer = %v, want %q", tc.casURL, err, tc.want)
		}
		for _, secret := range []string{"cas.localhost", "cas.example.com", fakeXetToken, proxyFixturePass} {
			if strings.Contains(err.Error(), secret) {
				t.Errorf("%s: the error carries %q: %v", tc.casURL, secret, err)
			}
		}
	}
	logged := rawLog.String()
	if !strings.Contains(logged, "different proxy route") {
		t.Errorf("the route divergence was not logged: %s", logged)
	}
	for _, secret := range []string{"cas.localhost", fakeXetToken, proxyFixturePass} {
		if strings.Contains(logged, secret) {
			t.Errorf("the log carries %q: %s", secret, logged)
		}
	}
}

// The installed transport carries the route check from the ambient proxy
// policy: with an env proxy and no bypass list, a CAS host the helper would
// bypass more broadly than Go is refused, an ordinary one is not.
func TestInstalledXetTransportCarriesTheCASRouteCheck(t *testing.T) {
	withEmbeddedXetFiles(t, fstest.MapFS{})
	for _, name := range []string{"HTTP_PROXY", "http_proxy", "HTTPS_PROXY", "https_proxy", "NO_PROXY", "no_proxy", "ALL_PROXY", "all_proxy"} {
		t.Setenv(name, "")
	}
	t.Setenv("HTTPS_PROXY", "http://proxy.example:3128")
	dir := t.TempDir()
	installFakeXetHelper(t, dir, "success")

	tr := newInstalledXetTransport(context.Background(), dir, nil)
	if tr == nil {
		t.Fatal("the installed helper was not resolved")
	}
	client, ok := tr.driver.(*xetHelperClient)
	if !ok {
		_ = tr.close()
		t.Fatalf("driver = %T, want the helper client", tr.driver)
	}
	if client.opts.CASRoute == nil {
		_ = tr.close()
		t.Fatal("the transport carries no CAS route check")
	}
	if !client.opts.CASRoute("https://cas.localhost:8443/cas") {
		t.Error("a localhost subdomain was not reported as divergent")
	}
	if client.opts.CASRoute("https://cas.example.com/cas") {
		t.Error("an ordinary host was reported as divergent")
	}
	if err := tr.close(); err != nil {
		t.Fatalf("close: %v", err)
	}
}

// The explicit proxy wins over every ambient proxy variable, keeps the
// ambient NO_PROXY fallback (NoEnvProxy is false), and carries credentials
// only inside the environment values.
func TestXetHelperProxyEnvExplicitHTTPProxy(t *testing.T) {
	proxy := &ProxyConfig{
		URL:      "http://proxy.example:8080",
		Username: proxyFixtureUser,
		Password: proxyFixturePass,
	}
	env, limitation, err := xetHelperProxyEnv(proxy, xetProxyParent())
	if err != nil || limitation != "" {
		t.Fatalf("limitation = %q, err = %v; want a representable policy", limitation, err)
	}
	want := "http://" + proxyFixtureUser + ":" + proxyFixturePass + "@proxy.example:8080"
	for _, name := range []string{"HTTP_PROXY", "HTTPS_PROXY"} {
		if got := envValue(env, name); got != want {
			t.Errorf("%s = %q, want %q", name, got, want)
		}
	}
	if got := envValue(env, "NO_PROXY"); got != "ambient-bypass.example" {
		t.Errorf("NO_PROXY = %q, want the ambient fallback", got)
	}
	if hasEnv(env, "ALL_PROXY") {
		t.Error("ALL_PROXY survived; the explicit policy replaces the ambient proxy")
	}
	// Exact names: hasEnv folds case and would match the uppercase entries the
	// policy itself sets.
	for _, name := range []string{"http_proxy", "https_proxy", "no_proxy"} {
		if hasExactEnv(env, name) {
			t.Errorf("the ambient %s survived; the explicit policy replaces it", name)
		}
	}
	if got := envValue(env, "KEEP"); got != "1" {
		t.Errorf("KEEP = %q, want the unrelated variable preserved", got)
	}

	// NoEnvProxy also drops the ambient bypass list; the never-matching
	// placeholder keeps the OS bypass list out of the helper's matcher.
	proxy.NoEnvProxy = true
	env, limitation, err = xetHelperProxyEnv(proxy, xetProxyParent())
	if err != nil || limitation != "" {
		t.Fatalf("limitation = %q, err = %v; want a representable policy", limitation, err)
	}
	if got := envValue(env, "NO_PROXY"); got != xetHelperNoBypassNoProxy {
		t.Errorf("NO_PROXY = %q with NoEnvProxy, want %q", got, xetHelperNoBypassNoProxy)
	}
}

// The pinned helper build enables reqwest's socks feature and hyper-util
// parses socks5/socks5h proxy URLs from the environment, so a SOCKS5 policy is
// representable (unlike a reqwest build without that feature). HFDesk resolves
// the destination through the proxy for both spellings, while reqwest resolves
// locally for socks5:// only, so a socks5:// policy is written as socks5h://.
func TestXetHelperProxyEnvSocks5Representable(t *testing.T) {
	cases := []struct {
		proxyURL string
		want     string
	}{
		{"socks5://proxy.example:1080", "socks5h://proxy.example:1080"},
		{"socks5h://" + proxyFixtureUser + ":" + proxyFixturePass + "@proxy.example:1080", "socks5h://" + proxyFixtureUser + ":" + proxyFixturePass + "@proxy.example:1080"},
	}
	for _, tc := range cases {
		env, limitation, err := xetHelperProxyEnv(&ProxyConfig{URL: tc.proxyURL, NoEnvProxy: true}, xetProxyParent())
		if err != nil || limitation != "" {
			t.Fatalf("%s: limitation = %q, err = %v; want a representable SOCKS5 policy", tc.proxyURL, limitation, err)
		}
		for _, name := range []string{"HTTP_PROXY", "HTTPS_PROXY"} {
			if got := envValue(env, name); got != tc.want {
				t.Errorf("%s: %s = %q, want %q", tc.proxyURL, name, got, tc.want)
			}
		}
		if hasEnv(env, "ALL_PROXY") {
			t.Errorf("%s: ambient ALL_PROXY survived NoEnvProxy", tc.proxyURL)
		}
		if got := envValue(env, "NO_PROXY"); got != xetHelperNoBypassNoProxy {
			t.Errorf("%s: NO_PROXY = %q, want the never-matching list %q", tc.proxyURL, got, xetHelperNoBypassNoProxy)
		}
	}
}

// A scheme neither HFDesk's client nor the pinned helper supports is a
// capability miss, never a silent direct connection.
func TestXetHelperProxyEnvUnsupportedScheme(t *testing.T) {
	for _, proxyURL := range []string{
		"socks4://" + proxyFixtureUser + ":" + proxyFixturePass + "@proxy.example:1080",
		"ftp://proxy.example:21",
		"proxy.example:8080",
	} {
		env, limitation, err := xetHelperProxyEnv(&ProxyConfig{URL: proxyURL}, nil)
		if err != nil {
			t.Fatalf("%s: unexpected error: %v", proxyURL, err)
		}
		if env != nil {
			t.Errorf("%s: env = %q, want nil for a capability miss", proxyURL, env)
		}
		if limitation != xetProxyLimitationScheme {
			t.Errorf("%s: limitation = %q, want %q", proxyURL, limitation, xetProxyLimitationScheme)
		}
		for _, secret := range []string{proxyFixtureUser, proxyFixturePass} {
			if strings.Contains(limitation, secret) {
				t.Errorf("%s: the limitation carries the credential %q", proxyURL, secret)
			}
		}
	}
}

// No environment variable can disable the helper's TLS verification, so the
// policy is not representable and the caller must keep the HTTP transport.
func TestXetHelperProxyEnvInsecureSkipVerifyIsALimitation(t *testing.T) {
	env, limitation, err := xetHelperProxyEnv(&ProxyConfig{
		URL:                "http://" + proxyFixtureUser + ":" + proxyFixturePass + "@proxy.example:8080",
		InsecureSkipVerify: true,
	}, xetProxyParent())
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if env != nil {
		t.Fatalf("env = %q, want nil for a capability miss", env)
	}
	if limitation != xetProxyLimitationTLS {
		t.Fatalf("limitation = %q, want %q", limitation, xetProxyLimitationTLS)
	}
	if strings.Contains(limitation, proxyFixturePass) {
		t.Fatal("the limitation carries the proxy password")
	}
}

// hyper-util ignores every proxy variable when REQUEST_METHOD marks a CGI
// process; the helper would connect directly, so the policy is not
// representable there. Go's client still uses HTTPS_PROXY in that process.
func TestXetHelperProxyEnvCGIContextIsALimitation(t *testing.T) {
	proxy := &ProxyConfig{URL: "http://proxy.example:8080"}
	for _, requestMethod := range []string{"REQUEST_METHOD=GET", "REQUEST_METHOD="} {
		parent := append(xetProxyParent(), requestMethod)
		env, limitation, err := xetHelperProxyEnv(proxy, parent)
		if err != nil {
			t.Fatalf("%s: unexpected error: %v", requestMethod, err)
		}
		if env != nil || limitation != xetProxyLimitationCGI {
			t.Errorf("%s: env = %q limitation = %q; want the CGI capability miss", requestMethod, env, limitation)
		}

		ambient := []string{"HTTPS_PROXY=http://ambient-https.example:2222", requestMethod}
		if env, limitation, err = xetHelperProxyEnv(nil, ambient); err != nil {
			t.Fatalf("%s: unexpected ambient error: %v", requestMethod, err)
		}
		if env != nil || limitation != xetProxyLimitationCGI {
			t.Errorf("%s: ambient env = %q limitation = %q; want the CGI capability miss", requestMethod, env, limitation)
		}
	}
	// Without the CGI marker the same policy is representable.
	if _, limitation, _ := xetHelperProxyEnv(proxy, xetProxyParent()); limitation != "" {
		t.Fatalf("limitation = %q without REQUEST_METHOD, want none", limitation)
	}
	// ALL_PROXY is not a proxy in Go's client, so a CGI process has nothing
	// to lose and the helper's direct connection is the same route.
	if _, limitation, _ := xetHelperProxyEnv(nil, []string{"ALL_PROXY=http://ambient-all.example:3333", "REQUEST_METHOD=GET"}); limitation != "" {
		t.Fatalf("limitation = %q for an ALL_PROXY-only ambient policy, want none", limitation)
	}
}

// A NO_PROXY entry that HFDesk matches differently than hyper-util keeps the
// HTTP transport: a leading-dot entry matches subdomains only in HFDesk, while
// the helper would also bypass the apex.
func TestXetHelperProxyEnvExplicitNoProxyMismatch(t *testing.T) {
	for _, noProxy := range []string{".internal.example", "::1"} {
		env, limitation, err := xetHelperProxyEnv(&ProxyConfig{
			URL:        "http://proxy.example:8080",
			NoProxy:    noProxy,
			NoEnvProxy: true,
		}, xetProxyParent())
		if err != nil {
			t.Fatalf("%s: unexpected error: %v", noProxy, err)
		}
		if env != nil || limitation != xetProxyLimitationNoProxy {
			t.Errorf("%s: env = %q limitation = %q; want the no-proxy capability miss", noProxy, env, limitation)
		}
	}

	// The ambient NO_PROXY fallback is interpreted by HFDesk's matcher too,
	// so the same mismatch applies when NoProxy is empty.
	env, limitation, err := xetHelperProxyEnv(&ProxyConfig{URL: "http://proxy.example:8080"},
		[]string{"NO_PROXY=.internal.example"})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if env != nil || limitation != xetProxyLimitationNoProxy {
		t.Errorf("fallback: env = %q limitation = %q; want the no-proxy capability miss", env, limitation)
	}
}

// HFDesk's "*" bypasses every host, IP literals included; the helper's "*"
// only matches domain hosts, so the translation adds the networks.
func TestXetHelperProxyEnvExplicitNoProxyWildcard(t *testing.T) {
	env, limitation, err := xetHelperProxyEnv(&ProxyConfig{
		URL:        "http://proxy.example:8080",
		NoProxy:    "*",
		NoEnvProxy: true,
	}, xetProxyParent())
	if err != nil || limitation != "" {
		t.Fatalf("limitation = %q, err = %v; want a representable policy", limitation, err)
	}
	if got := envValue(env, "NO_PROXY"); got != xetHelperDirectNoProxy {
		t.Errorf("NO_PROXY = %q, want %q", got, xetHelperDirectNoProxy)
	}
}

func TestXetHelperProxyEnvNoProxyPassthrough(t *testing.T) {
	cases := []struct {
		name    string
		proxy   *ProxyConfig
		parent  []string
		want    string
		wantFor bool // want NO_PROXY present (even empty means absent here)
	}{
		{
			name:    "explicit NoProxy wins over the ambient list",
			proxy:   &ProxyConfig{URL: "http://proxy.example:8080", NoProxy: "localhost,10.0.0.0/8"},
			parent:  xetProxyParent(),
			want:    "localhost,10.0.0.0/8",
			wantFor: true,
		},
		{
			name:    "ambient NO_PROXY is the fallback",
			proxy:   &ProxyConfig{URL: "http://proxy.example:8080"},
			parent:  []string{"NO_PROXY=fallback.example"},
			want:    "fallback.example",
			wantFor: true,
		},
		{
			name:    "ambient lowercase no_proxy is the second fallback",
			proxy:   &ProxyConfig{URL: "http://proxy.example:8080"},
			parent:  []string{"no_proxy=lower.example"},
			want:    "lower.example",
			wantFor: true,
		},
		{
			name:    "NoEnvProxy drops the fallback",
			proxy:   &ProxyConfig{URL: "http://proxy.example:8080", NoEnvProxy: true},
			parent:  []string{"NO_PROXY=fallback.example"},
			want:    xetHelperNoBypassNoProxy,
			wantFor: true,
		},
		{
			name:    "no bypass list configured",
			proxy:   &ProxyConfig{URL: "http://proxy.example:8080"},
			parent:  []string{"PATH=/usr/bin"},
			want:    xetHelperNoBypassNoProxy,
			wantFor: true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			env, limitation, err := xetHelperProxyEnv(tc.proxy, tc.parent)
			if err != nil || limitation != "" {
				t.Fatalf("limitation = %q, err = %v; want a representable policy", limitation, err)
			}
			got := envValue(env, "NO_PROXY")
			if got != tc.want {
				t.Errorf("NO_PROXY = %q, want %q", got, tc.want)
			}
			if present := hasEnv(env, "NO_PROXY"); present != tc.wantFor {
				t.Errorf("NO_PROXY present = %v, want %v", present, tc.wantFor)
			}
		})
	}
}

// NoEnvProxy without a proxy URL is an explicit direct connection: every
// ambient proxy variable is removed and NO_PROXY is set to a list that matches
// every destination, so an OS-configured proxy cannot be used either. Without
// NoEnvProxy the ambient policy is translated, like http.ProxyFromEnvironment.
func TestXetHelperProxyEnvNoEnvProxy(t *testing.T) {
	parent := xetProxyParent()

	env, limitation, err := xetHelperProxyEnv(&ProxyConfig{NoEnvProxy: true}, parent)
	if err != nil || limitation != "" {
		t.Fatalf("limitation = %q, err = %v; want a representable policy", limitation, err)
	}
	for _, name := range []string{"HTTP_PROXY", "http_proxy", "HTTPS_PROXY", "ALL_PROXY", "no_proxy"} {
		if hasExactEnv(env, name) {
			t.Errorf("%s survived an explicit direct connection", name)
		}
	}
	if got := envValue(env, "NO_PROXY"); got != xetHelperDirectNoProxy {
		t.Errorf("NO_PROXY = %q, want the every-destination list %q", got, xetHelperDirectNoProxy)
	}
	if got := envValue(env, "KEEP"); got != "1" {
		t.Errorf("KEEP = %q, want the unrelated variable preserved", got)
	}

	// An empty ProxyConfig has no URL and no NoEnvProxy: it follows the
	// ambient policy, exactly like a nil one.
	want, wantLimitation, wantErr := xetHelperProxyEnv(nil, parent)
	env, limitation, err = xetHelperProxyEnv(&ProxyConfig{}, parent)
	if err != nil || limitation != wantLimitation || wantErr != nil {
		t.Fatalf("limitation = %q, err = %v; want the ambient policy %q, %v", limitation, err, wantLimitation, wantErr)
	}
	if !slices.Equal(env, want) {
		t.Errorf("env = %q, want the ambient translation %q", env, want)
	}
}

// The policy function only ever transforms its own copy: HFDesk's process
// environment is identical before and after.
func TestXetHelperProxyEnvNeverMutatesTheProcessEnvironment(t *testing.T) {
	t.Setenv("HTTPS_PROXY", "http://ambient.example:3128")
	t.Setenv("no_proxy", "ambient.example")
	before := os.Environ()

	for _, proxy := range []*ProxyConfig{
		nil,
		{URL: "http://" + proxyFixtureUser + ":" + proxyFixturePass + "@proxy.example:8080"},
		{URL: "socks5://proxy.example:1080", NoEnvProxy: true},
		{NoEnvProxy: true},
	} {
		env, _, err := xetHelperProxyEnv(proxy, before)
		if err != nil {
			t.Fatalf("xetHelperProxyEnv(%+v): %v", proxy, err)
		}
		if len(env) > 0 {
			env[0] = "MUTATED=1"
		}
	}

	if after := os.Environ(); !slices.Equal(before, after) {
		t.Fatalf("the process environment changed:\nbefore: %q\nafter:  %q", before, after)
	}
}

// An unusable proxy URL is reported without the URL or its credentials.
func TestXetHelperProxyEnvInvalidURLCarriesNoCredentials(t *testing.T) {
	env, limitation, err := xetHelperProxyEnv(&ProxyConfig{
		URL: "http://" + proxyFixtureUser + ":proxy%zzpassSECRET@proxy.example:8080",
	}, nil)
	if err == nil {
		t.Fatal("expected an invalid proxy URL to fail")
	}
	if env != nil || limitation != "" {
		t.Errorf("env = %q limitation = %q; want only the error", env, limitation)
	}
	text := err.Error() + " " + ProxyErrorReason(err)
	for _, secret := range []string{proxyFixtureUser, "proxy%zzpassSECRET", "SECRET", "proxy.example"} {
		if strings.Contains(text, secret) {
			t.Errorf("the error %q carries %q", text, secret)
		}
	}
}

// The installed helper is started with the policy in its own environment: the
// credentials reach the child environment and nowhere else.
func TestInstalledXetTransportCarriesTheProxyPolicy(t *testing.T) {
	withEmbeddedXetFiles(t, fstest.MapFS{})
	rawLog := installRawLogger(t)
	dir := t.TempDir()
	installFakeXetHelper(t, dir, "success")

	proxy := &ProxyConfig{
		URL:        "http://proxy.example:8080",
		Username:   proxyFixtureUser,
		Password:   proxyFixturePass,
		NoProxy:    "internal.example",
		NoEnvProxy: true,
	}
	tr := newInstalledXetTransport(context.Background(), dir, proxy)
	if tr == nil {
		t.Fatal("the installed helper was not resolved")
	}
	client, ok := tr.driver.(*xetHelperClient)
	if !ok {
		t.Fatalf("driver = %T, want the helper client", tr.driver)
	}
	want := "http://" + proxyFixtureUser + ":" + proxyFixturePass + "@proxy.example:8080"
	for _, name := range []string{"HTTP_PROXY", "HTTPS_PROXY"} {
		if got := envValue(client.opts.Env, name); got != want {
			t.Errorf("%s = %q, want %q", name, got, want)
		}
	}
	if got := envValue(client.opts.Env, "NO_PROXY"); got != "internal.example" {
		t.Errorf("NO_PROXY = %q, want the explicit bypass list", got)
	}
	if hasEnv(client.opts.Env, "ALL_PROXY") {
		t.Error("an ambient proxy variable survived the explicit policy")
	}
	if err := tr.close(); err != nil {
		t.Fatalf("close: %v", err)
	}
	if logged := rawLog.String(); strings.Contains(logged, proxyFixturePass) {
		t.Errorf("the proxy password reached the log: %s", logged)
	}
}

// An unusable proxy URL keeps the HTTP transport too: the helper is never
// started with a policy that cannot be parsed, and the URL never reaches the
// warning.
func TestInstalledXetTransportInvalidProxyKeepsHTTP(t *testing.T) {
	withEmbeddedXetFiles(t, fstest.MapFS{})
	rawLog := installRawLogger(t)
	dir := t.TempDir()
	_, marker := installFakeXetHelper(t, dir, "success")

	tr := newInstalledXetTransport(context.Background(), dir, &ProxyConfig{
		URL: "http://" + proxyFixtureUser + ":proxy%zzpassSECRET@proxy.example:8080",
	})
	if tr != nil {
		_ = tr.close()
		t.Fatalf("transport = %+v, want nil for an invalid proxy URL", tr)
	}
	if !xetMarkerMissing(t, marker) {
		t.Fatal("the helper was started despite the invalid proxy URL")
	}
	logged := rawLog.String()
	if !strings.Contains(logged, "not usable with the configured proxy") {
		t.Fatalf("the proxy configuration failure was not logged: %s", logged)
	}
	for _, secret := range []string{proxyFixtureUser, "proxy%zzpassSECRET", "SECRET"} {
		if strings.Contains(logged, secret) {
			t.Errorf("the proxy credential %q reached the log: %s", secret, logged)
		}
	}
}

// A policy the pinned helper cannot honor keeps the HTTP transport: the helper
// is never started, one bounded warning names the limitation, and the proxy
// credentials stay out of it.
func TestInstalledXetTransportProxyLimitationKeepsHTTP(t *testing.T) {
	withEmbeddedXetFiles(t, fstest.MapFS{})
	rawLog := installRawLogger(t)
	dir := t.TempDir()
	_, marker := installFakeXetHelper(t, dir, "success")

	tr := newInstalledXetTransport(context.Background(), dir, &ProxyConfig{
		URL:                "http://" + proxyFixtureUser + ":" + proxyFixturePass + "@proxy.example:8080",
		InsecureSkipVerify: true,
	})
	if tr != nil {
		_ = tr.close()
		t.Fatalf("transport = %+v, want nil for an unrepresentable proxy policy", tr)
	}
	if !xetMarkerMissing(t, marker) {
		t.Fatal("the helper was started despite the unrepresentable proxy policy")
	}
	logged := rawLog.String()
	if !strings.Contains(logged, "cannot honor the configured proxy") {
		t.Fatalf("the capability miss was not logged: %s", logged)
	}
	for _, secret := range []string{proxyFixtureUser, proxyFixturePass} {
		if strings.Contains(logged, secret) {
			t.Errorf("the proxy credential %q reached the log: %s", secret, logged)
		}
	}
}

// An untranslatable NO_PROXY entry keeps the HTTP transport as well, and the
// warning carries the fixed no-proxy phrase, never the entry.
func TestInstalledXetTransportNoProxyLimitationKeepsHTTP(t *testing.T) {
	withEmbeddedXetFiles(t, fstest.MapFS{})
	rawLog := installRawLogger(t)
	dir := t.TempDir()
	_, marker := installFakeXetHelper(t, dir, "success")

	tr := newInstalledXetTransport(context.Background(), dir, &ProxyConfig{
		URL:        "http://" + proxyFixtureUser + ":" + proxyFixturePass + "@proxy.example:8080",
		NoProxy:    ".internal.example",
		NoEnvProxy: true,
	})
	if tr != nil {
		_ = tr.close()
		t.Fatalf("transport = %+v, want nil for an unrepresentable bypass list", tr)
	}
	if !xetMarkerMissing(t, marker) {
		t.Fatal("the helper was started despite the unrepresentable bypass list")
	}
	logged := rawLog.String()
	if !strings.Contains(logged, "cannot honor the configured proxy") ||
		!strings.Contains(logged, xetProxyLimitationNoProxy) {
		t.Fatalf("the no-proxy capability miss was not logged: %s", logged)
	}
	if strings.Contains(logged, ".internal.example") {
		t.Errorf("the bypass list reached the log: %s", logged)
	}
	for _, secret := range []string{proxyFixtureUser, proxyFixturePass} {
		if strings.Contains(logged, secret) {
			t.Errorf("the proxy credential %q reached the log: %s", secret, logged)
		}
	}
}

// A direct policy reaches the helper as a forced direct connection: the child
// environment carries no proxy URL and a NO_PROXY list matching every host.
func TestInstalledXetTransportDirectPolicyCarriesTheDirectNoProxy(t *testing.T) {
	withEmbeddedXetFiles(t, fstest.MapFS{})
	dir := t.TempDir()
	installFakeXetHelper(t, dir, "success")

	tr := newInstalledXetTransport(context.Background(), dir, &ProxyConfig{NoEnvProxy: true})
	if tr == nil {
		t.Fatal("the installed helper was not resolved")
	}
	client, ok := tr.driver.(*xetHelperClient)
	if !ok {
		_ = tr.close()
		t.Fatalf("driver = %T, want the helper client", tr.driver)
	}
	if got := envValue(client.opts.Env, "NO_PROXY"); got != xetHelperDirectNoProxy {
		t.Errorf("NO_PROXY = %q, want %q", got, xetHelperDirectNoProxy)
	}
	if hasEnv(client.opts.Env, "HTTP_PROXY") || hasEnv(client.opts.Env, "HTTPS_PROXY") || hasEnv(client.opts.Env, "ALL_PROXY") {
		t.Error("a proxy variable survived the direct policy")
	}
	if err := tr.close(); err != nil {
		t.Fatalf("close: %v", err)
	}
}
