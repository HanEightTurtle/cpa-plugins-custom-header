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

// credentialWebsocketTransport reports whether the selected credential may use
// the Codex upstream websocket transport, and whether CPA is configured to route
// ordinary HTTP requests onto it. v8.1.24 added the per-credential
// http-to-websockets option; credential metadata stores its canonical snake_case
// name, while configuration-backed keys keep the config spelling. CPA's
// NormalizeCredentialMetadata gives the canonical name precedence when both
// spellings exist, so the canonical name is checked first here too.
func credentialWebsocketTransport(entry map[string]any) (websocket, conversion bool) {
	websocket, _ = boolSetting(entry, "websockets")
	conversion, _ = boolSetting(entry, "http_to_websockets", "http-to-websockets")
	return websocket, conversion
}

// credentialKindStatus describes what the runtime lookup could establish about
// a file-backed credential's authentication kind.
type credentialKindStatus int

const (
	// credentialKindAnswered means the host classified this same provider. An
	// empty account type keeps the pre-v8.1.25 OAuth assumption.
	credentialKindAnswered credentialKindStatus = iota
	// credentialKindUnavailable means the lookup failed, so the kind is unknown.
	credentialKindUnavailable
	// credentialKindMismatch means the file now resolves to another provider;
	// its stored entry no longer describes this route at all.
	credentialKindMismatch
)

// credentialAccountType resolves the host's own classification of a file-backed
// credential. CPA v8.1.25 preserves an explicit auth_kind on credential files,
// and its Codex OAuth header defaults skip every API-key credential.
func (e *engine) credentialAccountType(index, provider string) (string, credentialKindStatus) {
	if index == "" || e.lookup == nil {
		return "", credentialKindUnavailable
	}
	resolved, accountType, err := e.lookup(index)
	if err != nil {
		return "", credentialKindUnavailable
	}
	if !strings.EqualFold(strings.TrimSpace(resolved), strings.TrimSpace(provider)) {
		return "", credentialKindMismatch
	}
	return strings.ToLower(strings.TrimSpace(accountType)), credentialKindAnswered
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
	NativeWarnings      []string            `json:"native_warnings,omitempty"`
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
		scope.configKey = configAPIKeyProvider(last.AuthID) == last.Provider
		scope.apiKey = scope.configKey
		if scope.configKey {
			scope.entry, scope.entryKnown = selectedKey(doc, last.Provider, last.AuthIndex)
		} else if e.credential != nil && last.AuthIndex != "" {
			var credentialErr error
			scope.entry, credentialErr = e.credential(last.AuthIndex)
			scope.entryKnown = credentialErr == nil && scope.entry != nil
			if scope.entryKnown {
				// A credential file may declare an explicit API-key auth_kind;
				// CPA then skips the OAuth header defaults it would otherwise apply.
				accountType, kind := e.credentialAccountType(last.AuthIndex, last.Provider)
				if kind == credentialKindMismatch {
					// The file now serves another provider, so its captured entry
					// and headers must not shape this route's prediction.
					scope.entry, scope.entryKnown = nil, false
					out.Scenario.Message += " 所选文件凭证已改为其他提供者，当前请求不能按该凭证预测；请以发送前日志为准。"
				} else if kind == credentialKindUnavailable {
					scope.kindUnknown = true
					out.Scenario.Message += " 未能确认所选文件凭证的 OAuth／API-key 类别，相关指纹默认值无法确定。"
				} else if accountType == "api_key" {
					scope.apiKey = true
					out.Scenario.Message += " 所选文件凭证按 API-key 分类，OAuth 渠道设置不参与预测。"
				}
			}
		}
		if r.Family == "codex" {
			if websocket, conversion := credentialWebsocketTransport(scope.entry); websocket || conversion {
				scope.websocket = true
				if conversion {
					out.Scenario.Message += " 所选凭证可能把普通 HTTP 请求转为上游 WebSocket 传输；仅在需要新建连接时生效，失败时可能回退 HTTP。"
				} else {
					out.Scenario.Message += " 所选凭证允许上游 WebSocket；可能回退 HTTP。"
				}
			}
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
			if planErr == nil && r.Family == "codex" {
				out.NativeWarnings = append(out.NativeWarnings, codexNativeHeaderDefaultWarnings(doc)...)
			}
		}
		if planErr == nil {
			proposed.doc = planned.config
			if scope.configKey {
				// Only configuration-backed keys have a planned config entry; a
				// file-backed credential keeps the document already read above.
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
		if r.Family == "codex" {
			detail = "不写入 CPA 的 oauth.providers.codex.header-defaults；由 after 在每个请求按快照提供。应用 Codex 快照时会删除该配置中已存在的非空 user-agent／beta-features，并写入 upstream.codex.disable-codex-cloaking（及已索引 API-key 的开关），阻止 CPA 内置伪装改写 UA／Originator。"
			if name == "User-Agent" {
				detail = "不写入 CPA 的 oauth.providers.codex.header-defaults；由 after 在每个请求按快照提供。应用 Codex 快照时会删除该配置中已存在的非空 user-agent 并写入 upstream.codex.disable-codex-cloaking（及已索引 API-key 的开关），阻止 CPA 内置伪装改写 UA。"
			} else if name == "X-Codex-Beta-Features" {
				detail = "不写入 CPA 的 oauth.providers.codex.header-defaults；由 after 在每个请求按快照提供。应用 Codex 快照时会删除该配置中已存在的非空 beta-features；凭证配置 http-to-websockets 时普通 HTTP 请求可能改经上游 WebSocket 传输。"
			}
		} else if field := defaultFields[name]; field != "" {
			method = "CPA 原生配置"
			detail = "header-defaults." + field + "；凭证 headers 保持用户配置并按 CPA 优先级参与最终结果。"
			if r.Family == "claude" {
				detail += " 普通 Messages 可由 after 补充，原生客户端与辅助路径由 CPA 处理。"
			} else if name == "User-Agent" {
				detail += " API-key 路径由 after 补充。"
			}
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
