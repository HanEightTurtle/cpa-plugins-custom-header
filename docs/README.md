# 项目文档

`docs/` 只记录当前已落地的项目状态和跨环境复用的知识，不记录本机路径、账号、临时调查或历史过程。先按下面的层级判断内容归属；同一条约束只在能决定它的最高层写一次，低层文档用链接引用。

| 层级 | 文档 | 记录内容 | 不重复记录 |
| --- | --- | --- | --- |
| 项目级 | [project.md](project.md) | 项目定位、当前版本与兼容基线、范围与非目标、仓库与文档约定、流程与问题复核 | 模块字段、函数级实现 |
| 架构级 | [architecture.md](architecture.md) | 插件与 CPA 的边界、请求和配置流、数据归属、跨模块设计选择 | 单个模块参数细节、源码行级流程 |
| 模块级 | [modules/config-and-native.md](modules/config-and-native.md) · [modules/collection-and-preview.md](modules/collection-and-preview.md) · [modules/storage-and-lifecycle.md](modules/storage-and-lifecycle.md) | 配置与原生写入、采集与预览、存储与生命周期各自的职责、接口、失败语义和验证方式 | 项目级/架构级已声明的约束 |
| 代码级 | [code/implementation.md](code/implementation.md) · [code/client-classes.md](code/client-classes.md) | 源码模块职责、状态不变量、边界分支、客户端分类规则与测试触点 | 上层约束的复述 |

本机部署、宿主挂载路径和跨项目维护放在本地忽略的 `AGENTS.md` 与 `.local/`；会话临时脚本和文档放在忽略的 `temp/<会话 ID 或标题>/`。正式结论落地后再更新对应层级文档。

## 主题索引

| 主题 | 入口 |
| --- | --- |
| 项目范围、版本基线、文档约定 | [project.md](project.md) |
| 通用流程、特殊场景、问题桶与两问 | [流程与问题复核](project.md#流程与问题复核) |
| CPA 生命周期、管理 API、Web UI、数据边界 | [architecture.md](architecture.md) |
| 应用配置、原生字段、时区、版本门禁、恢复 | [modules/config-and-native.md](modules/config-and-native.md) |
| 客户端识别、采集、快照、预览与发送前日志、管理 API 语义 | [modules/collection-and-preview.md](modules/collection-and-preview.md) |
| 数据格式、容量与落盘、热切换与生命周期 | [modules/storage-and-lifecycle.md](modules/storage-and-lifecycle.md) |
| 源码地图、不变量、回归测试 | [code/implementation.md](code/implementation.md) |
| 客户端分类（UA）规则 | [code/client-classes.md](code/client-classes.md) |
| 构建、配置、使用与完整字段说明 | [README.md](../README.md) |

## 文档核对

- 修改 CPA 兼容基线、SDK/schema 或内置参数来源时，同步 [project.md](project.md#当前状态与兼容基线)、[modules/config-and-native.md](modules/config-and-native.md) 与回归测试。
- 修改采集字段、客户端分类、快照或预览语义时，同步 [modules/collection-and-preview.md](modules/collection-and-preview.md)、[code/client-classes.md](code/client-classes.md) 和对应测试。
- 修改数据格式、限制或原子写入时，同步 [modules/storage-and-lifecycle.md](modules/storage-and-lifecycle.md) 与 `store_test.go`、`lifecycle_test.go`。
- 配置字段、默认值和用户操作说明以 [README.md](../README.md) 为准；本目录只保留约束的归属和跨模块知识。
