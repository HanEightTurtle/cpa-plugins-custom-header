package main

import (
	"bytes"
	"embed"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"sort"
	"strings"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

//go:embed web/*
var webFiles embed.FS

const managementBase = "/v0/management/" + pluginID
const resourceBase = "/v0/resource/plugins/" + pluginID

type managementRoute struct {
	Method      string
	Path        string
	Menu        string `json:",omitempty"`
	Description string
}
type resourceRoute struct {
	Path        string
	Menu        string `json:",omitempty"`
	Description string
}

func managementRegistration() any {
	routes := []managementRoute{}
	for _, name := range []string{"records", "status", "preview"} {
		routes = append(routes, managementRoute{Method: "GET", Path: "/" + pluginID + "/" + name, Description: "Read custom header " + name})
	}
	for _, name := range []string{"apply", "preview", "delete", "disable", "gatekeeper", "recover"} {
		routes = append(routes, managementRoute{Method: "POST", Path: "/" + pluginID + "/" + name, Description: "Manage custom header " + name})
	}
	return struct {
		Routes    []managementRoute `json:"routes"`
		Resources []resourceRoute   `json:"resources"`
	}{
		Routes: routes, Resources: []resourceRoute{
			{Path: "/settings", Menu: "Custom Header", Description: "查看历史快照并编辑 Claude、Codex 应用配置"},
			{Path: "/app.js", Description: "Custom Header interface"},
			{Path: "/bridge.js", Description: "Authenticated management bridge"},
			{Path: "/style.css", Description: "Custom Header styles"},
		},
	}
}

type statusDocument struct {
	EditableFields   map[string]fieldPolicy `json:"editable_fields"`
	Applied          map[string]snapshot    `json:"applied"`
	Classes          []classObservation     `json:"classes,omitempty"`
	Stats            counters               `json:"stats"`
	PendingRequests  int                    `json:"pending_requests"`
	RecordCount      int                    `json:"record_count"`
	DataPath         string                 `json:"data_path"`
	Unsaved          bool                   `json:"unsaved"`
	LastError        string                 `json:"last_error,omitempty"`
	LookupError      string                 `json:"lookup_error,omitempty"`
	DataVersion      int                    `json:"data_version"`
	Gatekeeper       gatekeeper             `json:"gatekeeper"`
	RecoveryRequired bool                   `json:"recovery_required"`
}

func (e *engine) management(req pluginapi.ManagementRequest) pluginapi.ManagementResponse {
	path := strings.TrimSuffix(strings.SplitN(req.Path, "?", 2)[0], "/")
	method := strings.ToUpper(req.Method)
	if strings.HasPrefix(path, resourceBase+"/") || path == "/settings" || path == "/app.js" || path == "/bridge.js" || path == "/style.css" {
		if method != "GET" && method != "HEAD" {
			return apiError(405, "method_not_allowed", "不支持此方法。")
		}
		return staticResponse(strings.TrimPrefix(path, resourceBase), method == "HEAD")
	}
	path = strings.TrimPrefix(path, managementBase+"/")
	path = strings.TrimPrefix(path, "/"+pluginID+"/")
	switch path {
	case "records":
		if method != "GET" {
			return apiError(405, "method_not_allowed", "请使用 GET。")
		}
		e.mu.Lock()
		records := make([]record, 0, len(e.doc.Records))
		for _, r := range e.doc.Records {
			records = append(records, cloneRecord(r))
		}
		e.mu.Unlock()
		sort.Slice(records, func(i, j int) bool { return newestFirst(records[i], records[j]) })
		return jsonResponse(200, map[string]any{"records": records, "limit": maxRecords, "per_key_limit": snapshotsPerKey})
	case "status":
		if method != "GET" {
			return apiError(405, "method_not_allowed", "请使用 GET。")
		}
		e.mu.Lock()
		status := statusDocument{Applied: cloneSnapshots(e.doc.Applied), Stats: e.stats, PendingRequests: len(e.pending), RecordCount: len(e.doc.Records), DataPath: e.cfg.DataPath, Unsaved: e.saved != e.generation, LastError: e.lastError, LookupError: e.lookupError, DataVersion: e.doc.Version}
		status.Classes = sortedClassObservations(e.doc.Classes)
		status.Gatekeeper = e.doc.Gatekeeper
		status.RecoveryRequired = len(e.doc.Recovery) > 0
		status.EditableFields = map[string]fieldPolicy{}
		for _, family := range []string{"claude", "codex"} {
			status.EditableFields[family] = fieldPolicy{Headers: featureNames(family), TurnMetadata: allowedFields[family].TurnMetadata, Timezone: allowedFields[family].Timezone}
		}
		e.mu.Unlock()
		return jsonResponse(200, status)
	case "preview":
		if method == "POST" {
			var draft configurationDraft
			if err := decodeConfigurationRequest(req.Body, &draft); err != nil {
				return managementError(err)
			}
			e.mu.Lock()
			selected, err := prepareConfiguration(e.doc, draft)
			last, observed := e.previewContext(selected.Record)
			e.mu.Unlock()
			if err != nil {
				return managementError(err)
			}
			return jsonResponse(200, e.preview(req.Headers, selected.Record, last, observed, "编辑值"))
		}
		if method != "GET" {
			return apiError(405, "method_not_allowed", "请使用 GET 或 POST。")
		}
		id, family := req.Query.Get("record_id"), req.Query.Get("applied_family")
		if (id == "") == (family == "") || (id != "" && !validID(id)) || (family != "" && !validFamily(family)) {
			return apiError(400, "invalid_request", "请选择一条记录或一个已启用渠道。")
		}
		e.mu.Lock()
		r, exists := e.doc.Records[id]
		if family != "" {
			var s snapshot
			s, exists = e.doc.Applied[family]
			r = s.Record
		}
		r = cloneRecord(r)
		last, observed := e.previewContext(r)
		e.mu.Unlock()
		if !exists {
			return apiError(404, "not_found", "记录或启用快照不存在，请刷新。")
		}
		if _, err := configurationEnabled(r); err != nil {
			return managementError(err)
		}
		source := "采集记录"
		if family != "" {
			source = "应用配置"
		}
		return jsonResponse(200, e.preview(req.Headers, r, last, observed, source))
	case "gatekeeper":
		if method != "POST" {
			return apiError(405, "method_not_allowed", "请使用 POST。")
		}
		if len(req.Body) > 4096 {
			return apiError(413, "body_too_large", "请求过大。")
		}
		var g gatekeeper
		if _, err := parseObject(req.Body); err != nil {
			return apiError(400, "invalid_request", "版本准入必须是没有重复成员的 JSON 对象。")
		}
		decoder := json.NewDecoder(bytes.NewReader(req.Body))
		decoder.DisallowUnknownFields()
		if decoder.Decode(&g) != nil || decoder.Decode(new(any)) != io.EOF {
			return apiError(400, "invalid_request", "版本准入格式不正确。")
		}
		if err := e.saveGatekeeper(g); err != nil {
			return managementError(err)
		}
		return jsonResponse(200, map[string]any{"ok": true, "gatekeeper": g})
	case "recover":
		if method != "POST" {
			return apiError(405, "method_not_allowed", "请使用 POST。")
		}
		if len(req.Body) > 4096 {
			return apiError(413, "body_too_large", "请求过大。")
		}
		warning, err := e.nativeMutate(req.Headers, "recover", "", "")
		if err != nil {
			return managementError(err)
		}
		return jsonResponse(200, mutationResult{OK: true, VersionWarning: warning})
	case "apply":
		if method != "POST" {
			return apiError(405, "method_not_allowed", "请使用 POST。")
		}
		var payload struct {
			RecordID string `json:"record_id,omitempty"`
			configurationDraft
		}
		if err := decodeConfigurationRequest(req.Body, &payload); err != nil {
			return managementError(err)
		}
		var draft *configurationDraft
		if payload.RecordID != "" {
			// Keep the record_id form unambiguous.
			object, _ := parseObject(req.Body)
			if len(object.members) != 1 {
				return apiError(400, "invalid_request", "record_id 不能与编辑值同时提交。")
			}
		} else {
			draft = &payload.configurationDraft
			if _, _, err := normalizeConfiguration(draft.Family, draft.Headers, draft.TurnMetadata); err != nil {
				return managementError(err)
			}
		}
		warning, err := e.nativeMutateConfiguration(req.Headers, "apply", payload.RecordID, "", draft)
		if err != nil {
			return managementError(err)
		}
		return jsonResponse(200, mutationResult{OK: true, VersionWarning: warning})
	case "delete", "disable":
		if method != "POST" {
			return apiError(405, "method_not_allowed", "请使用 POST。")
		}
		limit := 4096
		if path == "delete" {
			limit = 256 << 10
		}
		if len(req.Body) > limit {
			return apiError(413, "body_too_large", "请求过大。")
		}
		var payload struct {
			RecordID  string   `json:"record_id"`
			RecordIDs []string `json:"record_ids"`
			Family    string   `json:"family"`
		}
		decoder := json.NewDecoder(bytes.NewReader(req.Body))
		decoder.DisallowUnknownFields()
		if decoder.Decode(&payload) != nil {
			return apiError(400, "invalid_request", "请求格式不正确。")
		}
		if decoder.Decode(new(any)) != io.EOF {
			return apiError(400, "invalid_request", "只允许一个 JSON 对象。")
		}
		ids := payload.RecordIDs
		valid := false
		switch path {
		case "delete":
			valid = len(ids) > 0 && payload.RecordID == "" && payload.Family == ""
		case "disable":
			valid = payload.Family != "" && payload.RecordID == "" && payload.RecordIDs == nil
		}
		if !valid {
			return apiError(400, "invalid_request", "操作参数不正确。")
		}
		var err error
		var warning string
		if path == "delete" {
			err = e.mutate(path, ids, payload.Family)
		} else {
			warning, err = e.nativeMutate(req.Headers, path, payload.RecordID, payload.Family)
		}
		if err != nil {
			return managementError(err)
		}
		return jsonResponse(200, mutationResult{OK: true, VersionWarning: warning})
	default:
		return apiError(404, "not_found", "接口不存在。")
	}
}

type mutationResult struct {
	OK             bool   `json:"ok"`
	VersionWarning string `json:"version_warning,omitempty"`
}

func managementError(err error) pluginapi.ManagementResponse {
	var op *operationError
	if errors.As(err, &op) {
		return apiError(op.Status, "operation_failed", op.Message)
	}
	return apiError(502, "operation_failed", err.Error())
}
func (e *engine) saveGatekeeper(g gatekeeper) error {
	if err := g.validate(); err != nil {
		return err
	}
	e.persistMu.Lock()
	defer e.persistMu.Unlock()
	e.mu.Lock()
	if e.loadBlocked || e.closed {
		e.mu.Unlock()
		return opError(503, "插件数据不可用。")
	}
	doc, path := cloneDocument(e.doc), e.cfg.DataPath
	e.mu.Unlock()
	doc.Gatekeeper = g
	if err := saveDocument(path, doc, e.write); err != nil {
		return opError(500, "版本准入保存失败。")
	}
	e.mu.Lock()
	e.doc.Gatekeeper = g
	e.generation++
	e.mu.Unlock()
	return nil
}

func staticResponse(path string, head bool) pluginapi.ManagementResponse {
	name, mime := "", ""
	switch path {
	case "/settings":
		name, mime = "index.html", "text/html; charset=utf-8"
	case "/app.js", "/bridge.js":
		name, mime = strings.TrimPrefix(path, "/"), "text/javascript; charset=utf-8"
	case "/style.css":
		name, mime = "style.css", "text/css; charset=utf-8"
	default:
		return apiError(404, "not_found", "资源不存在。")
	}
	raw, err := webFiles.ReadFile("web/" + name)
	if err != nil {
		return apiError(500, "resource_failed", "资源无法载入。")
	}
	if head {
		raw = nil
	}
	return pluginapi.ManagementResponse{StatusCode: 200, Headers: http.Header{
		"Content-Type": {mime}, "Cache-Control": {"no-store"}, "X-Content-Type-Options": {"nosniff"},
		"X-Frame-Options":         {"SAMEORIGIN"},
		"Content-Security-Policy": {"default-src 'none'; style-src 'self'; script-src 'self'; connect-src 'self'; base-uri 'none'; form-action 'none'; frame-ancestors 'self'"},
	}, Body: raw}
}
func jsonResponse(status int, value any) pluginapi.ManagementResponse {
	raw, err := json.Marshal(value)
	if err != nil {
		status = 500
		raw = []byte(`{"error":{"code":"encode_failed","message":"响应编码失败。"}}`)
	}
	return pluginapi.ManagementResponse{StatusCode: status, Headers: http.Header{"Content-Type": {"application/json; charset=utf-8"}, "Cache-Control": {"no-store"}, "X-Content-Type-Options": {"nosniff"}}, Body: raw}
}
func apiError(status int, code, message string) pluginapi.ManagementResponse {
	return jsonResponse(status, map[string]any{"error": map[string]string{"code": code, "message": message}})
}
