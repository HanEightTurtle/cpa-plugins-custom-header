package main

import (
	"net/http"
	"strings"
)

// clientClass identifies the calling product. It is independent of the
// identity set applied to the channel: Family says what we impersonate, the
// class says who is calling. Classification is UA-first; Originator only
// covers requests without a recognizable UA. Duplicate header values count as
// unknown here and are rejected by identifyFamily when they are ambiguous.
type clientClass string

const (
	classUnknown      clientClass = "unknown"
	classClaudeCode   clientClass = "claude-code"
	classCodexTUI     clientClass = "codex-tui"
	classCodexExec    clientClass = "codex-exec"
	classCodexDesktop clientClass = "codex-desktop"
	classCodexVSCode  clientClass = "codex-vscode"
	classCodexAtlas   clientClass = "codex-atlas"
	classHAPI         clientClass = "hapi"
	classDSH          clientClass = "dsh"
)

type classPrefix struct {
	prefix string
	class  clientClass
}

// Ordered specific-first. Prefixes are disjoint today, but ordering keeps a
// future shared prefix from shadowing a narrower client.
var classPrefixes = []classPrefix{
	{"claude-cli/", classClaudeCode},
	{"claude-code/", classClaudeCode},
	{"hapi/", classHAPI},
	{"codex_desktop/", classCodexDesktop},
	{"codex-desktop/", classCodexDesktop},
	{"codex desktop/", classCodexDesktop},
	{"codex_vscode/", classCodexVSCode},
	{"codex_exec/", classCodexExec},
	{"codex-exec/", classCodexExec},
	{"codex_atlas/", classCodexAtlas},
	{"codex_chatgpt_desktop/", classCodexAtlas},
	{"codex_cli_rs/", classCodexTUI},
	{"codex-tui/", classCodexTUI},
	{"codex-cli/", classCodexTUI},
	{"deepseek-harness/", classDSH},
}

// classify derives the caller class from the inbound request alone. It never
// changes identifyFamily's family or ambiguity decision.
func classify(headers http.Header) clientClass {
	ua := strings.ToLower(singleHeader(headers, "User-Agent"))
	if ua != "" {
		for _, rule := range classPrefixes {
			if strings.HasPrefix(ua, rule.prefix) {
				return rule.class
			}
		}
	}
	return classifyOriginator(strings.ToLower(singleHeader(headers, "Originator")))
}

// classifyOriginator is the UA-less fallback. Official clients set Originator
// to their product token; Codex defaults to codex_cli_rs.
func classifyOriginator(origin string) clientClass {
	switch {
	case origin == "":
		return classUnknown
	case origin == "hapi":
		return classHAPI
	case origin == "codex desktop" || origin == "codex_desktop" || origin == "codex-desktop":
		return classCodexDesktop
	case origin == "codex_exec" || origin == "codex-exec":
		return classCodexExec
	case origin == "codex_vscode":
		return classCodexVSCode
	case origin == "codex_atlas" || origin == "codex_chatgpt_desktop":
		return classCodexAtlas
	case origin == "codex-tui" || strings.HasPrefix(origin, "codex_"):
		return classCodexTUI
	}
	return classUnknown
}

// family is the identity set this class natively speaks.
func (c clientClass) family() string {
	switch c {
	case classClaudeCode:
		return "claude"
	case classCodexTUI, classCodexExec, classCodexDesktop, classCodexVSCode, classCodexAtlas, classHAPI:
		return "codex"
	default:
		return ""
	}
}

// needsCodexFill reports whether the caller lacks a native Codex identity and
// therefore needs synthesized turn metadata. It keeps the former
// Context.Family != "codex" decision while making the caller class explicit.
func (c clientClass) needsCodexFill() bool {
	return c.family() != "codex"
}

// identityPlan returns the synthesis table for this class. Official Codex
// classes keep their own members; harness/unknown classes get the full fill.
// Official traffic returns the zero plan, so it never pays for synthesis.
func (c clientClass) identityPlan() identityPlan {
	if !c.needsCodexFill() {
		return identityPlan{}
	}
	return identityPlan{
		Identity:           sourceDerive,
		Runtime:            sourceDerive,
		Timing:             sourceDerive,
		Model:              sourceDerive,
		Session:            c.sessionPolicy(),
		BodyClientMetadata: true,
		CompanionHeaders:   true,
	}
}

// label is the human-facing name used by logs and the management page.
func (c clientClass) label() string {
	switch c {
	case classClaudeCode:
		return "Claude Code"
	case classCodexTUI:
		return "Codex TUI"
	case classCodexExec:
		return "Codex exec"
	case classCodexDesktop:
		return "Codex Desktop"
	case classCodexVSCode:
		return "Codex VS Code"
	case classCodexAtlas:
		return "Codex Atlas"
	case classHAPI:
		return "HAPI"
	case classDSH:
		return "DSH"
	default:
		return "未知客户端"
	}
}
