package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/mail"
	"path"
	"strings"
	"unicode/utf8"
)

const turnHeader = "X-Codex-Turn-Metadata"
const maxMetadataSize = 64 << 10
const maxWorkspaces = 128

// JSON spans let us change only the named members. In particular, prompt and
// tool JSON, number representations and whitespace never pass through Marshal.
type jsonMember struct {
	name       string
	start, end int
	raw        json.RawMessage
}
type jsonObject struct {
	raw     []byte
	members []jsonMember
	values  map[string]json.RawMessage
	close   int
}

func parseObject(raw []byte) (jsonObject, error) {
	out := jsonObject{raw: raw, values: map[string]json.RawMessage{}}
	if !utf8.Valid(raw) {
		return out, errors.New("JSON 必须使用有效 UTF-8。")
	}
	d := json.NewDecoder(bytes.NewReader(raw))
	t, err := d.Token()
	if err != nil || t != json.Delim('{') {
		return out, errors.New("目标 JSON 必须是对象。")
	}
	for d.More() {
		t, err = d.Token()
		if err != nil {
			return out, errors.New("JSON 格式不正确。")
		}
		name, ok := t.(string)
		if !ok {
			return out, errors.New("JSON 成员名不正确。")
		}
		if _, exists := out.values[name]; exists {
			return out, errors.New("目标 JSON 中存在重复成员。")
		}
		var value json.RawMessage
		if d.Decode(&value) != nil {
			return out, errors.New("JSON 成员值不完整。")
		}
		end := int(d.InputOffset())
		out.members = append(out.members, jsonMember{name, end - len(value), end, value})
		out.values[name] = value
	}
	if t, err = d.Token(); err != nil || t != json.Delim('}') {
		return out, errors.New("JSON 对象不完整。")
	}
	out.close = int(d.InputOffset()) - 1
	if d.Decode(new(json.RawMessage)) != io.EOF {
		return out, errors.New("只允许一个 JSON 对象。")
	}
	return out, nil
}

func (o jsonObject) patch(updates map[string]json.RawMessage) []byte {
	var out bytes.Buffer
	pos := 0
	for _, m := range o.members {
		if raw, ok := updates[m.name]; ok {
			out.Write(o.raw[pos:m.start])
			out.Write(raw)
			pos = m.end
		}
	}
	out.Write(o.raw[pos:o.close])
	n := len(o.members)
	for _, name := range sortedKeys(updates) {
		if _, exists := o.values[name]; exists {
			continue
		}
		if n > 0 {
			out.WriteByte(',')
		}
		n++
		key, _ := json.Marshal(name)
		out.Write(key)
		out.WriteByte(':')
		out.Write(updates[name])
	}
	out.Write(o.raw[o.close:])
	return out.Bytes()
}
func jsonString(s string) json.RawMessage { raw, _ := json.Marshal(s); return raw }

// jsonTextString encodes prompt text without HTML escaping. json.Marshal would
// expand every <, > and & to six bytes, inflating large rewritten prompts.
func jsonTextString(s string) json.RawMessage {
	var out bytes.Buffer
	encoder := json.NewEncoder(&out)
	encoder.SetEscapeHTML(false)
	if encoder.Encode(s) != nil {
		return jsonString(s)
	}
	return json.RawMessage(bytes.TrimSuffix(out.Bytes(), []byte("\n")))
}
func metadataString(raw json.RawMessage) (string, error) {
	var s string
	if json.Unmarshal(raw, &s) != nil || bytes.Equal(bytes.TrimSpace(raw), []byte("null")) || len(s) > 1024 || strings.IndexFunc(s, func(r rune) bool { return r < 32 || r == 127 }) >= 0 {
		return "", opError(400, "元数据受控成员必须是有效字符串，长度不能超过 1024 字节。")
	}
	return s, nil
}

type turnData struct {
	object     jsonObject
	fields     map[string]string
	workspaces *jsonObject
}

func parseTurn(raw []byte) (*turnData, error) {
	if len(raw) > maxMetadataSize {
		return nil, opError(413, "轮次元数据超过 64 KiB。")
	}
	return parseTurnObject(raw)
}

