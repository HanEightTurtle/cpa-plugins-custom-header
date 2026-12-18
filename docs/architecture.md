# 架构级说明

## 插件与 CPA 的边界

插件以 C ABI 动态库方式加载到 CPA 进程内，按 CPA 插件协议注册 schema 12，提供两类表面：

1. **请求生命周期钩子**：在 `request.intercept_before` 采集特征、校验并冻结当前配置副本；在凭证选择后的 `request.intercept_after` 按实际提供者注入受控字段、补造 Codex 元数据、改写环境时间，并记录可关联观测。
2. **管理表面**：CPA Management API 下的 `/v0/management/custom-header/*` 路由和嵌入的 `/v0/resource/plugins/custom-header/settings` 页面；页面可由 CPAMP 以 iframe 加载，鉴权桥只做同源会话转发。

插件不接管 CPA 的模型请求转发、凭证选择、WebSocket 握手或最终出站构造。它通过管理 API 读取 CPA 原生配置并以 ETag / If-Match 写回受控字段；插件自身不保存管理密钥、不转发 Cookie、不跟随重定向。

## 请求与配置主流程

### 模型请求流程

1. CPA 调用 `before` 钩子，读取客户端特征头、正文元数据和调用方范围；按 `User-Agent`/`Originator` 识别 Claude/Codex 家族与客户端类别，拒绝冲突或非法字段。
2. 插件为请求冻结当时的**已应用配置**副本；后续同请求重试沿用该副本，应用配置在请求处理中切换时后续尝试要求重新发起。
3. 命中渠道快照时，`after` 注入受控头与元数据；已知 Codex 客户端只替换已有成员，未识别的非 Codex 调用方在完整 Codex 身份应用后补齐稳定身份字段。Claude 原生信号、辅助请求和 `count_tokens` 跳过 Claude `after` 补充。
4. Codex 环境时间在需要时更新或补入 system/developer/user 文本，日期按请求处理时刻在目标 IANA 时区重新计算；无法安全处理时跳过并保留原文。
5. 插件记录最近请求观测（有界内存缓存）并按需关联 CPA 发送前日志；`injected_attempts` 只统计注入尝试，不代表最终出站值。

### 配置应用流程

1. 用户从历史快照、编辑值或手动输入提交配置；Codex 四字段必须齐全，Claude 字段独立。
2. 预览按来源 key / 渠道最近已完成请求选择参考场景，输出三列对照（编辑值、内置原生值、当前草稿应用预测）、派生字段和发送前日志参考；预览失败不阻塞正常请求。
3. 应用时先写入恢复日志，再通过 CPA 管理 API 写入受控原生字段（Claude 优先原生设置；Codex 使用 `after` 并维护 `disable-codex-cloaking`、清理共享 `header-defaults`）；失败时补偿回滚，外部修改返回冲突。
4. 停用/切换恢复受控字段的原值；崩溃或中断后通过恢复接口按日志回滚或保留，未恢复前模型请求返回 503。

## 组件与模块划分

| 组件 | 源码入口 | 职责 |
| --- | --- | --- |
| 插件生命周期与管理 RPC | `main.go`、`lifecycle.go`、`management.go` | ABI 入口、注册/重配置/关闭、管理路由与请求/响应边界、页面资源 |
| 请求处理与观测 | `engine.go`、`observation.go`、`collection`（`class_observation.go`、`headers.go`） | 请求钩子、冻结配置、采集、最近观测、日志参考、重试关联 |
| 身份与派生规则 | `derived.go`、`identity_plan.go`、`codex_synthesis.go`、`timezone.go`、`title_helper.go`、`metadata.go` | 渠道身份、未识别调用方补齐、workspaces/sandbox/时区、元数据投影 |
| 原生配置与门禁 | `native.go`、`native_apply.go`、`native_defaults.go`、`native_models.go`、`native_rules.go`、`gatekeeper.go`、`cpa_version.go` | CPA 原生字段读写、恢复、版本比较、内置参数来源 |
| 数据存储 | `store.go`、`reference.go` | `custom-header/v1` 数据文件、限额、原子持久化、旧格式拒绝 |
| 管理页面 | `web/` | 三列对照、历史快照、草稿、预览、删除、鉴权桥 |
| 客户端分类 | `classify.go`（规则见 [code/client-classes.md](code/client-classes.md)） | UA/Originator 分类规则与类别行为 |

## 数据归属与信任边界

- CPA 拥有请求、凭证、模型路由和最终出站；插件只保存插件数据文件与插件页面会话，不保存管理密钥、完整提示词、凭据 token 或原始日志。
- 插件数据文件只写当前格式；采集记录和最近请求上下文有每组、全局和文件大小上限；观测缓存只存在内存，重启后需从 CPA 日志恢复可关联参考。
- 页面与 API 通过 CPA Management API/CPAMP 鉴权；页面不直接访问凭证文件，预览所需的凭证配置只在当前预览调用中使用。
- 数据文件与决策日志的写入使用临时文件、同步落盘和原子替换；旧格式或不可读文件保留原样并报告，不自动覆盖。

## 跨模块设计选择

- **不保存第二份 CPA 连接信息**：管理预览直接读取当前 CPA 配置，版本缺失或不兼容时拒绝相关原生操作和预览，不按版本号猜测。
- **不伪造最终结果**：编辑值、应用预测、插件实际处理和 CPA 发送前日志分别展示，任何无法确定的情况显示 `unknown` 或缺失原因。
- **停用优先恢复原值**：停用、切换和恢复都以应用前备份为依据，而不是以内置默认值为恢复目标。
- **有界且可降级**：历史快照、最近请求、观测缓存和日志解析都设上限；采集或链接失败时模型请求继续（原生恢复未完成等安全门禁除外）。
