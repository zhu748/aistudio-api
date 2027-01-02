# aistudio-api

高性能、零浏览器依赖的 **Google AI Studio** 多协议 API 网关与管理控制台。

使用 Go 编写，单二进制即可运行，内置基于 Vue 的 Web 管理界面、本地原生 SpiderMonkey WAA 证明签名引擎、TURN/SSTP 代理桥接器与纯 Go SQLite 历史存储，可将 Google AI Studio 统一暴露为 **Gemini Native**、**OpenAI Chat Completions**、**OpenAI Responses** 与 **Anthropic Claude Messages** 四套标准接口，专为多账号高可用调用、长工具链 Agent 会话与低内存容器部署打造。

---

## 核心特性

### 1. 四协议统一接入
- **Gemini 原生协议**：`/v1beta/models/{model}:generateContent`、`:streamGenerateContent`（SSE）、`:countTokens` 与模型目录接口。
- **OpenAI Chat Completions**：`/v1/chat/completions`（流式 / 非流式、工具调用、多模态输入、`reasoning` / `extra_content`、精确停止序列截断）。
- **OpenAI Responses**：`/v1/responses`（标准 `reasoning` / `message` / `function_call` 输出顺序与完整流式事件生命周期）。重放工具历史时跳过未完成的调用和结果。工具结果中的图片与文件可通过 Base64 `data:` URL 内联，`input_file.file_data` 也支持直接传 Base64。无效的内联文件返回 HTTP 400；远程引用只保留文本占位，不发起下载。
- **Anthropic Claude Messages**：`/v1/messages` 与 `/v1/messages/count_tokens`（思考块与正文块合并、`thinking.signature` 信封透传、工具调用与文档输入）。
- **灵活的模型映射与思考控制**：支持厂商前缀自动剥离（如 `openai/`、`anthropic/`、`google/`）、精确/最长前缀映射、模型级与档案级思考强度覆盖与锁定。

### 2. 多账号池与智能调度
- **多种导入方式**：支持 Web 面板批量导入（Cookie 文本 / 5 种 Bundle JSON 结构 / 服务端本地文件白名单）、`AISTUDIO_COOKIES` / `AISTUDIO_COOKIES_N` / `AISTUDIO_COOKIES_FILE` 环境变量幂等注入（适合无磁盘 PaaS 部署）。
- **多登子账号自动发现**：自动探测并导入同一 Google 登录态下的 `u/1..u/N` 多登子账号，并自动回填邮箱与订阅等级。
- **黏性轮换与配额治理**：支持 `sticky` 和按账号 ID 循环选择的 `round_robin` 等调度策略、按账号等级（Free / Plus / Pro / Ultra / Ultra_20X）的付费模型门控与分模型每日配额、429 短/长冷却、太平洋时间午夜自动重置，以及自动后台 Cookie 轮换与同组兄弟账号同步。

### 3. 长会话与流式稳定性工程
- **内置本地 WAA 签名服务（`waa-signer`）**：基于 SpiderMonkey 159 + Firefox 159 宿主的独立本地签名守护进程，按需自动拉起，无需无头浏览器；亦支持配置远程签名节点与熔断保护。
- **抗截断传输（Anti-Truncation）**：内置增量 JSON 识别器与通道仲裁机制，缓解长文本/代码输出截断问题；支持全局开关、模型变体（`-at` / `-at-stream` / `[防截断]`）以及请求头 `X-Anti-Truncation: 1/0` 按次覆盖。
- **思维签名回放与全链路追踪**：提供温缓存（模型轮回放 + 续传 token）与冷缓存（磁盘持久化签名证明），自动处理跨协议工具调用签名续链与冲突扣留，并提供 5 阶段 Signature Trace 诊断视图。
- **断线续传（Request Resume）**：客户端携带 `X-AIStudio-Run-Key: <uuid4>` 时，支持在断线宽限期内通过 `GET /v1/request-resume?after=N&replace=1` 无缝续接未完成的流式生成，或通过 `DELETE` 主动取消。
- **保活与内存治理**：支持上游 HTTP/2 PING 保活、流式 SSE 心跳与非流式 JSON 空白保活；自动探测容器 cgroup 内存上限，对在途请求体、远程媒体与缓存池进行分档预算控制，适配 512 MiB 小内存容器。

