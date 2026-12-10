package main

import (
	"net/http"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

const (
	pckSession    = "11111111-1111-4111-8111-111111111111"
	headerSession = "22222222-2222-4222-8222-222222222222"
	threadSession = "33333333-3333-4333-8333-333333333333"
	clientSession = "44444444-4444-4444-8444-444444444444"
)

func deriveSession(t *testing.T, policy sessionPolicy, headers http.Header, body, scope, caller string) string {
	t.Helper()
	req := pluginapi.RequestInterceptRequest{Headers: headers, Body: []byte(body), CallerScope: scope, Metadata: map[string]any{}}
	m, err := inspectMetadata(req.Headers, req.Body)
	if err != nil {
		t.Fatal(err)
	}
	return policy.derive(req, m, requestContext{CallerID: caller})
}

func TestSessionPolicyPrecedence(t *testing.T) {
	allHeaders := http.Header{
		"Session-Id":          {"session-" + headerSession},
		"Thread-Id":           {"session-" + threadSession},
		"X-Client-Request-Id": {"session-" + clientSession},
	}
	for _, tc := range []struct {
		name    string
		policy  sessionPolicy
		headers http.Header
		body    string
		scope   string
		caller  string
		want    string
	}{
		{"prompt cache key first", derivedSessionPolicy, allHeaders, `{"prompt_cache_key":"session-` + pckSession + `","input":"hi"}`, "", "caller-1", pckSession},
		{"session header next", derivedSessionPolicy, allHeaders, `{"input":"hi"}`, "", "caller-1", headerSession},
		{"thread header next", derivedSessionPolicy, http.Header{"Thread-Id": {"session-" + threadSession}, "X-Client-Request-Id": {"session-" + clientSession}}, `{"input":"hi"}`, "", "caller-1", threadSession},
		{"client request header next", derivedSessionPolicy, http.Header{"X-Client-Request-Id": {"session-" + clientSession}}, `{"input":"hi"}`, "", "caller-1", clientSession},
		{"caller scope fallback", derivedSessionPolicy, http.Header{}, `{"input":"hi"}`, "scope-1", "caller-1", uuidV5("caller\x00scope-1")},
		{"context caller fallback", derivedSessionPolicy, http.Header{}, `{"input":"hi"}`, "", "caller-1", uuidV5("caller\x00caller-1")},
		{"no source", derivedSessionPolicy, http.Header{}, `{"input":"hi"}`, "", "", ""},
		{"zero policy derives nothing", sessionPolicy{}, allHeaders, `{"prompt_cache_key":"session-` + pckSession + `"}`, "scope-1", "caller-1", ""},
		{"non-uuid token is hashed", derivedSessionPolicy, http.Header{}, `{"prompt_cache_key":"session-not-a-uuid"}`, "", "caller-1", normalizeSession("session-not-a-uuid")},
		{"malformed cache key falls through", derivedSessionPolicy, http.Header{"Session-Id": {"session-" + headerSession}}, `{"prompt_cache_key":42}`, "", "caller-1", headerSession},
		{"duplicate session header falls through", derivedSessionPolicy, http.Header{"Session-Id": {"session-" + headerSession, "session-other"}, "Thread-Id": {"session-" + threadSession}}, `{"input":"hi"}`, "", "caller-1", threadSession},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := deriveSession(t, tc.policy, tc.headers, tc.body, tc.scope, tc.caller); got != tc.want {
				t.Fatalf("derive = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestClientClassSessionPolicy(t *testing.T) {
	for _, class := range []clientClass{classCodexTUI, classCodexExec, classCodexDesktop, classCodexVSCode, classCodexAtlas, classHAPI} {
		if got := class.sessionPolicy(); got != (sessionPolicy{}) {
			t.Errorf("%s session policy = %+v, want zero", class, got)
		}
	}
	for _, class := range []clientClass{classClaudeCode, classDSH, classUnknown} {
		if got := class.sessionPolicy(); got != derivedSessionPolicy {
			t.Errorf("%s session policy = %+v, want derived", class, got)
		}
	}
}

func TestCodexFillPrefersPromptCacheKey(t *testing.T) {
	headers := http.Header{
		"Session-Id": {"session-" + headerSession},
		"Thread-Id":  {"session-" + threadSession},
	}
	body := []byte(`{"prompt_cache_key":"session-` + pckSession + `","input":"hi"}`)
	req := pluginapi.RequestInterceptRequest{RequestID: "precedence", Headers: headers, Body: body}
	m, err := inspectMetadata(headers, body)
	if err != nil {
		t.Fatal(err)
	}
	record := record{Headers: map[string]string{"User-Agent": "codex-tui/0.170.0"}, TurnMetadata: map[string]string{"installation_id": "install-1"}}
	fill := buildCodexFill(classDSH.identityPlan(), record, req, m, requestContext{CallerID: "caller-1"}, time.UnixMilli(1796888798710), "developer")
	if fill == nil || fill.Session != pckSession {
		t.Fatalf("fill session = %+v, want pck id", fill)
	}
}
