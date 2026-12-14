package main

import (
	"encoding/json"
	"net/http"
	"time"
)

// This projection deliberately contains no workspace status objects. It is used
// only in the bounded memory cache and management responses, never in document.
type derivedTurn struct {
	Sandbox        *string   `json:"sandbox,omitempty"`
	Workspaces     *[]string `json:"workspaces,omitempty"`
	InstallationID *string   `json:"installation_id,omitempty"`
}
type derivedInput struct {
	Header             derivedTurn `json:"header"`
	Body               derivedTurn `json:"body"`
	InstallationMirror *string     `json:"installation_mirror,omitempty"`
}
type workspaceMapping struct {
	From string `json:"from"`
	To   string `json:"to"`
}
type derivedValue struct {
	State  string   `json:"state"`
	Value  string   `json:"value,omitempty"`
	Paths  []string `json:"paths,omitempty"`
	Source string   `json:"source,omitempty"`
	Reason string   `json:"reason,omitempty"`
}
type derivedField struct {
	Name         string             `json:"name"`
	Location     string             `json:"location"`
	Input        *derivedValue      `json:"input,omitempty"`
	Value        derivedValue       `json:"value"`
	PathMappings []workspaceMapping `json:"path_mappings,omitempty"`
}
type derivedFields struct {
	Available bool           `json:"available"`
	Source    string         `json:"source"`
	Message   string         `json:"message,omitempty"`
	UserAgent headerValue    `json:"user_agent"`
	Platform  string         `json:"platform,omitempty"`
	Attempt   int            `json:"attempt,omitempty"`
	Fields    []derivedField `json:"fields"`
}
type derivedObservation struct {
	Input        derivedInput     `json:"input"`
	AttemptInput *derivedInput    `json:"attempt_input,omitempty"`
	Output       *derivedInput    `json:"output,omitempty"`
	UserAgent    string           `json:"user_agent,omitempty"`
	User         string           `json:"user,omitempty"`
	Attempt      int              `json:"attempt"`
	TimeInput    *environmentTime `json:"time_input,omitempty"`
	TimeOutput   *environmentTime `json:"time_output,omitempty"`
}

const maxDerivedCacheBytes = 16 << 20

type derivedCacheEntry struct {
	Data    []byte
	Started time.Time
}
type derivedCache struct {
	Entries map[string]derivedCacheEntry
	Bytes   int
}

func derivedCacheKey(r requestContext) string {
	return hash(r.CallerID + "\x00" + r.RequestID + "\x00" + r.StartedAt.Format(time.RFC3339Nano))
}
func (c *derivedCache) remove(r requestContext) {
	key := derivedCacheKey(r)
	if entry, ok := c.Entries[key]; ok {
		c.Bytes -= len(entry.Data) + 512 // conservatively account for key/map/entry overhead
		delete(c.Entries, key)
	}
}
func (c *derivedCache) get(r requestContext) (derivedObservation, bool) {
	var out derivedObservation
	entry, ok := c.Entries[derivedCacheKey(r)]
	if !ok || json.Unmarshal(entry.Data, &out) != nil {
		return derivedObservation{}, false
	}
	return out, true
}
func (c *derivedCache) put(r requestContext, observation derivedObservation) {
	raw, err := json.Marshal(observation)
	c.remove(r)
	if err != nil || len(raw)+512 > maxDerivedCacheBytes {
		return // observation must never block or reject a model request
	}
	if c.Entries == nil {
		c.Entries = make(map[string]derivedCacheEntry)
	}
	c.Entries[derivedCacheKey(r)] = derivedCacheEntry{Data: raw, Started: r.StartedAt}
	c.Bytes += len(raw) + 512
	for c.Bytes > maxDerivedCacheBytes {
		var oldest string
		for key, entry := range c.Entries {
			if oldest == "" || entry.Started.Before(c.Entries[oldest].Started) || entry.Started.Equal(c.Entries[oldest].Started) && key < oldest {
				oldest = key
			}
		}
		c.Bytes -= len(c.Entries[oldest].Data) + 512
		delete(c.Entries, oldest)
	}
}