### 4. 网络代理与安全防护
- **全协议出口代理**：支持 `http://`、`https://`、`socks5://`、`socks5h://` 及 `turn:` / `turns://` / `sstp://`；后三者由内置纯 Go 桥接器（`aistudio-proxy-bridge`）转换为本地回环 SOCKS5，且采用 **fail-closed** 策略（桥接异常直接报错，绝不静默降级直连泄露真实 IP）。
- **分层鉴权与会话安全**：支持管理密码 + 30 天可撤销 Web Session（SHA-256 哈希落盘并绑定密码指纹，修改密码立即失效）与多 API Key 管理；全链路日志与快照自动脱敏敏感凭据，远程媒体抓取与出站保活内置严格 SSRF 防护。

### 5. 开箱即用的 Web 管理控制台与可观测性
- **[版本与更新](docs/ONLINE_UPDATE.md)**：查看本机提交、GitHub 主分支与正式版；可选只读令牌。符合条件的无状态 Render 服务可确认在线更新；[Linux 专用启动器](docs/NATIVE_UPDATE.md)跟随 main 最新推送，自动核验 GitHub 构建来源。无需发布密钥或等待 Release，普通 Go 程序不会被覆盖。
- **仪表盘与统计**：实时查看请求成功率、p50/p95 延迟、首字节耗时、Token 分类统计与各模型按账号分摊明细。
- **SQLite 请求历史**：WAL 模式持久化请求记录、脱敏请求头与客户端请求体预览，支持多维筛选、限量流式导出、异常中断恢复与上游脱敏交换快照查看/下载。
- **实时日志与运维诊断**：SSE 实时日志流（支持分类、级别、关键词、请求 ID 与签名指纹过滤）、日志归档、内存/goroutine 监控（`/memory`）以及一键代理出口连通性诊断。

---

## 快速开始

### 方式一：Docker Compose（推荐）

使用预构建镜像部署（包含主服务、内置 `waa-signer`、`aistudio-proxy-bridge` 与 Web 控制台）：

```bash
cp .env.example .env
# 编辑 .env，建议至少设置 AISTUDIO_WEB_PASSWORD 与 AISTUDIO_API_KEYS
docker compose -f docker-compose.deploy.yml up -d
```

或从本地源码构建并启动：

```bash
cp .env.example .env
docker compose up -d --build
```

启动后访问 `http://localhost:8080` 进入 Web 管理控制台。

### 方式二：源码编译运行

环境要求：
- **Go 1.27+**
- 可选：**zig** 或 **clang**（仅在编译本地 `waa-signer` 时需要）

```bash
# 1. 编译主服务（纯 Go，CGO_ENABLED=0）
make build

# 2. 可选：编译本地 WAA 签名服务（推荐，毫秒级本地签名）
make signer

# 3. 可选：编译 TURN/SSTP 代理桥接器（纯 Go）
make bridge

# 4. 启动服务（默认监听 8080，亦可用 --port 覆盖）
./bin/aistudio-api server --port 8080
```

与 Python 基线不同，原生 Go 进程不会自动读取当前目录的 `.env`；请通过终端或服务管理器注入启动环境。上面的 Docker Compose 示例会读取 `.env`。`server --port 0` 可由系统分配空闲端口，实际端口会在启动日志中显示。

首次启动会自动基于内嵌默认模板初始化 `config.yaml` 与 `data/` 目录，Web 管理控制台由 `static/` 目录直接托管。

### 方式三：一键部署到 Render

仓库提供开箱即用的 [`render.yaml`](render.yaml) Blueprint（已针对 512 MiB 免费无磁盘容器预设内存预算、并发与环境变量注入）。导入仓库后，在面板中填入 `AISTUDIO_WEB_PASSWORD`、`AISTUDIO_API_KEYS` 与 `AISTUDIO_COOKIES` 即可运行。

---

## 快速调用示例

模型接口按以下优先级解析鉴权凭据：`?key=` → `x-goog-api-key` → `x-api-key` → `Authorization: Bearer <token>`。

### OpenAI Chat Completions

```bash
curl http://localhost:8080/v1/chat/completions \
  -H "Authorization: Bearer YOUR_API_KEY" \
  -H "Content-Type: application/json" \
  -d '{
    "model": "gemini-3.7-flash",
    "messages": [{"role": "user", "content": "Hello!"}],
    "stream": true
  }'
```

### Anthropic Claude Messages

```bash
curl http://localhost:8080/v1/messages \
  -H "x-api-key: YOUR_API_KEY" \
  -H "Content-Type: application/json" \
  -d '{
    "model": "claude-sonnet-4-5",
    "max_tokens": 1024,
    "messages": [{"role": "user", "content": "Hello!"}]
  }'
```

