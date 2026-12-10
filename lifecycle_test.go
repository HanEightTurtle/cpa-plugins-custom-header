package main

import (
	"encoding/json"
	"path/filepath"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

func TestWebSocketReplayPreservesRoundAcrossCompletionOrders(t *testing.T) {
	for _, late := range []bool{false, true} {
		name := "completion-first"
		if late {
			name = "replay-first"
		}
		t.Run(name, func(t *testing.T) {
			e := testEngine(t)
			key := "sk-replay"
			seed := clientRequest("seed", key, "codex", "0.160.0")
			e.before(seed)
			frozen := observed(e, key, "codex")
			applyRecord(t, e, frozen)
			e.complete(pluginapi.RequestCompletion{RequestID: seed.RequestID})

			a, b := "codex:apikey:123456789abc", "codex:apikey:abcdef123456"
			req := clientRequest("round", key, "codex", "0.161.0")
			req.SourceFormat, req.TraceID, req.Stream = "openai-response", "socket-trace", true
			req.Metadata["execution_session_id"] = "socket"
			req.Metadata["pinned_auth_id"] = a
			req.Headers.Set(turnHeader, `{"installation_id":"incoming"}`)
			req.Body = []byte(`{"client_metadata":{"x-codex-installation-id":"incoming"}}`)
			if out := e.before(req); out.Terminate {
				t.Fatal(out)
			}
			req.Metadata["selected_auth_id"], req.Metadata["selected_auth_index"] = a, "index-a"
			if out := e.after(req); out.Terminate || out.Headers.Get(turnHeader) == "" {
				t.Fatal(out)
			}
			old := pluginapi.RequestCompletion{
				RequestID: req.RequestID, CompletedAt: time.Now(), Outcome: "failed", StatusCode: 429,
				Metadata: map[string]any{"pinned_auth_id": a, "execution_session_id": "socket"},
			}
			if !late {
				e.complete(old)
			}
			applyRecord(t, e, observed(e, key, "codex"))
			delete(req.Metadata, "pinned_auth_id")
			req.Metadata["excluded_auth_ids"] = []any{a}
			if out := e.before(req); out.Terminate {
				t.Fatal(out)
			}
			req.Metadata["selected_auth_id"], req.Metadata["selected_auth_index"] = b, "index-b"
			out := e.after(req)
			if out.Terminate || string(out.Body) != `{"client_metadata":{"x-codex-installation-id":"selected-installation"}}` {
				t.Fatal("replayed attempt lost the frozen configuration", string(out.Body), out)
			}
			e.complete(old)
			e.complete(pluginapi.RequestCompletion{
				RequestID: req.RequestID, CompletedAt: time.Now(), Outcome: "succeeded",
				Metadata: map[string]any{"excluded_auth_ids": []any{a}, "execution_session_id": "socket"},
			})
			e.flush()
			doc, err := loadDocument(e.cfg.DataPath)
			last := doc.Latest[callerFamilyID(frozen.CallerID, "codex")]
			if err != nil || last.RequestID != req.RequestID || last.TraceID != req.TraceID || last.Attempts != 2 ||
				last.AuthID != b || last.AuthIndex != "index-b" || last.AppliedRecordID != frozen.ID || last.Outcome != "succeeded" ||
				len(e.pending) != 0 || len(e.replay) != 0 || e.stats.Captured != 2 {
				t.Fatal("replay failed to publish the final observation", err, last, e.stats)
			}
		})
	}
}

func TestCompletionStaysWithinDataPathEpoch(t *testing.T) {
	e := testEngine(t)
	old := e.cfg
	next := old
	next.DataPath = filepath.Join(t.TempDir(), "new-store.json")
	req := clientRequest("old-store", "sk-path", "codex", "0.161.0")
	e.before(req)
	req.Metadata["selected_auth_id"] = testConfigKeyID("codex")
	e.after(req)
	if err := e.reconfigure(next); err != nil {
		t.Fatal(err)
	}
	e.complete(pluginapi.RequestCompletion{RequestID: req.RequestID, Outcome: "succeeded"})
	e.flush()
	first, err := loadDocument(old.DataPath)
	if err != nil || len(first.Records) != 1 || len(first.Latest) != 0 {
		t.Fatal("capture did not remain in original store", err, first)
	}
	second, err := loadDocument(next.DataPath)
	if err != nil || len(second.Records) != 0 || len(second.Latest) != 0 || len(e.pending) != 0 {
		t.Fatal("old request crossed into the new store", err, second)
	}
}

func TestClaudeFallbackProtectsNativeAndHelperRequests(t *testing.T) {
	e, f, auth := nativeFixtureEngine(t, `{}`)
	saveConfiguration(t, e, auth, configurationDraft{Family: "claude", Headers: map[string]string{
		"User-Agent": "claude-cli/2.1.280 (external, cli)", "X-Stainless-Timeout": "777", "X-Stainless-Future": "sample",
	}})
	writes := f.writes
	for _, tc := range []struct {
		name, path, xApp, body string
		fallback               bool
	}{
		{"plain", "/v1/messages", "", `{"max_tokens":16}`, true},
		{"native", "/v1/messages", "cli", `{"max_tokens":16}`, false},
		{"native background", "/v1/messages", "cli-bg", `{"max_tokens":16}`, false},
		{"count tokens", "/v1/messages/count_tokens", "", `{}`, false},
		{"quota", "/v1/messages", "", `{"max_tokens":1}`, false},
		{"title", "/v1/messages", "", `{"system":"Return a short title","output_config":{"format":{"schema":{"properties":{"title":{}}}}}}`, false},
		{"title without schema", "/v1/messages", "", `{"system":[{"text":"Write the title in the predominant language"}]}`, false},
		{"regular structured output", "/v1/messages", "", `{"output_config":{"format":{"schema":{"properties":{"title":{}}}}}}`, true},
		{"single-token inference", "/v1/messages", "", `{"max_tokens":1,"messages":[{"role":"user","content":"A or B?"}]}`, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := clientRequest(tc.name, "sk-claude-safety", "claude", "2.1.322")
			req.Metadata["request_path"] = tc.path
			req.Headers.Set("X-App", tc.xApp)
			req.Headers.Set("Anthropic-Beta", "request-beta")
			req.Headers.Set("X-Stainless-Async", "async")
			req.Body = []byte(tc.body)
			if out := e.before(req); out.Terminate {
				t.Fatal(out)
			}
			req.Metadata["selected_auth_id"] = testConfigKeyID("claude")
			out := e.after(req)
			if out.Terminate || (len(out.Headers) > 0) != tc.fallback || out.Headers.Get("Anthropic-Beta") != "" || out.Headers.Get("X-Stainless-Async") != "" {
				t.Fatal("unexpected Claude fallback", out)
			}
			r := e.pending[req.RequestID].Context
			if r.Headers["Anthropic-Beta"] != "" || r.Headers["X-Stainless-Async"] != "" || f.writes != writes {
				t.Fatal("request-scoped header was captured or written")
			}
		})
	}
}

