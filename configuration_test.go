package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"reflect"
	"strings"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

func configurationRequest(t *testing.T, e *engine, auth http.Header, path string, draft configurationDraft) pluginapi.ManagementResponse {
	t.Helper()
	raw, err := json.Marshal(draft)
	if err != nil {
		t.Fatal(err)
	}
	return e.management(pluginapi.ManagementRequest{Method: "POST", Path: managementBase + "/" + path, Headers: auth, Body: raw})
}

func saveConfiguration(t *testing.T, e *engine, auth http.Header, draft configurationDraft) {
	t.Helper()
	got := configurationRequest(t, e, auth, "apply", draft)
	if got.StatusCode != 200 {
		t.Fatalf("apply: %d %s", got.StatusCode, got.Body)
	}
}

func codexDraft(ua string) configurationDraft {
	return configurationDraft{Family: "codex", Headers: map[string]string{
		"User-Agent": ua, "Originator": "codex_cli_rs", "X-Codex-Beta-Features": "multi_agent",
	}, TurnMetadata: map[string]string{"installation_id": "selected-installation"}}
}

func sameStoredJSON(a, b any) bool {
	left, errLeft := json.Marshal(a)
	right, errRight := json.Marshal(b)
	return errLeft == nil && errRight == nil && sameJSON(left, right)
}

func TestHistoryKeepsFiveDistinctMostRecentlySeenPerCallerFamily(t *testing.T) {
	e := testEngine(t)
	key := "sk-history-shared-tail"
	records := []record{}
	for i := 0; i < 5; i++ {
		e.before(clientRequest(fmt.Sprint(i), key, "codex", fmt.Sprintf("0.160.%d", i)))
		records = append(records, observed(e, key, "codex"))
	}
	applyRecord(t, e, records[1])
	e.before(clientRequest("repeat", key, "codex", "0.160.0"))
	refreshed := observed(e, key, "codex")
	if refreshed.ID != records[0].ID || refreshed.FirstSeen != records[0].FirstSeen || !refreshed.LastSeen.After(records[0].LastSeen) {
		t.Fatal("duplicate content did not preserve identity and refresh recency")
	}
	e.before(clientRequest("sixth", key, "codex", "0.160.5"))
	if len(e.doc.Records) != 5 {
		t.Fatalf("retained %d snapshots", len(e.doc.Records))
	}
	if _, exists := e.doc.Records[records[1].ID]; exists {
		t.Fatal("least recently seen combination was not evicted")
	}
	if _, exists := e.doc.Records[records[0].ID]; !exists {
		t.Fatal("recently repeated content was evicted")
	}
	e.before(clientRequest("claude", key, "claude", "2.1.280"))
	e.before(clientRequest("other-key", "sk-other-shared-tail", "codex", "0.160.5"))
	if len(e.doc.Records) != 7 || e.doc.Applied["codex"].Record.ID != records[1].ID {
		t.Fatal("history crossed group boundaries or changed the active copy")
	}
	e.flush()
	d, err := loadDocument(e.cfg.DataPath)
	if err != nil || len(d.Records) != 7 || d.Applied["codex"].Record.ID != records[1].ID {
		t.Fatal("retention or active copy did not survive persistence", err)
	}
}

func TestFullStoreStillRotatesAnExistingFiveSnapshotGroup(t *testing.T) {
	e := testEngine(t)
	for i := 0; i < maxRecords; i++ {
		key := "sk-full-history"
		if i >= snapshotsPerKey {
			key = fmt.Sprintf("sk-other-%d", i)
		}
		e.before(clientRequest(fmt.Sprintf("full-%d", i), key, "codex", fmt.Sprint(i)))
	}
	e.before(clientRequest("full-replacement", "sk-full-history", "codex", "latest"))
	latest := observed(e, "sk-full-history", "codex")
	if len(e.doc.Records) != maxRecords || latest.Headers["User-Agent"] != "codex_cli_rs/latest" || e.stats.Captured != maxRecords+1 {
		t.Fatal("global cap prevented normal group rotation")
	}
}

func TestDraftRejectsRetiredHeadersAndHeaderCountOverflow(t *testing.T) {
	e, f, auth := nativeFixtureEngine(t, `{}`)
	for _, name := range []string{"Anthropic-Beta", "x-stainless-ASYNC"} {
		draft := configurationDraft{Family: "claude", Headers: map[string]string{name: "value"}}
		for _, action := range []string{"apply", "preview"} {
			if response := configurationRequest(t, e, auth, action, draft); response.StatusCode != 400 {
				t.Fatalf("%s accepted %s: %s", action, name, response.Body)
			}
		}
	}
	draft := configurationDraft{Family: "claude", Headers: map[string]string{}}
	for i := 0; i <= maxFeatureHeaders; i++ {
		draft.Headers[fmt.Sprintf("X-Stainless-Test-%d", i)] = "value"
	}
	if response := configurationRequest(t, e, auth, "apply", draft); response.StatusCode != 400 || f.writes != 0 {
		t.Fatal("header count overflow was accepted")
	}
}