### OpenAI Responses

```bash
curl http://localhost:8080/v1/responses \
  -H "Authorization: Bearer YOUR_API_KEY" \
  -H "Content-Type: application/json" \
  -d '{
    "model": "gemini-4-argon",
    "input": "Summarize the key points of HTTP/2 multiplexing."
  }'
```

公开模型接口的 OpenAPI 3.1 文档：`GET /openapi.json`。浏览器可打开 `/docs` 或 `/redoc` 查看离线只读索引；不加载外部脚本，也不列出管理面板的私有接口。

### Gemini 原生接口

```bash
curl "http://localhost:8080/v1beta/models/gemini-3.7-flash:generateContent?key=YOUR_API_KEY" \
  -H "Content-Type: application/json" \
  -d '{
    "contents": [{"role": "user", "parts": [{"text": "Hello!"}]}]
  }'
```

### 查看 Python 旧版请求转储

默认不读取旧转储。确认只需要脱敏副本时，可给服务设置 `AISTUDIO_READ_LEGACY_CLIENT_DUMPS=1`，并用已配置的管理密码或其会话登录。Go 只读取有历史记录且 ID 对应的单个 `dumps/req_*.json`（如旧版用自定义 `AISTUDIO_DUMP_DIR`，请保持同一目录配置），仅展示原转储已解析的 JSON 正文，经再脱敏后生成预览；不会导入磁盘原文、二进制、查询参数或自定义请求头，也不会修改旧文件。只读单文件上限为 1 MiB，正文处理上限为 256 KiB；建议先用数据副本验证。新的 Go 采集也不会保存不能安全解析或超出处理上限的原始正文。

---

## API 端点一览

### 模型推理与续传
- `POST /v1beta/models/{model}:generateContent`
- `POST /v1beta/models/{model}:streamGenerateContent`
- `POST /v1beta/models/{model}:countTokens`
- `GET /v1beta/models`、`GET /v1beta/models/{model}`
- `POST /v1/chat/completions`
- `POST /v1/messages`、`POST /v1/messages/count_tokens`
- `POST /v1/responses`
- `GET /v1/models`、`GET /v1/models/{id}`
- `GET /v1/request-resume`、`DELETE /v1/request-resume`（配合请求头 `X-AIStudio-Run-Key` 断线续传或取消）

### 健康检查与管理端
- 探活：`GET /healthz`、`GET /health`（无鉴权轻量探活）、`GET /api/ready`（需控制台鉴权，检查签名器与可用账号就绪状态）
- 认证：`GET /auth/check`、`GET /auth/verify`、`POST /auth/session`、`DELETE /auth/session`
- 账号与池管理：`/api/accounts/*`、`/accounts/*`（列表、激活、启停、探活、Cookie 轮换、多格式导入、分组与预设方案）
- 动态配置：`/config`、`/config/yaml`、`/config/reconnect`、`/config/logging`、`/config/anti-truncation`、`/config/thinking-levels`、`/config/keepalive`、`/api-keys`
- 观测与运维：`/stats`、`/memory`、`/rotation/*`、`/api/logs*`、`/api/requests*`（含 `/stats`、`/export`、`/{id}/upstream`、`/upstream-snapshots`）、`/api/proxies*`

---

## 配置说明

运行时配置默认读取工作目录下的 `config.yaml`（可通过 `AISTUDIO_CONFIG_FILE` 指定路径），支持面板编辑与热重载（原子写入 + 乐观锁修订校验）。配置使用单份 YAML 映射。运行中遇到外部写入的无效配置时，服务继续使用上一次读取成功的版本。完整环境变量示例请参见 [`.env.example`](.env.example)。

- `account_presets` 中的系统预设需要稳定且唯一的字符串 `id`。启动时会跳过缺失或非字符串的 ID 并记录警告，不再为同一模板反复生成新预设。已有预设不会被自动删除；面板新建的自定义预设仍可自动生成 ID。
- `model_defaults.models` 中若多个键指向同一个规范化模型名，控制台和运行时会从有效配置映射中优先选择规范名（如 `gemini-4-argon`），否则按原始键的字典序选择第一项。建议只保留一种拼写。

### 通过管理接口修改调度与配额

使用管理端鉴权请求 `GET /config/rotator`，读取当前配置和 `yaml_revision`。写入时使用 `Content-Type: application/json`。

