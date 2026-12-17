# 客户端分类（UA）

本文是“按客户端类别差异化”的设计说明与实现知识清单。当前版本只按入站 `User-Agent` 分类，不做防伪；以后需要校验时，在网关前增加一层 UA 与字段校验，插件本身不承担该职责。

状态：P1、P2、P1.5、P3-lite、标题辅助请求与管理界面改版已实现（`classify.go`、`identity_plan.go`、`class_observation.go`、`session_derivation.go`、`title_helper.go`、成员分组过滤与测试）。

## 1. 目标与边界

目标：让插件知道“谁在调用”，据此决定：

1. 是否信任调用方自带的官方身份字段；
2. 是否为其补造缺失的 Codex 身份成员；
3. 预览、日志和后续快照按类别展示。

非目标（自用标准，刻意不做）：

- 不引入用于调用方分类的 hop-local 提示头（标题辅助请求的 `X-Dsh-Request-Purpose` 仅用于区分辅助调用，不参与分类）；不按 API key 绑定类别，不做 UA 防伪；
- 不按类别拆分应用身份，`Applied` 仍按渠道（`claude` / `codex`）唯一；
- 不在 CPA 侧推断 DSH 的子代理树或根会话；
- 不改变现有 Codex/Claude 身份应用与原生配置写入的语义。

## 2. 术语

| 概念 | 含义 | 是否随类别变化 |
| --- | --- | --- |
| Family | 要冒充的身份集：`claude` / `codex` | 否，由渠道决定 |
| ClientClass | 谁在调用：`codex-tui` / `dsh` / …（本文新增） | 是 |
| Flavor | 冒充身份的风味：`tui` / `desktop` / `hapi` | 否，来自应用快照 UA |
| Applied | 渠道级身份快照；`after` 对 **所有** 该渠道请求应用 | 否 |

关键区分：`codexFlavor` 取的是**应用快照改写后的 UA**（`engine.go:393-398`），不是调用方 UA。调用方类别只影响“元数据是否补造”，不影响 UA/Originator/Beta 的应用值。

## 3. 现状与耦合

- `familyOf` 只有 `claude` / `codex` 二值（`headers.go:70`），未知调用方和第三方客户端无法区分。
- `after` 用 `pending.Context.Family != "codex"` 判定补造（`engine.go:411-413`），所有未知调用方共用一条路径。
- `codexFlavor` 从应用快照 UA 推 tui/desktop/hapi（`codex_synthesis.go:318`），与调用方类别无关。
- 捕获被 family 卡住：`allowedFields[family]` + `filterHeaders`（`headers.go:19`、`headers.go:106`）。
- `record` 与 `requestContext` 没有类别字段（`engine.go:51`、`observation.go:11`）。
- 未知调用方在 `before` 的 `family == ""` 处早退（`engine.go:244-246`），`pending.Context` 保持零值；`after` 目前依赖这个零值表示“非 Codex”。

## 4. UA 事实表

分类以 UA 前缀为准；Originator 只在 UA 缺失时兜底。

| ClientClass | UA 前缀 | 样例 | 来源 / 备注 |
| --- | --- | --- | --- |
| `claude-code` | `claude-cli/`、`claude-code/` | `claude-cli/2.1.321 (external, cli)` | 仓库内置默认值；含 Claude Desktop 的 Code 模式 |
| `codex-tui` | `codex_cli_rs/`、`codex-tui/`、`codex-cli/` | `codex_cli_rs/0.175.0 (Darwin 25.0.0; arm64) iTerm.app/3.6.11` | Codex 默认 originator 为 `codex_cli_rs`（`codex-rs/login/src/auth/default_client.rs:152`） |
| `codex-exec` | `codex_exec/`、`codex-exec/` | `codex_exec/0.175.0 (...)` | `exec` 将 originator 设为 `codex_exec`（`codex-rs/exec/src/lib.rs:303`） |
| `codex-desktop` | `codex_desktop/`、`codex-desktop/`、`codex desktop/` | `codex_desktop/<ver> (...)` | 客户端名 `Codex Desktop` |
| `codex-vscode` | `codex_vscode/` | `codex_vscode/<ver> (...)` | VS Code 扩展 |
| `codex-atlas` | `codex_atlas/`、`codex_chatgpt_desktop/` | `codex_atlas/<ver> (...)` | first-party chat 入口 |
| `hapi` | `hapi/` | `hapi/0.175.0 (...)` | 基于官方 Codex 客户端的补丁版；UA 以自身产品名开头 |
| `dsh` | `deepseek-harness/` | `deepseek-harness/0.2.2-rc.5 (+https://github.com/deepseek-ai/deepseek-harness)` | DSH 强制注入（`dsh-llm/src/attribution.ts`）；可带 `DSH_USER_AGENT_SUFFIX` |
| `unknown` | 其他 | — | 保持当前行为 |

