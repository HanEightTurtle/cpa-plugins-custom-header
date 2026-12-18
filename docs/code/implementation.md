# 代码级实现与不变量

## 源码地图

| 文件 | 作用 |
| --- | --- |
| `main.go` | C ABI 边界、插件版本/元数据、方法分发与注册/重配置/关闭 |
| `engine.go` | `before`/`after` 请求钩子、冻结配置、重试/WebSocket 关联、观测写入 |
| `observation.go`、`class_observation.go`、`headers.go`、`classify.go` | 请求观测、头白名单、客户端家族与类别识别 |
| `derived.go`、`identity_plan.go`、`codex_synthesis.go`、`timezone.go`、`title_helper.go`、`metadata.go` | 身份推导、非配套调用方补齐、环境时间与元数据投影 |
| `configuration.go`、`store.go`、`reference.go` | 配置模型、`custom-header/v1` 数据文件、采集记录与最近请求存储 |
| `native.go`、`native_apply.go`、`native_defaults.go`、`native_models.go`、`native_rules.go`、`cpa_version.go`、`gatekeeper.go` | CPA 原生读取/写入、恢复日志、内置参数与版本门禁 |
| `lifecycle.go`、`management.go`、`native.go`（预览）、`reference.go`（日志参考） | 生命周期事务、管理路由、预览与日志参考 |
| `web/app.js`、`web/bridge.js`、`web/index.html` | 内嵌管理界面与鉴权桥 |

## 必须保持的不变量

- 客户端 `Class` 不参与记录哈希；必须在 family 早退前写入 `pendingRequest.Class`，否则未识别调用方在 `after` 读不到类别。
- `recordID` 只包含鉴权身份、客户端类型、允许头、Codex 元数据投影和独立时区（不含 class、sandbox、workspace、commit、turn）。
- `after` 的 Codex 身份/元数据改写与 Claude 原生跳过条件分开判断；`needsCodexFill` 在现有类别下与旧行为等价。
- 受控原生字段只写明确叶字段，不修改 API-key `headers` 或认证文件；恢复目标以应用前备份为准。
- 原生写入失败后先回滚再报告；回滚失败或恢复日志未完成时，模型请求返回 503，不能静默降级为 `after`。
- 环境时间改写只更新 system/developer/user 文本中的环境块，保留其他正文、数字表示和未知元数据；`sandbox_mode` 不进入管理范围。
- 数据写入失败不回滚已成功的模型请求，但保留内存数据并重试；旧格式不自动改写。

## 测试触点

- 单元：`classify_test.go`、`class_observation_test.go`、`identity_plan_test.go`、`derived_test.go`、`configuration_test.go`、`store_test.go`、`gatekeeper_test.go`、`cpa_version_test.go`、`timezone_test.go`、`title_helper_test.go`、`metadata_test.go`、`native_test.go`、`native_apply_test.go`、`lifecycle_test.go`、`management_test.go`。
- 协议/集成：`engine_test.go`、`semantics_test.go`、`reference_test.go`、`integration_test.go`、`integration_lifecycle_test.go`、`integration_ownership_test.go`。
- 前端：`tests/bridge.test.cjs`、`tests/ui-smoke.cjs`，以及需要真实浏览器的 Playwright smoke。
- 改动涉及 CPA 宿主契约时，用官方 v8.1.31（及需要时的最低基线 v8.1.20）运行 `make integration CPA_BIN=...`。
