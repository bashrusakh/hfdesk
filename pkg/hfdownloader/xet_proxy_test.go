// Copyright 2026
// SPDX-License-Identifier: Apache-2.0

package hfdownloader

// Proxy policy of the native Xet helper process. The helper honors proxies
// only through its environment (the pinned xet-core has no proxy API), and the
// rule is: it runs only when the effective policy is provably direct for the
// whole helper transport. These tests pin that decision, the forced-direct
// child environment and the bounded diagnostics. No network is involved: the
// policy layer is a pure environment transformation, and the installed-helper
// cases use the re-exec fake helper.

import (
	"context"
	"os"
	"slices"
	"strings"
	"testing"
	"testing/fstest"
)

// hasExactEnv reports whether the environment contains this exact variable
// name. Unlike a case-folding lookup it can tell the lowercase spelling from
// the uppercase one.
func hasExactEnv(env []string, name string) bool {
	for _, entry := range env {
		if key, _, ok := strings.Cut(entry, "="); ok && key == name {
			return true
		}
	}
	return false
}

// xetProxyParent is a parent environment with every ambient proxy spelling
// plus unrelated variables that must always survive.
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

// xetProxyEnvSpellings are the proxy URL variables the helper's matcher
// reads, in both letter cases. NO_PROXY is checked separately: the direct
// policy sets it to its marker.
var xetProxyEnvSpellings = []string{
	"HTTP_PROXY", "http_proxy",
	"HTTPS_PROXY", "https_proxy",
	"ALL_PROXY", "all_proxy",
}

// TestXetHelperProxyPolicy pins the one decision: the helper is usable only
// when the effective proxy policy is provably direct for the whole transport.
// Every active policy - an explicit URL, or any ambient proxy variable without
// NoEnvProxy - is a capability miss, never an emulated route.
func TestXetHelperProxyPolicy(t *testing.T) {
	cases := []struct {
		name           string
		proxy          *ProxyConfig
		parent         []string
		wantLimitation string
	}{
		{"no proxy configuration", nil, []string{"PATH=/usr/bin"}, ""},
		{"empty ambient values are not a policy", nil, []string{"HTTP_PROXY=", "https_proxy=", "ALL_PROXY="}, ""},
		{"NO_PROXY alone is not a proxy", nil, []string{"NO_PROXY=internal.example"}, ""},
		{"ambient HTTP_PROXY", nil, []string{"HTTP_PROXY=http://proxy.example:3128"}, xetProxyLimitationActive},
		{"ambient lowercase https_proxy", nil, []string{"https_proxy=http://proxy.example:3128"}, xetProxyLimitationActive},
		{"ambient ALL_PROXY only", nil, []string{"ALL_PROXY=socks5://proxy.example:1080"}, xetProxyLimitationActive},
		{"empty ProxyConfig follows the ambient policy", &ProxyConfig{}, []string{"HTTPS_PROXY=http://proxy.example:3128"}, xetProxyLimitationActive},
		{"explicit proxy URL", &ProxyConfig{URL: "http://proxy.example:8080"}, []string{"PATH=/usr/bin"}, xetProxyLimitationActive},
		{"explicit proxy URL with ambient proxy", &ProxyConfig{URL: "http://proxy.example:8080"}, xetProxyParent(), xetProxyLimitationActive},
		{"explicit proxy URL wins over NoEnvProxy", &ProxyConfig{URL: "socks5://proxy.example:1080", NoEnvProxy: true}, nil, xetProxyLimitationActive},
		{"NoEnvProxy forces direct despite ambient proxy", &ProxyConfig{NoEnvProxy: true}, xetProxyParent(), ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := xetHelperProxyLimitation(tc.proxy, tc.parent); got != tc.wantLimitation {
				t.Errorf("xetHelperProxyLimitation(%+v, %q) = %q, want %q", tc.proxy, tc.parent, got, tc.wantLimitation)
			}
		})
	}
}

// TestXetHelperDirectEnv pins the forced-direct child environment: every proxy
// variable in any letter case is removed, the every-destination marker is set,
// unrelated variables survive and the parent slice is never mutated.
func TestXetHelperDirectEnv(t *testing.T) {
	parent := xetProxyParent()
	original := slices.Clone(parent)

	env := xetHelperDirectEnv(parent)
	if got := envValue(env, "NO_PROXY"); got != xetHelperDirectNoProxy {
		t.Errorf("NO_PROXY = %q, want the every-destination list %q", got, xetHelperDirectNoProxy)
	}
	for _, name := range xetProxyEnvSpellings {
		if hasExactEnv(env, name) {
			t.Errorf("the ambient %s survived: %q", name, env)
		}
	}
	if hasExactEnv(env, "no_proxy") {
		t.Errorf("the ambient no_proxy survived: %q", env)
	}
	if got := envValue(env, "KEEP"); got != "1" {
		t.Errorf("KEEP = %q, want the unrelated variable preserved", got)
	}
	if got := envValue(env, "PATH"); got != "/usr/bin" {
		t.Errorf("PATH = %q, want the unrelated variable preserved", got)
	}
	if !slices.Equal(parent, original) {
		t.Errorf("the parent environment was mutated:\nbefore: %q\nafter:  %q", original, parent)
	}
}

