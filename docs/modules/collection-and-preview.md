# 采集、预览与管理接口

## 职责

本模块负责识别调用方、采集允许的身份字段、保存历史快照和最近请求上下文，以及为管理页面/API 提供预览与日志参考。它不决定最终出站结果。

## 采集与分类

- 家族识别使用客户端特征，不按模型名称猜测；`User-Agent`/`Originator` 识别 Claude、Codex 家族，客户端类别细分见 [客户端分类](../code/client-classes.md)。冲突或非法字段拒绝请求；未知客户端不采集。
- 采集白名单：Claude 为 `User-Agent` 和实际出现且可编辑的 `X-Stainless-*`（排除 `X-Stainless-Async`）；Codex 为 `User-Agent`、`Originator`、`X-Codex-Beta-Features`、元数据 `installation_id` 与正文环境 `timezone`。独立 `Version` 请求头不采集、不展示、不参与原生配置写入。
- 记录 ID 包含调用方 key 的鉴权身份、客户端类型、允许的完整头、Codex 元数据投影和独立时区值；`X-Codex-Turn-Metadata` 只保留 `installation_id`，`sandbox`、workspace、commit hash、turn 字段不进入记录哈希或快照。
- 同一组合再次出现只更新最后请求时间，不从未知/旧记录补字段；每组最近保留 5 份不同内容，相同内容重现提升保留顺序；全局最多 2048 条记录、2048 份最近请求和 10000 个在途快照。
- DSH（`deepseek-harness/…`）没有身份家族，不进入历史快照；只保存一条只读类别观察（UA、会话令牌、规范化 id、上游、模型、结果、尝试次数、应用快照 id），24 小时过期。

## 预览与参考解析

- GET 预览必须指定一种来源：历史记录、启用快照或草稿；返回 `scenario`、`rows`、`reference`、`native_plan`、可选 `native_warnings`、`rewrite_rules` 和 `last_rewrite`。
- 三列对照语义固定：编辑值/记录值为当前提交；`rows.native` 是内置默认值，注明来源版本；`rows.final` 是假设保存草稿的应用预测，不代表实际出站。
- 参考场景优先同一 key、同类客户端最近已完成请求的实际提供者和凭证；纯手动 Codex 使用渠道最新已完成请求，纯手动 Claude 或没有可用请求时使用公共基线。较旧的慢请求不覆盖较新请求，失败请求也可作为参考；有来源 key 时始终限定该 key。
- `installation_id` 按 header、`body_turn_metadata`、`body_installation_id` 三位置展示输入与预测；无法确定时标 `unknown`，不用编辑目标冒充结果。
- 发送前日志参考通过请求 ID 查询 CPA 日志，校验入站特征投影、时间、重试顺序和最后上游凭证；只按 JSON 边界提取声明字段，不保存完整日志/请求正文/凭据。日志未开启、被清理、未落盘、格式不支持或关联失败时显示原因，不伪造历史。
- 页面通过 `/v0/management/custom-header/*` 读取/应用配置；记录列表、状态、预览、删除、停用、门禁、恢复接口定义见 [README.md 的管理 API](../../README.md#管理-api)。提交采用完整替换；批量删除忽略已不存在的 ID，保存失败不发布部分结果。

## 管理页面

- 页面 `/v0/resource/plugins/custom-header/settings` 内嵌于 CPA Manager Plus iframe；同源登录信息只用于向同源 Management API 发送 Bearer，桥接失败回退到 CPA 自带页面。
- 表单支持历史快照填入后编辑、纯手动填写、预览竞态丢弃晚到响应、草稿在切换渠道/自动刷新时保留、删除确认、窄屏和深色布局；删除不影响当前配置和草稿。
- 页面不把预览值当成实际出站；应用前提示非空原生字段将被删除，需要用户确认。

## 验证

- `classify_test.go`、`class_observation_test.go`、`identity_plan_test.go`、`session_derivation_test.go`、`title_helper_test.go`、`metadata_test.go`、`claude_preview_test.go`、`codex_preview_test.go`、`management_test.go` 覆盖分类、哈希、预览、日志参考和 API 边界。
- `tests/bridge.test.cjs`、`tests/ui-smoke.cjs` 与 `PLAYWRIGHT_MODULE`/`PLAYWRIGHT_MCP_ENDPOINT` 浏览器测试覆盖鉴权桥与交互。
- 修改采集字段或预览语义时同步 [code/client-classes.md](../code/client-classes.md)、本文和 README 的“三列对照与发送前日志”等用户说明。