func projectDerived(m metadataInput) derivedInput {
	project := func(t *turnData) derivedTurn {
		var out derivedTurn
		if t == nil {
			return out
		}
		if v, ok := t.fields["sandbox"]; ok {
			out.Sandbox = &v
		}
		if v, ok := t.fields["installation_id"]; ok {
			out.InstallationID = &v
		}
		if t.workspaces != nil {
			paths := sortedKeys(t.workspaces.values)
			if paths == nil {
				paths = []string{}
			}
			out.Workspaces = &paths
		}
		return out
	}
	return derivedInput{Header: project(m.header), Body: project(m.bodyTurn), InstallationMirror: m.mirror}
}

// Reconstruct only the validated projection to run the same rewrite code as the
// request hook. Empty placeholder objects prevent carrying private status data.
func (d derivedInput) metadata() (metadataInput, error) {
	turn := func(in derivedTurn) (*turnData, error) {
		obj := map[string]any{}
		if in.Sandbox != nil {
			obj["sandbox"] = *in.Sandbox
		}
		if in.InstallationID != nil {
			obj["installation_id"] = *in.InstallationID
		}
		if in.Workspaces != nil {
			paths := map[string]any{}
			for _, path := range *in.Workspaces {
				paths[path] = map[string]any{}
			}
			obj["workspaces"] = paths
		}
		raw, _ := json.Marshal(obj)
		return parseTurnObject(raw)
	}
	header, err := turn(d.Header)
	if err != nil {
		return metadataInput{}, err
	}
	body, err := turn(d.Body)
	if err != nil {
		return metadataInput{}, err
	}
	client := map[string]any{"x-codex-turn-metadata": string(body.object.raw)}
	if d.InstallationMirror != nil {
		client["x-codex-installation-id"] = *d.InstallationMirror
	}
	raw, err := json.Marshal(map[string]any{"client_metadata": client})
	if err != nil {
		return metadataInput{}, err
	}
	// This is a bounded, already validated projection. JSON escaping can expand
	// legal paths; only external requests use the fixed inbound size limits.
	limit := max(maxRewrittenMetadataSize, len(raw), len(header.object.raw))
	return inspectMetadataSize(http.Header{turnHeader: {string(header.object.raw)}}, raw, limit)
}

// Active Codex configurations always contain a UA. Mutable CPA settings and old
// native UA caches must not change the platform chosen by this snapshot.
func rewriteUserAgent(r record, incoming http.Header) string {
	if ua := r.Headers["User-Agent"]; ua != "" {
		return ua
	}
	return singleHeader(incoming, "User-Agent")
}

func derivedValues(in *derivedInput, source, missing string) []derivedField {
	var fields []derivedField
	for _, location := range []string{"header", "body"} {
		for _, name := range []string{"sandbox", "workspaces"} {
			v := derivedValue{State: "unknown", Source: source, Reason: missing}
			if in != nil {
				v.State, v.Reason = "absent", "此处未包含该成员。"
				t := in.Header
				if location == "body" {
					t = in.Body
				}
				var scalar *string
				switch name {
				case "sandbox":
					scalar = t.Sandbox
				case "workspaces":
					if t.Workspaces != nil {
						v.State, v.Reason, v.Paths = "value", "", append([]string{}, (*t.Workspaces)...)
					}
				}
				if scalar != nil {
					v.State, v.Reason, v.Value = "value", "", *scalar
				}
			}
			fields = append(fields, derivedField{Name: name, Location: location, Value: v})
		}
	}
	return fields
}

func observedDerived(in *derivedInput, ua, source, missing string) *derivedFields {
	out := &derivedFields{Available: in != nil, Source: source, Message: missing, UserAgent: unknown(missing), Fields: derivedValues(in, source, missing)}
	if in != nil {
		out.UserAgent = absent("此处没有 User-Agent。")
		if ua != "" {
			out.UserAgent = value(ua, source)
			out.Platform = platformOf(ua)
		}
	}
	return out
}