// The policy functions only ever transform their own copy: HFDesk's process
// environment is identical before and after, and no child environment is even
// built for an active proxy policy.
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
		if limitation := xetHelperProxyLimitation(proxy, before); limitation != "" {
			continue
		}
		env := xetHelperDirectEnv(before)
		if len(env) > 0 {
			env[0] = "MUTATED=1"
		}
	}

	if after := os.Environ(); !slices.Equal(before, after) {
		t.Fatalf("the process environment changed:\nbefore: %q\nafter:  %q", before, after)
	}
}

// TestInstalledXetTransportProxyPolicy is the transport-level policy table:
// any active proxy policy keeps the HTTP transport without starting the
// helper; a provably direct policy starts it with the forced-direct marker.
func TestInstalledXetTransportProxyPolicy(t *testing.T) {
	cases := []struct {
		name    string
		proxy   *ProxyConfig
		ambient []string
		wantXet bool
	}{
		{
			name:    "explicit proxy URL keeps HTTP",
			proxy:   &ProxyConfig{URL: "http://" + proxyFixtureUser + ":" + proxyFixturePass + "@proxy.example:8080"},
			wantXet: false,
		},
		{
			name:    "ambient HTTPS_PROXY keeps HTTP",
			ambient: []string{"HTTPS_PROXY=http://proxy.example:3128"},
			wantXet: false,
		},
		{
			name:    "ambient ALL_PROXY only keeps HTTP",
			ambient: []string{"ALL_PROXY=socks5://proxy.example:1080"},
			wantXet: false,
		},
		{
			name:    "an invalid explicit URL is still a policy",
			proxy:   &ProxyConfig{URL: "http://" + proxyFixtureUser + ":proxy%zzpassSECRET@proxy.example:8080"},
			wantXet: false,
		},
		{
			name:    "NoEnvProxy forces Xet direct",
			proxy:   &ProxyConfig{NoEnvProxy: true},
			ambient: []string{"HTTPS_PROXY=http://proxy.example:3128", "ALL_PROXY=socks5://proxy.example:1080"},
			wantXet: true,
		},
		{
			name:    "no proxy keeps Xet direct",
			wantXet: true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			clearXetProxyEnv(t)
			for _, entry := range tc.ambient {
				name, value, _ := strings.Cut(entry, "=")
				t.Setenv(name, value)
			}
			rawLog := installRawLogger(t)
			withEmbeddedXetFiles(t, fstest.MapFS{})
			dir := t.TempDir()
			_, marker := installFakeXetHelper(t, dir, "success")

			tr := newInstalledXetTransport(context.Background(), dir, tc.proxy, 0)
			if !tc.wantXet {
				if tr != nil {
					_ = tr.close()
					t.Fatalf("transport = %+v, want nil for an active proxy policy", tr)
				}
				if !xetMarkerMissing(t, marker) {
					t.Fatal("the helper was started despite the active proxy policy")
				}
				logged := rawLog.String()
				if !strings.Contains(logged, "cannot guarantee the configured proxy") ||
					!strings.Contains(logged, xetProxyLimitationActive) {
					t.Fatalf("the proxy capability miss was not logged: %s", logged)
				}
				for _, secret := range []string{proxyFixtureUser, proxyFixturePass, "proxy%zzpassSECRET", "SECRET", "proxy.example"} {
					if strings.Contains(logged, secret) {
						t.Errorf("the proxy value %q reached the log: %s", secret, logged)
					}
				}
				return
			}

			if tr == nil {
				t.Fatal("the installed helper was not resolved for a provably direct policy")
			}
			client, ok := tr.driver.(*xetHelperClient)
			if !ok {
				_ = tr.close()
				t.Fatalf("driver = %T, want the helper client", tr.driver)
			}
			if got := envValue(client.opts.Env, "NO_PROXY"); got != xetHelperDirectNoProxy {
				t.Errorf("NO_PROXY = %q, want %q", got, xetHelperDirectNoProxy)
			}
			for _, name := range xetProxyEnvSpellings {
				if hasExactEnv(client.opts.Env, name) {
					t.Errorf("a proxy variable survived the direct policy: %s", name)
				}
			}
			if hasExactEnv(client.opts.Env, "no_proxy") {
				t.Error("the lowercase no_proxy survived the direct policy")
			}
			if err := tr.close(); err != nil {
				t.Fatalf("close: %v", err)
			}
		})
	}
}
