package main

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func previewFixture(t *testing.T, cfg, version string) *engine {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer management-test" && r.Header.Get("X-Management-Key") != "management-test" {
			t.Error("missing management credentials")
		}
		if r.Header.Get("Cookie") != "" {
			t.Error("forwarded cookie")
		}
		w.Header().Set("X-CPA-VERSION", version)
		switch r.URL.Path {
		case "/v8/management/config":
			w.Write([]byte(cfg))
		case "/v8/management/routing/model-definitions/codex":
			w.Write([]byte(`{"models":[{"id":"override-model","config":{"override_header":{"User-Agent":"model-ua","Authorization":"model-secret"}}}]}`))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(server.Close)
	e := testEngine(t)
	e.cfg.ManagementBaseURL = server.URL
	return e
}
func previewRecord(t *testing.T, e *engine, family string) record {
	t.Helper()
	e.before(clientRequest("preview-record", "sk-preview-test-key", family, "2.1.280"))
	return observed(e, "sk-preview-test-key", family)
}
func previewHeaders() http.Header {
	return http.Header{"Authorization": {"Bearer management-test"}, "Cookie": {"private-cookie"}}
}
func rowFor(t *testing.T, p previewDocument, name string) headerComparison {
	t.Helper()
	for _, row := range p.Rows {
		if row.Name == name {
			return row
		}
	}
	t.Fatal("missing row", name)
	return headerComparison{}
}
func routeFor(r record, provider, id, index string) requestContext {
	now := time.Now().UTC()
	return requestContext{CallerID: r.CallerID, Family: r.Family, RecordID: r.ID, Headers: cloneHeaders(r.Headers), TurnMetadata: cloneHeaders(r.TurnMetadata), RequestID: "request-1", TraceID: "trace-1", StartedAt: now, CompletedAt: now.Add(time.Second), Provider: provider, AuthID: id, AuthIndex: index, Model: "plain-model", Attempts: 1}
}
func TestPreviewEmptyConfigurationHasConcreteDefaults(t *testing.T) {
	for _, family := range []string{"claude", "codex"} {
		e := previewFixture(t, `{}`, ruleVersion)
		r := previewRecord(t, e, family)
		p := e.preview(previewHeaders(), r, requestContext{}, false)
		if p.Scenario.Kind != "baseline" || p.Reference.Available {
			t.Fatal("invalid baseline", p)
		}
		ua := rowFor(t, p, "User-Agent")
		if ua.Native.State != "value" || ua.Final.State != "value" || ua.Native.Value == "" {
			t.Fatal("empty config did not provide defaults", ua)
		}
		if family == "codex" {
			if ua.Native.Value != codexDefaultUA || ua.Final.Value != r.Headers["User-Agent"] || rowFor(t, p, "Originator").Final.Value != "codex_cli_rs" {
				t.Fatal("wrong codex baseline", p)
			}
		} else if rowFor(t, p, "X-Stainless-Package-Version").Native.Value != "0.128.0" {
			t.Fatal("missing Claude default")
		}
	}
}

