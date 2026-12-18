package main

/*
#include <stdint.h>
#include <stdlib.h>
typedef struct { void* ptr; size_t len; } cliproxy_buffer;
typedef int (*cliproxy_host_call_fn)(void*, const char*, const uint8_t*, size_t, cliproxy_buffer*);
typedef void (*cliproxy_host_free_fn)(void*, size_t);
typedef struct {
    uint32_t abi_version;
    void* host_ctx;
    cliproxy_host_call_fn call;
    cliproxy_host_free_fn free_buffer;
} cliproxy_host_api;
typedef int (*cliproxy_plugin_call_fn)(char*, uint8_t*, size_t, cliproxy_buffer*);
typedef void (*cliproxy_plugin_free_fn)(void*, size_t);
typedef void (*cliproxy_plugin_shutdown_fn)(void);
typedef struct {
    uint32_t abi_version;
    cliproxy_plugin_call_fn call;
    cliproxy_plugin_free_fn free_buffer;
    cliproxy_plugin_shutdown_fn shutdown;
} cliproxy_plugin_api;
extern int cliproxyPluginCall(char*, uint8_t*, size_t, cliproxy_buffer*);
extern void cliproxyPluginFree(void*, size_t);
extern void cliproxyPluginShutdown(void);
static int call_host(cliproxy_host_api* host, const char* method, const uint8_t* req, size_t len, cliproxy_buffer* out) {
    if (!host || !host->call || !host->free_buffer) return 1;
    return host->call(host->host_ctx, method, req, len, out);
}
static void free_host(cliproxy_host_api* host, cliproxy_buffer* out) {
    if (host && host->free_buffer && out->ptr) host->free_buffer(out->ptr, out->len);
}
*/
import "C"

import (
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"unsafe"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginabi"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
	"gopkg.in/yaml.v3"
)

const pluginID = "custom-header"
const pluginVersion = "1.4.4"

// The minimum supported host remains CPA v8.1.20, whose plugin schema is 12.
// CPA v8.1.31 uses schema 16 and remains backward compatible with schema 12;
// the optional body-omission, session-binding-advisor/outcome and restore
// capabilities do not change this plugin's contract. The host's optional ABI 2
// entry is not exported, so the plugin keeps using ABI 1. Keep this independent of
// pluginabi.SchemaVersion: an SDK bump must not silently raise the minimum host
// contract.
const pluginSchemaVersion uint32 = 12

// Default release repository shown in the CPA plugin metadata. Forks can
// override it at build time with -ldflags '-X main.pluginRepository=…'
// (or make PLUGIN_REPOSITORY=…).
var pluginRepository = "https://github.com/HanEightTurtle/cpa-plugins-custom-header"

var runtimeState struct {
	sync.RWMutex
	engine *engine
	host   C.cliproxy_host_api
}

// initMu serializes registration and shutdown without blocking request hooks
// on data-file I/O during engine creation or reconfiguration.
var initMu sync.Mutex

func main() {}

//export cliproxy_plugin_init
func cliproxy_plugin_init(host *C.cliproxy_host_api, plugin *C.cliproxy_plugin_api) C.int {
	if host == nil || plugin == nil || host.abi_version != C.uint32_t(pluginabi.ABIVersion) {
		return 1
	}
	initMu.Lock()
	runtimeState.Lock()
	runtimeState.host = *host
	runtimeState.Unlock()
	initMu.Unlock()
	plugin.abi_version = C.uint32_t(pluginabi.ABIVersion)
	plugin.call = C.cliproxy_plugin_call_fn(C.cliproxyPluginCall)
	plugin.free_buffer = C.cliproxy_plugin_free_fn(C.cliproxyPluginFree)
	plugin.shutdown = C.cliproxy_plugin_shutdown_fn(C.cliproxyPluginShutdown)
	return 0
}