- `PUT /config/rotator` 按整节替换提交的 `rotator` 或 `tier_quotas`。只改调度时可省略整个配额表。建议同时提交 `base_revision`，值取自刚读取的 `yaml_revision`。
- 重试次数、限流冷却秒数和配额上限请使用 JSON 整数，带引号的数字或非整数会被拒绝。模型覆盖表 `tier_quotas.overrides` 中的模型名去掉首尾空格并忽略大小写后必须唯一。
- `POST /config/rotator/sync-defaults` 会用内置默认值覆盖所选配置，**必须提交 `base_revision`**。省略 `sync_rotator`、`sync_quotas` 和 `preserve_overrides` 时三者均为 `true`，即同时同步调度和参考配额，并保留自定义模型覆盖。只同步调度时可发送 `{"base_revision":"<替换为 yaml_revision>","sync_quotas":false}`。
- 同步时缺少版本会返回 HTTP 400。写入的版本与服务器当前版本不一致时返回 HTTP 409，请重新读取并核对差异后再提交。

### 环境变量

常用环境变量速查：

| 变量 | 默认值 | 说明 |
|---|---|---|
| `AISTUDIO_PORT` / `PORT` | `8080` | HTTP 服务监听端口 |
| `AISTUDIO_WEB_PASSWORD` | 空 | Web 管理控制台密码（公网部署强烈建议设置） |
| `AISTUDIO_API_KEYS` / `AISTUDIO_API_KEY` | 空 | API 调用鉴权 Key（支持逗号、换行或 JSON 数组） |
| `AISTUDIO_ALLOW_NO_AUTH` | `0` | 设为 `1` 时允许无鉴权访问（仅限可信内网） |
| `AISTUDIO_TRUST_PROXY` | `0` | 部署在可信反向代理后时设为 `1` 以解析 `X-Forwarded-For` |
| `AISTUDIO_COOKIES` / `AISTUDIO_COOKIES_FILE` | 空 | 启动时幂等注入账号 Cookie，支持绑定独立代理。仅自动清理已标记为环境变量管理且配置已移除的账号，同步失败时跳过清理 |
| `AISTUDIO_PROXY` | 空 | 全局出站代理（支持 HTTP/HTTPS/SOCKS5/TURN/TURNS/SSTP） |
| `AISTUDIO_WAA_SERVER` / `AISTUDIO_PROOF_SERVER_URL` | `local_spidermonkey` | 覆盖 `config.yaml` 中的 WAA 签名服务节点或地址 |
| `AISTUDIO_SIGNER_SECRET` | 空 | 连接签名服务时的共享 Bearer 密钥 |
| `AISTUDIO_DATA_DIR` | `./data` | 持久化数据根目录（账号、SQLite 历史、统计与缓存） |
| `AISTUDIO_TIMEZONE` | `America/Los_Angeles` | 统计与请求上下文默认时区 |
| `AISTUDIO_ANTI_TRUNCATION` | 跟随 `config.yaml` | 强制全局开启/关闭抗截断传输（`1` / `0`） |
| `AISTUDIO_DISCONNECT_GRACE_SECONDS` | `30`（`0..120`） | 断线续传生成保留宽限期（秒） |
| `AISTUDIO_MAX_CONCURRENT_REQUESTS` | `50` | 最大并发模型请求数 |
| `AISTUDIO_MAX_REQUEST_BYTES` | `33554432`（32 MiB） | 单次模型请求体大小上限 |
| `AISTUDIO_INFLIGHT_MEMORY_MB` / `AISTUDIO_MEMORY_BUDGET_MB` | 自动（cgroup） | 在途请求内存预算与容器缓存分档预算 |
| `AISTUDIO_UPSTREAM_H2_PING_INTERVAL_SECONDS` | `25`（`5..600`） | 上游 HTTP/2 PING 保活间隔（秒） |
| `AISTUDIO_REQUEST_HISTORY` / `AISTUDIO_HISTORY_DAYS` / `AISTUDIO_HISTORY_MAX_ROWS` | `1` / `3` / `100` | 是否开启 SQLite 请求历史、保留天数（自动定期清理）及最大保留条数 |
| `AISTUDIO_UPSTREAM_SNAPSHOT_KEEP` | `10` | 上游成功交换快照保留条数（`0` 关闭成功采集） |
| `AISTUDIO_KEEPALIVE_URL` | 空 | 可选出站保活 URL（如自唤醒 `/healthz`） |
| `AISTUDIO_CORS_ALLOWED_ORIGINS` | 空 | 浏览器跨域访问 `/v1/*` 的 Origin 白名单（逗号分隔） |