func TestUnappliedCodexStaticRouteAndSelectedCredentialFailure(t *testing.T) {
	for _, tc := range []struct {
		name, id, index string
	}{
		{name: "no credential"},
		{name: "unknown selected ID", id: "unknown.json"},
		{name: "unknown selected index", index: "unknown"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := testEngine(t)
			req := clientRequest("cross-format", "sk-static-route", "codex", "0.160.0")
			req.SourceFormat = "openai-response"
			req.Metadata["request_path"] = "/v1/responses"
			if out := e.before(req); out.Terminate {
				t.Fatal(out)
			}
			req.ToFormat = "openai"
			req.Metadata["selected_auth_id"], req.Metadata["selected_auth_index"] = tc.id, tc.index
			out := e.after(req)
			// No applied snapshot exists, so neither a static route nor an
			// unresolved credential may be intercepted.
			if out.Terminate || len(out.Headers) != 0 || len(out.Body) != 0 || e.stats.Unresolved != 0 {
				t.Fatal("unapplied request was intercepted", out)
			}
		})
	}
}

func TestUnrecognizedWebSocketReplayRetainsFrozenStateWithoutObservation(t *testing.T) {
	for _, tc := range []struct {
		name string
		move bool
	}{
		{name: "same store"},
		{name: "rebound before first completion", move: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := testEngine(t)
			apply := func(install string) {
				t.Helper()
				s, err := prepareConfiguration(e.doc, configurationDraft{
					Family: "codex", Headers: map[string]string{
						"Originator": "selected", "User-Agent": "codex_cli_rs/0.160.0", "X-Codex-Beta-Features": "multi_agent",
					}, TurnMetadata: map[string]string{"installation_id": install},
				})
				if err != nil {
					t.Fatal(err)
				}
				s.AppliedAt = time.Now().UTC()
				e.doc.Applied["codex"] = s
				e.generation++
			}
			apply("original")
			a, b := "codex:apikey:123456789abc", "codex:apikey:abcdef123456"
			req := clientRequest("neutral-turn", "sk-neutral", "codex", "0.161.0")
			req.Headers.Set("User-Agent", "fixture-client")
			req.Headers.Del("Originator")
			req.Headers.Set(turnHeader, `{"installation_id":"incoming"}`)
			req.Body = []byte(`{"client_metadata":{"x-codex-installation-id":"incoming"}}`)
			req.SourceFormat, req.Stream = "openai-response", true
			req.Metadata["execution_session_id"], req.Metadata["pinned_auth_id"] = "socket", a
			if out := e.before(req); out.Terminate {
				t.Fatal(out)
			}
			req.Metadata["selected_auth_id"] = a
			if out := e.after(req); out.Terminate {
				t.Fatal("first credential did not use the snapshot", out)
			} else {
				assertSynthesizedIdentity(t, out, "original")
			}
			firstEpoch := e.pending[req.RequestID].StoreEpoch
			oldPath := e.cfg.DataPath
			if tc.move {
				cfg := e.cfg
				cfg.DataPath = filepath.Join(t.TempDir(), "other.json")
				if err := e.reconfigure(cfg); err != nil {
					t.Fatal(err)
				}
			}
			apply("later")
			e.complete(pluginapi.RequestCompletion{RequestID: req.RequestID, Outcome: "failed", StatusCode: 429, CompletedAt: time.Now()})
			delete(req.Metadata, "pinned_auth_id")
			req.Metadata["excluded_auth_ids"] = []any{a}
			if out := e.before(req); out.Terminate {
				t.Fatal(out)
			}
			req.Metadata["selected_auth_id"] = b
			if out := e.after(req); out.Terminate {
				t.Fatal("replayed credential loaded a new snapshot", out)
			} else {
				assertSynthesizedIdentity(t, out, "original")
			}
			pending := e.pending[req.RequestID]
			if pending.StoreEpoch != firstEpoch || pending.Context.Attempts != 2 || pending.Context.AuthID != b {
				t.Fatal("replay lost its store epoch or attempts", pending)
			}
			e.complete(pluginapi.RequestCompletion{RequestID: req.RequestID, Outcome: "succeeded", CompletedAt: time.Now()})
			e.flush()
			for _, path := range []string{oldPath, e.cfg.DataPath} {
				d, err := loadDocument(path)
				if err != nil || len(d.Records) != 0 || len(d.Latest) != 0 {
					t.Fatal("unrecognized client was captured", err, d)
				}
			}
			if len(e.pending) != 0 || len(e.replay) != 0 {
				t.Fatal("final completion left replay state")
			}
		})
	}
}

func assertSynthesizedIdentity(t *testing.T, out pluginapi.RequestInterceptResponse, installation string) {
	t.Helper()
	var body struct {
		ClientMetadata map[string]string `json:"client_metadata"`
	}
	if err := json.Unmarshal(out.Body, &body); err != nil {
		t.Fatalf("client_metadata body is invalid: %v %s", err, out.Body)
	}
	turn := parseTurnHeader(t, out.Headers)
	if body.ClientMetadata["x-codex-installation-id"] != installation || turn["installation_id"] != installation {
		t.Fatalf("snapshot installation lost: %v / %v", body.ClientMetadata, turn)
	}
	if body.ClientMetadata["x-codex-turn-metadata"] != out.Headers.Get(turnHeader) || body.ClientMetadata["session_id"] != turn["session_id"] || body.ClientMetadata["x-codex-window-id"] != turn["window_id"] {
		t.Fatalf("body and header disagree: %v / %v", body.ClientMetadata, turn)
	}
}
