package main

import (
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

func TestCodexHeaderFallbackUsesCredentialKind(t *testing.T) {
	e, _, auth := nativeFixtureEngine(t, `{"api-keys":{"codex":[{"keys":[{"auth_index":"old-key","api-key":"fake"}]}]}}`)
	draft := codexDraft("codex_cli_rs/0.160.0 (Linux; x86_64)")
	saveConfiguration(t, e, auth, draft)
	for _, tc := range []struct {
		id, index, wantUA string
	}{
		{testConfigKeyID("codex"), "old-key", draft.Headers["User-Agent"]},
		{"codex:apikey:fedcba987654", "new-key", draft.Headers["User-Agent"]},
		{"oauth.json", "o", ""},
		{"gemini:apikey:team.json", "o", ""},
		{"openai-compatibility:team:work.json", "o", ""},
		{"codex:apikey:work.json", "o", ""},
	} {
		t.Run(tc.id, func(t *testing.T) {
			req := clientRequest(tc.id, "sk-fallback", "codex", "0.170.0")
			if out := e.before(req); out.Terminate {
				t.Fatal(out)
			}
			req.Metadata["selected_auth_id"], req.Metadata["selected_auth_index"] = tc.id, tc.index
			out := e.after(req)
			if out.Terminate || out.Headers.Get("User-Agent") != tc.wantUA || out.Headers.Get("Originator") != draft.Headers["Originator"] || out.Headers.Get("X-Codex-Beta-Features") != draft.Headers["X-Codex-Beta-Features"] {
				t.Fatalf("wrong native/default fallback for %s: %+v", tc.id, out)
			}
			e.complete(pluginapi.RequestCompletion{RequestID: req.RequestID})
		})
	}
}
