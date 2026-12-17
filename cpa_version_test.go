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