func TestPreviewVersionProvenance(t *testing.T) {
	for _, family := range []string{"claude", "codex"} {
		for _, version := range []string{ruleVersion, "v" + ruleVersion + "+build.1", "8.1.21", "8.99.0", "v9.0.0", "10.0.0-rc.1"} {
			t.Run(family+"/"+version, func(t *testing.T) {
				e := previewFixture(t, `{}`, version)
				r := previewRecord(t, e, family)
				p := e.preview(previewHeaders(), r, requestContext{}, false)
				ua := rowFor(t, p, "User-Agent")
				want := codexDefaultUA
				if family == "claude" {
					want = claudeDefaults["User-Agent"]
				}
				if ua.Native.Value != want || ua.Final.Value != r.Headers["User-Agent"] || !strings.Contains(ua.Native.Source, ruleVersion) {
					t.Fatal("defaults or native application plan lost", p)
				}
				wantWarning := version != ruleVersion && version != "v"+ruleVersion+"+build.1"
				if p.CPAVersion != version || p.RuleVersion != ruleVersion || (p.VersionWarning != "") != wantWarning {
					t.Fatal("wrong preview version provenance", p)
				}
				raw, _ := json.Marshal(p)
				if strings.Contains(string(raw), `"version_warning"`) != wantWarning {
					t.Fatal("optional warning JSON is incorrect", string(raw))
				}
			})
		}
	}
	for _, version := range []string{"", "dev", "8.1.19", "8.1.20-rc.1"} {
		e := previewFixture(t, `{}`, version)
		r := previewRecord(t, e, "codex")
		p := e.preview(previewHeaders(), r, requestContext{}, false)
		ua := rowFor(t, p, "User-Agent")
		if ua.Native.Value != codexDefaultUA || ua.Final.State != "unknown" || !strings.Contains(ua.Final.Reason, "最低兼容版本") || p.VersionWarning != "" {
			t.Fatalf("invalid/below-baseline version %q was not rejected: %+v", version, p)
		}
	}
	for _, config := range []string{`not-json`, `null`, `{"upstream":false}`} {
		e := previewFixture(t, config, "9.0.0")
		r := previewRecord(t, e, "claude")
		p := e.preview(previewHeaders(), r, requestContext{}, false)
		if rowFor(t, p, "User-Agent").Final.State != "unknown" {
			t.Fatalf("new version accepted invalid configuration %s", config)
		}
	}
}

func TestPreviewCallerOwnedFallbackUsesHostVersion(t *testing.T) {
	e := previewFixture(t, `{"api-keys":{"claude":[{"keys":[{"auth_index":"plain"}]}]}}`, "v9.0.0+build.7")
	r := previewRecord(t, e, "claude")
	delete(r.Headers, "User-Agent")
	last := routeFor(r, "claude", testConfigKeyID("claude"), "plain")
	ua := rowFor(t, e.preview(previewHeaders(), r, last, true), "User-Agent")
	if ua.Native.Value != claudeDefaults["User-Agent"] || ua.Final.Value != "CLIProxyAPI/v9.0.0+build.7" {
		t.Fatal("caller-owned fallback used bundled CPA version", ua)
	}
}
func TestCodexConfigCredentialModelAndOAuthScopes(t *testing.T) {
	for _, version := range []string{"v" + ruleVersion, "v9.0.0"} {
		t.Run(version, func(t *testing.T) {
			const cfg = `{"management":{"secret-key":"admin-secret"},"oauth":{"providers":{"codex":{"header-defaults":{"user-agent":"oauth-ua","beta-features":"oauth-beta"}}}},"api-keys":{"codex":[{"headers":{"User-Agent":"group-ua","Authorization":"upstream-secret"},"keys":[{"auth_index":"key-a","api-key":"raw-api-secret","disable-codex-cloaking":true,"headers":{"Originator":"key-version"}},{"auth_index":"key-b"}]}]}}`
			e := previewFixture(t, cfg, version)
			r := previewRecord(t, e, "codex")
			last := routeFor(r, "codex", testConfigKeyID("codex"), "key-a")
			p := e.preview(previewHeaders(), r, last, true)
			if rowFor(t, p, "User-Agent").Native.Value != codexDefaultUA || rowFor(t, p, "Originator").Native.Value != codexDefaultOriginator || rowFor(t, p, "User-Agent").Final.Value != "group-ua" || rowFor(t, p, "Originator").Final.Value != "key-version" {
				t.Fatal("credential or API-key scope wrong", p)
			}
			last.AuthIndex = "key-b"
			p = e.preview(previewHeaders(), r, last, true)
			if rowFor(t, p, "User-Agent").Native.Value != codexDefaultUA || rowFor(t, p, "User-Agent").Final.Value != "group-ua" {
				t.Fatal("native cloaking was not disabled in the application plan")
			}
			last.Model = "override-model"
			p = e.preview(previewHeaders(), r, last, true)
			if rowFor(t, p, "User-Agent").Final.Value != "model-ua" {
				t.Fatal("model override did not win")
			}
			raw, _ := json.Marshal(p)
			for _, secret := range []string{"admin-secret", "upstream-secret", "raw-api-secret", "model-secret", "management-test", "private-cookie"} {
				if strings.Contains(string(raw), secret) {
					t.Fatal("preview leaked secret", secret)
				}
			}
			last.AuthID = "oauth.json"
			last.AuthIndex = "oauth"
			last.Model = "plain-model"
			e.credential = func(string) (map[string]any, error) {
				return map[string]any{"disable_codex_cloaking": true, "websockets": true}, nil
			}
			p = e.preview(previewHeaders(), r, last, true)
			if rowFor(t, p, "User-Agent").Native.Value != codexDefaultUA || rowFor(t, p, "User-Agent").Final.Value != r.Headers["User-Agent"] || rowFor(t, p, "X-Codex-Beta-Features").Native.State != "absent" || rowFor(t, p, "X-Codex-Beta-Features").Final.Value != r.Headers["X-Codex-Beta-Features"] {
				t.Fatal("OAuth defaults not applied", p)
			}
			last.AuthID = testConfigKeyID("codex")
			last.AuthIndex = "missing"
			p = e.preview(previewHeaders(), r, last, true)
			if rowFor(t, p, "Originator").Final.State != "unknown" {
				t.Fatal("unresolved credential treated as no overrides")
			}
		})
	}
}

