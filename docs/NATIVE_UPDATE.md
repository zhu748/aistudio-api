# Linux 独立程序：跟随 main 更新

**不需要自己签名、设置发布公钥或手工创建 Release。** 官方仓库每次推送 main 后，用 GitHub Actions 构建并自动生成来源证明。只有最新提交通过对应的构建、测试和证明核验，管理页才会提供更新。不追赶旧的成功任务，不自动安装。最新版还在构建、核验失败或下载不可用时，当前服务保持不变。

能显示 Go 提交不等于能安全覆盖程序。普通 `go build`、`go run`、本地修改、缺少 Git 构建记录、Windows EXE、macOS 和容器都不会被自动接管。Windows 需要独立的进程锁定与替换方案。此通道只支持单实例 Linux amd64 / arm64，非 root 专用账号，支持目录锁、原子重命名和 fsync 的本地文件系统。**没有后台自动更新，没有零停机承诺。**

## 网络与代理（可选）

默认直连。若所在网络要求使用经管理员批准的出站代理，在 `launcher install` 前设置以下环境变量，并在运行 `launcher start` 的服务管理器中配置相同的值。示例仅适用于本机已有该代理的情况：

```sh
export AISTUDIO_NATIVE_HTTPS_PROXY=http://127.0.0.1:3128
```

- 只接受 `http://主机:端口` 或 `https://主机:端口`，代理须支持 HTTPS CONNECT，不含账号、密码、路径、查询或片段。更新不读取全局 `HTTP_PROXY`、`HTTPS_PROXY`、`NO_PROXY` 或模型代理。配置无效、代理拒绝或连接失败时，停止本次更新，不改走直连。既有安装仍能离线启动。
- 代理须允许 `api.github.com`、`ghcr.io`、`pkg-containers.githubusercontent.com` 的 443 端口。首次安装还需 `tuf-repo-cdn.sigstore.dev` 和 `tuf-repo.github.com`。配置代理时，启动器仅在 `gh attestation trusted-root` 运行期间临时监听本机 IPv4 回环随机端口，以一次性凭据限制连接，仅为这两个 TUF 域名转发 CONNECT。TLS、TUF 和来源证明仍须验证，不使用解密流量的代理。
- 初装失败时按提示区分 GitHub API、TUF 与 GHCR 阶段。DNS、连接、代理拒绝或 TLS 错误先检查网络、系统时间及证书；限流请等待恢复。初装匿名读取，面板令牌只在安装后生效。元数据或来源核验失败请检查官方构建、架构和固定版本的 gh，不要跳过验证。
- 旧版启动器不会自行升级。已使用 main 推送版但需要代理时，启动器和网关均须支持本变量；先停机备份，按下方迁移说明在新的安装目录重新安装，再按需恢复运行数据。

## 首次安装

1. 先备份并停用旧进程。使用独立的非特权账号、真实且不可被其他用户改写的家目录。不要与无关程序共享账号或可写目录。从已核实的源码按项目 Go 版本构建独立启动器（不会跟随网关自动替换）：

   ```sh
   umask 077
   base="$HOME/.aistudio-api"
   mkdir -m 700 "$base" "$base/runtime"
   go build -o "$base/launcher" ./cmd/aistudio-launcher
   ```

