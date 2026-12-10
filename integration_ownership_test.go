//go:build integration

package main

import (
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

type officialFixture struct {
	base, upstream, managementKey, clientKey string
	client                                   *http.Client
	request                                  func(string, string, string, []byte, http.Header) (int, []byte)
	modelRequest                             func(string, string, bool, http.Header) http.Header
	readSeen                                 func() http.Header
	wsFrames                                 <-chan []byte
}

func (f officialFixture) config(t *testing.T) (map[string]any, http.Header) {
	t.Helper()
	req, _ := http.NewRequest(http.MethodGet, f.base+"/v8/management/config", nil)
	req.Header.Set("Authorization", "Bearer "+f.managementKey)
	resp, err := f.client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil || resp.StatusCode != 200 {
		t.Fatal("cannot read fixture configuration", resp.StatusCode, err)
	}
	doc, err := decodeConfig(raw)
	if err != nil {
		t.Fatal(err)
	}
	return doc, resp.Header
}

func (f officialFixture) editConfig(t *testing.T, edit func(map[string]any)) {
	t.Helper()
	doc, headers := f.config(t)
	edit(doc)
	raw, _ := json.Marshal(doc)
	if code, body := f.request("PUT", "/v8/management/config", f.managementKey, raw, http.Header{"If-Match": {headers.Get("ETag")}}); code != 200 {
		t.Fatalf("fixture config edit: %d %s", code, body)
	}
}

func (f officialFixture) mutate(t *testing.T, action string, data any) {
	t.Helper()
	raw, _ := json.Marshal(data)
	if code, body := f.request("POST", managementBase+"/"+action, f.managementKey, raw, nil); code != 200 {
		t.Fatalf("%s: %d %s", action, code, body)
	}
}

func fixtureKey(doc map[string]any, family string, groupIndex int) map[string]any {
	group := object(nestedValue(doc, "api-keys", family).([]any)[groupIndex])
	return object(group["keys"].([]any)[0])
}

func checkOfficialConfigurationOwnership(t *testing.T, f officialFixture) {
	t.Helper()
	credentialCodex := map[string]any{"User-Agent": "credential-codex-ua", "Originator": "credential-origin", "X-Codex-Beta-Features": "credential-beta"}
	credentialClaude := map[string]any{"User-Agent": "credential-claude-ua", "X-Stainless-Package-Version": "9.8.7"}
	f.editConfig(t, func(doc map[string]any) {
		fixtureKey(doc, "codex", 0)["headers"] = copyObject(credentialCodex)
		fixtureKey(doc, "codex", 1)["headers"] = copyObject(credentialCodex)
		fixtureKey(doc, "claude", 0)["headers"] = copyObject(credentialClaude)
	})
	operatorConfig, _ := f.config(t)
	inbound := http.Header{"User-Agent": {"codex_cli_rs/0.170.0 (Windows 11; x86_64)"}, "Originator": {"codex_vscode"}, "X-Codex-Beta-Features": {"incoming-beta"}}
	var sent http.Header
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); {
		sent = f.modelRequest("/v1/responses", "fixture-codex", false, inbound)
		if sent.Get("X-Codex-Beta-Features") == "credential-beta" {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if sent.Get("User-Agent") != codexDefaultUA || sent.Get("Originator") != codexDefaultOriginator || sent.Get("X-Codex-Beta-Features") != "credential-beta" {
		t.Fatal("default Codex cloaking/custom-header precedence changed", sent)
	}
	draft := codexDraft("codex_cli_rs/0.199.0 (Linux; x86_64)")
	f.mutate(t, "apply", draft)
	f.mutate(t, "apply", configurationDraft{Family: "claude", Headers: map[string]string{"User-Agent": "claude-cli/2.1.999", "X-Stainless-Package-Version": "0.120.0"}})
	for _, stream := range []bool{false, true} {
		for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); {
			sent = f.modelRequest("/v1/responses", "fixture-codex", stream, inbound)
			if sent.Get("Originator") == "credential-origin" {
				break
			}
			time.Sleep(50 * time.Millisecond)
		}
		for name, want := range credentialCodex {
			if sent.Get(name) != want {
				t.Fatalf("credential Codex header %s changed: %q", name, sent.Get(name))
			}
		}
		claudeInput := http.Header{"User-Agent": {"claude-cli/2.1.281 (external, cli)"}}
		sent = f.modelRequest("/v1/messages", "fixture-claude", stream, claudeInput)
		for name, want := range credentialClaude {
			if sent.Get(name) != want {
				t.Fatalf("credential Claude header %s changed: %q", name, sent.Get(name))
			}
		}
	}

	// A fresh WebSocket handshake must retain the same credential precedence.
	wsHeaders := inbound.Clone()
	wsHeaders.Set("Authorization", "Bearer "+f.clientKey)
	ws, resp, err := websocket.DefaultDialer.Dial(strings.Replace(f.base, "http://", "ws://", 1)+"/v1/responses", wsHeaders)
	if err != nil {
		if resp != nil {
			resp.Body.Close()
		}
		t.Fatal(err)
	}
	defer ws.Close()
	ws.SetReadDeadline(time.Now().Add(10 * time.Second))
	if err := ws.WriteJSON(map[string]any{"type": "response.create", "model": "fixture-ws", "input": []any{map[string]string{"role": "user", "content": "hi"}}}); err != nil {
		t.Fatal(err)
	}
	for {
		_, raw, err := ws.ReadMessage()
		if err != nil {
			t.Fatal(err)
		}
		var event struct{ Type string }
		json.Unmarshal(raw, &event)
		if event.Type == "error" {
			t.Fatalf("credential WS request: %s", raw)
		}
		if event.Type == "response.completed" {
			break
		}
	}
	sent = f.readSeen()
	for name, want := range credentialCodex {
		if sent.Get(name) != want {
			t.Fatalf("credential WS header %s changed: %q", name, sent.Get(name))
		}
	}
	select {
	case <-f.wsFrames:
	case <-time.After(5 * time.Second):
		t.Fatal("credential WS frame missing")
	}
	ws.Close()

	// The newly added key was never part of the native application plan.
	f.editConfig(t, func(doc map[string]any) {
		keys := object(doc["api-keys"])
		keys["codex"] = append(keys["codex"].([]any), map[string]any{
			"name": "fixture-added", "base-url": f.upstream,
			"models": []any{map[string]any{"name": "gpt-5", "alias": "fixture-added"}},
			"keys":   []any{map[string]any{"api-key": "sk-added-fixture-only"}},
		})
	})
	ready := false
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); {
		code, raw := f.request("GET", "/v1/models", f.clientKey, nil, nil)
		if code == 200 && strings.Contains(string(raw), `"fixture-added"`) {
			ready = true
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if !ready {
		t.Fatal("new fixture key/model was not registered")
	}
	for _, stream := range []bool{false, true} {
		sent = f.modelRequest("/v1/responses", "fixture-added", stream, inbound)
		for name, want := range draft.Headers {
			if sent.Get(name) != want {
				t.Fatalf("new key missed %s fallback: %q", name, sent.Get(name))
			}
		}
	}
	active, _ := f.config(t)
	for family, want := range map[string]map[string]any{"codex": credentialCodex, "claude": credentialClaude} {
		if !sameStoredJSON(fixtureKey(active, family, 0)["headers"], want) {
			t.Fatal("application changed credential headers in the CPA config", family)
		}
	}
	// Include the operator's new key in the baseline expected after disabling.
	groups := nestedValue(active, "api-keys", "codex").([]any)
	object(operatorConfig["api-keys"])["codex"] = append(nestedValue(operatorConfig, "api-keys", "codex").([]any), groups[len(groups)-1])
	for _, family := range []string{"claude", "codex"} {
		f.mutate(t, "disable", map[string]string{"family": family})
	}
	restored, _ := f.config(t)
	if !sameStoredJSON(restored, operatorConfig) {
		t.Fatal("disable changed user-owned headers, a newly added key, or the original defaults")
	}
	t.Log("Configuration ownership: credential headers retained over HTTP/SSE/WS; newly added API key receives snapshot UA and Beta")
	checkOfficialClaudeSoftwarePreview(t, f)
}

func checkOfficialClaudeSoftwarePreview(t *testing.T, f officialFixture) {
	t.Helper()
	f.editConfig(t, func(doc map[string]any) {
		key := fixtureKey(doc, "claude", 0)
		delete(key, "headers")
		key["fingerprint-profile"] = "claude-code-cli"
		delete(object(nestedValue(doc, "upstream", "claude", "header-defaults")), "package-version")
	})
	// Keep this software tuple newer than the bundled CPA fingerprint baseline.
	headers := http.Header{
		"User-Agent": {"claude-cli/2.1.322 (external, cli)"}, "X-App": {"cli"}, "Anthropic-Beta": {"claude-code-20250219"}, "Anthropic-Version": {"2023-06-01"},
		"X-Stainless-Package-Version": {"0.129.0"}, "X-Stainless-Runtime-Version": {"v26.13.0"}, "X-Stainless-Os": {"Linux"}, "X-Stainless-Arch": {"x64"},
	}
	identity, _ := json.Marshal(map[string]string{"device_id": strings.Repeat("a", 64), "account_uuid": "", "session_id": "11111111-1111-4111-8111-111111111111"})
	body, _ := json.Marshal(map[string]any{"model": "fixture-claude", "max_tokens": 16, "messages": []any{map[string]string{"role": "user", "content": "hi"}}, "metadata": map[string]string{"user_id": string(identity)}})
	want := headers.Get("X-Stainless-Package-Version")
	apps := []string{"cli", "cli-bg"}
	for _, app := range apps {
		headers.Set("X-App", app)
		var sent http.Header
		for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); {
			code, raw := f.request("POST", "/v1/messages", f.clientKey, body, headers)
			if code == 503 && strings.Contains(string(raw), "auth_not_found:") {
				time.Sleep(50 * time.Millisecond)
				continue
			}
			if code != 200 {
				t.Fatalf("native Claude request: %d %s", code, raw)
			}
			sent = f.readSeen()
			if sent.Get("X-Stainless-Package-Version") == want {
				break
			}
			time.Sleep(50 * time.Millisecond)
		}
		if sent.Get("X-Stainless-Package-Version") != want || sent.Get("X-Stainless-Retry-Count") != "0" {
			t.Fatal("unexpected native Claude software policy", sent)
		}
		_, raw := f.request("GET", managementBase+"/records", f.managementKey, nil, nil)
		var listing struct{ Records []record }
		if json.Unmarshal(raw, &listing) != nil {
			t.Fatal("cannot read native Claude source")
		}
		var source string
		for _, r := range listing.Records {
			if r.Family == "claude" && r.Headers["User-Agent"] == headers.Get("User-Agent") && r.Headers["X-Stainless-Package-Version"] == headers.Get("X-Stainless-Package-Version") {
				source = r.ID
				break
			}
		}
		if source == "" {
			t.Fatal("native Claude source missing")
		}
		draft, _ := json.Marshal(configurationDraft{Family: "claude", Headers: map[string]string{"User-Agent": headers.Get("User-Agent")}, SourceRecordID: source})
		code, raw := f.request("POST", managementBase+"/preview", f.managementKey, draft, nil)
		var preview previewDocument
		if code != 200 || json.Unmarshal(raw, &preview) != nil {
			t.Fatalf("native Claude preview: %d %s", code, raw)
		}
		prediction := rowFor(t, preview, "X-Stainless-Package-Version").Final
		if prediction.State != "unknown" {
			t.Fatalf("preview claimed an unsupported software result: actual=%q preview=%+v", want, prediction)
		}
		t.Logf("Native Claude software: CPA %s X-App=%s sends %s, preview state=%s", preview.CPAVersion, app, want, prediction.State)
	}
	checkOfficialClaudeNeverBaseline(t, f, headers, body)
	checkOfficialClaudeCloakEntrypoint(t, f, headers, body)
}

func checkOfficialClaudeCloakEntrypoint(t *testing.T, f officialFixture, headers http.Header, body []byte) {
	t.Helper()
	f.editConfig(t, func(doc map[string]any) {
		key := fixtureKey(doc, "claude", 0)
		delete(key, "cloak")
		key["fingerprint-profile"] = "claude-code-cli"
		claude := object(nestedValue(doc, "upstream", "claude"))
		defaults := object(claude["header-defaults"])
		defaults["user-agent"] = "claude-cli/2.1.322 (external, cli)"
		defaults["stabilize-device-profile"] = false
		claude["cloak"] = map[string]any{"entrypoint": "sdk-cli"}
	})
	incoming := headers.Clone()
	incoming.Del("X-App")
	var sent http.Header
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); {
		code, raw := f.request("POST", "/v1/messages", f.clientKey, body, incoming)
		if code == 503 && strings.Contains(string(raw), "auth_not_found:") {
			time.Sleep(50 * time.Millisecond)
			continue
		}
		if code != 200 {
			t.Fatalf("Claude cloak entrypoint request: %d %s", code, raw)
		}
		sent = f.readSeen()
		if strings.Contains(sent.Get("User-Agent"), "(external, sdk-cli)") {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if !strings.Contains(sent.Get("User-Agent"), "(external, sdk-cli)") {
		t.Fatalf("CPA did not apply the configured cloak entrypoint: %v", sent)
	}
	_, raw := f.request("GET", managementBase+"/records", f.managementKey, nil, nil)
	var listing struct{ Records []record }
	if json.Unmarshal(raw, &listing) != nil {
		t.Fatal("cannot read cloak entrypoint source")
	}
	var source string
	for _, r := range listing.Records {
		if r.Family == "claude" && r.Headers["User-Agent"] == incoming.Get("User-Agent") {
			source = r.ID
			break
		}
	}
	if source == "" {
		t.Fatal("cloak entrypoint source missing")
	}
	draft, _ := json.Marshal(configurationDraft{Family: "claude", Headers: map[string]string{"User-Agent": incoming.Get("User-Agent")}, SourceRecordID: source})
	code, raw := f.request("POST", managementBase+"/preview", f.managementKey, draft, nil)
	var preview previewDocument
	if code != 200 || json.Unmarshal(raw, &preview) != nil {
		t.Fatalf("cloak entrypoint preview: %d %s", code, raw)
	}
	prediction := rowFor(t, preview, "User-Agent").Final
	if prediction.State != "unknown" || !strings.Contains(prediction.Reason, "sdk-cli") {
		t.Fatalf("preview did not surface the configured cloak entrypoint: %+v", prediction)
	}
	t.Logf("Claude cloak entrypoint: CPA %s sent %q, preview state=%s", preview.CPAVersion, sent.Get("User-Agent"), prediction.State)
}

func checkOfficialClaudeNeverBaseline(t *testing.T, f officialFixture, headers http.Header, body []byte) {
	t.Helper()
	f.editConfig(t, func(doc map[string]any) {
		fixtureKey(doc, "claude", 0)["cloak"] = map[string]any{"mode": "never"}
		object(nestedValue(doc, "upstream", "claude"))["header-defaults"] = map[string]any{
			"user-agent":      "claude-cli/2.1.280 (external, cli)",
			"package-version": "0.120.0", "runtime-version": "v26.4.0",
			"os": "MacOS", "arch": "arm64", "stabilize-device-profile": true,
		}
	})
	for _, tc := range []struct {
		name, pkg, runtime, wantPkg, wantRuntime string
	}{
		{"newer caller software", "0.128.0", "v26.5.0", "0.128.0", "v26.5.0"},
		{"configured fallback", "0.80.0", "", "0.120.0", "v26.4.0"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			incoming := headers.Clone()
			incoming.Set("X-Stainless-Package-Version", tc.pkg)
			if tc.runtime == "" {
				incoming.Del("X-Stainless-Runtime-Version")
			} else {
				incoming.Set("X-Stainless-Runtime-Version", tc.runtime)
			}
			var sent http.Header
			for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); {
				code, raw := f.request("POST", "/v1/messages", f.clientKey, body, incoming)
				if code == 503 && strings.Contains(string(raw), "auth_not_found:") {
					time.Sleep(50 * time.Millisecond)
					continue
				}
				if code != 200 {
					t.Fatalf("Claude never request: %d %s", code, raw)
				}
				sent = f.readSeen()
				if sent.Get("X-Stainless-Package-Version") == tc.wantPkg && sent.Get("X-Stainless-Runtime-Version") == tc.wantRuntime {
					break
				}
				time.Sleep(50 * time.Millisecond)
			}
			if sent.Get("X-Stainless-Package-Version") != tc.wantPkg || sent.Get("X-Stainless-Runtime-Version") != tc.wantRuntime {
				t.Fatalf("Claude never did not validate against the configured baseline: %v", sent)
			}
			if sent.Get("User-Agent") != incoming.Get("User-Agent") || sent.Get("X-Stainless-Os") != "Linux" || sent.Get("X-Stainless-Arch") != "x64" {
				t.Fatalf("Claude never pinned a confirmed caller to the cached device profile: %v", sent)
			}
		})
	}
}

