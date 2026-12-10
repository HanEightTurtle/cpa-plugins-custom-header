package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

var managementClient = &http.Client{
	Timeout:       5 * time.Second,
	Transport:     &http.Transport{Proxy: nil, MaxIdleConns: 4, MaxIdleConnsPerHost: 2, IdleConnTimeout: 30 * time.Second, ResponseHeaderTimeout: 4 * time.Second},
	CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
}

// Authentication exists only for this management call. Never retain credentials,
// forward cookies, follow redirects, or echo upstream bodies in error messages.
func (e *engine) managementRead(headers http.Header, path string, limit int64) ([]byte, http.Header, error) {
	return e.managementCall(headers, http.MethodGet, path, nil, "", limit)
}
func (e *engine) managementCall(headers http.Header, method, path string, body []byte, etag string, limit int64) ([]byte, http.Header, error) {
	authorization, key := singleHeader(headers, "Authorization"), singleHeader(headers, "X-Management-Key")
	if authorization == "" && key == "" {
		return nil, nil, errors.New("当前管理请求没有可复用的鉴权。")
	}
	e.mu.Lock()
	base := e.cfg.ManagementBaseURL
	e.mu.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, method, base+path, bytes.NewReader(body))
	if err != nil {
		return nil, nil, errors.New("本地管理地址不可用。")
	}
	if authorization != "" {
		req.Header.Set("Authorization", authorization)
	}
	if key != "" {
		req.Header.Set("X-Management-Key", key)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if etag != "" {
		req.Header.Set("If-Match", etag)
	}
	resp, err := managementClient.Do(req)
	if err != nil {
		return nil, nil, errors.New("无法连接 CPA 本地管理接口。")
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		if resp.StatusCode == http.StatusPreconditionFailed {
			return nil, nil, opError(409, "CPA 配置已被其他操作修改，请刷新后重试。")
		}
		return nil, nil, fmt.Errorf("CPA 管理接口返回 HTTP %d。", resp.StatusCode)
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil || int64(len(raw)) > limit {
		return nil, nil, errors.New("CPA 返回内容不完整或超过读取上限。")
	}
	return raw, resp.Header, nil
}

func nestedValue(root any, path ...string) any {
	for _, name := range path {
		m, ok := root.(map[string]any)
		if !ok {
			return nil
		}
		root = m[name]
	}
	return root
}
func object(value any) map[string]any { m, _ := value.(map[string]any); return m }
func textAt(root any, path ...string) string {
	s, _ := nestedValue(root, path...).(string)
	return strings.TrimSpace(s)
}
func boolAt(root any, path ...string) (bool, bool) {
	b, ok := nestedValue(root, path...).(bool)
	return b, ok
}
func mergeObjects(base, override map[string]any) map[string]any {
	out := make(map[string]any, len(base)+len(override))
	for k, v := range base {
		out[k] = v
	}
	for k, v := range override {
		out[k] = v
	}
	return out
}

// Configuration and credential documents stay request-local and never enter
// preview responses or persistent storage.
func selectedKey(doc map[string]any, family, index string) (map[string]any, bool) {
	if index == "" {
		return nil, false
	}
	groups, _ := nestedValue(doc, "api-keys", family).([]any)
	var found map[string]any
	for _, raw := range groups {
		group := object(raw)
		keys, _ := group["keys"].([]any)
		for _, rawKey := range keys {
			key := object(rawKey)
			if textAt(key, "auth_index") != index && textAt(key, "auth-index") != index {
				continue
			}
			if found != nil {
				return nil, false
			}
			found = mergeObjects(group, key)
			found["headers"] = mergeObjects(object(group["headers"]), object(key["headers"]))
		}
	}
	return found, found != nil
}

type headerValue struct {
	State  string `json:"state"` // value, absent, unknown
	Value  string `json:"value,omitempty"`
	Source string `json:"source,omitempty"`
	Reason string `json:"reason,omitempty"`
}

func value(s, source string) headerValue {
	return headerValue{State: "value", Value: s, Source: source}
}
func absent(reason string) headerValue  { return headerValue{State: "absent", Reason: reason} }
func unknown(reason string) headerValue { return headerValue{State: "unknown", Reason: reason} }
func inputValue(headers map[string]string, name string) headerValue {
	if s, ok := headers[name]; ok {
		return value(s, "采集记录")
	}
	return absent("记录中没有此字段")
}

type headerComparison struct {
	Name      string               `json:"name"`
	Record    headerValue          `json:"record"`
	Native    headerValue          `json:"native"`
	Final     headerValue          `json:"final"`
	Locations []locationComparison `json:"locations,omitempty"`
}
type locationComparison struct {
	Location string      `json:"location"`
	Input    headerValue `json:"input"`
	Final    headerValue `json:"final"`
}
type previewScenario struct {
	ReferenceScope string    `json:"reference_scope,omitempty"`
	KeyLabel       string    `json:"key_label,omitempty"`
	Kind           string    `json:"kind"`
	Provider       string    `json:"provider"`
	AuthIndex      string    `json:"auth_index,omitempty"`
	Model          string    `json:"model,omitempty"`
	Protocol       string    `json:"protocol"`
	StartedAt      time.Time `json:"started_at,omitempty"`
	Message        string    `json:"message"`
}
type previewDocument struct {
	RecordID            string              `json:"record_id"`
	Family              string              `json:"family"`
	CPAVersion          string              `json:"cpa_version"`
	RuleVersion         string              `json:"rule_version"`
	VersionWarning      string              `json:"version_warning,omitempty"`
	Scenario            previewScenario     `json:"scenario"`
	Rows                []headerComparison  `json:"rows"`
	Reference           requestReference    `json:"reference"`
	NativePlan          []nativePlanRow     `json:"native_plan"`
	RewriteRules        []string            `json:"rewrite_rules,omitempty"`
	LastRewrite         *rewriteObservation `json:"last_rewrite,omitempty"`
	DerivedFields       *derivedFields      `json:"derived_fields,omitempty"`
	LastPluginRewrite   *derivedFields      `json:"last_plugin_rewrite,omitempty"`
	EnvironmentTime     *timezonePreview    `json:"environment_time,omitempty"`
	LastTimezoneRewrite *environmentTime    `json:"last_timezone_rewrite,omitempty"`
}
type nativePlanRow struct {
	Name   string `json:"name"`
	Method string `json:"method"`
	Detail string `json:"detail"`
}

func (e *engine) preview(headers http.Header, r record, last requestContext, observed bool, valueSource ...string) previewDocument {
	referenceCh := make(chan requestReference, 1)
	go func() {
		defer func() {
			if recover() != nil {
				// Never leave the preview handler waiting on a panicked goroutine.
				referenceCh <- requestReference{}
			}
		}()
		referenceCh <- e.reference(headers, last, observed)
	}()
	out := previewDocument{RecordID: r.ID, Family: r.Family, RuleVersion: ruleVersion, Scenario: previewScenario{Kind: "baseline", Provider: r.Family, Protocol: "HTTP"}}
	if r.Family == "claude" {
		out.Scenario.Message = "公共基线：尚无已完成路由，按 Claude CLI 指纹路径、普通 HTTP、无凭证独立覆盖计算。"
	} else {
		out.Scenario.Message = "公共基线：尚无已完成路由，按 Codex OAuth 普通 HTTP、无凭证独立覆盖计算。"
	}
	if observed {
		out.Scenario = previewScenario{Kind: "latest", Provider: last.Provider, AuthIndex: last.AuthIndex, Model: last.Model, Protocol: "非流式请求", StartedAt: last.StartedAt, Message: "使用同一 key、同类客户端最近已完成请求的路由；计算的是应用当前记录后的值。"}
		out.Scenario.ReferenceScope, out.Scenario.KeyLabel = "caller", e.requestKeyLabel(last)
		if r.CallerID == "" && r.Family == "codex" {
			out.Scenario.ReferenceScope = "channel"
			out.Scenario.Message = "纯手动配置：使用 Codex 渠道中发起时间最新的已完成请求作为参考；计算当前编辑值的效果。"
		}
		if last.Stream {
			out.Scenario.Protocol = "流式请求"
		}
	}
	raw, responseHeaders, err := e.managementRead(headers, "/v8/management/config", 8<<20)
	var doc map[string]any
	if err == nil && (json.Unmarshal(raw, &doc) != nil || doc == nil) {
		err = errors.New("CPA 配置格式无法识别。")
	}
	if err == nil {
		out.CPAVersion = boundedText(responseHeaders.Get("X-CPA-VERSION"), 128)
		out.VersionWarning, err = checkCPAVersion(responseHeaders.Get("X-CPA-VERSION"))
	}
	scope := ruleScope{family: r.Family, cpaVersion: strings.TrimSpace(out.CPAVersion), doc: doc, last: last, observed: observed, entryKnown: !observed}
	if err == nil && observed && last.Provider == r.Family {
		scope.apiKey = configAPIKeyProvider(last.AuthID) == last.Provider
		if scope.apiKey {
			scope.entry, scope.entryKnown = selectedKey(doc, last.Provider, last.AuthIndex)
		} else if e.credential != nil && last.AuthIndex != "" {
			var credentialErr error
			scope.entry, credentialErr = e.credential(last.AuthIndex)
			scope.entryKnown = credentialErr == nil && scope.entry != nil
		}
		if ws, ok := boolAt(scope.entry, "websockets"); ok && ws {
			scope.websocket = true
			out.Scenario.Message += " 所选凭证允许上游 WebSocket；可能回退 HTTP。"
		}
		if last.Provider == "codex" && last.Model != "" {
			scope.modelHeaders, scope.modelError = e.modelHeaders(headers, last.Model)
		}
	}
	proposed := scope
	if err == nil {
		planned := nativeBundle{config: copyObject(doc)}
		e.mu.Lock()
		previous := cloneNative(e.doc.Applied[r.Family].Native)
		e.mu.Unlock()
		var planErr error
		if previous != nil {
			for i := len(previous.Changes) - 1; i >= 0; i-- {
				if planErr = applyChange(planned, previous.Changes[i], true, false); planErr != nil {
					break
				}
			}
		}
		if planErr == nil {
			_, planErr = planNative(planned, r)
		}
		if planErr == nil {
			proposed.doc = planned.config
			if scope.apiKey {
				proposed.entry, proposed.entryKnown = selectedKey(planned.config, r.Family, last.AuthIndex)
			}
		} else {
			err = planErr
		}
	}
	for _, name := range featureNames(r.Family, r.Headers) {
		row := headerComparison{Name: name, Record: inputValue(r.Headers, name), Native: builtinValue(r.Family, name)}
		switch {
		case err != nil:
			row.Final = unknown(err.Error())
		case observed && last.Provider == "":
			row.Final = unknown("最近请求未确定上游提供者。")
		case observed && last.Provider != r.Family:
			row.Final = unknown("该路由不会应用此渠道快照；请使用匹配渠道发起请求。")
		default:
			_, row.Final = proposed.resolve(name, r.Headers)
			if r.Family == "claude" && strings.HasPrefix(name, "X-Stainless-") && defaultFields[name] == "" && row.Record.State == "value" && !observed {
				row.Final = unknown("普通 Messages 可由插件补充；最终取决于原生客户端识别和凭证自定义头。")
			}
		}
		out.Rows = append(out.Rows, row)
	}
	for _, name := range sortedKeys(r.Headers) {
		method, detail := "插件 after", "在当前请求中尝试补充；凭证 headers 保持用户配置，后续仍可覆盖请求头。"
		if field := defaultFields[name]; field != "" {
			method = "CPA 原生配置"
			detail = "header-defaults." + field + "；凭证 headers 保持用户配置并按 CPA 优先级参与最终结果。"
			if r.Family == "claude" {
				detail += " 普通 Messages 可由 after 补充，原生客户端与辅助路径由 CPA 处理。"
			} else if name == "User-Agent" {
				detail += " API-key 路径由 after 补充。"
			}
		}
		if name == "X-Codex-Beta-Features" {
			detail += " beta-features 默认值仅作用于 WebSocket 握手。"
		}
		out.NativePlan = append(out.NativePlan, nativePlanRow{Name: name, Method: method, Detail: detail})
	}
	if r.Family == "codex" {
		if observed && last.Provider == "codex" {
			out.LastRewrite = last.Rewrite
		}
		out.RewriteRules = []string{"四个身份字段齐全并应用后，workspaces 与 sandbox 按快照 User-Agent 判断系统；当前预览使用编辑值，实际请求使用进入请求时的快照。四项清空后保存或停用，两项均保留原值。工作区路径使用当前项目名与所选凭证的邮箱用户名，不回放历史工作区。", "已有 sandbox 为 none 时保留；其他值按目标系统映射：Windows → windows_sandbox，Linux → seccomp，macOS → seatbelt。sandbox 不进入快照或去重键，缺省时不新增。", "局部修改当前请求 Header 及正文根对象 client_metadata；仅作用于 CPA 交给插件处理的请求。"}
	}
	out.Reference = <-referenceCh
	e.previewDerived(&out, r, last, observed, scope, err)
	e.previewTimezone(&out, r, last, observed, err)
	if len(valueSource) > 0 {
		for i := range out.Rows {
			if out.Rows[i].Record.State == "value" {
				out.Rows[i].Record.Source = valueSource[0]
			}
		}
	}
	return out
}
