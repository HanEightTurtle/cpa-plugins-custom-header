# CLIProxyAPI Custom Header Plugin

采集 Claude Code（含 Claude Desktop 的 Code 模式）、Codex（含 Codex Desktop 和 HAPI）客户端的指纹字段，按访问 CPA 的客户端 API key、客户端类型和字段组合保存，每组保留最近 5 份不同内容。在 CPA Manager Plus 的 **Custom Header** 页面切换 Claude / Codex，选择历史快照填入编辑区，或直接手动填写，为两个上游渠道分别保存应用配置。

采集依赖入站 `User-Agent` / `Originator` 的客户端识别；HAPI 的 `hapi/<Codex 版本>` / `hapi` 按 Codex 处理。未识别的客户端仍可使用渠道应用配置，但不会生成历史快照、请求输入观测或可关联的最近请求；完整 Codex 身份应用后，会为这类不配套的调用方按快照客户端风味补齐官方客户端的稳定身份字段（安装 ID、会话与轮次标识、sandbox 等），正文 `client_metadata` 仅在 Responses 形状的请求中补造。

页面可展开逐字段的 **编辑值、原生值（内置默认）、应用预测（当前草稿）** 对照，并提供参考请求的插件处理观测和发送前日志。纯手动 Codex 配置使用渠道最近请求，纯手动 Claude 或没有可用请求时使用公共基线。应用时 Claude 优先写入 CPA 原生设置，无法表达的字段再由插件尝试改写；Codex 身份字段统一由 `after` 按请求提供，应用时会删除 `oauth.providers.codex.header-defaults` 中已有的非空 `user-agent`／`beta-features`，并在预览和界面应用前提示确认。不保证后续原生逻辑保留所有值。


## 文档