func compareDerived(input *derivedInput, inputSource string, output *derivedFields, applied bool, user string) {
	rows := derivedValues(input, inputSource, "没有可关联的请求输入。")
	for i := range output.Fields {
		output.Fields[i].Input = &rows[i].Value
		if rows[i].Name != "workspaces" || rows[i].Value.State != "value" || output.Fields[i].Value.State != "value" {
			continue
		}
		paths := rows[i].Value.Paths
		if applied && len(paths) > 0 {
			output.Fields[i].PathMappings, _ = mapWorkspacePaths(paths, rewriteRules[output.Platform], user)
		} else {
			for _, path := range paths {
				output.Fields[i].PathMappings = append(output.Fields[i].PathMappings, workspaceMapping{From: path, To: path})
			}
		}
	}
}

func predictDerived(input *derivedInput, inputSource, ua, user, reason string, applied bool) *derivedFields {
	source := "当前草稿的应用预测"
	out := observedDerived(nil, "", source, reason)
	out.UserAgent, out.Platform = value(ua, "插件自动改写使用的目标 User-Agent"), platformOf(ua)
	if reason == "" && input != nil {
		m, err := input.metadata()
		// Cross-location consistency and platform validation use the actual hook.
		if err == nil {
			_, _, err = m.rewrite(nil, applied, out.Platform, user)
		}
		if err != nil {
			reason = err.Error()
		} else {
			var rewritten metadataInput
			for i, turn := range []*turnData{m.header, m.bodyTurn} {
				raw, err := turn.rewrite(nil, applied, out.Platform, user)
				if err != nil {
					reason = err.Error()
					break
				}
				t, err := parseTurnObject(raw)
				if err != nil {
					reason = "派生字段结果无法解析。"
					break
				}
				if i == 0 {
					rewritten.header = t
				} else {
					rewritten.bodyTurn = t
				}
			}
			if reason == "" {
				projected := projectDerived(rewritten)
				out = observedDerived(&projected, ua, source, "使用最近请求的输入计算；只有保存后才影响新请求。")
			}
		}
	}
	if !out.Available {
		if reason == "" {
			reason = "请求观测已过期、重启后未保留，或尚无已完成请求；且没有可关联日志。"
		}
		out.Message, out.Fields = reason, derivedValues(nil, source, reason)
		if input == nil {
			for i := range out.Fields {
				rule, known := rewriteRules[out.Platform]
				if !known {
					continue
				}
				switch out.Fields[i].Name {
				case "sandbox":
					if applied {
						out.Fields[i].Value.Reason += " 若已有值且非 none，将改为 " + rule.Sandbox + "。"
					} else {
						out.Fields[i].Value.Reason += " 未启用配置，保留输入值。"
					}
				case "workspaces":
					if applied {
						name := user
						if name == "" {
							name = "<凭证用户名>"
						}
						out.Fields[i].Value.Reason += " 路径模板：" + rule.Prefix + name + rule.Separator + "Documents" + rule.Separator + "<项目名>。"
					} else {
						out.Fields[i].Value.Reason += " 未启用配置，保留输入路径。"
					}
				}
			}
		}
	}
	compareDerived(input, inputSource, out, applied, user)
	return out
}

// Called with e.mu held. Sourced drafts retain caller scope; pure manual Codex
// drafts use the latest-started completed request across the channel.
func (e *engine) previewContext(r record) (requestContext, bool) {
	last, ok := e.doc.Latest[callerFamilyID(r.CallerID, r.Family)]
	if r.CallerID == "" && r.Family == "codex" {
		for _, candidate := range e.doc.Latest {
			if candidate.Family == "codex" && !candidate.CompletedAt.IsZero() && (!ok || candidate.StartedAt.After(last.StartedAt) || candidate.StartedAt.Equal(last.StartedAt) && candidate.CallerID < last.CallerID) {
				last, ok = candidate, true
			}
		}
	}
	return cloneRequestContext(last), ok
}

