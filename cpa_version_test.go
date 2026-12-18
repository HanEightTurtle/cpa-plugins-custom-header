package main

import (
	"strings"
	"testing"
)

func TestCPAVersionBaseline(t *testing.T) {
	for _, tc := range []struct {
		version   string
		warning   bool
		errorText string
	}{
		{ruleVersion, false, ""},
		{"v" + ruleVersion, false, ""},
		{" v" + ruleVersion + "+build.1 ", false, ""},
		{minimumCPAVersion, true, ""},
		{"8.1.21", true, ""},
		{"8.1.22", true, ""},
		{"8.1.23", true, ""},
		{"8.1.24", true, ""},
		{"8.1.25", true, ""},
		{"8.1.26", true, ""},
		{"8.1.27", true, ""},
		{"8.1.28", true, ""},
		{"8.1.29", true, ""},
		{"8.1.30", true, ""},
		{"8.99.0", true, ""},
		{"v9.0.0", true, ""},
		{"10.0.0-beta.1+build.2", true, ""},
		{"8.1.19", false, "低于"},
		{"8.0.75", false, "低于"},
		{"8.1.20-rc.1", false, "低于"},
		{"", false, "未提供"},
		{" \t ", false, "未提供"},
		{"dev", false, "无法解析"},
		{"8.1", false, "无法解析"},
		{"8.01.20", false, "无法解析"},
		{"8.1.20\n9.0.0", false, "无法解析"},
		{"9.0.0+" + strings.Repeat("x", 129), false, "无法解析"},
	} {
		t.Run(tc.version, func(t *testing.T) {
			warning, err := checkCPAVersion(tc.version)
			if tc.errorText != "" {
				if err == nil || !strings.Contains(err.Error(), tc.errorText) || warning != "" {
					t.Fatalf("warning=%q err=%v, want error containing %q", warning, err, tc.errorText)
				}
				return
			}
			if err != nil || (warning != "") != tc.warning {
				t.Fatalf("warning=%q err=%v, want warning=%v", warning, err, tc.warning)
			}
			if tc.warning && (!strings.Contains(warning, strings.TrimSpace(tc.version)) || !strings.Contains(warning, ruleVersion)) {
				t.Fatalf("missing host/defaults versions: %q", warning)
			}
		})
	}
}

func TestBundledDefaultsMatchReviewedCPARelease(t *testing.T) {
	if ruleVersion != "8.1.31" {
		t.Fatalf("ruleVersion = %q, want 8.1.31", ruleVersion)
	}
	if codexDefaultUA != "codex-tui/0.154.0 (Mac OS 26.5.2; arm64) iTerm.app/3.6.11 (codex-tui; 0.154.0)" || codexDefaultOriginator != "codex-tui" {
		t.Fatalf("Codex defaults drifted: %q / %q", codexDefaultUA, codexDefaultOriginator)
	}
	want := map[string]string{
		"User-Agent":                  "claude-cli/2.1.351 (external, cli)",
		"X-Stainless-Package-Version": "0.128.0",
		"X-Stainless-Runtime-Version": "v26.12.1",
		"X-Stainless-Os":              "MacOS",
		"X-Stainless-Arch":            "arm64",
		"X-Stainless-Lang":            "js",
		"X-Stainless-Runtime":         "node",
		"X-Stainless-Timeout":         "600",
		"X-Stainless-Retry-Count":     "0",
	}
	if len(claudeDefaults) != len(want) {
		t.Fatalf("claudeDefaults has %d entries, want %d", len(claudeDefaults), len(want))
	}
	for name, value := range want {
		if got := claudeDefaults[name]; got != value {
			t.Fatalf("claudeDefaults[%q] = %q, want %q", name, got, value)
		}
	}
}
