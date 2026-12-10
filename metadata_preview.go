package main

// Installation IDs share one configured target but may exist independently in
// the header, body turn metadata, and body mirror. Absence is not permission to
// insert a member, and missing observations are not evidence of absence.
func installationValues(input *derivedInput, source string) []headerValue {
	values := make([]headerValue, 3)
	if input == nil {
		for i := range values {
			values[i] = unknown("没有可关联的请求输入，无法确定此位置是否包含 installation_id。")
		}
		return values
	}
	for i, v := range []*string{input.Header.InstallationID, input.Body.InstallationID, input.InstallationMirror} {
		values[i] = absent("此位置未包含 installation_id。")
		if v != nil {
			values[i] = value(*v, source)
		}
	}
	return values
}

func installationComparison(r record, input *derivedInput, inputSource, ua, user, reason string, enabled bool) headerComparison {
	name := turnHeader + ".installation_id"
	row := headerComparison{Name: name, Record: inputValue(r.TurnMetadata, "installation_id"), Native: builtinValue(r.Family, name)}
	inputs := installationValues(input, inputSource)
	var output *derivedInput
	if reason == "" && input != nil {
		m, err := input.metadata()
		if err == nil {
			h, body, rewriteErr := m.rewrite(r.TurnMetadata, enabled, platformOf(ua), user)
			err = rewriteErr
			if err == nil {
				if body == nil {
					body = m.bodyRoot.raw
				}
				var rewritten metadataInput
				// The synthetic projection can be larger than the original request
				// after escaping. Runtime request/output bounds remain unchanged.
				limit := max(maxRewrittenMetadataSize, len(body), len(h.Get(turnHeader)))
				rewritten, err = inspectMetadataSize(h, body, limit)
				if err == nil {
					projected := projectDerived(rewritten)
					output = &projected
				}
			}
		}
		if err != nil {
			reason = err.Error()
		}
	}
	if reason == "" && input == nil {
		reason = "没有可关联的请求输入；匹配的 Codex 客户端仅替换已有成员，未识别调用方会合成整套稳定身份。"
		if !enabled {
			reason = "保存后停用配置，保留请求原值；没有可关联的请求输入。"
		}
	}
	results := installationValues(output, "当前草稿的规则推导；匹配客户端仅作用于已有位置，未识别调用方另合成身份")
	row.Final = absent("参考请求的三个位置均未包含 installation_id；未识别调用方仍会合成。")
	for i, location := range []string{"header", "body_turn_metadata", "body_installation_id"} {
		if reason != "" {
			results[i] = unknown(reason)
		}
		row.Locations = append(row.Locations, locationComparison{Location: location, Input: inputs[i], Final: results[i]})
		if results[i].State != "absent" {
			row.Final = results[i]
		}
	}
	return row
}