// v8.1.24 added http-to-websockets: ordinary HTTP requests are routed through
// the Codex upstream websocket transport, where the beta-features default
// applies. A credential without it keeps the HTTP path and no WebSocket default.
func TestCodexHTTPToWebsocketsCredentialReportsTransport(t *testing.T) {
	const cfg = `{"oauth":{"providers":{"codex":{"header-defaults":{"beta-features":"oauth-beta"}}}},"api-keys":{"codex":[{"keys":[{"auth_index":"key-a"},{"auth_index":"key-b","http-to-websockets":true}]}]}}`
	e := previewFixture(t, cfg, ruleVersion)
	r := previewRecord(t, e, "codex")
	last := routeFor(r, "codex", "oauth.json", "oauth")

	e.credential = func(string) (map[string]any, error) {
		return map[string]any{"disable_codex_cloaking": true, "http_to_websockets": true}, nil
	}
	p := e.preview(previewHeaders(), r, last, true)
	if !strings.Contains(p.Scenario.Message, "转为上游 WebSocket") {
		t.Fatalf("converted HTTP transport not reported: %q", p.Scenario.Message)
	}

	e.credential = func(string) (map[string]any, error) {
		return map[string]any{"disable_codex_cloaking": true}, nil
	}
	p = e.preview(previewHeaders(), r, last, true)
	if strings.Contains(p.Scenario.Message, "WebSocket") {
		t.Fatalf("plain HTTP request reported as websocket transport: %q", p.Scenario.Message)
	}

	last.AuthID = testConfigKeyID("codex")
	last.AuthIndex = "key-b"
	p = e.preview(previewHeaders(), r, last, true)
	if !strings.Contains(p.Scenario.Message, "转为上游 WebSocket") {
		t.Fatalf("config key conversion not reported: %q", p.Scenario.Message)
	}
}

