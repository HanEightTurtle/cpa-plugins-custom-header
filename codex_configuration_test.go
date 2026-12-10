package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

func TestCodexIdentityGroupAtEveryManagementEntry(t *testing.T) {
	for _, source := range []string{"manual", "record"} {
		for mask := 0; mask < 16; mask++ {
			t.Run(fmt.Sprintf("%s/%04b", source, mask), func(t *testing.T) {
				e, f, auth := nativeFixtureEngine(t, `{"upstream":{"codex":{"disable-codex-cloaking":false}},"api-keys":{"codex":[{"keys":[{"auth_index":"key","disable-codex-cloaking":false}]}]}}`)
				baseline := copyObject(f.doc)
				saveConfiguration(t, e, auth, codexDraft("codex-tui/0.160.0 (Linux; x86_64)"))
				previous := cloneSnapshots(e.doc.Applied)
				stored, err := os.ReadFile(e.cfg.DataPath)
				if err != nil {
					t.Fatal(err)
				}
				draft := codexDraft(" codex_vscode/0.170.0 (Windows 11; x64) ")
				draft.Headers["Originator"] = " codex_vscode "
				draft.Timezone = "Asia/Tokyo"
				for i, name := range []string{"Originator", "User-Agent", "X-Codex-Beta-Features"} {
					if mask&(1<<i) == 0 {
						draft.Headers[name] = " "
					}
				}
				if mask&8 == 0 {
					draft.TurnMetadata["installation_id"] = " "
				}
				request := func(path string) pluginapi.ManagementResponse {
					if source == "manual" {
						return configurationRequest(t, e, auth, path, draft)
					}
					h, m, err := normalizeConfiguration("codex", draft.Headers, draft.TurnMetadata)
					if err != nil {
						t.Fatal(err)
					}
					r := record{CallerID: hash("group-record"), Family: "codex", Headers: h, TurnMetadata: m, Timezone: draft.Timezone, FirstSeen: time.Now().UTC(), LastSeen: time.Now().UTC()}
					r.ID = featureRecordID(r.CallerID, r.Family, h, m, r.Timezone)
					e.doc.Records[r.ID] = r
					if path == "preview" {
						return e.management(pluginapi.ManagementRequest{Method: "GET", Path: managementBase + "/preview", Headers: auth, Query: map[string][]string{"record_id": {r.ID}}})
					}
					return e.management(pluginapi.ManagementRequest{Method: "POST", Path: managementBase + "/apply", Headers: auth, Body: []byte(`{"record_id":"` + r.ID + `"}`)})
				}
				writes := f.writes
				preview := request("preview")
				if f.writes != writes {
					t.Fatal("preview wrote native configuration")
				}
				applied := request("apply")
				if mask != 0 && mask != 15 {
					for _, result := range []pluginapi.ManagementResponse{preview, applied} {
						if result.StatusCode != 400 || !strings.Contains(string(result.Body), "缺少") {
							t.Fatal("partial identity accepted", result.StatusCode, string(result.Body))
						}
					}
					current, _ := os.ReadFile(e.cfg.DataPath)
					if f.writes != writes || !sameStoredJSON(e.doc.Applied, previous) || !bytes.Equal(stored, current) {
						t.Fatal("invalid identity changed active or persisted state")
					}
					return
				}
				if preview.StatusCode != 200 || applied.StatusCode != 200 {
					t.Fatal(string(preview.Body), string(applied.Body))
				}
				if mask == 0 {
					if len(e.doc.Applied) != 0 || !reflect.DeepEqual(f.doc, baseline) {
						t.Fatal("empty identity did not disable and restore", f.doc)
					}
					var p previewDocument
					if json.Unmarshal(preview.Body, &p) != nil || p.EnvironmentTime.Result.Timezone.Value == "Asia/Tokyo" || p.DerivedFields.UserAgent.State != "absent" {
						t.Fatal("empty identity predicted active rewrites", string(preview.Body))
					}
					if rowFor(t, p, "timezone").Record.Value != draft.Timezone {
						t.Fatal("disabled preview lost the submitted timezone value")
					}
					for _, plan := range p.NativePlan {
						if plan.Name == "timezone" {
							t.Fatal("empty identity planned timezone writes")
						}
					}
				} else {
					r := e.doc.Applied["codex"].Record
					if r.Headers["Originator"] != "codex_vscode" || r.Headers["User-Agent"] != strings.TrimSpace(draft.Headers["User-Agent"]) || r.Timezone != draft.Timezone || r.TurnMetadata["installation_id"] == "" {
						t.Fatal("complete client identity was not applied", r)
					}
				}
			})
		}
	}
}
