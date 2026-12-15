// Copyright 2025
// SPDX-License-Identifier: Apache-2.0

package server

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// isWithinTemp reports whether path resolves inside the current temp dir.
func isWithinTemp(path string) bool {
	path = filepath.Clean(path)
	temp := filepath.Clean(os.TempDir())
	rel, err := filepath.Rel(temp, path)
	if err != nil {
		return false
	}
	return rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

// TestApplyConfigToServer_TokenPrecedence verifies that the token is resolved
// as: --token flag > HF_TOKEN environment variable > config file token.
func TestApplyConfigToServer_TokenPrecedence(t *testing.T) {
	tests := []struct {
		name      string
		flagToken string
		envToken  string
		fileToken string
		wantToken string
	}{
		{
			name:      "flag beats env and file",
			flagToken: "flag-token",
			envToken:  "env-token",
			fileToken: "file-token",
			wantToken: "flag-token",
		},
		{
			name:      "env beats file when flag empty",
			flagToken: "",
			envToken:  "env-token",
			fileToken: "file-token",
			wantToken: "env-token",
		},
		{
			name:      "file used when flag and env empty",
			flagToken: "",
			envToken:  "",
			fileToken: "file-token",
			wantToken: "file-token",
		},
		{
			name:      "whitespace-only env does not override file",
			flagToken: "",
			envToken:  "   ",
			fileToken: "file-token",
			wantToken: "file-token",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Isolate from the caller's real config file on every platform.
			// XDG_CONFIG_HOME covers Unix; AppData/USERPROFILE cover Windows,
			// where os.UserConfigDir() ignores XDG_CONFIG_HOME.
			tmp := t.TempDir()
			t.Setenv("XDG_CONFIG_HOME", tmp)
			t.Setenv("AppData", tmp)
			t.Setenv("USERPROFILE", tmp)
			t.Setenv("HOME", tmp)
			t.Setenv("HF_TOKEN", tt.envToken)

			configPath := ConfigPath()
			if !isWithinTemp(configPath) {
				t.Skipf("ConfigPath() = %q is outside the temp dir; refusing to touch a real config", configPath)
			}
			_ = os.Remove(configPath)

			if tt.fileToken != "" {
				if err := SaveConfigFile(&ConfigFile{Token: tt.fileToken}); err != nil {
					t.Fatalf("SaveConfigFile: %v", err)
				}
			}

			cfg := DefaultConfig()
			cfg.Token = tt.flagToken

			if err := ApplyConfigToServer(&cfg); err != nil {
				t.Fatalf("ApplyConfigToServer: %v", err)
			}

			if cfg.Token != tt.wantToken {
				t.Errorf("Token = %q; want %q", cfg.Token, tt.wantToken)
			}
		})
	}
}

// TestApplyConfigToServer_RejectsNegativeAvailableRAM guards the loud
// rejection: a hand-edited negative available-ram-bytes must fail the load
// with an actionable error instead of being silently read as unset, matching
// the API's 400 for the same value.
func TestApplyConfigToServer_RejectsNegativeAvailableRAM(t *testing.T) {
	path := isolateTokenConfig(t)
	if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
		t.Fatalf("remove config: %v", err)
	}
	if err := SaveConfigFile(&ConfigFile{AvailableRAMBytes: -5}); err != nil {
		t.Fatalf("SaveConfigFile: %v", err)
	}

	cfg := DefaultConfig()
	err := ApplyConfigToServer(&cfg)
	if err == nil {
		t.Fatal("negative available-ram-bytes must be rejected, not silently treated as unset")
	}
	if !strings.Contains(err.Error(), "available-ram-bytes") {
		t.Errorf("error %q must name available-ram-bytes", err)
	}
	if cfg.AvailableRAMBytes != 0 {
		t.Errorf("AvailableRAMBytes = %d after a rejected load, want 0", cfg.AvailableRAMBytes)
	}
}

// TestXetEnabledConfigRoundTrip guards the persistent native-Xet switch:
// absence means the enabled default, an explicit true stays enabled, and an
// explicit false survives a save/load cycle and reaches the server config.
func TestXetEnabledConfigRoundTrip(t *testing.T) {
	boolPtr := func(v bool) *bool { return &v }
	tests := []struct {
		name string
		file *bool
		want bool
	}{
		{name: "absent defaults to enabled", file: nil, want: true},
		{name: "explicit true keeps enabled", file: boolPtr(true), want: true},
		{name: "explicit false disables", file: boolPtr(false), want: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			path := isolateTokenConfig(t)
			if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
				t.Fatalf("remove config: %v", err)
			}
			if tt.file != nil {
				if err := SaveConfigFile(&ConfigFile{XetEnabled: tt.file}); err != nil {
					t.Fatalf("SaveConfigFile: %v", err)
				}
			}

			loaded, err := LoadConfigFile()
			if err != nil {
				t.Fatalf("LoadConfigFile: %v", err)
			}
			if (loaded.XetEnabled == nil) != (tt.file == nil) {
				t.Fatalf("loaded XetEnabled = %v, want nil=%v", loaded.XetEnabled, tt.file == nil)
			}
			if tt.file != nil && *loaded.XetEnabled != *tt.file {
				t.Fatalf("loaded XetEnabled = %v, want %v", *loaded.XetEnabled, *tt.file)
			}

			cfg := DefaultConfig()
			if err := ApplyConfigToServer(&cfg); err != nil {
				t.Fatalf("ApplyConfigToServer: %v", err)
			}
			if cfg.XetEnabled != tt.want {
				t.Errorf("XetEnabled = %v, want %v", cfg.XetEnabled, tt.want)
			}
		})
	}
}