func (e *engine) requestKeyLabel(last requestContext) string {
	e.mu.Lock()
	defer e.mu.Unlock()
	if r, ok := e.doc.Records[last.RecordID]; ok && r.KeyLabel != "" {
		return r.KeyLabel
	}
	if len(last.CallerID) >= 8 {
		return "key #" + last.CallerID[:8]
	}
	return "key 未知"
}

func (e *engine) previewDerived(out *previewDocument, r record, last requestContext, observed bool, scope ruleScope, planErr error) {
	if r.Family != "codex" {
		return
	}
	e.mu.Lock()
	observation, cached := e.derived.get(last)
	e.mu.Unlock()
	var input *derivedInput
	inputSource := "插件内存中的请求输入"
	if observed && cached {
		input = &observation.Input
	} else if out.Reference.Available && out.Reference.InboundDerived != nil {
		input, inputSource = out.Reference.InboundDerived, "已关联 CPA 日志中的入站请求"
	}
	missing := "没有最近一次尝试的插件改写观测；缓存可能已淘汰或进程已重启。出站值请参考下方发送前日志。"
	out.LastPluginRewrite = observedDerived(nil, "", "插件请求钩子（非出站证明）", missing)
	if observed && cached && observation.Output != nil && observation.Attempt == last.Attempts && last.Provider == "codex" {
		out.LastPluginRewrite = observedDerived(observation.Output, observation.UserAgent, "插件请求钩子（非出站证明）", "最近一次尝试的插件处理结果；后续原生处理仍可能改写。")
		out.LastPluginRewrite.Attempt = observation.Attempt
		// Output paths are taken from the actual rewrite. Matching uses the same
		// deterministic mapper; the input and output remain independently visible.
		if observation.AttemptInput != nil {
			compareDerived(observation.AttemptInput, "该次尝试的插件输入", out.LastPluginRewrite, last.AppliedRecordID != "", observation.User)
		}
	}
	if out.Reference.DerivedFields == nil {
		out.Reference.DerivedFields = observedDerived(nil, "", "CPA 发送前日志", out.Reference.Message)
	}
	reason, user := "", "developer"
	enabled, _ := configurationEnabled(r)
	switch {
	case planErr != nil:
		reason = planErr.Error()
	case observed && last.Provider != "codex":
		reason = "最近请求没有路由到 Codex，无法推导此渠道的改写。"
	case !enabled:
		user = ""
	case !observed:
		user = "" // template only: no selected credential is known
	case !scope.configKey && e.credential != nil && last.AuthIndex != "":
		if scope.entryKnown {
			user = credentialWorkspaceUser(scope.entry, last.AuthID)
		} else {
			user = ""
			reason = "无法读取所选凭证，不能确定工作区用户名。"
		}
	}
	ua := rewriteUserAgent(r, httpHeaders(last.Headers))
	out.Rows = append(out.Rows, installationComparison(r, input, inputSource, ua, user, reason, enabled))
	if planErr != nil || reason != "" && user == "" {
		ua = "" // no platform templates based on an incomplete native plan
	}
	out.DerivedFields = predictDerived(input, inputSource, ua, user, reason, enabled)
	if !enabled {
		out.DerivedFields.Message = "四个身份字段全部为空，保存后停用 Codex 配置；保留请求中的 workspaces 与 sandbox。"
		out.DerivedFields.UserAgent = absent("已停用自动改写，无目标 User-Agent。")
		out.DerivedFields.Platform = ""
	}
	if planErr != nil || reason != "" && user == "" {
		out.DerivedFields.UserAgent = unknown(reason)
		out.DerivedFields.Platform = ""
	}
	if enabled && reason == "" {
		for _, row := range out.Rows {
			if row.Name == "User-Agent" && row.Final.State == "value" && row.Final.Value != ua {
				out.DerivedFields.Message += " 请求头预测的 User-Agent 与快照不同（" + row.Final.Source + "）；派生字段仍按快照 User-Agent 处理。"
			}
		}
	}
}
