package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

func testConfigKeyID(provider string) string { return provider + ":apikey:0123456789ab" }

func testEngine(t *testing.T) *engine {
	t.Helper()
	cfg := config{DataPath: filepath.Join(t.TempDir(), "headers.json"), ManagementBaseURL: "http://127.0.0.1:8317"}
	e := newEngine(cfg, func(index string) (string, string, error) {
		switch index {
		case "c":
			return "claude", "", nil
		case "o":
			return "codex", "", nil
		case "other":
			return "openai", "", nil
		case "oauth":
			// Older hosts do not classify the credential; the plugin keeps the
			// pre-v8.1.25 OAuth assumption for an empty account type.
			return "codex", "", nil
		default:
			return "", "", errors.New("not found")
		}
	})
	t.Cleanup(e.close)
	return e
}
func clientRequest(id, key, family, version string) pluginapi.RequestInterceptRequest {
	h := http.Header{"Authorization": {"Bearer " + key}, "Cookie": {"private-cookie"}, "X-Client-Request-Id": {"private-request"}, "X-Stainless-Retry-Count": {"3"}}
	if family == "claude" {
		h.Set("User-Agent", "claude-cli/"+version)
		h.Set("X-Stainless-Runtime-Version", "v26.3.0")
	} else {
		h.Set("User-Agent", "codex_cli_rs/"+version)
		h.Set("Originator", "codex_cli_rs")
		h.Set("X-Codex-Beta-Features", "multi_agent")
		h.Set(turnHeader, `{"installation_id":"selected-installation"}`)
		h.Set("Version", version)
	}
	return pluginapi.RequestInterceptRequest{RequestID: id, SourceFormat: "claude", Headers: h, Metadata: map[string]any{"request_path": "/v1/messages", "caller_scope": hash("cli-proxy-api:caller-scope:v1\x00" + key)}}
}
func observed(e *engine, key, family string) record {
	e.mu.Lock()
	defer e.mu.Unlock()
	var latest record
	caller := hash("cli-proxy-api:caller-scope:v1\x00" + key)
	for _, r := range e.doc.Records {
		if r.CallerID == caller && r.Family == family && r.LastSeen.After(latest.LastSeen) {
			latest = r
		}
	}
	return cloneRecord(latest)
}
func applyRecord(t *testing.T, e *engine, r record) {
	t.Helper()
	if err := e.mutate("apply", []string{r.ID}, ""); err != nil {
		t.Fatal(err)
	}
}
func after(e *engine, req pluginapi.RequestInterceptRequest, index string) http.Header {
	req.Metadata = map[string]any{"selected_auth_index": index, "request_path": "/v1/messages"}
	return e.after(req).Headers
}

func TestIsolationManualSnapshotsAndRetry(t *testing.T) {
	e := testEngine(t)
	key := "sk-test-caller-secret"
	first := clientRequest("first", key, "claude", "2.1.280")
	e.before(first)
	r := observed(e, key, "claude")
	e.before(clientRequest("codex", key, "codex", "0.155.0"))
	e.before(clientRequest("second", "sk-other-caller-secret", "claude", "2.1.281"))
	if len(e.doc.Records) != 3 {
		t.Fatalf("records = %d", len(e.doc.Records))
	}
	applyRecord(t, e, r)
	applyRecord(t, e, observed(e, key, "codex"))
	if got := after(e, first, "c"); len(got) != 0 {
		t.Fatalf("manual apply changed an existing request: %v", got)
	}
	next := clientRequest("next", key, "claude", "2.1.282")
	e.before(next)
	updated := observed(e, key, "claude")
	if updated.ID == r.ID {
		t.Fatal("changed headers retained content identity")
	}
	if _, ok := e.doc.Records[r.ID]; !ok {
		t.Fatal("new combination replaced previous record")
	}
	if got := after(e, next, "c").Get("User-Agent"); got != "claude-cli/2.1.280" {
		t.Fatalf("snapshot changed automatically: %s", got)
	}
	applyRecord(t, e, updated)
	if got := after(e, next, "c").Get("User-Agent"); got != "claude-cli/2.1.280" {
		t.Fatalf("retry changed snapshot: %s", got)
	}
	if got := after(e, next, "o").Get("User-Agent"); got != "codex_cli_rs/0.155.0" {
		t.Fatalf("used source format rather than selected provider: %s", got)
	}
	for _, index := range []string{"", "missing", "other"} {
		if got := after(e, next, index); len(got) != 0 {
			t.Fatalf("applied to unknown/unrelated provider %s", index)
		}
	}
	e.complete(pluginapi.RequestCompletion{RequestID: next.RequestID})
	if got := after(e, next, "c"); len(got) != 0 {
		t.Fatal("completed request retained state")
	}
	e.flush()
	raw, err := os.ReadFile(e.cfg.DataPath)
	if err != nil {
		t.Fatal(err)
	}
	for _, secret := range []string{key, "sk-other-caller-secret", "private-cookie", "private-request", "Authorization", "Cookie"} {
		if strings.Contains(string(raw), secret) {
			t.Fatalf("stored disallowed data %q", secret)
		}
	}
	info, _ := os.Stat(e.cfg.DataPath)
	if info.Mode().Perm() != 0600 {
		t.Fatalf("file permissions: %o", info.Mode().Perm())
	}
}