func checkOfficialClaudeHelperHeaders(t *testing.T, f officialFixture) {
	t.Helper()
	want := map[string]string{"User-Agent": "claude-cli/2.1.280 (external, cli)", "X-Stainless-Timeout": "777", "X-Stainless-Future": "snapshot"}
	f.mutate(t, "apply", configurationDraft{Family: "claude", Headers: want})
	headers := http.Header{
		"User-Agent": {"claude-cli/2.1.322 (external, cli)"}, "Anthropic-Version": {"2023-06-01"},
		"X-Stainless-Timeout": {"25"}, "X-Stainless-Future": {"current"},
	}
	// CPA estimates tokens locally for custom gateways. Header behavior on
	// count_tokens is checked directly at the interceptor in lifecycle_test.go.
	countBody := []byte(`{"model":"fixture-claude","messages":[{"role":"user","content":"hi"}]}`)
	code, raw := f.request("POST", "/v1/messages/count_tokens", f.clientKey, countBody, headers)
	var count struct {
		Input int `json:"input_tokens"`
	}
	if code != 200 || json.Unmarshal(raw, &count) != nil || count.Input <= 0 {
		t.Fatalf("Claude local count_tokens: %d %s", code, raw)
	}
	helperBody := []byte(`{"model":"fixture-claude","max_tokens":1,"messages":[{"role":"user","content":"quota"}]}`)
	code, raw = f.request("POST", "/v1/messages", f.clientKey, helperBody, headers)
	if code != 200 {
		t.Fatalf("Claude helper: %d %s", code, raw)
	}
	helper := f.readSeen()
	for name := range want {
		if helper.Get(name) != headers.Get(name) {
			t.Fatalf("Claude helper received snapshot %s: %+v", name, helper)
		}
	}
	sent := f.modelRequest("/v1/messages", "fixture-claude", false, headers.Clone())
	for name, value := range want {
		if sent.Get(name) != value {
			t.Fatalf("ordinary Claude request lost %s: %+v", name, sent)
		}
	}
	f.mutate(t, "disable", map[string]string{"family": "claude"})
}
