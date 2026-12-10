package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

func timeFixture(t *testing.T, body, format string, zone string, now time.Time) ([]byte, environmentTime) {
	t.Helper()
	root, err := parseObject([]byte(body))
	if err != nil {
		t.Fatal(err)
	}
	in := inspectTimezone(&root, format)
	updates, result := in.rewrite(zone, now)
	if len(updates) == 0 {
		return []byte(body), result
	}
	out := root.patch(updates)
	if !json.Valid(out) {
		t.Fatalf("invalid rewritten JSON: %s", out)
	}
	return out, result
}

func TestTimezoneStructuredRewriteAndIdempotence(t *testing.T) {
	now := time.Date(2026, 10, 21, 23, 30, 0, 0, time.UTC)
	env := "<environment_context><cwd>/private/keep</cwd><timezone>Europe/Paris</timezone><current_date>2001-01-01</current_date></environment_context>"
	fixtures := []struct{ name, body, format string }{
		{"instructions", `{"instructions":` + string(jsonString("before\n"+env+"\nafter")) + `,"input":[],"number":1e+30}`, "codex"},
		{"developer", `{"input":[{"role":"developer","content":` + string(jsonString(env)) + `}]}`, "codex"},
		{"user text blocks", `{"input":[{"role":"user","content":[{"type":"input_text","text":` + string(jsonString(env)) + `},{"type":"input_image","image_url":"DO_NOT_TOUCH"}]}]}`, "codex"},
		{"string input", `{"input":` + string(jsonString(env)) + `}`, "codex"},
		{"chat", `{"messages":[{"role":"user","content":"hello"}]}`, "openai"},
		{"empty instructions", `{"instructions":null,"input":[]}`, "codex"},
		{"missing instructions", `{"input":[]}`, "codex"},
		{"existing instructions", `{"instructions":"KEEP 中文 😀","input":[]}`, "codex"},
		{"empty environment", `{"instructions":"<environment_context><cwd>/keep</cwd></environment_context>"}`, "codex"},
		{"self closing environment", `{"instructions":"<environment_context/>"}`, "codex"},
		{"self closing fields", `{"instructions":"<environment_context><timezone/><current_date/></environment_context>"}`, "codex"},
		{"claude system", `{"system":"KEEP","messages":[{"role":"user","content":"hello"}]}`, "claude"},
		{"claude blocks", `{"system":[{"type":"text","text":"KEEP","cache_control":{"type":"ephemeral"}}],"messages":[]}`, "claude"},
		{"claude missing system", `{"messages":[]}`, "claude"},
		{"unicode escaped", `{"instructions":"\u003cenvironment_context\u003e\u003ctimezone\u003eUTC\u003c/timezone\u003e\u003c/environment_context\u003e"}`, "codex"},
	}
	for _, tc := range fixtures {
		t.Run(tc.name, func(t *testing.T) {
			first, summary := timeFixture(t, tc.body, tc.format, "Asia/Shanghai", now)
			if summary.Timezone.Value != "Asia/Shanghai" || summary.CurrentDate.Value != "2026-10-22" || bytes.Equal(first, []byte(tc.body)) {
				t.Fatalf("not rewritten: %+v %s", summary, first)
			}
			second, _ := timeFixture(t, string(first), tc.format, "Asia/Shanghai", now)
			if !bytes.Equal(first, second) {
				t.Fatalf("not idempotent:\n%s\n%s", first, second)
			}
			third, result := timeFixture(t, string(second), tc.format, "America/Los_Angeles", now.Add(24*time.Hour))
			if result.Timezone.Value != "America/Los_Angeles" || result.CurrentDate.Value != "2026-10-22" || bytes.Equal(second, third) {
				t.Fatal("generated block did not update on timezone/day change", string(third), result)
			}
			var got map[string]json.RawMessage
			json.Unmarshal(first, &got)
			if strings.Contains(tc.body, `"number":1e+30`) && string(got["number"]) != "1e+30" {
				t.Fatal("number representation changed")
			}
			if tc.format == "claude" && got["instructions"] != nil {
				t.Fatal("inserted wrong format field")
			}
		})
	}
}

