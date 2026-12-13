# 版本与更新

用管理密码登录，在 **系统与协议配置 → 版本与更新** 检查。打开页面或点击「读取本机信息」只刷新本地版本和令牌状态，点击「检查更新」才会访问 GitHub。代理须保留原始 Host，通过同源 HTTPS 或本机回环访问。结果缓存 1 分钟；主分支和正式版支持 ETag。请求失败、受限或凭据失效时不会用旧结果提交部署。

- **当前版本**：新版官方 amd64 / arm64 镜像在构建时将实际检出的完整提交写入二进制，不依赖 Docker socket。普通 Git 工作区的 Go 构建读取 VCS 记录，Render Git 服务读取平台提交。多种记录须一致，否则标为冲突并禁止更新；一致时优先显示平台、镜像、VCS。仅无构建信息的非 Render 容器可用 `AISTUDIO_IMAGE_REVISION` 声明核实过的 OCI `org.opencontainers.image.revision`（换镜像时同步更新）。缺失时显示未知，不根据 `latest` 猜测。
- **main 最新提交**和 **GitHub 最新正式版**是两回事。正式版附件数量不表示可安装；Linux 专用启动器按 main 检查 GitHub 自动构建来源，不依赖 Release，手动确认后才下载程序。短 SHA 镜像标签和 CI 成功都不是签名。
- **GitHub Token 可选**。只给本仓库 Contents 读取，Linux 或 Render 构建核验另需 Actions 读取。只通过 HTTPS 请求头发往 `api.github.com`，不跟随重定向。面板只写，不回显；默认仅存于服务进程，重启清除。优先使用平台 Secret File `/etc/secrets/aistudio-github-token`，不可通过面板修改。非 Render 部署也可单独挂载 `/etc/secrets/aistudio-update-key`（32 个随机字节的 64 位十六进制表示，限服务读取），面板设置将以 AES-256-GCM 写入数据目录下的 `github-update-token.enc`。密钥不可放在数据卷、配置、静态目录或仓库里。密钥丢失或密文损坏时需由操作者恢复，面板不会覆盖。

## Linux 原生程序：跟随 main（可选）

[独立安装说明](NATIVE_UPDATE.md)：仅已配置专用启动器和固定版本 GitHub CLI 的 Linux amd64 / arm64 主机支持。默认直连；需要经批准的出站代理时，初装和运行服务均须设置 `AISTUDIO_NATIVE_HTTPS_PROXY`。最新 main 推送通过对应流水线和来源核验后可确认更新，无需自行签名、配置发布公钥或发布 Release。短暂重启，失败恢复旧版，健康及提交通过后清理旧程序，保留运行数据。普通自编译程序和 Windows 不会被覆盖。

## Render Git 部署（可选）

仅面向**完全无状态**、直接信任 `zhu748/aistudio-api` 主分支的 [Render Git 服务](https://render.com/docs/deploys)。默认未启用。若需要本地数据，请勿为启用此功能关闭持久化。**无磁盘重新部署会清除登录会话、缓存、日志、临时令牌和所有本地改动**；长请求和续传仍可能中断。

1. 官方仓库 `main` → Linux amd64 单实例 Web Service，根目录默认 Dockerfile 与构建上下文 `.`。无预览、自动伸缩、磁盘、自定义启动或预部署命令。健康检查 `/healthz`。关闭自动部署（仓库原 Blueprint 默认开启；若由 Blueprint 管理，请在自己的部署定义中替换为 `autoDeployTrigger: off`，避免同步重开）。从该服务默认 `https://…onrender.com` 域名进入。
2. 使用出厂配置，所有账号、密钥和必要配置从部署环境重建。禁止本地导入账号、独立认证文件及本地持久化：`AISTUDIO_REQUEST_HISTORY=0`、`AISTUDIO_PERSIST_STATS=0`、`AISTUDIO_PERSIST_ROTATOR=0`。仅在确认**无需保留任何本地状态**后设置 `AISTUDIO_UPDATE_STATELESS=1` 与 `AISTUDIO_UPDATE_RENDER_SERVICE_ID`（须等于平台注入的服务 ID）。已有自定义预设，或本进程通过面板写过账号、预设或切换过账号，即使账号来自环境变量，也请先备份并手动更新。
3. 在独立工作区为服务配置 [Render Secret File](https://render.com/docs/configure-environment-variables#secret-files) `aistudio-render-key`，仅授予 [Services 读取和 Deploys Run](https://render.com/docs/api-keys)。权限覆盖工作区而非单个服务，Run 还可取消部署、触发回滚；不接受这个信任边界时不要配置。程序仅调用 `api.render.com` 下绑定服务的查询与部署接口。
4. 等待目标提交的 main push Docker 工作流、本次尝试的双架构构建、质量门和发布均成功。禁止同时手动发布、调整服务或写入本地设置。面板仅允许当前 SHA 的后继提交。勾选确认后重新核对服务、活动版本、主分支和 CI，再[提交完整 commitId](https://api-docs.render.com/reference/create-deploy)。Render 重新构建源码，并非直接安装 CI 镜像。跨服务检查不是原子事务；同进程互斥，旧确认无法重放。最后一次本地复核及提交期间，新模型调用和计数返回 503，账号和配置写入返回 409。提交请求结束后恢复接收，**不会持续拦截到版本切换**，请自行暂停流量和本地写入直至核验完毕。
5. **已提交或排队不是成功。** [Render 健康检查](https://render.com/docs/health-checks)控制切换，`/healthz` 只验证进程存活。切换后重新登录，在同一浏览器标签页点「核验部署与健康状态」，检查平台活动版本、本机提交、`/healthz` 与 `/api/ready`。若响应丢失或仅排队，先在 Render Deploys 核实，勿重复提交；没有可追踪 ID 时本进程锁定再次提交。代理超时或异常回包不会自动清除待核实记录。当前进程会保留最近一次已确认失败的回执，直到下一次提交。启动失败由平台保留旧实例；上线后异常请在 Render 选择之前的活动部署并 [Rollback](https://render.com/docs/rollbacks)。不会自动降级或恢复已丢失的数据。

## 手动更新与回滚

先备份配置、账号和数据，确认有可恢复的旧版本。切换前排空流量并妥善停止写入，避免多个版本共写同一 SQLite 数据目录。更新后都应检查实际提交、`/healthz` 与管理面板就绪状态。

- **预构建 Compose**：在宿主机记录当前镜像摘要与旧配置。核实目标 GHCR 平台、完整提交和不可变摘要后，将部署文件的 `image` 改为 `ghcr.io/zhu748/aistudio-api@sha256:<完整摘要>`。依次执行 `docker compose -f docker-compose.deploy.yml pull`、`docker compose -f docker-compose.deploy.yml up -d --wait`；失败则改回旧摘要和相应配置后重新部署。切勿给应用挂载 Docker socket。
- **源码 Compose / 独立进程**：用单独工作目录检出核实过的完整提交，执行 `docker compose build` 或 `make build`，连同匹配的静态资源与相关运行组件交给原管理器切换。验证成功前保留上个镜像或完整运行目录以便回切，确认成功后可清理旧程序，勿删除运行数据。
- **其他 Render**：从平台控制台指定提交或已核实的镜像摘要；有磁盘会停机，无磁盘会丢失本地状态。任何方式涉及存储格式变化都须先验证备份可恢复；回切代码本身不会还原数据。
