# DSH-kagent 适配器设计

## 架构

官方 kagent UI/CLI/A2A 客户端 → API/gateway → DSH Go adapter → DSH。一个 BYO 镜像部署在一个 Actor 内，复用官方 UI/API/Controller/CRD/SDK，减少重复实现和平台分叉的维护成本。

| 组件 | 职责 |
| --- | --- |
| kagent Controller | 解析官方 CRD，编译 bootstrap/egress/revision，准备 Agent |
| kagent API/gateway/UI | 公共 Session、A2A Task/Context/历史、路由与页面交互 |
| Substrate | Actor 调度、隔离、自动空闲休眠、快照持久化与恢复 |
| Go adapter | A2A gRPC:80、/readyz:8081、官方 TaskStore、DSH ACP 及子进程/待决状态 |
| DSH 插件和辅助程序 | 模型策略、工具、HITL、子 Agent、文件和压缩等执行侧适配 |

每轮由 Go 启动 DSH ACP；轮次结束或进入待决交互时关闭、等待并落盘。两个插件入口由 DSH 加载，内部 JS 模块在导入方进程执行；MCP bridge、远端续接和 Python 转换器为按需启动的独立子进程，均位于同一 Actor。通过 DSH 原生扩展点完成执行侧适配，保持 kagent 平台原样。

DSH 决定原生会话/附件/检查点格式；adapter 将原生身份与公共 Task/Context 关联，私有数据写 `/data`，由 Substrate 持久化。不另建 Controller、worker、会话数据库、快照对象存储客户端、Secret 权限服务或 KMS；S3 制品读取复用官方 materializer，与 Actor 快照分开。每轮启动存在进程开销，但能明确关闭落盘边界，使恢复依赖持久化数据而非进程内存。

同 Actor 串行；Shared 子 Agent 的模型、提示词、工具、技能按 preset 分作用域，文件/进程权限仍共享 Actor。审批保存精确操作、配置指纹和归属，恢复保持原 Task/Context/原生 ID。未知结果、关闭失败或会话丢失不自动重放或补建替代会话，优先避免重复副作用；不确定状态需人工确认或新建 Session。

## 配置设计