func TestManualConfigurationPreviewSaveClearAndRestore(t *testing.T) {
	e, f, auth := nativeFixtureEngine(t, `{"upstream":{"claude":{"header-defaults":{"user-agent":"original-ua","os":"OriginalOS"}}},"unrelated":"keep"}`)
	original := copyObject(f.doc)
	draft := configurationDraft{Family: "claude", Headers: map[string]string{"user-agent": "  manual-agent  ", "X-Stainless-Os": "Linux"}}
	response := configurationRequest(t, e, auth, "preview", draft)
	var preview previewDocument
	if response.StatusCode != 200 || json.Unmarshal(response.Body, &preview) != nil || preview.Scenario.Kind != "baseline" || preview.Reference.Available {
		t.Fatalf("manual preview: %d %s", response.StatusCode, response.Body)
	}
	if rowFor(t, preview, "User-Agent").Final.Value != "manual-agent" || rowFor(t, preview, "User-Agent").Record.Source != "编辑值" || f.writes != 0 || len(e.doc.Applied) != 0 {
		t.Fatal("preview wrote state or did not use normalized draft values")
	}
	saveConfiguration(t, e, auth, draft)
	active := e.doc.Applied["claude"]
	if active.Source.Kind != "manual" || active.Record.CallerID != "" || active.Record.Headers["User-Agent"] != "manual-agent" || len(e.doc.Records) != 0 {
		t.Fatal("manual values were not separate from collected history", active)
	}
	loaded, err := loadDocument(e.cfg.DataPath)
	if err != nil || !sameStoredJSON(loaded.Applied, e.doc.Applied) {
		t.Fatal("manual configuration failed to reload", err)
	}
	// Full replacement: clearing an old field restores its original native value.
	draft.Headers = map[string]string{"User-Agent": "", "X-Stainless-Os": "Windows"}
	saveConfiguration(t, e, auth, draft)
	if textAt(f.doc, "upstream", "claude", "header-defaults", "user-agent") != "original-ua" || textAt(f.doc, "upstream", "claude", "header-defaults", "os") != "Windows" {
		t.Fatal("cleared field still had the previous override", f.doc)
	}
	draft.Headers = map[string]string{}
	writes := f.writes
	response = configurationRequest(t, e, auth, "preview", draft)
	if response.StatusCode != 200 || json.Unmarshal(response.Body, &preview) != nil || rowFor(t, preview, "X-Stainless-Os").Final.Value != "OriginalOS" || f.writes != writes {
		t.Fatalf("empty preview did not restore baseline: %s", response.Body)
	}
	saveConfiguration(t, e, auth, draft)
	if len(e.doc.Applied) != 0 || !reflect.DeepEqual(f.doc, original) {
		t.Fatal("empty draft did not disable and restore original native settings", f.doc)
	}
}

func TestCompleteManualConfigurationSurvivesRestartAndRewrites(t *testing.T) {
	e, _, auth := nativeFixtureEngine(t, `{}`)
	draft := codexDraft("codex_cli_rs/0.160.0 (Linux; x86_64)")
	draft.TurnMetadata["installation_id"] = "manual-installation"
	saveConfiguration(t, e, auth, draft)
	restarted := newEngine(e.cfg, e.lookup)
	defer restarted.close()
	if restarted.loadBlocked || len(restarted.doc.Records) != 0 || restarted.doc.Applied["codex"].Record.TurnMetadata["installation_id"] != "manual-installation" {
		t.Fatal("complete manual config did not reload")
	}
	req := clientRequest("metadata-manual", "sk-manual-metadata", "codex", "0.160.0")
	req.Headers.Set(turnHeader, `{"installation_id":"original","other":"keep"}`)
	restarted.before(req)
	req.Metadata["selected_auth_id"] = testConfigKeyID("codex")
	got := restarted.after(req)
	if got.Terminate || !strings.Contains(got.Headers.Get(turnHeader), `"installation_id":"manual-installation"`) || !strings.Contains(got.Headers.Get(turnHeader), `"other":"keep"`) {
		t.Fatal("manual metadata was not rewritten", got)
	}
}

