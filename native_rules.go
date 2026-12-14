package main

import (
	"strconv"
	"strings"
)

var defaultFields = map[string]string{"User-Agent": "user-agent", "X-Stainless-Package-Version": "package-version", "X-Stainless-Runtime-Version": "runtime-version", "X-Stainless-Os": "os", "X-Stainless-Arch": "arch", "X-Stainless-Timeout": "timeout", "X-Codex-Beta-Features": "beta-features"}

type ruleScope struct {
	family       string
	cpaVersion   string
	doc          map[string]any
	entry        map[string]any
	last         requestContext
	observed     bool
	configKey    bool
	apiKey       bool
	kindUnknown  bool
	websocket    bool
	entryKnown   bool
	modelHeaders map[string]string
	modelError   string
}

func (s ruleScope) settings() map[string]any {
	base := object(nestedValue(s.doc, "upstream", s.family))
	if !s.apiKey {
		base = mergeObjects(base, object(nestedValue(s.doc, "oauth", "providers", s.family)))
	}
	return base
}
func (s ruleScope) defaultValue(name, fallback string) headerValue {
	field := defaultFields[name]
	if field != "" {
		if text := textAt(s.settings(), "header-defaults", field); text != "" {
			return checkedValue(text, "CPA header-defaults."+field)
		}
	}
	if fallback == "" {
		return absent("原生不设置此字段")
	}
	return value(fallback, "CPA "+ruleVersion+" 内置默认值")
}
func checkedValue(text, source string) headerValue {
	if len(text) > 1024 || strings.IndexFunc(text, func(r rune) bool { return r < 32 || r == 127 }) >= 0 {
		return unknown("配置值超出可展示的特征头范围。")
	}
	if strings.Contains(text, "$") {
		return unknown("此配置包含动态变量，取值依赖当次请求：" + source)
	}
	return value(strings.TrimSpace(text), source)
}
func (s ruleScope) override(name string) (headerValue, bool) {
	var found headerValue
	count := 0
	for key, v := range object(s.entry["headers"]) {
		if strings.EqualFold(key, name) {
			if text, ok := v.(string); ok {
				if strings.TrimSpace(text) == "" {
					continue
				}
				found = checkedValue(text, "所选凭证 headers")
				count++
			}
		}
	}
	for key, v := range object(s.entry["attributes"]) {
		if strings.EqualFold(key, "header:"+name) {
			if text, ok := v.(string); ok {
				if strings.TrimSpace(text) == "" {
					continue
				}
				found = checkedValue(text, "所选凭证 headers")
				count++
			}
		}
	}
	if count > 1 {
		return unknown("所选凭证存在重复的同名头配置。"), true
	}
	return found, count == 1
}
func boolSetting(root map[string]any, names ...string) (bool, bool) {
	for _, name := range names {
		if b, ok := boolAt(root, name); ok {
			return b, true
		}
		if text := textAt(root, name); text != "" {
			if b, err := strconv.ParseBool(text); err == nil {
				return b, true
			}
		}
	}
	return false, false
}
func (s ruleScope) resolve(name string, headers map[string]string) (headerValue, headerValue) {
	input := cloneHeaders(s.last.Headers)
	if s.family != "claude" || !s.last.ClaudeNativePossible && !s.last.ClaudeProtected {
		for key, val := range headers {
			input[key] = val
		}
	}
	var native, final headerValue
	if s.family == "codex" {
		native, final = s.codex(name, input)
	} else {
		native, final = s.claude(name, input)
	}
	if _, supplied := headers[name]; !supplied && final.State == "value" && (final.Source == "采集记录" || final.Source == "应用记录") {
		final.Source = "最近请求入站值（快照未覆盖）"
	}
	if s.observed && !s.entryKnown {
		final = unknown("未能读取最近路由对应的凭证配置，无法计算其独立覆盖。")
		native = final
	}
	if s.family == "codex" && s.observed {
		if s.modelError != "" {
			final = unknown(s.modelError)
		}
		if text, ok := s.modelHeaders[name]; ok {
			native = checkedValue(text, "models.json override_header")
			final = native
		}
	}
	return native, final
}
func (s ruleScope) codex(name string, headers map[string]string) (headerValue, headerValue) {
	native := absent("原生不设置此字段")
	final := inputValue(headers, name)
	final.Source = "应用记录"
	if final.State == "absent" {
		final = absent("预测结果不包含此字段")
	}
	switch name {
	case "User-Agent":
		if !s.apiKey {
			native = s.defaultValue(name, codexDefaultUA)
		} else if !s.websocket {
			native = value(codexDefaultUA, "CPA "+ruleVersion+" 内置默认值")
		}
		if native.State == "unknown" || strings.HasPrefix(native.Source, "CPA header-defaults") || final.State == "absent" {
			final = native
		}
	case "Originator":
		if !s.apiKey {
			native = value(codexDefaultOriginator, "CPA "+ruleVersion+" 内置默认值")
			if final.State == "absent" {
				final = native
			}
		}
	case "X-Codex-Beta-Features":
		if s.websocket && !s.apiKey {
			native = s.defaultValue(name, "")
			if final.State == "absent" {
				final = native
				if native.State == "value" {
					final = unknown("该默认值仅用于 WebSocket 握手；需要确认本次是否回退 HTTP 或复用已有连接。")
				}
			}
		}
	}
	if override, ok := s.override(name); ok {
		native, final = override, override
	}
	if !s.cloakingDisabled() {
		if name == "User-Agent" {
			native = value(codexDefaultUA, "CPA "+ruleVersion+" 自动伪装默认值")
			final = native
		}
		if name == "Originator" {
			native = value(codexDefaultOriginator, "CPA "+ruleVersion+" 自动伪装默认值")
			final = native
		}
	}
	if siwc, _ := boolSetting(s.entry, "use_siwc"); siwc {
		native = unknown("所选凭证使用 SIWC，需使用该执行路径的身份和平台信息。")
		final = native
	}
	if s.kindUnknown {
		// The OAuth/global header-defaults overlay and the API-key path may
		// produce different values for these fields, so neither is predicted
		// while the credential's kind is unconfirmed.
		if _, overridden := s.override(name); !overridden && (name == "User-Agent" || name == "Originator" || name == "X-Codex-Beta-Features") {
			native = unknown("未能确认所选文件凭证的 OAuth／API-key 类别，无法确定 CPA 的 OAuth 默认值是否适用。")
			final = native
		}
	}
	return native, final
}
func (s ruleScope) claude(name string, headers map[string]string) (headerValue, headerValue) {
	native := s.defaultValue(name, claudeDefaults[name])
	final := native
	attrs := mergeObjects(s.entry, object(s.entry["attributes"]))
	profile := textAt(attrs, "fingerprint_profile")
	if profile == "" {
		profile = textAt(s.entry, "fingerprint-profile")
	}
	token := textAt(attrs, "api_key")
	if token == "" {
		token = textAt(s.entry, "api-key")
	}
	if token == "" {
		token = textAt(s.entry, "access_token")
	}
	profile = strings.ToLower(profile)
	profileCLI := !s.observed || profile == "claude-code-cli" || profile == "oauth-cli" || strings.Contains(token, "sk-ant-oat")

	keyCloak := object(s.entry["cloak"])
	explicitMode := strings.ToLower(textAt(keyCloak, "mode"))
	if explicitMode == "" {
		explicitMode = strings.ToLower(textAt(attrs, "cloak_mode"))
	}
	uncloak := !profileCLI && (explicitMode == "never" || explicitMode == "uncloak")
	strict, _ := boolSetting(attrs, "cloak_strict_mode")
	cache, _ := boolSetting(attrs, "cloak_cache_user_id")
	configured := keyCloak != nil || explicitMode != "" || strict || cache ||
		textAt(attrs, "cloak_sensitive_words") != "" || textAt(attrs, "cloak_entrypoint") != "" ||
		textAt(attrs, "cloak_system_prompt_prefix") != "" || textAt(attrs, "cloak_cache_ttl") != ""
	mode := explicitMode
	if mode == "" {
		mode = "auto"
		if disabled, _ := boolSetting(s.settings(), "disable-claude-cloak-mode"); disabled {
			mode = "never"
		}
	}
	cloak := profileCLI || configured
	switch mode {
	case "always":
		cloak = true
	case "never", "uncloak":
		cloak = false
	}
	cli := profileCLI || cloak
	incoming := inputValue(headers, name)
	switch {
	case uncloak:
		native = absent("原生 uncloak 不设置此字段")
		final = absent("uncloak 移除此客户端特征头")
		if name == "User-Agent" {
			native = value("CLIProxyAPI/"+s.cpaVersion, "CPA uncloak 身份")
			final = native
			if ua := strings.ToLower(incoming.Value); ua != "" && !strings.HasPrefix(ua, "claude-cli/") && !strings.HasPrefix(ua, "claude-code/") {
				final = incoming
			}
		}
	case s.observed && !cli && !s.last.ClaudeNativePossible:
		native = absent("此凭证使用客户端原有特征，不设置指纹默认值")
		final = incoming
		if name == "User-Agent" {
			native = value("CLIProxyAPI/"+s.cpaVersion, "缺少客户端 User-Agent 时的原生默认值")
			if incoming.State == "absent" {
				final = native
			}
		}
	case s.observed && s.last.ClaudeNativePossible:
		// CPA's complete detector also reads body shape and cached device profiles.
		// Do not equate our family recognition with CPA's native-client confirmation.
		stable, _ := boolAt(s.settings(), "header-defaults", "stabilize-device-profile")
		platform := name == "X-Stainless-Os" || name == "X-Stainless-Arch"
		device := platform || name == "User-Agent" || name == "X-Stainless-Package-Version" || name == "X-Stainless-Runtime-Version"
		if mode == "never" && device {
			// Confirmed native requests under never bypass device-cache pinning.
			// Their headers are validated against configured defaults, while
			// plausible newer software versions remain caller-owned.
			// X-App alone cannot confirm the native-client path.
			final = unknown("never 模式下已确认的原生客户端可保留通过 CPA 校验的自身指纹，并跳过设备缓存固定；校验采用配置基线。需要请求正文确认。")
		} else if stable && device {
			final = unknown("需要 CPA 已确认的原生客户端状态及该凭证缓存的设备指纹。")
		} else if name == "X-Stainless-Package-Version" || name == "X-Stainless-Runtime-Version" {
			if !cli && incoming.Value != native.Value {
				final = unknown("需要 CPA 对请求正文的原生客户端识别结果；确认后采用指纹基线，否则透传记录。")
			} else if incoming.State == "value" && incoming.Value != native.Value {
				final = unknown("已确认的原生客户端可保留通过 CPA 校验的较新软件版本；需要请求正文确认。")
			}
		} else if incoming.State == "value" && incoming.Value != native.Value {
			final = unknown("需要 CPA 对请求正文的原生客户端识别结果，才能确定透传值或指纹基线。")
		} else if incoming.State == "absent" {
			if !cli {
				final = unknown("需要 CPA 的原生客户端识别结果，才能确定是否补充该头。")
			} else if platform {
				// ApplyClaudeLegacyDeviceHeaders fills missing native OS/Arch
				// from the CPA host platform. The plugin only has a native-client hint.
				final = unknown("需要 CPA 的原生客户端识别结果；入站缺失时可能使用 CPA 运行平台或配置基线。")
			}
		}
	}
	if s.observed && s.last.ClaudeProtected && !s.last.ClaudeNativePossible && cli {
		final = unknown("该路由不使用插件请求头补充；辅助请求的原生头以发送前日志为准。")
	}
	if s.observed {
		_, wordsList := attrs["cloak_sensitive_words"].([]any)
		transforms := wordsList || attrs["cloak_sensitive_words_replace"] != nil || attrs["cloak_sensitive_patterns_replace"] != nil
		// Home mode is runtime-only; transform validation can also change auto cloaking.
		if object(nestedValue(s.entry, "credential_options", "cloak")) != nil {
			native = unknown("凭证包含 Home cloak 设置，但管理 API 不提供 Home 运行状态；请以发送前日志为准。")
			final = native
		} else if !cli && mode == "auto" && transforms {
			native = unknown("凭证包含文本替换或列表形式的 cloak 规则；是否启用指纹伪装取决于 CPA 的规则校验，请以发送前日志为准。")
			final = native
		}
	}
	if name == "User-Agent" && cloak && final.State == "value" {
		entrypoint := s.cloakEntrypoint(attrs)
		if entrypoint != "" && claudeUAEntrypoint(final.Value) != entrypoint {
			final = unknown("CPA " + ruleVersion + " 配置了 cloak 入口点 " + entrypoint + "，会改写伪装请求的 User-Agent；需要确认请求是否被判定为原生客户端。")
		}
	}
	if override, ok := s.override(name); ok {
		native, final = override, override
	}
	return native, final
}

