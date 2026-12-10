package main

import (
	"strings"
	"testing"
)

func TestClaudeBackgroundObservationKeepsPreviewUncertain(t *testing.T) {
	for _, tc := range []struct {
		name     string
		xApp     []string
		possible bool
	}{
		{"foreground", []string{"cli"}, true},
		{"background", []string{"cli-bg"}, true},
		{"trimmed background", []string{" cli-bg "}, true},
		{"missing", nil, false},
		{"other", []string{"cli-bg-other"}, false},
		{"duplicate", []string{"cli", "cli-bg"}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := testEngine(t)
			req := clientRequest("native-hint", "sk-native-hint", "claude", "2.1.322")
			req.Headers["X-App"] = tc.xApp
			if out := e.before(req); out.Terminate {
				t.Fatal("request rejected", out)
			}
			e.mu.Lock()
			last := cloneRequestContext(e.pending[req.RequestID].Context)
			e.mu.Unlock()
			if last.ClaudeNativePossible != tc.possible {
				t.Fatalf("native-client hint = %v, want %v", last.ClaudeNativePossible, tc.possible)
			}
			scope := ruleScope{family: "claude", cpaVersion: ruleVersion, observed: true, apiKey: true, entryKnown: true,
				entry: map[string]any{"fingerprint-profile": "claude-code-cli"}, last: last}
			_, final := scope.resolve("X-Stainless-Runtime-Version", nil)
			if tc.possible && final.State != "unknown" || !tc.possible && final.Value != claudeDefaults["X-Stainless-Runtime-Version"] {
				t.Fatalf("preview ignored native-client ambiguity: %+v", final)
			}
			if _, stored := last.Headers["X-App"]; stored {
				t.Fatal("routing hint must not become a reusable fingerprint field")
			}
		})
	}
}

func TestClaudeRuntimeCloakSettingsPreview(t *testing.T) {
	for _, tc := range []struct {
		name      string
		entry     map[string]any
		uncertain bool
	}{
		{"Home runtime unknown", map[string]any{"credential_options": map[string]any{"cloak": map[string]any{"mode": "never"}}}, true},
		{"word list", map[string]any{"cloak_sensitive_words": []any{"private"}}, true},
		{"replacement map", map[string]any{"cloak_sensitive_words_replace": map[string]any{"private": ""}}, true},
		{"replacement attribute", map[string]any{"attributes": map[string]any{"cloak_sensitive_words_replace": `{"private":""}`}}, true},
		{"pattern list", map[string]any{"cloak_sensitive_patterns_replace": []any{map[string]any{"pattern": "private.*", "replacement": ""}}}, true},
		{"explicit never", map[string]any{"cloak_mode": "never", "cloak_sensitive_words_replace": map[string]any{"private": ""}}, false},
		{"CLI profile", map[string]any{"fingerprint-profile": "claude-code-cli", "cloak_sensitive_words_replace": map[string]any{"private": ""}}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			scope := ruleScope{family: "claude", cpaVersion: ruleVersion, observed: true, entryKnown: true, entry: tc.entry,
				last: requestContext{Headers: map[string]string{"User-Agent": "claude-cli/2.1.322 (external, cli)"}}}
			_, final := scope.resolve("User-Agent", nil)
			if (final.State == "unknown") != tc.uncertain {
				t.Fatalf("unexpected cloak prediction: %+v", final)
			}
			scope.entry["headers"] = map[string]any{"User-Agent": "credential-agent"}
			_, final = scope.resolve("User-Agent", nil)
			if final.State != "value" || final.Value != "credential-agent" {
				t.Fatal("credential header override lost precedence", final)
			}
		})
	}
}