func TestEditedSourceSurvivesDeletionEvictionAndRestart(t *testing.T) {
	e, _, auth := nativeFixtureEngine(t, `{}`)
	original := captureNative(t, e, "codex", "0.160.0")
	draft := configurationDraft{Family: "codex", Headers: cloneHeaders(original.Headers), TurnMetadata: cloneHeaders(original.TurnMetadata), SourceRecordID: original.ID}
	draft.Headers["User-Agent"] = "codex_cli_rs/0.170.0 (Linux; x86_64)"
	saveConfiguration(t, e, auth, draft)
	if e.doc.Records[original.ID].Headers["User-Agent"] != original.Headers["User-Agent"] || e.doc.Applied["codex"].Source.Kind != "edited" {
		t.Fatal("editing changed the source record")
	}
	for i := 1; i < 7; i++ {
		captureNative(t, e, "codex", fmt.Sprintf("0.160.%d", i))
	}
	if _, exists := e.doc.Records[original.ID]; exists {
		t.Fatal("fixture source was not evicted")
	}
	e.flush()
	loaded, err := loadDocument(e.cfg.DataPath)
	if err != nil || loaded.Applied["codex"].Source.Record.ID != original.ID || loaded.Applied["codex"].Record.Headers["User-Agent"] != draft.Headers["User-Agent"] {
		t.Fatal("source provenance or edited values did not survive restart", err)
	}
	draft.Headers["Originator"] = "manual-originator"
	saveConfiguration(t, e, auth, draft)
	if e.doc.Applied["codex"].Source.Record.CallerID != original.CallerID {
		t.Fatal("editing an evicted source lost its known caller")
	}
	draft.Headers = cloneHeaders(original.Headers)
	saveConfiguration(t, e, auth, draft)
	if e.doc.Applied["codex"].Source.Kind != "snapshot" {
		t.Fatal("restoring original contents did not restore source classification")
	}
	// A source removed before first application is advisory, with no fabricated caller.
	fresh := captureNative(t, e, "claude", "2.1.280")
	if err := e.mutate("delete", []string{fresh.ID}, ""); err != nil {
		t.Fatal(err)
	}
	saveConfiguration(t, e, auth, configurationDraft{Family: "claude", Headers: fresh.Headers, SourceRecordID: fresh.ID})
	active := e.doc.Applied["claude"]
	if active.Source.RecordID != fresh.ID || active.Record.CallerID != "" || active.Source.Record != nil {
		t.Fatal("missing source blocked saving or fabricated caller provenance")
	}
}

func TestConfigurationRejectsInvalidInputsWithoutNativeWrites(t *testing.T) {
	e, f, auth := nativeFixtureEngine(t, `{}`)
	for _, raw := range []string{
		`{"family":"claude"}`,
		`{"family":"gemini","headers":{}}`,
		`{"family":"claude","headers":{"Authorization":"secret"}}`,
		`{"family":"claude","headers":{"User-Agent":"one","user-agent":"two"}}`,
		`{"family":"claude","headers":{"User-Agent":"one","User-Agent":"two"}}`,
		`{"family":"claude","headers":{"User-Agent":null}}`,
		`{"family":"claude","headers":{"User-Agent":"one\nmalformed"}}`,
		`{"family":"claude","headers":{"Bad Header":"bad"}}`,
		`{"family":"claude","headers":{},"turn_metadata":{"installation_id":"wrong-family"}}`,
		`{"family":"codex","headers":{},"turn_metadata":{"sandbox":"seccomp"}}`,
		`{"family":"codex","headers":{},"source_record_id":"invalid"}`,
		`{"family":"codex","headers":{},"extra":true}`,
		`{"family":"codex","headers":{},"headers":{}}`,
		`{"family":"codex","headers":null}`,
		`{"family":"codex","headers":{}} {}`,
		`{"record_id":"","family":"codex","headers":{}}`,
	} {
		for _, path := range []string{"apply", "preview"} {
			got := e.management(pluginapi.ManagementRequest{Method: "POST", Path: managementBase + "/" + path, Headers: auth, Body: []byte(raw)})
			if got.StatusCode != 400 || f.writes != 0 || len(e.doc.Applied) != 0 {
				t.Fatalf("%s accepted %s: %d %s", path, raw, got.StatusCode, got.Body)
			}
		}
	}
}

func TestManualSaveFailureAndExternalConflictKeepPreviousConfig(t *testing.T) {
	for _, failure := range []string{"journal", "commit", "native", "external"} {
		t.Run(failure, func(t *testing.T) {
			e, f, auth := nativeFixtureEngine(t, `{}`)
			draft := configurationDraft{Family: "claude", Headers: map[string]string{"User-Agent": "original-applied"}}
			saveConfiguration(t, e, auth, draft)
			before := cloneSnapshots(e.doc.Applied)
			beforeNative := copyObject(f.doc)
			switch failure {
			case "journal":
				e.write = func(string, []byte) error { return errors.New("disk unavailable") }
			case "commit":
				calls := 0
				e.write = func(path string, raw []byte) error {
					calls++
					if calls == 2 {
						return errors.New("commit failure")
					}
					return atomicWrite(path, raw)
				}
			case "native":
				f.rejectWrite = true
			case "external":
				object(nestedValue(f.doc, "upstream", "claude", "header-defaults"))["user-agent"] = "externally-changed"
				beforeNative = copyObject(f.doc)
			}
			draft.Headers["User-Agent"] = "new-value"
			got := configurationRequest(t, e, auth, "apply", draft)
			e.write = atomicWrite
			if got.StatusCode < 400 || !reflect.DeepEqual(e.doc.Applied, before) || !reflect.DeepEqual(f.doc, beforeNative) {
				t.Fatalf("%s failure did not keep the old config: %d %s", failure, got.StatusCode, got.Body)
			}
		})
	}
}
