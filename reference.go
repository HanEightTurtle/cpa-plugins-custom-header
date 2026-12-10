package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

type requestReference struct {
	Available       bool              `json:"available"`
	Message         string            `json:"message"`
	VersionWarning  string            `json:"version_warning,omitempty"`
	Source          string            `json:"source"`
	RequestID       string            `json:"request_id,omitempty"`
	RecordID        string            `json:"record_id,omitempty"`
	AppliedRecordID string            `json:"applied_record_id,omitempty"`
	Provider        string            `json:"provider,omitempty"`
	Model           string            `json:"model,omitempty"`
	SentAt          time.Time         `json:"sent_at,omitempty"`
	Attempt         int               `json:"attempt,omitempty"`
	Headers         map[string]string `json:"headers,omitempty"`
	TurnMetadata    map[string]string `json:"turn_metadata,omitempty"`
	DerivedFields   *derivedFields    `json:"derived_fields,omitempty"`
	InboundDerived  *derivedInput     `json:"-"`
	EnvironmentTime *environmentTime  `json:"environment_time,omitempty"`
	InboundTime     *environmentTime  `json:"-"`
	KeyLabel        string            `json:"key_label,omitempty"`
}

func (e *engine) reference(auth http.Header, last requestContext, observed bool) requestReference {
	result := requestReference{Source: "CPA 请求日志", Message: "暂无已完成请求。"}
	if !observed {
		return result
	}
	result.RequestID = last.RequestID
	result.RecordID = last.RecordID
	result.AppliedRecordID = last.AppliedRecordID
	result.Provider = last.Provider
	result.Model = last.Model
	result.KeyLabel = e.requestKeyLabel(last)
	if last.TraceID == "" || last.Attempts == 0 || last.AuthID == "" || !validFamily(last.Provider) {
		result.Message = "最近请求没有可关联的日志 ID 或上游尝试。"
		return result
	}
	raw, _, err := e.managementRead(auth, "/v8/management/observability/logs/requests/"+url.PathEscape(last.TraceID), 32<<20)
	if err != nil {
		result.Message = "最近请求暂无发送前日志参考：" + err.Error()
		if strings.Contains(err.Error(), "HTTP 404") {
			result.Message += " 日志可能未开启、已清理或尚未落盘。"
		}
		return result
	}
	parsed, err := parseReference(raw, last)
	if err != nil {
		result.Message = err.Error()
		return result
	}
	parsed.RequestID = result.RequestID
	parsed.RecordID = result.RecordID
	parsed.AppliedRecordID = result.AppliedRecordID
	parsed.Provider = result.Provider
	parsed.Model = result.Model
	parsed.KeyLabel = result.KeyLabel
	return parsed
}

