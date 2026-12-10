package main

import (
	"net/http"
	"testing"
)

func TestClassifyClients(t *testing.T) {
	for _, tc := range []struct {
		name   string
		ua     string
		origin string
		want   clientClass
	}{
		{"codex default originator", "codex_cli_rs/0.175.0 (Darwin 25.0.0; arm64) iTerm.app/3.6.11", "", classCodexTUI},
		{"codex tui", "codex-tui/0.154.0 (Mac OS 26.5.2; arm64) iTerm.app/3.6.11", "", classCodexTUI},
		{"codex exec underscore", "codex_exec/0.175.0 (Linux 6.8.0; x86_64)", "", classCodexExec},
		{"codex exec hyphen", "codex-exec/0.175.0 (Linux 6.8.0; x86_64)", "", classCodexExec},
		{"codex desktop", "codex_desktop/0.175.0 (Mac OS 26.5.2; arm64)", "", classCodexDesktop},
		{"codex desktop legacy", "Codex Desktop/0.163.0-alpha.11 (Mac OS 26.5.0; arm64) unknown (Codex Desktop; 26.1016.51333)", "", classCodexDesktop},
		{"codex vscode", "codex_vscode/0.175.0 (Linux 6.8.0; x86_64)", "", classCodexVSCode},
		{"codex atlas", "codex_atlas/0.175.0 (Linux 6.8.0; x86_64)", "", classCodexAtlas},
		{"codex chatgpt desktop", "codex_chatgpt_desktop/0.175.0 (Linux 6.8.0; x86_64)", "", classCodexAtlas},
		{"hapi", "hapi/0.166.0 (Debian 12.0.0; x86_64) unknown (hapi; 1)", "", classHAPI},
		{"claude", "claude-cli/2.1.321 (external, cli)", "", classClaudeCode},
		{"claude desktop code", "claude-cli/2.1.303 (external, claude-desktop, agent-sdk/0.3.303)", "", classClaudeCode},
		{"dsh", "deepseek-harness/0.2.2-rc.5 (+https://github.com/deepseek-ai/deepseek-harness)", "", classDSH},
		{"dsh launch suffix", "deepseek-harness/0.2.2-rc.5 (+https://github.com/deepseek-ai/deepseek-harness) dsh-profile/web", "", classDSH},
		{"unknown", "curl/8.5.0", "", classUnknown},
		{"originator hapi", "", "hapi", classHAPI},
		{"originator codex exec", "", "codex_exec", classCodexExec},
		{"originator codex desktop", "", "Codex Desktop", classCodexDesktop},
		{"originator codex default", "", "codex_cli_rs", classCodexTUI},
		{"originator hapi lookalike", "curl/8.5.0", "hapi-helper", classUnknown},
		{"originator unknown", "curl/8.5.0", "some-agent", classUnknown},
	} {
		t.Run(tc.name, func(t *testing.T) {
			headers := http.Header{}
			if tc.ua != "" {
				headers.Set("User-Agent", tc.ua)
			}
			if tc.origin != "" {
				headers.Set("Originator", tc.origin)
			}
			if got := classify(headers); got != tc.want {
				t.Fatalf("classify(%q, %q) = %q, want %q", tc.ua, tc.origin, got, tc.want)
			}
		})
	}
}

func TestClientClassFamilyAndFill(t *testing.T) {
	for _, tc := range []struct {
		class  clientClass
		family string
		fill   bool
	}{
		{classClaudeCode, "claude", true},
		{classCodexTUI, "codex", false},
		{classCodexExec, "codex", false},
		{classCodexDesktop, "codex", false},
		{classCodexVSCode, "codex", false},
		{classCodexAtlas, "codex", false},
		{classHAPI, "codex", false},
		{classDSH, "", true},
		{classUnknown, "", true},
	} {
		if got := tc.class.family(); got != tc.family {
			t.Errorf("%s family = %q, want %q", tc.class, got, tc.family)
		}
		if got := tc.class.needsCodexFill(); got != tc.fill {
			t.Errorf("%s needsCodexFill = %t, want %t", tc.class, got, tc.fill)
		}
		if tc.class.label() == "" {
			t.Errorf("%s has no label", tc.class)
		}
	}
	if classDSH.label() != "DSH" {
		t.Fatalf("DSH label = %q", classDSH.label())
	}
}

// DSH is a caller class, not a family: familyOf must keep returning "" so the
// gatekeeper and Applied map keep their claude/codex semantics.
func TestFamilyOfLeavesDSHUnrecognized(t *testing.T) {
	ua := "deepseek-harness/0.2.2-rc.5 (+https://github.com/deepseek-ai/deepseek-harness)"
	if got := familyOf(http.Header{"User-Agent": {ua}}); got != "" {
		t.Fatalf("familyOf(DSH) = %q, want empty", got)
	}
	if got := classify(http.Header{"User-Agent": {ua}}); got != classDSH {
		t.Fatalf("classify(DSH) = %q, want %q", got, classDSH)
	}
}

// An official Codex caller must keep its own turn metadata: only DSH-like
// callers get the synthesized identity members.
func TestOfficialCodexSkipsFill(t *testing.T) {
	e := testEngine(t)
	key := "sk-official-codex"
	e.before(clientRequest("capture", key, "codex", "0.155.0"))
	applyRecord(t, e, observed(e, key, "codex"))

	req := clientRequest("official", key, "codex", "0.155.0")
	if out := e.before(req); out.Terminate {
		t.Fatalf("official request rejected: %s", out.ResponseBody)
	}
	headers := after(e, req, "o")
	turn := parseTurnHeader(t, headers)
	if turn["session_id"] != nil || turn["thread_id"] != nil {
		t.Fatalf("official codex request was filled: %v", turn)
	}
	if headers.Get("Thread-Id") != "" || headers.Get("X-Codex-Window-Id") != "" {
		t.Fatalf("official codex request gained companion identity headers: %v", headers)
	}
}
