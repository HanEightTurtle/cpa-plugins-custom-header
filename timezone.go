package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"
	_ "time/tzdata"
)

const maxTimezoneBody = 16 << 20
const maxTimezoneTexts = 512

var timezoneLocations = struct {
	sync.Mutex
	values map[string]*time.Location
}{values: map[string]*time.Location{}}

func timezoneLocation(zone string) (*time.Location, error) {
	if zone == "" || zone == "Local" || len(zone) > 128 || strings.Contains(zone, "..") || strings.HasPrefix(zone, "/") ||
		strings.IndexFunc(zone, func(r rune) bool {
			return !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || strings.ContainsRune("/_+-", r))
		}) >= 0 {
		return nil, opError(400, "timezone 必须是有效 IANA 时区（例如 Asia/Shanghai 或 UTC），不能使用 Local。")
	}
	timezoneLocations.Lock()
	loc := timezoneLocations.values[zone]
	timezoneLocations.Unlock()
	if loc != nil {
		return loc, nil
	}
	// Captured names may be substrings of a large prompt. Neither the location
	// name nor the cache key should retain that prompt's backing allocation.
	zone = strings.Clone(zone)
	loc, err := time.LoadLocation(zone)
	if err != nil {
		return nil, opError(400, "无法识别 timezone，请填写有效 IANA 时区。")
	}
	timezoneLocations.Lock()
	if len(timezoneLocations.values) >= 256 {
		clear(timezoneLocations.values)
	}
	timezoneLocations.values[zone] = loc
	timezoneLocations.Unlock()
	return loc, nil
}

func normalizeTimezone(family, zone string) (string, error) {
	if strings.IndexFunc(zone, func(r rune) bool { return r < 32 || r == 127 }) >= 0 {
		return "", opError(400, "timezone 不能包含控制字符。")
	}
	zone = strings.TrimSpace(zone)
	if zone == "" {
		return "", nil
	}
	if family != "codex" {
		return "", opError(400, "timezone 仅支持 Codex 渠道。")
	}
	_, err := timezoneLocation(zone)
	return strings.Clone(zone), err
}

func featureRecordID(caller, family string, headers, metadata map[string]string, zone string) string {
	id := recordID(caller, family, headers, metadata)
	if zone != "" {
		return hash(id + "\x00timezone\x00" + zone)
	}
	return id
}

// Only scalar observations are retained. Texts and JSON spans never leave the hook.
type environmentTime struct {
	Available   bool        `json:"available"`
	Supported   bool        `json:"supported"`
	Timezone    headerValue `json:"timezone"`
	CurrentDate headerValue `json:"current_date"`
	Message     string      `json:"message"`
}
type timezonePreview struct {
	Input  environmentTime `json:"input"`
	Result environmentTime `json:"result"`
}
type jsonSpan struct {
	start, end int
	raw        json.RawMessage
}
type textEdit struct {
	start, end int
	value      []byte
}
type environmentBlock struct {
	start, end, contentStart, contentEnd int
	selfClosing                          bool
}
type timezoneText struct {
	root       string
	start, end int
	text       string
	blocks     []environmentBlock
}
type timezoneInput struct {
	root     *jsonObject
	texts    []timezoneText
	summary  environmentTime
	err      error
	fallback string
}

func unavailableTime(message string) environmentTime {
	return environmentTime{Timezone: unknown(message), CurrentDate: unknown(message), Message: message}
}

func parseArray(raw []byte) ([]jsonSpan, error) {
	d := json.NewDecoder(bytes.NewReader(raw))
	token, err := d.Token()
	if err != nil || token != json.Delim('[') {
		return nil, errors.New("目标 JSON 必须是数组。")
	}
	var spans []jsonSpan
	for d.More() {
		var value json.RawMessage
		if err := d.Decode(&value); err != nil {
			return nil, err
		}
		end := int(d.InputOffset())
		spans = append(spans, jsonSpan{end - len(value), end, value})
	}
	if token, err = d.Token(); err != nil || token != json.Delim(']') {
		return nil, errors.New("JSON 数组不完整。")
	}
	if d.Decode(new(any)) != io.EOF {
		return nil, errors.New("只允许一个 JSON 数组。")
	}
	return spans, nil
}