2. 从 [GitHub CLI 官方 2.107.0 发布页](https://github.com/cli/cli/releases/tag/v2.107.0) 下载对应的 Linux tar.gz。先校验压缩包的 SHA-256，再将其中的 `bin/gh` 安装为 `$base/gh`，权限 0500。只用官方原件，禁用软链接、硬链接和组或其他用户写入。启动器另行校验程序本身的固定摘要，不搜索 PATH、不下载或执行安装脚本、不读取个人 gh 登录信息。以 amd64 为例：

   ```sh
   archive=gh_2.107.0_linux_amd64.tar.gz
   echo "3ff57ee1d323cf8ccb836f8fa4e59b9490aec0ebf596478e90f2ddd796bbb270  $archive" | sha256sum -c - &&
     tar -xOf "$archive" gh_2.107.0_linux_amd64/bin/gh > "$base/gh" &&
     chmod 500 "$base/gh" &&
     "$base/launcher" install
   ```

   arm64 将两处 `amd64` 改为 `arm64`，压缩包 SHA-256 使用 `2aa49071b5cc4665ae6f3af7d513f874fa9a648daf0aa4107f0630444ffbca1f`。初装使用匿名 GitHub API 查询 main 与本次工作流，通过 [gh attestation trusted-root](https://cli.github.com/manual/gh_attestation_trusted-root) 获取并固定官方 TUF 信任根，下载并验证此平台的最新官方程序。如需出站代理，请在运行安装命令前按上节配置。后续启动离线校验证明，无需登录 gh。若官方根或核验工具需要轮换，请审查并重新安装受信的新版启动器，不要手改信任根或状态文件。
3. 工作目录固定为 `$base/runtime/`。新安装会使用默认配置；迁移时由管理员停机、备份并恢复所需的 `config.yaml`、`data/` 及其他本地状态，先确认数据库和依赖兼容。不要让多个实例共写同一数据。程序内嵌配套管理页面；其他运行组件仍需单独安装和维护。将可选的签名服务和代理桥接程序安装在稳定的 `$base/runtime/bin/` 或系统路径，不要放在版本目录。此通道不能升级依赖、做不可逆数据迁移或恢复备份。
4. 在服务管理器中安全注入 `AISTUDIO_WEB_PASSWORD`，可选 `AISTUDIO_PORT`（1024–65535，默认 8080），将唯一启动命令设为 `"$base/launcher" start`，异常退出后允许延时重启该启动器，禁止另行拉起网关。不要手设内部控制标记、镜像/平台标记或配置、数据、认证、账号、状态、静态资源、转储、临时路径覆盖变量。网关默认监听所有网卡，启动前请用防火墙限制为仅允许本机或受信反向代理访问。GitHub 令牌可选，只用于官方 API 读取，不用于附件下载。

### 从旧版迁移

旧的 `release-key.pem` 安装与新信任模型不兼容，启动器不会自动转换、覆盖或删除旧安装。停机备份并移走原安装目录，在空目录按上述步骤重新安装，仅按需恢复 `runtime/` 下的持久数据。勿复制旧版状态文件、程序目录或信任材料。首次安装中断且尚未生成 `state.json` 时也按此处理。无法满足条件时走[手动更新](ONLINE_UPDATE.md#手动更新与回滚)。

## 切换与失败处理

- 管理密码登录，经同源 HTTPS 或本机回环进入 **系统与协议配置 → 版本与更新**。检查时比对当前提交与 main 的祖先关系、对应官方 push 工作流及本次尝试的测试和双架构发布结果。目标必须是当前提交的后继。使用可选 GitHub Token 时只需本仓库 Contents 和 Actions 读取权限；只用于官方 API 查版本和工作流，绝不用于下载程序。暂停流量、备份后再勾选确认。仍在处理模型请求或写入配置时拒绝切换。
- 启动器匿名读取 `ghcr.io/zhu748/aistudio-api` 中对应提交、工作流、尝试和平台的 `native-…` 标签。这里只使用 OCI 文件存储，不拉起容器、不连接 Docker。先验证清单和证明；确认后按完整摘要获取同一清单和原始程序，只允许 GitHub 的下载域名 `pkg-containers.githubusercontent.com`。在同一文件系统暂存，复核证明、长度、SHA-256、干净 Go 构建记录、提交和平台。最后复核 main、本次工作流和管理员会话。未通过不替换现有程序。
- 收到切换请求不等于已更新。旧进程先正常退出，再启动新进程；短暂停机，登录和 SSE 可能中断。启动器只控制自己创建的网关子进程。新进程须在 15 秒内绑定端口，通过私有通道回报预期的完整构建提交，并连续 4 次通过本机 `/healthz`（间隔约 350 ms）。启动核验期间只有 `/healthz` 可用，登录、管理和模型请求均返回 503；启动器确认运行版本后才开放流量。探针只验证进程健康，不代表模型或外部服务已就绪。
- **成功后**先原子提交并同步新状态，再通知新进程接收请求，最后清除旧版的程序、清单、来源证明和空目录。不保留旧程序供日后回退；不会清理 `runtime/`、配置、账号、数据库、日志、启动器或不相关文件。若清理失败，将显示警告并在启动器下次启动时重试，不回滚健康版本；请核实文件归属、磁盘和权限。
- **失败时**清除失败的候选程序，重新验证并启动旧版。切换中途断电，重启启动器按已持久化的状态恢复；尚未提交成功则恢复旧版，已提交则保留新版并续做清理。已经尝试切换的工作流构建序号不会重复安装。若旧版本身损坏，需管理员从独立可信副本恢复，勿手改状态文件或删除正在运行的目录。
- 重连后重新登录，点击「读取本机信息」核实版本、提交和启动器结果，再检查管理页的业务就绪状态。请求超时不要反复提交。若健康检查通过后才出现业务问题，需另行部署经过核实的修复版本。

## 维护者：构建与来源证明

[原生工作流](../.github/workflows/native-gateway.yml) 仅在官方仓库 main 推送上运行。只读任务从干净检出构建带 `aistudio_native` 标签、内嵌控制台的 linux/amd64 与 linux/arm64 网关。独立发布任务不运行上传程序，通过 [actions/attest](https://github.com/actions/attest) 和 GitHub OIDC 自动为程序和清单生成同一份 SLSA 来源证明，打包为公开 GHCR 的独立原生标签，不改 Docker 镜像别名。发布需要 GitHub 授予工作流 `id-token:write`、`attestations:write`、`packages:write`；不需要个人写令牌。中间构建附件仅保留一天，不作更新来源。过期或部分重跑导致缺少本次尝试的文件时，需重跑整套原生工作流。

启动器通过 [gh attestation verify](https://cli.github.com/manual/gh_attestation_verify) 离线核对仓库与所有者 ID、GitHub 托管环境、工作流身份、push 事件、main、完整 SHA、运行 ID、尝试序号以及两份文件的摘要。只有兼容现有数据与回退的构建才能使用清单 `data_schema:1`。没有本项目匹配的证明或公开文件时不会降级为只校验哈希。