func TestCollectionReplaysReplacementAndUnknownClients(t *testing.T) {
	e := testEngine(t)
	key := "sk-one-client-key"
	req := clientRequest("1", key, "claude", "2.1.280")
	req.Headers.Set("X-Stainless-Arch", "arm64")
	e.before(req)
	r := observed(e, key, "claude")
	replay := clientRequest("1", key, "claude", "9.0.0")
	e.before(replay)
	if observed(e, key, "claude").ID != r.ID || e.stats.Captured != 1 {
		t.Fatal("replay recollected mutated headers")
	}
	req.RequestID = "2"
	req.Headers.Del("X-Stainless-Arch")
	e.before(req)
	if observed(e, key, "claude").Headers["X-Stainless-Arch"] != "" {
		t.Fatal("merged stale device fields into new observation")
	}
	for i, change := range []func(*pluginapi.RequestInterceptRequest){
		func(r *pluginapi.RequestInterceptRequest) { r.Headers.Set("User-Agent", "curl/8") },
		func(r *pluginapi.RequestInterceptRequest) { delete(r.Metadata, "caller_scope") },
		func(r *pluginapi.RequestInterceptRequest) { r.Metadata["source"] = "plugin_host_model_callback" },
		func(r *pluginapi.RequestInterceptRequest) { r.Headers["user-agent"] = []string{"claude-cli/evil"} },
		func(r *pluginapi.RequestInterceptRequest) {
			r.Headers.Set("X-Stainless-Arch", "arm64\r\nAuthorization: secret")
		},
		func(r *pluginapi.RequestInterceptRequest) { r.Headers.Set("Originator", "codex_cli_rs") },
	} {
		r := clientRequest(fmt.Sprint("skip", i), key, "claude", "2.1.999")
		change(&r)
		e.before(r)
	}
	if e.stats.Captured != 2 {
		t.Fatalf("captured unknown or malformed clients: %d", e.stats.Captured)
	}
}

func TestConfigAPIKeyProviderUsesSelectedCredentialNotMixedPool(t *testing.T) {
	e := testEngine(t)
	for _, tc := range []struct {
		id, want string
	}{
		{"claude:apikey:0123456789ab", "claude"},
		{"codex:apikey:0123456789ab", "codex"},
		{"gemini:apikey:0123456789ab", "gemini"},
		{"gemini-interactions:apikey:0123456789ab", "gemini-interactions"},
		{"xai:apikey:0123456789ab", "xai"},
		{"meta:apikey:0123456789ab", "meta"},
		{"vertex:apikey:0123456789ab", "vertex"},
		{"codex:apikey:0123456789ab-12", "codex"},
		{"openai-compatibility:aijws:e877f54e257d", "openai-compatible-aijws"},
		{"openai-compatibility:nested:name:e877f54e257d-1", "openai-compatible-nested:name"},
		{"openai-compatibility:openai-compatible-team:e877f54e257d", "openai-compatible-team"},
		{"openai-compatibility:openai-compatibility:e877f54e257d", "openai-compatibility"},
	} {
		if got, configKey, apiKey, err := e.selectedProvider(tc.id, "unavailable"); err != nil || got != tc.want || !configKey || !apiKey {
			t.Fatalf("config key %s resolved as %q (configKey=%t): %v", tc.id, got, configKey, err)
		}
	}
	for _, invalid := range []string{
		"codex:apikey:",
		"codex:apikey:0123456789a",
		"codex:apikey:0123456789abc",
		"codex:apikey:0123456789AB",
		"codex:apikey:0123456789ab-0",
		"codex:apikey:0123456789ab-01",
		"gemini:apikey:extra:0123456789ab",
		"openai-compatibility:",
		"openai-compatibility:aijws:",
		"openai-compatibility::0123456789ab",
		"openai-compatibility:aijws:e877f54e257d.json",
		"openai-compatibility:onlyonepart",
		"unrelated:apikey:0123456789ab",
	} {
		if _, _, _, err := e.selectedProvider(invalid, "unavailable"); err == nil {
			t.Fatalf("accepted invalid or unknown credential %q", invalid)
		}
	}
}