// The beta-features default is only usable on a websocket handshake, and the
// OAuth header defaults do not apply to API-key credentials (CPA v8.1.25 keeps
// an explicit file auth_kind). Check the resolved native value directly because
// the comparison table's native column is the bundled default.
func TestCodexRuleScopeWebsocketAndCredentialKind(t *testing.T) {
	doc := map[string]any{
		"oauth": map[string]any{"providers": map[string]any{"codex": map[string]any{
			"header-defaults": map[string]any{"user-agent": "oauth-ua", "beta-features": "oauth-beta"},
		}}},
	}
	base := ruleScope{family: "codex", cpaVersion: ruleVersion, doc: doc, observed: true, entryKnown: true, entry: map[string]any{"disable_codex_cloaking": true}}
	resolve := func(apiKey, websocket bool, name string) (headerValue, headerValue) {
		scope := base
		scope.apiKey, scope.websocket = apiKey, websocket
		return scope.resolve(name, map[string]string{})
	}

	if native, _ := resolve(false, true, "User-Agent"); native.Value != "oauth-ua" || !strings.Contains(native.Source, "header-defaults") {
		t.Fatalf("OAuth credential lost its configured UA: %+v", native)
	}
	if native, final := resolve(false, true, "X-Codex-Beta-Features"); native.Value != "oauth-beta" || final.State != "unknown" || !strings.Contains(final.Reason, "WebSocket") {
		t.Fatalf("OAuth websocket beta default not resolved: %+v / %+v", native, final)
	}
	if native, final := resolve(false, false, "X-Codex-Beta-Features"); native.State != "absent" || final.State != "absent" {
		t.Fatalf("HTTP request gained a websocket-only beta default: %+v / %+v", native, final)
	}
	if native, _ := resolve(true, true, "User-Agent"); native.Value != "" || strings.Contains(native.Source, "header-defaults") {
		t.Fatalf("API-key credential received the OAuth UA default: %+v", native)
	}
	if native, _ := resolve(true, true, "X-Codex-Beta-Features"); native.State != "absent" {
		t.Fatalf("API-key credential received the OAuth beta default on websocket: %+v", native)
	}

	// An unresolved file credential is neither OAuth nor API key.
	unresolved := base
	unresolved.kindUnknown = true
	if native, final := unresolved.resolve("User-Agent", map[string]string{}); native.State != "unknown" || final.State != "unknown" {
		t.Fatalf("unknown credential kind produced a concrete UA: %+v / %+v", native, final)
	}
	if native, _ := unresolved.resolve("Originator", map[string]string{}); native.State != "unknown" {
		t.Fatalf("unknown credential kind produced a concrete Originator: %+v", native)
	}
}

func TestFileBackedAPIKeyKeepsAfterUserAgentInjection(t *testing.T) {
	e := testEngine(t)
	key := "sk-file-api-key"
	setup := clientRequest("file-key-setup", key, "codex", "0.155.0")
	e.before(setup)
	applied := observed(e, key, "codex")
	applyRecord(t, e, applied)

	// Simulate an applied native write covering the OAuth UA default.
	e.mu.Lock()
	snapshot := e.doc.Applied["codex"]
	snapshot.Native = &nativeState{Global: map[string]bool{"User-Agent": true}, Changes: []nativeChange{{
		Kind: "config", Family: "codex", Path: []string{"oauth", "providers", "codex", "header-defaults", "user-agent"},
		Before: json.RawMessage(`null`), After: json.RawMessage(`"` + codexDefaultUA + `"`),
	}}}
	e.doc.Applied["codex"] = snapshot
	e.mu.Unlock()

	// The callers send a different version than the applied snapshot, so an
	// exact match proves the callback used the applied value and not the input.
	request := clientRequest("file-key-turn", key, "codex", "0.199.0")
	e.before(request)
	e.lookup = func(string) (string, string, error) { return "codex", "api_key", nil }
	if got := after(e, request, "pk").Get("User-Agent"); got != applied.Headers["User-Agent"] {
		t.Fatalf("file-backed API key lost the applied after injection: %q, want %q", got, applied.Headers["User-Agent"])
	}

	// The same applied native write does cover an OAuth credential, so the
	// plugin leaves UA to CPA instead of duplicating the callback header.
	request = clientRequest("file-oauth-turn", key, "codex", "0.199.0")
	e.before(request)
	e.lookup = func(string) (string, string, error) { return "codex", "oauth", nil }
	if got := after(e, request, "pk").Get("User-Agent"); got != "" {
		t.Fatalf("OAuth credential double-injected the native UA: %q", got)
	}
}

func TestCredentialWebsocketTransportAcceptsConfigAndMetadataSpellings(t *testing.T) {
	for _, tc := range []struct {
		entry      map[string]any
		websocket  bool
		conversion bool
	}{
		{map[string]any{"websockets": true}, true, false},
		{map[string]any{"http_to_websockets": true}, false, true},
		{map[string]any{"http-to-websockets": true}, false, true},
		{map[string]any{"http-to-websockets": "true"}, false, true},
		{map[string]any{"http-to-websockets": "1"}, false, true},
		{map[string]any{"http-to-websockets": false, "websockets": true}, true, false},
		// CPA's canonical snake_case name wins when both spellings conflict.
		{map[string]any{"http_to_websockets": false, "http-to-websockets": true}, false, false},
		{map[string]any{"http_to_websockets": true, "http-to-websockets": false}, false, true},
		{map[string]any{"disable_codex_cloaking": true}, false, false},
		{nil, false, false},
	} {
		websocket, conversion := credentialWebsocketTransport(tc.entry)
		if websocket != tc.websocket || conversion != tc.conversion {
			t.Fatalf("%v: got (%t, %t), want (%t, %t)", tc.entry, websocket, conversion, tc.websocket, tc.conversion)
		}
	}
}

