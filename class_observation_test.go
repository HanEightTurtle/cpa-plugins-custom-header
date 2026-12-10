package main

import (
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

func dshRequest(id, key string) pluginapi.RequestInterceptRequest {
	return pluginapi.RequestInterceptRequest{
		RequestID:    id,
		SourceFormat: "openai",
		Headers: http.Header{
			"Authorization": {"Bearer " + key},
			"User-Agent":    {"deepseek-harness/0.2.2-rc.5 (+https://github.com/deepseek-ai/deepseek-harness) dsh-profile/web"},
			"Originator":    {"pi"},
			"Session-Id":    {"session-e8a5f10e-c6f5-4195-8463-eb169bef93fd"},
		},
		Body:     []byte(`{"model":"gpt-6.2-sol","messages":[{"role":"user","content":"hi"}]}`),
		Metadata: map[string]any{"caller_scope": hash("cli-proxy-api:caller-scope:v1\x00" + key), "request_path": "/v1/chat/completions"},
	}
}

func TestDSHRequestBecomesClassObservation(t *testing.T) {
	e := testEngine(t)
	key := "sk-dsh-class"
	e.before(clientRequest("capture", key, "codex", "0.155.0"))
	applied := observed(e, key, "codex")
	applyRecord(t, e, applied)

	req := dshRequest("dsh-1", key)
	if out := e.before(req); out.Terminate {
		t.Fatalf("dsh request rejected: %s", out.ResponseBody)
	}
	req.Metadata["selected_auth_index"] = "o"
	if out := e.after(req); out.Terminate {
		t.Fatalf("dsh after rejected: %s", out.ResponseBody)
	}
	e.complete(pluginapi.RequestCompletion{RequestID: req.RequestID, Outcome: "success"})

	if len(e.doc.Records) != 1 {
		t.Fatalf("dsh created a snapshot record: %d", len(e.doc.Records))
	}
	if len(e.doc.Latest) != 0 {
		t.Fatalf("dsh created a latest entry: %d", len(e.doc.Latest))
	}
	if len(e.doc.Classes) != 1 {
		t.Fatalf("dsh class observations = %d, want 1", len(e.doc.Classes))
	}
	var row classObservation
	for _, item := range e.doc.Classes {
		row = item
	}
	scope := req.Metadata["caller_scope"].(string)
	if row.Class != classDSH || row.CallerID != scope || row.KeyLabel == "" {
		t.Fatalf("class identity = %+v", row)
	}
	if row.UserAgent != req.Headers.Get("User-Agent") || row.Originator != "pi" {
		t.Fatalf("class client fields = %+v", row)
	}
	if row.SessionToken != "session-e8a5f10e-c6f5-4195-8463-eb169bef93fd" || row.SessionID != "e8a5f10e-c6f5-4195-8463-eb169bef93fd" {
		t.Fatalf("class session = %+v", row)
	}
	if row.Provider != "codex" || row.Model != "gpt-6.2-sol" || row.Outcome != "success" || row.Attempts != 1 {
		t.Fatalf("class upstream fields = %+v", row)
	}
	if row.AppliedRecordID != applied.ID {
		t.Fatalf("applied record = %q, want %q", row.AppliedRecordID, applied.ID)
	}

	response := e.management(pluginapi.ManagementRequest{Method: "GET", Path: managementBase + "/status"})
	var status statusDocument
	if err := json.Unmarshal(response.Body, &status); err != nil || len(status.Classes) != 1 || status.Classes[0].Class != classDSH {
		t.Fatalf("status classes = %+v (%v)", status.Classes, err)
	}

	e.flush()
	loaded, err := loadDocument(e.cfg.DataPath)
	if err != nil || len(loaded.Classes) != 1 {
		t.Fatalf("persisted classes = %d (%v)", len(loaded.Classes), err)
	}
}

func TestNonDSHCallersDoNotCreateClassObservations(t *testing.T) {
	e := testEngine(t)
	key := "sk-class-other"

	codex := clientRequest("codex", key, "codex", "0.155.0")
	e.before(codex)
	e.complete(pluginapi.RequestCompletion{RequestID: codex.RequestID, Outcome: "success"})

	unknown := clientRequest("unknown", key, "claude", "2.1.280")
	unknown.Headers.Set("User-Agent", "curl/8.5.0")
	unknown.Headers.Del("Originator")
	unknown.Headers.Del("X-Stainless-Runtime-Version")
	e.before(unknown)
	e.complete(pluginapi.RequestCompletion{RequestID: unknown.RequestID, Outcome: "success"})

	if len(e.doc.Classes) != 0 {
		t.Fatalf("non-DSH caller created a class observation: %+v", e.doc.Classes)
	}
}

func TestClassObservationExpires(t *testing.T) {
	e := testEngine(t)
	key := "sk-class-expire"
	req := dshRequest("dsh-expire", key)
	e.before(req)
	e.complete(pluginapi.RequestCompletion{RequestID: req.RequestID, Outcome: "success"})
	if len(e.doc.Classes) != 1 {
		t.Fatalf("class observations = %d", len(e.doc.Classes))
	}
	for id, row := range e.doc.Classes {
		row.StartedAt = time.Now().Add(-25 * time.Hour)
		e.doc.Classes[id] = row
	}
	e.expire()
	if len(e.doc.Classes) != 0 {
		t.Fatalf("expired class observation kept: %+v", e.doc.Classes)
	}
}

func TestInvalidClassObservationIsRejectedOnLoad(t *testing.T) {
	doc := emptyDocument()
	doc.Classes["bad"] = classObservation{Class: classDSH, CallerID: "not-a-caller", StartedAt: time.Now()}
	raw, err := json.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := decodeDocument(raw); err == nil {
		t.Fatal("invalid class observation accepted")
	}
}
