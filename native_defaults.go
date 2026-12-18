package main

// Parameter snapshot from official CPA. Updating these defaults does not change
// minimumCPAVersion or restrict which newer host versions may use the plugin.
// v8.1.31 was reviewed against the official release: the Claude User-Agent
// baseline advanced to 2.1.351; the other Claude and Codex fingerprint
// defaults are unchanged from v8.1.29.
const ruleVersion = "8.1.31"
const codexDefaultUA = "codex-tui/0.154.0 (Mac OS 26.5.2; arm64) iTerm.app/3.6.11 (codex-tui; 0.154.0)"
const codexDefaultOriginator = "codex-tui"

var claudeDefaults = map[string]string{
	"User-Agent":                  "claude-cli/2.1.351 (external, cli)",
	"X-Stainless-Package-Version": "0.128.0", "X-Stainless-Runtime-Version": "v26.12.1",
	"X-Stainless-Os": "MacOS", "X-Stainless-Arch": "arm64", "X-Stainless-Lang": "js",
	"X-Stainless-Runtime": "node", "X-Stainless-Timeout": "600", "X-Stainless-Retry-Count": "0",
}

// The comparison baseline is the bundled parameter snapshot, not mutable CPA
// settings or a prediction of a particular route's outgoing headers.
func builtinValue(family, name string) headerValue {
	var text string
	if family == "claude" {
		text = claudeDefaults[name]
	} else if family == "codex" {
		switch name {
		case "User-Agent":
			text = codexDefaultUA
		case "Originator":
			text = codexDefaultOriginator
		}
	}
	if text != "" {
		return value(text, "CPA "+ruleVersion+" 内置默认值")
	}
	return absent("没有对应的固定内置默认值。")
}