项目现状、架构、模块和代码约束见 [docs/README.md](docs/README.md)；流程划分、问题桶与两问约定见 [docs/project.md](docs/project.md#流程与问题复核)。本机部署路径、容器挂载和跨项目维护保存在本地忽略的 `AGENTS.md` 与 `.local/`，临时脚本和草稿放在忽略的 `temp/<会话 ID 或标题>/`。


## 构建与配置

最低兼容基线仍为官方 **CPA v8.1.20**；当前内置参数／规则来源已更新为 **v8.1.31**。需要支持动态库插件的 CPA、Go 1.26.10+ 和 C 编译器（CGO）。插件按最低宿主协议注册 schema 12，不再兼容更旧的宿主 schema；v8.1.31 的 schema 16 向后兼容 schema 12，新增的按需省略请求体、会话绑定建议／结果与重启恢复能力未被启用，请求拦截仍接收完整正文。v8.1.31 宿主优先加载可选的 ABI 2 入口，插件只导出 ABI 1 入口，宿主会回退到 ABI 1，契约不变。Go SDK 依赖固定为 `v8.1.31`：插件只使用 `sdk/pluginabi` 与 `sdk/pluginapi`（ABI 类型定义），该版本依赖 `github.com/MoeForge/moego v0.1.0-alpha.6`；SDK 包含 schema 16 类型，但插件仍按 schema 12 契约注册。

已对照 v8.1.31 复核：v8.1.30 将 schema 升至 16，新增可选的 `session_binding_restorer` 回调与 `session_binding.restore.*` 方法，插件未声明新能力，仍按 schema 12 注册；同版本新增 `routing.cooldown.status-code`（旧键 `cooldown-status-code`）用于全冷却时返回给客户端的 HTTP 状态码，默认 0 等价于 429，不属于插件管理的请求头或原生字段。Claude 指纹基线 User-Agent 从 `2.1.321` 更新为 `2.1.351`，其余 Claude 默认值（`0.128.0`、`v26.12.1`、`MacOS`、`arm64`、`js`、`node`、`600`、`0`）与 Codex 内置默认值不变；`header-defaults` 字段、`disable-codex-cloaking` 行为与 `cli` 入口点在原生识别中的 `cc_entrypoint` 校验按 v8.1.31 复核。v8.1.31 相对 v8.1.30 仅调整 SDK ABI 2 native bridge（Windows 构建标签、线程状态判断与 CGO pinning），不改变 ABI 1 / schema 12 契约；`/v8/management/config` 的 ETag／`X-CPA-VERSION` 与请求日志格式未变。v8.1.25 的 `http-to-websockets`、`auth_kind` 与 Claude 上游 gzip 压缩行为继续按前述规则处理；v8.1.25 宣布内置 `/v0/management` 将于 2027-01-01 退役，插件自定义管理路由与资源路径不受影响，插件读取 CPA 数据仍使用 `/v8/management`。

CPA 升级后，包括跨大版本更新，插件继续尝试使用现有规则；版本与内置参数来源不同时仅提示，预览、应用／停用／恢复和发送前日志解析不因版本号不同而被拒绝。接口、配置结构或日志格式实际不兼容时仍正常报错。缺失、无法解析或低于最低兼容基线的版本不能用于这些操作。

内置参数及来源版本集中在 `native_defaults.go`，最低兼容版本单独维护。CPA 行为没有变化时，后续插件更新只需同步内置参数及来源版本；显式配置、凭证和模型覆盖继续参与推导。插件只识别当前连接中的 CPA 版本，不联网检查新版本或自动更新参数。

```sh
make check
make build
# 发布构建可写入插件元数据中的仓库地址
make build PLUGIN_REPOSITORY="https://github.com/HanEightTurtle/cpa-plugins-custom-header"
```

Linux 产物为 `bin/custom-header.so`，其他平台按 Makefile 生成 `.dylib` 或 `.dll`。当前联调平台为 Linux amd64。

```yaml
plugins:
  enabled: true
  dir: "plugins"
  configs:
    custom-header:
      enabled: true
      priority: 100
      data_path: "/CLIProxyAPI/data/custom-header.json"
      # 可省略；CPA 容器内监听地址与默认值不同时才需修改。
      management_base_url: "http://127.0.0.1:8317"
```

`data_path` 是 CPA 容器内的可写路径，默认为 `/CLIProxyAPI/data/custom-header.json`；首次使用不需要创建文件。显式配置的路径会覆盖默认值，同一文件只供一个 CPA 进程使用。

存在原生字段备份或未完成恢复操作时，插件拒绝热切换 `data_path` 和 `management_base_url`，保留当前实例配置。先停用相应渠道并完成恢复，再切换路径或管理地址；加载新数据文件时立即校验，无需等待模型请求。切换时保存原库已采集内容。仍在途的请求保留已冻结的配置，切换后的晚到完成观测不写入新库。

`management_base_url` 指 CPA 自身可访问的监听地址，仅允许 loopback IP 或 `localhost` 的 HTTP(S) 地址，TLS 正常校验证书。插件复用当前管理请求的鉴权读取预览，并在应用、停用或恢复操作时更新原生配置；不保存管理密钥、不转发 Cookie、不跟随重定向、不使用环境代理。模型请求期间不写 CPA 配置。

使用 CPAMP 时仍会用到此地址：CPAMP 提供页面和鉴权桥接，插件后端通过此地址读取预览所需数据。默认值为 `http://127.0.0.1:8317`，CPA 容器内使用该监听地址时可省略此配置；监听地址变化时才需调整。

安装到 CPA 挂载的插件目录：

```sh
make install PLUGIN_DIR="/path/to/CPA/plugins/linux/amd64"
```

该命令构建后将产物写入目标目录的临时文件，校验 SHA-256，再原子替换目标 `.so` 并再次校验，避免截断已加载的动态库。安装只更新文件，进程是否加载新版需另外确认。

### 数据格式

当前数据文件使用 `custom-header/v1` 格式（`format` 与 `version: 1`）。插件只读取这一格式；检测到归档版本产生的旧库时拒绝载入，保留原文件并在 `/status` 报告原因，模型请求返回 503。旧库请继续使用归档分支的插件处理，或先导出需要保留的配置后重新采集。插件不迁移旧格式，也不会自动改写或删除旧文件。

数据文件包含历史快照、应用配置、最近请求、原生字段备份和门禁版本，最大 32 MiB。启动、热切换和手动操作只写当前格式；写入使用临时文件、同步落盘和原子替换。存在未完成的原生写入恢复日志时，模型请求返回 503，管理员通过“恢复未完成操作”或已鉴权的 `POST /recover` 回滚中断事务；冲突时保留恢复日志和外部值。恢复时若目标 API-key 已删除或轮换，该字段备份视为已失效并被丢弃，不阻塞其余恢复。

升级插件或回退时先停止旧实例，并避免新旧实例同时写入同一路径。旧数据由归档版本处理，当前版本不保证与其往返。

## 使用与记录语义

1. 切换 Claude 或 Codex 页签。右侧默认载入已保存配置，未启用时为空表单；无需先采集请求即可直接填写。
2. 如需使用历史内容，通过客户端 key 向 CPA 发送模型请求，再从左侧按 key 分组的历史中选择快照。选择只填入草稿，可以继续修改；未保存的草稿在切换渠道和自动刷新时保留，覆盖草稿前会提示。
3. 点击“保存并应用到 Claude / Codex”，保存完整编辑值。配置作用于该渠道后续请求，不限于来源 key。“已保存”“已启用”描述配置状态，不表示已验证出站结果；CPA 热重载异步完成。
4. Codex 的 Originator、UA、`X-Codex-Beta-Features`、`installation_id` 必须四项齐全、成组应用；不限制为 `codex-tui` 客户端。部分填写不能保存，不完整的历史记录可填入后补齐。四项全部清空后保存等同停用，即使仍填写时区也不改写。Claude 支持各字段独立填写，全部清空后保存也等同停用。
5. 展开“值对照与发送前日志”查看当前草稿的推导。历史记录旁的复选框支持批量删除，“全选当前渠道”只选择该渠道，切换渠道会清除勾选。删除不影响当前配置和编辑草稿。

记录 ID 包含客户端 key 的鉴权身份、客户端类型、允许的完整头、Codex 元数据投影和独立时区值。`X-Codex-Turn-Metadata` 只保留 `installation_id`；`sandbox`、工作区、提交哈希、轮次字段不参与记录哈希或快照持久化。独立 `Version` 请求头不采集、不展示、不参与原生配置写入；请求自身若带该头，插件不主动删除。头名称统一规范化，值去除首尾空白；同一组合再次到达只更新最后请求时间，缺失字段不从旧记录补齐。

历史快照是原始采集内容，编辑和应用不会修改历史记录；缺少身份字段的 Codex 请求仍正常采集。按真实调用方标识和客户端类型分组，脱敏尾号相同的 key 不会混组；每组按最后出现时间保留 5 份，相同内容再次出现会提升其保留顺序，新增第 6 份淘汰最旧记录。当前生效配置保存独立副本，区分“来自快照”“快照经修改”“纯手动”；来源被淘汰或删除后仍可继续编辑。若来源在首次应用前已消失，保存来源 ID 和编辑值，不伪造调用方身份；Codex 使用渠道最近请求参考，Claude 使用公共基线。

应用配置只覆盖实际包含的字段；对已识别的 Codex 客户端，Codex 元数据只修改当前存在的成员，不补造容器。对未识别为 Codex 的调用方（例如 dsh 通过 Codex OAuth 调用），在完整 Codex 身份已应用时补齐官方客户端的稳定字段，取值规则见下文**不配套调用方的补齐规则**。“停用”恢复插件管理的原生字段并停止配置应用，Codex 的 `installation_id`、`workspaces`、`sandbox` 和环境时间均保留请求原值。每个请求保存进入时的配置副本。Codex Responses WebSocket 同轮重放继续使用该副本，累计选择凭证的次数，最近请求以最终凭证和结果保存。原生配置在处理中切换时，后续尝试要求重新发起。WebSocket 会话日志不能可靠关联单轮与握手，普通 SSE 重试继续按该请求的发送前日志关联。

单字段留空后保存会撤销该字段的插件覆盖，不代表发送空字符串或强制删除出站字段。“清空表单”只改变草稿；“载入已保存配置”只重置表单；“停用”还原受控字段的应用前配置，可能与内置默认值不同；“恢复未完成操作”处理事务恢复日志。这些操作均不把原生值列中的内置默认值作为恢复目标。

## 不配套调用方的补齐规则

当调用方未被识别为 Codex、但请求被路由到 Codex 渠道且该渠道已应用完整身份时，插件在 `after` 中合成官方客户端的稳定字段。所有值都从本次请求、所选凭证和已应用快照推导，写进请求但不落盘，同一 `RequestID` 的重试、换凭证和 WS 同轮重放得到相同结果。

从 1.1.0 起，插件按入站 `User-Agent` 区分调用方类别：官方 Codex 类（`codex_cli_rs`、`codex-tui`、`codex_desktop`、`codex_exec`、`codex_vscode`、`codex_atlas`、`hapi`；HAPI 是基于官方客户端的补丁版）不触发本节的补齐；DSH（`deepseek-harness`）与未知调用方仍按本节补齐。类别只决定是否补齐，不改变应用身份（UA、Originator、Beta、`installation_id` 仍取渠道快照）。此前未识别的 `codex_exec`、`codex_atlas`、`codex_chatgpt_desktop` 前缀现在按官方客户端采集、不再补造。

DSH 的会话标题辅助请求不生成完整 turn 身份：只写正文 `client_metadata.x-codex-turn-metadata = {"thread_source":"thread_title"}`，不写 `X-Codex-Turn-Metadata`、`Thread-Id`、`X-Codex-Window-Id`，也不改写环境时间。判定优先看 DSH 的 plain-session-id 插件加的 hop-local 头 `X-Dsh-Request-Purpose: session-title`，该头只用于分类、不参与身份值推导，并在发往上游前删除；只有缺少该头时，才退回检查首个输入消息的固定标题指令前缀。

| 字段 | 来源 | 说明 |
| --- | --- | --- |
| `installation_id` | 已应用快照 | 三处容器（请求头、正文轮次元数据、正文镜像）缺失即补齐 |
| `session_id` / `thread_id` | `prompt_cache_key` → `Session-Id` → `Thread-Id` → `X-Client-Request-Id` → 调用方 scope | 去掉 `session-` 等前缀并规范化为 UUID；后两者在同一请求内恒等 |
| `window_id` / `X-Codex-Window-Id` | `session_id` + `:0` | 不跟踪上下文窗口重置 |
| `context_window_id` | 基于会话的 UUIDv5 | 跨轮、跨重启稳定 |
| `turn_id` / `root_turn_id` | 由请求 ID、会话与开始时间派生的 UUIDv7 | 同一请求多次尝试不变，外观与官方时间有序 ID 一致 |
| `turn_started_at_unix_ms` | 请求进入时刻 | 冻结值，重试不变 |
| `agent_name` / `request_kind` / `history_initialization` | `/root`、`turn`、`new` | 官方固定值 |
| `turn_trigger`、`thread_source`、`workspace_kind`、`analytics_enabled`、`client_type` 等 | 按已应用快照 UA 判定 tui / hapi / desktop 风味 | 与官方各客户端实测取值一致 |
| `sandbox` / `sandbox_mode` | `none` / `danger-full-access` | 调用方本身没有 Codex 沙箱，取实测主流值 |
| `workspaces` | 仅 tui 风味；按快照 UA 平台与凭证用户名合成一条 `Documents/workspace` 记录 | 带 `has_changes:false`，不编造提交哈希；未知平台时省略 |
| `model` / `reasoning_effort` | 当前请求 | 缺失时省略 |

`client_metadata` 同时补齐 `root_turn_id`、`session_id`、`thread_id`、`turn_id`、`x-codex-installation-id`、`x-codex-turn-metadata`、`x-codex-window-id`，其中内嵌的轮次 JSON 与 `X-Codex-Turn-Metadata` 逐字节一致。`Thread-Id` 与 `X-Codex-Window-Id` 请求头仅在入站不存在时补充，已存在的客户端值优先。

DSH 调用方可选安装配套的 DSH 插件 [dsh-plugin-plain-session-id](https://github.com/HanEightTurtle/dsh-plugin-plain-session-id)：它在适配器层把发给提供方的会话 ID 去掉同样的前缀，使 `prompt_cache_key` 本身即为裸 UUID。不安装时插件仍按上表归一化，行为不变；两者没有版本依赖。

不补的字段：`Version` 与 `X-Codex-Turn-State` 在官方客户端实测流量中从未出现，补上反而失真；`X-Openai-Internal-Codex-Responses-Lite` 与两条 `X-Codex-Exclude*` 只在正文本身已是 Responses-Lite 形态（`input` 含 `additional_tools`、无顶层 `tools`）时补充，因为 CPA 会依据该头切换工具与并行调用行为。Chat 与 Claude 正文由 CPA 在钩子之后转换为 Responses，因此这两类请求只补请求头，不创建正文 `client_metadata`。

## 原生配置与请求改写

| 字段 | 优先执行方式 |
| --- | --- |
| Claude UA、Package-Version、Runtime-Version、OS、Arch、Timeout | `upstream.claude.header-defaults`；普通 Messages 可由 after 补充 |
| Claude 其他可编辑 `X-Stainless-*` | 普通 Messages 可由 after 补充 |
| Claude `Anthropic-Beta`、`X-Stainless-Async` | 由 CPA 按请求处理，仅在可关联的发送前日志中展示 |
| Codex UA、Originator、Beta | 不写入 `oauth.providers.codex.header-defaults`，由 after 在所有 Codex 请求中按快照提供。应用快照时删除该配置下已有的非空 `user-agent`／`beta-features`（停用或切换时恢复原值），并写入 `upstream.codex.disable-codex-cloaking` 及配置中已有 API-key 的相应开关，避免 CPA 内置伪装覆盖 UA／Originator。凭证 `headers`、模型 `override_header` 等后续覆盖仍可能改变结果 |
| Codex 其他完整头 | after 补充当前请求 |
| Codex 元数据 | after 中局部改写 Header 及请求正文根对象 `client_metadata`；未识别为 Codex 的调用方补齐缺失的稳定 `installation_id` 容器 |

Claude 的 `X-Stainless-Retry-Count` 内置默认值为 `0`。遇到原生客户端信号、辅助请求或 `count_tokens`，插件跳过 Claude after 补充，由 CPA 根据当前请求和用户配置构建请求头。CPA 仍按请求和路由计算 `Anthropic-Beta` 及随轮次变化的 `X-Claude-Code-*` 字段。

CPA 将 `X-App: cli` 和 `cli-bg` 视为 Claude 原生客户端信号。依赖正文检测、凭证缓存或未公开的 Home 运行状态时，预览显示 `unknown`。伪装入口点按 CPA 的配置和凭证覆盖顺序计算，凭证自定义头仍按宿主优先级参与预测。

`upstream.claude.header-defaults.native-entrypoints` 用于扩展原生客户端识别入口，由 CPA 管理；插件保留该配置，不将它作为请求指纹编辑项。`timezone`、`inject-diagnostics`、`client-request-id` 等 Claude 行为配置也不属于快照字段。会话、轮次、路由、窗口和请求 ID 继续由 CPA／客户端管理，不加入可跨请求复用的身份快照。

`disable-codex-cloaking` 在当前基线 [v8.1.31 源码](https://raw.githubusercontent.com/router-for-me/CLIProxyAPI/v8.1.31/internal/runtime/executor/codex_executor_request.go)中仍有效：默认情况下，CPA 会在凭证自定义头之后把 UA／Originator 写回内置值。插件应用完整 Codex 身份时，将 CPA 全局及配置中已有 API-key 的相应开关设为 `true`，清空或停用时恢复原值。未应用快照时沿用 CPA 当前配置，不自动改变伪装开关。

正常应用仅更新 CPA 原生配置并删除上述 Codex 共享 `header-defaults`，不修改任何 API-key 或认证文件的 `headers`，也不枚举或保存认证文件。凭证自定义头由用户维护，并按 CPA 的优先级参与最终结果，可能覆盖当前快照的请求头。Codex 的 UA／Originator／Beta 统一由 after 按请求提供，覆盖应用后新增的凭证；`disable-codex-cloaking` 是插件为防止 CPA 内置伪装改写 Codex UA／Originator 而写入的原生字段，必须保留。重新应用快照或切换配置时，旧版插件或手工留在 `oauth.providers.codex.header-defaults` 的非空 `user-agent`／`beta-features` 会被删除，停用或切换时恢复原值；预览返回 `native_warnings`，界面在应用前弹窗确认。模型级 `override_header`、SIWC、凭证独立 cloaking 设置、Claude 缓存指纹等后续逻辑仍可能改变结果，插件没有最终出站钩子。

应用、切换、停用使用 ETag / If-Match 更新 CPA 配置，只持久化受控叶字段的原值和写入值。外部修改受控字段时返回冲突，不覆盖外部值；中途失败尝试补偿回滚。操作日志在外部写入前落盘，崩溃后或回滚失败时拒绝新请求，直到恢复完成。认证文件只读：仅在选择凭证的请求需要工作区用户名或预览需要凭证覆盖时读取当前凭证，不枚举、不保存、不写回。预览还会通过运行时回调读取所选文件凭证的 OAuth／API-key 类别（不读凭证文件），据此决定是否套用 OAuth `header-defaults`；宿主未给出类别或读取失败时显示无法确定，不按 OAuth 猜测；提供者与请求不一致时不再使用该凭证的采集值和头配置做预测。

Codex 的 `client_metadata.x-codex-turn-metadata` 必须是 **JSON 字符串**；`client_metadata.x-codex-installation-id` 是安装 ID 镜像。Header、正文两处受控值或镜像冲突时拒绝；应用时直接使用所选安装 ID。只局部替换受控 JSON 片段，其他正文、数值表示和未知元数据保持原样。

只有四个身份字段齐全并应用 Codex 配置后，才在 after 中改写 `workspaces` 和 `sandbox`。这些派生项没有手动编辑值，共用快照 User-Agent 解析目标 OS；清空后保存、未应用或停用时保留原值，也不为它们读取工作区用户名。工作区映射到目标系统的 Documents 目录，用户名取所选凭证邮箱，缺省 `developer`；同名项目增加稳定后缀，内部 Git 状态不变。

已有 `sandbox` 为 `none` 时保留，否则按目标 OS 映射：Windows 为 `windows_sandbox`，Linux 为 `seccomp`，macOS 为 `seatbelt`。Header/Body 均使用该规则，缺省时不新增；应用期间两处出现 `none` 与非 `none` 状态冲突时返回 400。需要 OS 的改写无法识别目标 UA 时返回 422；仅保留 `none` 不需要 OS。这些规则只修改元数据，不改变客户端权限。

`sandbox_mode` 不属于插件管理范围：不采集、不做字段类型校验、不改写或展示；与其他未知元数据一样保留原始 JSON 片段。通用 JSON 结构与大小限制仍适用。

### 环境时区与日期

Codex 的 `timezone` 是可选配置字段，须同时有完整身份快照生效，例如 `Asia/Shanghai`、`America/Los_Angeles` 或 `UTC`。填写有效 IANA 名称，最多 128 字节，不接受 `Local`；Go 时区数据随插件内嵌，不依赖容器安装 tzdata。省略或留空停止覆盖时间信息，完整身份快照及 workspaces、sandbox 改写继续生效；身份四项全部清空后保存则全部停用，时区值不单独保存为活动配置。

请求只扫描 `instructions`、`system`、字符串 `input`，以及 `input/messages` 中 system、developer、user 消息的文本与 `text/input_text` 内容块。不会改写 assistant、工具输出、工具定义或非文本内容。已有 `<environment_context>` 时更新并补齐 `timezone`、`current_date`；完全缺失时，按原始格式补入 Responses `instructions`、Chat developer 消息或 Claude `system`，保留其原有内容。参考 [codex-timezone-sync](https://github.com/LonelyHerbivore/codex-timezone-sync) 的环境时间处理，不增加出口探测辅助服务。

日期在每次上游尝试时按目标 IANA 时区重新计算，支持跨日、夏令时和重试；重复处理更新同一环境块。环境正文最多 16 MiB、候选文本最多 512 项。无法安全识别、标签不完整或超限时，跳过本次时间改写并保留原文，在最近插件观测中说明；现有元数据严格校验仍独立执行。多个入站时区一致才采集为单一字段，冲突或无效值显示无法确定；应用有效目标时可将多个合法环境块统一。

预览区展示环境时间的输入与应用预测，上次插件处理结果与 CPA 发送前日志参考独立展示。预测日期按预览时刻计算，发送时重新计算。只在有界内存缓存中保留日期、时区和处理状态，不将提示词或动态日期写入插件数据文件。时区处理与元数据处理共用请求回调，不按传输协议跳过正文。

**统一请求回调。** 插件不管理 WebSocket 握手或连接会话；CPA 每次调用 `request.intercept_before` / `request.intercept_after` 时，均按当前请求独立采集、校验并处理 Header 和正文，不限制为连接中的首次请求。请求重试沿用该请求进入时的配置副本，完成事件按 `RequestID` 归档；先前请求的拒绝不影响后续合法请求。WS 建连、收发、连接复用和错误传递由 CPA 负责，已建立连接不会因插件返回 Header 而重新握手。CPA 的 response steering 双工路径中，部分后续消息不重新经过通用请求回调；插件不另设拦截，不保证覆盖连接中的所有消息。

页面的最低版本要求默认留空。启用后按原始客户端 `User-Agent` 中的版本做 SemVer 比较，预发布版本参与排序，构建元数据不参与。低版本返回 `client_version_deprecated` / `upgrade_required`；缺失或不可解析的 UA 版本、重复 UA 同样拒绝；独立 `Version` 请求头不参与准入。其他客户端不凭空推断版本。

Codex Desktop 使用 `User-Agent` 开头 `Codex Desktop/…` 中的内核版本参与最低版本比较，例如 `0.163.0-alpha.11`；后面的 `(Codex Desktop; 26.1016.51333)` 是桌面应用版本，不参与比较。

批量删除忽略已经不存在的 ID，一次保存全部删除结果；保存失败不发布部分删除。保存期间重新到达的同组合请求视为新采集，继续保留。

## 三列对照与发送前日志

| 内容 | 含义 |
| --- | --- |
| 编辑值 | 当前表单中的应用目标，可以来自历史快照或手动输入 |
| 原生值 | 插件随版本维护的 CPA 内置默认值，不受当前配置、凭证、模型、最近请求或已应用快照影响 |
| 应用预测 | 假设保存当前草稿，在指定参考场景下的规则推导；全空按停用计算，包含受控配置的还原，不代表实际出站 |
| 上次插件处理结果 | 最近一次请求回调实际处理后的观测，后续 CPA 处理仍可能改变结果 |
| 上次发送前日志 | CPA 发送前记录的上游特征头，附带时间和模型，不证明上游已接收请求 |

原生值始终读取内置参数表并注明来源版本，没有固定参数的字段显示“无固定内置默认值”。配置读取失败或路由不匹配只影响相关应用预测，已知内置值继续显示。CPA 版本与参数来源不同时集中提示；应用预测中的 `CLIProxyAPI/版本号` 使用实际 CPA 版本。缺失状态按阶段显示为输入未包含、预计不包含、插件输出未包含或日志未记录；无法确定时给出缺少的条件。

`installation_id` 按请求头轮次元数据、正文轮次元数据、正文 installation-id 镜像三个位置展示输入与预测。已识别的 Codex 客户端已有成员才替换，缺失成员不新增；未识别为 Codex 的调用方在完整身份应用后会补齐整套稳定身份（请求头总是；正文仅 Responses 形状）。预览按已识别的 Codex 快照计算，不预测不配套调用方的合成值。停用时保留输入。没有内存观测或可关联日志时显示无法确定，不把编辑目标当成结果。

来自快照的预览默认采用同一 key、同类客户端最近**已完成请求**的实际提供者、凭证和模型，不一定是采集该快照的请求；按请求开始时间选择，较旧的慢请求不会覆盖较新请求，失败请求也可能成为参考。纯手动 Codex 配置采用整个 Codex 渠道中发起时间最新的已完成请求，并展示脱敏 key（记录已删除时显示调用方短哈希）、时间和上游。有来源 key 时始终限定该 key，不借用其他 key 的请求。纯手动 Claude 配置或没有可用请求时采用公共基线。最近路由与当前渠道不匹配时明确说明，不用更旧的匹配路由代替。

Codex 的派生字段在“随 User-Agent 变化的字段”中显示最近请求输入与当前草稿预测，修改 UA 无需保存即可查看效果。Header 和正文分别列出 `sandbox`、`workspaces`，每个展示区共四行，完整工作区路径按“原路径 → 目标路径”展示；空对象、缺失成员与无法获取的值分别标注。实际改写使用请求进入时冻结的快照 UA，预览使用草稿 UA，不从原生配置或旧 UA 缓存推导平台。`disable-codex-cloaking` 不屏蔽独立的模型级 `override_header`；请求头预测与快照 UA 不同时单独提示，派生规则仍按快照 UA 执行。凭证用户名、停用、`none`、缺省成员和同名项目的规则与实际改写共用。无法获取请求时只显示已知系统的条件规则和路径模板。

“上次插件处理结果”来自最近一次尝试的请求钩子；“上次发送前日志”来自通过时间、入站身份、上游凭证和重试顺序校验的 CPA 发送前日志。两者均不随当前草稿重算。前者包含回调实际提供的 Header 和正文受控字段，不证明最终出站值；后者保持原有 WebSocket 日志关联限制。已观测请求按回调的 `Stream` 标志显示“流式请求／非流式请求”，不据此推断实际传输协议。

完整路径及 installation_id 的位置观测仅进入独立的 **16 MiB 内存观测缓存**及管理接口响应，不写入插件数据文件。缓存保存这些受控值、sandbox、目标 UA 及时间观测等有界摘要，不保留工作区状态、Git 提交或提示词内容；到达上限淘汰最旧观测，不影响请求处理。重试开始时清除前一次插件结果。进程重启或缓存淘汰后，可从可靠关联的 CPA 日志恢复请求输入和发送前日志参考；缺少日志时显示原因，不伪造历史插件结果。CPA 自身日志仍由其日志配置管理。

应用预测包括可读取的公共/OAuth 默认值、按 `auth_index` 匹配的 API-key 配置、所选文件凭证配置、Codex 自动伪装和模型 `override_header`；这些覆盖不进入原生值列。配置和凭证原文仅在当前预览调用中使用，不返回页面或保存到数据文件。

Claude 预测遵循 CPA 8.1.31 的规则（内置基线 User-Agent 为 `claude-cli/2.1.351 (external, cli)`）：已确认的原生客户端可保留通过校验的较新 Stainless 软件版本；`never` 模式下跳过设备缓存固定，并使用配置基线校验请求头，同时允许合理的较新软件版本，不满足要求或缺失时采用配置默认值。插件只保留有限请求特征，不能凭 `X-App` 确认完整原生客户端身份，因此这些分支显示“无法确定”，而不是把内置值当作实际结果；凭证显式头仍参与后续覆盖。

以下情况不会伪造确定结果：

- CPA 版本缺失、无法解析或低于最低兼容基线，或者配置、凭证、模型定义读取失败。
- Claude 的原生客户端确认依赖请求正文，或设备指纹依赖 CPA 的运行时缓存。
- 配置使用动态变量，或所选凭证使用尚未适配的 SIWC 执行路径。

日志参考通过钩子中的请求 ID 请求 CPA 日志接口，并校验入站特征投影、时间、重试顺序和最后一次上游凭证。正文按 JSON 边界读取，仅提取 Codex 声明的元数据投影，不将正文中的章节标记当成请求头。不保存完整日志、请求正文、凭证 token、明文 key、Cookie 或会话头。自动规则结果另显示最近请求的系统、工作区数量以及 sandbox 摘要，不保留工作区路径。

当前参考解析规则已对照官方 v8.1.31 的普通 HTTP 和 SSE 请求日志验证。8.1.31 之后的 CPA 日志继续按这些规则解析，通过结构和请求关联校验后提供参考，并独立提示日志的版本及解析规则来源；日志版本取自该日志，不用当前 CPA 版本代替。WebSocket 会话日志无法可靠关联每一次模型调用与握手时，明确显示无法取得参考；已有连接不会因快照改变重新握手。日志未开启、已清理、尚未落盘、格式不支持或关联失败时，也显示缺失原因，不用更早请求冒充“上次”。插件不会自动开启请求日志。

上次请求可能使用另一组客户端头或另一份启用快照，页面会标明。日志参考独立于当前推导值，也不等同于网络抓包。

## 采集范围与存储

| 客户端 | 白名单 |
| --- | --- |
| Claude | `User-Agent`、实际出现且可编辑的 `X-Stainless-*`，除 `X-Stainless-Async` |
| Codex | `User-Agent`、`Originator`、`X-Codex-Beta-Features`，以及元数据 `installation_id`、正文环境 `timezone` |

字段声明使用 `allowedFields`，自动转换使用 `rewriteRules`。家族识别使用客户端特征，不按模型名称猜测。无法识别的客户端不采集；已识别范围内的冲突、重复、非法字段拒绝请求。管理请求、模型列表和宿主嵌套模型回调不作为来源。调用方身份来自 CPA 鉴权后的 `caller_scope`，页面只显示 key 末四位或短哈希。

Codex Desktop 的 `User-Agent: Codex Desktop/…`（名称含空格）或 `Originator: Codex Desktop` 归入 Codex；原有 `codex_desktop/…`、`codex-desktop/…` 仍支持。Claude Desktop 的 Code 模式沿用 `claude-cli/… (external, claude-desktop…)`，第三方网关模式的 `claude-desktop-3p` 后缀也归入 Claude。桌面端与 CLI 共用这两个家族，完整 UA 不同会形成不同记录。采集仅针对实际到达 CPA 的模型请求；普通浏览器或通用 SDK 的 UA 不作为桌面端识别依据。

插件在 `request.intercept_before` 采集，在凭证选择后的 `request.intercept_after` 按实际提供者注入。这个钩子早于最终请求构建；因此应用快照不代表全部字段最终保留。`injected_attempts` 统计注入尝试，不统计最终字段生效次数。

快照特征头最多 1024 字节，每份记录最多 64 个完整特征头；轮次 JSON 最多 64 KiB、最多 128 个工作区。模型请求超过输入限制返回 413。新采集每个 key、每类客户端按 5 份不同历史内容执行淘汰，全局最多保存 2048 条记录、2048 份最近请求上下文、10000 个在途快照，数据文件最大 32 MiB。先执行组内淘汰，再检查全局上限；全局满额时仍更新已有组合，组内满 5 份的 key 仍可替换最旧组合。在途请求 24 小时兜底过期。

DSH（`deepseek-harness/…`）没有身份家族，不进入历史快照；插件按调用方保存一条只读的类别观察（UA、会话令牌、规范化 id、所选上游、模型、结果），24 小时过期，全局最多 2048 条，同样受数据文件大小上限约束。

采集与请求上下文每秒合并落盘，文件权限为 `0600`，通过临时文件原子替换。手动操作保存成功才生效。落盘失败保留内存数据并重试，模型请求继续；异常退出可能丢失未刷盘数据。

## 管理 API

页面：`/v0/resource/plugins/custom-header/settings`。静态资源不包含记录；数据操作经过 CPA Management API 鉴权。CPAMP iframe 使用同源鉴权桥，无法桥接时尝试同源已保存登录态。

以下路径均以 `/v0/management/custom-header` 为前缀：

| 方法 | 路径 | 参数 / 内容 |
| --- | --- | --- |
| GET | `/records` | 排序后的记录列表、全局 `limit` 和每组 `per_key_limit` |
| GET | `/status` | 生效配置、来源、`editable_fields`、统计、存储状态、`classes` 类别观察及数据格式版本 |
| GET | `/preview?record_id=…` | 预览一条采集记录 |
| GET | `/preview?applied_family=codex` | 预览独立启用快照，包括来源记录已删除的情况 |
| POST | `/apply` | `{"record_id":"…"}` |
| POST | `/apply` | 完整编辑值（可另含 `"timezone":"Asia/Shanghai"`）：`{"family":"codex","headers":{"User-Agent":"…","Originator":"…","X-Codex-Beta-Features":"…"},"turn_metadata":{"installation_id":"…"}}` |
| POST | `/preview` | 与编辑值保存相同的参数，只计算、不保存 |
| POST | `/delete` | `{"record_ids":["…","…"]}`，单条删除也使用数组 |
| POST | `/disable` | `{"family":"claude"}` 或 `{"family":"codex"}` |
| POST | `/gatekeeper` | `{"codex_min_version":"0.160.0","claude_min_version":""}` |
| POST | `/recover` | `{}`，恢复中断的原生操作 |

`status.classes` 是 DSH 等无身份快照调用方的最近请求观察，只读：包含 `class`、key 标签、UA、会话令牌与规范化 id、上游、模型、时间、尝试次数、结果和应用快照 id。它不参与应用、删除或原生配置，也不进入历史快照；页面的“客户端类别观察”面板直接展示这些行。

编辑值提交采用完整替换，不是增量合并。Codex 四个身份字段部分填写时，应用及预览返回 `400` 并列明缺失字段，不修改当前配置；`{"family":"codex","headers":{}}` 或 `{"family":"claude","headers":{}}` 等同对应渠道的 `/disable`，还原受控字段的应用前配置并删除活动快照。至少提交 `headers`、`turn_metadata` 对象或 `timezone` 字符串；值必须是字符串，`null`、重复成员、大小写重复头、控制字符和白名单外字段均拒绝。草稿请求上限 512 KiB，字段长度和数量沿用采集限制。Claude 字段保持独立，可手动添加除 `X-Stainless-Async` 之外的 `X-Stainless-*`。

`status.editable_fields.codex.timezone=true` 表示支持时区编辑；记录与生效配置中的 `timezone` 是可选字符串。预览包含 `environment_time`（`input` / `result`）和 `last_timezone_rewrite`，发送前日志参考包含 `reference.environment_time`；均以 `timezone`、`current_date` 的 `value/absent/unknown` 状态及 `message` 说明结果，不暴露正文。

可选 `source_record_id` 用于保留来源信息和对应 key 的预览场景；它不决定应用范围，也不要求历史记录始终存在。`record_id` 快照应用请求不能与编辑值混用。`status.applied[family]` 保留 `record`（实际应用值）、`applied_at`、`native` 以及 `source`，其 `kind` 为 `snapshot` / `edited` / `manual`；有来源时包含 `record_id` 及可用的原始 `record` 副本。纯手动配置没有调用方标识或采集时间，不会进入历史记录列表。

GET 预览只能指定一种来源。预览响应包含 `scenario`、`rows`、`reference`、`native_plan`、可选 `native_warnings`、`rewrite_rules` 和可选 `last_rewrite`；`native_warnings` 提示应用快照会删除的非空 Codex 原生字段；每个对照值的 `state` 为 `value`、`absent` 或 `unknown`。`rows.record` 表示本次提交的编辑值或选中记录值。`status` 另含 `gatekeeper` 和 `recovery_required`。预览读取失败不会阻塞正常请求，原生写入失败不会静默降级为 after。

`rows.native` 固定为内置默认值，`rows.final` 为当前草稿的应用预测。installation_id 行附带可选 `locations` 数组，每项包含 `location`、`input`、`final`；位置固定为 `header`、`body_turn_metadata`、`body_installation_id`。有可靠输入时，汇总结果在至少一个位置包含该成员时显示预测值，全部缺失时为 `absent`；没有可靠输入或无法计算时为 `unknown`。路径及既有字段名保持不变。

Codex 预览包含 `derived_fields`（当前预测）、`last_plugin_rewrite`（最近钩子观测）、`reference.derived_fields`（发送前日志值）。三者含 `available`、`source`、`message`、`user_agent`、`platform` 和 `fields`；每个字段含 `name`、`location`（`header` / `body`）、`value`，对照另含 `input` 与工作区 `path_mappings`（`from` / `to`）。`value/absent/unknown` 分别表示对应阶段的具体值、缺失和无法确定，不表示发送成功与否；工作区用 `paths` 数组表示完整路径。`scenario.reference_scope` 为 `caller` 或 `channel`，`scenario.key_label` 为参考 key 的脱敏标识。编辑白名单保持不变。

预览中的 `cpa_version` 是实际 CPA 版本，`rule_version` 是内置参数与规则来源版本。版本不同时，预览及应用／停用／恢复的成功响应可附带字符串 `version_warning`；没有提示时省略该字段，操作成功仍返回 `ok: true`。日志参考的版本提示单独放在 `reference.version_warning`。这些提示不持久化，不要求数据迁移；没有待恢复内容的恢复操作直接成功，不读取 CPA 版本。

操作参数无效返回 `400`；应用/预览来源不存在返回 `404`；并发修改冲突返回 `409`；保存失败返回 `500`；原生接口不可用返回 `502`；数据保护或恢复未完成返回 `503`。

## 验证

```sh
make check
make build
make integration CPA_BIN=/path/to/official/CLIProxyAPI
UI_SMOKE=1 make integration CPA_BIN=/path/to/official/CLIProxyAPI
```

集成测试在临时目录启动官方 CPA，使用假 key 和本地模拟上游，不操作现有服务。覆盖原生配置保存与恢复、Claude Stainless/Beta、Codex HTTP/SSE 元数据同步、版本拒绝、日志参考和时区改写。流生命周期回归覆盖多轮 WS、429 换凭证重放、断连、SSE 重试及日志关联、静态 executor 和在途热切库。单元测试另覆盖未知元数据原样透传、旧观测清理、四字段组合校验、JSON 字节保真、路径消歧、快照隐私、SemVer、ETag 冲突、部分失败回滚、崩溃恢复，以及旧数据格式拒绝。

兼容性回归已使用官方 v8.1.31，验证凭证自定义头在 HTTP/SSE/WS 中的优先级、配置生命周期不修改凭证头、应用后新增 API-key 的 UA/Beta 补充、Codex 非空 `header-defaults` 的删除与恢复、预览删除提示，以及 Claude 软件版本与预览结果。另验证 Claude `never` 模式下的配置基线回退、较新软件版本保留及设备缓存绕过，`cli` 与 `cli-bg` 请求及预览边界，以及 `sdk-cli` cloak 入口点对 User-Agent 的实际改写和预览 `unknown`。单元测试覆盖 schema 12 宿主注册／重配置、schema 13–16 宿主兼容和旧宿主拒绝、Claude cloak 入口点解析、外部修改冲突、热切换保护及旧数据格式拒绝。

浏览器测试使用 Playwright，可通过 `PLAYWRIGHT_MODULE` 或 `PLAYWRIGHT_MCP_ENDPOINT` 指定已有安装或浏览器服务。覆盖按 key 分组、快照填入后编辑、完整手动配置、部分字段禁止保存、清空后停用、时区依赖身份快照、失败后保留草稿、渠道切换、自动刷新保持输入焦点、预览竞态、Codex 非空原生字段删除提示与取消确认、批量删除、删除后继续编辑、窄屏与深色布局，以及同源鉴权桥和回退。常规检查还覆盖每组历史淘汰、并发采集、原子持久化、失败回滚、日志歧义和敏感信息过滤。

## 变更记录

### 1.4.4

- 适配官方 CPA v8.1.31：内置参数／规则来源同步到 v8.1.31，最低兼容基线保持 v8.1.20 / schema 12；Go SDK 依赖固定为 v8.1.31，同步其 `github.com/MoeForge/moego v0.1.0-alpha.6` 依赖；插件仍只导出 ABI 1 入口、按 schema 12 注册。
- Claude 内置指纹基线 User-Agent 同步为 `claude-cli/2.1.351 (external, cli)`；复核其余 Claude 与 Codex 内置默认值、`header-defaults`、`disable-codex-cloaking` 与 Claude 原生入口点校验，未发现其他受控字段变化。
- 记录 v8.1.30 的 schema 16 会话绑定恢复能力与 `routing.cooldown.status-code`、v8.1.31 的 ABI 2 native bridge 调整；插件未启用新能力，`/v8/management/config` 的 ETag／`X-CPA-VERSION` 与请求日志格式保持不变。
- 兼容性回归改用官方 v8.1.31，并补充内置参数与版本基线回归测试。

### 1.4.3

- 适配官方 CPA v8.1.29：内置参数／规则来源同步到 v8.1.29，最低兼容基线保持 v8.1.20 / schema 12；Go SDK 依赖同步固定为 v8.1.29（只使用 `sdk/pluginabi` 与 `sdk/pluginapi`，schema 15 向后兼容 schema 12）。
- 复核 Claude／Codex 指纹默认值、`header-defaults`、`disable-codex-cloaking`、ETag／`X-CPA-VERSION` 与请求日志格式均未变化；记录 v8.1.26–v8.1.29 的 schema 15 会话绑定建议、`/v8/management/plugin-routes`、`client.codex.extra-user-agents`、`config.yaml?raw=true` 与 Codex 视频上传／读取不改变插件契约。
- Codex 应用快照不再写入 `oauth.providers.codex.header-defaults`，UA／Originator／Beta 统一由 after 在所有请求中按快照提供；仍需写入 `upstream.codex.disable-codex-cloaking` 及配置中已有 API-key 的开关，阻止 CPA 内置伪装改写 UA／Originator。
- 应用或切换 Codex 快照时删除 `oauth.providers.codex.header-defaults` 下已存在的非空 `user-agent`／`beta-features`，停用或切换时恢复原值；预览返回 `native_warnings`，管理页在应用前弹窗确认非空字段将被删除。
- 使用 Codex 模型的非官方客户端与官方客户端统一使用渠道快照中的 `X-Codex-Beta-Features`，不按客户端类别区分。
- 兼容性回归改用官方 v8.1.29，并补充 Codex 原生 `header-defaults` 删除／恢复与预览提示测试。

### 1.4.2

- 适配官方 CPA v8.1.25：内置参数／规则来源同步到 v8.1.25，最低兼容基线保持 v8.1.20 / schema 12；Go SDK 依赖继续固定 v8.1.22，因插件使用的 ABI 包在两者之间逐字节相同。
- 复核 Claude／Codex 指纹默认值、`header-defaults`、`disable-codex-cloaking`、ETag／`X-CPA-VERSION` 与请求日志格式均未变化。
- 预览识别 v8.1.24 新增的凭证项 `http-to-websockets`：普通 HTTP 请求可能改经上游 WebSocket 传输时按握手路径计算 `beta-features` 默认值，并在场景说明中区分“允许 WebSocket”和“可能转换传输”。
- 区分配置文件 API-key 与文件凭证 API-key：按 CPA v8.1.25 的 `auth_kind` 分类，文件凭证显式声明为 API-key 时不再套用 OAuth `header-defaults`，同时仍由 after 补充渠道 UA；预览会注明该分类。
- 兼容性回归改用官方 v8.1.25。

### 1.4.1

- 适配官方 CPA v8.1.22：Go SDK 与内置参数／规则来源同步到 v8.1.22，最低兼容基线保持 v8.1.20 / schema 12。
- 复核 Claude／Codex 指纹默认值未变化；v8.1.21 新增的 schema 13 可选省略请求体、`caller-system-as-reminder` 与 Meta 连接池配置不影响插件管理的请求头字段。
- 兼容性回归改用官方 v8.1.22，并新增 schema 13 宿主注册测试。

### 1.4.0

- 按 `User-Agent` / `Originator` 区分 Codex、Claude、DSH 与未知客户端；`codex_exec/`、`codex_atlas/`、`codex_chatgpt_desktop/` 归入官方类，不再补造。
- Codex 补齐收敛为显式 `IdentityPlan`（`identity_plan.go`），按成员分组过滤，输出与原实现逐字节一致。
- 新增 DSH 只读类别观察与 `/status.classes`，管理页增加对应面板并改版。
- session 派生顺序改为 `prompt_cache_key` 优先（`session_derivation.go`）。
- 标题辅助请求不再套用完整 turn 身份：优先识别 DSH 的 `X-Dsh-Request-Purpose: session-title` 头并在发往上游前删除，缺失时退回标题指令前缀检测。
- 存储格式（`custom-header/v1`）、配置结构与已应用快照均不变。
