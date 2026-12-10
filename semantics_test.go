package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

func TestPreviewProjectionEncodingDoesNotReapplyInboundLimits(t *testing.T) {
	workspaces := map[string]any{}
	for i := 0; i < 128; i++ {
		workspaces["/private/"+strings.Repeat("<", 440)+fmt.Sprint(i)] = map[string]any{}
	}
	var raw bytes.Buffer
	encoder := json.NewEncoder(&raw)
	encoder.SetEscapeHTML(false)
	if err := encoder.Encode(map[string]any{"installation_id": "incoming", "workspaces": workspaces}); err != nil {
		t.Fatal(err)
	}
	req := clientRequest("encoding", "sk-encoding", "codex", "0.160.0")
	req.Headers.Set(turnHeader, strings.TrimSpace(raw.String()))
	m, err := inspectMetadata(req.Headers, nil)
	if err != nil {
		t.Fatal("fixture exceeds actual request limits", err)
	}
	input := projectDerived(m)
	draft := codexDraft("codex_cli_rs/0.160.0 (Windows)")
	r := record{Family: "codex", Headers: draft.Headers, TurnMetadata: draft.TurnMetadata}
	for _, enabled := range []bool{false, true} {
		prediction := predictDerived(&input, "input", r.Headers["User-Agent"], "developer", "", enabled)
		if !prediction.Available {
			t.Fatalf("internal encoding hid a valid request: %s", prediction.Message)
		}
		row := installationComparison(r, &input, "input", r.Headers["User-Agent"], "developer", "", enabled)
		want := "incoming"
		if enabled {
			want = draft.TurnMetadata["installation_id"]
		}
		if row.Final.State != "value" || row.Final.Value != want {
			t.Fatal("internal encoding lost installation prediction", row.Final)
		}
	}
}

func TestBuiltinComparisonSurvivesConfigurationLifecycle(t *testing.T) {
	const cfg = `{"upstream":{"claude":{"header-defaults":{"user-agent":"configured-claude","runtime-version":"configured-runtime"}},"codex":{"disable-codex-cloaking":true}},"oauth":{"providers":{"codex":{"header-defaults":{"user-agent":"configured-codex"}}}},"api-keys":{"claude":[{"headers":{"User-Agent":"credential-claude"},"keys":[{"auth_index":"key"}]}],"codex":[{"headers":{"User-Agent":"credential-codex"},"keys":[{"auth_index":"key","disable-codex-cloaking":true}]}]}}`
	for _, family := range []string{"claude", "codex"} {
		t.Run(family, func(t *testing.T) {
			e, f, auth := nativeFixtureEngine(t, cfg)
			original := copyObject(f.doc)
			r := captureNative(t, e, family, "9.9.1")
			want := claudeDefaults["User-Agent"]
			if family == "codex" {
				want = codexDefaultUA
			}
			check := func(stage string) {
				t.Helper()
				last := routeFor(r, family, testConfigKeyID(family), "key")
				last.Model = ""
				for _, observed := range []bool{false, true} {
					p := e.preview(auth, r, last, observed)
					ua := rowFor(t, p, "User-Agent")
					prediction := r.Headers["User-Agent"]
					if observed {
						prediction = "credential-" + family
					}
					if ua.Native.Value != want || !strings.Contains(ua.Native.Source, ruleVersion) || ua.Final.Value != prediction {
						t.Fatalf("%s: baseline or prediction drifted: %+v", stage, ua)
					}
					if family == "claude" {
						for name, want := range map[string]string{"X-Stainless-Runtime-Version": "v26.12.1", "X-Stainless-Retry-Count": "0"} {
							if row := rowFor(t, p, name); row.Native.Value != want || !strings.Contains(row.Native.Source, ruleVersion) {
								t.Fatalf("%s: %s lost its built-in baseline: %+v", stage, name, row)
							}
						}
					}
				}
			}
			check("before apply")
			for _, version := range []string{"9.9.1", "9.9.2"} {
				r = captureNative(t, e, family, version)
				if _, err := e.nativeMutate(auth, "apply", r.ID, ""); err != nil {
					t.Fatal(err)
				}
				check("after apply " + version)
			}
			if _, err := e.nativeMutate(auth, "disable", "", family); err != nil {
				t.Fatal(err)
			}
			check("after disable")
			if !reflect.DeepEqual(f.doc, original) {
				t.Fatal("disable restored bundled defaults instead of the original configuration")
			}
			p := e.preview(nil, r, requestContext{}, false)
			if ua := rowFor(t, p, "User-Agent"); ua.Native.Value != want || ua.Final.State != "unknown" {
				t.Fatal("management failure hid a known built-in", ua)
			}
			last := routeFor(r, "other", "", "")
			p = e.preview(auth, r, last, true)
			if ua := rowFor(t, p, "User-Agent"); ua.Native.Value != want || ua.Final.State != "unknown" {
				t.Fatal("route mismatch changed the built-in", ua)
			}
		})
	}
}