func TestClaudeSoftwarePreviewOnSupportedHosts(t *testing.T) {
	for _, version := range []string{ruleVersion, "8.1.21", "v9.0.0"} {
		for _, name := range []string{"X-Stainless-Package-Version", "X-Stainless-Runtime-Version"} {
			t.Run(version+"/"+name, func(t *testing.T) {
				incoming, configured := "0.113.0", "9.9.9"
				if name == "X-Stainless-Runtime-Version" {
					incoming, configured = "v26.4.0", "v27.0.0"
				}
				s := ruleScope{family: "claude", cpaVersion: version, observed: true, apiKey: true, entryKnown: true,
					entry: map[string]any{"fingerprint-profile": "claude-code-cli"},
					last: requestContext{ClaudeNativePossible: true, Headers: map[string]string{
						"User-Agent": "claude-cli/2.1.281 (external, cli)", name: incoming,
					}}}
				_, final := s.resolve(name, nil)
				if final.State != "unknown" {
					t.Fatalf("native-client ambiguity ignored: %+v", final)
				}
				s.last.ClaudeNativePossible = false
				_, final = s.resolve(name, nil)
				if final.Value != claudeDefaults[name] {
					t.Fatal("unconfirmed CLI cloak did not retain its known default", final)
				}
				s.last.ClaudeNativePossible = true
				s.doc = map[string]any{"upstream": map[string]any{"claude": map[string]any{"header-defaults": map[string]any{defaultFields[name]: configured}}}}
				_, final = s.resolve(name, nil)
				if final.State != "unknown" {
					t.Fatal("explicit software baseline masked native-client ambiguity", final)
				}
				s.entry["cloak"] = map[string]any{"mode": "never"}
				_, final = s.resolve(name, nil)
				if final.State != "unknown" {
					t.Fatal("never policy did not respect the host version", final)
				}
				s.entry["headers"] = map[string]any{name: "credential-value"}
				_, final = s.resolve(name, nil)
				if final.Value != "credential-value" {
					t.Fatal("credential override lost its precedence", final)
				}
			})
		}
	}
}

func TestClaudeCachedDevicePreviewRemainsUnknown(t *testing.T) {
	for _, mode := range []string{"auto", "never"} {
		s := ruleScope{family: "claude", cpaVersion: ruleVersion, observed: true, apiKey: true, entryKnown: true,
			entry: map[string]any{"fingerprint-profile": "claude-code-cli", "cloak": map[string]any{"mode": mode}},
			doc: map[string]any{"upstream": map[string]any{"claude": map[string]any{"header-defaults": map[string]any{
				"stabilize-device-profile": true, "user-agent": "configured-agent",
			}}}},
			last: requestContext{ClaudeNativePossible: true, Headers: map[string]string{"User-Agent": "claude-cli/2.1.281 (external, cli)"}}}
		for _, name := range []string{"User-Agent", "X-Stainless-Package-Version", "X-Stainless-Runtime-Version", "X-Stainless-Os", "X-Stainless-Arch"} {
			_, final := s.resolve(name, nil)
			if final.State != "unknown" {
				t.Fatalf("%s/%s predicted without native detection/cache: %+v", mode, name, final)
			}
		}
	}
}

func TestClaudeCloakEntrypointKeepsUAPreviewUncertain(t *testing.T) {
	newScope := func(entry map[string]any, globalEntrypoint string) ruleScope {
		doc := map[string]any{}
		if globalEntrypoint != "" {
			doc["upstream"] = map[string]any{"claude": map[string]any{"cloak": map[string]any{"entrypoint": globalEntrypoint}}}
		}
		return ruleScope{family: "claude", cpaVersion: ruleVersion, observed: true, entryKnown: true, doc: doc,
			entry: entry, last: requestContext{Headers: map[string]string{"User-Agent": "claude-cli/2.1.322 (external, cli)"}}}
	}
	t.Run("global sdk-cli", func(t *testing.T) {
		_, final := newScope(map[string]any{"fingerprint-profile": "claude-code-cli"}, "sdk-cli").resolve("User-Agent", nil)
		if final.State != "unknown" || !strings.Contains(final.Reason, "sdk-cli") {
			t.Fatalf("configured cloak entrypoint was not surfaced: %+v", final)
		}
	})
	t.Run("matching snapshot entrypoint", func(t *testing.T) {
		s := newScope(map[string]any{"fingerprint-profile": "claude-code-cli"}, "cli")
		_, final := s.resolve("User-Agent", nil)
		if final.State != "value" || final.Value != claudeDefaults["User-Agent"] {
			t.Fatalf("matching entrypoint should keep the known default: %+v", final)
		}
	})
	t.Run("credential entrypoint overrides global", func(t *testing.T) {
		s := newScope(map[string]any{"fingerprint-profile": "claude-code-cli", "cloak": map[string]any{"entrypoint": "cli"}}, "sdk-cli")
		_, final := s.resolve("User-Agent", nil)
		if final.State != "value" || final.Value != claudeDefaults["User-Agent"] {
			t.Fatalf("per-credential entrypoint did not win: %+v", final)
		}
	})
	t.Run("credential cloak overrides synthesized attribute", func(t *testing.T) {
		s := newScope(map[string]any{
			"fingerprint-profile": "claude-code-cli",
			"cloak":               map[string]any{"entrypoint": "cli", "mode": "always"},
			"attributes":          map[string]any{"cloak_entrypoint": "sdk-cli", "cloak_mode": "never"},
		}, "sdk-cli")
		if _, final := s.resolve("User-Agent", nil); final.State != "value" || final.Value != claudeDefaults["User-Agent"] {
			t.Fatal("resolved credential cloak settings lost precedence", final)
		}
	})
	t.Run("invalid credential entrypoint falls back to CPA default", func(t *testing.T) {
		s := newScope(map[string]any{"fingerprint-profile": "claude-code-cli", "cloak": map[string]any{"entrypoint": "sdk-py"}}, "sdk-cli")
		if _, final := s.resolve("User-Agent", nil); final.State != "value" {
			t.Fatal("invalid explicit entrypoint unexpectedly inherited the global entrypoint", final)
		}
	})
	t.Run("credential header override wins", func(t *testing.T) {
		s := newScope(map[string]any{"fingerprint-profile": "claude-code-cli", "cloak": map[string]any{"entrypoint": "sdk-cli"},
			"headers": map[string]any{"User-Agent": "credential-agent (external, cli)"}}, "")
		_, final := s.resolve("User-Agent", nil)
		if final.State != "value" || final.Value != "credential-agent (external, cli)" {
			t.Fatalf("credential header override lost precedence: %+v", final)
		}
	})
	t.Run("invalid entrypoint is ignored", func(t *testing.T) {
		_, final := newScope(map[string]any{"fingerprint-profile": "claude-code-cli"}, "sdk-py").resolve("User-Agent", nil)
		if final.State != "value" {
			t.Fatalf("invalid entrypoint changed the prediction: %+v", final)
		}
	})
}