//export cliproxyPluginCall
func cliproxyPluginCall(method *C.char, request *C.uint8_t, size C.size_t, response *C.cliproxy_buffer) (rc C.int) {
	if response == nil {
		return 1
	}
	response.ptr, response.len = nil, 0
	defer func() {
		if recover() != nil {
			writeResponse(response, errorEnvelope("internal_error", "plugin call failed"))
			rc = 1
		}
	}()
	if method == nil || uint64(size) > 64<<20 {
		writeResponse(response, errorEnvelope("invalid_request", "invalid plugin request"))
		return 1
	}
	var raw []byte
	if size > 0 {
		if request == nil {
			return 1
		}
		raw = C.GoBytes(unsafe.Pointer(request), C.int(size))
	}
	result, err := handleMethod(C.GoString(method), raw)
	if err != nil {
		writeResponse(response, errorEnvelope("plugin_error", err.Error()))
		return 1
	}
	writeResponse(response, result)
	return 0
}

//export cliproxyPluginFree
func cliproxyPluginFree(ptr unsafe.Pointer, _ C.size_t) {
	if ptr != nil {
		C.free(ptr)
	}
}

//export cliproxyPluginShutdown
func cliproxyPluginShutdown() {
	initMu.Lock()
	defer initMu.Unlock()
	runtimeState.Lock()
	e := runtimeState.engine
	runtimeState.engine = nil
	runtimeState.Unlock()
	if e != nil {
		e.close()
	}
}

func writeResponse(out *C.cliproxy_buffer, raw []byte) {
	if out == nil || len(raw) == 0 {
		return
	}
	out.ptr, out.len = C.CBytes(raw), C.size_t(len(raw))
}

func callHost(method string, value, result any) error {
	raw, err := json.Marshal(value)
	if err != nil {
		return err
	}
	runtimeState.RLock()
	host := runtimeState.host
	runtimeState.RUnlock()
	name := C.CString(method)
	data := C.CBytes(raw)
	defer C.free(unsafe.Pointer(name))
	defer C.free(data)
	var out C.cliproxy_buffer
	rc := C.call_host(&host, name, (*C.uint8_t)(data), C.size_t(len(raw)), &out)
	defer C.free_host(&host, &out)
	if rc != 0 || out.ptr == nil || uint64(out.len) > 8<<20 {
		return errors.New("host callback unavailable")
	}
	var envelope pluginabi.Envelope
	if json.Unmarshal(C.GoBytes(out.ptr, C.int(out.len)), &envelope) != nil || !envelope.OK {
		return errors.New("host callback failed")
	}
	return json.Unmarshal(envelope.Result, result)
}

// hostProvider returns the provider and the host's effective account type. The
// account type is CPA's own classification, including an explicit auth_kind on
// a file-backed credential, so the plugin does not have to read credential files
// to decide whether the Codex header defaults apply.
func hostProvider(index string) (string, string, error) {
	var response pluginapi.HostAuthGetRuntimeResponse
	if err := callHost(pluginabi.MethodHostAuthGetRuntime, pluginapi.HostAuthGetRequest{AuthIndex: index}, &response); err != nil {
		return "", "", err
	}
	return response.Auth.Provider, response.Auth.AccountType, nil
}

func hostCredential(index string) (map[string]any, error) {
	response, err := hostReadCredential(index)
	if err != nil {
		return nil, err
	}
	var doc map[string]any
	if json.Unmarshal(response.JSON, &doc) != nil || doc == nil {
		return nil, errors.New("invalid credential document")
	}
	return doc, nil
}
func hostReadCredential(index string) (pluginapi.HostAuthGetResponse, error) {
	var response pluginapi.HostAuthGetResponse
	err := callHost(pluginabi.MethodHostAuthGet, pluginapi.HostAuthGetRequest{AuthIndex: index}, &response)
	return response, err
}