func TestInstallationPredictionMatchesHookAtEveryLocation(t *testing.T) {
	for mask := 0; mask < 8; mask++ {
		for _, enabled := range []bool{false, true} {
			t.Run(fmt.Sprintf("locations-%03b/enabled-%v", mask, enabled), func(t *testing.T) {
				e, _, auth := nativeFixtureEngine(t, `{}`)
				e.credential = func(string) (map[string]any, error) { return map[string]any{}, nil }
				draft := codexDraft("codex_cli_rs/0.160.0 (Linux; x86_64)")
				saveConfiguration(t, e, auth, draft)
				r := cloneRecord(e.doc.Applied["codex"].Record)
				if !enabled {
					if _, err := e.nativeMutate(auth, "disable", "", "codex"); err != nil {
						t.Fatal(err)
					}
					r.Headers, r.TurnMetadata = map[string]string{}, nil
				}
				req := clientRequest("locations", "sk-locations", "codex", "0.160.0")
				incomingID := "incoming-installation"
				if mask == 7 {
					incomingID = "" // an empty string is still an existing member
				}
				header, turn, client := map[string]any{"sandbox": "none"}, map[string]any{}, map[string]any{}
				if mask&1 != 0 {
					header["installation_id"] = incomingID
				}
				if mask&2 != 0 {
					turn["installation_id"] = incomingID
				}
				if mask&4 != 0 {
					client["x-codex-installation-id"] = incomingID
				}
				hRaw, _ := json.Marshal(header)
				tRaw, _ := json.Marshal(turn)
				req.Headers.Set(turnHeader, string(hRaw))
				client["x-codex-turn-metadata"] = string(tRaw)
				req.Body, _ = json.Marshal(map[string]any{"client_metadata": client, "input": "PRIVATE_PROMPT_NOT_FOR_STORAGE"})
				if got := e.before(req); got.Terminate {
					t.Fatal(string(got.ResponseBody))
				}
				req.Metadata["selected_auth_index"], req.Metadata["selected_auth_id"] = "o", "codex-locations.json"
				out := e.after(req)
				if out.Terminate {
					t.Fatal(string(out.ResponseBody))
				}
				h, body := req.Headers.Clone(), req.Body
				for _, name := range out.ClearHeaders {
					h.Del(name)
				}
				for name, values := range out.Headers {
					h[name] = values
				}
				if len(out.Body) > 0 {
					body = out.Body
				}
				actual, err := inspectMetadata(h, body)
				if err != nil {
					t.Fatal(err)
				}
				projection := projectDerived(actual)
				actualIDs := []*string{projection.Header.InstallationID, projection.Body.InstallationID, projection.InstallationMirror}
				e.complete(pluginapi.RequestCompletion{RequestID: req.RequestID})
				last, found := e.previewContext(r)
				if !found {
					t.Fatal("missing completed reference request")
				}
				p := e.preview(auth, r, last, true)
				row := rowFor(t, p, turnHeader+".installation_id")
				if len(row.Locations) != 3 || row.Native.State != "absent" {
					t.Fatal("missing locations or invented built-in", row)
				}
				want := incomingID
				if enabled {
					want = "selected-installation"
				}
				for i, location := range row.Locations {
					if mask&(1<<i) == 0 {
						if actualIDs[i] != nil || location.Input.State != "absent" || location.Final.State != "absent" {
							t.Fatalf("invented member at %s: %+v", location.Location, location)
						}
					} else if actualIDs[i] == nil || *actualIDs[i] != want || location.Input.State != "value" || location.Input.Value != incomingID || location.Final.State != "value" || location.Final.Value != want {
						t.Fatalf("prediction disagrees with hook at %s: actual=%v predicted=%+v", location.Location, actualIDs[i], location)
					}
				}
				if mask == 0 && row.Final.State != "absent" || mask != 0 && row.Final.Value != want {
					t.Fatal("aggregate result is not based on known locations", row)
				}
				e.flush()
				raw, err := os.ReadFile(e.cfg.DataPath)
				if err != nil || strings.Contains(string(raw), "PRIVATE_PROMPT_NOT_FOR_STORAGE") || strings.Contains(string(raw), "installation_mirror") {
					t.Fatal("request body or location observation persisted", err)
				}
				e.derived = derivedCache{}
				row = rowFor(t, e.preview(auth, r, last, true), turnHeader+".installation_id")
				if row.Final.State != "unknown" || row.Locations[0].Input.State != "unknown" {
					t.Fatal("missing observations treated as missing members", row)
				}
			})
		}
	}
}