func TestClaudeOAuthCLIProfileAlias(t *testing.T) {
	for name, entry := range map[string]map[string]any{
		"auth attribute": {"attributes": map[string]any{"fingerprint_profile": " OAuth-CLI "}},
		"auth metadata":  {"fingerprint_profile": "oauth-cli"},
		"config key":     {"fingerprint-profile": "oauth-cli"},
	} {
		t.Run(name, func(t *testing.T) {
			s := ruleScope{family: "claude", cpaVersion: ruleVersion, observed: true, entryKnown: true, entry: entry}
			const header = "X-Stainless-Package-Version"
			if _, final := s.resolve(header, nil); final.State != "value" || final.Value != claudeDefaults[header] {
				t.Fatal("CPA CLI profile alias did not select its fingerprint baseline", final)
			}
			s.entry = nil
			if _, final := s.resolve(header, nil); final.State != "absent" {
				t.Fatal("caller-owned control unexpectedly applied CLI defaults", final)
			}
		})
	}
}

func TestClaudeMissingNativePlatformWithoutDeviceStability(t *testing.T) {
	s := ruleScope{
		family: "claude", cpaVersion: ruleVersion, observed: true, apiKey: true, entryKnown: true,
		entry: map[string]any{"fingerprint-profile": "claude-code-cli"},
		doc: map[string]any{"upstream": map[string]any{"claude": map[string]any{"header-defaults": map[string]any{
			"stabilize-device-profile": false, "os": "MacOS", "arch": "arm64",
		}}}},
		last: requestContext{ClaudeNativePossible: true, Headers: map[string]string{"User-Agent": "claude-cli/2.1.321 (external, cli)"}},
	}
	for name, configured := range map[string]string{"X-Stainless-Os": "MacOS", "X-Stainless-Arch": "arm64"} {
		t.Run(name, func(t *testing.T) {
			if _, final := s.resolve(name, map[string]string{name: configured}); final.State != "unknown" || !strings.Contains(final.Reason, "运行平台") {
				t.Fatal("preview used the configured baseline as the missing native platform", final)
			}
			observed := s
			observed.last.Headers = map[string]string{name: configured}
			if _, final := observed.resolve(name, nil); final.State != "value" || final.Value != configured {
				t.Fatal("same native and configured values should agree", final)
			}
			ordinary := s
			ordinary.last.ClaudeNativePossible = false
			if _, final := ordinary.resolve(name, nil); final.State != "value" || final.Value != configured {
				t.Fatal("the non-native CLI baseline remained ambiguous", final)
			}
			override := s
			override.entry = mergeObjects(s.entry, map[string]any{"headers": map[string]any{name: "credential-value"}})
			if _, final := override.resolve(name, nil); final.State != "value" || final.Value != "credential-value" {
				t.Fatal("credential header did not override the native decision", final)
			}
		})
	}
}