func TestTimezoneBoundariesConflictsAndFailOpen(t *testing.T) {
	now := time.Date(2026, 3, 8, 7, 30, 0, 0, time.UTC)
	protected := `{"type":"function","name":"clock","parameters":{"timezone":"KEEP","value":1e+30}}`
	env := "<environment_context><timezone>UTC</timezone></environment_context>"
	body := `{ "input":[{"role":"assistant","content":` + string(jsonString(env)) + `},{"type":"function_call_output","output":` + string(jsonString(env)) + `},{"role":"user","content":"Timezone: Europe/Paris (ordinary words)"}], "tools":[` + protected + `], "unknown":1e+30 }`
	out, result := timeFixture(t, body, "codex", "Asia/Tokyo", now)
	if !bytes.Contains(out, []byte(protected)) || !bytes.Contains(out, []byte(`"unknown":1e+30`)) || !bytes.Contains(out, []byte(`"role":"assistant","content":`+string(jsonString(env)))) || result.Timezone.Value != "Asia/Tokyo" {
		t.Fatal("changed protected payload", string(out))
	}
	original := `{"instructions":"<environment_context><timezone>UTC</timezone></environment_context><environment_context><timezone>Asia/Tokyo</timezone></environment_context>"}`
	root, _ := parseObject([]byte(original))
	in := inspectTimezone(&root, "codex")
	if in.capturedZone() != "" || in.summary.Timezone.State != "unknown" {
		t.Fatal("conflicting zones arbitrarily selected", in.summary)
	}
	changed, summary := timeFixture(t, original, "codex", "Europe/Paris", now)
	if summary.Timezone.Value != "Europe/Paris" || bytes.Count(changed, []byte("Europe/Paris")) != 2 {
		t.Fatal("conflicting environments not normalized", string(changed))
	}
	for _, raw := range []string{
		`{"instructions":"<environment_context><timezone>UTC</environment_context>"}`,
		`{"instructions":"<environment_context><environment_context></environment_context></environment_context>"}`,
		`{"instructions":"<environment_context"}`,
		`{"instructions":123,"input":[]}`,
		`{"instructions":"<environment_context><timezone>UTC</timezone></environment_context>","input":[{"role":"user","content":"<environment_context>"}]}`,
	} {
		got, result := timeFixture(t, raw, "codex", "Asia/Tokyo", now)
		if !bytes.Equal(got, []byte(raw)) || !strings.Contains(result.Message, "跳过") {
			t.Fatal("unsafe payload not preserved", raw, result)
		}
	}
	root, _ = parseObject([]byte(`{"input":[]}`))
	if updates, _ := inspectTimezone(&root, "codex").rewrite("", now); len(updates) > 0 {
		t.Fatal("empty setting changed body")
	}
	huge := `{"input":"` + strings.Repeat("x", maxTimezoneBody) + `"}`
	got, result := timeFixture(t, huge, "codex", "UTC", now)
	if string(got) != huge || !strings.Contains(result.Message, "16 MiB") {
		t.Fatal("size bound failed")
	}
	rawItems := strings.Repeat(`{"role":"user","content":"x"},`, maxTimezoneTexts) + `{"role":"user","content":"x"}`
	raw := `{"input":[` + rawItems + `]}`
	got, result = timeFixture(t, raw, "codex", "UTC", now)
	if string(got) != raw || !strings.Contains(result.Message, "512") {
		t.Fatal("text bound failed")
	}
}

func TestTimezoneValidationAndDST(t *testing.T) {
	for _, zone := range []string{"Local", "../../etc/passwd", "/etc/passwd", "UTC\n", "bad-zone", "UTC+08:00"} {
		if _, err := timezoneLocation(zone); err == nil {
			t.Fatalf("accepted invalid timezone %q", zone)
		}
	}
	if _, err := normalizeTimezone("claude", "UTC"); err == nil {
		t.Fatal("Claude timezone accepted")
	}
	for _, tc := range []struct{ utc, date string }{
		{"2026-03-08T07:30:00Z", "2026-03-07"}, // PST before the transition
		{"2026-03-09T07:30:00Z", "2026-03-09"}, // PDT, date boundary moved
		{"2026-11-02T07:30:00Z", "2026-11-01"}, // PST again
	} {
		now, _ := time.Parse(time.RFC3339, tc.utc)
		_, result := timeFixture(t, `{"input":[]}`, "codex", "America/Los_Angeles", now)
		if result.CurrentDate.Value != tc.date {
			t.Fatal("DST date wrong", tc, result)
		}
	}
}

