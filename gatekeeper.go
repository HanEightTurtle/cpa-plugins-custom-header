package main

import (
	"encoding/json"
	"errors"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"unicode"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

type gatekeeper struct {
	CodexMinVersion  string `json:"codex_min_version"`
	ClaudeMinVersion string `json:"claude_min_version"`
}
type semVersion struct {
	parts [3]uint64
	pre   []string
}

var semverPattern = regexp.MustCompile(`^(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)(?:-([0-9A-Za-z-]+(?:\.[0-9A-Za-z-]+)*))?(?:\+([0-9A-Za-z-]+(?:\.[0-9A-Za-z-]+)*))?$`)

func parseVersion(s string) (semVersion, error) {
	var v semVersion
	if len(s) > 128 {
		return v, errors.New("version too long")
	}
	m := semverPattern.FindStringSubmatch(s)
	if m == nil {
		return v, errors.New("invalid semantic version")
	}
	for i := 0; i < 3; i++ {
		n, err := strconv.ParseUint(m[i+1], 10, 64)
		if err != nil {
			return v, err
		}
		v.parts[i] = n
	}
	if m[4] != "" {
		v.pre = strings.Split(m[4], ".")
		for _, p := range v.pre {
			if numeric(p) && len(p) > 1 && p[0] == '0' {
				return v, errors.New("leading zero in prerelease")
			}
		}
	}
	return v, nil
}
func numeric(s string) bool {
	if s == "" {
		return false
	}
	for _, r := range s {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}
func compareVersion(a, b semVersion) int {
	for i := 0; i < 3; i++ {
		if a.parts[i] < b.parts[i] {
			return -1
		}
		if a.parts[i] > b.parts[i] {
			return 1
		}
	}
	if len(a.pre) == 0 && len(b.pre) > 0 {
		return 1
	}
	if len(a.pre) > 0 && len(b.pre) == 0 {
		return -1
	}
	for i := 0; i < min(len(a.pre), len(b.pre)); i++ {
		x, y := a.pre[i], b.pre[i]
		if x == y {
			continue
		}
		xn, yn := numeric(x), numeric(y)
		if xn && !yn {
			return -1
		}
		if yn && !xn {
			return 1
		}
		if xn && len(x) != len(y) {
			if len(x) < len(y) {
				return -1
			}
			return 1
		}
		if x < y {
			return -1
		}
		return 1
	}
	if len(a.pre) < len(b.pre) {
		return -1
	}
	if len(a.pre) > len(b.pre) {
		return 1
	}
	return 0
}
func (g gatekeeper) validate() error {
	for _, s := range []string{g.CodexMinVersion, g.ClaudeMinVersion} {
		if s != "" {
			if _, err := parseVersion(s); err != nil {
				return opError(400, "最低版本必须是 SemVer（例如 0.160.0），留空表示不限制。")
			}
		}
	}
	return nil
}

// Recognize a family before rejecting duplicates, so duplicate UA cannot bypass
// an enabled gate. A mixed Claude/Codex identity is ambiguous and rejected.
func identifyFamily(h http.Header) (string, error) {
	families := map[string]bool{}
	for name, values := range h {
		if strings.EqualFold(name, "User-Agent") || strings.EqualFold(name, "Originator") {
			for _, v := range values {
				if f := familyOf(http.Header{http.CanonicalHeaderKey(name): {v}}); f != "" {
					families[f] = true
				}
			}
		}
	}
	if len(families) > 1 {
		return "", opError(400, "客户端标识冲突。")
	}
	for f := range families {
		return f, nil
	}
	return "", nil
}
func (g gatekeeper) check(family string, headers http.Header) error {
	minimum := g.ClaudeMinVersion
	if family == "codex" {
		minimum = g.CodexMinVersion
	}
	if minimum == "" || !validFamily(family) {
		return nil
	}
	ua := singleHeader(headers, "User-Agent")
	if ua == "" {
		return opError(400, "客户端版本缺失或 User-Agent 重复。")
	}
	// Client names can contain spaces ("Codex Desktop"). The leading product's
	// version is the core version; a later UA suffix may contain an app version.
	_, reported, ok := strings.Cut(ua, "/")
	if !ok || familyOf(http.Header{"User-Agent": {ua}}) != family {
		return opError(400, "无法识别客户端原始版本。")
	}
	if end := strings.IndexFunc(reported, unicode.IsSpace); end >= 0 {
		reported = reported[:end]
	}
	v, err := parseVersion(reported)
	if err != nil {
		return opError(400, "客户端版本不是有效 SemVer。")
	}
	minV, _ := parseVersion(minimum)
	if compareVersion(v, minV) < 0 {
		return &versionRejected{family: family, minimum: minimum}
	}
	return nil
}

type versionRejected struct{ family, minimum string }

func (v *versionRejected) Error() string {
	return v.family + " 客户端版本过低，请升级到 " + v.minimum + " 或更高版本。"
}
func rejectRequest(err error) pluginapi.RequestInterceptResponse {
	status, kind, code := 400, "invalid_request_error", "invalid_fingerprint"
	var op *operationError
	if errors.As(err, &op) {
		status = op.Status
	}
	var version *versionRejected
	if errors.As(err, &version) {
		kind, code = "client_version_deprecated", "upgrade_required"
	}
	raw, _ := json.Marshal(map[string]any{"error": map[string]string{"type": kind, "code": code, "message": err.Error()}})
	return pluginapi.RequestInterceptResponse{Terminate: true, StatusCode: status, ResponseHeaders: http.Header{"Content-Type": {"application/json"}}, ResponseBody: raw}
}