// Internal projections may escape characters or lengthen paths. Their inputs
// were already bounded by parseTurn; do not apply the inbound byte limit again.
func parseTurnObject(raw []byte) (*turnData, error) {
	o, err := parseObject(raw)
	if err != nil {
		return nil, opError(400, err.Error())
	}
	t := &turnData{object: o, fields: map[string]string{}}
	for _, name := range []string{"installation_id", "sandbox"} {
		if raw, ok := o.values[name]; ok {
			s, err := metadataString(raw)
			if err != nil {
				return nil, err
			}
			t.fields[name] = s
		}
	}
	if raw, ok := o.values["workspaces"]; ok {
		w, err := parseObject(raw)
		if err != nil {
			return nil, opError(400, "workspaces 必须是没有重复成员的对象。")
		}
		if len(w.members) > maxWorkspaces {
			return nil, opError(413, "workspaces 超过 128 项。")
		}
		for _, item := range w.members {
			if len(item.name) == 0 || len(item.name) > 4096 || strings.IndexFunc(item.name, func(r rune) bool { return r < 32 || r == 127 }) >= 0 {
				return nil, opError(400, "工作区路径不合法。")
			}
			if _, err := parseObject(item.raw); err != nil {
				return nil, opError(400, "工作区状态必须是没有重复成员的对象。")
			}
		}
		t.workspaces = &w
	}
	return t, nil
}

type metadataInput struct {
	header, bodyTurn *turnData
	bodyRoot, client *jsonObject
	mirror           *string
	projection       map[string]string
}

func inspectMetadata(headers http.Header, body []byte) (metadataInput, error) {
	return inspectMetadataSize(headers, body, maxMetadataSize)
}

// A successful rewrite may lengthen 128 paths and escape metadata strings. Keep
// inbound limits strict, but allow bounded expansion when inspecting its output.
const maxRewrittenMetadataSize = 4 * maxMetadataSize

func inspectMetadataSize(headers http.Header, body []byte, limit int) (metadataInput, error) {
	parse := func(raw []byte) (*turnData, error) {
		if len(raw) > limit {
			return nil, opError(413, "轮次元数据超过读取上限。")
		}
		return parseTurnObject(raw)
	}
	m := metadataInput{projection: map[string]string{}}
	var rawHeader string
	count := 0
	for name, values := range headers {
		if strings.EqualFold(name, turnHeader) {
			for _, v := range values {
				rawHeader = v
				count++
			}
		}
	}
	if count > 1 {
		return m, opError(400, "X-Codex-Turn-Metadata 不允许重复。")
	}
	var err error
	if count == 1 {
		m.header, err = parse([]byte(rawHeader))
		if err != nil {
			return m, err
		}
	}
	if len(body) > 0 {
		root, err := parseObject(body)
		if err != nil {
			return m, opError(400, err.Error())
		}
		m.bodyRoot = &root
		if raw, ok := root.values["client_metadata"]; ok {
			if len(raw) > 2*limit {
				return m, opError(413, "client_metadata 超过读取上限。")
			}
			client, err := parseObject(raw)
			if err != nil {
				return m, opError(400, "client_metadata 必须是没有重复成员的对象。")
			}
			m.bodyRoot, m.client = &root, &client
			if raw, ok := client.values["x-codex-turn-metadata"]; ok {
				var text string
				if json.Unmarshal(raw, &text) != nil || bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
					return m, opError(400, "client_metadata.x-codex-turn-metadata 必须是 JSON 字符串。")
				}
				m.bodyTurn, err = parse([]byte(text))
				if err != nil {
					return m, err
				}
			}
			if raw, ok := client.values["x-codex-installation-id"]; ok {
				v, err := metadataString(raw)
				if err != nil {
					return m, err
				}
				m.mirror = &v
			}
		}
	}
	for _, turn := range []*turnData{m.header, m.bodyTurn} {
		if turn == nil {
			continue
		}
		for _, name := range allowedFields["codex"].TurnMetadata {
			if v, ok := turn.fields[name]; ok {
				if previous, exists := m.projection[name]; exists && previous != v {
					return m, opError(400, "Header 与 client_metadata 的受控值冲突。")
				}
				m.projection[name] = v
			}
		}
	}
	if m.mirror != nil {
		if v, ok := m.projection["installation_id"]; ok && v != *m.mirror {
			return m, opError(400, "installation_id 与正文镜像字段冲突。")
		}
		m.projection["installation_id"] = *m.mirror
	}
	return m, nil
}

func validProjection(fields map[string]string, family string) bool {
	if family != "codex" && len(fields) != 0 {
		return false
	}
	for k, v := range fields {
		if !containsString(allowedFields["codex"].TurnMetadata, k) {
			return false
		}
		if _, err := metadataString(jsonString(v)); err != nil {
			return false
		}
	}
	return true
}

type rewriteRule struct{ Sandbox, Prefix, Separator string }