func TestTimezoneConfigurationLifecycleAndPrivacy(t *testing.T) {
	e, f, auth := nativeFixtureEngine(t, `{}`)
	baseline := copyObject(f.doc)
	nativeManagementResult(t, e, auth, "apply", `{"family":"codex","timezone":"Asia/Shanghai"}`)
	if f.writes != 0 || !reflect.DeepEqual(f.doc, baseline) || len(e.doc.Applied) != 0 {
		t.Fatal("timezone-only application activated a snapshot or wrote native settings")
	}
	draft := codexDraft("codex_cli_rs/0.160.0 (Linux; x86_64)")
	draft.Timezone = "Asia/Shanghai"
	saveConfiguration(t, e, auth, draft)
	req := clientRequest("time-request", "sk-timezone", "codex", "0.160.0")
	req.SourceFormat = "codex"
	req.Body = []byte(`{"input":[{"role":"user","content":"PRIVATE_PROMPT_MUST_NOT_PERSIST"}],"client_metadata":{"x-codex-installation-id":"unchanged"}}`)
	req.Headers.Set(turnHeader, `{"sandbox":"seccomp","sandbox_mode":"read-only","workspaces":{"/private/demo":{}}}`)
	if got := e.before(req); got.Terminate {
		t.Fatal(got)
	}
	req.Metadata = map[string]any{"selected_auth_index": "o", "selected_auth_id": "oauth-account"}
	got := e.after(req)
	if got.Terminate || !bytes.Contains(got.Body, []byte("Asia/Shanghai")) || !bytes.Contains(got.Body, []byte("selected-installation")) {
		t.Fatal("timezone not applied", got)
	}
	meta, err := inspectMetadata(got.Headers, got.Body)
	expected := rewriteRules[platformOf(draft.Headers["User-Agent"])]
	if err != nil || meta.header.fields["sandbox"] != expected.Sandbox || string(meta.header.object.values["sandbox_mode"]) != `"read-only"` {
		t.Fatal("complete snapshot did not activate derived rules", err, got)
	}
	e.complete(pluginapi.RequestCompletion{RequestID: req.RequestID, Outcome: pluginapi.RequestCompletionSucceeded})
	e.flush()
	raw, err := os.ReadFile(e.cfg.DataPath)
	if err != nil || bytes.Contains(raw, []byte("PRIVATE_PROMPT")) || bytes.Contains(raw, []byte("current_date")) {
		t.Fatal("private or dynamic data persisted", err)
	}
	loaded, err := loadDocument(e.cfg.DataPath)
	if err != nil || loaded.Version != storeVersion || loaded.Applied["codex"].Record.Timezone != "Asia/Shanghai" {
		t.Fatal("restart lost timezone", err)
	}
	// Clearing the identity disables all rules and restores native settings.
	nativeManagementResult(t, e, auth, "apply", `{"family":"codex","headers":{}}`)
	if _, ok := e.doc.Applied["codex"]; ok || !reflect.DeepEqual(f.doc, baseline) {
		t.Fatal("empty configuration did not disable and restore")
	}
	req.RequestID = "empty-time"
	req.Body = []byte(`{"input":[]}`)
	e.before(req)
	got = e.after(req)
	if got.Terminate || len(got.Body) > 0 || len(got.Headers) != 0 || len(got.ClearHeaders) != 0 {
		t.Fatal("empty apply semantics incorrect", got)
	}
	if _, err = e.nativeMutate(auth, "disable", "", "codex"); err != nil {
		t.Fatal(err)
	}
	req.RequestID = "disabled-time"
	e.before(req)
	got = e.after(req)
	if got.Terminate || len(got.Body) > 0 || len(got.Headers) != 0 || len(got.ClearHeaders) != 0 {
		t.Fatal("disabled rules still changed request", got)
	}
	for _, payload := range []string{`{"family":"codex","timezone":null}`, `{"family":"codex","timezone":"Local"}`, `{"family":"codex","timezone":"UTC\n"}`, `{"family":"codex","timezone":"UTC","timezone":"Asia/Tokyo"}`} {
		response := e.management(pluginapi.ManagementRequest{Method: http.MethodPost, Path: managementBase + "/apply", Headers: auth, Body: []byte(payload)})
		if response.StatusCode < 400 {
			t.Fatal("invalid config accepted", payload, response)
		}
	}
}

func TestTimezonePreviewMatchesSkippedRequestsAndProtocols(t *testing.T) {
	e, f, auth := nativeFixtureEngine(t, `{}`)
	for _, tc := range []struct {
		name, body string
		ws, stream bool
		want       string
	}{
		{"http", `{"input":[]}`, false, false, "Asia/Tokyo"},
		{"sse", `{"input":[]}`, false, true, "Asia/Tokyo"},
		{"malformed", `{"instructions":"<environment_context>"}`, false, false, ""},
		{"websocket", `{"input":[]}`, true, true, "Asia/Tokyo"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := clientRequest("preview-"+tc.name, "sk-preview-time", "codex", "0.160.0")
			r.Body = []byte(tc.body)
			r.SourceFormat = "codex"
			r.Stream = tc.stream
			if tc.ws {
				r.Headers.Set("Upgrade", "websocket")
			}
			if res := e.before(r); res.Terminate {
				t.Fatal(res)
			}
			r.Metadata = map[string]any{"selected_auth_index": "o", "selected_auth_id": "oauth"}
			if res := e.after(r); res.Terminate {
				t.Fatal(res)
			}
			e.complete(pluginapi.RequestCompletion{RequestID: r.RequestID, Outcome: pluginapi.RequestCompletionSucceeded})
			draft := codexDraft("codex_cli_rs/0.160.0 (Linux; x86_64)")
			draft.Timezone = "Asia/Tokyo"
			response := configurationRequest(t, e, auth, "preview", draft)
			var p previewDocument
			if response.StatusCode != 200 || json.Unmarshal(response.Body, &p) != nil || p.EnvironmentTime == nil {
				t.Fatal("preview missing", string(response.Body))
			}
			if got := p.EnvironmentTime.Result.Timezone.Value; got != tc.want {
				t.Fatalf("unsafe or incorrect prediction: %+v", p.EnvironmentTime)
			}
			protocol := "非流式请求"
			if tc.stream {
				protocol = "流式请求"
			}
			if p.Scenario.Protocol != protocol {
				t.Fatal("protocol conflated", p.Scenario.Protocol, protocol)
			}
		})
	}
	if f.writes != 0 {
		t.Fatal("preview wrote native settings")
	}
}

