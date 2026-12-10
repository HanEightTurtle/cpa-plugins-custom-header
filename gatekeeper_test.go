package main

import (
	"net/http"
	"strings"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

func TestSemVerOrderingAndValidation(t *testing.T) {
	versions := []string{"1.0.0-alpha", "1.0.0-alpha.1", "1.0.0-alpha.beta", "1.0.0-beta", "1.0.0-beta.2", "1.0.0-beta.11", "1.0.0-rc.1", "1.0.0", "1.1.0", "2.0.0"}
	for i := 1; i < len(versions); i++ {
		a, e1 := parseVersion(versions[i-1])
		b, e2 := parseVersion(versions[i])
		if e1 != nil || e2 != nil || compareVersion(a, b) >= 0 || compareVersion(b, a) <= 0 {
			t.Fatal(versions[i-1 : i+1])
		}
	}
	a, _ := parseVersion("1.0.0+build.a")
	b, _ := parseVersion("1.0.0+build.b")
	if compareVersion(a, b) != 0 {
		t.Fatal("build metadata affects ordering")
	}
	for _, s := range []string{"1", "v1.0.0", "1.02.0", "1.0.0-01", "1.0.0+", "1.0.0-", "18446744073709551616.0.0"} {
		if _, err := parseVersion(s); err == nil {
			t.Fatalf("accepted %s", s)
		}
	}
}
func TestGateUsesOriginalIdentityAndPersists(t *testing.T) {
	e := testEngine(t)
	if err := e.saveGatekeeper(gatekeeper{CodexMinVersion: "0.160.0", ClaudeMinVersion: "2.1.280"}); err != nil {
		t.Fatal(err)
	}
	r := clientRequest("old", "sk-gate", "codex", "0.159.0")
	if out := e.before(r); !out.Terminate || out.StatusCode != 400 || !strings.Contains(string(out.ResponseBody), "upgrade_required") {
		t.Fatal("old version accepted", out)
	}
	r.RequestID = "duplicate"
	r.Headers.Add("User-Agent", "codex_cli_rs/0.160.0")
	if !e.before(r).Terminate {
		t.Fatal("duplicate UA bypassed gate")
	}
	r = clientRequest("conflict", "sk-gate", "codex", "0.160.0")
	r.Headers["Version"] = []string{"0.170.0", "not-a-version"}
	if e.before(r).Terminate {
		t.Fatal("unmanaged Version header affected UA gate")
	}
	r = clientRequest("pre", "sk-gate", "codex", "0.160.0-rc.1")
	if !e.before(r).Terminate {
		t.Fatal("prerelease accepted")
	}
	r = clientRequest("new", "sk-gate", "codex", "0.160.0")
	if out := e.before(r); out.Terminate {
		t.Fatal("valid version rejected", out)
	}
	d, err := loadDocument(e.cfg.DataPath)
	if err != nil || d.Gatekeeper.CodexMinVersion != "0.160.0" {
		t.Fatal("gate not persisted", err)
	}
}
func TestGateChecksEachRequestWithoutSessionRejectionCache(t *testing.T) {
	e := testEngine(t)
	e.doc.Gatekeeper.CodexMinVersion = "0.160.0"
	for _, tc := range []struct {
		id, version string
		reject      bool
	}{
		{"old-first", "0.150.0", true},
		{"valid-after-rejection", "0.160.0", false},
		{"old-after-success", "0.150.0", true},
		{"malformed-later", "bad", true},
		{"valid-again", "0.170.0", false},
	} {
		t.Run(tc.id, func(t *testing.T) {
			r := clientRequest(tc.id, "sk-shared-session", "codex", tc.version)
			r.Headers.Set("Upgrade", "websocket")
			r.Metadata["execution_session_id"] = "shared-session"
			out := e.before(r)
			if out.Terminate != tc.reject || tc.reject && out.StatusCode != 400 {
				t.Fatalf("gate depended on previous request: %+v", out)
			}
			e.complete(pluginapi.RequestCompletion{RequestID: r.RequestID})
		})
	}
}

func TestClientGateUsesCoreVersion(t *testing.T) {
	for _, tc := range []struct {
		name, family, ua, originator, errorCode string
	}{
		{"current codex", "codex", "Codex Desktop/0.163.0 (Mac OS 26.5.0; arm64) unknown (Codex Desktop; 26.1016.51333)", "", ""},
		{"newer codex prerelease", "codex", "Codex Desktop/0.164.0-alpha.11+build.1 (Mac OS 26.5.0; arm64)", "", ""},
		{"older codex core", "codex", "Codex Desktop/0.162.0 (Mac OS 26.5.0; arm64) unknown (Codex Desktop; 26.1016.51333)", "", "upgrade_required"},
		{"codex prerelease below stable", "codex", "Codex Desktop/0.163.0-alpha.11 (Mac OS 26.5.0; arm64)", "", "upgrade_required"},
		{"invalid codex version", "codex", "Codex Desktop/invalid", "", "invalid_fingerprint"},
		{"missing codex version", "codex", "Codex Desktop/", "", "invalid_fingerprint"},
		{"space before codex version", "codex", "Codex Desktop/ 0.163.0", "", "invalid_fingerprint"},
		{"codex originator without UA", "codex", "", "Codex Desktop", "invalid_fingerprint"},
		{"codex originator with unrelated UA", "codex", "curl/99.0.0", "Codex Desktop", "invalid_fingerprint"},
		{"current hapi codex", "codex", "hapi/0.166.0 (Debian 12.0.0; x86_64) unknown (hapi; 1)", "hapi", ""},
		{"old hapi codex", "codex", "hapi/0.162.0 (Debian 12.0.0; x86_64)", "hapi", "upgrade_required"},
		{"invalid hapi version", "codex", "hapi/invalid", "hapi", "invalid_fingerprint"},
		{"hapi originator without UA", "codex", "", "hapi", "invalid_fingerprint"},
		{"hapi originator with unrelated UA", "codex", "curl/99.0.0", "hapi", "invalid_fingerprint"},
		{"current claude desktop", "claude", "claude-cli/2.1.303 (external, claude-desktop, agent-sdk/0.3.303)", "", ""},
		{"old claude desktop", "claude", "claude-cli/2.1.302 (external, claude-desktop-3p)", "", "upgrade_required"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := testEngine(t)
			e.doc.Gatekeeper = gatekeeper{CodexMinVersion: "0.163.0", ClaudeMinVersion: "2.1.303"}
			req := clientRequest("desktop", "sk-desktop-gate", tc.family, "unused")
			req.Headers = http.Header{}
			if tc.ua != "" {
				req.Headers.Set("User-Agent", tc.ua)
			}
			if tc.originator != "" {
				req.Headers.Set("Originator", tc.originator)
			}
			out := e.before(req)
			if tc.errorCode != "" {
				if !out.Terminate || out.StatusCode != 400 || !strings.Contains(string(out.ResponseBody), tc.errorCode) || e.stats.Captured != 0 {
					t.Fatalf("desktop gate was bypassed: %+v, captured=%d", out, e.stats.Captured)
				}
			} else if out.Terminate || e.stats.Captured != 1 {
				t.Fatalf("valid desktop version not captured: %+v, captured=%d", out, e.stats.Captured)
			}
		})
	}
}
