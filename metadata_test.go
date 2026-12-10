package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

func TestMetadataProjectionAndBytePreservingRewrite(t *testing.T) {
	turn := `{ "installation_id":"live", "sandbox":"none", "sandbox_mode":"old", "workspaces":{"/a/demo":{"latest_git_commit_hash":"abc","has_changes":false},"D:\\b\\demo":{"state":1e20}},"unrelated":[1, 2] }`
	client := `{"x-codex-installation-id":"live","x-codex-turn-metadata":` + string(jsonString(turn)) + `,"untouched":1e+30}`
	body := []byte("{\n  \"model\":\"test\", \"input\": [ {\"text\":\"X-Codex-Turn-Metadata\"} ], \"client_metadata\":" + client + ", \"tools\" : [1e+10, 9007199254740993], \"stream\":true\n}")
	h := http.Header{turnHeader: {turn}}
	m, err := inspectMetadata(h, body)
	if err != nil {
		t.Fatal(err)
	}
	if len(m.projection) != 1 || m.projection["installation_id"] != "live" {
		t.Fatal(m.projection)
	}
	headers, rewritten, err := m.rewrite(map[string]string{"installation_id": "snapshot"}, true, "windows", "alice")
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(rewritten, []byte(`"tools" : [1e+10, 9007199254740993]`)) || !bytes.Contains(rewritten, []byte(`"input": [ {"text":"X-Codex-Turn-Metadata"} ]`)) || !bytes.Contains(rewritten, []byte(`"untouched":1e+30`)) {
		t.Fatalf("business JSON was reserialized: %s", rewritten)
	}
	again, err := inspectMetadata(headers, rewritten)
	if err != nil {
		t.Fatal(err)
	}
	if again.projection["installation_id"] != "snapshot" || again.header.fields["sandbox"] != "none" || again.bodyTurn.fields["sandbox"] != "none" || *again.mirror != "snapshot" {
		t.Fatal("snapshot/mirror mismatch")
	}
	if string(again.header.object.values["sandbox_mode"]) != `"old"` || string(again.bodyTurn.object.values["sandbox_mode"]) != `"old"` {
		t.Fatal("unmanaged sandbox_mode changed")
	}
	for name := range again.header.workspaces.values {
		if !strings.HasPrefix(name, `C:\Users\alice\Documents\demo-`) {
			t.Fatal("workspace path", name)
		}
	}
	if len(again.header.workspaces.values) != 2 || !bytes.Contains(again.header.object.raw, []byte(`"unrelated":[1, 2]`)) {
		t.Fatal("lost workspace or unknown JSON")
	}
}

func TestSandboxModeIsUnmanaged(t *testing.T) {
	for _, raw := range []string{`"old"`, `""`, `null`, `1e+30`, `true`, `{ "future": [1, 2] }`, `["future", null]`, `"escaped\nvalue"`} {
		t.Run(raw, func(t *testing.T) {
			turn := `{ "sandbox_mode": ` + raw + `, "unknown": 9007199254740993 }`
			for _, inBody := range []bool{false, true} {
				header, bodyTurn := turn, `{"sandbox_mode":"different"}`
				if inBody {
					header, bodyTurn = bodyTurn, header
				}
				body := []byte(`{"client_metadata":{"x-codex-turn-metadata":` + string(jsonString(bodyTurn)) + `}}`)
				m, err := inspectMetadata(http.Header{turnHeader: {header}}, body)
				if err != nil {
					t.Fatal("unmanaged member rejected", err)
				}
				for _, applied := range []bool{false, true} {
					for _, platform := range []string{"", "windows", "macos", "linux"} {
						h, rewritten, err := m.rewrite(nil, applied, platform, "developer")
						if err != nil || h.Get(turnHeader) != header || rewritten != nil {
							t.Fatalf("unmanaged JSON changed (inBody=%v, applied=%v, platform=%q): %v, %s, %s", inBody, applied, platform, err, h.Get(turnHeader), rewritten)
						}
					}
				}
				projection, _ := json.Marshal(projectDerived(m))
				if len(m.projection) != 0 || bytes.Contains(projection, []byte("sandbox_mode")) {
					t.Fatal("unmanaged member entered a projection", string(projection))
				}
			}
		})
	}
}

