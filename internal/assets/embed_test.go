// Copyright 2026
// SPDX-License-Identifier: Apache-2.0

package assets

import (
	"fmt"
	"io/fs"
	"regexp"
	"strings"
	"testing"
)

var (
	staticDivTagRE   = regexp.MustCompile(`(?s)<div\b[^>]*>`)
	staticHTMLAttrRE = regexp.MustCompile(`(?s)([a-zA-Z_:][a-zA-Z0-9_:.-]*)\s*=\s*(?:"([^"]*)"|'([^']*)')`)
	staticCSSRuleRE  = regexp.MustCompile(`(?m)^[ \t]*\.visually-hidden\s*\{([^}]*)\}`)
)

// TestStaticLiveRegionMarkup pins the shipped live regions in index.html so the
// navigation UI harness cannot prove attributes it only seeds on its own stub.
func TestStaticLiveRegionMarkup(t *testing.T) {
	markupBytes, err := fs.ReadFile(StaticFS(), "index.html")
	if err != nil {
		t.Fatalf("read embedded index.html: %v", err)
	}
	markup := string(markupBytes)

	for _, id := range []string{"analysisLiveRegion", "communityLiveRegion"} {
		t.Run(id, func(t *testing.T) {
			var found []map[string]string
			for _, tag := range staticDivTagRE.FindAllString(markup, -1) {
				attrs := parseStaticHTMLAttrs(tag)
				if attrs["id"] == id {
					found = append(found, attrs)
				}
			}
			if len(found) != 1 {
				t.Fatalf("embedded index.html has %d <div> tags with id %q, want 1", len(found), id)
			}

			attrs := found[0]
			for _, want := range []struct {
				name  string
				value string
			}{
				{"role", "status"},
				{"aria-live", "polite"},
				{"aria-atomic", "true"},
			} {
				if got := attrs[want.name]; got != want.value {
					t.Errorf("#%s %s = %q, want %q", id, want.name, got, want.value)
				}
			}
			if !hasStaticClass(attrs, "visually-hidden") {
				t.Errorf("#%s class = %q, want to contain visually-hidden", id, attrs["class"])
			}
		})
	}
}

// TestStaticVisuallyHiddenRule pins the CSS class carried by the shipped live
// regions so a rename or rule removal cannot silently leave them visible.
func TestStaticVisuallyHiddenRule(t *testing.T) {
	cssBytes, err := fs.ReadFile(StaticFS(), "css/style.css")
	if err != nil {
		t.Fatalf("read embedded css/style.css: %v", err)
	}

	rules := staticCSSRuleRE.FindAllStringSubmatch(string(cssBytes), -1)
	if len(rules) == 0 {
		t.Fatal("embedded css/style.css has no .visually-hidden rule")
	}

	want := []struct {
		property string
		value    string
	}{
		{"position", "absolute"},
		{"width", "1px"},
		{"height", "1px"},
		{"overflow", "hidden"},
		{"clip-path", "inset(50%)"},
	}
	var problems []string
	for i, rule := range rules {
		declarations := parseStaticCSSDeclarations(rule[1])
		var missing []string
		for _, w := range want {
			if got := declarations[w.property]; got != w.value {
				missing = append(missing, fmt.Sprintf("%s: %q, want %q", w.property, got, w.value))
			}
		}
		if len(missing) == 0 {
			return
		}
		problems = append(problems, fmt.Sprintf("rule %d: %s", i+1, strings.Join(missing, "; ")))
	}
	t.Errorf("embedded css/style.css has no complete .visually-hidden rule (%s)", strings.Join(problems, " | "))
}

func parseStaticHTMLAttrs(tag string) map[string]string {
	attrs := make(map[string]string)
	for _, match := range staticHTMLAttrRE.FindAllStringSubmatch(tag, -1) {
		value := match[2]
		if value == "" {
			value = match[3]
		}
		attrs[strings.ToLower(match[1])] = value
	}
	return attrs
}

func hasStaticClass(attrs map[string]string, class string) bool {
	for _, name := range strings.Fields(attrs["class"]) {
		if name == class {
			return true
		}
	}
	return false
}

func parseStaticCSSDeclarations(body string) map[string]string {
	declarations := make(map[string]string)
	for _, declaration := range strings.Split(body, ";") {
		name, value, ok := strings.Cut(declaration, ":")
		if !ok {
			continue
		}
		name = strings.ToLower(strings.TrimSpace(name))
		value = strings.Join(strings.Fields(value), " ")
		if name != "" {
			declarations[name] = value
		}
	}
	return declarations
}
