package main

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

type nativeFixture struct {
	mu          sync.Mutex
	doc         map[string]any
	writes      int
	conflict    bool
	rejectWrite bool
	version     string
	noETag      bool
}

func (f *nativeFixture) etag() string {
	raw, _ := json.Marshal(f.doc)
	return `"` + hash(string(raw)) + `"`
}
func nativeFixtureEngine(t *testing.T, raw string) (*engine, *nativeFixture, http.Header) {
	t.Helper()
	e := testEngine(t)
	doc, err := decodeConfig([]byte(raw))
	if err != nil {
		t.Fatal(err)
	}
	f := &nativeFixture{doc: doc, version: ruleVersion}
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		if r.Header.Get("Authorization") != "Bearer fake-management" {
			w.WriteHeader(401)
			return
		}
		if r.URL.Path != "/v8/management/config" {
			w.WriteHeader(404)
			return
		}
		w.Header().Set("X-CPA-VERSION", f.version)
		w.Header().Set("Content-Type", "application/json")
		if !f.noETag {
			w.Header().Set("ETag", f.etag())
		}
		if r.Method == "GET" {
			json.NewEncoder(w).Encode(f.doc)
			return
		}
		if r.Method != "PUT" {
			w.WriteHeader(405)
			return
		}
		f.writes++
		if f.conflict {
			f.conflict = false
			f.doc["external-edit"] = true
			w.WriteHeader(412)
			return
		}
		if r.Header.Get("If-Match") != f.etag() {
			w.WriteHeader(412)
			return
		}
		if f.rejectWrite {
			w.WriteHeader(500)
			return
		}
		var next map[string]any
		d := json.NewDecoder(r.Body)
		d.UseNumber()
		if d.Decode(&next) != nil {
			w.WriteHeader(400)
			return
		}
		f.doc = next
		w.Header().Set("ETag", f.etag())
		w.Write([]byte(`{"ok":true}`))
	}))
	t.Cleanup(s.Close)
	e.cfg.ManagementBaseURL = s.URL
	return e, f, http.Header{"Authorization": {"Bearer fake-management"}}
}
func captureNative(t *testing.T, e *engine, family, version string) record {
	t.Helper()
	r := clientRequest("capture-"+family+version, "sk-native-apply", family, version)
	if family == "codex" {
		r.Headers.Set("User-Agent", "codex_cli_rs/"+version+" (Linux; x86_64)")
	} else {
		r.Headers.Set("X-Stainless-Future", "snapshot-extra")
		r.Headers.Set("Anthropic-Beta", "one,two,one")
	}
	if out := e.before(r); out.Terminate {
		t.Fatal(string(out.ResponseBody))
	}
	return observed(e, "sk-native-apply", family)
}

func nativeManagementResult(t *testing.T, e *engine, auth http.Header, action, payload string) mutationResult {
	t.Helper()
	response := e.management(pluginapi.ManagementRequest{Method: "POST", Path: managementBase + "/" + action, Headers: auth, Body: []byte(payload)})
	var result mutationResult
	if response.StatusCode != 200 || json.Unmarshal(response.Body, &result) != nil || !result.OK {
		t.Fatalf("%s: %d %s", action, response.StatusCode, response.Body)
	}
	if (result.VersionWarning != "") != strings.Contains(string(response.Body), `"version_warning"`) {
		t.Fatal("warning field should be omitted when empty", string(response.Body))
	}
	return result
}

func TestNativeApplyAndDisable(t *testing.T) {
	for _, version := range []string{ruleVersion, "8.1.21", "v9.0.0", "10.0.0-rc.1"} {
		for _, family := range []string{"claude", "codex"} {
			t.Run(version+"/"+family, func(t *testing.T) {
				e, f, auth := nativeFixtureEngine(t, `{"unrelated":"keep"}`)
				original := copyObject(f.doc)
				f.version = version
				r := captureNative(t, e, family, "2.1.280")
				result := nativeManagementResult(t, e, auth, "apply", `{"record_id":"`+r.ID+`"}`)
				if (result.VersionWarning != "") != (version != ruleVersion) || e.doc.Applied[family].Native == nil {
					t.Fatal("apply did not succeed with the expected warning", result)
				}
				stored, err := os.ReadFile(e.cfg.DataPath)
				if err != nil || strings.Contains(string(stored), "version_warning") {
					t.Fatal("transient warning persisted", err)
				}
				result = nativeManagementResult(t, e, auth, "disable", `{"family":"`+family+`"}`)
				if (result.VersionWarning != "") != (version != ruleVersion) || len(e.doc.Applied) != 0 || !reflect.DeepEqual(f.doc, original) {
					t.Fatal("disable did not restore original config", result, f.doc)
				}
			})
		}
	}
}

