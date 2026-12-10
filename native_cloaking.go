package main

func (s ruleScope) cloakingDisabled() bool {
	disabled, _ := boolSetting(s.settings(), "disable-codex-cloaking")
	if b, ok := boolSetting(s.entry, "disable-codex-cloaking", "disable_codex_cloaking"); ok {
		disabled = b
	}
	if b, ok := boolSetting(object(s.entry["attributes"]), "disable_codex_cloaking"); ok {
		disabled = b
	}
	return disabled
}
