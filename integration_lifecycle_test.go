//go:build integration

package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

func TestOfficialCPARequestLifecycle(t *testing.T) {
	cpa := os.Getenv("CPA_BIN")
	if cpa == "" {
		t.Skip("CPA_BIN is required")
	}
	cpa, err := filepath.Abs(cpa)
	if err != nil {
		t.Fatal(err)
	}
	plugin, err := filepath.Abs("bin/custom-header.so")
	if err != nil {
		t.Fatal(err)
	}
	auditDir := t.TempDir()
	cc := os.Getenv("CC")
	if cc == "" {
		cc = "cc"
	}
	buildAudit := func(name, format string) string {
		path := filepath.Join(auditDir, name)
		define := "-DEXECUTOR_INPUT_FORMAT=" + strconv.Quote(format)
		if out, err := exec.Command(cc, define, "-shared", "-fPIC", "-pthread", "-o", path, "tests/fixtures/lifecycle.c").CombinedOutput(); err != nil {
			t.Fatalf("build audit fixture: %v\n%s", err, out)
		}
		return path
	}
	audit := buildAudit("aaa-audit.so", "openai-response")
	translated := buildAudit("translated.so", "openai")
	for _, mode := range []string{"sse-retry", "sse-rebind", "ws-cancel", "ws-error", "ws-two", "ws-replay-applied", "ws-replay-applied-solo", "ws-replay-neutral-change", "direct-codex", "direct-translated", "direct-neutral"} {
		t.Run(mode, func(t *testing.T) {
			if mode == "direct-translated" {
				testOfficialLifecycle(t, cpa, plugin, translated, mode)
				return
			}
			testOfficialLifecycle(t, cpa, plugin, audit, mode)
		})
	}
}

func testOfficialLifecycle(t *testing.T, cpa, plugin, audit, mode string) {
	clientKey, managementKey := "sk-fake-client", "fake-management"
	root := t.TempDir()
	neutralReplay := mode == "ws-replay-neutral-change"
	replaySeen := make(chan struct{})
	replayRelease := make(chan struct{})
	replayChange := make(chan error, 1)
	switchSeen := make(chan struct{})
	switchRelease := make(chan struct{})
	switchResult := make(chan error, 1)
	var callsMu sync.Mutex
	var credentials []string
	var sentMeta []string
	recordCall := func(r *http.Request) (int, string) {
		callsMu.Lock()
		defer callsMu.Unlock()
		key := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		credentials = append(credentials, key)
		return len(credentials), credentials[0]
	}
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/models") {
			io.WriteString(w, `{"data":[]}`)
			return
		}
		if websocket.IsWebSocketUpgrade(r) {
			c, err := (&websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}).Upgrade(w, r, nil)
			if err != nil {
				return
			}
			defer c.Close()
			c.SetReadDeadline(time.Now().Add(12 * time.Second))
			for {
				_, frame, err := c.ReadMessage()
				if err != nil {
					return
				}
				var incoming struct {
					Client map[string]string `json:"client_metadata"`
				}
				json.Unmarshal(frame, &incoming)
				callsMu.Lock()
				sentMeta = append(sentMeta, incoming.Client["x-codex-installation-id"])
				callsMu.Unlock()
				n, k := recordCall(r)
				if mode == "ws-error" {
					_ = c.WriteMessage(websocket.TextMessage, []byte(`{"type":"error","status":400,"error":{"type":"invalid_request_error","message":"fixture terminal failure"}}`))
					continue
				}
				if strings.HasPrefix(mode, "ws-replay") && n > 1 && r.Header.Get("Authorization") == "Bearer "+k {
					if neutralReplay && n == 2 {
						close(replaySeen)
						select {
						case <-replayRelease:
						case <-time.After(4 * time.Second):
							return
						}
					}
					c.WriteMessage(websocket.TextMessage, []byte(`{"type":"error","status":429,"error":{"type":"usage_limit_reached","message":"The usage limit has been reached","plan_type":"team","resets_in_seconds":3600}}`))
					continue
				}
				for _, s := range codexFixtureEvents() {
					if err := c.WriteMessage(websocket.TextMessage, []byte(strings.ReplaceAll(s, "resp_fixture", fmt.Sprintf("resp_%d", n)))); err != nil {
						return
					}
				}
			}
		}
		n, _ := recordCall(r)
		io.Copy(io.Discard, r.Body)
		if mode == "sse-rebind" {
			close(switchSeen)
			select {
			case <-switchRelease:
			case <-r.Context().Done():
				return
			case <-time.After(7 * time.Second):
				return
			}
		}

		if mode == "sse-retry" && n == 1 {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(503)
			io.WriteString(w, `{"error":{"message":"transient fixture failure"}}`)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		for i, s := range codexFixtureEvents() {
			fmt.Fprintf(w, "data: %s\n\n", strings.ReplaceAll(s, "resp_fixture", fmt.Sprintf("resp_%d", n)))
			w.(http.Flusher).Flush()
			if i == 1 && mode == "ws-cancel" {
				select {
				case <-r.Context().Done():
				case <-time.After(8 * time.Second):
				}
				return
			}
		}
	}))
	defer up.Close()
	p := freePort(t)
	base := fmt.Sprintf("http://127.0.0.1:%d", p)
	pluginDir := filepath.Join(root, "plugins")
	if err := os.MkdirAll(pluginDir, 0700); err != nil {
		t.Fatal(err)
	}
	for dest, src := range map[string]string{"aaa-audit.so": audit, "custom-header.so": plugin} {
		if dest == "aaa-audit.so" && strings.HasSuffix(mode, "-solo") {
			continue
		}
		raw, err := os.ReadFile(src)
		if err != nil {
			t.Fatal(err)
		}
		if err = os.WriteFile(filepath.Join(pluginDir, dest), raw, 0700); err != nil {
			t.Fatal(err)
		}
	}
	wsUp := strings.HasPrefix(mode, "ws-replay") || mode == "ws-error"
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
routing:
  strategy: "fill-first"
  retry:
    request-retry: 3
    max-retry-credentials: 0
    max-retry-interval: 0