func TestSandboxModeAcrossConfigurationLifecycle(t *testing.T) {
	e, _, auth := nativeFixtureEngine(t, `{}`)
	for _, state := range []string{"unapplied", "applied", "empty", "disabled"} {
		switch state {
		case "applied":
			saveConfiguration(t, e, auth, codexDraft("codex_cli_rs/0.170.0"))
		case "empty":
			saveConfiguration(t, e, auth, configurationDraft{Family: "codex", Headers: map[string]string{}})
		case "disabled":
			if _, err := e.nativeMutate(auth, "disable", "", "codex"); err != nil {
				t.Fatal(err)
			}
		}
		req := clientRequest(state, "sk-unmanaged", "codex", "0.170.0")
		header := `{"sandbox_mode":{"state":"` + state + `"}}`
		req.Headers.Set(turnHeader, header)
		req.Body = []byte(`{"client_metadata":{"x-codex-turn-metadata":"{\"sandbox_mode\":null}"},"untouched":1e+30}`)
		if out := e.before(req); out.Terminate {
			t.Fatal(state, string(out.ResponseBody))
		}
		req.Metadata["selected_auth_id"] = testConfigKeyID("codex")
		out := e.after(req)
		if state == "applied" {
			if out.Terminate || out.Headers.Get(turnHeader) != header || out.Body != nil {
				t.Fatal("unmanaged request changed", state, out)
			}
		} else if out.Terminate || len(out.Headers) != 0 || len(out.ClearHeaders) != 0 || out.Body != nil {
			t.Fatal("unapplied request changed", state, out)
		}
		e.complete(pluginapi.RequestCompletion{RequestID: req.RequestID})
		if len(e.doc.Records) != 1 {
			t.Fatal("sandbox_mode affected snapshot identity")
		}
		for _, last := range e.doc.Latest {
			if last.Rewrite != nil {
				t.Fatal("unmanaged member reported as rewritten", last.Rewrite)
			}
		}
	}
	e.flush()
	raw, err := os.ReadFile(e.cfg.DataPath)
	if err != nil || bytes.Contains(raw, []byte("sandbox_mode")) {
		t.Fatal("unmanaged member persisted", err)
	}
}
func TestMetadataRejectsMalformedOrConflictingTargets(t *testing.T) {
	for _, tc := range []struct {
		name, header, body string
		status             int
	}{
		{"invalid header", `{`, "", 400}, {"array", `[]`, "", 400}, {"duplicate", `{"sandbox":"a","sandbox":"b"}`, "", 400},
		{"duplicate unmanaged member", `{"sandbox_mode":"a","sandbox_mode":0}`, "", 400},
		{"wrong member", `{"installation_id":12}`, "", 400}, {"null member", `{"sandbox":null}`, "", 400},
		{"wrong workspaces", `{"workspaces":[]}`, "", 400}, {"workspace value", `{"workspaces":{"/a":null}}`, "", 400},
		{"wrong client", `{}`, `{"client_metadata":null}`, 400}, {"object string", `{}`, `{"client_metadata":{"x-codex-turn-metadata":{}}}`, 400},
		{"duplicate root", `{}`, `{"client_metadata":{},"client_metadata":{}}`, 400},
		{"conflict", `{"installation_id":"a"}`, `{"client_metadata":{"x-codex-installation-id":"b"}}`, 400},
		{"size", `{"x":"` + strings.Repeat("a", maxMetadataSize) + `"}`, "", 413},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := inspectMetadata(http.Header{turnHeader: {tc.header}}, []byte(tc.body))
			if err == nil || rejectRequest(err).StatusCode != tc.status {
				t.Fatalf("err=%v", err)
			}
		})
	}
	_, err := inspectMetadata(http.Header{turnHeader: {"{}", "{}"}}, nil)
	if err == nil {
		t.Fatal("duplicate header accepted")
	}
	m, err := inspectMetadata(http.Header{turnHeader: {`{"sandbox":"seccomp"}`}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	_, _, err = m.rewrite(nil, true, "", "developer")
	if err == nil || rejectRequest(err).StatusCode != 422 {
		t.Fatal("unknown OS accepted")
	}
}
func TestMetadataAbsentTargetsAndPathPrivacy(t *testing.T) {
	selectedOnly, err := inspectMetadata(http.Header{turnHeader: {`{"sandbox":"none"}`}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := selectedOnly.rewrite(nil, true, "", "developer"); err != nil {
		t.Fatal("preserving none does not need platform inference", err)
	}
	if credentialWorkspaceUser(map[string]any{"label": "Alice <alice@example.com>"}, "") != "alice" || credentialWorkspaceUser(nil, "codex-bob@example.com.json") != "bob" {
		t.Fatal("credential email fallbacks")
	}
	m, err := inspectMetadata(http.Header{}, []byte(`{"input": [ 1 ],"client_metadata":{"unrelated":true}}`))
	if err != nil {
		t.Fatal(err)
	}
	h, b, err := m.rewrite(map[string]string{"installation_id": "selected"}, true, "linux", "developer")
	if err != nil || len(h) != 0 || b != nil {
		t.Fatal("invented optional fields", err)
	}
	e := testEngine(t)
	for i, workspace := range []string{"/private/a", "/private/b"} {
		r := clientRequest(string(rune('a'+i)), "sk-meta", "codex", "0.160.0")
		r.Headers.Set("Version", string(rune('a'+i)))
		r.Headers.Set(turnHeader, `{"installation_id":"same","sandbox":"sandbox-`+string(rune('a'+i))+`","workspaces":{"`+workspace+`":{"latest_git_commit_hash":"PRIVATE_HASH"}}}`)
		if got := e.before(r); got.Terminate {
			t.Fatalf("rejected: %s", got.ResponseBody)
		}
	}
	if len(e.doc.Records) != 1 {
		t.Fatal("workspaces or sandbox influenced content identity")
	}
	e.flush()
	raw, err := os.ReadFile(e.cfg.DataPath)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(raw, []byte("private")) || bytes.Contains(raw, []byte("PRIVATE_HASH")) || bytes.Contains(raw, []byte("workspaces")) || bytes.Contains(raw, []byte("sandbox")) || bytes.Contains(raw, []byte(`"Version"`)) {
		t.Fatal("raw metadata persisted")
	}
}
func TestMetadataUsesAppliedOSAndStopsWhenDisabled(t *testing.T) {
	for _, tc := range []struct{ os, targetOS, inputOS, sandbox, workspace string }{
		{"windows", "Windows 11", "Linux", "windows_sandbox", `C:\Users\alice\Documents\demo`},
		{"linux", "Linux", "Windows 11", "seccomp", "/home/alice/Documents/demo"},
		{"macos", "Mac OS X", "Linux", "seatbelt", "/Users/alice/Documents/demo"},
	} {
		t.Run(tc.os, func(t *testing.T) {
			e := testEngine(t)
			capture := clientRequest("capture", "sk-sandbox", "codex", "0.160.0")
			capture.Headers.Set("User-Agent", "codex_cli_rs/0.160.0 ("+tc.targetOS+"; x86_64)")
			capture.Headers.Set(turnHeader, `{"installation_id":"chosen","sandbox":"none"}`)
			e.before(capture)
			selected := observed(e, "sk-sandbox", "codex")
			for _, stage := range []string{"unapplied", "applied", "disabled"} {
				applied := stage == "applied"
				if applied {
					applyRecord(t, e, selected)
				} else if stage == "disabled" {
					if err := e.mutate("disable", nil, "codex"); err != nil {
						t.Fatal(err)
					}
				}
				calls := 0
				e.credential = func(string) (map[string]any, error) {
					calls++
					if !applied {
						t.Fatal("unapplied metadata read the credential")
					}
					return map[string]any{"email": "alice@example.com"}, nil
				}
				for _, sandbox := range []string{"windows_sandbox", "seccomp", "seatbelt", "none"} {
					r := clientRequest(stage+sandbox, "sk-sandbox", "codex", "0.170.0")
					r.Headers.Set("User-Agent", "codex_cli_rs/0.170.0 ("+tc.inputOS+"; x86_64)")
					turn := `{"installation_id":"live","sandbox":"` + sandbox + `","workspaces":{"/private/demo":{"latest_git_commit_hash":"KEEP_HASH","has_changes":true}},"other":1e+30}`
					r.Headers.Set(turnHeader, turn)
					r.Headers.Set("Version", "unmanaged-value")
					r.Body = []byte(`{"client_metadata":{"x-codex-installation-id":"live","x-codex-turn-metadata":` + string(jsonString(turn)) + `},"input":[1e+30]}`)
					if out := e.before(r); out.Terminate {
						t.Fatal(string(out.ResponseBody))
					}
					r.Metadata["selected_auth_index"] = "o"
					out := e.after(r)
					if out.Terminate {
						t.Fatal(string(out.ResponseBody))
					}
					body := r.Body
					if out.Body != nil {
						body = out.Body
					}
					merged := r.Headers.Clone()
					for _, name := range out.ClearHeaders {
						merged.Del(name)
					}
					for name, values := range out.Headers {
						merged[name] = values
					}
					m, err := inspectMetadata(merged, body)
					if err != nil || m.header == nil || m.bodyTurn == nil || m.mirror == nil {
						t.Fatal("metadata missing", err)
					}
					wantSandbox, wantID, wantWorkspace := sandbox, "live", "/private/demo"
					if applied {
						wantID, wantWorkspace = "chosen", tc.workspace
						if sandbox != "none" {
							wantSandbox = tc.sandbox
						}
					}
					for _, turn := range []*turnData{m.header, m.bodyTurn} {
						if turn.fields["sandbox"] != wantSandbox || turn.fields["installation_id"] != wantID || len(turn.workspaces.values) != 1 || string(turn.workspaces.values[wantWorkspace]) != `{"latest_git_commit_hash":"KEEP_HASH","has_changes":true}` {
							t.Fatalf("%s/%s wrong metadata: %s", stage, sandbox, turn.object.raw)
						}
					}
					if *m.mirror != wantID || !bytes.Contains(body, []byte(`"input":[1e+30]`)) {
						t.Fatal("mirror or body changed")
					}
					if !applied && (len(out.Headers) != 0 || len(out.ClearHeaders) != 0 || out.Body != nil) {
						t.Fatal("unapplied fields changed")
					}
					if out.Headers.Get("Version") != "" || containsString(out.ClearHeaders, "Version") {
						t.Fatal("plugin modified unmanaged Version")
					}
					result := e.pending[r.RequestID].Context.Rewrite
					if applied {
						if result == nil || result.Platform != tc.os || result.Sandbox != wantSandbox || result.Workspaces != 1 {
							t.Fatal("incorrect automatic result", result)
						}
					} else if result != nil {
						t.Fatal("unapplied fields reported as rewritten", result)
					}
					e.complete(pluginapi.RequestCompletion{RequestID: r.RequestID})
					e.flush()
					if _, err := loadDocument(e.cfg.DataPath); err != nil {
						t.Fatal("result did not survive reload", err)
					}
				}
				if applied && calls != 4 || !applied && calls != 0 {
					t.Fatal("unexpected credential reads", calls)
				}
			}
			if len(e.doc.Records) != 2 {
				t.Fatal("sandbox or workspace changed record identity")
			}
		})
	}
}

func TestMetadataPlatformRequirementsAndSandboxConflicts(t *testing.T) {
	for _, tc := range []struct {
		name, header, bodyTurn, platform string
		applied                          bool
		status                           int
	}{
		{"missing", `{}`, `{}`, "", true, 0},
		{"none", `{"sandbox":"none"}`, `{"sandbox":"none"}`, "", true, 0},
		{"unknown OS sandbox", `{"sandbox":"seccomp"}`, `{"sandbox":"seccomp"}`, "", true, 422},
		{"unknown OS workspace", `{"sandbox":"none","workspaces":{"/a/demo":{}}}`, `{}`, "", true, 422},
		{"unapplied unknown OS", `{"sandbox":"seccomp","workspaces":{"/a/demo":{}}}`, `{"sandbox":"none"}`, "", false, 0},
		{"unapplied mode remains untouched", `{"sandbox_mode":"old"}`, `{}`, "", false, 0},
		{"header none conflict", `{"sandbox":"none"}`, `{"sandbox":"seccomp"}`, "linux", true, 400},
		{"body none conflict", `{"sandbox":"seccomp"}`, `{"sandbox":"none"}`, "linux", true, 400},
		{"different enabled backends", `{"sandbox":"seccomp"}`, `{"sandbox":"windows_sandbox"}`, "macos", true, 0},
		{"body only", `{}`, `{"sandbox":"seccomp"}`, "macos", true, 0},
		{"header only", `{"sandbox":"seccomp"}`, `{}`, "macos", true, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := []byte(`{"client_metadata":{"x-codex-turn-metadata":` + string(jsonString(tc.bodyTurn)) + `}}`)
			m, err := inspectMetadata(http.Header{turnHeader: {tc.header}}, body)
			if err != nil {
				t.Fatal(err)
			}
			h, rewritten, err := m.rewrite(nil, tc.applied, tc.platform, "developer")
			if tc.status != 0 {
				if err == nil || rejectRequest(err).StatusCode != tc.status {
					t.Fatalf("expected %d, got %v", tc.status, err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if rewritten != nil {
				body = rewritten
			}
			got, err := inspectMetadata(h, body)
			if err != nil {
				t.Fatal(err)
			}
			for i, turn := range []*turnData{got.header, got.bodyTurn} {
				original := []*turnData{m.header, m.bodyTurn}[i]
				want, present := original.fields["sandbox"]
				if tc.applied && present && want != "none" {
					want = "seatbelt"
				}
				if turn.fields["sandbox"] != want || len(turn.fields) != len(original.fields) {
					t.Fatal("changed absent or preserved member", turn.fields)
				}
			}
		})
	}
	// No edits means the original JSON string encoding is preserved as well.
	body := []byte(`{"client_metadata":{"x-codex-turn-metadata":"{\"sandbox\":\"n\\u006fne\"}"}}`)
	m, err := inspectMetadata(nil, body)
	if err != nil {
		t.Fatal(err)
	}
	if _, rewritten, err := m.rewrite(nil, true, "", "developer"); err != nil || rewritten != nil {
		t.Fatal("none was reserialized", err)
	}
}

func TestEngineMetadataUsesSelectedCredential(t *testing.T) {
	e := testEngine(t)
	e.credential = func(string) (map[string]any, error) { return map[string]any{"email": "alice@example.com"}, nil }
	r := clientRequest("apply", "sk-metadata-credential", "codex", "0.160.0")
	r.Headers.Set("User-Agent", "codex_cli_rs/0.160.0 (Linux; x86_64)")
	r.Headers.Set(turnHeader, `{"installation_id":"chosen","sandbox":"none"}`)
	e.before(r)
	selected := observed(e, "sk-metadata-credential", "codex")
	applyRecord(t, e, selected)
	next := clientRequest("next", "sk-metadata-credential", "codex", "0.160.0")
	next.Headers.Set(turnHeader, `{"installation_id":"original","sandbox":"other","workspaces":{"C:\\dev\\project":{"has_changes":true}}}`)
	e.before(next)
	next.Metadata = map[string]any{"selected_auth_index": "o"}
	out := e.after(next)
	if out.Terminate {
		t.Fatalf("rejected %s", out.ResponseBody)
	}
	if !strings.Contains(out.Headers.Get(turnHeader), `/home/alice/Documents/project`) || !strings.Contains(out.Headers.Get(turnHeader), `"installation_id":"chosen"`) {
		t.Fatal(out.Headers)
	}
}
func TestRequestCallbacksProcessEveryRequestBody(t *testing.T) {
	e := testEngine(t)
	capture := clientRequest("capture", "sk-callbacks", "codex", "0.160.0")
	capture.Headers.Set("User-Agent", "codex_cli_rs/0.160.0 (Linux; x86_64)")
	capture.Headers.Set(turnHeader, `{"installation_id":"chosen"}`)
	capture.Body = []byte(`{"instructions":"<environment_context><timezone>Asia/Tokyo</timezone></environment_context>"}`)
	if out := e.before(capture); out.Terminate {
		t.Fatal(out)
	}
	applyRecord(t, e, observed(e, "sk-callbacks", "codex"))
	e.complete(pluginapi.RequestCompletion{RequestID: capture.RequestID})
	for _, tc := range []struct {
		id, session string
		upgrade     bool
	}{
		{"http", "", false},
		{"first", "session", true},
		{"second", "session", true},
		{"without-handshake-id", "", true},
	} {
		t.Run(tc.id, func(t *testing.T) {
			r := clientRequest(tc.id, "sk-callbacks", "codex", "0.170.0 (Windows 11)")
			r.SourceFormat = "codex"
			if tc.upgrade {
				r.Headers.Set("Upgrade", "websocket")
			}
			if tc.session != "" {
				r.Metadata["execution_session_id"] = tc.session
			}
			turn := `{"installation_id":` + string(jsonString(tc.id)) + `,"sandbox":"windows_sandbox","sandbox_mode":"old","workspaces":{"/old/project":{"private":"keep"}}}`
			r.Headers.Set(turnHeader, turn)
			r.Body = []byte(`{"instructions":"<environment_context><timezone>UTC</timezone></environment_context>","client_metadata":{"x-codex-turn-metadata":` + string(jsonString(turn)) + `,"x-codex-installation-id":` + string(jsonString(tc.id)) + `},"untouched":1e+30}`)
			captured := e.stats.Captured
			if out := e.before(r); out.Terminate || e.stats.Captured != captured+1 {
				t.Fatal("request not independently collected", out)
			}
			r.Metadata["selected_auth_index"] = "o"
			out := e.after(r)
			if out.Terminate || len(out.Body) == 0 || !bytes.Contains(out.Body, []byte(`"untouched":1e+30`)) {
				t.Fatal("request body not rewritten safely", out)
			}
			m, err := inspectMetadata(out.Headers, out.Body)
			if err != nil || m.header == nil || m.bodyTurn == nil || m.mirror == nil || *m.mirror != "chosen" {
				t.Fatal("metadata rewrite missing", err, string(out.Body))
			}
			for _, turn := range []*turnData{m.header, m.bodyTurn} {
				if turn.fields["installation_id"] != "chosen" || turn.fields["sandbox"] != "seccomp" || string(turn.object.values["sandbox_mode"]) != `"old"` || turn.workspaces.values["/home/developer/Documents/project"] == nil {
					t.Fatal("metadata rules not applied", turn)
				}
			}
			if inspectTimezone(m.bodyRoot, "codex").capturedZone() != "Asia/Tokyo" {
				t.Fatal("timezone not applied", string(out.Body))
			}
			e.complete(pluginapi.RequestCompletion{RequestID: r.RequestID})
			last := e.doc.Latest[callerFamilyID(capture.Metadata["caller_scope"].(string), "codex")]
			if last.RequestID != r.RequestID || last.Attempts != 1 {
				t.Fatal("latest observation not updated", last)
			}
			observation, ok := e.derived.get(last)
			if !ok || observation.Output == nil || observation.Output.Body.Sandbox == nil || *observation.Output.Body.Sandbox != "seccomp" || observation.TimeOutput == nil || observation.TimeOutput.Timezone.Value != "Asia/Tokyo" {
				t.Fatal("body observation not retained", observation)
			}
		})
	}
}

func TestRequestCallbacksValidateBodiesWithoutSessionCache(t *testing.T) {
	e := testEngine(t)
	for _, tc := range []struct {
		id, body string
		after    bool
		reject   bool
	}{
		{"invalid-before", "NOT JSON", false, true},
		{"valid-after-before-rejection", `{}`, false, false},
		{"invalid-after", `{"client_metadata":null}`, true, false},
		{"valid-after-after-rejection", `{}`, true, false},
		{"conflict-later", `{"client_metadata":{"x-codex-installation-id":"different"}}`, false, true},
	} {
		t.Run(tc.id, func(t *testing.T) {
			r := clientRequest(tc.id, "sk-validation", "codex", "0.160.0")
			r.Headers.Set("Upgrade", "websocket")
			r.Headers.Set(turnHeader, `{"installation_id":"original"}`)
			r.Metadata["execution_session_id"] = "session"
			r.Body = []byte(tc.body)
			if tc.after {
				r.Body = []byte(`{}`)
			}
			out := e.before(r)
			if tc.after {
				if out.Terminate {
					t.Fatal("valid before request rejected", out)
				}
				r.Body = []byte(tc.body)
				r.Metadata["selected_auth_index"] = "o"
				out = e.after(r)
			}
			if out.Terminate != tc.reject || tc.reject && out.StatusCode != 400 {
				t.Fatal("validation depended on session history", out)
			}
			e.complete(pluginapi.RequestCompletion{RequestID: r.RequestID})
		})
	}
}

func testFill() *codexFill {
	start := time.UnixMilli(1796888798710).UTC()
	fill := &codexFill{
		Plan:         classDSH.identityPlan(),
		Installation: "stable-install",
		Session:      "e8a5f10e-c6f5-4195-8463-eb169bef93fd",
		Flavor:       "tui",
		Model:        "gpt-6.2-sol",
		Effort:       "xhigh",
		StartedAt:    start,
		Workspace:    "/home/developer/Documents/workspace",
	}
	fill.TurnID = uuidV7At(start, "turn")
	fill.ContextWindow = uuidV5("window")
	return fill
}

func TestMismatchedClientCompletesStableIdentity(t *testing.T) {
	fill := testFill()
	responses := []byte(`{"model":"test","input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"hi"}]}]}`)

	m, err := inspectMetadata(http.Header{}, responses)
	if err != nil {
		t.Fatal(err)
	}
	headers, updates, err := m.rewriteUpdatesWith(nil, true, fill, "linux", "developer")
	if err != nil {
		t.Fatal(err)
	}
	turn := headers.Get(turnHeader)
	for _, want := range []string{
		`"installation_id":"stable-install"`,
		`"session_id":"e8a5f10e-c6f5-4195-8463-eb169bef93fd"`,
		`"thread_id":"e8a5f10e-c6f5-4195-8463-eb169bef93fd"`,
		`"window_id":"e8a5f10e-c6f5-4195-8463-eb169bef93fd:0"`,
		`"window_number":0`,
		`"agent_name":"/root"`,
		`"request_kind":"turn"`,
		`"history_initialization":"new"`,
		`"thread_source":"user"`,
		`"turn_trigger":"user"`,
		`"sandbox":"none"`,
		`"sandbox_mode":"danger-full-access"`,
		`"analytics_enabled":false`,
		`"model":"gpt-6.2-sol"`,
		`"reasoning_effort":"xhigh"`,
		`"workspaces":{"/home/developer/Documents/workspace":{"has_changes":false}}`,
		`"workspace_kind":"projectless"`,
	} {
		if !strings.Contains(turn, want) {
			t.Fatalf("turn metadata missing %s: %s", want, turn)
		}
	}
	if fill.TurnID == "" || !strings.Contains(turn, `"turn_id":"`+fill.TurnID+`"`) || !strings.Contains(turn, `"root_turn_id":"`+fill.TurnID+`"`) {
		t.Fatalf("turn ids not shared: %s", turn)
	}
	if len(updates) != 1 {
		t.Fatalf("missing body completion: %v", updates)
	}
	rewritten := m.bodyRoot.patch(updates)
	again, err := inspectMetadata(headers, rewritten)
	if err != nil {
		t.Fatal(err)
	}
	if again.projection["installation_id"] != "stable-install" || again.mirror == nil || *again.mirror != "stable-install" || again.bodyTurn == nil {
		t.Fatalf("incomplete body metadata: %s", rewritten)
	}
	if again.bodyTurn.object.raw == nil || string(again.bodyTurn.object.raw) != turn {
		t.Fatalf("body turn metadata differs from header: %s", rewritten)
	}
	if again.bodyTurn.fields["installation_id"] != "stable-install" {
		t.Fatalf("body members wrong: %v", again.bodyTurn.fields)
	}

	chat := []byte(`{"model":"test","messages":[{"role":"user","content":"hi"}]}`)
	chatInput, err := inspectMetadata(http.Header{}, chat)
	if err != nil {
		t.Fatal(err)
	}
	headers, updates, err = chatInput.rewriteUpdatesWith(nil, true, fill, "linux", "developer")
	if err != nil {
		t.Fatal(err)
	}
	if headers.Get(turnHeader) != turn || updates != nil {
		t.Fatalf("chat body should remain untouched: %q %v", headers.Get(turnHeader), updates)
	}

	// A Codex client that already sent a container keeps its own members and only
	// gains the ones it lacks.
	partial, err := inspectMetadata(http.Header{turnHeader: {`{"sandbox":"none","custom":"keep"}`}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	headers, updates, err = partial.rewriteUpdatesWith(nil, true, fill, "linux", "developer")
	if err != nil {
		t.Fatal(err)
	}
	merged := headers.Get(turnHeader)
	if !strings.Contains(merged, `"installation_id":"stable-install"`) || !strings.Contains(merged, `"custom":"keep"`) || updates != nil {
		t.Fatalf("existing turn metadata not completed: %q %v", merged, updates)
	}

	// Matched Codex clients keep the original "never invent" behaviour.
	headers, updates, err = chatInput.rewriteUpdatesWith(nil, true, nil, "linux", "developer")
	if err != nil {
		t.Fatal(err)
	}
	if headers.Get(turnHeader) != "" || updates != nil {
		t.Fatalf("matched-client behaviour changed: %q %v", headers.Get(turnHeader), updates)
	}
}

func TestSynthesizedTurnMetadataIsDeterministic(t *testing.T) {
	start := time.UnixMilli(1796888798710).UTC()
	first := uuidV7At(start, "turn\x00req-1\x00session")
	second := uuidV7At(start, "turn\x00req-1\x00session")
	other := uuidV7At(start, "turn\x00req-2\x00session")
	if first != second || first == other {
		t.Fatalf("turn id is not deterministic per request: %s %s %s", first, second, other)
	}
	if !isUUID(first) || first[14] != '7' {
		t.Fatalf("turn id is not UUIDv7 shaped: %s", first)
	}
	if a, b := uuidV5("window\x00s"), uuidV5("window\x00s"); a != b || !isUUID(a) || a[14] != '5' {
		t.Fatalf("window id is not stable UUIDv5: %s %s", a, b)
	}
	for _, raw := range []string{"session-e8a5f10e-c6f5-4195-8463-eb169bef93fd", "e8a5f10e-c6f5-4195-8463-eb169bef93fd", "SESSION-E8A5F10E-C6F5-4195-8463-EB169BEF93FD"} {
		if got := normalizeSession(raw); got != "e8a5f10e-c6f5-4195-8463-eb169bef93fd" {
			t.Fatalf("session normalization %q -> %q", raw, got)
		}
	}
	if got := normalizeSession("custom-session-name"); !isUUID(got) {
		t.Fatalf("non-uuid session not normalized to a uuid: %q", got)
	}
}

func TestResponsesLiteDetection(t *testing.T) {
	lite := []byte(`{"input":[{"type":"additional_tools","role":"developer","tools":[]}],"model":"gpt-6.2-sol"}`)
	standard := []byte(`{"input":[{"type":"message","role":"user","content":"hi"}],"tools":[{"type":"function","name":"x"}]}`)
	for raw, want := range map[string]bool{string(lite): true, string(standard): false, `{"model":"test"}`: false} {
		root, err := parseObject([]byte(raw))
		if err != nil {
			t.Fatal(err)
		}
		if got := responsesLiteBody(&root); got != want {
			t.Fatalf("lite=%v want %v for %s", got, want, raw)
		}
	}
	fill := testFill()
	fill.Lite = true
	headers := fill.headers()
	if headers["X-Openai-Internal-Codex-Responses-Lite"] != "true" || headers["X-Codex-Exclude"] != "tools,usage.attribution" || headers["Thread-Id"] != fill.Session {
		t.Fatalf("lite headers wrong: %v", headers)
	}
	fill.Lite = false
	if _, ok := fill.headers()["X-Codex-Exclude"]; ok {
		t.Fatal("non-lite request must not advertise lite flags")
	}
}

func TestCodexFillFollowsSnapshotFlavorAndPlatform(t *testing.T) {
	body := []byte(`{"model":"gpt-6.2-sol","input":"hi","reasoning":{"effort":"low"}}`)
	build := func(ua string) *codexFill {
		t.Helper()
		record := record{Headers: map[string]string{"User-Agent": ua}, TurnMetadata: map[string]string{"installation_id": "install-1"}}
		req := pluginapi.RequestInterceptRequest{
			RequestID: "req-1", Model: "gpt-6.2-sol",
			Headers: http.Header{"Session-Id": {"session-e8a5f10e-c6f5-4195-8463-eb169bef93fd"}},
			Body:    body,
		}
		m, err := inspectMetadata(req.Headers, req.Body)
		if err != nil {
			t.Fatal(err)
		}
		fill := buildCodexFill(classDSH.identityPlan(), record, req, m, requestContext{CallerID: "caller"}, time.UnixMilli(1796888798710), "developer")
		if fill == nil {
			t.Fatal("fill not built")
		}
		if fill.Session != "e8a5f10e-c6f5-4195-8463-eb169bef93fd" || fill.Effort != "low" || fill.Model != "gpt-6.2-sol" {
			t.Fatalf("session/model not derived: %+v", fill)
		}
		return fill
	}
	contains := func(fill *codexFill, want string) bool {
		return strings.Contains(string(marshalMembers(fill.turnMembers())), want)
	}

	desktop := build("Codex Desktop/0.173.0-alpha.4.1 (Windows 10.0.22631; x86_64) unknown (Codex Desktop; 26.1103.32239)")
	if desktop.Flavor != "desktop" || desktop.Workspace != "" || !contains(desktop, `"turn_trigger":"composer"`) ||
		!contains(desktop, `"analytics_enabled":true`) || !contains(desktop, `"client_type":"desktop_app"`) {
		t.Fatalf("desktop flavor wrong: %+v", desktop)
	}

	hapi := build("hapi/0.175.0 (Debian 12.0.0; x86_64) unknown (hapi; 1)")
	if hapi.Flavor != "hapi" || contains(hapi, `"thread_source"`) || !contains(hapi, `"turn_trigger":"queue"`) {
		t.Fatalf("hapi flavor wrong: %+v", hapi)
	}

	tui := build("codex-tui/0.170.0 (Mac OS 26.5.0; arm64) Apple_Terminal/470.2 (codex-tui; 0.170.0)")
	if tui.Flavor != "tui" || tui.Workspace != "/Users/developer/Documents/workspace" ||
		!contains(tui, `"workspace_kind":"projectless"`) || !contains(tui, `"thread_source":"user"`) {
		t.Fatalf("tui flavor wrong: %+v", tui)
	}
}

func TestCodexFillUsesInboundThreadID(t *testing.T) {
	record := record{Headers: map[string]string{"User-Agent": "codex-tui/0.170.0"}, TurnMetadata: map[string]string{"installation_id": "install-1"}}
	req := pluginapi.RequestInterceptRequest{
		RequestID: "req-thread", Model: "gpt-6.2-sol",
		Headers: http.Header{"Thread-Id": {"e8a5f10e-c6f5-4195-8463-eb169bef93fd"}},
		Body:    []byte(`{"input":"hi"}`),
	}
	m, err := inspectMetadata(req.Headers, req.Body)
	if err != nil {
		t.Fatal(err)
	}
	fill := buildCodexFill(classDSH.identityPlan(), record, req, m, requestContext{CallerID: "caller"}, time.UnixMilli(1796888798710), "developer")
	if fill == nil || fill.Session != "e8a5f10e-c6f5-4195-8463-eb169bef93fd" {
		t.Fatalf("inbound Thread-Id not used: %+v", fill)
	}
	if fill.headers()["Thread-Id"] != fill.Session {
		t.Fatalf("thread header diverges from session: %v", fill.headers())
	}
}
