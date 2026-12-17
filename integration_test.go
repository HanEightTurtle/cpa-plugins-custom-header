//go:build integration

package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

// This test starts an isolated official CPA binary. All model traffic terminates
// at local fake upstreams; no production config, account, or API key is used.
func TestOfficialCPA(t *testing.T) {
	binary := os.Getenv("CPA_BIN")
	if binary == "" {
		t.Skip("set CPA_BIN to official CPA v8.1.20 or newer")
	}
	binary, err := filepath.Abs(binary)
	if err != nil {
		t.Fatal(err)
	}
	plugin, err := filepath.Abs("bin/custom-header.so")
	if err != nil {
		t.Fatal(err)
	}
	if _, err = os.Stat(plugin); err != nil {
		t.Fatal("run make build first")
	}
	root := t.TempDir()
	type upstreamRequest struct {
		headers http.Header
		body    []byte
	}
	seen := make(chan upstreamRequest, 32)
	seenWSFrames := make(chan []byte, 32)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/models" {
			w.Header().Set("Content-Type", "application/json")
			io.WriteString(w, `{"data":[]}`)
			return
		}
		if websocket.IsWebSocketUpgrade(r) {
			seen <- upstreamRequest{headers: r.Header.Clone()}
			upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
			conn, err := upgrader.Upgrade(w, r, nil)
			if err != nil {
				return
			}
			defer conn.Close()
			conn.SetReadDeadline(time.Now().Add(20 * time.Second))
			for {
				_, frame, err := conn.ReadMessage()
				if err != nil {
					return
				}
				seenWSFrames <- frame
				for _, event := range codexFixtureEvents() {
					if conn.WriteMessage(websocket.TextMessage, []byte(event)) != nil {
						return
					}
				}
			}
		}
		raw, _ := io.ReadAll(r.Body)
		seen <- upstreamRequest{headers: r.Header.Clone(), body: raw}
		if strings.Contains(r.URL.Path, "messages") {
			var body struct {
				Stream bool `json:"stream"`
			}
			json.Unmarshal(raw, &body)
			if body.Stream {
				w.Header().Set("Content-Type", "text/event-stream")
				for _, event := range claudeFixtureEvents() {
					var kind struct {
						Type string `json:"type"`
					}
					json.Unmarshal([]byte(event), &kind)
					fmt.Fprintf(w, "event: %s\ndata: %s\n\n", kind.Type, event)
				}
			} else {
				w.Header().Set("Content-Type", "application/json")
				io.WriteString(w, `{"id":"msg_fixture","type":"message","role":"assistant","model":"claude-sonnet-4-5","content":[{"type":"text","text":"ok"}],"stop_reason":"end_turn","usage":{"input_tokens":1,"output_tokens":1}}`)
			}
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		for _, event := range codexFixtureEvents() {
			fmt.Fprintf(w, "data: %s\n\n", event)
		}
	}))
	defer upstream.Close()
	port := freePort(t)
	base := fmt.Sprintf("http://127.0.0.1:%d", port)
	pluginDir := filepath.Join(root, "plugins")
	os.MkdirAll(pluginDir, 0700)
	input, err := os.ReadFile(plugin)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(pluginDir, "custom-header.so"), input, 0700); err != nil {
		t.Fatal(err)
	}
	const managementKey = "integration-management-only"
	const clientKey = "sk-integration-client-only"
	configPath := filepath.Join(root, "config.yaml")
	cfg := fmt.Sprintf(`server:
  host: "127.0.0.1"
  port: %d
management:
  secret-key: %q
  disable-control-panel: true
  disable-auto-update-panel: true
access:
  api-keys: [%q]
oauth:
  auth-dir: %q
  providers:
    codex:
      header-defaults:
        user-agent: "old-native-agent"
        beta-features: "old-native-beta"
upstream:
  claude:
    header-defaults:
      package-version: "9.9.9"
api-keys:
  claude:
    - name: fixture-claude
      base-url: %q
      models:
        - name: claude-sonnet-4-5
          alias: fixture-claude
      keys:
        - api-key: sk-upstream-claude-only
  codex:
    - name: fixture-codex
      base-url: %q
      models:
        - name: gpt-5
          alias: fixture-codex
      keys:
        - api-key: sk-upstream-codex-only
          disable-codex-cloaking: false
    - name: fixture-websocket
      base-url: %q
      models:
        - name: gpt-5.1
          alias: fixture-ws
      keys:
        - api-key: sk-upstream-websocket-only
          websockets: true
observability:
  logs:
    request-log: true
plugins:
  enabled: true
  dir: %q
  configs:
    custom-header:
      enabled: true
      data_path: %q
      management_base_url: %q
`, port, managementKey, clientKey, filepath.Join(root, "auth"), upstream.URL, upstream.URL, upstream.URL, pluginDir, filepath.Join(root, "headers.json"), base)
	if err := os.WriteFile(configPath, []byte(cfg), 0600); err != nil {
		t.Fatal(err)
	}
	logFile, err := os.Create(filepath.Join(root, "cpa.log"))
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(binary, "-config", configPath, "-local-model")
	cmd.Dir = root
	cmd.Stdout = logFile
	cmd.Stderr = logFile
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		cmd.Process.Kill()
		cmd.Wait()
		logFile.Close()
		if t.Failed() {
			raw, _ := os.ReadFile(logFile.Name())
			lines := strings.Split(string(raw), "\n")
			kept := lines[:0]
			for _, line := range lines {
				if !strings.Contains(line, `GET     "/v0/management/custom-header/records"`) {
					kept = append(kept, line)
				}
			}
			raw = []byte(strings.Join(kept, "\n"))
			if len(raw) > 14000 {
				raw = raw[len(raw)-14000:]
			}
			t.Logf("CPA output:\n%s", raw)
		}
	})
	client := &http.Client{Timeout: 15 * time.Second, Transport: &http.Transport{Proxy: nil}}
	defer client.CloseIdleConnections()
	request := func(method, path, key string, body []byte, headers http.Header) (int, []byte) {
		t.Helper()
		req, err := http.NewRequest(method, base+path, bytes.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		if headers != nil {
			req.Header = headers.Clone()
		}
		req.Header.Set("Authorization", "Bearer "+key)
		req.Header.Set("Content-Type", "application/json")
		resp, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		raw, err := io.ReadAll(resp.Body)
		if err != nil {
			t.Fatal(err)
		}
		return resp.StatusCode, raw
	}
	deadline := time.Now().Add(15 * time.Second)
	ready := false
	for time.Now().Before(deadline) {
		req, _ := http.NewRequest("GET", base+managementBase+"/records", nil)
		req.Header.Set("Authorization", "Bearer "+managementKey)
		resp, err := client.Do(req)
		if err == nil {
			io.Copy(io.Discard, resp.Body)
			resp.Body.Close()
			if resp.StatusCode == 200 {
				ready = true
				break
			}
		}
		time.Sleep(100 * time.Millisecond)
	}
	if !ready {
		t.Fatal("official CPA/plugin did not start")
	}
	originalConfig, err := os.ReadFile(configPath)
	if err != nil {
		t.Fatal(err)
	}
	originalCode, originalRaw := request("GET", "/v8/management/config", managementKey, nil, nil)
	if originalCode != 200 {
		t.Fatal("cannot read initial native config")
	}
	originalNative, _ := decodeConfig(originalRaw)
	var lastBody []byte
	readSeen := func() http.Header {
		t.Helper()
		select {
		case h := <-seen:
			lastBody = h.body
			return h.headers
		case <-time.After(5 * time.Second):
			t.Fatal("upstream received no request")
			return nil
		}
	}
	modelRequest := func(path, model string, stream bool, headers http.Header) http.Header {
		t.Helper()
		var body []byte
		if path == "/v1/messages" {
			body = []byte(fmt.Sprintf(`{"model":%q,"max_tokens":16,"stream":%v,"messages":[{"role":"user","content":"hi"}]}`, model, stream))
			headers.Set("Anthropic-Version", "2023-06-01")
		} else {
			body = []byte(fmt.Sprintf(`{"model":%q,"stream":%v,"input":"hi"}`, model, stream))
			if turn := headers.Get(turnHeader); turn != "" {
				m, err := inspectMetadata(headers, nil)
				if err == nil {
					body = []byte(fmt.Sprintf(`{"model":%q,"stream":%v,"input":"hi","client_metadata":{"x-codex-installation-id":%s,"x-codex-turn-metadata":%s,"untouched":true}}`, model, stream, jsonString(m.projection["installation_id"]), jsonString(turn)))
				}
			}
		}
		code, raw := request("POST", path, clientKey, body, headers)
		// CPA can briefly remove/re-register auth entries during native config
		// reload. Allow that specific transient failure while waiting for reload.
		for deadline := time.Now().Add(5 * time.Second); code == 503 && bytes.Contains(raw, []byte("auth_not_found:")) && time.Now().Before(deadline); {
			time.Sleep(50 * time.Millisecond)
			code, raw = request("POST", path, clientKey, body, headers)
		}
		if code != 200 {
			t.Fatalf("%s %s status %d: %s", path, model, code, raw)
		}
		return readSeen()
	}
	claudeHeaders := http.Header{"User-Agent": {"claude-cli/2.1.280"}, "X-Stainless-Package-Version": {"0.112.1"}, "X-Stainless-Runtime-Version": {"v26.3.0"}, "X-Stainless-Lang": {"js"}, "X-Stainless-Runtime": {"node"}, "X-Stainless-Os": {"Linux"}, "X-Stainless-Arch": {"x64"}, "X-Stainless-Timeout": {"600"}}
	claudeHeaders.Set("X-Stainless-Retry-Count", "3")
	claudeHeaders.Set("Anthropic-Beta", "fixture-beta")
	claudeHeaders.Set("X-Stainless-Async", "async")
	codexHeaders := http.Header{"User-Agent": {"codex_cli_rs/0.151.0 (Linux; x86_64)"}, "Originator": {"codex_cli_rs"}, "X-Codex-Beta-Features": {"multi_agent"}}
	codexHeaders.Set(turnHeader, `{"installation_id":"chosen-installation","sandbox":"none"}`)
	modelRequest("/v1/messages", "fixture-claude", false, claudeHeaders)
	originalCodexHeaders := modelRequest("/v1/responses", "fixture-codex", false, codexHeaders)
	for _, sandbox := range []string{"windows_sandbox", "seccomp"} {
		variant := codexHeaders.Clone()
		variant.Set("Version", "unmanaged-"+sandbox)
		variant.Set(turnHeader, `{"installation_id":"chosen-installation","sandbox":"`+sandbox+`","workspaces":{"/private/demo":{"has_changes":true}}}`)
		h := modelRequest("/v1/responses", "fixture-codex", false, variant)
		m, err := inspectMetadata(h, lastBody)
		if err != nil || m.header == nil || m.bodyTurn == nil || m.header.fields["sandbox"] != sandbox || m.bodyTurn.fields["sandbox"] != sandbox || m.header.workspaces.values["/private/demo"] == nil || m.bodyTurn.workspaces.values["/private/demo"] == nil {
			t.Fatal("unapplied record changed sandbox or workspaces", err)
		}
	}
	code, raw := request("GET", managementBase+"/records", managementKey, nil, nil)
	var listing struct {
		Records []record `json:"records"`
	}
	if code != 200 || json.Unmarshal(raw, &listing) != nil || len(listing.Records) != 2 {
		t.Fatalf("collection failed: %d %s", code, raw)
	}
	for _, r := range listing.Records {
		if r.Headers["Version"] != "" || r.TurnMetadata["sandbox"] != "" {
			t.Fatal("retired fields retained in a record", r)
		}
		if r.Family == "codex" {
			code, raw := request("GET", managementBase+"/preview?record_id="+r.ID, managementKey, nil, nil)
			var warningPreview previewDocument
			if code != 200 || json.Unmarshal(raw, &warningPreview) != nil || len(warningPreview.NativeWarnings) != 2 {
				t.Fatalf("Codex preview did not warn about non-empty native header-defaults: %d %s", code, raw)
			}
		}
		body, _ := json.Marshal(map[string]string{"record_id": r.ID})
		code, raw := request("POST", managementBase+"/apply", managementKey, body, nil)
		if code != 200 {
			t.Fatalf("apply failed: %d %s", code, raw)
		}
	}
	code, raw = request("GET", "/v8/management/config", managementKey, nil, nil)
	appliedNative, err := decodeConfig(raw)
	if code != 200 || err != nil {
		t.Fatalf("applied native config: %d %s %v", code, raw, err)
	}
	if nestedValue(appliedNative, "oauth", "providers", "codex", "header-defaults") != nil {
		t.Fatalf("Codex header-defaults was not deleted: %v", appliedNative)
	}
	newCodex := codexHeaders.Clone()
	newCodex.Set("User-Agent", "codex_cli_rs/0.152.0 (Windows 11; x86_64)")
	newCodex.Set("Originator", "codex_vscode")
	newCodex.Set("X-Codex-Beta-Features", "changed_feature")
	passiveVersion := newCodex.Clone()
	passiveVersion.Set("Version", "unmanaged-original")
	if h := modelRequest("/v1/responses", "fixture-codex", false, passiveVersion); h.Get("Version") != "unmanaged-original" {
		t.Fatal("independent Version was overridden", h)
	}
	for _, stream := range []bool{false, true} {
		h := modelRequest("/v1/responses", "fixture-codex", stream, newCodex)
		if h.Get("Originator") != "codex_cli_rs" {
			_, diagnostic := request("GET", managementBase+"/status", managementKey, nil, nil)
			t.Logf("plugin status: %s", diagnostic)
			t.Fatalf("Codex snapshot Originator not applied: %q", h.Get("Originator"))
		}
		if h.Get("Authorization") != "Bearer sk-upstream-codex-only" {
			t.Fatal("modified upstream credentials")
		}
		if h.Get("User-Agent") != codexHeaders.Get("User-Agent") {
			t.Fatal("native Codex settings did not apply selected User-Agent")
		}
		m, err := inspectMetadata(h, lastBody)
		if err != nil || m.header == nil || m.bodyTurn == nil || m.header.fields["sandbox"] != "none" || m.bodyTurn.fields["sandbox"] != "none" {
			t.Fatal("applied record changed none", err)
		}
		t.Logf("Codex stream=%v: Originator=%q, native User-Agent=%q", stream, h.Get("Originator"), h.Get("User-Agent"))
		var preview previewDocument
		for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); {
			code, raw := request("GET", managementBase+"/preview?applied_family=codex", managementKey, nil, nil)
			if code != 200 || json.Unmarshal(raw, &preview) != nil {
				t.Fatalf("preview: %d %s", code, raw)
			}
			if preview.Reference.Available {
				break
			}
			time.Sleep(50 * time.Millisecond)
		}
		ua := rowFor(t, preview, "User-Agent")
		originator := rowFor(t, preview, "Originator")
		if ua.Final.State != "value" || ua.Final.Value != h.Get("User-Agent") || originator.Final.Value != h.Get("Originator") {
			t.Fatalf("preview differs from actual upstream: %+v / %v", preview, h)
		}
		if !preview.Reference.Available || preview.Reference.Headers["User-Agent"] != h.Get("User-Agent") || preview.Reference.Headers["Originator"] != h.Get("Originator") {
			t.Fatalf("log reference differs from actual upstream: %+v", preview.Reference)
		}
		currentClaude := claudeHeaders.Clone()
		currentClaude.Set("Anthropic-Beta", "current-beta")
		currentClaude.Del("X-Stainless-Async")
		h = modelRequest("/v1/messages", "fixture-claude", stream, currentClaude)
		if h.Get("X-Stainless-Retry-Count") != "3" || h.Get("Anthropic-Beta") != "current-beta" || h.Get("X-Stainless-Async") != "" {
			t.Fatal("Claude changed the request's Beta or dropped the ordinary fallback", h)
		}
		t.Logf("Claude stream=%v: User-Agent=%q, package-version=%q", stream, h.Get("User-Agent"), h.Get("X-Stainless-Package-Version"))
		code, raw := request("GET", managementBase+"/preview?applied_family=claude", managementKey, nil, nil)
		if code != 200 || json.Unmarshal(raw, &preview) != nil {
			t.Fatalf("Claude preview: %d %s", code, raw)
		}
		if !preview.Reference.Available || preview.Reference.Headers["Anthropic-Beta"] != "current-beta" {
			t.Fatal("outbound Beta was unavailable as read-only log evidence", preview.Reference)
		}
		if row := rowFor(t, preview, "X-Stainless-Retry-Count"); row.Native.Value != "0" || row.Final.Value != h.Get(row.Name) {
			t.Fatalf("Claude retry count baseline/prediction differs from upstream: %+v", row)
		}
		for _, row := range preview.Rows {
			if row.Final.State == "value" && row.Final.Value != h.Get(row.Name) {
				t.Fatalf("Claude inferred %s = %q, received %q", row.Name, row.Final.Value, h.Get(row.Name))
			}
		}
	}
	probe := newCodex.Clone()
	probe.Set(turnHeader, `{"installation_id":"current-installation","sandbox":"windows_sandbox","sandbox_mode":"old","workspaces":{"C:\\private\\demo":{"has_changes":true}},"unknown":7}`)
	for _, stream := range []bool{false, true} {
		h := modelRequest("/v1/responses", "fixture-codex", stream, probe)
		m, err := inspectMetadata(h, lastBody)
		if err != nil || m.header == nil || m.bodyTurn == nil || m.mirror == nil || *m.mirror != "chosen-installation" || m.header.fields["sandbox"] != "seccomp" || m.bodyTurn.fields["sandbox"] != "seccomp" || string(m.header.object.values["sandbox_mode"]) != `"old"` || string(m.bodyTurn.object.values["sandbox_mode"]) != `"old"` {
			t.Fatalf("metadata HTTP/SSE rewrite failed: %v header=%v body=%s", err, h, lastBody)
		}
		if len(m.header.workspaces.values) != 1 || m.header.workspaces.values["/home/developer/Documents/demo"] == nil || m.bodyTurn.workspaces.values["/home/developer/Documents/demo"] == nil {
			t.Fatal("workspace rewrite missing")
		}
	}
	// The source protocol and client are Claude, but the selected provider is Codex.
	h := modelRequest("/v1/messages", "fixture-codex", false, claudeHeaders)
	if h.Get("Originator") != "codex_cli_rs" {
		t.Fatal("cross-protocol call used the wrong provider snapshot")
	}
	// Incomplete snapshots remain in history but cannot change active identity.
	withoutOriginator := codexHeaders.Clone()
	withoutOriginator.Del("Originator")
	modelRequest("/v1/responses", "fixture-codex", false, withoutOriginator)
	_, raw = request("GET", managementBase+"/records", managementKey, nil, nil)
	var allRecords struct {
		Records []record `json:"records"`
	}
	if json.Unmarshal(raw, &allRecords) != nil {
		t.Fatal("invalid record listing")
	}
	var incomplete record
	for _, item := range allRecords.Records {
		if item.Family == "codex" && item.Headers["Originator"] == "" {
			incomplete = item
		}
	}
	if incomplete.ID == "" {
		t.Fatal("missing-field combination was not retained")
	}
	body, _ := json.Marshal(map[string]string{"record_id": incomplete.ID})
	beforeRejected, err := os.ReadFile(configPath)
	if err != nil {
		t.Fatal(err)
	}
	if code, raw := request("POST", managementBase+"/apply", managementKey, body, nil); code != 400 || !bytes.Contains(raw, []byte("Originator")) {
		t.Fatalf("incomplete snapshot was not rejected: %d %s", code, raw)
	}
	if code, raw := request("GET", managementBase+"/preview?record_id="+incomplete.ID, managementKey, nil, nil); code != 400 {
		t.Fatalf("incomplete preview was not rejected: %d %s", code, raw)
	}
	afterRejected, err := os.ReadFile(configPath)
	if err != nil || !bytes.Equal(beforeRejected, afterRejected) {
		t.Fatal("invalid application changed native configuration", err)
	}
	h = modelRequest("/v1/responses", "fixture-codex", false, newCodex)
	for _, name := range []string{"Originator", "User-Agent", "X-Codex-Beta-Features"} {
		if h.Get(name) != codexHeaders.Get(name) {
			t.Fatal("invalid application changed upstream identity", name)
		}
	}
	code, raw = request("GET", managementBase+"/status", managementKey, nil, nil)
	var wsStatus statusDocument
	if code != 200 || json.Unmarshal(raw, &wsStatus) != nil {
		t.Fatal("cannot read WS timezone fixture")
	}
	wsRecord := wsStatus.Applied["codex"].Record
	wsDraft, _ := json.Marshal(configurationDraft{Family: "codex", Headers: wsRecord.Headers, TurnMetadata: wsRecord.TurnMetadata, Timezone: "Asia/Shanghai"})
	if code, raw := request("POST", managementBase+"/apply", managementKey, wsDraft, nil); code != 200 {
		t.Fatalf("WS timezone setup: %d %s", code, raw)
	}
	wsHeaders := newCodex.Clone()
	wsHeaders.Set(turnHeader, `{"installation_id":"ws-current","sandbox":"windows_sandbox","workspaces":{"C:\\private\\wsdemo":{}}}`)
	wsHeaders.Set("Authorization", "Bearer "+clientKey)
	ws, resp, err := websocket.DefaultDialer.Dial(strings.Replace(base, "http://", "ws://", 1)+"/v1/responses", wsHeaders)
	if err != nil {
		if resp != nil {
			defer resp.Body.Close()
		}
		t.Fatalf("downstream WebSocket: %v", err)
	}
	defer ws.Close()
	for i, project := range []string{"first-body", "second-body"} {
		ws.SetReadDeadline(time.Now().Add(10 * time.Second))
		bodyTurn, _ := json.Marshal(map[string]any{
			"installation_id": "ws-current", "sandbox": "windows_sandbox", "sandbox_mode": "old",
			"workspaces": map[string]any{`C:\private\` + project: map[string]any{"has_changes": true}},
		})
		if err := ws.WriteJSON(map[string]any{
			"type": "response.create", "model": "fixture-ws",
			"client_metadata": map[string]string{"x-codex-turn-metadata": string(bodyTurn), "x-codex-installation-id": "ws-current"},
			"input":           []any{map[string]any{"role": "user", "content": []any{map[string]string{"type": "input_text", "text": "<environment_context><timezone>UTC</timezone></environment_context>"}}}},
		}); err != nil {
			t.Fatal(err)
		}
		complete := false
		for !complete {
			_, raw, err := ws.ReadMessage()
			if err != nil {
				t.Fatal(err)
			}
			var event struct {
				Type string `json:"type"`
			}
			json.Unmarshal(raw, &event)
			if event.Type == "error" {
				t.Fatalf("WebSocket error on request %d: %s", i+1, raw)
			}
			complete = event.Type == "response.completed"
		}
		if i == 0 {
			h = readSeen()
		}
		var wsBody []byte
		select {
		case wsBody = <-seenWSFrames:
		case <-time.After(5 * time.Second):
			t.Fatal("upstream received no WS request", i+1)
		}
		m, err := inspectMetadata(nil, wsBody)
		if err != nil || m.bodyTurn == nil || m.mirror == nil || *m.mirror != "chosen-installation" {
			t.Fatal("WS request metadata missing", i+1, err, string(wsBody))
		}
		if m.bodyTurn.fields["installation_id"] != "chosen-installation" || m.bodyTurn.fields["sandbox"] != "seccomp" || string(m.bodyTurn.object.values["sandbox_mode"]) != `"old"` || m.bodyTurn.workspaces.values["/home/developer/Documents/"+project] == nil {
			t.Fatal("WS request body ignored applied rules", i+1, string(wsBody))
		}
		if inspectTimezone(m.bodyRoot, "codex").capturedZone() != "Asia/Shanghai" {
			t.Fatal("WS request timezone was not rewritten", i+1, string(wsBody))
		}
	}
	if h.Get("Originator") != "codex_cli_rs" || h.Get("X-Codex-Beta-Features") != "multi_agent" {
		t.Fatalf("WebSocket handshake ignored snapshot: Originator=%q Beta=%q", h.Get("Originator"), h.Get("X-Codex-Beta-Features"))
	}
	wsMetadata, err := inspectMetadata(h, nil)
	if err != nil || wsMetadata.header == nil || wsMetadata.header.fields["sandbox"] != "seccomp" || wsMetadata.header.fields["installation_id"] != "chosen-installation" || wsMetadata.header.workspaces.values["/home/developer/Documents/wsdemo"] == nil {
		t.Fatal("WebSocket metadata ignored applied User-Agent", err, h)
	}
	t.Logf("Codex WebSocket: two request bodies rewritten; Originator=%q, Beta=%q", h.Get("Originator"), h.Get("X-Codex-Beta-Features"))
	ws.Close()
	// Leave a completed HTTP/SSE result for the browser to verify.
	modelRequest("/v1/responses", "fixture-codex", false, probe)
	code, raw = request("GET", managementBase+"/status", managementKey, nil, nil)
	var status statusDocument
	if code != 200 || json.Unmarshal(raw, &status) != nil || status.Stats.Injected < 6 || status.Stats.Unresolved != 0 {
		t.Fatalf("status/native config check failed: %d %s", code, raw)
	}
	currentConfig, _ := os.ReadFile(configPath)
	if bytes.Equal(originalConfig, currentConfig) {
		t.Fatal("plugin did not save native CPA configuration")
	}
	code, _ = request("GET", managementBase+"/records", "invalid", nil, nil)
	if code != 401 {
		t.Fatalf("management records exposed without auth: %d", code)
	}
	code, raw = request("GET", resourceBase+"/settings", "", nil, nil)
	if code != 200 || bytes.Contains(raw, []byte(clientKey)) {
		t.Fatal("static resource failed or exposed records")
	}
	// Manual values traverse the same native transaction and real upstream paths.
	for _, family := range []string{"claude", "codex"} {
		ua, path, model, inbound := "claude-cli/2.1.999", "/v1/messages", "fixture-claude", claudeHeaders.Clone()
		draft := configurationDraft{Family: family, Headers: map[string]string{"User-Agent": ua}}
		if family == "codex" {
			ua, path, model, inbound = "codex_cli_rs/0.199.0 (Linux; x86_64)", "/v1/responses", "fixture-codex", probe.Clone()
			draft = codexDraft(ua)
			draft.TurnMetadata = map[string]string{"installation_id": "manual-integration"}
		}
		body, _ := json.Marshal(draft)
		if code, raw := request("POST", managementBase+"/apply", managementKey, body, nil); code != 200 {
			t.Fatalf("manual %s apply: %d %s", family, code, raw)
		}
		for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); {
			h = modelRequest(path, model, family == "codex", inbound)
			if h.Get("User-Agent") == ua {
				break
			}
			time.Sleep(50 * time.Millisecond)
		}
		if h.Get("User-Agent") != ua {
			t.Fatalf("manual %s UA did not reach upstream: %q", family, h.Get("User-Agent"))
		}
		if family == "codex" {
			if h.Get("Originator") != draft.Headers["Originator"] || h.Get("X-Codex-Beta-Features") != draft.Headers["X-Codex-Beta-Features"] {
				t.Fatal("complete identity did not reach upstream", h)
			}
			m, err := inspectMetadata(h, lastBody)
			if err != nil || m.header == nil || m.bodyTurn == nil || m.header.fields["installation_id"] != "manual-integration" || m.bodyTurn.fields["installation_id"] != "manual-integration" || m.mirror == nil || *m.mirror != "manual-integration" {
				t.Fatal("manual metadata did not reach upstream Header and body", err)
			}
			var preview previewDocument
			for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); {
				code, raw := request("POST", managementBase+"/preview", managementKey, body, nil)
				if code != 200 || json.Unmarshal(raw, &preview) != nil {
					t.Fatalf("manual preview: %d %s", code, raw)
				}
				if preview.Reference.Available {
					break
				}
				time.Sleep(50 * time.Millisecond)
			}
			if preview.Scenario.ReferenceScope != "channel" || !preview.Reference.Available || preview.DerivedFields == nil || !preview.DerivedFields.Available || preview.LastPluginRewrite == nil || !preview.LastPluginRewrite.Available {
				t.Fatalf("derived preview/observations unavailable: %+v", preview)
			}
			for _, fields := range []*derivedFields{preview.DerivedFields, preview.LastPluginRewrite, preview.Reference.DerivedFields} {
				for _, location := range []string{"header", "body"} {
					if row := derivedRow(t, fields, location, "workspaces"); len(row.Value.Paths) != 1 || row.Value.Paths[0] != "/home/developer/Documents/demo" {
						t.Fatalf("wrong %s workspace: %+v", fields.Source, row)
					}
					if row := derivedRow(t, fields, location, "sandbox"); row.Value.Value != "seccomp" {
						t.Fatalf("wrong %s sandbox: %+v", fields.Source, row)
					}
				}
			}
		}
	}
	if os.Getenv("UI_SMOKE") == "1" {
		script, err := filepath.Abs("tests/ui-smoke.cjs")
		if err != nil {
			t.Fatal(err)
		}
		ui := exec.Command("node", script, base, managementKey)
		if output, err := ui.CombinedOutput(); err != nil {
			t.Fatalf("UI smoke: %v\n%s", err, output)
		} else {
			t.Logf("UI smoke: %s", output)
		}
	}
	// Timezone with a complete identity exercises every translator; clearing the
	// identity later restores native behavior even when a timezone is supplied.
	timeDraft := codexDraft("codex-tui/0.199.0 (Linux; x86_64)")
	timeDraft.Timezone = "Asia/Shanghai"
	timeDraftJSON, _ := json.Marshal(timeDraft)
	if code, raw := request("POST", managementBase+"/apply", managementKey, timeDraftJSON, nil); code != 200 {
		t.Fatalf("complete timezone apply: %d %s", code, raw)
	}
	for _, stream := range []bool{false, true} {
		for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); {
			h = modelRequest("/v1/responses", "fixture-codex", stream, probe.Clone())
			if h.Get("User-Agent") == timeDraft.Headers["User-Agent"] && h.Get("Originator") == timeDraft.Headers["Originator"] {
				break
			}
			time.Sleep(50 * time.Millisecond)
		}
		root, err := parseObject(lastBody)
		if err != nil {
			t.Fatal(err)
		}
		timing := inspectTimezone(&root, "codex").summary
		loc, _ := timezoneLocation("Asia/Shanghai")
		if timing.Timezone.Value != "Asia/Shanghai" || timing.CurrentDate.Value != time.Now().In(loc).Format("2006-01-02") {
			t.Fatal("timezone did not reach upstream", timing, string(lastBody))
		}
		if h.Get("User-Agent") != timeDraft.Headers["User-Agent"] || h.Get("Originator") != timeDraft.Headers["Originator"] {
			t.Fatal("timezone application did not retain the complete identity")
		}
	}
	timePayloads := []struct{ path, body string }{
		{"/v1/responses", `{"model":"fixture-codex","input":[{"role":"user","content":"<environment_context><timezone>UTC</timezone></environment_context>"}]}`},
		{"/v1/chat/completions", `{"model":"fixture-codex","messages":[{"role":"user","content":"hello"}]}`},
		{"/v1/messages", `{"model":"fixture-codex","max_tokens":16,"system":"keep original system","messages":[{"role":"user","content":"hello"}]}`},
	}
	for _, fixture := range timePayloads {
		headers := probe.Clone()
		headers.Set("Anthropic-Version", "2023-06-01")
		if code, raw := request("POST", fixture.path, clientKey, []byte(fixture.body), headers); code != 200 {
			t.Fatalf("timezone %s: %d %s", fixture.path, code, raw)
		}
		readSeen()
		root, err := parseObject(lastBody)
		if err != nil || inspectTimezone(&root, "codex").capturedZone() != "Asia/Shanghai" {
			t.Fatal("source format lost timezone", fixture.path, err, string(lastBody))
		}
	}
	var timePreview previewDocument
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); {
		code, raw = request("POST", managementBase+"/preview", managementKey, timeDraftJSON, nil)
		if code != 200 || json.Unmarshal(raw, &timePreview) != nil {
			t.Fatalf("timezone preview: %d %s", code, raw)
		}
		if timePreview.Reference.Available {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if !timePreview.Reference.Available || timePreview.Reference.EnvironmentTime == nil || timePreview.Reference.EnvironmentTime.Timezone.Value != "Asia/Shanghai" || timePreview.LastTimezoneRewrite == nil || timePreview.LastTimezoneRewrite.Timezone.Value != "Asia/Shanghai" {
		t.Fatal("timezone observations/log association failed", timePreview.Reference, timePreview.LastTimezoneRewrite)
	}
	if code, raw := request("POST", managementBase+"/apply", managementKey, []byte(`{"family":"codex","headers":{},"timezone":"Asia/Shanghai"}`), nil); code != 200 {
		t.Fatalf("empty apply: %d %s", code, raw)
	}
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); {
		h = modelRequest("/v1/responses", "fixture-codex", false, probe.Clone())
		if h.Get("User-Agent") == originalCodexHeaders.Get("User-Agent") && h.Get("Originator") == originalCodexHeaders.Get("Originator") {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if h.Get("User-Agent") != originalCodexHeaders.Get("User-Agent") || h.Get("Originator") != originalCodexHeaders.Get("Originator") {
		t.Fatal("empty identity did not restore native headers")
	}
	clearedMetadata, err := inspectMetadata(h, lastBody)
	inboundMetadata, inboundErr := inspectMetadata(probe, nil)
	if err != nil || inboundErr != nil || clearedMetadata.header == nil || clearedMetadata.bodyTurn == nil || !sameJSON(clearedMetadata.header.object.raw, inboundMetadata.header.object.raw) || clearedMetadata.bodyTurn.workspaces.values[`C:\private\demo`] == nil {
		t.Fatal("empty identity still rewrote metadata", err, inboundErr)
	}
	timeRoot, err := parseObject(lastBody)
	if err != nil || inspectTimezone(&timeRoot, "codex").capturedZone() != "" {
		t.Fatal("cleared timezone still injected", err)
	}
	code, raw = request("GET", managementBase+"/status", managementKey, nil, nil)
	var emptyStatus statusDocument
	if code != 200 || json.Unmarshal(raw, &emptyStatus) != nil {
		t.Fatal("empty status unavailable")
	}
	if _, active := emptyStatus.Applied["codex"]; active {
		t.Fatal("empty save retained automatic rules")
	}
	// Version rejection uses the original incoming version, irrespective of the
	// applied snapshot. Invalid metadata must also stop before reaching upstream.
	if code, raw := request("POST", managementBase+"/gatekeeper", managementKey, []byte(`{"codex_min_version":"0.999.0","claude_min_version":""}`), nil); code != 200 {
		t.Fatalf("gate save %d %s", code, raw)
	}
	if code, raw := request("POST", "/v1/responses", clientKey, []byte(`{"model":"fixture-codex","input":"hi"}`), newCodex); code != 400 || !bytes.Contains(raw, []byte("upgrade_required")) {
		t.Fatalf("gate failed %d %s", code, raw)
	}
	request("POST", managementBase+"/gatekeeper", managementKey, []byte(`{"codex_min_version":"","claude_min_version":""}`), nil)
	invalid := newCodex.Clone()
	invalid.Set(turnHeader, "INVALID JSON")
	if code, raw := request("POST", "/v1/responses", clientKey, []byte(`{"model":"fixture-codex","input":"hi"}`), invalid); code != 400 {
		t.Fatalf("invalid metadata accepted %d %s", code, raw)
	}
	conflictBody := []byte(`{"model":"fixture-codex","input":"hi","client_metadata":{"x-codex-turn-metadata":` + string(jsonString(`{"installation_id":"chosen-installation","sandbox":"seccomp"}`)) + `}}`)
	if code, raw := request("POST", "/v1/responses", clientKey, conflictBody, newCodex); code != 200 {
		t.Fatalf("disabled configuration checked sandbox consistency: %d %s", code, raw)
	}
	h = readSeen()
	unchanged, err := inspectMetadata(h, lastBody)
	if err != nil || unchanged.header == nil || unchanged.bodyTurn == nil || unchanged.header.fields["sandbox"] != "none" || unchanged.bodyTurn.fields["sandbox"] != "seccomp" {
		t.Fatal("disabled configuration changed differing sandbox values", err)
	}
	if code, raw := request("POST", managementBase+"/apply", managementKey, timeDraftJSON, nil); code != 200 {
		t.Fatalf("restore complete snapshot for conflict check: %d %s", code, raw)
	}
	if code, raw := request("POST", "/v1/responses", clientKey, conflictBody, newCodex); code != 400 {
		t.Fatalf("conflicting sandbox accepted %d %s", code, raw)
	}
	select {
	case <-seen:
		t.Fatal("rejected request reached upstream")
	default:
	}
	for _, family := range []string{"claude", "codex"} {
		if code, raw := request("POST", managementBase+"/disable", managementKey, []byte(`{"family":"`+family+`"}`), nil); code != 200 {
			t.Fatalf("native restore %d %s", code, raw)
		}
	}
	_, restoredRaw := request("GET", "/v8/management/config", managementKey, nil, nil)
	restored, _ := decodeConfig(restoredRaw)
	if !reflect.DeepEqual(restored, originalNative) {
		t.Fatal("disable did not restore original native configuration")
	}
	probe.Set(turnHeader, `{"installation_id":"current-installation","sandbox":"windows_sandbox","workspaces":{"C:\\private\\demo":{"has_changes":true}}}`)
	h = modelRequest("/v1/responses", "fixture-codex", false, probe)
	m, err := inspectMetadata(h, lastBody)
	if err != nil || m.header == nil || m.bodyTurn == nil || m.mirror == nil || *m.mirror != "current-installation" || m.header.fields["sandbox"] != "windows_sandbox" || m.bodyTurn.fields["sandbox"] != "windows_sandbox" || m.header.workspaces.values[`C:\private\demo`] == nil || m.bodyTurn.workspaces.values[`C:\private\demo`] == nil {
		t.Fatal("disabled record still rewrites sandbox or workspaces", err)
	}
	fixture := officialFixture{
		base: base, upstream: upstream.URL, managementKey: managementKey, clientKey: clientKey, client: client,
		request: request, modelRequest: modelRequest, readSeen: readSeen, wsFrames: seenWSFrames,
	}
	checkOfficialClaudeHelperHeaders(t, fixture)
	checkOfficialConfigurationOwnership(t, fixture)
}

func freePort(t *testing.T) int {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := listener.Addr().(*net.TCPAddr).Port
	listener.Close()
	return port
}
func codexFixtureEvents() []string {
	return []string{
		`{"type":"response.created","response":{"id":"resp_fixture","object":"response","status":"in_progress","model":"gpt-5","output":[]}}`,
		`{"type":"response.output_text.delta","item_id":"item_fixture","output_index":0,"content_index":0,"delta":"ok"}`,
		`{"type":"response.completed","response":{"id":"resp_fixture","object":"response","status":"completed","model":"gpt-5","output":[{"id":"item_fixture","type":"message","role":"assistant","status":"completed","content":[{"type":"output_text","text":"ok","annotations":[]}]}],"usage":{"input_tokens":1,"output_tokens":1,"total_tokens":2}}}`,
	}
}
func claudeFixtureEvents() []string {
	return []string{
		`{"type":"message_start","message":{"id":"msg_fixture","type":"message","role":"assistant","model":"claude-sonnet-4-5","content":[],"stop_reason":null,"usage":{"input_tokens":1,"output_tokens":0}}}`,
		`{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`,
		`{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"ok"}}`,
		`{"type":"content_block_stop","index":0}`,
		`{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":1}}`,
		`{"type":"message_stop"}`,
	}
}