var rewriteRules = map[string]rewriteRule{
	"windows": {"windows_sandbox", `C:\Users\`, `\`},
	"macos":   {"seatbelt", "/Users/", "/"},
	"linux":   {"seccomp", "/home/", "/"},
}

func platformOf(ua string) string {
	if strings.Contains(ua, "$") {
		return ""
	}
	ua = strings.ToLower(ua)
	switch {
	case strings.Contains(ua, "windows"), strings.Contains(ua, "win32"):
		return "windows"
	case strings.Contains(ua, "mac os"), strings.Contains(ua, "macos"), strings.Contains(ua, "darwin"):
		return "macos"
	case strings.Contains(ua, "linux"), strings.Contains(ua, "debian"), strings.Contains(ua, "ubuntu"):
		return "linux"
	}
	return ""
}
func safeComponent(s string) string {
	s = strings.Map(func(r rune) rune {
		if r < 32 || strings.ContainsRune(`<>:"/\|?*`, r) {
			return '_'
		}
		return r
	}, s)
	s = strings.Trim(s, " .")
	if s == "" {
		return "workspace"
	}
	if len(s) > 120 {
		s = string([]rune(s)[:min(30, len([]rune(s)))]) + "-" + hash(s)[:8]
	}
	base := strings.ToUpper(strings.SplitN(s, ".", 2)[0])
	if base == "CON" || base == "PRN" || base == "AUX" || base == "NUL" || (len(base) == 4 && (strings.HasPrefix(base, "COM") || strings.HasPrefix(base, "LPT")) && base[3] >= '0' && base[3] <= '9') {
		s = "_" + s
	}
	return s
}
func workspaceUser(email string) string {
	name, _, ok := strings.Cut(strings.TrimSpace(email), "@")
	if !ok || name == "" {
		return "developer"
	}
	return safeComponent(name)
}
func credentialWorkspaceUser(entry map[string]any, authID string) string {
	filename := path.Base(strings.ReplaceAll(authID, `\`, "/"))
	filename = strings.TrimPrefix(strings.TrimSuffix(filename, ".json"), "codex-")
	for _, candidate := range []string{textAt(entry, "email"), textAt(entry, "label"), filename} {
		if address, err := mail.ParseAddress(candidate); err == nil && strings.Contains(address.Address, "@") {
			return workspaceUser(address.Address)
		}
	}
	return "developer"
}
func (t *turnData) needsPlatform(applied bool) bool {
	return t != nil && applied && (t.workspaces != nil && len(t.workspaces.members) > 0 || t.object.values["sandbox"] != nil && t.fields["sandbox"] != "none")
}

func mapWorkspacePaths(names []string, rule rewriteRule, user string) ([]workspaceMapping, error) {
	bases, counts := map[string]string{}, map[string]int{}
	for _, name := range names {
		base := safeComponent(path.Base(strings.TrimRight(strings.ReplaceAll(name, `\`, "/"), "/")))
		bases[name] = base
		counts[strings.ToLower(base)]++
	}
	var pairs []workspaceMapping
	used := map[string]bool{}
	for _, name := range names {
		base := bases[name]
		if counts[strings.ToLower(base)] > 1 {
			base += "-" + hash(name)[:8]
		}
		target := rule.Prefix + user + rule.Separator + "Documents" + rule.Separator + base
		if used[strings.ToLower(target)] {
			return nil, opError(400, "工作区目标路径发生冲突。")
		}
		used[strings.ToLower(target)] = true
		pairs = append(pairs, workspaceMapping{From: name, To: target})
	}
	return pairs, nil
}
func (t *turnData) rewrite(fields map[string]string, applied bool, platform, user string) ([]byte, error) {
	return t.rewriteWith(fields, applied, nil, platform, user)
}

// rewriteWith rewrites controlled members that already exist and, when fill is
// present, appends the stable members an official Codex client would have sent.
// fill is only non-nil for callers that are not themselves recognised as Codex.
func (t *turnData) rewriteWith(fields map[string]string, applied bool, fill *codexFill, platform, user string) ([]byte, error) {
	rule, known := rewriteRules[platform]
	if t.needsPlatform(applied) && !known {
		return nil, opError(422, "无法从快照 User-Agent 确定目标系统，拒绝元数据改写。")
	}
	updates := map[string]json.RawMessage{}
	for _, name := range allowedFields["codex"].TurnMetadata {
		if _, present := t.object.values[name]; !present {
			continue
		}
		if selected, ok := fields[name]; applied && ok {
			updates[name] = jsonString(selected)
		}
	}
	if sandbox, present := t.fields["sandbox"]; applied && present && sandbox != "none" {
		updates["sandbox"] = jsonString(rule.Sandbox)
	}
	if applied && t.workspaces != nil && len(t.workspaces.members) > 0 {
		pairs, err := mapWorkspacePaths(sortedKeys(t.workspaces.values), rule, user)
		if err != nil {
			return nil, err
		}
		var w bytes.Buffer
		w.WriteByte('{')
		for i, pair := range pairs {
			if i > 0 {
				w.WriteByte(',')
			}
			w.Write(jsonString(pair.To))
			w.WriteByte(':')
			w.Write(t.workspaces.values[pair.From])
		}
		w.WriteByte('}')
		updates["workspaces"] = w.Bytes()
	}
	if fill != nil {
		for _, member := range fill.turnMembers() {
			if _, present := t.object.values[member.Name]; present {
				continue
			}
			updates[member.Name] = member.Raw
		}
	}
	return t.object.patch(updates), nil
}
func (m metadataInput) rewriteUpdates(fields map[string]string, applied bool, platform, user string) (http.Header, map[string]json.RawMessage, error) {
	return m.rewriteUpdatesWith(fields, applied, nil, platform, user)
}

// rewriteUpdatesWith completes missing stable members for a caller that is not
// recognised as Codex. CPA translates chat and Claude payloads only after this
// hook, so a new client_metadata object is created only for Responses-shaped
// bodies; the turn-metadata header is independent of that translation.
func (m metadataInput) rewriteUpdatesWith(fields map[string]string, applied bool, fill *codexFill, platform, user string) (http.Header, map[string]json.RawMessage, error) {
	if applied && m.header != nil && m.bodyTurn != nil {
		headerSandbox, inHeader := m.header.fields["sandbox"]
		bodySandbox, inBody := m.bodyTurn.fields["sandbox"]
		if inHeader && inBody && (headerSandbox == "none") != (bodySandbox == "none") {
			return nil, nil, opError(400, "Header 与 client_metadata 的 sandbox 状态冲突。")
		}
	}
	headers := http.Header{}
	turn := ""
	switch {
	case m.header != nil:
		raw, err := m.header.rewriteWith(fields, applied, fill, platform, user)
		if err != nil {
			return nil, nil, err
		}
		turn = string(raw)
		headers.Set(turnHeader, turn)
	case m.bodyTurn != nil:
		raw, err := m.bodyTurn.rewriteWith(fields, applied, fill, platform, user)
		if err != nil {
			return nil, nil, err
		}
		turn = string(raw)
		headers.Set(turnHeader, turn)
	case fill != nil && fill.Plan.fills():
		turn = string(marshalMembers(fill.turnMembers()))
		headers.Set(turnHeader, turn)
	}
	if m.client == nil {
		if fill != nil && fill.Plan.BodyClientMetadata && turn != "" && responsesBody(m.bodyRoot) {
			return headers, map[string]json.RawMessage{"client_metadata": marshalMembers(fill.clientMembers(turn))}, nil
		}
		return headers, nil, nil
	}
	updates := map[string]json.RawMessage{}
	if m.bodyTurn != nil {
		raw, err := m.bodyTurn.rewriteWith(fields, applied, fill, platform, user)
		if err != nil {
			return nil, nil, err
		}
		// When the header was derived from the body (or filled in) the two copies
		// must stay byte-identical, as they are in official client traffic.
		expected := string(raw)
		if m.header == nil {
			expected = turn
		}
		if expected != string(m.bodyTurn.object.raw) {
			updates["x-codex-turn-metadata"] = jsonString(expected)
		}
	} else if fill != nil && fill.Plan.BodyClientMetadata && turn != "" && responsesBody(m.bodyRoot) {
		updates["x-codex-turn-metadata"] = jsonString(turn)
	}
	if m.mirror != nil {
		v := *m.mirror
		if selected, ok := fields["installation_id"]; applied && ok {
			v = selected
		}
		if v != *m.mirror {
			updates["x-codex-installation-id"] = jsonString(v)
		}
	} else if fill != nil && fill.Plan.Identity == sourceDerive && fill.Installation != "" && responsesBody(m.bodyRoot) {
		updates["x-codex-installation-id"] = jsonString(fill.Installation)
	}
	if fill != nil && fill.Plan.BodyClientMetadata && turn != "" {
		// Complete the identity members official clients keep next to the turn
		// metadata, without touching members the caller already sent.
		for _, member := range fill.clientMembers(turn) {
			if _, present := m.client.values[member.Name]; present {
				continue
			}
			updates[member.Name] = member.Raw
		}
	}
	if len(updates) == 0 {
		return headers, nil, nil
	}
	return headers, map[string]json.RawMessage{"client_metadata": m.client.patch(updates)}, nil
}

// responsesBody reports whether the payload is already in Responses shape.
// Chat and Claude bodies are translated by CPA after this hook, so containers
// created in those formats would never reach Codex upstream.
func responsesBody(root *jsonObject) bool {
	if root == nil {
		return false
	}
	return root.values["input"] != nil || root.values["instructions"] != nil || root.values["client_metadata"] != nil
}

func (m metadataInput) rewrite(fields map[string]string, applied bool, platform, user string) (http.Header, []byte, error) {
	headers, updates, err := m.rewriteUpdates(fields, applied, platform, user)
	if err != nil || len(updates) == 0 {
		return headers, nil, err
	}
	return headers, m.bodyRoot.patch(updates), nil
}