// Preview must use the host's classification to pick the OAuth overlay, not the
// mere presence of a credential file, and must keep the file credential's
// headers when planning the native configuration. The Native column is the
// bundled default, so the kind-dependent outcome is asserted on Final.
func TestPreviewUsesFileBackedCredentialKind(t *testing.T) {
	const cfg = `{"oauth":{"providers":{"codex":{"header-defaults":{"user-agent":"oauth-ua"}}}},"upstream":{"claude":{"header-defaults":{"package-version":"9.9.9"}}}}`
	e := previewFixture(t, cfg, ruleVersion)
	codex := previewRecord(t, e, "codex")
	last := routeFor(codex, "codex", "credential.json", "pk")

	// A credential header override proves the planned configuration kept the
	// file entry instead of replacing it with an absent config key.
	e.credential = func(string) (map[string]any, error) {
		return map[string]any{"type": "codex", "disable_codex_cloaking": true, "headers": map[string]any{"User-Agent": "file-ua"}}, nil
	}
	e.lookup = func(string) (string, string, error) { return "codex", "api_key", nil }
	p := e.preview(previewHeaders(), codex, last, true)
	if !strings.Contains(p.Scenario.Message, "API-key 分类") {
		t.Fatalf("file-backed API key classification not reported: %q", p.Scenario.Message)
	}
	if ua := rowFor(t, p, "User-Agent"); ua.Final.State != "value" || ua.Final.Value != "file-ua" {
		t.Fatalf("file-backed API key lost its credential entry: %+v", ua.Final)
	}

	// Without an override the kind decides whether the planned OAuth
	// header-defaults entry can reach the request at all.
	e.credential = func(string) (map[string]any, error) {
		return map[string]any{"type": "codex", "disable_codex_cloaking": true}, nil
	}
	e.lookup = func(string) (string, string, error) { return "codex", "oauth", nil }
	p = e.preview(previewHeaders(), codex, last, true)
	if ua := rowFor(t, p, "User-Agent"); !strings.HasPrefix(ua.Final.Source, "CPA header-defaults") {
		t.Fatalf("OAuth credential lost its configured default path: %+v", ua.Final)
	}
	e.lookup = func(string) (string, string, error) { return "codex", "api_key", nil }
	p = e.preview(previewHeaders(), codex, last, true)
	if ua := rowFor(t, p, "User-Agent"); strings.HasPrefix(ua.Final.Source, "CPA header-defaults") || ua.Final.Value != codex.Headers["User-Agent"] {
		t.Fatalf("API-key credential received the OAuth default: %+v", ua.Final)
	}

	// An unanswered or provider-mismatched classification must not fall back to
	// the OAuth defaults as if they were confirmed.
	e.lookup = func(string) (string, string, error) { return "", "", errors.New("gone") }
	p = e.preview(previewHeaders(), codex, last, true)
	if ua := rowFor(t, p, "User-Agent"); ua.Final.State != "unknown" || !strings.Contains(ua.Final.Reason, "类别") {
		t.Fatalf("failed lookup produced a concrete OAuth prediction: %+v", ua.Final)
	}

	// A file that moved to another provider invalidates its captured entry
	// rather than leaving stale headers in the prediction.
	e.credential = func(string) (map[string]any, error) {
		return map[string]any{"type": "codex", "disable_codex_cloaking": true, "headers": map[string]any{"User-Agent": "file-ua"}}, nil
	}
	e.lookup = func(string) (string, string, error) { return "claude", "api_key", nil }
	p = e.preview(previewHeaders(), codex, last, true)
	if !strings.Contains(p.Scenario.Message, "已改为其他提供者") {
		t.Fatalf("provider mismatch not reported: %q", p.Scenario.Message)
	}
	if ua := rowFor(t, p, "User-Agent"); ua.Final.State != "unknown" || ua.Final.Value == "file-ua" {
		t.Fatalf("stale provider entry still shaped the prediction: %+v", ua.Final)
	}

	// Claude file credentials previously lost their planned entry the same way.
	// A distinct request ID and caller key avoid reusing the pending capture above.
	e.before(clientRequest("claude-preview-record", "sk-claude-preview-key", "claude", "2.1.280"))
	claude := observed(e, "sk-claude-preview-key", "claude")
	e.credential = func(string) (map[string]any, error) {
		return map[string]any{"type": "claude", "headers": map[string]any{"X-Stainless-Runtime-Version": "v99.9.9"}}, nil
	}
	e.lookup = func(string) (string, string, error) { return "claude", "api_key", nil }
	p = e.preview(previewHeaders(), claude, routeFor(claude, "claude", "credential.json", "pk"), true)
	if row := rowFor(t, p, "X-Stainless-Runtime-Version"); row.Final.State != "value" || row.Final.Value != "v99.9.9" {
		t.Fatalf("Claude file credential entry was discarded: %+v", row.Final)
	}
	if accountType, kind := e.credentialAccountType("", "codex"); kind != credentialKindUnavailable || accountType != "" {
		t.Fatalf("empty index resolved a credential kind: %q", accountType)
	}
}

