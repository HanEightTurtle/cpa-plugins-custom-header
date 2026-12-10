package main

import (
	"encoding/json"
	"net/http"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

const titleHelperBody = `{"model":"gpt-6.2-sol","input":[{"role":"developer","content":"Create a concise title for an AI coding-assistant session from the supplied human messages.\nReturn only the title on one line."},{"role":"user","content":[{"type":"input_text","text":"hi"}]}],"stream":true}`

func TestTitleHelperRequestDetection(t *testing.T) {
	if !titleHelperRequest([]byte(titleHelperBody)) {
		t.Fatal("title helper body not detected")
	}
	main := `{"model":"gpt-6.2-sol","input":[{"role":"developer","content":"You are a coding agent."},{"role":"user","content":"Create a concise title for an AI coding-assistant session"}]}`
	if titleHelperRequest([]byte(main)) {
		t.Fatal("a later mention of the title instruction was treated as the helper")
	}
	parts := `{"model":"gpt-6.2-sol","input":[{"role":"system","content":[{"type":"input_text","text":"Create a concise title for an AI coding-assistant session"}]}]}`
	if !titleHelperRequest([]byte(parts)) {
		t.Fatal("array-content title helper body not detected")
	}
	if titleHelperRequest(nil) {
		t.Fatal("empty body detected as the helper")
	}
}

func TestTitleHelperSkipsFullTurnIdentity(t *testing.T) {
	e := testEngine(t)
	key := "sk-title-helper"
	e.before(clientRequest("capture", key, "codex", "0.155.0"))
	applyRecord(t, e, observed(e, key, "codex"))

	req := pluginapi.RequestInterceptRequest{
		RequestID:    "title-helper",
		SourceFormat: "openai-response",
		Headers: http.Header{
			"Authorization": {"Bearer " + key},
			"User-Agent":    {"deepseek-harness/0.2.2-rc.5 (+https://github.com/deepseek-ai/deepseek-harness)"},
			"Session-Id":    {"session-e8a5f10e-c6f5-4195-8463-eb169bef93fd"},
		},
		Body:     []byte(titleHelperBody),
		Metadata: map[string]any{"caller_scope": hash("cli-proxy-api:caller-scope:v1\x00" + key), "request_path": "/v1/responses"},
	}
	if out := e.before(req); out.Terminate {
		t.Fatalf("title helper rejected: %s", out.ResponseBody)
	}
	req.Metadata["selected_auth_index"] = "o"
	out := e.after(req)
	if out.Terminate {
		t.Fatalf("title helper after rejected: %s", out.ResponseBody)
	}
	if out.Headers.Get("User-Agent") != "codex_cli_rs/0.155.0" || out.Headers.Get("Originator") != "codex_cli_rs" {
		t.Fatalf("identity headers not applied: %v", out.Headers)
	}
	if out.Headers.Get(turnHeader) != "" || out.Headers.Get("Thread-Id") != "" || out.Headers.Get("X-Codex-Window-Id") != "" {
		t.Fatalf("title helper gained turn identity: %v", out.Headers)
	}
	var body map[string]any
	if err := json.Unmarshal(out.Body, &body); err != nil {
		t.Fatalf("title helper body is not JSON: %v", err)
	}
	client, ok := body["client_metadata"].(map[string]any)
	if !ok {
		t.Fatalf("title helper body has no client_metadata: %s", out.Body)
	}
	if client["x-codex-turn-metadata"] != `{"thread_source":"thread_title"}` {
		t.Fatalf("title helper metadata = %v", client["x-codex-turn-metadata"])
	}
	if _, exists := client["x-codex-installation-id"]; exists {
		t.Fatalf("title helper gained a full installation member: %v", client)
	}
}

func TestTitleHelperPurposeHeaderDetection(t *testing.T) {
	cases := []struct {
		name   string
		value  string
		header bool
		want   bool
	}{
		{"exact", "session-title", true, true},
		{"case and space", "  Session-Title  ", true, true},
		{"other purpose", "session-subtitle", true, false},
		{"present but empty", "", true, false},
		{"absent", "", false, false},
	}
	for _, c := range cases {
		h := http.Header{}
		if c.header {
			h.Set(titleHelperPurposeHeader, c.value)
		}
		if got := titleHelperPurpose(h); got != c.want {
			t.Fatalf("%s: titleHelperPurpose = %v, want %v", c.name, got, c.want)
		}
	}
}

func TestTitleHelperPurposeHeaderAloneSkipsTurnIdentity(t *testing.T) {
	e := testEngine(t)
	key := "sk-title-purpose"
	e.before(clientRequest("capture", key, "codex", "0.155.0"))
	applyRecord(t, e, observed(e, key, "codex"))

	main := `{"model":"gpt-6.2-sol","input":[{"role":"developer","content":"You are a coding agent."},{"role":"user","content":"hi"}],"stream":true}`
	req := pluginapi.RequestInterceptRequest{
		RequestID:    "title-purpose",
		SourceFormat: "openai-response",
		Headers: http.Header{
			"Authorization":          {"Bearer " + key},
			"User-Agent":             {"deepseek-harness/0.2.2-rc.5 (+https://github.com/deepseek-ai/deepseek-harness)"},
			"Session-Id":             {"session-e8a5f10e-c6f5-4195-8463-eb169bef93fd"},
			titleHelperPurposeHeader: {"session-title"},
		},
		Body:     []byte(main),
		Metadata: map[string]any{"caller_scope": hash("cli-proxy-api:caller-scope:v1\x00" + key), "request_path": "/v1/responses"},
	}
	if out := e.before(req); out.Terminate {
		t.Fatalf("title helper rejected: %s", out.ResponseBody)
	}
	req.Metadata["selected_auth_index"] = "o"
	out := e.after(req)
	if out.Terminate {
		t.Fatalf("title helper after rejected: %s", out.ResponseBody)
	}
	if out.Headers.Get(turnHeader) != "" || out.Headers.Get("Thread-Id") != "" || out.Headers.Get("X-Codex-Window-Id") != "" {
		t.Fatalf("title helper gained turn identity: %v", out.Headers)
	}
	cleared := false
	for _, name := range out.ClearHeaders {
		if name == titleHelperPurposeHeader {
			cleared = true
		}
	}
	if !cleared {
		t.Fatalf("purpose header was not cleared upstream: %v", out.ClearHeaders)
	}
	if out.Headers.Get(titleHelperPurposeHeader) != "" {
		t.Fatalf("purpose header leaked into upstream headers: %v", out.Headers)
	}
}
