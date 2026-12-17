# DSH kagent adapter

将 DeepSeek Harness 接入官方 kagent BYO runtime。当前适配基于 DeepSeek，其他模型是否正常工作未知。Go 负责 A2A/TaskStore 和进程生命周期，DSH 执行任务；会话、文件和检查点保存在 Actor `/data`，由 Substrate 自动持久化恢复。

[设计文档](docs/design.md)包含架构、关键取舍、配置、代码结构和支持范围。

## 开发与测试

Linux、Go 1.27.3、Node 24.14.0（.nvmrc）、npm；镜像需要 Docker。Go 依赖由 go.mod 固定版本、go.sum 校验，kagent SDK 直接通过 Go modules 获取；npm 依赖由 package-lock.json 固定。真实 DSH 另需 bubblewrap、可用 user/mount namespace 和转换工具，版本见 deploy/converter-package-lock.json。

```bash
make doctor
make deps
go env -w GOPROXY=https://goproxy.cn,https://proxy.golang.org,direct
make go-deps
make check
make test
make vet
make build
```

GOPROXY 是本机 Go 工具链配置，也可通过同名环境变量覆盖。保持默认校验和验证开启。

产物与报告写 `.build/`，`.env.example` 不自动加载。构建固定 CGO_ENABLED=0、-trimpath、-buildvcs=false；DSH_GO/DSH_GO_JOBS 可指定编译器和并行数（默认 2），DSH_BUILD_DIR 可覆盖产物目录。Go module 暂为 example.com/dsh-kagent；项目采用 [Apache 2.0](LICENSE) 许可证，第三方许可见 [NOTICE](NOTICE)。

| 检查 | 命令 | 边界 |
| --- | --- | --- |
| 本机检查 | make check / make test / make ci | 语法、Go 单元、tests/node 协议测试，不访问集群/商业模型 |
| 完整原生 | make test-native | 真实 DSH + 受控服务；必须保留实际 sandbox 隔离 |
| 镜像 | make test-node-image / make test-contract-image | 镜像内 Node 全集及真实 DSH 问答契约 |

原生预算 DSH_NATIVE_TEST_TIMEOUT 默认 1800s；DSH_NATIVE_TEST_RUN 可指定子集，但子集不作为完整验收。问答契约测试入口为 internal/adapter/hitl_contract_test.go。

本地候选依次验证，所有镜像命令使用同一 DSH_IMAGE 标签：

```bash
make check
make test
make test-native
DSH_IMAGE=dsh-kagent:dev make image
DSH_IMAGE=dsh-kagent:dev make test-node-image
DSH_IMAGE=dsh-kagent:dev make test-contract-image
DSH_IMAGE=dsh-kagent:dev make verify-candidate
```

image 只构建 Linux/amd64 并核对二进制摘要，不推送/部署。DSH_DOCKER_NETWORK 默认 host；DSH_BUILD_DOWNLOAD_PROXY 默认 false，设 true 显式沿用 HTTP(S)_PROXY 下载系统依赖。系统包按签名索引和 SHA-256 校验，npm 代理与运行时 egress 分开设置。其他架构另行验证。

## 镜像自动发布

[Publish image](https://github.com/wanjunlei/kagent-dsh/actions/workflows/publish-image.yml) 使用 GitHub 托管的 Linux runner，复用 `make image` 构建 linux/amd64 镜像并核对内置二进制后，发布到 `hub.kubesphere.com.cn/kubesphere/kagent-dsh`。

- 推送 main：发布 `latest` 和 `sha-<完整提交 SHA>`。
- 推送 `v*` 标签：发布同名版本标签和 SHA 标签，保留 main 的 latest。
- Actions 页面手动运行：按选定分支或标签使用上述规则，其他分支只发布 SHA 标签。

认证读取 GitHub 仓库的 Actions Secrets：`REGISTRY_USERNAME` 和 `REGISTRY_PASSWORD`，对应具有 `kubesphere/kagent-dsh` 推送权限的用户名和密码或令牌。工作流先登录仓库，再执行构建；GitHub 权限仅需 `contents: read`。每次发布的标签与 digest 显示在运行摘要中，可用 `hub.kubesphere.com.cn/kubesphere/kagent-dsh@sha256:...` 部署。镜像访问权限由仓库管理，私有镜像需要拉取凭据。

自动发布只验证构建及二进制一致性，不代表完整原生或集群验收通过。

## 安装与升级

复用完整 Kubernetes、官方 kagent 1.0.1、Substrate 1.0.0、WorkerPool、快照配置和已有 Secret；DSH 固定 0.2.1-rc.5。模板仅引用已有 Secret 的 OPENAI_API_KEY。

1. 将已验证镜像推送到节点可拉取的仓库并取得 digest。
2. 复制 [examples/first-two.json](examples/first-two.json)，修改镜像 digest、namespace、Secret 引用、WorkerPool 和 snapshotPolicy 占位值；保持所有资源引用一致。
3. 通过官方 CRD 绑定实际所需 MCP、Shared 或远端 egress；模板默认只含 ModelConfig/Harness/Agent。

```bash
cp examples/first-two.json /tmp/dsh.local.json
# 按上述步骤编辑副本；确认 kubeconfig 指向目标集群
kubectl --kubeconfig /path/to/config apply --dry-run=server -f /tmp/dsh.local.json
kubectl --kubeconfig /path/to/config apply -f /tmp/dsh.local.json
kubectl --kubeconfig /path/to/config -n kagent wait --for=condition=Ready agent/dsh-example --timeout=240s
```

模板仅设置一个可选的 BYO 压缩开关 `{}`，使用默认 8/2 策略；问答默认开启，其余执行、文件处理和路径使用适配器默认值，见[配置设计](docs/design.md#配置设计)。变更只影响新 revision/新 Session，旧 Session 保持原版本；不手改 Controller 生成配置。

验收除 Ready 外，还需实际调用、工具/HITL、自动空闲 `ACTOR_STATE_SUSPENDED`、`durable=true`、`SNAPSHOT_FIDELITY_VOLUMES`，恢复原 Task/Context/原生会话并清理测试资源。手工 suspend 不替代自动休眠；未知发送、关闭落盘失败先核对实际状态，避免盲目重放副作用。