func decodeText(raw []byte) (string, bool) {
	var text string
	if len(bytes.TrimSpace(raw)) == 0 || bytes.TrimSpace(raw)[0] != '"' || json.Unmarshal(raw, &text) != nil {
		return "", false
	}
	return text, true
}

var environmentTags = regexp.MustCompile(`(?i)<(/?)environment_context(?:\s[^<>]*?)?\s*(/?)>`)
var timezoneTags = regexp.MustCompile(`(?is)<timezone\s*/>|<timezone\s*>(.*?)</timezone\s*>`)
var dateTags = regexp.MustCompile(`(?is)<current_date\s*/>|<current_date\s*>(.*?)</current_date\s*>`)
var timezoneOpenTags = regexp.MustCompile(`(?i)<timezone(?:\s|/|>)`)
var dateOpenTags = regexp.MustCompile(`(?i)<current_date(?:\s|/|>)`)

func environmentBlocks(text string) ([]environmentBlock, error) {
	matches := environmentTags.FindAllStringSubmatchIndex(text, maxTimezoneTexts+1)
	if len(matches) > maxTimezoneTexts {
		return nil, errors.New("环境块数量超过读取上限。")
	}
	var out []environmentBlock
	var opened *environmentBlock
	for _, m := range matches {
		closing, self := text[m[2]:m[3]] == "/", text[m[4]:m[5]] == "/"
		switch {
		case closing:
			if opened == nil || self {
				return nil, errors.New("环境块标签不完整。")
			}
			opened.end, opened.contentEnd = m[1], m[0]
			out = append(out, *opened)
			opened = nil
		case opened != nil:
			return nil, errors.New("嵌套环境块无法安全改写。")
		case self:
			out = append(out, environmentBlock{start: m[0], end: m[1], selfClosing: true})
		default:
			opened = &environmentBlock{start: m[0], contentStart: m[1]}
		}
	}
	if opened != nil {
		return nil, errors.New("环境块标签不完整。")
	}
	// An opening fragment must not silently cause a second, contradictory block.
	if len(matches) == 0 && strings.Contains(strings.ToLower(text), "<environment_context") {
		return nil, errors.New("环境块格式无法识别。")
	}
	return out, nil
}

func (in *timezoneInput) addText(root string, raw []byte, offset int) error {
	text, ok := decodeText(raw)
	if !ok {
		return nil
	}
	if len(in.texts) >= maxTimezoneTexts {
		return errors.New("时区文本项超过 512 项。")
	}
	blocks, err := environmentBlocks(text)
	if err != nil {
		return err
	}
	in.texts = append(in.texts, timezoneText{root, offset, offset + len(raw), text, blocks})
	return nil
}