// The CPA log is a text envelope containing JSON bodies. Consume bodies as JSON
// rather than searching them for section markers; user text must never become a
// forged request/header section. Unsupported/truncated envelopes fail closed.
func splitLogBody(raw []byte) ([]byte, []byte, error) {
	raw = bytes.TrimLeft(raw, "\r\n \t")
	if bytes.HasPrefix(raw, []byte("<empty>")) {
		return nil, bytes.TrimLeft(raw[len("<empty>"):], "\r\n"), nil
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	var body json.RawMessage
	if err := dec.Decode(&body); err != nil {
		return nil, nil, errors.New("请求日志正文格式不支持或尚未完整写入。")
	}
	return body, bytes.TrimLeft(raw[dec.InputOffset():], "\r\n"), nil
}

// Extract only this metadata header; other logged headers (including auth) are
// never copied into the memory projection or management response.
func logMetadata(raw, body []byte, limit int) (metadataInput, error) {
	h := http.Header{}
	for _, line := range strings.Split(string(raw), "\n") {
		k, v, ok := strings.Cut(line, ":")
		if ok && strings.EqualFold(k, turnHeader) {
			h.Add(turnHeader, strings.TrimSpace(v))
		}
	}
	return inspectMetadataSize(h, body, limit)
}

func logFeatures(raw, body []byte, family, format string, limit int) (map[string]string, *derivedInput, *environmentTime, error) {
	if family != "codex" {
		return nil, nil, nil, nil
	}
	m, err := logMetadata(raw, body, limit)
	if err != nil {
		return nil, nil, nil, errors.New("日志元数据无法可靠解析。")
	}
	derived := projectDerived(m)
	timing := inspectTimezone(m.bodyRoot, format)
	return m.projection, &derived, &timing.summary, nil
}
func parseLogHeaders(raw []byte, family string, allowed func(string, string) bool) (map[string]string, error) {
	headers := http.Header{}
	for _, line := range strings.Split(string(raw), "\n") {
		if line == "<none>" || line == "" {
			continue
		}
		key, v, ok := strings.Cut(line, ":")
		if !ok {
			return nil, errors.New("请求日志头格式不完整。")
		}
		if allowed(family, key) {
			headers.Add(key, strings.TrimSpace(v))
		}
	}
	if len(headers) == 0 {
		return map[string]string{}, nil
	}
	h, err := filterHeaderValuesWith(family, headers, allowed)
	if err != nil {
		return nil, errors.New("请求日志包含重复或非法特征头。")
	}
	return h, nil
}
func parseReference(raw []byte, last requestContext) (requestReference, error) {
	fail := func(message string) (requestReference, error) { return requestReference{}, errors.New(message) }
	if !bytes.HasPrefix(raw, []byte("=== REQUEST INFO ===\n")) {
		return fail("请求日志格式未适配。")
	}
	marker := []byte("\n\n=== HEADERS ===\n")
	pos := bytes.Index(raw, marker)
	if pos < 0 {
		return fail("请求日志缺少入站信息。")
	}
	info := string(raw[:pos])
	var version string
	versionCount := 0
	for _, line := range strings.Split(info, "\n") {
		if strings.HasPrefix(line, "Version: ") {
			version = strings.TrimPrefix(line, "Version: ")
			versionCount++
		}
	}
	if versionCount != 1 {
		return fail("请求日志缺少唯一的 CPA 版本号。")
	}
	warning, versionErr := checkCPAVersion(version)
	if versionErr != nil {
		return fail("请求日志：" + versionErr.Error())
	}
	if strings.Contains(info, "WebSocket") || strings.Contains(strings.ToLower(info), "websocket") {
		return fail("WebSocket 会话日志不能可靠关联本次模型请求与握手；已有连接不会重新发送握手头。")
	}
	var requestAt time.Time
	for _, line := range strings.Split(info, "\n") {
		if strings.HasPrefix(line, "Timestamp: ") {
			requestAt, _ = time.Parse(time.RFC3339Nano, strings.TrimPrefix(line, "Timestamp: "))
		}
	}
	if requestAt.IsZero() || requestAt.Before(last.StartedAt.Add(-time.Minute)) || requestAt.After(last.StartedAt.Add(time.Second)) {
		return fail("日志时间与最近请求不匹配，未作为参考。")
	}
	raw = raw[pos+len(marker):]
	pos = bytes.Index(raw, []byte("\n\n"))
	if pos < 0 {
		return fail("请求日志缺少入站头边界。")
	}
	inboundRaw := raw[:pos]
	inbound, err := parseLogHeaders(inboundRaw, last.Family, allowedHeader)
	if err != nil {
		return requestReference{}, err
	}
	raw = bytes.TrimLeft(raw[pos:], "\n\r")
	const bodyMarker = "=== REQUEST BODY ===\n"
	if !bytes.HasPrefix(raw, []byte(bodyMarker)) {
		return fail("请求日志缺少可验证的正文边界。")
	}
	var body []byte
	body, raw, err = splitLogBody(raw[len(bodyMarker):])
	if err != nil {
		return requestReference{}, err
	}
	projection, inboundDerived, inboundTime, err := logFeatures(inboundRaw, body, last.Family, last.SourceFormat, maxMetadataSize)
	if err != nil {
		return requestReference{}, err
	}
	zone := ""
	if last.TimezoneCaptured && inboundTime != nil && inboundTime.Timezone.State == "value" {
		zone = inboundTime.Timezone.Value
	}
	if featureRecordID(last.CallerID, last.Family, inbound, projection, zone) != last.RecordID {
		return fail("日志客户端特征与最近请求不匹配，未作为参考。")
	}
	var result requestReference
	for attempt := 1; bytes.HasPrefix(raw, []byte("=== API REQUEST ")); attempt++ {
		prefix := fmt.Sprintf("=== API REQUEST %d ===\n", attempt)
		if !bytes.HasPrefix(raw, []byte(prefix)) {
			return fail("请求日志的重试顺序存在歧义。")
		}
		raw = raw[len(prefix):]
		pos = bytes.Index(raw, []byte("\nHeaders:\n"))
		if pos < 0 {
			return fail("请求日志缺少上游头。")
		}
		meta := string(raw[:pos])
		var sentAt time.Time
		provider, id := "", ""
		for _, line := range strings.Split(meta, "\n") {
			if strings.HasPrefix(line, "Timestamp: ") {
				sentAt, _ = time.Parse(time.RFC3339Nano, strings.TrimPrefix(line, "Timestamp: "))
			}
			if strings.HasPrefix(line, "Auth: ") {
				for _, part := range strings.Split(strings.TrimPrefix(line, "Auth: "), ", ") {
					k, v, _ := strings.Cut(part, "=")
					if k == "provider" {
						provider = v
					}
					if k == "auth_id" {
						id = v
					}
				}
			}
		}
		raw = raw[pos+len("\nHeaders:\n"):]
		pos = bytes.Index(raw, []byte("\nBody:\n"))
		if pos < 0 {
			return fail("请求日志缺少上游正文边界。")
		}
		outboundRaw := bytes.TrimRight(raw[:pos], "\n")
		headers, parseErr := parseLogHeaders(outboundRaw, last.Provider, logHeader)
		if parseErr != nil {
			return requestReference{}, parseErr
		}
		if sentAt.Before(last.StartedAt.Add(-time.Second)) || sentAt.After(last.CompletedAt.Add(time.Second)) {
			return fail("日志上游尝试时间与最近请求不匹配。")
		}
		result = requestReference{Source: "CPA 请求日志", SentAt: sentAt, Attempt: attempt, Headers: headers, Available: provider == last.Provider && id == last.AuthID}
		body, raw, err = splitLogBody(raw[pos+len("\nBody:\n"):])
		if err != nil {
			return requestReference{}, err
		}
		var outboundDerived *derivedInput
		result.TurnMetadata, outboundDerived, result.EnvironmentTime, err = logFeatures(outboundRaw, body, last.Provider, last.ToFormat, maxRewrittenMetadataSize)
		if err != nil {
			return requestReference{}, err
		}
		if last.Provider == "codex" {
			result.DerivedFields = observedDerived(outboundDerived, headers["User-Agent"], "CPA 发送前日志", "最后一次上游尝试的实际记录；Header 与正文分别展示。")
			result.DerivedFields.Attempt = attempt
		}
	}
	if result.Attempt < last.Attempts || !result.Available {
		return fail("日志的最后一次上游尝试无法与最近路由可靠关联。")
	}
	if !(bytes.HasPrefix(raw, []byte("=== API RESPONSE")) || bytes.HasPrefix(raw, []byte("=== API ERROR")) || bytes.HasPrefix(raw, []byte("=== RESPONSE"))) {
		return fail("请求日志尚未完整写入或存在无法识别的章节。")
	}
	result.Message = "最近已完成请求的第 " + strconv.Itoa(result.Attempt) + " 次上游尝试；这是 CPA 发送前日志中的实际头，不是当前配置的预览。"
	result.InboundDerived = inboundDerived
	result.InboundTime = inboundTime
	if warning != "" {
		result.VersionWarning = "此日志来自 CPA " + strings.TrimSpace(version) + "；沿用基于 v" + ruleVersion + " 的日志解析规则，结构及请求关联校验已通过。"
	}
	return result, nil
}