func TestNativeRejectsUnavailableVersionsAndMissingETag(t *testing.T) {
	for _, version := range []string{"", "dev", "8.1.19", "8.1.20-rc.1"} {
		t.Run(version, func(t *testing.T) {
			e, f, auth := nativeFixtureEngine(t, `{}`)
			f.version = version
			r := captureNative(t, e, "codex", "0.160.0")
			response := e.management(pluginapi.ManagementRequest{Method: "POST", Path: managementBase + "/apply", Headers: auth, Body: []byte(`{"record_id":"` + r.ID + `"}`)})
			if response.StatusCode != 409 || !strings.Contains(string(response.Body), "最低兼容版本") || f.writes != 0 || len(e.doc.Applied) != 0 {
				t.Fatalf("unusable version accepted: %d %s", response.StatusCode, response.Body)
			}
		})
	}
	e, f, auth := nativeFixtureEngine(t, `{}`)
	f.version, f.noETag = "9.0.0", true
	r := captureNative(t, e, "codex", "0.160.0")
	if _, err := e.nativeMutate(auth, "apply", r.ID, ""); err == nil || !strings.Contains(err.Error(), "ETag") || f.writes != 0 {
		t.Fatal("new version bypassed ETag requirement", err)
	}
}
func TestNativeApplySwitchDisableRestoresOnlyOwnedFields(t *testing.T) {
	e, f, auth := nativeFixtureEngine(t, `{"oauth":{"providers":{"codex":{"header-defaults":{"user-agent":"original"}}}},"api-keys":{"codex":[{"keys":[{"api-key":"PRIVATE_KEY","auth_index":"key1","headers":{"X-Unrelated":"keep"}}]}]},"unrelated":123}`)
	original := copyObject(f.doc)
	r := captureNative(t, e, "codex", "0.160.0")
	if _, err := e.nativeMutate(auth, "apply", r.ID, ""); err != nil {
		t.Fatal(err)
	}
	if nestedValue(f.doc, "oauth", "providers", "codex", "header-defaults", "user-agent") != nil {
		t.Fatal("non-empty Codex header-defaults.user-agent was not removed")
	}
	if nestedValue(f.doc, "oauth", "providers", "codex", "header-defaults", "beta-features") != nil {
		t.Fatal("Codex header-defaults.beta-features was written")
	}
	key, err := apiKeyObject(f.doc, "codex", "key1")
	if err != nil || !sameStoredJSON(key["headers"], map[string]string{"X-Unrelated": "keep"}) {
		t.Fatal("credential headers changed", err)
	}
	if disabled, ok := boolAt(key, "disable-codex-cloaking"); !ok || !disabled {
		t.Fatal("API-key cloaking switch not disabled")
	}
	if disabled, ok := boolAt(f.doc, "upstream", "codex", "disable-codex-cloaking"); !ok || !disabled {
		t.Fatal("global Codex cloaking switch not disabled")
	}
	s := e.doc.Applied["codex"].Native
	if s == nil {
		t.Fatal("missing native state")
	}
	for _, c := range s.Changes {
		for _, part := range c.Path {
			if part == "header-defaults" && c.After != nil {
				t.Fatalf("Codex header-defaults was written: %+v", c)
			}
		}
	}
	r2 := captureNative(t, e, "codex", "0.170.0")
	if _, err := e.nativeMutate(auth, "apply", r2.ID, ""); err != nil {
		t.Fatal(err)
	}
	f.doc["unrelated"] = json.Number("456")
	if _, err := e.nativeMutate(auth, "disable", "", "codex"); err != nil {
		t.Fatal(err)
	}
	original["unrelated"] = json.Number("456")
	if !reflect.DeepEqual(f.doc, original) {
		a, _ := json.Marshal(f.doc)
		b, _ := json.Marshal(original)
		t.Fatalf("restore mismatch\n%s\n%s", a, b)
	}
	if len(e.doc.Applied) != 0 {
		t.Fatal("snapshot still enabled")
	}
	raw, _ := os.ReadFile(e.cfg.DataPath)
	if strings.Contains(string(raw), "PRIVATE_KEY") || strings.Contains(string(raw), "fake-management") {
		t.Fatal("secret persisted")
	}
}
func TestNativeConflictAndCompensatingRollback(t *testing.T) {
	for _, version := range []string{ruleVersion, "v9.0.0"} {
		t.Run(version, func(t *testing.T) {
			t.Run("etag", func(t *testing.T) {
				e, f, auth := nativeFixtureEngine(t, `{}`)
				f.version = version
				r := captureNative(t, e, "claude", "2.1.280")
				f.conflict = true
				if _, err := e.nativeMutate(auth, "apply", r.ID, ""); err == nil {
					t.Fatal("stale write accepted")
				}
				if len(e.doc.Applied) != 0 || len(e.doc.Recovery) != 0 || len(f.doc) != 1 || f.doc["external-edit"] != true {
					t.Fatal("conflict lost external edit", f.doc)
				}
			})
			t.Run("external owned field", func(t *testing.T) {
				e, f, auth := nativeFixtureEngine(t, `{}`)
				f.version = version
				r := captureNative(t, e, "claude", "2.1.280")
				if _, err := e.nativeMutate(auth, "apply", r.ID, ""); err != nil {
					t.Fatal(err)
				}
				object(nestedValue(f.doc, "upstream", "claude", "header-defaults"))["user-agent"] = "external"
				if _, err := e.nativeMutate(auth, "disable", "", "claude"); err == nil {
					t.Fatal("overwrote external owned field")
				}
				if textAt(f.doc, "upstream", "claude", "header-defaults", "user-agent") != "external" || len(e.doc.Applied) != 1 {
					t.Fatal("conflict changed active state")
				}
			})
			t.Run("final store write", func(t *testing.T) {
				e, f, auth := nativeFixtureEngine(t, `{"unrelated":"keep"}`)
				f.version = version
				r := captureNative(t, e, "codex", "0.160.0")
				original := copyObject(f.doc)
				calls := 0
				e.write = func(path string, raw []byte) error {
					calls++
					if calls == 2 {
						return errors.New("disk full")
					}
					return atomicWrite(path, raw)
				}
				if _, err := e.nativeMutate(auth, "apply", r.ID, ""); err == nil {
					t.Fatal("save error hidden")
				}
				if !reflect.DeepEqual(f.doc, original) || len(e.doc.Applied) != 0 || len(e.doc.Recovery) != 0 {
					t.Fatal("native save not rolled back", f.doc)
				}
			})
		})
	}
}
func TestCrashJournalRecoveryAndRequestBlocking(t *testing.T) {
	for _, version := range []string{ruleVersion, "v9.0.0"} {
		t.Run(version, func(t *testing.T) {
			e, f, auth := nativeFixtureEngine(t, `{}`)
			r := captureNative(t, e, "codex", "0.160.0")
			b, err := e.nativeBundle(auth)
			if err != nil {
				t.Fatal(err)
			}
			original := cloneBundle(b)
			n, err := planNative(b, r)
			if err != nil {
				t.Fatal(err)
			}
			changes, err := transactionChanges(original, b, n.Changes)
			if err != nil {
				t.Fatal(err)
			}
			e.doc.Recovery = changes
			if err := saveDocument(e.cfg.DataPath, e.doc, e.write); err != nil {
				t.Fatal(err)
			}
			if err := e.writeBundle(auth, original, b, changes); err != nil {
				t.Fatal(err)
			}
			restarted := newEngine(e.cfg, e.lookup)
			defer restarted.close()
			if out := restarted.before(clientRequest("blocked", "sk-blocked", "codex", "0.160.0")); !out.Terminate || out.StatusCode != 503 {
				t.Fatal("unrecovered request accepted")
			}
			f.mu.Lock()
			f.version = version
			f.mu.Unlock()
			result := nativeManagementResult(t, restarted, auth, "recover", `{}`)
			if (result.VersionWarning != "") != (version != ruleVersion) {
				t.Fatal("recovery warning did not use the current host version", result)
			}
			if len(restarted.doc.Recovery) != 0 || len(f.doc) != 0 {
				t.Fatal("recovery incomplete", f.doc)
			}
		})
	}
}
func TestClaudeDefaultsKeepCallerOwnedHeaderFallback(t *testing.T) {
	e, _, auth := nativeFixtureEngine(t, `{"api-keys":{"claude":[{"keys":[{"auth_index":"key1","api-key":"fake"}]}]}}`)
	r := captureNative(t, e, "claude", "2.1.280")
	if _, err := e.nativeMutate(auth, "apply", r.ID, ""); err != nil {
		t.Fatal(err)
	}
	for _, index := range []string{"key1", "new-key"} {
		req := clientRequest(index, "sk-other", "claude", "2.0.0")
		e.before(req)
		req.Metadata["selected_auth_index"] = index
		req.Metadata["selected_auth_id"] = testConfigKeyID("claude")
		out := e.after(req)
		if out.Terminate || out.Headers.Get("User-Agent") != r.Headers["User-Agent"] || out.Headers.Get("Anthropic-Beta") != "" {
			t.Fatal("missing caller-owned fallback or overridden native Beta policy", out)
		}
		if out.Headers.Get("X-Stainless-Future") != "snapshot-extra" {
			t.Fatal("missing fallback")
		}
	}
}