func TestClaudeCallerOwnedFingerprintAndRuntimeUnknowns(t *testing.T) {
	for _, version := range []string{ruleVersion, "v9.0.0+build.7"} {
		t.Run(version, func(t *testing.T) {
			const cfg = `{"upstream":{"claude":{"header-defaults":{"package-version":"9.9.9"}}},"api-keys":{"claude":[{"keys":[{"auth_index":"plain"},{"auth_index":"cli","fingerprint-profile":"claude-code-cli"},{"auth_index":"uncloak","cloak":{"mode":"uncloak"}}]}]}}`
			e := previewFixture(t, cfg, version)
			r := previewRecord(t, e, "claude")
			last := routeFor(r, "claude", testConfigKeyID("claude"), "plain")
			p := e.preview(previewHeaders(), r, last, true)
			if rowFor(t, p, "User-Agent").Final.Value != r.Headers["User-Agent"] || rowFor(t, p, "X-Stainless-Package-Version").Final.State != "absent" {
				t.Fatal("caller-owned request incorrectly cloaked", p)
			}
			last.AuthIndex = "cli"
			p = e.preview(previewHeaders(), r, last, true)
			if rowFor(t, p, "X-Stainless-Package-Version").Final.Value != "9.9.9" {
				t.Fatal("CLI profile baseline missing")
			}
			last.ClaudeNativePossible = true
			p = e.preview(previewHeaders(), r, last, true)
			if rowFor(t, p, "User-Agent").Native.Value != claudeDefaults["User-Agent"] || rowFor(t, p, "User-Agent").Final.Value != r.Headers["User-Agent"] {
				t.Fatal("native baseline or credential override plan lost")
			}
			last.AuthIndex = "uncloak"
			p = e.preview(previewHeaders(), r, last, true)
			if rowFor(t, p, "User-Agent").Native.Value != claudeDefaults["User-Agent"] || rowFor(t, p, "User-Agent").Final.Value != "CLIProxyAPI/"+version || rowFor(t, p, "X-Stainless-Runtime-Version").Final.State != "absent" {
				t.Fatal("uncloak incorrect")
			}
			last.Provider = "codex"
			p = e.preview(previewHeaders(), r, last, true)
			if rowFor(t, p, "User-Agent").Final.State != "unknown" || !strings.Contains(rowFor(t, p, "User-Agent").Final.Reason, "不会应用") {
				t.Fatal("cross-provider preview used wrong snapshot")
			}
		})
	}
}
func TestPreviewUnavailableAuthAndRedirect(t *testing.T) {
	e := previewFixture(t, `{}`, ruleVersion)
	r := previewRecord(t, e, "codex")
	p := e.preview(nil, r, requestContext{}, false)
	if rowFor(t, p, "User-Agent").Final.State != "unknown" {
		t.Fatal("missing auth treated as empty config")
	}
	var redirects atomic.Int32
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { redirects.Add(1) }))
	defer target.Close()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { http.Redirect(w, r, target.URL, 302) }))
	defer server.Close()
	e.cfg.ManagementBaseURL = server.URL
	p = e.preview(previewHeaders(), r, requestContext{}, false)
	if redirects.Load() != 0 || rowFor(t, p, "User-Agent").Final.State != "unknown" {
		t.Fatal("followed redirect")
	}
}