func TestOpenAICompatibilityAndNonTargetConfigKeysPassThrough(t *testing.T) {
	for _, applied := range []bool{false, true} {
		name := "without-applied-snapshot"
		if applied {
			name = "with-applied-snapshot"
		}
		t.Run(name, func(t *testing.T) {
			e := testEngine(t)
			key := "sk-compat-caller"
			if applied {
				for _, family := range []string{"claude", "codex"} {
					setupReq := clientRequest("setup-"+family, key, family, "2.1.280")
					if family == "codex" {
						setupReq = clientRequest("setup-codex", key, "codex", "0.160.0")
					}
					if out := e.before(setupReq); out.Terminate {
						t.Fatalf("setup %s rejected: %s", family, out.ResponseBody)
					}
					applyRecord(t, e, observed(e, key, family))
				}
			}
			for _, tc := range []struct {
				id, family, ua, model, selectedID, wantProvider string
			}{
				{"compat-codex", "codex", "Codex Desktop/0.167.0-alpha.3.2 (Windows 10.0.22631; x86_64) unknown (Codex Desktop; 26.1103.32239)", "aijws/gpt-6.1-sol", "openai-compatibility:aijws:e877f54e257d", "openai-compatible-aijws"},
				{"compat-claude", "claude", "claude-cli/2.1.280 (external, cli)", "aijws/claude-sonnet", "openai-compatibility:aijws:e877f54e257d", "openai-compatible-aijws"},
				{"compat-named-codex", "codex", "codex_cli_rs/0.167.0", "aijws/gpt-6.1-sol", "openai-compatibility:codex:e877f54e257d-1", "openai-compatible-codex"},
				{"long-compat-name", "codex", "codex_cli_rs/0.167.0", "plain-model", "openai-compatibility:" + strings.Repeat("a", 513) + ":e877f54e257d", ""},
				{"gemini-codex", "codex", "Codex Desktop/0.167.0-alpha.3.2 (Windows 10.0.22631; x86_64)", "gemini/gemini-2.5-pro", "gemini:apikey:0123456789ab", "gemini"},
			} {
				req := clientRequest(tc.id, key, tc.family, "0.167.0")
				req.Headers.Set("User-Agent", tc.ua)
				req.Model = tc.model
				req.Body = []byte(`{"model":"` + tc.model + `","messages":[{"role":"user","content":"hi"}]}`)
				if out := e.before(req); out.Terminate {
					t.Fatalf("%s before rejected: %s", tc.id, out.ResponseBody)
				}
				req.Metadata["selected_auth_id"] = tc.selectedID
				req.Metadata["selected_auth_index"] = "unavailable-in-get-runtime"
				out := e.after(req)
				if out.Terminate || len(out.Headers) != 0 || len(out.ClearHeaders) != 0 || len(out.Body) != 0 {
					t.Fatalf("%s was not passed through cleanly: %+v", tc.id, out)
				}
				e.complete(pluginapi.RequestCompletion{RequestID: req.RequestID, Outcome: "success"})
				e.flush()
				doc, err := loadDocument(e.cfg.DataPath)
				if err != nil {
					t.Fatal(err)
				}
				caller := req.Metadata["caller_scope"].(string)
				last := doc.Latest[callerFamilyID(caller, tc.family)]
				if last.RequestID != tc.id || last.Provider != tc.wantProvider {
					t.Fatalf("%s persisted request %q with provider %q, want %q", tc.id, last.RequestID, last.Provider, tc.wantProvider)
				}
			}
			if e.stats.Unresolved != 0 || e.stats.Injected != 0 || e.lookupError != "" {
				t.Fatalf("unexpected stats/error after passthrough: stats=%+v lookupError=%q", e.stats, e.lookupError)
			}
		})
	}
}

func TestRecognizesCurrentCodexClientsWithoutOriginator(t *testing.T) {
	for _, ua := range []string{"codex-tui/0.154.0 (Mac OS 26.5.2; arm64)", "codex-exec/0.154.0", "codex_exec/0.154.0", "codex_cli_rs/0.151.0", "codex_vscode/0.1.0", "codex_desktop/0.163.0", "codex-desktop/0.163.0", "codex_atlas/0.175.0", "codex_chatgpt_desktop/0.175.0", "Codex Desktop/0.163.0-alpha.11 (Mac OS 26.5.0; arm64) unknown (Codex Desktop; 26.1016.51333)"} {
		if got := familyOf(http.Header{"User-Agent": {ua}}); got != "codex" {
			t.Errorf("%s classified as %q", ua, got)
		}
	}
}