Codex UA 的构造是 `<originator>/<ver> (<OS> <ver>; <arch>) <terminal UA>`；`familyOf` 现有的前缀表（`headers.go:76`）缺 `codex_exec/`（下划线）、`codex_atlas/`、`codex_chatgpt_desktop/`，按 UA 分类时需要补齐。

DSH 的 UA 由两部分保证：`product/version (+url)`，以及可选的启动后缀。版本来自 DSH 包元数据，升级会变；分类只看前缀，若以后要卡最低版本，按 `gatekeeper` 的方式解析 `/` 后的版本（`0.2.2-rc.5` 这类预发布版本可以被现有 `parseVersion` 解析）。

## 5. 分类规则（P1）

```go
type clientClass string

const (
	classUnknown      clientClass = "unknown"
	classClaudeCode   clientClass = "claude-code"
	classCodexTUI     clientClass = "codex-tui"
	classCodexExec    clientClass = "codex-exec"
	classCodexDesktop clientClass = "codex-desktop"
	classCodexVSCode  clientClass = "codex-vscode"
	classCodexAtlas   clientClass = "codex-atlas"
	classHAPI         clientClass = "hapi"
	classDSH          clientClass = "dsh"
)

// classify 只看调用方证据，不影响 identifyFamily 的 family/冲突判定。
func classify(headers http.Header) clientClass
```

规则：

1. 有序前缀表，first match wins；`hapi`、`codex_desktop` 等具体项排在通用 `codex` 之前。
2. UA 为主；UA 为空或无法匹配时用 `Originator` 兜底（`codex_` 前缀 → codex 类，`hapi` → hapi）。
3. 空值或无法识别 → `unknown`。
4. 混合身份（UA 与 Originator 指向不同 family）仍由 `identifyFamily` 拒绝（`gatekeeper.go:122`）；`classify` 不改变该判定。
5. **不要把 `dsh` 加进 `familyOf`**。`gatekeeper.check` 的 `minimum` 只区分 codex 与非 codex（`gatekeeper.go:141-145`），新增 family 会让 DSH 误用 Claude 最低版本；`Applied` 也会多出一个无意义的渠道。

`needsCodexFill` 在 P1 与现状严格等价：

```go
func (c clientClass) needsCodexFill() bool { return c.family() != "codex" }
```

其中 `family()` 对 `dsh` / `unknown` 返回空串。这样 P1 的线上结果不变；P2 再讨论“官方 Claude 误落到 codex 渠道”是否需要区别处理。

## 6. 存储与上下文

- **class 不参与 `recordID`**（`featureRecordID`，`timezone.go:68`）。它是 UA 的派生值，写进哈希只会打散已有记录。
- `pendingRequest` 增加 `Class clientClass`（`engine.go:77`），**必须在 `identifyFamily` 之前写入**（`engine.go:240` 之前）。否则未知调用方在 `family == ""` 早退后，`after` 读不到类别。
- `requestContext` 增加 `Class`（`observation.go:11`），只在已识别 family（会持久化的路径）里赋值；`validateContext`（`observation.go:61`）对空值宽容。
- 以后要让 DSH 出现在历史快照里，应做 **class 级捕获策略**（独立的 `fieldPolicy` 与观察记录），而不是新增 family。这样 `Applied` 仍只有 claude/codex，gatekeeper 也不会被新 family 影响。

## 7. 类别改变什么、不改变什么

**不改变**：应用身份（UA、Originator、`X-Codex-Beta-Features`）仍由渠道快照统一覆盖，`installation_id` 也优先取渠道快照；原生配置写入路径（`native.go` / `native_apply.go`）与类别无关；`X-Codex-Beta-Features` 也不按客户端类别区分。

**改变**：元数据/正文的补造决策，即 `after` 里的 `fill`：

- 官方 Codex 类（`codex-*`、`hapi`）：不补造；调用方自带的 turn metadata 与 `client_metadata` 保留，`installation_id` 仍可被应用快照覆盖。
- `dsh` / `unknown`：按现有规则补造（`codex_synthesis.go`）。

P2 之后再由每类 plan 决定具体字段来源。

## 8. IdentityPlan 草表（P2）

只针对元数据/正文；UA、Originator、Beta、`installation_id` 的**应用值**由渠道快照决定，不在此表。

实现对应 `identity_plan.go`：按成员分组（Identity / Runtime / Timing / Model）保存 `sourceInbound` / `sourceDerive` / `sourceOmit`，另有 `BodyClientMetadata` 与 `CompanionHeaders` 两个容器开关。`clientClass.identityPlan()` 生成表——官方类为零值（不合成），DSH/未知为全 `sourceDerive`。P2 下每个类别要么全 derive、要么完全不合成，所以输出与 P1 逐字节一致；分组的意义是以后可以按组收紧（例如 DSH 不再合成 `workspaces`），而不用改合成代码。