// cloakEntrypoint resolves the baseline cloak entrypoint with the same
// per-credential-over-global precedence CPA applies.
func (s ruleScope) cloakEntrypoint(attrs map[string]any) string {
	for _, entrypoint := range []string{textAt(s.entry, "cloak", "entrypoint"), textAt(attrs, "cloak_entrypoint"), textAt(s.settings(), "cloak", "entrypoint")} {
		if entrypoint != "" {
			switch entrypoint = strings.ToLower(entrypoint); entrypoint {
			case "cli", "sdk-cli":
				return entrypoint
			default:
				return ""
			}
		}
	}
	return ""
}

// claudeUAEntrypoint mirrors CPA's User-Agent entrypoint parsing: the parenthesized
// comment must start with "external" and its second comma-separated field is the
// entrypoint.
func claudeUAEntrypoint(userAgent string) string {
	userAgent = strings.TrimSpace(userAgent)
	_, comment, ok := strings.Cut(userAgent, "(")
	if !ok {
		return ""
	}
	inner, _, ok := strings.Cut(comment, ")")
	if !ok {
		return ""
	}
	fields := strings.Split(inner, ",")
	if len(fields) < 2 || !strings.EqualFold(strings.TrimSpace(fields[0]), "external") {
		return ""
	}
	return strings.TrimSpace(fields[1])
}