---

## 项目架构与目录结构

```text
├── cmd/aistudio-api/        # 主程序入口、信号生命周期管理、后台维护与出站保活
├── internal/
│   ├── api/                 # HTTP 路由、分层鉴权、Web 会话、断线续传、SPA 静态托管
│   ├── application/         # 请求规范化、OpenAI/Claude/Responses 兼容层、停止序列、抗截断与重试调度
│   ├── gateway/             # 上游 RPC 会话、客户端、动态模型目录、模型轮签名回放
│   ├── wire/                # JSPB 线缆编解码、响应解析、Unicode 代理对校验
│   ├── streaming/           # 增量 JSON 流式分块解析与截断容错
│   ├── transport/           # HTTP/2 客户端池、PING 保活、SAPISIDHASH 与浏览器头构造
│   ├── waa/                 # WAA 签名客户端、本地守护进程托管与熔断器
│   ├── accounts/            # 账号存储、Cookie 解析/轮换/探活、环境变量注入与多登子账号发现
│   ├── rotator/             # 黏性账号调度、429 冷却状态机与太平洋午夜配额重置
│   ├── signatures/          # 思维签名冷缓存与全链路 Signature Trace
│   ├── history/             # 纯 Go SQLite（WAL）请求历史存储、导出与延迟/Token 指标聚合
│   ├── upstreamdump/        # 脱敏上游交换快照采集与环形清理
│   ├── proxybridge/         # TURN/SSTP 本地 SOCKS5 桥接子进程管理
│   ├── modeldefs/           # 模型档案、默认参数与思考档位自适应
│   ├── config/              # 环境变量加载与 config.yaml 原子热更新
│   ├── logging/             # 内存环形日志、SSE 增量游标、归档与凭据脱敏
│   ├── memorybudget/        # 容器 cgroup 内存探测与缓存分档
│   ├── requestmemory/       # 在途请求内存预算控制
│   ├── requestctx/          # 单请求上下文、状态追踪与签名 trace 载体
│   └── domain/              # 领域模型与上游错误分类
├── web/                     # Vue 3 + TypeScript 管理控制台源码
├── static/                  # 编译后的前端静态资源（由主服务直接托管）
├── waa-signer/              # 原生 WAA 证明签名服务（Go + SpiderMonkey 159 / Firefox 159）
├── proxybridge/             # TURN/TURNS/SSTP → SOCKS5 代理桥接器（纯 Go）
├── defaults/config.yaml     # 分发镜像使用的纯净默认配置模板
├── docs/                    # 架构设计、线缆协议、签名链与排障文档
├── Dockerfile               # 多阶段镜像构建（signer → bridge → gateway → runtime）
├── docker-compose.yml       # 本地构建部署编排
├── docker-compose.deploy.yml# 预构建镜像快速部署编排
└── render.yaml              # Render 平台一键部署 Blueprint
```

---

## 开发与测试

```bash
make build      # 静态编译主服务到 bin/aistudio-api
make test       # 运行主模块、proxybridge 与 waa-signer 的 -race 测试
make vet        # 运行 go vet 静态检查
make fmt        # 使用 gofmt 格式化代码
```

修改 `web/` 下的前端控制台代码后，执行以下命令构建并将产物同步到 `static/`：

```bash
cd web
bun install --frozen-lockfile
bun run lint
bun run build
```

要像 CI 一样检查已提交的 `static/` 是否与源码一致，在仓库根目录独立构建后比较（不改写 `static/`）：

```bash
(
  out=$(mktemp -d) || exit 1
  trap 'rm -rf "$out"' EXIT
  (cd web && bun run build --outDir "$out") && bun scripts/verify_static_assets.mjs "$out" static
)
```

---

## 延伸文档

- [代码审查总结](docs/CODE_REVIEW_2026-11.md)（旧版与 Go 版第 1–338 轮，含实测结果和逐轮原文链接）
- [系统架构说明](docs/ARCHITECTURE.md)
- [Wire 协议规格](docs/WIRE_SPECIFICATION.md)
- [WAA 证明签名架构](docs/WAA_VM_ARCHITECTURE.md)
- [可观测性与诊断指南](docs/OBSERVABILITY.md)
- [CI 与容器镜像发布流程](docs/CI_RELEASE.md)
