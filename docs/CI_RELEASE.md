# CI 与镜像发布

PR 保留独立 `CI` 的 `Detect Changed Paths`、`Backend Quality & Tests`、`Frontend Quality & Build`，按路径运行。`Docker / Build and Push Docker Image` 在 PR 上汇总两个平台的构建结果，不登录、不推送。代理桥运行单元与回环测试，显式排除需外部服务的 SSTP 测试；签名器单测只测无原生依赖的监听策略，完整签名器仍由 Docker 构建编译。

推送 `main` / `master`、`v*` 标签、每日或手动 Docker 运行，均由 `Docker / Release Quality` 复用**同一提交**的 `CI`。不再为同一次分支推送重复启动独立 CI。后端（含 `gofmt`、`go vet` 与 `-race` 测试）、前端（含提交资产比对）、代理桥、签名器监听四项必须实际成功，且四个 checkout 的提交都等于事件 SHA，才允许发布。手动选择 `CI` 仍只检查，不发布。若仓库另有要求独立 push 检查的规则，请核对新名称；不会自动修改分支保护。

- Linux amd64 / arm64 与质量检查并行，分别用 GitHub 托管的原生 Ubuntu 24.04 runner 构建，缓存分开。构建不拿发布凭据。非 PR 的每个平台上传本次运行的 OCI 制品，保留两天；过期后应重跑整次工作流。
- GHCR 总是发布目标；Docker Hub 仅在两项既有凭据均配置时加入。若登录成功后仍报 `permission_denied: write_package`，检查已有 GHCR 包的 **Package settings → Manage Actions access** 是否给当前仓库 **Write**。工作流声明 `packages: write` 不能代替包本身的授权。
- 只有**当前默认分支**能写 `latest`。`main`、`master`、`v*` 各保留其引用标签，另有兼容的 `sha-<短 SHA>`。手动选择其他分支/标签时别名加 `branch-` / `tag-`，不能伪装成 `latest`；不能无损表示为 Docker tag 的名称使用 `ref-<完整引用哈希>`。
- 只有发布任务串行排队。登录前核对本地 checkout 与远端引用（含注释标签解引用）；核验两份制品的架构与提交后按摘要上传，再次核对引用后才给多架构清单打标签。旧提交、制品不匹配和上传失败均会报错。复核与写标签不是原子操作，跨仓库也非事务；失败时可能留下未打标签的内容。SHA 标签标记源码，不保证同一 SHA 每次构建的镜像摘要不变。
- 上述约束作用于执行**新工作流**的提交，不能追溯改写指向旧工作流提交的历史标签。本门验证源码和分发包，并构建镜像；它不是已推镜像的容器启动测试，也不部署服务。