func handleMethod(method string, raw []byte) ([]byte, error) {
	if method == pluginabi.MethodPluginRegister || method == pluginabi.MethodPluginReconfigure {
		var req struct {
			ConfigYAML    []byte `json:"config_yaml"`
			SchemaVersion uint32 `json:"schema_version"`
		}
		if err := json.Unmarshal(raw, &req); err != nil {
			return nil, errors.New("invalid lifecycle request")
		}
		if req.SchemaVersion < pluginSchemaVersion {
			return nil, fmt.Errorf("custom-header requires CPA v%s / schema %d or newer", minimumCPAVersion, pluginSchemaVersion)
		}
		cfg := defaultConfig()
		if err := yaml.Unmarshal(req.ConfigYAML, &cfg); err != nil {
			return nil, errors.New("invalid custom-header configuration")
		}
		if err := cfg.validate(); err != nil {
			return nil, err
		}
		initMu.Lock()
		defer initMu.Unlock()
		if e := currentEngine(); e == nil {
			e = newEngine(cfg, hostProvider)
			e.credential = hostCredential
			e.start()
			runtimeState.Lock()
			runtimeState.engine = e
			runtimeState.Unlock()
		} else if err := e.reconfigure(cfg); err != nil {
			return nil, err
		}
		return okEnvelope(registration())
	}
	if method == pluginabi.MethodPluginShutdown {
		cliproxyPluginShutdown()
		return okEnvelope(struct{}{})
	}
	if method == pluginabi.MethodPluginQuiesce {
		if e := currentEngine(); e != nil {
			e.flush()
		}
		return okEnvelope(struct{}{})
	}
	if method == pluginabi.MethodManagementRegister {
		return okEnvelope(managementRegistration())
	}
	e := currentEngine()
	if e == nil {
		return nil, errors.New("plugin is not configured")
	}
	switch method {
	case pluginabi.MethodRequestInterceptBefore, pluginabi.MethodRequestInterceptAfter:
		var req pluginapi.RequestInterceptRequest
		if json.Unmarshal(raw, &req) != nil {
			return okEnvelope(rejectRequest(opError(400, "拦截请求格式不正确。")))
		}
		if method == pluginabi.MethodRequestInterceptBefore {
			return okEnvelope(e.before(req))
		}
		return okEnvelope(e.after(req))
	case pluginabi.MethodRequestComplete:
		var req pluginapi.RequestCompletion
		if json.Unmarshal(raw, &req) == nil {
			e.complete(req)
		}
		return okEnvelope(struct{}{})
	case pluginabi.MethodManagementHandle:
		var req pluginapi.ManagementRequest
		if json.Unmarshal(raw, &req) != nil {
			return nil, errors.New("invalid management request")
		}
		return okEnvelope(e.management(req))
	default:
		return nil, fmt.Errorf("unsupported method %q", method)
	}
}

func currentEngine() *engine {
	runtimeState.RLock()
	defer runtimeState.RUnlock()
	return runtimeState.engine
}

func registration() any {
	defaults := defaultConfig()
	return struct {
		SchemaVersion uint32             `json:"schema_version"`
		Metadata      pluginapi.Metadata `json:"metadata"`
		Capabilities  map[string]bool    `json:"capabilities"`
	}{pluginSchemaVersion, pluginapi.Metadata{
		Name: pluginID, Version: pluginVersion, Author: "custom", GitHubRepository: pluginRepository,
		ConfigFields: []pluginapi.ConfigField{
			{Name: "data_path", Type: pluginapi.ConfigFieldTypeString, Default: defaults.DataPath, Description: "JSON storage path inside the CPA container."},
			{Name: "management_base_url", Type: pluginapi.ConfigFieldTypeString, Default: defaults.ManagementBaseURL, Description: "Local CPA origin for native fingerprint settings, previews, and request logs, using the current management request credentials."},
		},
	}, map[string]bool{"request_interceptor": true, "request_lifecycle_plugin": true, "management_api": true}}
}

func okEnvelope(value any) ([]byte, error) {
	raw, err := json.Marshal(value)
	if err != nil {
		return nil, err
	}
	return json.Marshal(pluginabi.Envelope{OK: true, Result: raw})
}
func errorEnvelope(code, message string) []byte {
	raw, _ := json.Marshal(pluginabi.Envelope{OK: false, Error: &pluginabi.Error{Code: code, Message: message}})
	return raw
}