func (in *timezoneInput) contents(root string, raw []byte, offset int) error {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 {
		return nil
	}
	if raw[0] == '"' {
		return in.addText(root, raw, offset)
	}
	if raw[0] != '[' {
		return nil
	}
	parts, err := parseArray(raw)
	if err != nil {
		return err
	}
	for _, p := range parts {
		if len(p.raw) == 0 || p.raw[0] != '{' {
			continue
		}
		obj, err := parseObject(p.raw)
		if err != nil {
			return err
		}
		kind, _ := decodeText(obj.values["type"])
		if kind != "text" && kind != "input_text" {
			continue
		}
		for _, member := range obj.members {
			if member.name == "text" {
				if err := in.addText(root, member.raw, offset+p.start+member.start); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

func (in *timezoneInput) messages(root string, raw []byte, offset int) error {
	if len(raw) == 0 || raw[0] != '[' {
		return nil
	}
	items, err := parseArray(raw)
	if err != nil {
		return err
	}
	for _, item := range items {
		if len(item.raw) == 0 || item.raw[0] != '{' {
			continue
		}
		obj, err := parseObject(item.raw)
		if err != nil {
			return err
		}
		role, _ := decodeText(obj.values["role"])
		if role != "system" && role != "developer" && role != "user" {
			continue
		}
		kind, _ := decodeText(obj.values["type"])
		if kind != "" && kind != "message" {
			continue
		}
		for _, member := range obj.members {
			if member.name == "content" {
				if err := in.contents(root, member.raw, offset+item.start+member.start); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

func inspectTimezone(root *jsonObject, format string) timezoneInput {
	in := timezoneInput{root: root, summary: unavailableTime("没有可读取的请求正文。")}
	if root == nil {
		return in
	}
	fail := func(err error) timezoneInput { in.err = err; in.summary = unavailableTime(err.Error()); return in }
	if len(root.raw) > maxTimezoneBody {
		return fail(errors.New("时区正文超过 16 MiB，保留原文。"))
	}
	for _, member := range root.members {
		var err error
		switch member.name {
		case "instructions", "system":
			err = in.contents(member.name, member.raw, member.start)
		case "input":
			if _, ok := decodeText(member.raw); ok {
				err = in.addText(member.name, member.raw, member.start)
			} else {
				err = in.messages(member.name, member.raw, member.start)
			}
		case "messages":
			err = in.messages(member.name, member.raw, member.start)
		}
		if err != nil {
			return fail(err)
		}
	}
	zones, dates := []string{}, []string{}
	found := false
	for _, text := range in.texts {
		for _, b := range text.blocks {
			found = true
			if b.selfClosing {
				continue
			}
			content := text.text[b.contentStart:b.contentEnd]
			for _, match := range timezoneTags.FindAllStringSubmatch(content, -1) {
				zones = append(zones, strings.TrimSpace(match[1]))
			}
			for _, match := range dateTags.FindAllStringSubmatch(content, -1) {
				dates = append(dates, strings.TrimSpace(match[1]))
			}
		}
	}
	in.summary = environmentTime{Available: true, Supported: found, Timezone: timeValue(zones, true), CurrentDate: timeValue(dates, false), Message: "请求环境信息；不保留正文。"}
	if found {
		return in
	}
	switch {
	case format == "claude" || root.values["system"] != nil:
		in.fallback = "system"
	case root.values["instructions"] != nil || root.values["input"] != nil || format == "codex" || format == "openai-response":
		in.fallback = "instructions"
	case root.values["messages"] != nil:
		in.fallback = "messages"
	}
	raw := bytes.TrimSpace(root.values[in.fallback])
	switch in.fallback {
	case "instructions":
		in.summary.Supported = len(raw) == 0 || bytes.Equal(raw, []byte("null")) || raw[0] == '"'
	case "system":
		in.summary.Supported = len(raw) == 0 || bytes.Equal(raw, []byte("null")) || raw[0] == '"' || raw[0] == '['
	case "messages":
		in.summary.Supported = len(raw) > 0 && raw[0] == '['
	}
	if !in.summary.Supported {
		in.summary.Message = "正文格式不支持安全补入环境信息，保留原文。"
	}
	return in
}

func timeValue(values []string, zone bool) headerValue {
	if len(values) == 0 {
		return absent("请求中没有此环境字段。")
	}
	first := values[0]
	for _, v := range values {
		if v != first {
			return unknown("请求包含不同的环境字段值，无法确定唯一值。")
		}
	}
	if first == "" {
		return absent("环境字段为空。")
	}
	if zone {
		if _, err := timezoneLocation(first); err != nil {
			return unknown("请求中的 timezone 不是有效 IANA 时区。")
		}
	} else if _, err := time.Parse("2006-01-02", first); err != nil {
		return unknown("请求中的 current_date 格式无效。")
	}
	return value(strings.Clone(first), "请求环境信息")
}

func (in timezoneInput) capturedZone() string {
	if in.summary.Available && in.summary.Timezone.State == "value" {
		return in.summary.Timezone.Value
	}
	return ""
}

func patchText(raw []byte, edits []textEdit) []byte {
	if len(edits) == 0 {
		return raw
	}
	sort.Slice(edits, func(i, j int) bool { return edits[i].start < edits[j].start })
	var out bytes.Buffer
	pos := 0
	for _, edit := range edits {
		if edit.start < pos || edit.end < edit.start || edit.end > len(raw) {
			// Callers only patch disjoint spans. Never panic on malformed or
			// nested input: keep the original bytes instead.
			return raw
		}
		out.Write(raw[pos:edit.start])
		out.Write(edit.value)
		pos = edit.end
	}
	out.Write(raw[pos:])
	return out.Bytes()
}

func rewriteEnvironment(text string, blocks []environmentBlock, zone, date string) (string, error) {
	var edits []textEdit
	for _, block := range blocks {
		if block.selfClosing {
			edits = append(edits, textEdit{block.start, block.end, []byte(environmentText(zone, date))})
			continue
		}
		content := text[block.contentStart:block.contentEnd]
		suffix := ""
		for _, field := range []struct {
			name, value string
			tags, opens *regexp.Regexp
		}{{"timezone", zone, timezoneTags, timezoneOpenTags}, {"current_date", date, dateTags, dateOpenTags}} {
			matches := field.tags.FindAllStringSubmatchIndex(content, -1)
			// Reject malformed field tags instead of appending conflicting values.
			open := field.opens.FindAllStringIndex(content, -1)
			if len(open) != len(matches) {
				return "", errors.New("环境时间字段标签不完整，保留原文。")
			}
			if len(matches) == 0 {
				suffix += "<" + field.name + ">" + field.value + "</" + field.name + ">\n"
				continue
			}
			for _, m := range matches {
				start, end, replacement := m[0], m[1], "<"+field.name+">"+field.value+"</"+field.name+">"
				if m[2] >= 0 {
					start, end, replacement = m[2], m[3], field.value
				}
				edits = append(edits, textEdit{block.contentStart + start, block.contentStart + end, []byte(replacement)})
			}
		}
		if suffix != "" {
			edits = append(edits, textEdit{block.contentEnd, block.contentEnd, []byte(suffix)})
		}
	}
	sort.Slice(edits, func(i, j int) bool { return edits[i].start < edits[j].start })
	for i := 1; i < len(edits); i++ {
		if edits[i].start < edits[i-1].end {
			return "", errors.New("环境时间字段标签嵌套，保留原文。")
		}
	}
	return string(patchText([]byte(text), edits)), nil
}

func environmentText(zone, date string) string {
	return "<environment_context>\n<current_date>" + date + "</current_date>\n<timezone>" + zone + "</timezone>\n</environment_context>"
}

func appendJSONItem(raw, item []byte, prepend bool) ([]byte, error) {
	spans, err := parseArray(raw)
	if err != nil {
		return nil, err
	}
	at := bytes.IndexByte(raw, '[') + 1
	addition := item
	if prepend {
		if len(spans) > 0 {
			addition = append(bytes.Clone(item), ',')
		}
	} else {
		at = bytes.LastIndexByte(raw, ']')
		if len(spans) > 0 {
			addition = append([]byte{','}, item...)
		}
	}
	return patchText(raw, []textEdit{{at, at, addition}}), nil
}

func (in timezoneInput) rewrite(zone string, now time.Time) (map[string]json.RawMessage, environmentTime) {
	result := in.summary
	if zone == "" {
		result.Message = "timezone 未填写，保留原始环境时间。"
		return nil, result
	}
	if !result.Available || !result.Supported {
		result.Message = "时区改写已跳过：" + result.Message
		return nil, result
	}
	loc, err := timezoneLocation(zone)
	if err != nil {
		result.Message = err.Error()
		return nil, result
	}
	date := now.In(loc).Format("2006-01-02")
	updates := map[string]json.RawMessage{}
	grouped := map[string][]textEdit{}
	for _, text := range in.texts {
		if len(text.blocks) == 0 {
			continue
		}
		changed, err := rewriteEnvironment(text.text, text.blocks, zone, date)
		if err != nil {
			result.Message = "时区改写已跳过：" + err.Error()
			return nil, result
		}
		if changed != text.text {
			grouped[text.root] = append(grouped[text.root], textEdit{text.start, text.end, jsonTextString(changed)})
		}
	}
	for _, member := range in.root.members {
		edits := grouped[member.name]
		if len(edits) == 0 {
			continue
		}
		for i := range edits {
			edits[i].start -= member.start
			edits[i].end -= member.start
		}
		updates[member.name] = patchText(member.raw, edits)
	}
	if in.fallback != "" {
		text := environmentText(zone, date)
		raw := in.root.values[in.fallback]
		switch in.fallback {
		case "instructions", "system":
			if previous, ok := decodeText(raw); ok {
				if previous != "" {
					text = previous + "\n\n" + text
				}
				updates[in.fallback] = jsonTextString(text)
			} else if trimmed := bytes.TrimSpace(raw); len(trimmed) > 0 && trimmed[0] == '[' {
				item, _ := json.Marshal(map[string]string{"type": "text", "text": text})
				updates[in.fallback], err = appendJSONItem(raw, item, false)
			} else {
				updates[in.fallback] = jsonTextString(text)
			}
		case "messages":
			item, _ := json.Marshal(map[string]string{"role": "developer", "content": text})
			updates[in.fallback], err = appendJSONItem(raw, item, true)
		}
		if err != nil {
			result.Message = "时区改写已跳过：正文数组格式无法识别。"
			return nil, result
		}
	}
	result.Timezone = value(zone, "插件时区规则")
	result.CurrentDate = value(date, "按本次尝试时间及 IANA 时区计算")
	result.Message = "已处理环境时间；出站值请参考 CPA 发送前日志。"
	return updates, result
}

func (e *engine) previewTimezone(out *previewDocument, r record, last requestContext, observed bool, planErr error) {
	if r.Family != "codex" {
		return
	}
	input := unavailableTime("没有最近请求的环境时间观测。")
	e.mu.Lock()
	cached, ok := e.derived.get(last)
	e.mu.Unlock()
	inputKnown := false
	if observed && ok && cached.TimeInput != nil {
		input = *cached.TimeInput
		inputKnown = true
	} else if out.Reference.Available && out.Reference.InboundTime != nil {
		input = *out.Reference.InboundTime
		inputKnown = true
	}
	result := input
	enabled, _ := configurationEnabled(r)
	result.Message = "timezone 未填写，保留请求原有时间。"
	switch {
	case planErr != nil:
		result = unavailableTime("应用依赖无法确认：" + planErr.Error())
	case observed && last.Provider != "codex":
		result = unavailableTime("最近路由不属于 Codex，不应用此渠道的时区配置。")
	case !enabled:
		result.Message = "四个身份字段全部为空，保存后停用 Codex 配置；保留请求原有时间。"
	case r.Timezone != "":
		if loc, err := timezoneLocation(r.Timezone); err == nil {
			result = environmentTime{Available: true, Supported: true, Timezone: value(r.Timezone, "当前草稿的时区目标"),
				CurrentDate: value(time.Now().In(loc).Format("2006-01-02"), "按预览时刻计算；发送时重新计算"),
				Message:     "应用后统一环境时间并补齐缺失字段；这是规则预测，不证明实际出站。"}
			if inputKnown && !input.Supported {
				result = input
				result.Message = "最近请求不能安全改写时间，将保留原文：" + input.Message
			} else if !input.Available {
				result.Message += " 没有可确认的正文输入，具体改写仍取决于请求格式。"
			}
		}
	}
	out.EnvironmentTime = &timezonePreview{Input: input, Result: result}
	missing := unavailableTime("没有最近一次尝试的时区处理结果；缓存可能已淘汰或进程已重启。")
	out.LastTimezoneRewrite = &missing
	if observed && ok && cached.TimeOutput != nil && cached.Attempt == last.Attempts && last.Provider == "codex" {
		out.LastTimezoneRewrite = cached.TimeOutput
	}
	row := headerComparison{Name: "timezone", Record: absent("未填写，不覆盖。"), Native: absent("没有对应的 CPA 原生时区设置。"), Final: result.Timezone}
	if r.Timezone != "" {
		row.Record = value(r.Timezone, "编辑值")
	}
	out.Rows = append(out.Rows, row)
	if enabled && r.Timezone != "" {
		out.NativePlan = append(out.NativePlan, nativePlanRow{Name: "timezone", Method: "插件正文局部改写", Detail: "补齐并同步当前请求正文的环境时间。"})
	}
}
