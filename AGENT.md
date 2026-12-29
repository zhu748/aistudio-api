# 智能体协作与开发规范 (AGENT.md)

本文档面向所有参与本项目的代码代理（Coding Agents）与开发者，明确核心架构共识、运行环境约束与代码规范。

---

## 1. 核心架构与设计原则

`aistudio-api` 是 Google AI Studio 反向代理网关（Go 实现），提供原生 **Gemini API 兼容接口**（`/v1beta/...`），并附带 **OpenAI / Anthropic Claude / OpenAI Responses 协议兼容层**。

- **Gemini 协议实现**：实现 Gemini 官方 `/v1beta/...` 接口规范（包含 thinking、multimodal、image-generation、function calling 等）。
- **OpenAI / Claude / Responses 兼容层**：在 Gemini 管线之上做双向协议转译（请求→`GeminiRequest`，响应/流→对应协议格式），完整复用账号轮换、重试与抗截断传输，不另建独立链路。
- **无浏览器 WAA 签名架构**：通过独立 `waa-signer`（嵌入式 SpiderMonkey 152 + Firefox 152 DOM 宿主，仓库 `waa-signer/` 子模块）或兼容的远程证明签名服务生成 `!proof` 令牌，配合 HTTP/2 连接池直连 Google AI Studio。
- **代码即事实标准（Code as Ground Truth）**：以通过测试验证的代码为准。当文档与代码逻辑不一致时，以代码为准并同步更新文档。
- **接口契约优先（Contract over Brittle Mocks）**：测试应对齐公共接口契约，避免耦合私有属性。
- **协议索引常量化（No Magic Numbers）**：Protobuf-over-JSON 数组下标统一定义为 `internal/wire/spec.go` 中的具名常量。

## 2. 运行时与环境约束

- Go 1.27+；主服务纯 Go（`CGO_ENABLED=0` 可静态构建，SQLite 使用 `modernc.org/sqlite`）。
- `waa-signer` 构建需要 zig 工具链与 SpiderMonkey 静态库（`waa-signer/build.sh` 自动处理）；无本地签名器时可配置远程 WAA 服务。
- `proxybridge/`（TURN/SSTP → SOCKS5）为独立 Go 模块，主进程以子进程方式托管。

## 3. 代码质量规范

- `gofmt` / `go vet` 必须零告警；提交前运行 `go test ./cmd/... ./internal/...`（避免扫描 `web/node_modules`）；完整竞态与独立模块检查运行 `make test`。
- 与上游交换的 wire 结构一律走 `internal/wire`，禁止在业务层手写数组下标。
- 并发共享状态必须显式持锁（`sync.Mutex`/`sync.RWMutex`），热路径避免锁内 I/O。

## 4. 并发安全与多账号守则

- 账号凭据切换（`internal/gateway/session.go`）与调度（`internal/rotator`）的所有状态变更必须持锁完成。
- 429 冷却与太平洋午夜重置的时区固定为 `America/Los_Angeles`（与 AI Studio 配额窗口一致）。
- 任何请求路径都不得假设「当前活跃账号」在 await 期间保持不变；凭据在 `Prepared` 中冻结。

## 5. 代码结构索引

见 `README.md` 第 2 节的包职责表与第 7 节的目录结构。