func TestBetaFallbackDoesNotDependOnTransport(t *testing.T) {
	e, f, auth := nativeFixtureEngine(t, `{"api-keys":{"codex":[{"keys":[{"auth_index":"key1","api-key":"fake"}]}]}}`)
	saveConfiguration(t, e, auth, codexDraft("codex_cli_rs/0.160.0 (Linux; x86_64)"))
	if nestedValue(f.doc, "oauth", "providers", "codex", "header-defaults") != nil {
		t.Fatal("Codex header-defaults were written", f.doc)
	}
	for _, transport := range []string{"http", "websocket"} {
		for _, index := range []string{"key1", "new-key"} {
			t.Run(transport+"/"+index, func(t *testing.T) {
				req := clientRequest(transport+index, "sk-beta", "codex", "0.160.0")
				if transport == "websocket" {
					req.Headers.Set("Upgrade", "websocket")
				}
				if out := e.before(req); out.Terminate {
					t.Fatal(out)
				}
				req.Metadata["selected_auth_index"] = index
				req.Metadata["selected_auth_id"] = testConfigKeyID("codex")
				out := e.after(req)
				if out.Terminate || out.Headers.Get("X-Codex-Beta-Features") != "multi_agent" || out.Headers.Get("User-Agent") != e.doc.Applied["codex"].Record.Headers["User-Agent"] {
					t.Fatalf("incorrect native/callback priority: %+v", out)
				}
				e.complete(pluginapi.RequestCompletion{RequestID: req.RequestID})
			})
		}
	}
}