func TestConfigRejectsRemoteOriginsAndURLCredentials(t *testing.T) {
	for _, url := range []string{"http://example.com:8317", "http://user:secret@127.0.0.1", "http://127.0.0.1/path", "http://127.0.0.1?key=secret", "file:///tmp/config", "http://127.0.0.1#fragment"} {
		c := defaultConfig()
		c.ManagementBaseURL = url
		if c.validate() == nil {
			t.Errorf("accepted %s", url)
		}
	}
	for _, url := range []string{"http://127.0.0.1:8317", "https://localhost:8317/", "http://[::1]:8317"} {
		c := defaultConfig()
		c.ManagementBaseURL = url
		if err := c.validate(); err != nil {
			t.Errorf("rejected %s: %v", url, err)
		}
	}
}

func TestDisabledPreviewKeepsIncomingHeadersAndIgnoresEmptyOverrides(t *testing.T) {
	e := previewFixture(t, `{"upstream":{"codex":{"disable-codex-cloaking":true}},"api-keys":{"codex":[{"keys":[{"auth_index":"index","headers":{"Originator":"  "}}]}]}}`, ruleVersion)
	original := previewRecord(t, e, "codex")
	last := routeFor(original, "codex", testConfigKeyID("codex"), "index")
	selected := cloneRecord(original)
	selected.Headers, selected.TurnMetadata = map[string]string{}, nil
	selected.ID = recordID(selected.CallerID, selected.Family, selected.Headers)
	p := e.preview(previewHeaders(), selected, last, true)
	row := rowFor(t, p, "Originator")
	if row.Record.State != "absent" || row.Final.Value != original.Headers["Originator"] || !strings.Contains(row.Final.Source, "快照未覆盖") {
		t.Fatal("omitted snapshot field erased incoming header", row)
	}
}

func TestClaudeExplicitCloakOptionsAndPublicDisable(t *testing.T) {
	headers := map[string]string{"User-Agent": "claude-cli/2.1.280"}
	for _, tc := range []struct {
		mode     string
		disabled bool
		want     string
	}{
		{"", false, claudeDefaults["User-Agent"]},
		{"", true, headers["User-Agent"]},
		{"always", true, claudeDefaults["User-Agent"]},
		{"never", false, "CLIProxyAPI/" + ruleVersion},
	} {
		scope := ruleScope{family: "claude", cpaVersion: ruleVersion, observed: true, apiKey: true, entryKnown: true,
			doc:   map[string]any{"upstream": map[string]any{"claude": map[string]any{"disable-claude-cloak-mode": tc.disabled}}},
			entry: map[string]any{"cloak": map[string]any{"mode": tc.mode, "strict-mode": true}}}
		_, got := scope.resolve("User-Agent", headers)
		if got.Value != tc.want {
			t.Fatalf("mode=%q disabled=%v: %+v, want %q", tc.mode, tc.disabled, got, tc.want)
		}
	}
}

func TestClaudeUAEntrypointParsing(t *testing.T) {
	for _, tc := range []struct{ ua, want string }{
		{"claude-cli/2.1.321 (external, cli)", "cli"},
		{"claude-cli/2.1.321 (external, sdk-cli)", "sdk-cli"},
		{"claude-cli/2.1.321 (external, cli, extra)", "cli"},
		{"claude-cli/2.1.321 (External, CLI)", "CLI"},
		{"claude-cli/2.1.321 (internal, cli)", ""},
		{"claude-cli/2.1.321 (external)", ""},
		{"claude-cli/2.1.321", ""},
		{"", ""},
	} {
		if got := claudeUAEntrypoint(tc.ua); got != tc.want {
			t.Errorf("claudeUAEntrypoint(%q) = %q, want %q", tc.ua, got, tc.want)
		}
	}
}
