package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"sort"
	"strings"
)

const snapshotsPerKey = 5

// Source is provenance, not a dependency on the mutable collection. Keeping the
// original record also lets edits retain their route context after eviction.
type configurationSource struct {
	Kind     string  `json:"kind"`
	RecordID string  `json:"record_id,omitempty"`
	Record   *record `json:"record,omitempty"`
}

type configurationDraft struct {
	Family         string            `json:"family"`
	Headers        map[string]string `json:"headers"`
	TurnMetadata   map[string]string `json:"turn_metadata,omitempty"`
	Timezone       string            `json:"timezone,omitempty"`
	SourceRecordID string            `json:"source_record_id,omitempty"`
}

func decodeConfigurationRequest(raw []byte, out any) error {
	if len(raw) > 512<<10 {
		return opError(413, "编辑配置请求过大。")
	}
	object, err := parseObject(raw)
	if err != nil {
		return opError(400, "配置必须是没有重复成员的 JSON 对象。")
	}
	for name, value := range object.values {
		switch name {
		case "headers", "turn_metadata":
			fields, err := parseObject(value)
			if err != nil {
				return opError(400, "字段值必须是没有重复成员的 JSON 对象。")
			}
			for _, v := range fields.values {
				var text string
				if bytes.Equal(bytes.TrimSpace(v), []byte("null")) || json.Unmarshal(v, &text) != nil {
					return opError(400, "配置字段值必须是字符串，清空请使用空字符串或省略该字段。")
				}
			}
		case "record_id", "family", "source_record_id", "timezone":
			var text string
			if bytes.Equal(bytes.TrimSpace(value), []byte("null")) || json.Unmarshal(value, &text) != nil {
				return opError(400, "配置标识必须是字符串。")
			}
		default:
			return opError(400, "未知配置参数。")
		}
	}
	if id, present := object.values["record_id"]; present {
		var text string
		json.Unmarshal(id, &text)
		if text == "" || len(object.values) != 1 {
			return opError(400, "record_id 不能与编辑值同时提交，且不能为空。")
		}
	} else if object.values["family"] == nil || object.values["headers"] == nil && object.values["turn_metadata"] == nil && object.values["timezone"] == nil {
		return opError(400, "请指定渠道并提交完整的编辑值。")
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if decoder.Decode(out) != nil || decoder.Decode(new(any)) != io.EOF {
		return opError(400, "编辑配置格式不正确。")
	}
	return nil
}

func collectedSnapshot(r record) snapshot {
	original := cloneRecord(r)
	return snapshot{Record: cloneRecord(r), Source: &configurationSource{Kind: "snapshot", RecordID: r.ID, Record: &original}}
}

func cloneSource(source *configurationSource) *configurationSource {
	if source == nil {
		return nil
	}
	out := *source
	if source.Record != nil {
		r := cloneRecord(*source.Record)
		out.Record = &r
	}
	return &out
}

func normalizeConfiguration(family string, headers, metadata map[string]string) (map[string]string, map[string]string, error) {
	if !validFamily(family) {
		return nil, nil, opError(400, "未知渠道。")
	}
	seen := map[string]bool{}
	for name, v := range headers {
		canonical := http.CanonicalHeaderKey(name)
		if !allowedHeader(family, name) || seen[canonical] {
			return nil, nil, opError(400, "存在不支持或重复的特征头："+name)
		}
		seen[canonical] = true
		if strings.IndexFunc(v, func(r rune) bool { return r < 32 || r == 127 }) >= 0 {
			return nil, nil, opError(400, "特征头不能包含换行或控制字符。")
		}
	}
	h, err := filterHeaderValues(family, httpHeaders(headers))
	if err != nil {
		return nil, nil, opError(400, "特征头格式或长度不正确："+err.Error())
	}
	if !validProjection(metadata, family) {
		return nil, nil, opError(400, "元数据仅支持 Codex installation_id，且必须符合长度与字符限制。")
	}
	m := map[string]string{}
	for name, v := range metadata {
		if v = strings.TrimSpace(v); v != "" {
			m[name] = v
		}
	}
	return h, m, nil
}

// Captured records may be incomplete. Only an applied Codex identity must be
// complete. An empty configuration disables either channel.
func configurationEnabled(r record) (bool, error) {
	if r.Family != "codex" {
		for _, v := range r.Headers {
			if strings.TrimSpace(v) != "" {
				return true, nil
			}
		}
		return false, nil
	}
	missing := []string{}
	for _, name := range allowedFields["codex"].Headers {
		if strings.TrimSpace(r.Headers[name]) == "" {
			missing = append(missing, name)
		}
	}
	if strings.TrimSpace(r.TurnMetadata["installation_id"]) == "" {
		missing = append(missing, turnHeader+".installation_id")
	}
	switch len(missing) {
	case 0:
		return true, nil
	case 4:
		return false, nil
	default:
		return false, opError(400, "Codex 四个身份字段须同时填写或全部清空；缺少："+strings.Join(missing, "、")+"。")
	}
}

func prepareConfiguration(doc document, draft configurationDraft) (snapshot, error) {
	h, m, err := normalizeConfiguration(draft.Family, draft.Headers, draft.TurnMetadata)
	if err != nil {
		return snapshot{}, err
	}
	zone, err := normalizeTimezone(draft.Family, draft.Timezone)
	if err != nil {
		return snapshot{}, err
	}
	r := record{Family: draft.Family, Headers: h, TurnMetadata: m, Timezone: zone}
	if _, err := configurationEnabled(r); err != nil {
		return snapshot{}, err
	}
	source := &configurationSource{Kind: "manual"}
	if id := draft.SourceRecordID; id != "" {
		if !validID(id) {
			return snapshot{}, opError(400, "来源快照标识不合法。")
		}
		source = &configurationSource{Kind: "edited", RecordID: id}
		if original, ok := doc.Records[id]; ok {
			source.Record = &original
		} else if current := doc.Applied[draft.Family].Source; current != nil && current.RecordID == id {
			source = cloneSource(current)
		}
		if original := source.Record; original != nil {
			if original.Family != draft.Family {
				return snapshot{}, opError(400, "来源快照与目标渠道不匹配。")
			}
			r.CallerID, r.KeyLabel = original.CallerID, original.KeyLabel
			r.FirstSeen, r.LastSeen = original.FirstSeen, original.LastSeen
			source.Kind = "edited"
			if featureRecordID(r.CallerID, r.Family, h, m, zone) == original.ID {
				source.Kind = "snapshot"
			}
		}
	}
	r.ID = featureRecordID(r.CallerID, r.Family, h, m, zone)
	return snapshot{Record: r, Source: cloneSource(source)}, nil
}

func validateConfiguration(s snapshot) error {
	r := s.Record
	h, err := filterHeaderValues(r.Family, httpHeaders(r.Headers))
	zone, zoneErr := normalizeTimezone(r.Family, r.Timezone)
	if err != nil || zoneErr != nil || zone != r.Timezone || !validProjection(r.TurnMetadata, r.Family) || len(h) != len(r.Headers) || r.ID != featureRecordID(r.CallerID, r.Family, h, r.TurnMetadata, r.Timezone) {
		return errors.New("invalid applied values")
	}
	if r.CallerID != "" && !validID(r.CallerID) {
		return errors.New("invalid applied caller")
	}
	source := s.Source
	if source == nil {
		return errors.New("missing configuration source")
	}
	switch source.Kind {
	case "manual":
		if source.RecordID != "" || source.Record != nil || r.CallerID != "" {
			return errors.New("invalid manual source")
		}
	case "snapshot", "edited":
		if !validID(source.RecordID) || source.Kind == "snapshot" && source.Record == nil {
			return errors.New("invalid snapshot source")
		}
		if original := source.Record; original != nil {
			if err := validateCollectedRecord(*original); err != nil {
				return err
			}
			if original.ID != source.RecordID || original.CallerID != r.CallerID || original.Family != r.Family || original.KeyLabel != r.KeyLabel || original.FirstSeen != r.FirstSeen || original.LastSeen != r.LastSeen || (source.Kind == "snapshot") != (original.ID == r.ID) {
				return errors.New("inconsistent configuration source")
			}
		} else if r.CallerID != "" {
			return errors.New("missing original source record")
		}
	default:
		return errors.New("unknown configuration source")
	}
	if r.CallerID == "" && (r.KeyLabel != "" || !r.FirstSeen.IsZero() || !r.LastSeen.IsZero()) {
		return errors.New("manual configuration has collection identity")
	}
	return nil
}

func validateCollectedRecord(r record) error {
	zone, zoneErr := normalizeTimezone(r.Family, r.Timezone)
	if zoneErr != nil || zone != r.Timezone || !validID(r.CallerID) || !validFamily(r.Family) || !validProjection(r.TurnMetadata, r.Family) || r.ID != featureRecordID(r.CallerID, r.Family, r.Headers, r.TurnMetadata, r.Timezone) {
		return errors.New("invalid record identity")
	}
	h, err := filterHeaderValues(r.Family, httpHeaders(r.Headers))
	if err != nil || r.Family != "claude" && len(h) == 0 || len(h) != len(r.Headers) || featureRecordID(r.CallerID, r.Family, h, r.TurnMetadata, r.Timezone) != r.ID {
		return errors.New("invalid stored headers")
	}
	if len(r.KeyLabel) > 80 || strings.ContainsAny(r.KeyLabel, "\r\n") || r.FirstSeen.IsZero() || r.LastSeen.Before(r.FirstSeen) {
		return errors.New("invalid collection metadata")
	}
	return nil
}

func newestFirst(a, b record) bool {
	if a.LastSeen.Equal(b.LastSeen) {
		return a.ID < b.ID
	}
	return a.LastSeen.After(b.LastSeen)
}

// A group is caller identity + client family, never the masked display label.
func trimRecordGroup(records map[string]record, caller, family string, limit int) {
	group := []record{}
	for _, r := range records {
		if r.CallerID == caller && r.Family == family {
			group = append(group, r)
		}
	}
	sort.Slice(group, func(i, j int) bool { return newestFirst(group[i], group[j]) })
	for i := limit; i < len(group); i++ {
		delete(records, group[i].ID)
	}
}