func TestInheritedHeaderSpellingDoesNotCreateAmbiguousOverride(t *testing.T) {
	e, f, auth := nativeFixtureEngine(t, `{"api-keys":{"claude":[{"headers":{"user-agent":"group-original"},"keys":[{"auth_index":"key1"}]}]}}`)
	r := captureNative(t, e, "claude", "2.1.280")
	if _, err := e.nativeMutate(auth, "apply", r.ID, ""); err != nil {
		t.Fatal(err)
	}
	key, ok := selectedKey(f.doc, "claude", "key1")
	if !ok {
		t.Fatal("key missing")
	}
	count := 0
	for name, value := range object(key["headers"]) {
		if strings.EqualFold(name, "User-Agent") {
			count++
			if value != "group-original" {
				t.Fatal("changed inherited user value")
			}
		}
	}
	if count != 1 {
		t.Fatal("ambiguous case variants")
	}
}

func TestNativeRestorePreservesAbsentAndNullContainers(t *testing.T) {
	for _, null := range []bool{false, true} {
		name := "absent"
		if null {
			name = "null"
		}
		t.Run(name, func(t *testing.T) {
			initial := `{}`
			if null {
				initial = `{"upstream":{"claude":{"header-defaults":null}}}`
			}
			e, f, auth := nativeFixtureEngine(t, initial)
			originalConfig := copyObject(f.doc)
			r := captureNative(t, e, "claude", "2.1.280")
			b, err := e.nativeBundle(auth)
			if err != nil {
				t.Fatal(err)
			}
			original := cloneBundle(b)
			n, err := planNative(b, r)
			if err != nil {
				t.Fatal(err)
			}
			changes, err := transactionChanges(original, b, n.Changes)
			if err != nil {
				t.Fatal(err)
			}
			e.doc.Recovery = changes
			if err := e.writeBundle(auth, original, b, changes); err != nil {
				t.Fatal(err)
			}
			if _, err := e.nativeMutate(auth, "recover", "", ""); err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(f.doc, originalConfig) {
				t.Fatalf("container shape not restored\n%v\n%v", f.doc, originalConfig)
			}
		})
	}
}
func TestIncompleteCapturedIdentityCanBeCompleted(t *testing.T) {
	e, _, auth := nativeFixtureEngine(t, `{"upstream":{"codex":{"disable-codex-cloaking":true}},"oauth":{"providers":{"codex":{"header-defaults":{"user-agent":"codex_cli_rs/0.160.0 (Windows 11; x64)"}}}}}`)
	r := clientRequest("no-ua", "sk-native-os", "codex", "0.160.0")
	r.Headers.Del("User-Agent")
	e.before(r)
	selected := observed(e, "sk-native-os", "codex")
	if _, err := e.nativeMutate(auth, "apply", selected.ID, ""); err == nil {
		t.Fatal("captured identity without UA was applied")
	}
	draft := configurationDraft{Family: "codex", Headers: cloneHeaders(selected.Headers), TurnMetadata: cloneHeaders(selected.TurnMetadata), SourceRecordID: selected.ID}
	draft.Headers["User-Agent"] = "codex_cli_rs/0.160.0 (Windows 11; x64)"
	saveConfiguration(t, e, auth, draft)
	r = clientRequest("rewrite", "sk-native-os", "codex", "0.160.0")
	r.Headers.Set("User-Agent", "codex_cli_rs/0.160.0 (Linux; x86_64)")
	r.Headers.Set(turnHeader, `{"sandbox":"seccomp","workspaces":{"/a/project":{}}}`)
	e.before(r)
	r.Metadata = map[string]any{"selected_auth_index": "o"}
	out := e.after(r)
	if out.Terminate || !strings.Contains(out.Headers.Get(turnHeader), `C:\\Users\\developer\\Documents\\project`) || !strings.Contains(out.Headers.Get(turnHeader), `"sandbox":"windows_sandbox"`) {
		t.Fatal("native OS not used", out)
	}
}
func TestSwitchPreviewRestoresOldNativeFieldsBeforePlanning(t *testing.T) {
	e, _, auth := nativeFixtureEngine(t, `{"api-keys":{"codex":[{"keys":[{"auth_index":"key1"}]}]}}`)
	r := captureNative(t, e, "codex", "0.160.0")
	if _, err := e.nativeMutate(auth, "apply", r.ID, ""); err != nil {
		t.Fatal(err)
	}
	next := cloneRecord(r)
	next.Headers, next.TurnMetadata = map[string]string{}, nil
	next.ID = recordID(next.CallerID, next.Family, next.Headers)
	last := routeFor(next, "codex", testConfigKeyID("codex"), "key1")
	last.Model = ""
	last.Headers["Originator"] = "codex_vscode"
	p := e.preview(auth, next, last, true)
	v := rowFor(t, p, "Originator")
	if v.Native.Value != codexDefaultOriginator || v.Final.Value != codexDefaultOriginator {
		t.Fatal("old native override leaked into next plan", v)
	}
}

