# aistudio-api 系统架构设计

本文档说明 `aistudio-api` 反向代理服务的整体系统架构、各模块职责分工、数据流转管线以及并发调度与反爬绕过机制。

---

## 目录

- [1. 整体架构与分层设计](#1-整体架构与分层设计)
- [2. 核心模块与职责划分](#2-核心模块与职责划分)
- [3. 请求生命周期与执行时序](#3-请求生命周期与执行时序)
- [4. 并发控制与高可用设计](#4-并发控制与高可用设计)
- [5. 跨平台支持与依赖隔离](#5-跨平台支持与依赖隔离)

---

## 1. 整体架构与分层设计

系统采用分层设计（Layered Architecture），划分为 **API 接入层**、**Application 应用服务层**、**Domain 领域层** 与 **Infrastructure 基础设施层**：

```mermaid
flowchart TD
    Client["客户端调用方<br/>(cURL / 各语言 SDK / Web 控制台)"]

    subgraph APILayer ["1. API 接入与路由层 (internal/api)"]
        RoutesGemini["routes_gemini.go<br/>Gemini v1beta 兼容接口"]
        RoutesCompat["routes_compat.go<br/>OpenAI / Claude / Responses 兼容"]
        RoutesAccounts["routes_accounts.go<br/>账号与 Cookie 管理"]
        RoutesSystem["routes_system / routes_config / routes_operations / routes_logs<br/>系统监控与配置热重载"]
    end

    subgraph AppLayer ["2. Application 应用服务层 (internal/application)"]
        APISvc["service.go<br/>请求生命周期与流式处理"]
        Compat["openai / claude / responses<br/>三协议双向转换"]
        ChatSvc["normalize.go<br/>多模态请求规范化"]
        AccountRotator["internal/rotator<br/>模型级 Sticky 调度与 429 隔离"]
        AccountSvc["internal/accounts<br/>账号激活与存储用例封装"]
    end

    subgraph DomainLayer ["3. Domain 领域层 (internal/domain)"]
        Models["models.go<br/>领域模型 (Candidate, ModelOutput)"]
        Errors["errors.go<br/>错误定义 (鉴权失败、额度耗尽、传输错误)"]
    end

    subgraph InfraLayer ["4. Infrastructure 基础设施层 (internal/)"]
        subgraph GatewaySub ["协议网关与编解码 (gateway/ + wire/ + streaming/ + transport/)"]
            Client["gateway/client.go<br/>Client 统一门面"]
            Session["gateway/session.go<br/>Session 会话与签名协调"]
            WireCodec["wire/codec.go<br/>Protobuf-JSON 请求编码器"]
            WireParser["wire/parser.go<br/>Protobuf-JSON 响应解析器"]
            StreamParser["streaming/parser.go<br/>增量流式 JSON 状态机解析器"]
            Transport["transport/client.go<br/>HTTP/2 连接池与流式传输"]
            ModelDisc["gateway/discovery.go<br/>动态模型发现与元数据获取"]
            ModelTurns["gateway/modelturns.go<br/>模型轮回放与签名缓存"]
        end
        subgraph WaaSub ["WAA 签名子系统 (waa/)"]
            WaaSigner["signer.go<br/>Signer 远程证明生成"]
        end
        subgraph AccountSub ["账号凭据与持久化 (accounts/)"]
            AccountStore["store.go<br/>原子紧凑 JSON 文件凭据库"]
            CookieParser["cookies.go<br/>Cookie 解析与 SAPISIDHASH 计算"]
        end
        subgraph ObsSub ["观测与预算 (history/ signatures/ upstreamdump/ logging/)"]
            History["history/<br/>SQLite 请求历史与指标"]
            Signatures["signatures/<br/>签名缓存与追踪"]
            UpstreamDump["upstreamdump/<br/>上游交换快照"]
            Logging["logging/<br/>环形日志与脱敏"]
        end
    end

    subgraph Upstream ["5. 外部与 Google 上游服务"]
        AIStudio["Google AI Studio<br/>alkalimakersuite-pa"]
        ProofSvc["WAA 签名服务<br/>waa-signer (本地) / 远程 NodeVM"]
    end

    Client --> APILayer
    APILayer --> AppLayer
    AppLayer --> DomainLayer
    AppLayer --> InfraLayer
    InfraLayer --> DomainLayer
    WaaSub --> ProofSvc
    GatewaySub --> AIStudio
```
---

## 2. 核心模块与职责划分

### 2.1 API 接入层 (`internal/api/`)

| 文件 | 核心职责 |
|---|---|
| `routes_gemini.go` | 对外暴露 `/v1beta/models/{model}:generateContent`、`:streamGenerateContent` 与 `:countTokens` 端点 |
| `routes_compat.go` | OpenAI Chat Completions、Claude Messages 与 Responses 兼容端点（JSON / SSE） |
| `routes_accounts.go` | 提供 Cookie 单条/Bundle文件导入、多账号递归探活（`u/0`, `u/1`...）、手动激活与删除接口 |
| `routes_system.go` | 监控指标查询与健康检查 |
| `routes_config.go` | 在线编辑与热重载 `config.yaml`、API Key 与全局代理管理 |
| `routes_operations.go` | 请求历史/指标分位查询、上游交换快照与代理面板 |
| `routes_logs.go` | 运行日志查询与 SSE 实时日志流 |
| `resume.go` | 断线续传注册表（HMAC owner 隔离、SSE 记录游标、宽限期） |
| `auth.go` | 统一 API Key 鉴权拦截（支持 Query 参数 `?key=`、Header `x-goog-api-key`、`x-api-key` 或 `Bearer`）与 Web Session |

### 2.2 应用服务层 (`internal/application/`)

| 文件 | 核心职责 |
|---|---|
| `service.go` | 编排请求全生命周期，协调 WAA 签名、HTTP/2 流式传输及 SSE 响应 |
| `normalize.go` | 将客户端提交的 Gemini 请求转换为内部结构，处理 Base64 媒体、系统提示与工具参数声明 |
| `openai.go` / `claude.go` / `responses.go` | 三套兼容协议的双向转换（入参归一化 + 出参/SSE 事件序列化） |
| `antitruncation.go` | 抗截断注入/恢复：增量 JSON 识别器、展示调用追踪器与 plain/synthetic 通道仲裁 |
| `tools.go` / `schema.go` / `media.go` | 工具声明注入、JSON Schema 子集展开与远程媒体下载 |
| `stats.go` / `response.go` | 请求统计与统一响应封装 |

调度位于 `internal/rotator/rotator.go`：Sticky 黏性调度，按模型维护 429 限流
与 403 鉴权异常隔离状态，每日美西午夜重置；并发故障转移由全局互斥保护
（切号双重检查），账号领域用例封装在 `internal/accounts/store.go`。

### 2.3 领域模型层 (`internal/domain/`)

| 文件 | 核心职责 |
|---|---|
| `models.go` | 领域数据结构定义（`Candidate`, `ModelOutput`, `GeneratedImage`），不耦合外部 Protobuf 数组下标 |
| `errors.go` | 错误体系定义（会话过期、鉴权失败、额度耗尽、请求错误、传输错误等） |

### 2.4 基础设施层 (`internal/`)

- **WAA 签名子系统 (`waa/`)**：
  - `signer.go`：提供 `ComputeContentDigest` 内容哈希计算、远程证明请求客户端（本地节点默认 95s / 远程 30s 超时，`AISTUDIO_SIGNER_TIMEOUT` 可覆盖）以及 `Signer` 门面。支持在 `config.yaml` 中配置多签名服务节点（本地 Go 原生引擎 `waa-signer` 或远程 NodeVM 签名服务），纯手动切换，并自动将签名服务绑定的特征 `User-Agent` 与特征请求头同步到外层 HTTP 传输中。
  - `daemon.go`：本地 `waa-signer` 子进程守护（按需拉起、健康监测、loopback 判定与优雅关停）。
  - `health.go`：签名器健康熔断记账（半开探测语义，产出被接受即解除熔断）。
- **网关与编解码子系统 (`gateway/` + `wire/` + `streaming/` + `transport/`)**：
  - `gateway/client.go`：`Client` 统一门面，组装请求签名、HTTP 发送、流式生成、模型轮回放缓存接入与会话生命周期。
  - `gateway/session.go`：`Session` 与会话上下文核心，管理内存态账号上下文切换、WAA 快照签名生成与 HTTP 传输路由。
  - `gateway/modelturns.go`：模型轮回放/签名缓存（scope 隔离、暖回放、SKIP 补填、冲突扣留、持久化）。
  - `wire/spec.go`：Protobuf-over-JSON (JSPB) 字段索引枚举与稀疏数组容器定义。
  - `wire/codec.go`：JSPB 请求结构直接编码、参数组装与内置工具注入（与 Python 版逐字节一致）。
  - `wire/parser.go`：JSPB 响应解析器，处理 Struct 结构体、ListValue 数组与状态码映射。
  - `wire/types.go`：领域数据结构契约（`Content`、`Part`、`GenerationConfig`）。
  - `streaming/parser.go`：流式 JSON 增量状态机解析器，去除 XSSI 前缀并按括号深度切片分块。
  - `transport/client.go`：HTTP/2 传输层（连接池、显式 PING 保活、preflight OPTIONS 缓存），保证流式响应在结束或异常时关闭底层流并上报具体异常类型。
  - `gateway/discovery.go`：可用模型列表动态探测与本地静态目录降级。
- **账号与持久化子系统 (`accounts/`)**：
  - `store.go`：账号凭据持久化存储（临时文件 + rename 原子替换保障并发安全）。
  - `cookies.go`：Cookie 格式解析、精简过滤、`auth.json`/`meta.json` 读取与 `SAPISIDHASH` 鉴权头计算。
  - `probes.go` / `envprobe.go`：多子账号递归探活（u/N 向下探测、403 风控熔断、邮箱/等级回填）。
- **观测与预算子系统**：
  - `history/`：SQLite 请求历史（WAL、索引、过滤查询、保留清理、投递回执）与指标聚合。
  - `signatures/`：工具/思考签名持久化缓存与 5 阶段签名追踪。
  - `upstreamdump/`：上游交换快照（脱敏头、proof 截断、环形淘汰）。
  - `requestmemory/` + `memorybudget/`：请求内存预算预留与 cgroup 档位。
  - `proxybridge/`：TURN/SSTP → SOCKS5 桥接子进程托管（per-URI 锁、启动错误契约、空闲回收）。
  - `logging/`：环形日志、文件落盘与凭据脱敏（`RedactText`）。
## 3. 请求生命周期与执行时序

从客户端请求到获取流式响应的端到端调用时序：

```mermaid
sequenceDiagram
    autonumber
    actor Client as 客户端调用方
    participant API as Go HTTP 路由层 (internal/api)
    participant Rotator as Rotator
    participant APISvc as application.Service
    participant Facade as gateway.Client
    participant Session as gateway.Session
    participant Signer as waa.Signer
    participant Codec as internal/wire
    participant Transport as internal/transport
    participant Google as Google AI Studio (alkali)

    Client->>API: POST /v1beta/models/gemini-3.7-flash:streamGenerateContent
    API->>Rotator: 获取目标模型可用账号 (Sticky 检查)
    Rotator-->>API: 返回当前可用账号 (如 u/0)
    API->>APISvc: StreamGenerateContent(stream=True)
    APISvc->>Facade: Stream(...)
    Facade->>Session: Context()
    Session-->>Facade: 返回当前活跃会话上下文
    Facade->>Session: Prepare(contents, ctx, model)
    Session->>Signer: 计算 SHA-256 内容摘要并请求 /v1/proof/mint
    Signer-->>Session: 返回 !dXaldhL... (WAA 证明 Token)
    Session-->>Facade: 返回 Prepared（含 snapshot 与代理端点）
    Facade->>Codec: wire.Encode(model, contents, snapshot...)
    Codec-->>Facade: 返回最终组装的 Wire JSON Payload
    Facade->>Transport: POST /GenerateContent (SAPISIDHASH + Cookie)
    Transport->>Google: HTTP/2 分块推送字节流
    Google-->>Transport: 流式响应体
    Transport-->>Facade: chan 字节分块
    Facade-->>APISvc: 增量 UTF-8 解码与 JSON 分块解析 (streaming + wire)
    APISvc-->>Client: SSE 流式分发 (data: {"candidates": [...]})
```

## 4. 并发控制与高可用设计

### 4.1 异步连接池与增量流式解析

- 通过 `internal/transport` 维护共享 HTTP/2 连接池（显式 PING 保活，`AISTUDIO_UPSTREAM_H2_PING_INTERVAL_SECONDS`）。
- 流式请求通过增量 UTF-8 解码与括号深度状态机（`internal/streaming`）进行增量解码与切块，避免多字节 UTF-8 字符跨 chunk 截断乱码。
### 4.2 模型独立限流、403 鉴权隔离与 Sticky 调度

- **模型级配额隔离**：各账号针对不同模型（如 `gemini-3.7-flash`、`gemini-3.8-flash`）的 429 状态独立记录，单模型额度耗尽不影响其他模型的正常调用。
- **403 鉴权异常快速避让与自愈**：当账号遭遇 `The caller does not have permission` (403) 异常时，调度器立即对该账号增加动态调度惩罚权重（`auth_errors * 200.0`），优先调度至健康备用账号；若无备用号则触发在位会话刷新与重新签名自愈。
- **Sticky 黏性调度**：默认保持当前活跃账号，直到该账号针对当前模型遭遇 429 限流或 403 异常时，才自动顺延切换至下一个健康账号。
- **自动配额重置**：每日模型调用按美西时间（`America/Los_Angeles`）零点切日，标准时为北京时间 16:00，夏令时为北京时间 15:00。跨日后读取或记录用量时自动更新计数，无需重启服务。

### 4.3 防切号雪崩互斥锁 (`_switch_lock`) 与自愈

当多个并发协程同时遭遇 429 限流或 403 权限异常时：
1. 率先获得 `_switch_lock` 的协程执行实质性切号与内存会话上下文切换；
2. 后续排队获得锁的协程通过双重检查（Double-Checked Locking），识别到账号已被切换至健康账号且对当前模型可用，直接复用重试，避免并发异常导致多次无谓切号；
3. 若为单账号或备用账号全部耗尽时，系统自动对当前账号触发在位会话刷新（In-Place Refresh）并重新签名重试。

### 4.4 会话切换与请求上下文绑定

在多账号并发场景下，`gateway.Session` 维护请求级凭据隔离：
1. **内存上下文切换**：触发账号轮换时，`Session` 从目标账号的 `auth.json` 与 `meta.json` 加载 Cookie、`auth_user` 与 `tier`，构造新的会话上下文；
2. **请求上下文绑定**：每个 `Prepared` 在签名时绑定当时的会话上下文，后续 HTTP 传输直接使用该上下文的凭据，避免并发切号期间跨账号串号。

### 4.5 协议转换与资源约束

- Gemini、Chat Completions、Claude Messages 和 Responses 共用模型请求的并发、请求体上限与总超时。并发准入在首次数据库写入前完成，超额请求不会排队争抢历史记录写锁。
- 兼容路由直接消费 Gemini 管线的结构化帧，仅在最终 HTTP 出口序列化 SSE；原生 Gemini HTTP 输出保持 SSE。外部字符串/字节帧仍支持增量 UTF-8 解码。
- 工具调用按明确的调用 ID 合并参数分片及累计快照；无 ID 的完整调用保持独立。参数不完整时返回流式错误，异常 finishReason 不会把待完成调用转换为可执行调用。
- 工具签名通过 `extra_content.google.thought_signature` 扩展字段往返，客户端需保留该字段。Claude thinking 的真实 Gemini 签名封装于 `signature` 中；占位签名不会作为真实签名传给上游。纯文本轮的尾部空文本签名载体（wire 抓包形态）会回填到最后一个 thinking 块：非流式直接覆写占位签名，流式在 `finish()` 前对该块补发 `signature_delta`（Anthropic SDK 按索引赋值语义，后到覆盖占位值）。`valid_thought_signature` 接受 URL-safe / 缺 padding 的 Base64 变体，与 wire 编码侧归一化语义对齐。OpenAI 侧 assistant 回传的 `reasoning_content`（及 OpenRouter `reasoning` 字符串形态）转为 thought part，思考链签名随消息级 `extra_content` 往返（非流式 message / 流式终结块 delta 同一载体形态）；Responses 侧非空 reasoning item 双向保留 summary 与 `extra_content` 签名。thinking 签名按思考摘要全文哈希入持久化缓存（与函数调用签名同一文件），thought part 无有效签名时由规范化层精确匹配回注，拆分思考块回传时按整轮拼接文本兜底回注（末位 part 权威语义）。流中已出现 functionCall 时裸签名 part 不再记为思考链签名（防调用签名迟到污染 thinking 缓存触发上游 400）；混合 id 分片链（首帧无 id、续帧带真实 id）归并到同一调用并采纳真实 id。详见 `THOUGHT_SIGNATURE_FIDELITY_2026-11-25.md` 与 `HARNESS_TOOL_CALL_AUDIT_2026-11-26.md`。
- 带 `anthropic-version` 请求头时，`GET /v1/models` 支持双向游标及 `lifecycle[]` 筛选。列表与详情中的 `active` 仅表示本地网关目录提供该模型，不保证上游可用；网关没有弃用或退役目录。
- Responses 采用无状态模式：请在 `input` 中按顺序传入完整的对话项，完整消息本身可以带 `id`。网关不查找 `previous_response_id`、`conversation`（字符串 ID 或含 ID 的对象）或显式 `item_reference` 指向的历史。此类引用在媒体转换和生成保活前即被拒绝，返回 HTTP 400。
- Responses 的 system/developer 消息进入 `systemInstruction`。Chat Completions 拒绝 `n != 1`。
- Chat Completions 和 Responses 在 `parallel_tool_calls=false` 时每轮最多交付一个函数调用。若确认后仍有多个应交付的调用，网关拒绝整批，不截取、不代执行。Chat 返回 HTTP 502；若已发送保活或开始 SSE，则保留 HTTP 200，在错误正文中报告 502，不发 `[DONE]`。Responses 返回 `status: "failed"`（流式为 `response.failed`）。
- Claude Messages 在 `tool_choice.disable_parallel_tool_use=true` 时，`auto` 最多交付一次工具调用，`any` 要求一次，`tool` 要求一次指定名称的调用。仅在正常完成时核对停止词前可交付的调用，不改写截断和拒绝。冲突时整批拒绝，返回 HTTP 502；若已发送保活或开始 SSE，则保留 HTTP 200，返回 `api_error`，不发 `message_stop`。
- Responses 客户端应监听 `response.completed`、`response.incomplete` 和 `response.failed`。OpenAI Python SDK 3.68.0 的 `get_final_response()` 仅接受 completed；截断与失败需从相应事件读取状态，网关不会为此伪造成功事件。
- JSON Schema 支持本地 `$ref`、`$defs` 和 JSON Pointer 转义；外部引用、循环引用及过于复杂的展开返回 400。wire Schema 的能力子集仍不等同于完整 JSON Schema/strict 验证。
- 媒体下载在单次请求内复用连接，最多 4 路并发、64 次远程下载；保持输入顺序，逐项限制 20 MiB，总体积受 `AISTUDIO_MAX_REQUEST_BYTES` 约束。取消或失败时关闭全部下载连接。
- 代理连接池退役后不接受新租约，等待已有租约释放再关闭；进程关闭时统一回收。增量 JSON 解析按分片缓存并仅在分块闭合时拼接，单块上限 64 MiB、容器深度上限 128。
- Gemini 的 `candidatesTokenCount` 只计可见输出，`thoughtsTokenCount` 单独计数；Chat/Responses 的输出 token 含思考 token。Claude 的 `input_tokens` 排除另外报告的缓存读取 token。

本地解析基准（不含网络、签名及模型生成时间）：

本地解析基准（不含网络、签名及模型生成时间）由测试固化：流式分块与代理对
边界在 `internal/streaming/parser_test.go`，抗截断识别器与通道仲裁在
`internal/application/antitruncation_test.go`，wire 编解码逐字节对照在
`internal/wire/wire_test.go`：

```bash
go test ./internal/streaming/ ./internal/wire/ ./internal/application/ -count=1
```

## 5. 跨平台支持与依赖隔离

| 平台 | 运行模式 | 传输与签名后端 |
|---|---|---|
| **Android (Termux)** | Termux 原生宿主运行 | Go `net/http` (HTTP/2) + `waa.Signer` (本地 Go 或远程 NodeVM) |
| **Linux (x86_64 / arm64)** | 原生宿主运行 | Go `net/http` (HTTP/2) + `waa.Signer` (本地 Go 或远程 NodeVM) |
| **macOS (Apple Silicon / Intel)** | 原生宿主运行 | Go `net/http` (HTTP/2) + `waa.Signer` (本地 Go 或远程 NodeVM) |
| **Windows (x64)** | 原生宿主运行 | Go `net/http` (HTTP/2) + `waa.Signer` (本地 Go 或远程 NodeVM) |
| **Docker 容器** | 多阶段构建（`golang:1.27-bookworm` → `debian:bookworm-slim`，amd64 / arm64） | Go `net/http` (HTTP/2) + `waa.Signer` (本地 Go 或远程 NodeVM) |
> 依赖管理使用 Go modules（`go.mod` / `go.sum`，SQLite 采用纯 Go 的 `modernc.org/sqlite`，无 CGO）。主服务编译为单静态二进制，无运行时解释器依赖；waa-signer 与 proxybridge 为独立 Go 模块，各自构建静态产物。