| 字段 | 官方 Codex | HAPI | DSH | 未知 |
| --- | --- | --- | --- | --- |
| `installation_id` | 入站（应用快照可覆盖） | 入站 | 快照值补造 | 快照值补造 |
| `session_id` / `thread_id` | 入站 | 入站 | 归一化后派生 | 调用方 scope 派生 |
| `window_id` / `X-Codex-Window-Id` | 入站 | 入站 | `session:0` | 同左 |
| `context_window_id` | 入站 | 入站 | 派生 | 派生 |
| `turn_id` / `root_turn_id` | 入站 | 入站 | 派生 | 派生 |
| `turn_started_at_unix_ms` | 入站 | 入站 | 请求进入时刻 | 同左 |
| `agent_name` / `request_kind` / `history_initialization` | 入站 | 入站 | 固定值（`/root`、`turn`、`new`） | 同左 |
| `turn_trigger` / `thread_source` / `workspace_kind` / `analytics_enabled` / `client_type` | 入站 | 入站 | 按快照 UA 风味 | 同左 |
| `sandbox` / `sandbox_mode` | 入站 | 入站 | 派生 | 派生 |
| `workspaces` | 入站 | 入站 | 仅 tui 风味派生 | 同左 |
| `model` / `reasoning_effort` | 入站 | 入站 | 当前请求 | 同左 |
| 正文 `client_metadata` | 入站 | 入站 | 仅 Responses 形状补造 | 同左 |

`client_metadata` 是整体开关：plan 要么创建完整容器，要么完全不碰调用方正文；以后若要做“部分正文成员”，需要把该开关拆成成员级 plan。

注意：CPA 在 `after` 钩子之后才把 Chat / Claude 正文转换为 Responses（`metadata.go:430-433`），所以非 Responses 形状只能补请求头，不能创建正文 `client_metadata`。

### 标题辅助请求

DSH 的会话标题请求（`purpose: 'session-title'`）由 DSH 的 `plain-session-id` 插件在 `llm-pi-ai/request-headers` 瀑布上加 hop-local 头 `X-Dsh-Request-Purpose: session-title`。`title_helper.go` 优先认这个头，仅用于分类、不参与身份值推导；缺少该头时退回检查首个 input 的 developer/system 消息前缀（旧版 DSH 兼容）。该头在发往上游前从请求头里删除。识别后：

- 仍应用渠道身份头（UA、Originator、Beta）；
- 不生成完整 turn 身份：跳过 `X-Codex-Turn-Metadata`、`Thread-Id`、`X-Codex-Window-Id` 和环境时间；
- 只在 Responses 形状的正文写 `client_metadata.x-codex-turn-metadata = {"thread_source":"thread_title"}`，与官方 Codex 的标题请求一致。

这是唯一读取提示词前缀的判定，只用于分类，不参与身份值推导；识别失败时退回普通补齐，不会拒绝请求。

## 9. Session policy（P3-lite，已实现）

实现为 `session_derivation.go` 的 `sessionPolicy`（可比较的 bool 表）：

- 官方类：零值，`derive` 返回空，不参与合成；
- DSH/未知：`derivedSessionPolicy`，按 `prompt_cache_key` → `Session-Id` → `Thread-Id` → `X-Client-Request-Id` → 调用方 scope 取第一个非空值，再去前缀、规范为 UUID；
- `prompt_cache_key` 优先：CPA 以它作为上游缓存键，合成的 `session_id`/`thread_id` 必须跟随同一个值。P3 修正了旧代码 `Session-Id` 优先的顺序；
- `root` 不在 CPA 侧：软分叉共享由 DSH 侧 `share-seeded-root` 改写 `sessionId` 完成，CPA 只透传。

`root` 的前提仍是同模型、同 reasoning effort、同 tools、同一账号、TTL 内；DSH 的普通 fork / 子代理默认仍使用自己的 session id。

## 10. 代码触点

