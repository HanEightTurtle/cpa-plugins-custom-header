package main

import "strings"

// This is the minimum host/API baseline, independent of the bundled defaults.
const minimumCPAVersion = "8.1.20"

// A newer CPA can keep using the bundled rules, including across major versions.
// Actual API, config and log validation still determines whether an operation works.
func checkCPAVersion(reported string) (string, error) {
	version := strings.TrimPrefix(strings.TrimSpace(reported), "v")
	if version == "" {
		return "", opError(409, "CPA 未提供版本号，无法确认最低兼容版本 v"+minimumCPAVersion+"。")
	}
	parsed, err := parseVersion(version)
	if err != nil {
		return "", opError(409, "CPA 版本号无法解析，无法确认最低兼容版本 v"+minimumCPAVersion+"。")
	}
	minimum, _ := parseVersion(minimumCPAVersion)
	if compareVersion(parsed, minimum) < 0 {
		return "", opError(409, "当前 CPA 版本低于最低兼容版本 v"+minimumCPAVersion+"。")
	}
	bundled, _ := parseVersion(ruleVersion)
	if compareVersion(parsed, bundled) == 0 {
		return "", nil
	}
	return "当前 CPA 为 v" + version + "；插件继续使用基于 v" + ruleVersion + " 的内置参数与规则，出站值请参考发送前日志。", nil
}