func TestEmptyClaudeSaveFailureKeepsConfigurationRecoverable(t *testing.T) {
	for _, failure := range []string{"persistence", "external-edit", "native-write"} {
		t.Run(failure, func(t *testing.T) {
			e, f, auth := nativeFixtureEngine(t, `{"upstream":{"claude":{"header-defaults":{"user-agent":"original-agent"}}}}`)
			draft := configurationDraft{Family: "claude", Headers: map[string]string{"User-Agent": "selected-agent"}}
			saveConfiguration(t, e, auth, draft)
			previous := cloneSnapshots(e.doc.Applied)
			switch failure {
			case "persistence":
				e.write = func(string, []byte) error { return errors.New("disk unavailable") }
			case "external-edit":
				object(nestedValue(f.doc, "upstream", "claude", "header-defaults"))["user-agent"] = "external-agent"
			case "native-write":
				f.rejectWrite = true
			}
			before := copyObject(f.doc)
			draft.Headers = map[string]string{}
			response := configurationRequest(t, e, auth, "apply", draft)
			if response.StatusCode < 400 || !sameStoredJSON(e.doc.Applied, previous) || !reflect.DeepEqual(f.doc, before) {
				t.Fatal("failed empty save discarded the snapshot or original backup")
			}
			e.write, f.rejectWrite = atomicWrite, false
			object(nestedValue(f.doc, "upstream", "claude", "header-defaults"))["user-agent"] = "selected-agent"
			saveConfiguration(t, e, auth, draft)
			if len(e.doc.Applied) != 0 || textAt(f.doc, "upstream", "claude", "header-defaults", "user-agent") != "original-agent" {
				t.Fatal("retry did not disable and restore the original configuration")
			}
		})
	}
}

func TestSnapshotUADrivesHookAndPreviewDespiteModelOverride(t *testing.T) {
	e := previewFixture(t, `{}`, ruleVersion)
	draft := codexDraft("codex_cli_rs/0.160.0 (Windows 11; x64)")
	s, err := prepareConfiguration(e.doc, draft)
	if err != nil {
		t.Fatal(err)
	}
	s.AppliedAt = time.Now().UTC()
	s.Native = &nativeState{}
	e.doc.Applied["codex"] = s
	e.credential = func(string) (map[string]any, error) { return map[string]any{"email": "alice@example.com"}, nil }
	req := clientRequest("snapshot-ua", "sk-snapshot-ua", "codex", "0.160.0 (Mac OS X)")
	req.Headers.Set(turnHeader, `{"sandbox":"seccomp","workspaces":{"/private/demo":{}}}`)
	if e.before(req).Terminate {
		t.Fatal("request capture failed")
	}
	req.Model = "override-model"
	req.Metadata["selected_auth_index"], req.Metadata["selected_auth_id"] = "o", "codex-alice@example.com.json"
	out := e.after(req)
	if out.Terminate || !strings.Contains(out.Headers.Get(turnHeader), "windows_sandbox") || !strings.Contains(out.Headers.Get(turnHeader), `C:\\Users\\alice\\Documents\\demo`) {
		t.Fatalf("hook used legacy cached/incoming UA: %+v", out)
	}
	e.complete(pluginapi.RequestCompletion{RequestID: req.RequestID})
	last, ok := e.previewContext(s.Record)
	if !ok {
		t.Fatal("reference missing")
	}
	p := e.preview(previewHeaders(), s.Record, last, true)
	ua := rowFor(t, p, "User-Agent")
	if ua.Native.Value != codexDefaultUA || ua.Final.Value != "model-ua" || p.DerivedFields.UserAgent.Value != draft.Headers["User-Agent"] || p.DerivedFields.Platform != "windows" || p.LastPluginRewrite.Platform != "windows" {
		t.Fatal("UA stages were conflated", ua, p.DerivedFields, p.LastPluginRewrite)
	}
	if !strings.Contains(p.DerivedFields.Message, "快照不同") {
		t.Fatal("model override was not explained")
	}
}