func TestTimezoneCollectionIdentityExcludesDate(t *testing.T) {
	e := testEngine(t)
	for i, fixture := range []struct{ zone, date string }{
		{"UTC", "2026-10-21"}, {"UTC", "2026-10-22"}, {"Asia/Tokyo", "2026-10-22"},
	} {
		r := clientRequest(fmt.Sprintf("capture-time-%d", i), "sk-capture-time", "codex", "0.160.0")
		r.Body = []byte(`{"instructions":` + string(jsonString(environmentText(fixture.zone, fixture.date))) + `,"input":[]}`)
		e.before(r)
		want := 1
		if i == 2 {
			want = 2
		}
		if len(e.doc.Records) != want {
			t.Fatal("date entered identity or timezone was omitted", i, len(e.doc.Records))
		}
	}
}

func FuzzTimezoneRewrite(f *testing.F) {
	for _, seed := range []string{
		`{"input":[]}`,
		`{"instructions":"<environment_context><timezone>UTC</timezone></environment_context>"}`,
		`{"messages":[{"role":"user","content":[{"type":"text","text":"<environment_context/>"}]}]}`,
		`{"system":[{"type":"text","text":"keep"}],"messages":[]}`,
	} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, raw string) {
		if len(raw) > 1<<20 {
			t.Skip()
		}
		root, err := parseObject([]byte(raw))
		if err != nil {
			return
		}
		now := time.Date(2026, 10, 21, 0, 0, 0, 0, time.UTC)
		updates, _ := inspectTimezone(&root, "codex").rewrite("Asia/Shanghai", now)
		if len(updates) == 0 {
			return
		}
		result := root.patch(updates)
		next, err := parseObject(result)
		if err != nil {
			t.Fatalf("invalid patched JSON: %v", err)
		}
		again, _ := inspectTimezone(&next, "codex").rewrite("Asia/Shanghai", now)
		if len(again) > 0 && !bytes.Equal(result, next.patch(again)) {
			t.Fatal("rewrite is not idempotent")
		}
		for name, value := range root.values {
			switch name {
			case "input", "instructions", "system", "messages":
				continue
			}
			if !bytes.Equal(value, next.values[name]) {
				t.Fatalf("unrelated field %q changed", name)
			}
		}
	})
}

func TestTimezoneRejectsNestedFieldTagsWithoutPanic(t *testing.T) {
	now := time.Date(2026, 10, 21, 23, 30, 0, 0, time.UTC)
	for _, body := range []string{
		`{"instructions":"<environment_context><timezone><current_date>2026-01-01</current_date></timezone></environment_context>","input":[]}`,
		`{"instructions":"<environment_context><current_date><timezone>UTC</timezone></current_date></environment_context>","input":[]}`,
	} {
		got, summary := timeFixture(t, body, "codex", "Asia/Shanghai", now)
		if string(got) != body || !strings.Contains(summary.Message, "跳过") {
			t.Fatalf("nested tags were rewritten or not skipped: %s %+v", got, summary)
		}
	}
}

func TestTimezoneTextRewritePreservesRawCharacters(t *testing.T) {
	now := time.Date(2026, 10, 21, 23, 30, 0, 0, time.UTC)
	body := []byte(`{"instructions":"<environment_context><timezone>UTC</timezone></environment_context> keep <b>a&b</b>","input":[]}`)
	root, err := parseObject(body)
	if err != nil {
		t.Fatal(err)
	}
	in := inspectTimezone(&root, "codex")
	updates, result := in.rewrite("Asia/Shanghai", now)
	if len(updates) == 0 {
		t.Fatal("timezone not rewritten", result.Message)
	}
	out := root.patch(updates)
	if !bytes.Contains(out, []byte(`keep <b>a&b</b>`)) || bytes.Contains(out, []byte(`\u003cb\u003e`)) {
		t.Fatalf("prompt text was HTML-escaped: %s", out)
	}
	if !json.Valid(out) {
		t.Fatalf("invalid rewritten JSON: %s", out)
	}
}