func TestClientCollection(t *testing.T) {
	const codexUA = "Codex Desktop/0.163.0-alpha.11 (Mac OS 26.5.0; arm64) unknown (Codex Desktop; 26.1016.51333)"
	for _, tc := range []struct {
		name, family, ua, originator string
	}{
		{"codex without originator", "codex", codexUA, ""},
		{"codex with originator", "codex", codexUA, "Codex Desktop"},
		{"codex originator only", "codex", "", "Codex Desktop"},
		{"hapi without originator", "codex", "hapi/0.166.0 (Debian 12.0.0; x86_64) unknown (hapi; 1)", ""},
		{"hapi with originator", "codex", "hapi/0.166.0 (Debian 12.0.0; x86_64) unknown (hapi; 1)", "hapi"},
		{"hapi originator only", "codex", "", "hapi"},
		{"claude desktop code", "claude", "claude-cli/2.1.303 (external, claude-desktop, agent-sdk/0.3.303)", ""},
		{"claude desktop gateway", "claude", "claude-cli/2.1.303 (external, claude-desktop-3p)", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := testEngine(t)
			const key = "sk-desktop-client-key"
			req := clientRequest("desktop", key, tc.family, "unused")
			req.Headers.Del("User-Agent")
			req.Headers.Del("Originator")
			if tc.ua != "" {
				req.Headers.Set("User-Agent", tc.ua)
			}
			if tc.originator != "" {
				req.Headers.Set("Originator", tc.originator)
			}
			if out := e.before(req); out.Terminate {
				t.Fatalf("desktop request rejected: %s", out.ResponseBody)
			}
			r := observed(e, key, tc.family)
			if r.ID == "" || e.stats.Captured != 1 || r.Headers["User-Agent"] != tc.ua || r.Headers["Originator"] != tc.originator {
				t.Fatalf("desktop fingerprint not captured intact: %+v", r)
			}
			e.flush()
			d, err := loadDocument(e.cfg.DataPath)
			if err != nil || d.Records[r.ID].ID != r.ID {
				t.Fatalf("desktop record did not survive reload: %v", err)
			}
		})
	}
}

func TestClientIdentityRejectsAmbiguityAndIgnoresLookalikes(t *testing.T) {
	for _, tc := range []struct {
		name, ua, originator string
		duplicate, reject    bool
	}{
		{"duplicate UA", "Codex Desktop/0.163.0", "", true, true},
		{"conflicting families", "claude-cli/2.1.303 (external, claude-desktop)", "Codex Desktop", false, true},
		{"UA lookalike", "Codex Desktop Helper/0.163.0", "", false, false},
		{"originator lookalike", "curl/8.0.0", "Codex Desktop Helper", false, false},
		{"unidentified SDK", "node", "", false, false},
		{"duplicate hapi UA", "hapi/0.166.0", "", true, true},
		{"conflicting hapi family", "claude-cli/2.1.303", "hapi", false, true},
		{"hapi UA lookalike", "hapi-helper/0.166.0", "", false, false},
		{"hapi originator lookalike", "curl/8.0.0", "hapi-helper", false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := testEngine(t)
			req := clientRequest("desktop", "sk-desktop-client-key", "claude", "unused")
			req.Headers.Set("User-Agent", tc.ua)
			if tc.originator != "" {
				req.Headers.Set("Originator", tc.originator)
			}
			if tc.duplicate {
				req.Headers["user-agent"] = []string{tc.ua}
			}
			out := e.before(req)
			if out.Terminate != tc.reject || tc.reject && out.StatusCode != 400 || e.stats.Captured != 0 {
				t.Fatalf("ambiguous or unrelated client handled incorrectly: %+v, captured=%d", out, e.stats.Captured)
			}
		})
	}
}

func TestFileCredentialProviderChangesAreNotCached(t *testing.T) {
	e := testEngine(t)
	current := "claude"
	accountType := "oauth"
	e.lookup = func(string) (string, string, error) { return current, accountType, nil }
	if got, configKey, apiKey, err := e.selectedProvider("credential.json", "same-index"); err != nil || got != "claude" || configKey || apiKey {
		t.Fatalf("first lookup: %s %v", got, err)
	}
	// A file-backed credential keeps its own auth_kind; CPA v8.1.25 preserves
	// an explicit API-key classification on credential files.
	current, accountType = "codex", "api_key"
	if got, configKey, apiKey, err := e.selectedProvider("credential.json", "same-index"); err != nil || got != "codex" || configKey || !apiKey {
		t.Fatalf("stale provider or auth kind after auth-file update: %s %v", got, err)
	}
	if got, configKey, apiKey, err := e.selectedProvider(testConfigKeyID("codex"), "same-index"); err != nil || got != "codex" || !configKey || !apiKey {
		t.Fatalf("configuration key classification: %s %v", got, err)
	}
}

func TestDeleteAndRestartPreserveAppliedSnapshot(t *testing.T) {
	e := testEngine(t)
	key := "sk-snapshot-key"
	e.before(clientRequest("1", key, "codex", "0.155.0"))
	r := observed(e, key, "codex")
	applyRecord(t, e, r)
	if err := e.mutate("delete", []string{r.ID}, ""); err != nil {
		t.Fatal(err)
	}
	e.close()
	restarted := newEngine(e.cfg, e.lookup)
	defer restarted.close()
	if len(restarted.doc.Records) != 0 || restarted.doc.Applied["codex"].Record.ID != r.ID {
		t.Fatal("delete or restart lost applied snapshot")
	}
	restarted.before(clientRequest("2", key, "claude", "2.1.280"))
	if got := after(restarted, pluginapi.RequestInterceptRequest{RequestID: "2"}, "o").Get("User-Agent"); got != "codex_cli_rs/0.155.0" {
		t.Fatalf("restored snapshot not applied: %s", got)
	}
	if err := restarted.mutate("disable", nil, "codex"); err != nil {
		t.Fatal(err)
	}
	restarted.before(clientRequest("3", key, "claude", "2.1.280"))
	if len(after(restarted, pluginapi.RequestInterceptRequest{RequestID: "3"}, "o")) != 0 {
		t.Fatal("disabled channel still applied to new request")
	}
}