模型、提示词、MCP、子 Agent 和 Skills 复用 kagent 编译配置，内部路径使用镜像约定，避免增加重复配置入口。镜像、WorkerPool、快照策略和 Secret 引用按目标环境填写，见[完整示例](../examples/first-two.json)和[安装步骤](../README.md#安装与升级)。

### 默认行为

普通部署使用以下默认值，无需逐项设置环境变量：

| 项目 | 默认行为 |
| --- | --- |
| 问答 | 开启，使用官方 HITL |
| 工具执行 | native 模式，ACP 权限回调默认 deny |
| MCP | 按 kagent 绑定与工具白名单接入；保留已有 prompts/resources/tasks 支持 |
| 文件处理 | 开启附件与内置文件工具，使用镜像内转换器 |
| 执行时限 | 每轮 600 秒，关闭等待 120 秒 |
| 路径 | 使用镜像约定的程序、插件和转换器路径，Actor 数据保存在 /data |

### 常规可选项

仅在需要改变策略时，在 Harness.spec.env 配置：

| 变量 | 未配置时 | 用途 |
| --- | --- | --- |
| DSH_NATIVE_APPROVAL_TOOLS | 不额外指定原生工具审批 | 逗号分隔工具名，例如 write,edit,bash；MCP 审批仍使用 kagent 的 requireApproval |
| DSH_CONTEXT_COMPACTION | 沿用编译策略，均无则关闭 | BYO 压缩策略，见下文 |
| DSH_TURN_TIMEOUT_SECONDS | 600 秒 | 调整每轮执行时限，范围 1..86400 秒 |

#### BYO 压缩

DSH_CONTEXT_COMPACTION 接收 JSON 对象：

| 示例值 | 含义 |
| --- | --- |
| {} | 开启默认策略：每 8 个完成回合压缩，保留 2 回合重叠 |
| {"enabled":false} | 关闭 |
| {"compactionInterval":16,"overlapSize":2} | 自定义回合策略；interval 为 1..1024，overlap 非负且小于 interval |
| {"tokenThreshold":32000,"eventRetentionSize":20} | 按 token 触发，两项须同时为正，保留数量最多 32768 |

默认使用当前 Agent 的模型。env 策略与编译 compaction 不能同时配置。部署示例只设置 `{}`，其余选项均省略。

### 特殊部署

自定义镜像、开发调试和专项扩展的现有覆盖渠道保留，默认无需使用。内部路径、原生执行模式、转换器和扩展协议等不列为常规用户配置；模型配置优先使用 ModelConfig。

配置变更通过新 revision/新 Session 生效。

## 代码结构

| 目录 | 内容 |
| --- | --- |
| cmd/dsh-kagent | Go 入口、bootstrap 和私有 helper |
| internal/acp、internal/adapter | 原生进程协议；配置/会话/事件/工具/HITL/持久化 |
| runtime/plugins | kagent.mjs 主插件、compaction.mjs 可选压缩插件 |
| runtime/modules | approvals、input、files、agents、mcp、model、transport、extensions、memory 内部实现 |
| runtime/helpers | mcp-bridge.mjs、remote-resume.mjs 独立 Node 程序 |
| runtime/converters | dsh-convert.py，Python 转换器 |
| tests/node | Node 协议回归与相邻夹具；Go 单元/原生测试及夹具保留在 internal/adapter |
| scripts、deploy、examples | 本机构建/测试；镜像依赖；通用 CRD 示例 |
| third_party/licenses | 第三方许可证；依赖源码由 Go modules/npm 管理 |

`.mjs` 是 ES module 扩展名，只有 plugins 中两个入口是本项目 DSH 插件。资源定位统一使用 internal/adapter/runtime_layout.go 的 runtimeFile；源码身份由 scripts/source_manifest.py 递归计算。默认行为见[配置设计](#配置设计)。

## 能力分类

基线固定为 kagent v1.0.1、api.kagent.dev/v1alpha3、DSH 0.2.1-rc.5，使协议映射与恢复行为有明确的版本边界。官方 BYO 可不消费行为配置；本项目选择 CRD 管理 DSH，因此把下列选定路径作为交付要求。当前适配基于 DeepSeek，其他模型是否正常工作未知。

| 类别 | 既定清单 |
| --- | --- |
| 必需 B01—B10 | B01 配置/部署/revision；B02 A2A/就绪；B03 Task/Context/事件；B04 原生会话/文件持久化；B05 串行/取消/超时/收尾；B06 当前模型/提示词/真实 usage；B07 配置的 MCP 工具/白名单/requireApproval；B08 egress/CA/origin/凭据；B09 审批/问答/精确冷恢复；B10 官方 UI/API/历史/基本诊断 |
| 非必需但有价值或常用 | V01 Shared；V02 Skills/标准 Plugins 与 OCI/Git/目录制品；V03 文件/图片公共协议及原生附件；V04 主动远端 A2A；V05 PDF/OOXML/OCR；V06 MCP prompts/resources、SSE/stdio、动态发现和活连接缓存更新；V07 MCP 表单/URL 补充信息与非法重答；V08 上下文压缩；V10 扩展模型诊断 |
| 其他既有专项/兼容 | O01 其他模型相关代码（可用性未知）；O02 扩展鉴权/多候选/组织 header；O03 MCP tasks/roots/sampling/wait/协议翻译；O04 PTC/多层包装审批；O05 Claude 格式/Hooks；O06 Cordis；O07 旧 Office/音视频/英文 ASR；O08 向量记忆；O09 价格估算；O10 S3 制品源 |

分类决定维护范围，不改变现有代码和开关。旧 C01—C04 是 V01—V04 选用后的正确性约束；选用任何可选能力后，取消、审批、所有权、持久化与结束等待仍必须正确。V09 定制前端按钮已移出交付，仅历史编号保留。

## 契约与限制

- 配置通过官方公开字段或 Harness.env；新 Session 使用新 revision，旧 Session 不自动迁移。Ready 后必须有实际 gateway/A2A 调用和自动 durable VOLUMES 恢复，具体流程见 [README](../README.md#安装与升级)。
- 平台原样使用；文件/图片保留 FilePart/Artifact 和原生附件，页面入口按官方已有能力使用，不增加专用上传、Skip 或额外自定义按钮。
- 公共问答遵守官方 SDK 的关联、完整题数、非空答案和单选基数；空数组不是公共跳过/取消。非法输入不消费待决状态，可合法重答；取消用标准 Cancel。
- 不支持 outputSchema、outputSchemaFrom、outputSchemaStrict、strictOutputSchema。MCP 工具 schema 和输入表单不在此排除项。
- MCP 只宣告配置启用且上游实际支持的能力；旧同步 RPC 不保证跨进程恢复，订阅不跨休眠保留后台消费者。sampling 仅当前模型文本，不开放 sampling.tools/外部上下文。
- PTC/包装工具最多 64 层；不恢复 JavaScript 栈/变量/Promise/原程序尾部，不保证前缀回滚或分布式 exactly-once。
- Shared 不等于 Actor 内文件隔离；v1.0.1 未服务的 Dedicated agentRef 不算支持。默认 BYO 压缩不要求向量库或完整平台 memory 引擎。
- 文档转换不保证布局往返/公式重算，ASR 默认英文，视频为帧 OCR/音轨转写；不是通用视频理解。Claude 格式只覆盖已映射事件，不等于完整 CLI。
- 当前本地验证不代表生产 HA、宿主故障、商业 IAM/存储或长期压测通过。证据按实际源码/镜像和验证层级解释。

B01—B10 的选定路径和已启用的可选契约通过、限制有明确失败行为，即满足本轮范围。只有用户选用新能力、现有契约缺陷或明确升级才变更清单，不按协议新增功能自动扩展。

kagent Go SDK 由 [go.mod](../go.mod) 固定为 `v0.0.0-20261111150159-558e3d761d8e`，对应 v1.0.1 的提交 `558e3d761d8ed2b0d23bfef1867a9d1915210121`，校验和保存在 go.sum。源码通过 GOPROXY 下载到 Go 模块缓存，不在项目内复制。保留 `go.ate.dev/substrate` 到官方 `github.com/kagent-dev/substrate v1.0.0` 的模块映射，与 SDK 上游配置一致；依赖模块的 replace 不会自动传递到主模块。上游依据为该提交的 [harness/README.md](https://github.com/kagent-dev/kagent/blob/558e3d761d8ed2b0d23bfef1867a9d1915210121/go/harness/README.md)、harness/runtime、adk/pkg/app 和 core/internal/translator。GOPROXY 的本机配置方式见 [README](../README.md#开发与测试)。
