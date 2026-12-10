package main

import (
	"encoding/json"
	"net/http"
	"strings"
)

func (e *engine) modelHeaders(auth http.Header, model string) (map[string]string, string) {
	raw, _, err := e.managementRead(auth, "/v8/management/routing/model-definitions/codex", 8<<20)
	if err != nil {
		return nil, "无法读取所选模型的 override_header，不能确定模型级覆盖。"
	}
	var doc struct {
		Models []struct {
			ID     string `json:"id"`
			Config struct {
				Headers map[string]string `json:"override_header"`
			} `json:"config"`
		} `json:"models"`
	}
	if json.Unmarshal(raw, &doc) != nil || doc.Models == nil {
		return nil, "模型定义格式无法识别。"
	}
	base := strings.SplitN(model, "(", 2)[0]
	out := map[string]string{}
	for _, entry := range doc.Models {
		if entry.ID == base {
			for key, v := range entry.Config.Headers {
				for _, name := range allowedFields["codex"].Headers {
					if strings.EqualFold(key, name) {
						out[name] = v
						break
					}
				}
			}
			return out, ""
		}
	}
	return out, ""
}