func TestPersistenceFailureDoesNotPublishSelectionOrBlockCapture(t *testing.T) {
	e := testEngine(t)
	key := "sk-write-failure"
	e.before(clientRequest("1", key, "claude", "2.1.280"))
	r := observed(e, key, "claude")
	applyRecord(t, e, r)
	e.before(clientRequest("2", key, "claude", "2.1.281"))
	next := observed(e, key, "claude")
	e.write = func(string, []byte) error { return errors.New("disk unavailable") }
	if err := e.mutate("apply", []string{next.ID}, ""); err == nil {
		t.Fatal("reported successful save")
	}
	if e.doc.Applied["claude"].Record.ID != r.ID {
		t.Fatal("failed save changed active snapshot")
	}
	e.flush()
	if e.lastError == "" {
		t.Fatal("save failure invisible")
	}
	e.before(clientRequest("3", key, "claude", "2.1.282"))
	if e.stats.Captured != 3 {
		t.Fatal("write failure blocked capture")
	}
	e.write = atomicWrite
	e.flush()
	if e.saved != e.generation {
		t.Fatal("did not retry persistence")
	}
}

func TestDamagedOrUnsafeStorePreserved(t *testing.T) {
	e := testEngine(t)
	if err := os.WriteFile(e.cfg.DataPath, []byte("broken"), 0600); err != nil {
		t.Fatal(err)
	}
	other := newEngine(e.cfg, e.lookup)
	defer other.close()
	other.before(clientRequest("1", "sk-corrupt-file", "claude", "2.1.280"))
	other.flush()
	if !other.loadBlocked || other.lastError == "" {
		t.Fatal("did not surface invalid file")
	}
	raw, _ := os.ReadFile(e.cfg.DataPath)
	if string(raw) != "broken" {
		t.Fatal("overwrote corrupt file")
	}
	if err := other.mutate("disable", nil, "claude"); err == nil {
		t.Fatal("saved over corrupt store")
	}
	if err := saveDocument(e.cfg.DataPath, emptyDocument(), atomicWrite); err != nil {
		t.Fatal(err)
	}
	if err := other.reconfigure(e.cfg); err != nil {
		t.Fatal(err)
	}
	if other.loadBlocked {
		t.Fatal("reconfigure did not recover")
	}
	other.before(clientRequest("2", "sk-corrupt-file", "claude", "2.1.280"))
	r := observed(other, "sk-corrupt-file", "claude")
	r.Headers["Authorization"] = "Bearer hidden"
	r.ID = recordID(r.CallerID, r.Family, r.Headers)
	d := emptyDocument()
	d.Records[r.ID] = r
	if err := saveDocument(e.cfg.DataPath, d, atomicWrite); err != nil {
		t.Fatal(err)
	}
	if _, err := loadDocument(e.cfg.DataPath); err == nil {
		t.Fatal("loaded credential header from edited file")
	}
}

func TestConcurrentCaptureAndPersistenceDoesNotLoseRecords(t *testing.T) {
	e := testEngine(t)
	e.start()
	var wg sync.WaitGroup
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			for j := 0; j < 12; j++ {
				key := fmt.Sprintf("sk-concurrent-%02d-%02d", i, j)
				req := clientRequest(fmt.Sprintf("%d-%d", i, j), key, "claude", fmt.Sprintf("2.1.%d", j))
				e.before(req)
				r := observed(e, key, "claude")
				if err := e.mutate("apply", []string{r.ID}, ""); err != nil {
					t.Error(err)
				}
				after(e, req, "c")
				e.complete(pluginapi.RequestCompletion{RequestID: req.RequestID})
			}
		}(i)
	}
	wg.Wait()
	e.flush()
	d, err := loadDocument(e.cfg.DataPath)
	if err != nil {
		t.Fatal(err)
	}
	if len(d.Records) != 240 || e.stats.Captured != 240 {
		t.Fatalf("lost captures: %d / %d", len(d.Records), e.stats.Captured)
	}
	if len(e.pending) != 0 {
		t.Fatal("completed requests leaked")
	}
}