func TestApplySkipsAPIKeysWithoutStableIndex(t *testing.T) {
	e, _, auth := nativeFixtureEngine(t, `{"api-keys":{"codex":[{"keys":[{"auth_index":"key1","api-key":"one"}]},{"keys":[{"api-key":"no-index"}]}]}}`)
	r := captureNative(t, e, "codex", "0.160.0")
	if _, err := e.nativeMutate(auth, "apply", r.ID, ""); err != nil {
		t.Fatal(err)
	}
	state := e.doc.Applied["codex"].Native
	if state == nil {
		t.Fatal("missing native state")
	}
	found := false
	for _, c := range state.Changes {
		if c.Kind == "apikey" {
			found = true
			if c.AuthIndex != "key1" {
				t.Fatalf("unexpected key change: %+v", c)
			}
		}
	}
	if !found {
		t.Fatal("indexed API key was not coordinated")
	}
}

func TestRecoveryDropsChangesForRemovedAPIKey(t *testing.T) {
	e, f, auth := nativeFixtureEngine(t, `{"api-keys":{"codex":[{"keys":[{"auth_index":"key1","api-key":"one"}]}]}}`)
	r := captureNative(t, e, "codex", "0.160.0")
	if _, err := e.nativeMutate(auth, "apply", r.ID, ""); err != nil {
		t.Fatal(err)
	}
	changes := cloneChanges(e.doc.Applied["codex"].Native.Changes)
	delete(f.doc, "api-keys")
	e.doc.Recovery = changes
	if _, err := e.nativeMutate(auth, "recover", "", ""); err != nil {
		t.Fatal(err)
	}
	if len(e.doc.Recovery) != 0 {
		t.Fatal("recovery journal was not cleared")
	}
}