| 位置 | 改动 |
| --- | --- |
| `headers.go:70` `familyOf` | 补齐 `codex_exec/`、`codex_atlas/`、`codex_chatgpt_desktop/` 等前缀（P1，已实现） |
| 新增 `classify.go` | 类别常量、前缀表、`family()` / `needsCodexFill()` / `label()`（P1，已实现） |
| `gatekeeper.go:122` `identifyFamily` | 不改；保持冲突拒绝 |
| `engine.go:77` `pendingRequest` | 增加 `Class`，在 `identifyFamily` 前赋值（P1，已实现） |
| `engine.go:411-413` | `Family != "codex"` → `pending.Class.identityPlan()` 的 `fills()`（P1/P2，已实现） |
| 新增 `identity_plan.go` | `fieldSource`、`identityPlan`、按类生成表（P2，已实现） |
| 新增 `session_derivation.go` | 有序来源、`prompt_cache_key` 优先、scope 回退与测试（P3-lite，已实现） |
| 新增 `class_observation.go` | DSH 类别观察的类型、校验、排序与存储上限（P1.5，已实现） |
| 新增 `title_helper.go` | 标题辅助请求识别与 title 形状的 `client_metadata`（已实现） |
| `engine.go` | `before` 捕获 DSH 观察、`after` 补上游/模型、`complete` 落库、`expire` 过期、`cloneDocument`（P1.5，已实现） |
| `management.go` | `/status.classes` 只读列表（P1.5，已实现） |
| `store.go` | 载入时校验 `classes`，旧文件缺失时初始化为空（P1.5，已实现） |
| `codex_synthesis.go` | `codexFill.Plan` 与成员分组过滤；成员顺序保持不变（P2，已实现） |
| `metadata.go` | 正文容器与伴随头的 plan 开关（P2，已实现） |
| `codex_synthesis.go:318` `codexFlavor` | 不改；继续从应用快照 UA 取风味 |
| `web/app.js` | “客户端类别观察”面板，只读展示 `/status.classes`（P1.5，已实现） |

## 11. 测试 fixture

表驱动，输入 UA（必要时加 Originator）与期望类别：

| # | UA | 期望 |
| --- | --- | --- |
| 1 | `codex_cli_rs/0.175.0 (Darwin 25.0.0; arm64) iTerm.app/3.6.11` | `codex-tui` |
| 2 | `codex-tui/0.154.0 (Mac OS 26.5.2; arm64) iTerm.app/3.6.11` | `codex-tui` |
| 3 | `codex_exec/0.175.0 (Linux 6.8.0; x86_64)` | `codex-exec` |
| 4 | `codex_desktop/0.175.0 (Mac OS 26.5.2; arm64)` | `codex-desktop` |
| 5 | `codex_vscode/0.175.0 (Linux 6.8.0; x86_64)` | `codex-vscode` |
| 6 | `hapi/0.175.0 (Linux 6.8.0; x86_64)` | `hapi` |
| 7 | `claude-cli/2.1.321 (external, cli)` | `claude-code` |
| 8 | `deepseek-harness/0.2.2-rc.5 (+https://github.com/deepseek-ai/deepseek-harness)` | `dsh` |
| 9 | `deepseek-harness/0.2.2-rc.5 (+https://github.com/deepseek-ai/deepseek-harness) dsh-profile/web` | `dsh` |
| 10 | `curl/8.5.0` | `unknown` |

断言：

1. 上表逐条匹配；
2. `unknown` 仍走现有补造；
3. `dsh` 仍走现有补造（P1 行为不变）；
4. 官方 `codex-*` 不补造；
5. 新增的 `familyOf` 前缀不会把 DSH 判成 codex；
6. 线上 UA / Originator / Beta 的最终值仍等于应用快照（回归测试）。

## 12. 实施顺序

- **P1（最小，已实现）**：`classify` + `pendingRequest.Class` + 补齐 codex UA 前缀 + 测试。线上结果与现状等价（除了此前漏识别为 codex 的 exec/atlas 类）。
- **P1.5（已实现，可见性）**：DSH 请求在 `before` 生成一条只读类别观察，`after` 补上游/模型，`complete` 落库；`/status.classes` 与管理页“客户端类别观察”面板展示。它不是快照，`Applied` 仍不接受 DSH。
- **P2（已实现）**：`buildCodexFill` 的隐式规则改为第 8 节的显式 plan（`identity_plan.go`），按成员分组过滤；当前类别输出逐字节不变，现有 golden/集成测试覆盖。
- **标题辅助请求（已实现）**：优先用 `X-Dsh-Request-Purpose: session-title` hop-local 头识别 DSH 的 session-title 请求，缺失时退回标题指令前缀；只写 `thread_source: thread_title`，不套用主 turn 身份；识别失败退回普通补齐。
- **P3-lite（已实现）**：`sessionPolicy` 抽取为 `session_derivation.go`，来源顺序改为 `prompt_cache_key` 优先；`root` 不在 CPA 侧，软分叉共享由 DSH 的 `share-seeded-root` 负责。

## 13. 自用标准的风险

- UA 可伪造，接受；需要时在网关前做 UA 与字段校验，插件不感知。
- P1.5 之后 DSH 会以只读类别观察出现在管理页，但不会生成历史快照或可应用配置；要调整 DSH 的补造行为仍走 Codex 渠道的应用快照。
- 补齐 `codex_exec/` 等前缀会让这些客户端从“未知（补造）”变为“官方（不补造）”，属于有意的行为变化，需要在发布说明中写明。
