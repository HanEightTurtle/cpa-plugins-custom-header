package main

import (
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginabi"
)

func TestLifecycleRequiresCurrentHostSchema(t *testing.T) {
	for _, hostSchema := range []uint32{1, 5, 6, 10, 11, 12, 13, 14, 15, 16} {
		t.Run(fmt.Sprint(hostSchema), func(t *testing.T) {
			t.Cleanup(cliproxyPluginShutdown)
			configYAML := []byte(fmt.Sprintf("data_path: %q\n", filepath.Join(t.TempDir(), "records.json")))
			raw, err := json.Marshal(map[string]any{"schema_version": hostSchema, "config_yaml": configYAML})
			if err != nil {
				t.Fatal(err)
			}
			for _, method := range []string{pluginabi.MethodPluginRegister, pluginabi.MethodPluginReconfigure} {
				response, err := handleMethod(method, raw)
				if hostSchema < pluginSchemaVersion {
					if err == nil || currentEngine() != nil {
						t.Fatal("unsupported host must be rejected before starting the engine")
					}
					continue
				}
				if err != nil {
					t.Fatal(method, err)
				}
				var envelope struct {
					OK     bool `json:"ok"`
					Result struct {
						SchemaVersion uint32          `json:"schema_version"`
						Capabilities  map[string]bool `json:"capabilities"`
						Metadata      struct {
							Name             string `json:"Name"`
							Version          string `json:"Version"`
							Author           string `json:"Author"`
							GitHubRepository string `json:"GitHubRepository"`
						} `json:"metadata"`
					} `json:"result"`
				}
				if err := json.Unmarshal(response, &envelope); err != nil {
					t.Fatal(err)
				}
				if !envelope.OK || envelope.Result.SchemaVersion != pluginSchemaVersion {
					t.Fatalf("%s returned an unexpected contract: %s", method, response)
				}
				caps := envelope.Result.Capabilities
				metadata := envelope.Result.Metadata
				if strings.TrimSpace(metadata.Name) == "" || strings.TrimSpace(metadata.Version) == "" || strings.TrimSpace(metadata.Author) == "" || strings.TrimSpace(metadata.GitHubRepository) == "" {
					t.Fatalf("%s returned incomplete metadata: %+v", method, metadata)
				}
				if !caps["request_interceptor"] || !caps["request_lifecycle_plugin"] || !caps["management_api"] {
					t.Fatalf("%s lost required capabilities: %v", method, caps)
				}
				if caps["request_interceptor_omit_body_before"] || caps["request_interceptor_omit_body_after"] || caps["request_interceptor_patch_body_before"] || caps["request_interceptor_patch_body_after"] {
					t.Fatalf("%s must keep full-body request delivery: %v", method, caps)
				}
			}
		})
	}
}