func TestDisableWithoutNativeChangesNeedsNoManagementAPI(t *testing.T) {
	e, _, auth := nativeFixtureEngine(t, `{}`)
	snapshot, err := prepareConfiguration(e.doc, configurationDraft{Family: "claude", Headers: map[string]string{"X-Stainless-Future": "value"}})
	if err != nil {
		t.Fatal(err)
	}
	snapshot.AppliedAt = time.Now().UTC()
	e.doc.Applied["claude"] = snapshot
	e.cfg.ManagementBaseURL = "http://127.0.0.1:1"
	if _, err := e.nativeMutate(auth, "disable", "", "claude"); err != nil {
		t.Fatal(err)
	}
	if _, ok := e.doc.Applied["claude"]; ok {
		t.Fatal("configuration still applied")
	}
}

func TestCodexApplyDeletesNonEmptyNativeHeaderDefaultsWithWarning(t *testing.T) {
	const original = `{"oauth":{"providers":{"codex":{"header-defaults":{"user-agent":"old-ua","beta-features":"old-beta"}}}},"unrelated":"keep"}`
	e, f, auth := nativeFixtureEngine(t, original)
	originalDoc := copyObject(f.doc)
	r := captureNative(t, e, "codex", "0.160.0")
	p := e.preview(auth, r, requestContext{}, false)
	if len(p.NativeWarnings) != 2 || !strings.Contains(p.NativeWarnings[0], "oauth.providers.codex.header-defaults.user-agent") || !strings.Contains(p.NativeWarnings[1], "oauth.providers.codex.header-defaults.beta-features") {
		t.Fatalf("preview did not warn about both native fields: %+v", p.NativeWarnings)
	}
	if _, err := e.nativeMutate(auth, "apply", r.ID, ""); err != nil {
		t.Fatal(err)
	}
	if nestedValue(f.doc, "oauth", "providers", "codex", "header-defaults") != nil {
		t.Fatalf("Codex header-defaults was not removed: %#v", f.doc)
	}
	if disabled, ok := boolAt(f.doc, "upstream", "codex", "disable-codex-cloaking"); !ok || !disabled {
		t.Fatal("Codex cloaking was not disabled")
	}
	if _, err := loadDocument(e.cfg.DataPath); err != nil {
		t.Fatal("deletion journal did not reload", err)
	}
	if _, err := e.nativeMutate(auth, "disable", "", "codex"); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(f.doc, originalDoc) {
		t.Fatalf("disable did not restore non-empty Codex header-defaults\n%v\n%v", f.doc, originalDoc)
	}
}

func TestPreviewWarnsAboutCurrentNonEmptyCodexDefaultsWithOldNativeState(t *testing.T) {
	const cfg = `{"oauth":{"providers":{"codex":{"header-defaults":{"user-agent":"old-ua","beta-features":"old-beta"}}}}}`
	e, _, auth := nativeFixtureEngine(t, cfg)
	r := captureNative(t, e, "codex", "0.160.0")
	snapshot := collectedSnapshot(r)
	snapshot.AppliedAt = time.Now().UTC()
	snapshot.Native = &nativeState{Global: map[string]bool{"User-Agent": true, "X-Codex-Beta-Features": true}, Changes: []nativeChange{
		{Kind: "config", Family: "codex", Path: []string{"oauth", "providers", "codex", "header-defaults", "user-agent"}, After: json.RawMessage(`"old-ua"`)},
		{Kind: "config", Family: "codex", Path: []string{"oauth", "providers", "codex", "header-defaults", "beta-features"}, After: json.RawMessage(`"old-beta"`)},
	}}
	e.doc.Applied["codex"] = snapshot
	p := e.preview(auth, r, requestContext{}, false)
	if len(p.NativeWarnings) != 2 {
		t.Fatalf("preview lost the deletion warning with old native state: %+v", p.NativeWarnings)
	}
}