api-keys:
  codex:
    - name: fixture
      base-url: %q
      models:
        - name: gpt-5
          alias: audit-model
      keys:
        - api-key: sk-audit-one
          websockets: %v
        - api-key: sk-audit-two
          websockets: %v
observability:
  logs:
    request-log: true
plugins:
  enabled: true
  dir: %q
  configs:
    aaa-audit:
      enabled: true
    custom-header:
      enabled: true
      data_path: %q
      management_base_url: %q
`, p, managementKey, clientKey, filepath.Join(root, "auth"), up.URL, wsUp, wsUp, pluginDir, filepath.Join(root, "store.json"), base)
	configPath := filepath.Join(root, "config.yaml")
	if err := os.WriteFile(configPath, []byte(cfg), 0600); err != nil {
		t.Fatal(err)
	}
	f, err := os.Create(filepath.Join(root, "cpa.log"))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	cmd := exec.Command(cpa, "-config", configPath, "-local-model")
	cmd.Dir = root
	cmd.Stdout = f
	cmd.Stderr = f
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { cmd.Process.Kill(); cmd.Wait() }()
	client := &http.Client{Timeout: 10 * time.Second, Transport: &http.Transport{Proxy: nil}}
	defer client.CloseIdleConnections()
	get := func(path string) (int, []byte) {
		req, err := http.NewRequest("GET", base+path, nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+managementKey)
		resp, err := client.Do(req)
		if err != nil {
			return 0, nil
		}
		defer resp.Body.Close()
		raw, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, raw
	}
	waitFor := func(d time.Duration, fn func() bool) bool {
		end := time.Now().Add(d)
		for time.Now().Before(end) {
			if fn() {
				return true
			}
			time.Sleep(15 * time.Millisecond)
		}
		return false
	}
	if !waitFor(10*time.Second, func() bool { status, _ := get(managementBase + "/status"); return status == 200 }) {
		t.Fatal("CPA didn't become ready", root)
	}
	if mode == "sse-rebind" {
		if !waitFor(5*time.Second, func() bool {
			line, _ := os.ReadFile(filepath.Join(root, "cpa.log"))
			return bytes.Contains(line, []byte("file watcher started"))
		}) {
			t.Fatal("watcher did not start")
		}
		go func() {
			defer close(switchRelease)
			select {
			case <-switchSeen:
			case <-time.After(3 * time.Second):
				switchResult <- fmt.Errorf("upstream missing")
				return
			}
			oldPath := filepath.Join(root, "store.json")
			newPath := filepath.Join(root, "new-store.json")
			if err := os.WriteFile(configPath+".tmp", []byte(strings.ReplaceAll(cfg, oldPath, newPath)), 0600); err != nil {
				switchResult <- err
				return
			}
			if err := os.Rename(configPath+".tmp", configPath); err != nil {
				switchResult <- err
				return
			}
			if !waitFor(5*time.Second, func() bool {
				_, raw := get(managementBase + "/status")
				var st statusDocument
				json.Unmarshal(raw, &st)
				return st.DataPath == newPath
			}) {
				switchResult <- fmt.Errorf("hot reload not seen")
				return
			}
			switchResult <- nil
		}()
	}
	headers := http.Header{"Authorization": {"Bearer " + clientKey}, "User-Agent": {"codex_cli_rs/0.151.0 (Linux; x86_64)"}, "Originator": {"codex_cli_rs"}, "X-Codex-Beta-Features": {"multi_agent"}}
	headers.Set(turnHeader, `{"installation_id":"fixture","sandbox":"none"}`)
	if mode == "direct-neutral" || neutralReplay {
		headers = http.Header{"Authorization": {"Bearer " + clientKey}, "User-Agent": {"fixture-client"}}
	}
	model := "audit-model"
	if strings.HasPrefix(mode, "direct-") {
		model = "audit-direct"
	}
	body := fmt.Sprintf(`{"model":%q,"stream":true,"input":[{"type":"message","id":"msg-1","role":"user","content":"turn-1"}]}`, model)
	latest := func() (requestContext, bool) {
		storeName := "store.json"
		if mode == "sse-rebind" {
			storeName = "new-store.json"
		}
		raw, err := os.ReadFile(filepath.Join(root, storeName))
		if err != nil {
			return requestContext{}, false
		}
		var d document
		if json.Unmarshal(raw, &d) != nil {
			return requestContext{}, false
		}
		var last requestContext
		for _, v := range d.Latest {
			last = v
		}
		return last, last.RequestID != ""
	}
	apply := func(installation string) error {
		draft := fmt.Sprintf(`{"family":"codex","headers":{"User-Agent":"codex_cli_rs/0.161.0 (Linux; x86_64)","Originator":"selected-origin","X-Codex-Beta-Features":"multi_agent"},"turn_metadata":{"installation_id":%q}}`, installation)
		req, err := http.NewRequest("POST", base+managementBase+"/apply", strings.NewReader(draft))
		if err != nil {
			return err
		}
		req.Header.Set("Authorization", "Bearer "+managementKey)
		req.Header.Set("Content-Type", "application/json")
		resp, err := client.Do(req)
		if err != nil {
			return err
		}
		defer resp.Body.Close()
		msg, _ := io.ReadAll(resp.Body)
		if resp.StatusCode != 200 {
			return fmt.Errorf("apply %d %s", resp.StatusCode, msg)
		}
		return nil
	}
	if strings.Contains(mode, "-applied") || neutralReplay {
		if err := apply("configured-install"); err != nil {
			t.Fatal(err)
		}
		time.Sleep(80 * time.Millisecond)
	}
	if neutralReplay {
		go func() {
			defer close(replayRelease)
			select {
			case <-replaySeen:
				replayChange <- apply("later-install")
			case <-time.After(5 * time.Second):
				replayChange <- fmt.Errorf("pinned credential did not receive the second round")
			}
		}()
	}

	var first requestContext
	var ends []string
	if strings.HasPrefix(mode, "ws-") {
		c, _, err := websocket.DefaultDialer.Dial(strings.Replace(base, "http", "ws", 1)+"/v1/responses", headers)
		if err != nil {
			t.Fatal(err)
		}
		turns := 1
		if mode == "ws-two" || strings.HasPrefix(mode, "ws-replay") {
			turns = 2
		}
		for i := 0; i < turns; i++ {
			payload := fmt.Sprintf(`{"type":"response.create","model":%q,"client_metadata":{"x-codex-installation-id":"fixture","x-codex-turn-metadata":"{\"installation_id\":\"fixture\"}"},"input":[{"type":"message","id":"msg-%d","role":"user","content":"turn-%d"}]}`, model, i+1, i+1)
			c.SetReadDeadline(time.Now().Add(6 * time.Second))
			if err := c.WriteMessage(websocket.TextMessage, []byte(payload)); err != nil {
				t.Fatal(err)
			}
			for {
				_, b, err := c.ReadMessage()
				if err != nil {
					t.Fatalf("read failed %v; %s", err, root)
				}
				var ev struct {
					Type     string
					Response struct{ ID string }
				}
				json.Unmarshal(b, &ev)
				if ev.Type == "error" {
					ends = append(ends, "error "+string(b))
					break
				}
				if ev.Type == "response.completed" || mode == "ws-cancel" && ev.Type == "response.output_text.delta" {
					ends = append(ends, ev.Type+" "+ev.Response.ID)
					break
				}
			}
			if i+1 < turns && !neutralReplay {
				if !waitFor(3*time.Second, func() bool { v, ok := latest(); first = v; return ok }) {
					t.Fatal("first WS turn did not persist")
				}
			}
		}
		c.Close()
	} else {
		req, _ := http.NewRequest("POST", base+"/v1/responses", bytes.NewBufferString(body))
		req.Header = headers.Clone()
		req.Header.Set("Content-Type", "application/json")
		resp, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		scan := bufio.NewScanner(resp.Body)
		ends = append(ends, fmt.Sprintf("HTTP %d", resp.StatusCode))
		for scan.Scan() {
			line := scan.Text()
			if strings.Contains(line, `"type":"response.completed"`) || mode == "sse-cancel" && strings.Contains(line, `"type":"response.output_text.delta"`) {
				ends = append(ends, "target frame")
				break
			}
			if resp.StatusCode >= 400 {
				ends = append(ends, line)
			}
		}
		resp.Body.Close()
	}
	var st statusDocument
	waitFor(2*time.Second, func() bool {
		_, b := get(managementBase + "/status")
		json.Unmarshal(b, &st)
		return st.PendingRequests == 0
	})
	var last requestContext
	if mode != "direct-neutral" && mode != "sse-rebind" && !neutralReplay {
		if !waitFor(4*time.Second, func() bool {
			v, ok := latest()
			if ok && v.RequestID != first.RequestID && (v.Outcome != "failed" || mode == "ws-error") {
				last = v
				return true
			}
			return false
		}) {
			t.Fatal("final request did not persist", ends)
		}
	}
	if st.PendingRequests != 0 || st.Stats.Unresolved != 0 {
		t.Fatalf("request did not drain or failed route resolution: %+v", st)
	}
	callsMu.Lock()
	keys, sent := slices.Clone(credentials), slices.Clone(sentMeta)
	callsMu.Unlock()
	if strings.HasPrefix(mode, "ws-") {
		if len(ends) == 0 || strings.HasPrefix(ends[0], "error") != (mode == "ws-error") {
			t.Fatal("unexpected WS output", ends)
		}
		if first.RequestID != "" && (first.RequestID == last.RequestID || first.TraceID != last.TraceID || first.Attempts != 1) {
			t.Fatal("WS turns were conflated", first, last)
		}
		if mode != "ws-cancel" && mode != "ws-error" && !neutralReplay {
			code, raw := get(managementBase + "/preview?record_id=" + last.RecordID)
			var preview previewDocument
			if code != 200 || json.Unmarshal(raw, &preview) != nil || preview.Reference.Available || !strings.Contains(preview.Reference.Message, "WebSocket") {
				t.Fatalf("reuse of a WS connection exposed handshake evidence: %d %+v", code, preview.Reference)
			}
		}
	}
	switch {
	case neutralReplay:
		if err := <-replayChange; err != nil {
			t.Fatal(err)
		}
		if len(ends) != 2 || ends[0] != "response.completed resp_1" || !strings.Contains(ends[1], `"status":409`) ||
			len(keys) != 2 || keys[0] != keys[1] || !slices.Equal(sent, []string{"configured-install", "configured-install"}) {
			t.Fatal("unrecognized client switched snapshots mid-round", ends, keys, sent)
		}
		store, err := loadDocument(filepath.Join(root, "store.json"))
		if err != nil || len(store.Records) != 0 || len(store.Latest) != 0 || st.Stats.Captured != 0 ||
			store.Applied["codex"].Record.TurnMetadata["installation_id"] != "later-install" {
			t.Fatal("unrecognized client was captured or the new configuration was not saved", err, store, st)
		}
	case strings.HasPrefix(mode, "ws-replay"):
		if mode == "ws-replay-applied" {
			verifyObservedReplay(t, filepath.Join(root, "audit.rpc"), first, last)
		}
		if len(ends) != 2 || ends[0] != "response.completed resp_1" || ends[1] != "response.completed resp_3" ||
			len(keys) != 3 || keys[0] != keys[1] || keys[1] == keys[2] || last.Attempts != 2 ||
			first.AuthID == last.AuthID || last.Outcome != "succeeded" || st.Stats.Captured != 2 ||
			!slices.Equal(sent, []string{"configured-install", "configured-install", "configured-install"}) {
			t.Fatalf("WS replay lost wire result or final credential: %v / %v / %v / %+v", ends, keys, sent, last)
		}
	case mode == "sse-retry":
		if !slices.Equal(ends, []string{"HTTP 200", "target frame"}) || len(keys) != 2 || last.Attempts != 2 || last.Outcome != "succeeded" {
			t.Fatal("SSE retry lost final result", ends, keys, last)
		}
		if !waitFor(time.Second, func() bool {
			code, raw := get(managementBase + "/preview?record_id=" + last.RecordID)
			var preview previewDocument
			return code == 200 && json.Unmarshal(raw, &preview) == nil && preview.Reference.Available && preview.Reference.Attempt == 2
		}) {
			t.Fatal("SSE log did not correlate to the final attempt")
		}
	case mode == "sse-rebind":
		if err := <-switchResult; err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(ends, []string{"HTTP 200", "target frame"}) {
			t.Fatal(ends)
		}
		old, err := loadDocument(filepath.Join(root, "store.json"))
		if err != nil || len(old.Records) != 1 || len(old.Latest) != 0 {
			t.Fatal("original history lost", err, old)
		}
		next, err := loadDocument(filepath.Join(root, "new-store.json"))
		if err != nil || len(next.Records) != 0 || len(next.Latest) != 0 {
			t.Fatal("observation crossed into new store", err, next)
		}
	case mode == "ws-error":
		if last.Outcome != "failed" || last.Attempts != 1 || len(keys) != 1 {
			t.Fatal("lost terminal WS error", ends, keys, last)
		}
	case mode == "ws-cancel":
		if last.Outcome != "canceled" {
			t.Fatal("lost disconnect outcome", last)
		}
	case strings.HasPrefix(mode, "direct-"):
		if !slices.Equal(ends, []string{"HTTP 200", "target frame"}) || len(keys) != 0 || last.AuthID != "" || (mode != "direct-neutral" && last.Outcome != "succeeded") {
			t.Fatal("static executor attempted credential routing", ends, keys, last)
		}
		if mode == "direct-translated" && (last.SourceFormat != "openai-response" || last.ToFormat != "openai" || last.Attempts != 1 || last.AuthIndex != "") {
			t.Fatal("fixture did not exercise cross-format static execution", last)
		}
	}
}

func verifyObservedReplay(t *testing.T, path string, first, last requestContext) {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var outcomes []pluginapi.RequestCompletion
	for _, line := range strings.Split(string(raw), "\n") {
		method, body, _ := strings.Cut(line, " ")
		if method != "request.complete" {
			continue
		}
		var event pluginapi.RequestCompletion
		if err := json.Unmarshal([]byte(body), &event); err != nil {
			t.Fatal(err)
		}
		if event.RequestID == last.RequestID {
			outcomes = append(outcomes, event)
		}
	}
	if len(outcomes) != 2 || outcomes[0].StatusCode != 429 || outcomes[0].Metadata["pinned_auth_id"] != first.AuthID ||
		!excludedCredential(outcomes[1].Metadata, first.AuthID) || outcomes[1].StatusCode != 200 ||
		outcomes[0].TraceID != last.TraceID || outcomes[1].TraceID != last.TraceID ||
		outcomes[0].Metadata["execution_session_id"] != outcomes[1].Metadata["execution_session_id"] {
		t.Fatal("fixture did not exercise same-round CPA credential replay", outcomes)
	}
}