func TestCaptureDuringManualSaveRemainsDirtyAndSurvivesNextFlush(t *testing.T) {
	e := testEngine(t)
	key := "sk-overlapping-save"
	e.before(clientRequest("1", key, "claude", "2.1.280"))
	original := observed(e, key, "claude")
	e.write = func(path string, raw []byte) error {
		e.before(clientRequest("2", key, "claude", "2.1.281"))
		return atomicWrite(path, raw)
	}
	applyRecord(t, e, original)
	e.write = atomicWrite
	e.flush()
	d, err := loadDocument(e.cfg.DataPath)
	if err != nil {
		t.Fatal(err)
	}
	if len(d.Records) != 2 || d.Records[original.ID].ID != original.ID || d.Applied["claude"].Record.ID != original.ID {
		t.Fatal("concurrent observation lost or selection drifted")
	}
}

func TestReconfigurePreservesInFlightSnapshotsAndExpiry(t *testing.T) {
	e := testEngine(t)
	key := "sk-reconfigure"
	e.before(clientRequest("1", key, "claude", "2.1.280"))
	applyRecord(t, e, observed(e, key, "claude"))
	inFlight := clientRequest("2", key, "claude", "2.1.280")
	e.before(inFlight)
	cfg := e.cfg
	cfg.DataPath = filepath.Join(t.TempDir(), "new.json")
	if err := e.reconfigure(cfg); err != nil {
		t.Fatal(err)
	}
	if got := after(e, inFlight, "c").Get("User-Agent"); got != "claude-cli/2.1.280" {
		t.Fatal("reconfigure changed in-flight request")
	}
	old := e.pending["2"]
	old.Started = time.Now().Add(-25 * time.Hour)
	e.pending["2"] = old
	e.expire()
	if _, ok := e.pending["2"]; ok {
		t.Fatal("expired request retained")
	}
}

func TestManagementVersionValidationAndStaticResources(t *testing.T) {
	e, _, auth := nativeFixtureEngine(t, `{}`)
	key := "sk-management-secret"
	e.before(clientRequest("1", key, "claude", "2.1.280"))
	r := observed(e, key, "claude")
	for _, tc := range []struct {
		method, path, body string
		status             int
	}{
		{"POST", "apply", `{"record_id":"` + r.ID + `","revision":"stale"}`, 400},
		{"GET", "apply", "", 405},
		{"POST", "apply", `{"record_id":"x","extra":true}`, 400},
		{"POST", "disable", `{"family":"claude"} {}`, 400},
		{"POST", "disable", `{"family":"gemini"}`, 400},
		{"GET", "records", "", 200},
		{"GET", "missing", "", 404},
	} {
		got := e.management(pluginapi.ManagementRequest{Method: tc.method, Path: managementBase + "/" + tc.path, Body: []byte(tc.body)})
		if got.StatusCode != tc.status {
			t.Fatalf("%s %s status=%d body=%s", tc.method, tc.path, got.StatusCode, got.Body)
		}
	}
	for _, path := range []string{"/settings", "/app.js", "/bridge.js", "/style.css"} {
		got := e.management(pluginapi.ManagementRequest{Method: "GET", Path: resourceBase + path})
		if got.StatusCode != 200 || len(got.Body) == 0 || strings.Contains(string(got.Body), key) {
			t.Fatalf("invalid static resource %s", path)
		}
	}
	body, _ := json.Marshal(map[string]string{"record_id": r.ID})
	if got := e.management(pluginapi.ManagementRequest{Method: "POST", Path: managementBase + "/apply", Headers: auth, Body: body}); got.StatusCode != 200 {
		t.Fatalf("apply: %s", got.Body)
	}
}

