package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func referenceFixture(r record, last requestContext, attempts int) []byte {
	var b strings.Builder
	fmt.Fprintf(&b, "=== REQUEST INFO ===\nVersion: %s\nURL: /v1/responses\nMethod: POST\nTimestamp: %s\n\n=== HEADERS ===\n", ruleVersion, last.StartedAt.Add(-time.Millisecond).Format(time.RFC3339Nano))
	for _, key := range sortedKeys(r.Headers) {
		fmt.Fprintf(&b, "%s: %s\n", key, r.Headers[key])
	}
	if len(r.TurnMetadata) > 0 {
		raw, _ := json.Marshal(r.TurnMetadata)
		fmt.Fprintf(&b, "%s: %s\n", turnHeader, raw)
	}
	// Embedded section-like text is data, not an instruction to the parser.
	body, _ := json.Marshal(map[string]string{"input": "=== API REQUEST 99 ===\nHeaders:\nAuthorization: hidden"})
	fmt.Fprintf(&b, "Authorization: masked\n\n=== REQUEST BODY ===\n%s\n\n", body)
	for i := 1; i <= attempts; i++ {
		fmt.Fprintf(&b, "=== API REQUEST %d ===\nTimestamp: %s\nUpstream URL: https://example.test/responses\nHTTP Method: POST\nAuth: provider=%s, auth_id=%s\n\nHeaders:\nUser-Agent: upstream-agent\nVersion: unmanaged\nOriginator: attempt-%d\nAuthorization: masked\n\nBody:\n%s\n\n", i, last.StartedAt.Add(time.Duration(i)*time.Millisecond).Format(time.RFC3339Nano), last.Provider, last.AuthID, i, body)
	}
	b.WriteString("=== API RESPONSE 1 ===\nStatus: 200\n\nBody:\n{}\n\n=== RESPONSE ===\nStatus: 200\n{}\n")
	return []byte(b.String())
}
func TestReferenceSelectsLastAttemptAndRejectsAmbiguity(t *testing.T) {
	e := testEngine(t)
	r := previewRecord(t, e, "codex")
	last := routeFor(r, "codex", "codex:apikey:fake", "index")
	last.Attempts = 2
	raw := referenceFixture(r, last, 2)
	got, err := parseReference(raw, last)
	if err != nil || !got.Available || got.Headers["Originator"] != "attempt-2" || got.Headers["Version"] != "" || len(got.Headers) != 2 {
		t.Fatalf("reference: %+v %v", got, err)
	}
	for name, change := range map[string]func(string) string{
		"credential":        func(s string) string { return strings.ReplaceAll(s, "auth_id=codex:apikey:fake", "auth_id=other") },
		"inbound":           func(s string) string { return strings.Replace(s, "codex_cli_rs/2.1.280", "codex_cli_rs/changed", 1) },
		"duplicate attempt": func(s string) string { return strings.Replace(s, "=== API REQUEST 2 ===", "=== API REQUEST 1 ===", 1) },
		"duplicate header": func(s string) string {
			return strings.ReplaceAll(s, "User-Agent: upstream-agent", "User-Agent: upstream-agent\nuser-agent: another")
		},
		"truncated": func(s string) string { return strings.Split(s, "=== API RESPONSE")[0] },
		"raw fake section": func(s string) string {
			return strings.Replace(s, "=== REQUEST BODY ===\n", "=== REQUEST BODY ===\n=== API REQUEST 1 ===\n", 1)
		},
		"websocket": func(s string) string {
			return strings.Replace(s, "Method: POST", "Method: POST\nDownstream Transport: websocket", 1)
		},
		"version": func(s string) string { return strings.Replace(s, "Version: "+ruleVersion, "Version: 8.1.14", 1) },
		"duplicate version": func(s string) string {
			return strings.Replace(s, "Version: "+ruleVersion, "Version: "+ruleVersion+"\nVersion: 9.0.0", 1)
		},
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := parseReference([]byte(change(string(raw))), last); err == nil {
				t.Fatal("accepted ambiguous log")
			}
		})
	}
	older := last
	older.StartedAt = older.StartedAt.Add(time.Hour)
	if _, err := parseReference(raw, older); err == nil {
		t.Fatal("accepted older request as latest")
	}
}

func TestReferenceVersionProvenance(t *testing.T) {
	e := testEngine(t)
	r := previewRecord(t, e, "codex")
	last := routeFor(r, "codex", "codex:apikey:fake", "index")
	fixture := string(referenceFixture(r, last, 1))
	for _, version := range []string{ruleVersion, "v" + ruleVersion + "+build.1", "8.1.21", "9.0.0", "v10.0.0-rc.1"} {
		t.Run(version, func(t *testing.T) {
			raw := []byte(strings.Replace(fixture, "Version: "+ruleVersion, "Version: "+version, 1))
			got, err := parseReference(raw, last)
			wantWarning := version != ruleVersion && version != "v"+ruleVersion+"+build.1"
			if err != nil || !got.Available || got.Headers["Originator"] != "attempt-1" || (got.VersionWarning != "") != wantWarning {
				t.Fatalf("reference=%+v err=%v", got, err)
			}
			if wantWarning && (!strings.Contains(got.VersionWarning, version) || !strings.Contains(got.VersionWarning, ruleVersion)) {
				t.Fatalf("missing log/defaults versions: %q", got.VersionWarning)
			}
			// Future versions must still pass the full structure/correlation checks.
			for _, broken := range []string{
				strings.Replace(string(raw), "auth_id=codex:apikey:fake", "auth_id=other", 1),
				strings.Split(string(raw), "=== API RESPONSE")[0],
			} {
				if _, err := parseReference([]byte(broken), last); err == nil {
					t.Fatal("newer version bypassed log validation")
				}
			}
		})
	}
	for _, version := range []string{"", "dev", "8.1.19", "8.1.20-rc.1"} {
		raw := strings.Replace(fixture, "Version: "+ruleVersion, "Version: "+version, 1)
		if _, err := parseReference([]byte(raw), last); err == nil {
			t.Fatalf("accepted invalid/below-baseline log version %q", version)
		}
	}
	if _, err := parseReference([]byte(strings.Replace(fixture, "Version: "+ruleVersion+"\n", "", 1)), last); err == nil {
		t.Fatal("accepted log without a CPA version")
	}
}
func TestReferenceReadsOnlyCorrelatedLog(t *testing.T) {
	e := testEngine(t)
	r := previewRecord(t, e, "codex")
	last := routeFor(r, "codex", "codex:apikey:fake", "index")
	raw := referenceFixture(r, last, 1)
	var requested []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		requested = append(requested, req.URL.Path)
		w.Write(raw)
	}))
	defer server.Close()
	e.cfg.ManagementBaseURL = server.URL
	got := e.reference(previewHeaders(), last, true)
	if !got.Available || len(requested) != 1 || requested[0] != "/v8/management/observability/logs/requests/trace-1" {
		t.Fatal("wrong log lookup", got, requested)
	}
	last.RecordID = strings.Repeat("a", 64)
	got = e.reference(previewHeaders(), last, true)
	if got.Available || len(got.Headers) != 0 {
		t.Fatal("reference leaked mismatch")
	}
}
