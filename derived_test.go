package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

func derivedFixture(t *testing.T, header, body string) derivedInput {
	t.Helper()
	h := http.Header{}
	if header != "" {
		h.Set(turnHeader, header)
	}
	var raw []byte
	if body != "" {
		raw = []byte(`{"client_metadata":{"x-codex-turn-metadata":` + string(jsonString(body)) + `}}`)
	}
	m, err := inspectMetadata(h, raw)
	if err != nil {
		t.Fatal(err)
	}
	return projectDerived(m)
}

func derivedRow(t *testing.T, fields *derivedFields, location, name string) derivedField {
	t.Helper()
	if fields != nil {
		for _, field := range fields.Fields {
			if field.Name == name && field.Location == location {
				return field
			}
		}
	}
	t.Fatalf("missing derived field %s/%s", location, name)
	return derivedField{}
}

func TestDerivedPredictionRulesAndLocations(t *testing.T) {
	input := derivedFixture(t, `{"sandbox":"seccomp","sandbox_mode":"old","workspaces":{"/private/a/demo":{"status":"SECRET_STATE"},"D:\\b\\demo":{"hash":"SECRET_HASH"}}}`, `{"sandbox":"seatbelt","sandbox_mode":"body-old","workspaces":{"/separate/body":{}}}`)
	for _, tc := range []struct{ ua, platform, sandbox, prefix string }{
		{"codex_cli_rs/0.160.0 (Windows 11)", "windows", "windows_sandbox", `C:\Users\alice\Documents\`},
		{"codex_cli_rs/0.160.0 (Linux)", "linux", "seccomp", "/home/alice/Documents/"},
		{"codex_cli_rs/0.160.0 (Mac OS X)", "macos", "seatbelt", "/Users/alice/Documents/"},
	} {
		t.Run(tc.platform, func(t *testing.T) {
			got := predictDerived(&input, "input", tc.ua, "alice", "", true)
			if !got.Available || got.Platform != tc.platform || got.UserAgent.Value != tc.ua || len(got.Fields) != 4 {
				t.Fatalf("prediction: %+v", got)
			}
			for _, location := range []string{"header", "body"} {
				if row := derivedRow(t, got, location, "sandbox"); row.Value.Value != tc.sandbox || row.Input.State != "value" {
					t.Fatal(row)
				}
			}
			paths := derivedRow(t, got, "header", "workspaces")
			if len(paths.PathMappings) != 2 || paths.PathMappings[0].From != "/private/a/demo" || paths.PathMappings[0].To != tc.prefix+"demo-"+hash("/private/a/demo")[:8] || paths.PathMappings[1].To == paths.PathMappings[0].To {
				t.Fatal(paths)
			}
			body := derivedRow(t, got, "body", "workspaces")
			if len(body.Value.Paths) != 1 || body.Value.Paths[0] != tc.prefix+"body" || body.Input.Paths[0] != "/separate/body" {
				t.Fatal(body)
			}
			raw, _ := json.Marshal(got)
			if bytes.Contains(raw, []byte("SECRET")) || bytes.Contains(raw, []byte("sandbox_mode")) {
				t.Fatal("unmanaged data leaked into display projection")
			}
		})
	}

	for _, tc := range []struct {
		name, header, body, ua string
		applied, available     bool
		sandbox, paths         string
	}{
		{"none", `{"sandbox":"none"}`, "", "unknown", true, true, "none", "absent"},
		{"empty", `{"sandbox":"","workspaces":{}}`, "", "Linux", true, true, "seccomp", "value"},
		{"missing", `{}`, "", "unknown", true, true, "", "absent"},
		{"disabled", `{"sandbox":"original","sandbox_mode":"old","workspaces":{"/keep/me":{}}}`, "", "Windows", false, true, "original", "value"},
		{"unknown", `{"sandbox":"seccomp"}`, "", "unknown", true, false, "", "unknown"},
		{"body unmanaged", "", `{"sandbox_mode":"old"}`, "unknown", true, true, "", "absent"},
		{"conflict", `{"sandbox":"none"}`, `{"sandbox":"seccomp"}`, "Linux", true, false, "", "unknown"},
		{"disabled conflict", `{"sandbox":"none"}`, `{"sandbox":"seccomp"}`, "Linux", false, true, "none", "absent"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			in := derivedFixture(t, tc.header, tc.body)
			got := predictDerived(&in, "input", tc.ua, "developer", "", tc.applied)
			if got.Available != tc.available || derivedRow(t, got, "header", "sandbox").Value.Value != tc.sandbox || derivedRow(t, got, "header", "workspaces").Value.State != tc.paths {
				t.Fatalf("wrong prediction: %+v", got)
			}
			if tc.name == "disabled" {
				pair := derivedRow(t, got, "header", "workspaces").PathMappings[0]
				if pair.From != "/keep/me" || pair.To != pair.From {
					t.Fatal(pair)
				}
			}
		})
	}
	missing := predictDerived(nil, "input", "Windows", "", "", true)
	if missing.Available || derivedRow(t, missing, "header", "sandbox").Value.State != "unknown" || !strings.Contains(derivedRow(t, missing, "body", "workspaces").Value.Reason, `C:\Users\<凭证用户名>\Documents\<项目名>`) {
		t.Fatal("missing observation should show conditional rules, not actual values", missing)
	}
}

func TestDerivedObservationPreviewAndPersistence(t *testing.T) {
	e := previewFixture(t, `{}`, ruleVersion)
	draft := codexDraft("codex_cli_rs/0.160.0 (Windows)")
	selected := record{Family: draft.Family, Headers: draft.Headers, TurnMetadata: draft.TurnMetadata}
	selected.ID = recordID("", selected.Family, selected.Headers, selected.TurnMetadata)
	e.doc.Applied["codex"] = snapshot{Record: selected, Source: &configurationSource{Kind: "manual"}, AppliedAt: time.Now().UTC()}
	e.credential = func(string) (map[string]any, error) { return map[string]any{"email": "alice@example.com"}, nil }
	req := clientRequest("derived-preview", "sk-derived-private-key", "codex", "0.170.0 (Linux)")
	req.Headers.Set(turnHeader, `{"sandbox":"seccomp","sandbox_mode":"old","workspaces":{"/private/demo":{"latest_git_commit_hash":"SECRET_HASH"}}}`)
	if e.before(req).Terminate {
		t.Fatal("capture rejected")
	}
	req.Metadata["selected_auth_index"], req.Metadata["selected_auth_id"] = "o", "codex:apikey:work.json"
	if out := e.after(req); out.Terminate {
		t.Fatal(string(out.ResponseBody))
	}
	e.complete(pluginapi.RequestCompletion{RequestID: req.RequestID})
	last, ok := e.previewContext(selected)
	if !ok {
		t.Fatal("manual configuration missed channel context")
	}
	edited := cloneRecord(selected)
	edited.Headers["User-Agent"] = "codex_cli_rs/0.180.0 (Mac OS X)"
	preview := e.preview(previewHeaders(), edited, last, true)
	if preview.Scenario.ReferenceScope != "channel" || preview.Scenario.KeyLabel == "" || strings.Contains(preview.Scenario.KeyLabel, "sk-derived-private-key") {
		t.Fatal("wrong reference scope/key label", preview.Scenario)
	}
	if got := derivedRow(t, preview.DerivedFields, "header", "workspaces"); got.Value.Paths[0] != "/Users/alice/Documents/demo" || got.Input.Paths[0] != "/private/demo" {
		t.Fatal("draft preview did not use the credential user and edited UA", got)
	}
	if got := derivedRow(t, preview.LastPluginRewrite, "header", "workspaces"); got.Value.Paths[0] != `C:\Users\alice\Documents\demo` || got.PathMappings[0].From != "/private/demo" {
		t.Fatal("last hook output was recomputed from the draft", got)
	}
	if preview.Reference.Available || derivedRow(t, preview.Reference.DerivedFields, "header", "sandbox").Value.State != "unknown" {
		t.Fatal("missing log fabricated an actual upstream value")
	}
	if len(e.doc.Records) != 1 || len(observed(e, "sk-derived-private-key", "codex").TurnMetadata) != 0 {
		t.Fatal("derived values entered snapshots")
	}
	e.flush()
	raw, err := os.ReadFile(e.cfg.DataPath)
	if err != nil || bytes.Contains(raw, []byte("/private/")) || bytes.Contains(raw, []byte("Documents")) || bytes.Contains(raw, []byte("SECRET_HASH")) {
		t.Fatal("workspace paths/state persisted", err)
	}
	resumed := newEngine(e.cfg, e.lookup)
	defer resumed.close()
	if resumed.loadBlocked || len(resumed.derived.Entries) != 0 {
		t.Fatal("restart or volatile cache failed")
	}
	p := resumed.preview(previewHeaders(), edited, last, true)
	if p.LastPluginRewrite.Available || p.DerivedFields.Available || derivedRow(t, p.DerivedFields, "header", "workspaces").Input.State != "unknown" {
		t.Fatal("restart fabricated observed paths")
	}
	e.credential = func(string) (map[string]any, error) { return nil, errors.New("credential unavailable") }
	p = e.preview(previewHeaders(), edited, last, true)
	if p.DerivedFields.Available || p.DerivedFields.UserAgent.State != "unknown" || !p.LastPluginRewrite.Available {
		t.Fatal("credential error must invalidate prediction but preserve actual observation")
	}
	// A file-backed API key is still a file credential for workspace derivation:
	// CPA skips the OAuth header defaults, but the account email remains the
	// workspace username, matching the actual after rewriting.
	e.credential = func(string) (map[string]any, error) { return map[string]any{"email": "alice@example.com"}, nil }
	e.lookup = func(string) (string, string, error) { return "codex", "api_key", nil }
	p = e.preview(previewHeaders(), edited, last, true)
	if got := derivedRow(t, p.DerivedFields, "header", "workspaces"); got.Value.Paths[0] != "/Users/alice/Documents/demo" {
		t.Fatalf("file-backed API key lost its credential user: %+v", got)
	}
}

func TestHAPIRequestObservationRefresh(t *testing.T) {
	e := previewFixture(t, `{}`, ruleVersion)
	snapshot, err := prepareConfiguration(e.doc, configurationDraft{Family: "codex", Headers: map[string]string{
		"Originator": "hapi", "User-Agent": "hapi/0.166.0 (Debian 12.0.0; x86_64) unknown (hapi; 1)", "X-Codex-Beta-Features": "multi_agent",
	}, TurnMetadata: map[string]string{"installation_id": "hapi-test"}})
	if err != nil {
		t.Fatal(err)
	}
	snapshot.AppliedAt = time.Now().UTC()
	e.doc.Applied["codex"] = snapshot
	const key = "sk-hapi-test-key"
	var previous record
	for i := 1; i <= 2; i++ {
		req := clientRequest(fmt.Sprintf("hapi-%d", i), key, "codex", "unused")
		req.TraceID = fmt.Sprintf("trace-%d", i)
		req.Headers.Set("User-Agent", "hapi/0.166.0 (Debian 12.0.0; x86_64) unknown (hapi; 1)")
		req.Headers.Set("Originator", "hapi")
		req.Headers.Set(turnHeader, `{"installation_id":"hapi-test","sandbox":"seccomp","workspaces":{"/private/demo":{}}}`)
		if out := e.before(req); out.Terminate {
			t.Fatalf("HAPI request rejected: %s", out.ResponseBody)
		}
		r := observed(e, key, "codex")
		if r.ID == "" || len(e.doc.Records) != 1 || e.stats.Captured != uint64(i) {
			t.Fatalf("HAPI snapshot was not collected: records=%d captured=%d", len(e.doc.Records), e.stats.Captured)
		}
		if i > 1 && (r.ID != previous.ID || !r.FirstSeen.Equal(previous.FirstSeen) || !r.LastSeen.After(previous.LastSeen)) {
			t.Fatal("repeated HAPI request did not refresh the existing snapshot")
		}
		req.Metadata["selected_auth_index"], req.Metadata["selected_auth_id"] = "o", testConfigKeyID("codex")
		if out := e.after(req); out.Terminate {
			t.Fatalf("HAPI attempt rejected: %s", out.ResponseBody)
		}
		e.complete(pluginapi.RequestCompletion{RequestID: req.RequestID})
		last, ok := e.previewContext(r)
		if !ok || last.RequestID != req.RequestID || last.TraceID != req.TraceID || last.Attempts != 1 {
			t.Fatalf("HAPI completion did not refresh the reference request: %+v", last)
		}
		preview := e.preview(previewHeaders(), r, last, true)
		if !preview.DerivedFields.Available || !preview.LastPluginRewrite.Available {
			t.Fatal("HAPI request observations unavailable", preview.DerivedFields, preview.LastPluginRewrite)
		}
		input := derivedRow(t, preview.DerivedFields, "header", "workspaces").Input
		if input.State != "value" || len(input.Paths) != 1 || input.Paths[0] != "/private/demo" {
			t.Fatal("HAPI request input missing from comparison", input)
		}
		if log, err := parseReference(referenceFixture(r, last, 1), last); err != nil || !log.Available {
			t.Fatal("HAPI request log could not be correlated", err)
		}
		previous = r
	}
}

func TestDerivedCacheBoundAndRequestLifecycle(t *testing.T) {
	var cache derivedCache
	paths := make([]string, 128)
	for i := range paths {
		paths[i] = fmt.Sprintf("/private/%03d/%s", i, strings.Repeat("p", 480))
	}
	in := derivedInput{Header: derivedTurn{Workspaces: &paths}}
	start := time.Now().UTC()
	contexts := []requestContext{}
	for i := range 180 {
		ctx := requestContext{CallerID: hash("caller"), RequestID: fmt.Sprint(i), StartedAt: start.Add(time.Duration(i) * time.Second)}
		contexts = append(contexts, ctx)
		cache.put(ctx, derivedObservation{Input: in, Output: &in})
		if cache.Bytes > maxDerivedCacheBytes {
			t.Fatal("cache exceeded 16 MiB")
		}
	}
	if _, ok := cache.get(contexts[0]); ok {
		t.Fatal("oldest observation not evicted")
	}
	if latest, ok := cache.get(contexts[len(contexts)-1]); !ok || !reflect.DeepEqual(*latest.Input.Header.Workspaces, paths) {
		t.Fatal("newest full paths were not retained")
	}
	size := 0
	for _, entry := range cache.Entries {
		size += len(entry.Data) + 512
	}
	if cache.Bytes != size {
		t.Fatal("cache byte accounting drifted")
	}
	for _, ctx := range contexts {
		cache.remove(ctx)
	}
	if cache.Bytes != 0 || len(cache.Entries) != 0 {
		t.Fatal("cache deletion leaked")
	}

	e := testEngine(t)
	snapshot, err := prepareConfiguration(e.doc, codexDraft("codex_cli_rs/0.160.0"))
	if err != nil {
		t.Fatal(err)
	}
	snapshot.AppliedAt = time.Now().UTC()
	e.doc.Applied["codex"] = snapshot
	requests := []pluginapi.RequestInterceptRequest{}
	for i := range 2 {
		r := clientRequest(fmt.Sprint(i), "sk-order", "codex", "0.160.0")
		r.Headers.Set(turnHeader, `{"sandbox":"none","workspaces":{"/private/`+r.RequestID+`":{}}}`)
		e.before(r)
		r.Metadata["selected_auth_id"] = testConfigKeyID("codex")
		e.after(r)
		requests = append(requests, r)
	}
	older := e.pending["0"].Context
	newer := e.pending["1"].Context
	if older.StartedAt.Equal(newer.StartedAt) {
		t.Fatal("fixture requires distinct start times")
	}
	e.complete(pluginapi.RequestCompletion{RequestID: "1"})
	e.complete(pluginapi.RequestCompletion{RequestID: "0"})
	if _, ok := e.derived.get(older); ok {
		t.Fatal("out-of-order completed observation retained")
	}
	if last, ok := e.previewContext(record{Family: "codex"}); !ok || last.RequestID != "1" {
		t.Fatal("older completion replaced newer request")
	}
	// Retry failure must clear successful output, even if the previous attempt sent.
	r := requests[1]
	r.RequestID = "retry"
	e.before(r)
	e.after(r)
	r.Headers.Set(turnHeader, "{")
	if !e.after(r).Terminate {
		t.Fatal("invalid retry should fail")
	}
	e.complete(pluginapi.RequestCompletion{RequestID: r.RequestID})
	last, _ := e.previewContext(record{Family: "codex"})
	obs, ok := e.derived.get(last)
	if !ok || obs.Attempt != 2 || obs.Output != nil || last.Rewrite != nil || last.Attempts != 2 {
		t.Fatal("failed retry reused stale successful rewrite", obs, last)
	}
	if _, ok := e.derived.get(newer); ok {
		t.Fatal("superseded per-key observation retained")
	}
	other := clientRequest("other-key", "sk-other-scope", "codex", "0.160.0")
	e.before(other)
	e.complete(pluginapi.RequestCompletion{RequestID: other.RequestID})
	if scoped, ok := e.previewContext(observed(e, "sk-order", "codex")); !ok || scoped.RequestID != "retry" {
		t.Fatal("sourced draft borrowed another key")
	}
	if global, ok := e.previewContext(record{Family: "codex"}); !ok || global.RequestID != other.RequestID {
		t.Fatal("manual draft did not select latest channel request")
	}
	if _, ok := e.previewContext(record{CallerID: hash("unseen"), Family: "codex"}); ok {
		t.Fatal("unseen source must not fall back to another caller")
	}
}

func TestDerivedReferenceAndRestartRecovery(t *testing.T) {
	e := testEngine(t)
	r := previewRecord(t, e, "codex")
	last := routeFor(r, "codex", testConfigKeyID("codex"), "index")
	last.Attempts = 2
	fixture := string(referenceFixture(r, last, 2))
	fixture = strings.Replace(fixture, turnHeader+`: {"installation_id":"selected-installation"}`, turnHeader+`: {"installation_id":"selected-installation","sandbox":"none","workspaces":{"/original/project":{"hash":"SECRET_HASH"}}}`, 1)
	for i, path := range []string{"/first/attempt", "/actual/upstream"} {
		fixture = strings.Replace(fixture, fmt.Sprintf("Originator: attempt-%d\n", i+1), fmt.Sprintf("Originator: attempt-%d\n%s: {\"sandbox\":\"none\",\"workspaces\":{\"%s\":{\"status\":\"SECRET_STATE\"}}}\n", i+1, turnHeader, path), 1)
	}
	// Header and body can have different values; reference parsing must preserve both.
	needle := `{"input":"=== API REQUEST 99 ===\nHeaders:\nAuthorization: hidden"}`
	body := `{"client_metadata":{"x-codex-turn-metadata":"{\"sandbox\":\"seccomp\",\"workspaces\":{\"/actual/body\":{}}}"}}`
	idx := strings.LastIndex(fixture, needle)
	fixture = fixture[:idx] + strings.Replace(fixture[idx:], needle, body, 1)
	got, err := parseReference([]byte(fixture), last)
	if err != nil || !got.Available || got.DerivedFields.Attempt != 2 || derivedRow(t, got.DerivedFields, "header", "workspaces").Value.Paths[0] != "/actual/upstream" || derivedRow(t, got.DerivedFields, "body", "sandbox").Value.Value != "seccomp" {
		t.Fatal("wrong final logged fields", got, err)
	}
	raw, _ := json.Marshal(got)
	for _, disallowed := range []string{"SECRET", "/first/attempt", "/original/project"} {
		if bytes.Contains(raw, []byte(disallowed)) {
			t.Fatal("reference leaked status, earlier attempt or internal projection", disallowed)
		}
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		w.Header().Set("X-CPA-VERSION", ruleVersion)
		if req.URL.Path == "/v8/management/config" {
			w.Write([]byte(`{}`))
		} else if strings.Contains(req.URL.Path, "/logs/requests/") {
			w.Write([]byte(fixture))
		} else {
			w.Write([]byte(`{"models":[]}`))
		}
	}))
	defer server.Close()
	e.cfg.ManagementBaseURL = server.URL
	e.doc.Latest[callerFamilyID(last.CallerID, last.Family)] = last
	e.generation++
	e.flush()
	resumed := newEngine(e.cfg, e.lookup)
	defer resumed.close()
	draft := codexDraft("codex_cli_rs/0.180.0 (Windows)")
	response := configurationRequest(t, resumed, previewHeaders(), "preview", draft)
	var preview previewDocument
	if response.StatusCode != 200 || json.Unmarshal(response.Body, &preview) != nil || !preview.Reference.Available || !preview.DerivedFields.Available || preview.LastPluginRewrite.Available || preview.Scenario.ReferenceScope != "channel" {
		t.Fatalf("log recovery: %d %s", response.StatusCode, response.Body)
	}
	row := derivedRow(t, preview.DerivedFields, "header", "workspaces")
	if row.Input.Paths[0] != "/original/project" || row.Value.Paths[0] != `C:\Users\developer\Documents\project` || !strings.Contains(row.Input.Source, "日志") {
		t.Fatal("did not recover inbound full paths for current draft", row)
	}
	installation := rowFor(t, preview, turnHeader+".installation_id")
	if len(installation.Locations) != 3 || installation.Locations[0].Input.Value != "selected-installation" || !strings.Contains(installation.Locations[0].Input.Source, "日志") || installation.Locations[0].Final.Value != draft.TurnMetadata["installation_id"] || installation.Locations[1].Final.State != "absent" || installation.Locations[2].Final.State != "absent" {
		t.Fatal("installation locations were not recovered from the correlated input log", installation)
	}
	for _, bad := range []string{
		strings.ReplaceAll(fixture, "auth_id="+last.AuthID, "auth_id=wrong"),
		strings.Replace(fixture, "=== API REQUEST 2 ===", "=== API REQUEST 4 ===", 1),
		strings.Split(fixture, "=== API RESPONSE")[0],
	} {
		if parsed, err := parseReference([]byte(bad), last); err == nil || parsed.DerivedFields != nil || parsed.InboundDerived != nil {
			t.Fatal("uncorrelated metadata escaped log validation")
		}
	}
}

func TestDerivedExpandedPathsRemainObservable(t *testing.T) {
	e := testEngine(t)
	draft := codexDraft("codex_cli_rs/0.180.0 (Windows)")
	selected := record{Family: draft.Family, Headers: draft.Headers, TurnMetadata: draft.TurnMetadata}
	selected.ID = recordID("", selected.Family, selected.Headers, selected.TurnMetadata)
	e.doc.Applied["codex"] = snapshot{Record: selected, Source: &configurationSource{Kind: "manual"}, AppliedAt: time.Now().UTC()}
	// The input fits 64 KiB; adding Documents prefixes and a credential username
	// to 128 project paths makes the successful output larger than that limit.
	workspaces := map[string]any{}
	for i := range 128 {
		workspaces[fmt.Sprintf("/project-%03d", i)] = map[string]any{"status": strings.Repeat("x", 460)}
	}
	raw, _ := json.Marshal(map[string]any{"workspaces": workspaces})
	if len(raw) > maxMetadataSize {
		t.Fatal("fixture input too large")
	}
	e.credential = func(string) (map[string]any, error) {
		return map[string]any{"email": strings.Repeat("a", 60) + "@example.com"}, nil
	}
	req := clientRequest("expanded", "sk-expanded", "codex", "0.170.0")
	req.Headers.Set(turnHeader, string(raw))
	if e.before(req).Terminate {
		t.Fatal("valid input rejected")
	}
	req.Metadata["selected_auth_index"], req.Metadata["selected_auth_id"] = "o", "codex-user.json"
	out := e.after(req)
	if out.Terminate || len(out.Headers.Get(turnHeader)) <= maxMetadataSize {
		t.Fatal("fixture did not expand beyond the inbound limit")
	}
	e.complete(pluginapi.RequestCompletion{RequestID: req.RequestID})
	last, _ := e.previewContext(selected)
	observation, ok := e.derived.get(last)
	if !ok || observation.Output == nil || observation.Output.Header.Workspaces == nil || len(*observation.Output.Header.Workspaces) != 128 {
		t.Fatal("successful expanded output disappeared from the observation")
	}
	logged := []byte(turnHeader + ": " + out.Headers.Get(turnHeader))
	if _, loggedDerived, _, err := logFeatures(logged, nil, "codex", "codex", maxRewrittenMetadataSize); err != nil || loggedDerived == nil || loggedDerived.Header.Workspaces == nil || len(*loggedDerived.Header.Workspaces) != 128 {
		t.Fatal("expanded output cannot be displayed from logs", err)
	}
	if _, err := inspectMetadata(out.Headers, nil); err == nil {
		t.Fatal("display parsing relaxed inbound validation")
	}
	predicted := predictDerived(&observation.Input, "input", selected.Headers["User-Agent"], observation.User, "", true)
	if !predicted.Available || !reflect.DeepEqual(derivedRow(t, predicted, "header", "workspaces").Value.Paths, *observation.Output.Header.Workspaces) {
		t.Fatal("large prediction differs from actual output")
	}
}

func TestDerivedLateAttemptCannotReplaceFinalAttempt(t *testing.T) {
	e := testEngine(t)
	draft := codexDraft("codex_cli_rs/0.180.0 (Windows)")
	r := record{Family: draft.Family, Headers: draft.Headers, TurnMetadata: draft.TurnMetadata}
	r.ID = recordID("", r.Family, r.Headers, r.TurnMetadata)
	e.doc.Applied["codex"] = snapshot{Record: r}
	started, release := make(chan struct{}), make(chan struct{})
	e.credential = func(string) (map[string]any, error) {
		close(started)
		<-release
		return map[string]any{"email": "alice@example.com"}, nil
	}
	req := clientRequest("late-attempt", "sk-late-attempt", "codex", "0.170.0")
	req.Headers.Set(turnHeader, `{"sandbox":"seccomp","workspaces":{"/old/attempt":{}}}`)
	e.before(req)
	first := req
	first.Metadata = map[string]any{"selected_auth_index": "o", "selected_auth_id": "codex-alice.json"}
	done := make(chan pluginapi.RequestInterceptResponse, 1)
	go func() { done <- e.after(first) }()
	<-started
	final := req
	final.Metadata = map[string]any{"selected_auth_index": "other", "selected_auth_id": "other.json"}
	e.after(final)
	close(release)
	if (<-done).Terminate {
		t.Fatal("first attempt unexpectedly failed")
	}
	e.complete(pluginapi.RequestCompletion{RequestID: req.RequestID})
	last, _ := e.previewContext(r)
	observation, ok := e.derived.get(last)
	if !ok || observation.Output != nil || observation.Attempt != 2 || last.Provider != "openai" || last.Rewrite != nil {
		t.Fatal("late first attempt replaced the final route/observation")
	}
}
