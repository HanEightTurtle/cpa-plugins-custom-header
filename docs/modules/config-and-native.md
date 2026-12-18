# 配置、原生写入与门禁

## 职责

本模块负责把编辑值/历史快照变成活动配置，按渠道写入 CPA 原生字段，维护版本门禁和中断恢复；不负责采集和页面展示。

## 当前行为

- 应用配置按渠道 `claude` / `codex` 唯一保存；`kind` 区分 `snapshot`、`edited`、`manual`，有来源时保留 `source_record_id` 和可用的原始记录副本。
- Claude 字段独立填写，全部清空后保存等同停用；Codex 的 `User-Agent`、`Originator`、`X-Codex-Beta-Features`、`installation_id` 四项必须齐全，部分填写返回 400 且不修改配置。
- 编辑值提交采用完整替换，不是增量合并；空 `headers` 等同对应渠道停用。`timezone` 是可选 IANA 名称，最多 128 字节，不接受 `Local`，需在完整 Codex 身份应用时生效。
- Codex 应用不写 `oauth.providers.codex.header-defaults`；应用或切换时删除已有非空 `user-agent` / `beta-features` 并在预览返回 `native_warnings`；停用或切换时恢复原值。写入 `upstream.codex.disable-codex-cloaking` 及配置中已有 API-key 的对应开关，阻止 CPA 内置伪装改写 UA / Originator。
- 派生字段（`workspaces`、`sandbox`）只在完整 Codex 身份应用后改写：`sandbox` 已有 `none` 保留，否则按目标 OS 映射（Windows `windows_sandbox`、Linux `seccomp`、macOS `seatbelt`）；缺少目标 UA 时需 OS 的改写返回 422，仅保留 `none` 不需要 OS。`sandbox_mode` 不采集、不校验、不改写。
- 环境时区更新/补入 `timezone` 与 `current_date`，只扫描 `instructions`、`system`、字符串 `input` 以及 system/developer/user 文本；不修改 assistant、工具输出或工具定义；环境正文上限 16 MiB、候选文本最多 512 项，无法安全识别时跳过。
- CPP/CPA 最低版本通过 `gatekeeper` 按原始客户端 UA 的 SemVer 比较（发布版参与排序、构建元数据忽略）；Codex Desktop 取 `User-Agent` 开头 `Codex Desktop/…` 的内核版本。缺失/不可解析/重复 UA 拒绝，独立 `Version` 请求头不参与。
- 兼容基线：最低 CPA v8.1.20 / schema 12；SDK 与内置参数来源 v8.1.31，规则来源版本记录在 `native_defaults.go`。v8.1.31 的 schema 16 与可选 ABI 2 入口未启用，插件继续按 ABI 1 完整正文接收请求。版本与规则来源不一致时只提示，不拒绝预览/应用/恢复/发送前日志；实际不兼容时正常报错。

## 失败与恢复语义

- 原生写入使用 ETag / If-Match；受控字段被外部修改返回 409 冲突，不覆盖外部值。中途失败尝试补偿回滚；回滚失败或日志残留时 `recovery_required`，模型请求返回 503 直到恢复。
- 恢复时目标 API-key 已删除或轮换的字段备份标记失效并丢弃，不阻塞其他恢复；无待恢复内容的 `/recover` 直接成功。
- 旧数据文件拒绝载入，保留原文件并在 `/status` 报告原因；不自动迁移或删除。
- 数据保护或恢复未完成返回 503；参数无效 400；来源不存在 404；原生接口不可用 502。

## 验证

- `native_test.go`、`native_apply_test.go`、`lifecycle_test.go`、`gatekeeper_test.go`、`timezone_test.go`、`configuration_test.go` 覆盖字段归属、ETag 冲突、补偿恢复、版本拒绝和时区改写。
- `integration_test.go`、`integration_lifecycle_test.go` 在隔离官方 CPA 上验证 HTTP/SSE/WS 的实际行为、凭证头优先级、原生清理与恢复。
- 修改配置字段或默认值时同步 [README.md](../../README.md)、[project.md](../project.md) 和对应测试；用户级字段说明以 README 为准。
