# WAA Signer (Google AI Studio 独立 Go 签名服务)

基于 [Mag1cFall/AIStudio2API](https://github.com/Mag1cFall/AIStudio2API) 核心内核抽离的独立 WAA (Web App Attestation / BotGuard) 证明签名服务。

## 方案特性
1. **独立进程与嵌入式运行时**：基于 SpiderMonkey 159 (`v159.0-aistudio2api.4`) 引擎与 Firefox 159 宿主环境（`firefox159.json.gz`、C++ WebIDL 懒加载原型链、共享 `JSContext` 分片池 `shard.go`、按账号固化的鼠标/点击/粘贴行为节奏、Windows 语音清单、可信指针/虚拟时钟/导航时序拟真，以及 Firefox 159 uTLS ClientHello + TLS 会话票据缓存），无需启动完整无头浏览器。
2. **实测性能与热复用寿命**：
   - 首次冷启动（加载页面与初始化 VM）：约 5-8 秒（页面启动/目录/follow-up RPC 异步发送，不阻塞首签）
   - 二次热复用：约 10-30 毫秒（滚动 Cookie 轮换通过 `cookie_match.go` 智能匹配复用热 Worker）
   - 并发冷启动经 `singleflight` 合并；热 Worker 最长复用 **6 小时**（`maxWorkerAge`），超龄自动回收以防构建号与 `visitId` 老化触发 403
3. **环境特征匹配**：
   - 提取与当前 VM 会话绑定的 `User-Agent`、`X-AIStudio-Visit-Id`、`X-Goog-Ext-519733851-Bin`、`X-Goog-Api-Key` 等动态头并在响应中返回。
   - 避免外层 HTTP 请求头与 Proof 加密声明的客户端环境不一致导致 403 错误。
4. **接口支持**：
   - `GET /health`：返回引擎版本（`spidermonkey-159`）与活跃 Worker 数。
   - `POST /v1/proof/mint`：与 `aistudio-api` 签名客户端接口兼容。
   - `POST /v1/rpc/send`：使用内部 Firefox 159 uTLS / HTTP2 连接池直接代理发送受保护 RPC。
   - `-check`：自检二进制可用性并输出 `{"ok":true,"engine":"spidermonkey-159","mode":"http"}` 后退出。
---

## 跨平台一键编译

### 前置要求
- Go 1.27+ (`go version`，与 `go.mod` 一致；脚本支持 `GOTOOLCHAIN=auto`)
- C/C++ 编译器：强烈推荐 `zig` 0.17.1+（免配置支持静态交叉链接，脚本支持自动下载并校验 SHA-256），macOS 亦可使用 Xcode Command Line Tools `clang`

### 编译命令

#### Linux / macOS / Android (Termux)
在 `waa-signer/` 目录下执行：
```bash
bash build.sh
```
脚本会自动识别 CPU 架构与操作系统（Linux x64/arm64、macOS arm64/amd64），按 `deps.env` 中固定的官方 SHA-256 拉取并校验对应的静态 `spidermonkey-v159.0-aistudio2api.4` 依赖，产出单一无外部依赖的二进制文件 `bin/waa-signer` 并自动执行 `-check` 自检。

#### Windows (CMD / PowerShell)
在 `waa-signer\` 目录下直接运行：
```bat
build.bat
```
或在 PowerShell 中执行：
```powershell
.\build.ps1
```
脚本会自动完成依赖下载、SHA-256 校验与编译，产出 `bin\waa-signer.exe` 并执行纯净 `PATH` `-check` 自检。
> **Windows 编译小贴士**：推荐使用轻量免配置的 Zig 编译器（执行 `winget install zig.zig` 或让脚本自动下载 Zig `0.17.1`）。

#### Docker
本项目主 Dockerfile 已内置多阶段自动编译阶段，直接 `docker build -t aistudio-api .` 即可自动构建并内置 `waa-signer`，容器启动时自动拉起，无需手动操作。
---

## 运行与参数说明

```bash
./bin/waa-signer [参数]
```

| 参数 | 环境变量 | 默认值 | 说明 |
| :--- | :--- | :--- | :--- |
| `-check` | - | `false` | 输出 JSON 自检结果后退出 |
| `-listen` | `LISTEN_ADDR` / `PORT` | `127.0.0.1:8081` | HTTP 服务监听地址 |
| `-proxy` | `AISTUDIO_PROXY` / `HTTPS_PROXY` | 未显式传入时探测常见 HTTP CONNECT 本地代理端口 | 上游代理 URL (HTTP/HTTPS/SOCKS5；支持 `direct`/`none`/`off`) |
| `-state-dir` | `WAA_STATE_DIR` | 系统临时目录下的 `aistudio_waa_workers` | Worker 指纹与解释器缓存目录 |
| `-locale` | `WAA_LOCALE` | `en-US` | 浏览器环境语言 |
| `-timezone` | `AISTUDIO_TIMEZONE` | `America/Los_Angeles` | 浏览器环境时区 |
| `-shared-secret` | `SIGNER_SHARED_SECRET` | 空 | `/v1/*` 接口的 Bearer 共享密钥；对外监听时必填 |

监听地址优先级为 `-listen` > `LISTEN_ADDR` > `PORT` > `127.0.0.1:8081`。
主服务自动拉起的签名器始终监听本机 `127.0.0.1:8081`，不受 Render 等平台为主服务注入的 `PORT` 影响。

面板“测试连通”会先尝试启动内置本地签名器，再访问 `/health`，不会切换当前激活节点。
切换本地节点失败时会明确显示二进制缺失、执行权限、退出码或探活超时，并显示实际回退的节点。
`/health` 仅验证服务在线；账号 Cookie 和上游网络是否可用需通过实际请求确认。

### 后台守护启动示例
```bash
nohup ./bin/waa-signer -listen "127.0.0.1:8081" -proxy "http://127.0.0.1:7890" > waa-signer.log 2>&1 &
```

---

## HTTP 接口定义

### 1. 探活 `GET /health`
```json
{
  "engine": "spidermonkey-159",
  "ok": true,
  "status": "ok",
  "workers": 1
}
```

### 2. 签名 `POST /v1/proof/mint`
**请求体 (JSON)**：
```json
{
  "cookies": "SID=...; SAPISID=...; __Secure-1PSID=...",
  "authUser": 0,
  "g1Tier": "TIER1",
  "model": "models/gemini-3.8-flash",
  "prompt": "用户提示词文本",
  "wireContents": []
}
```
**响应体 (JSON)**：
```json
{
  "ok": true,
  "poolState": "hot",
  "digest": "7cf1b1f9ef045379fb27a3177f0dd73f671839da3db441cbaae0cac58145d80f",
  "proof": "!enmleR3NAAY187QsFfNCJe3GmEsUzL87AEABEArZ1OshTDyK2...",
  "headers": {
    "User-Agent": "Mozilla/5.0 (Windows NT 10.0; Win64; x64; rv:159.0) Gecko/20100101 Firefox/159.0",
    "Authorization": "SAPISIDHASH ...",
    "Cookie": "...",
    "X-AIStudio-G1-Tier": "TIER1",
    "X-Aistudio-Visit-Id": "v1_...",
    "X-Goog-Api-Key": "AIzaSy...",
    "X-Goog-Authuser": "0",
    "X-Goog-Ext-519733851-Bin": "CAASAUIwATgEQABQBFgDYgJKUHAAeAGQAQCYAQE="
  }
}
```

### 3. 原生连接池转发 `POST /v1/rpc/send`
直接复用底层已建立的 Firefox 159 uTLS / HTTP2 连接池向 Google MakerSuiteService 发送原生请求。
