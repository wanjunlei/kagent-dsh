# DSH kagent adapter

将 DeepSeek Harness 接入官方 kagent BYO runtime。当前适配基于 DeepSeek，其他模型是否正常工作未知。Go 负责 A2A/TaskStore 和进程生命周期，DSH 执行任务；会话、文件和检查点保存在 Actor `/data`，由 Substrate 自动持久化恢复。

[设计文档](docs/design.md)包含架构、关键取舍、配置、代码结构和支持范围。