func TestContentIdentityDedupSortingAndBatchDeletion(t *testing.T) {
	e := testEngine(t)
	key := "sk-combinations"
	req := clientRequest("first", key, "codex", "1.0")
	e.before(req)
	a := observed(e, key, "codex")
	req.RequestID = "second"
	req.Headers.Set("Originator", "codex_other")
	e.before(req)
	b := observed(e, key, "codex")
	req.RequestID = "third"
	req.Headers.Del("Originator")
	e.before(req)
	c := observed(e, key, "codex")
	req = clientRequest("repeat", key, "codex", "1.0")
	e.before(req)
	again := observed(e, key, "codex")
	if len(e.doc.Records) != 3 || again.ID != a.ID || again.FirstSeen != a.FirstSeen || !again.LastSeen.After(a.LastSeen) {
		t.Fatal("content dedup wrong")
	}
	response := e.management(pluginapi.ManagementRequest{Method: "GET", Path: managementBase + "/records"})
	var listing struct {
		Records []record `json:"records"`
	}
	json.Unmarshal(response.Body, &listing)
	if len(listing.Records) != 3 || listing.Records[0].ID != a.ID || listing.Records[1].ID != c.ID {
		t.Fatal("last request ordering wrong")
	}
	applyRecord(t, e, a)
	if err := e.mutate("delete", []string{a.ID, b.ID, strings.Repeat("f", 64)}, ""); err != nil {
		t.Fatal(err)
	}
	if len(e.doc.Records) != 1 || e.doc.Applied["codex"].Record.ID != a.ID {
		t.Fatal("batch deletion affected snapshot")
	}
	if err := e.mutate("delete", []string{a.ID, b.ID}, ""); err != nil {
		t.Fatal("delete not idempotent", err)
	}
	req.RequestID = "recapture"
	e.before(req)
	if len(e.doc.Records) != 2 {
		t.Fatal("deleted combination could not be recollected")
	}
}
func TestBatchDeleteFailureAndConcurrentRecollection(t *testing.T) {
	e := testEngine(t)
	key := "sk-delete-race"
	e.before(clientRequest("a", key, "codex", "a"))
	a := observed(e, key, "codex")
	e.before(clientRequest("b", key, "codex", "b"))
	b := observed(e, key, "codex")
	e.write = func(string, []byte) error { return errors.New("disk unavailable") }
	if err := e.mutate("delete", []string{a.ID, b.ID}, ""); err == nil || len(e.doc.Records) != 2 {
		t.Fatal("failed deletion published")
	}
	e.write = func(path string, raw []byte) error {
		e.before(clientRequest("new-a", key, "codex", "a"))
		return atomicWrite(path, raw)
	}
	if err := e.mutate("delete", []string{a.ID, b.ID}, ""); err != nil {
		t.Fatal(err)
	}
	e.write = atomicWrite
	e.flush()
	doc, err := loadDocument(e.cfg.DataPath)
	if err != nil || len(doc.Records) != 1 || doc.Records[a.ID].ID != a.ID {
		t.Fatal("lost concurrent recollection", err)
	}
}
func TestLatestContextUsesRequestStartOrderAndLastAttempt(t *testing.T) {
	e := testEngine(t)
	key := "sk-route-order"
	old := clientRequest("old", key, "codex", "1")
	old.TraceID = "old-trace"
	e.before(old)
	newer := clientRequest("new", key, "codex", "2")
	newer.TraceID = "new-trace"
	e.before(newer)
	newer.Model = "model-1"
	after(e, newer, "c")
	newer.Model = "model-2"
	after(e, newer, "o")
	e.complete(pluginapi.RequestCompletion{RequestID: "new"})
	after(e, old, "c")
	e.complete(pluginapi.RequestCompletion{RequestID: "old"})
	r := observed(e, key, "codex")
	last := e.doc.Latest[callerFamilyID(r.CallerID, r.Family)]
	if last.TraceID != "new-trace" || last.Provider != "codex" || last.Model != "model-2" || last.Attempts != 2 {
		t.Fatal("latest route lost", last)
	}
	e.flush()
	doc, err := loadDocument(e.cfg.DataPath)
	if err != nil || len(doc.Latest) != 1 {
		t.Fatal("request context did not survive reload", err)
	}
}
func TestPreviewDeletedAppliedSnapshotAndStrictMutationInputs(t *testing.T) {
	e := previewFixture(t, `{}`, ruleVersion)
	r := previewRecord(t, e, "codex")
	applyRecord(t, e, r)
	if err := e.mutate("delete", []string{r.ID}, ""); err != nil {
		t.Fatal(err)
	}
	response := e.management(pluginapi.ManagementRequest{Method: "GET", Path: managementBase + "/preview", Query: map[string][]string{"applied_family": {"codex"}}, Headers: previewHeaders()})
	if response.StatusCode != 200 || !strings.Contains(string(response.Body), codexDefaultUA) {
		t.Fatal("deleted snapshot preview failed", string(response.Body))
	}
	for _, body := range []string{`{"record_id":"` + r.ID + `"}`, `{"record_ids":[]}`, `{"record_ids":["bad"]}`, `{"record_ids":["` + r.ID + `"],"family":"codex"}`} {
		response = e.management(pluginapi.ManagementRequest{Method: "POST", Path: managementBase + "/delete", Body: []byte(body)})
		if response.StatusCode != 400 {
			t.Fatal("invalid deletion accepted", body)
		}
	}
}

func TestRecordLimitPreservesCombinationsAndStillRefreshesExisting(t *testing.T) {
	e := testEngine(t)
	key := "sk-limit-key"
	for i := 0; i < maxRecords; i++ {
		e.before(clientRequest(fmt.Sprint(i), fmt.Sprintf("%s-%d", key, i), "codex", fmt.Sprint(i)))
	}
	first := clientRequest("repeat-0", key+"-0", "codex", "0")
	e.before(first)
	existing := observed(e, key+"-0", "codex")
	e.before(clientRequest("over-limit", key, "codex", "extra"))
	if len(e.doc.Records) != maxRecords || existing.Headers["User-Agent"] != first.Headers.Get("User-Agent") || e.stats.Captured != uint64(maxRecords+1) || !strings.Contains(e.lastError, "上限") {
		t.Fatal("record cap overwrote or stopped refreshing existing combinations")
	}
}

