package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"sort"
	"strings"
)

type fieldPolicy struct {
	Headers      []string `json:"headers"`
	TurnMetadata []string `json:"turn_metadata,omitempty"`
	Timezone     bool     `json:"timezone,omitempty"`
}

var allowedFields = map[string]fieldPolicy{
	"claude": {Headers: []string{"User-Agent", "X-Stainless-*"}},
	"codex":  {Headers: []string{"User-Agent", "Originator", "X-Codex-Beta-Features"}, TurnMetadata: []string{"installation_id"}, Timezone: true},
}

const maxFeatureHeaders = 64

func retiredClaudeHeader(family, name string) bool {
	return family == "claude" && (strings.EqualFold(name, "Anthropic-Beta") || strings.EqualFold(name, "X-Stainless-Async"))
}

// logHeader accepts the CPA-controlled Claude headers that are shown in logs
// but are never collected into snapshots.
func logHeader(family, name string) bool {
	return allowedHeader(family, name) || retiredClaudeHeader(family, name)
}

func allowedHeader(family, name string) bool {
	if retiredClaudeHeader(family, name) {
		return false
	}
	for _, rule := range allowedFields[family].Headers {
		if strings.HasSuffix(rule, "*") && strings.HasPrefix(strings.ToLower(name), strings.ToLower(strings.TrimSuffix(rule, "*"))) || strings.EqualFold(rule, name) {
			return true
		}
	}
	return false
}

func featureNames(family string, sets ...map[string]string) []string {
	names := map[string]bool{}
	for _, name := range allowedFields[family].Headers {
		if !strings.Contains(name, "*") {
			names[name] = true
		}
	}
	if family == "claude" {
		for name := range claudeDefaults {
			names[name] = true
		}
	}
	for _, set := range sets {
		for name := range set {
			if allowedHeader(family, name) {
				names[http.CanonicalHeaderKey(name)] = true
			}
		}
	}
	return sortedKeys(names)
}

func familyOf(headers http.Header) string {
	ua := strings.ToLower(singleHeader(headers, "User-Agent"))
	origin := strings.ToLower(singleHeader(headers, "Originator"))
	claude := strings.HasPrefix(ua, "claude-cli/") || strings.HasPrefix(ua, "claude-code/")
	// HAPI replaces both Codex identity fields with its own product name.
	codex := strings.HasPrefix(origin, "codex_") || origin == "codex desktop" || origin == "hapi"
	for _, prefix := range []string{"codex_cli_rs/", "codex_vscode/", "codex_desktop/", "codex-tui/", "codex_exec/", "codex-exec/", "codex-cli/", "codex-desktop/", "codex desktop/", "codex_atlas/", "codex_chatgpt_desktop/", "hapi/"} {
		codex = codex || strings.HasPrefix(ua, prefix)
	}
	if claude && !codex {
		return "claude"
	}
	if codex && !claude {
		return "codex"
	}
	return ""
}

// Reject ambiguous duplicate fields; do not rely on map iteration order or header casing.
func singleHeader(h http.Header, name string) string {
	var result string
	count := 0
	for key, values := range h {
		if strings.EqualFold(key, name) {
			for _, v := range values {
				result = v
				count++
			}
		}
	}
	if count != 1 {
		return ""
	}
	return strings.TrimSpace(result)
}

func filterHeaders(family string, h http.Header) (map[string]string, error) {
	out, err := filterHeaderValues(family, h)
	if err == nil && len(out) == 0 {
		err = errors.New("empty feature headers")
	}
	return out, err
}

func filterHeaderValues(family string, h http.Header) (map[string]string, error) {
	return filterHeaderValuesWith(family, h, allowedHeader)
}

func filterHeaderValuesWith(family string, h http.Header, allowed func(string, string) bool) (map[string]string, error) {
	_, ok := allowedFields[family]
	if !ok {
		return nil, errors.New("unknown client family")
	}
	out := make(map[string]string)
	names := map[string]bool{}
	for name := range h {
		if allowed(family, name) {
			names[http.CanonicalHeaderKey(name)] = true
		}
	}
	if len(names) > maxFeatureHeaders {
		return nil, opError(413, "特征头超过 64 项。")
	}
	for name := range names {
		if len(name) > 256 || strings.IndexFunc(name, func(r rune) bool { return r > 126 || r < 33 || strings.ContainsRune(`()<>@,;:\"/[]?={} `, r) }) >= 0 {
			return nil, opError(400, "特征头名称不合法。")
		}
		count := 0
		var value string
		var parts []string
		for k, values := range h {
			if strings.EqualFold(k, name) {
				for _, v := range values {
					value = v
					parts = append(parts, v)
					count++
				}
			}
		}
		if count > 1 && name != "Anthropic-Beta" {
			return nil, errors.New("duplicate feature header")
		}
		if name == "Anthropic-Beta" {
			value = strings.Join(parts, ",")
		}
		if count == 0 || strings.TrimSpace(value) == "" {
			continue
		}
		limit := 1024
		if name == "Anthropic-Beta" {
			limit = 8192
		}
		if len(value) > limit {
			return nil, opError(413, "特征头超过长度上限。")
		}
		if strings.IndexFunc(value, func(r rune) bool { return r < 32 || r == 127 }) >= 0 {
			return nil, errors.New("invalid feature header")
		}
		if name == "Anthropic-Beta" {
			value = strings.Join(betaTokens(value), ",")
		}
		out[name] = strings.TrimSpace(value)
	}
	return out, nil
}

func validFamily(family string) bool { _, ok := allowedFields[family]; return ok }
func hash(text string) string        { sum := sha256.Sum256([]byte(text)); return hex.EncodeToString(sum[:]) }
func validID(id string) bool {
	raw, err := hex.DecodeString(id)
	return err == nil && len(raw) == 32 && strings.ToLower(id) == id
}
func callerFamilyID(caller, family string) string { return hash(caller + "\x00" + family) }
func recordID(caller, family string, headers map[string]string, metadata ...map[string]string) string {
	raw, _ := json.Marshal(headers)
	if len(metadata) > 0 && len(metadata[0]) > 0 {
		extra, _ := json.Marshal(metadata[0])
		raw = append(append(raw, 0), extra...)
	}
	return hash(caller + "\x00" + family + "\x00" + string(raw))
}

func betaTokens(value string) []string {
	out := []string{}
	seen := map[string]bool{}
	for _, token := range strings.Split(value, ",") {
		token = strings.TrimSpace(token)
		if token != "" && !seen[token] {
			seen[token] = true
			out = append(out, token)
		}
	}
	return out
}

func keyLabel(scope string, headers http.Header) string {
	candidates := []string{singleHeader(headers, "Authorization"), singleHeader(headers, "X-Api-Key"), singleHeader(headers, "X-Goog-Api-Key")}
	for _, candidate := range candidates {
		if len(candidate) > 7 && strings.EqualFold(candidate[:7], "Bearer ") {
			candidate = strings.TrimSpace(candidate[7:])
		}
		if len(candidate) > 8 && hash("cli-proxy-api:caller-scope:v1\x00"+candidate) == scope {
			return "••••" + candidate[len(candidate)-4:]
		}
	}
	return "key:" + scope[:12]
}

func cloneHeaders(in map[string]string) map[string]string {
	out := make(map[string]string, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}
func httpHeaders(in map[string]string) http.Header {
	out := make(http.Header, len(in))
	for k, v := range in {
		out.Set(k, v)
	}
	return out
}
func sortedKeys[T any](m map[string]T) []string {
	keys := make([]string, 0, len(m))
	for key := range m {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}