func TestMismatchedClientGetsStableCodexInstallation(t *testing.T) {
	e := testEngine(t)
	key := "sk-dsh-mismatch"
	e.before(clientRequest("setup-codex", key, "codex", "0.155.0"))
	applyRecord(t, e, observed(e, key, "codex"))

	caller := hash("cli-proxy-api:caller-scope:v1\x00" + key)
	chat := pluginapi.RequestInterceptRequest{
		RequestID: "dsh-chat", SourceFormat: "openai",
		Headers: http.Header{
			"Authorization": {"Bearer " + key},
			"User-Agent":    {"deepseek-harness/0.2.2-rc.5 (+https://github.com/deepseek-ai/deepseek-harness) dsh-profile/web"},
		},
		Body:     []byte(`{"model":"gpt-6.2-sol","messages":[{"role":"user","content":"hi"}]}`),
		Metadata: map[string]any{"caller_scope": caller, "request_path": "/v1/chat/completions"},
	}
	if out := e.before(chat); out.Terminate {
		t.Fatal(out)
	}
	chat.Metadata["selected_auth_index"] = "o"
	out := e.after(chat)
	if out.Terminate {
		t.Fatal(out)
	}
	if out.Headers.Get("User-Agent") != "codex_cli_rs/0.155.0" || out.Headers.Get("Originator") != "codex_cli_rs" || out.Headers.Get("X-Codex-Beta-Features") != "multi_agent" {
		t.Fatalf("identity headers not applied: %v", out.Headers)
	}
	turn := parseTurnHeader(t, out.Headers)
	if turn["installation_id"] != "selected-installation" || turn["session_id"] == "" || turn["session_id"] != turn["thread_id"] || turn["window_id"] != turn["session_id"].(string)+":0" {
		t.Fatalf("stable identity not completed in header: %v", turn)
	}
	if out.Headers.Get("Thread-Id") != turn["session_id"] || out.Headers.Get("X-Codex-Window-Id") != turn["window_id"] {
		t.Fatalf("companion headers missing: %v", out.Headers)
	}
	if turn["sandbox"] != "none" || turn["turn_trigger"] != "user" || turn["workspace_kind"] != "projectless" {
		t.Fatalf("synthesized members missing: %v", turn)
	}
	if out.Body != nil {
		t.Fatalf("chat payload must remain chat-shaped: %s", out.Body)
	}

	responses := pluginapi.RequestInterceptRequest{
		RequestID: "dsh-responses", SourceFormat: "openai-response",
		Headers: http.Header{
			"Authorization": {"Bearer " + key},
			"User-Agent":    {"deepseek-harness/0.2.2-rc.5 (+https://github.com/deepseek-ai/deepseek-harness) dsh-profile/web"},
		},
		Body:     []byte(`{"model":"gpt-6.2-sol","input":"hi"}`),
		Metadata: map[string]any{"caller_scope": caller, "request_path": "/v1/responses"},
	}
	if out := e.before(responses); out.Terminate {
		t.Fatal(out)
	}
	responses.Metadata["selected_auth_index"] = "o"
	out = e.after(responses)
	if out.Terminate {
		t.Fatal(out)
	}
	turn = parseTurnHeader(t, out.Headers)
	if turn["installation_id"] != "selected-installation" {
		t.Fatalf("stable installation not completed in header: %v", turn)
	}
	var body map[string]any
	if err := json.Unmarshal(out.Body, &body); err != nil {
		t.Fatalf("missing Responses body completion: %v %s", err, out.Body)
	}
	metadata, _ := body["client_metadata"].(map[string]any)
	if metadata["x-codex-installation-id"] != "selected-installation" || metadata["x-codex-turn-metadata"] != out.Headers.Get(turnHeader) ||
		metadata["session_id"] != turn["session_id"] || metadata["turn_id"] != turn["turn_id"] || metadata["x-codex-window-id"] != turn["window_id"] {
		t.Fatalf("client_metadata not aligned with header: %v", body)
	}

	codex := clientRequest("codex-no-completion", key, "codex", "0.155.1")
	codex.Headers.Del(turnHeader)
	if out := e.before(codex); out.Terminate {
		t.Fatal(out)
	}
	codex.Metadata["selected_auth_index"] = "o"
	if out := e.after(codex); out.Headers.Get(turnHeader) != "" {
		t.Fatalf("matched Codex client unexpectedly gained metadata: %q", out.Headers.Get(turnHeader))
	}
}

func parseTurnHeader(t *testing.T, h http.Header) map[string]any {
	t.Helper()
	raw := h.Get(turnHeader)
	if raw == "" {
		t.Fatalf("missing %s", turnHeader)
	}
	var out map[string]any
	if err := json.Unmarshal([]byte(raw), &out); err != nil {
		t.Fatalf("invalid turn metadata %q: %v", raw, err)
	}
	return out
}
