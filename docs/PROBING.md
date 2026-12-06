# 本机协议探测（curl 手册）

对运行中的 aistudio-api 发起真实模型请求，验证四套协议（Gemini 原生、
OpenAI Chat、Responses、Claude Messages）的通路、流式与工具回传。原
Python 探测脚本已随 Python 实现移除（历史版本：
`git show origin/main:scripts/probe_aistudio.py`）；本页给出等价的
curl 操作序列。探测只访问网关本身，不直接重放 Google 内部 RPC，也不会
导入或修改账号。

## 准备

1. 在能连接 Google 出口代理的本机或服务器上启动项目：

   ```bash
   go run ./cmd/aistudio-api --port 8080   # 或 make build && ./bin/aistudio-api
   ```

2. 在 `http://127.0.0.1:8080` 管理界面导入自己的 Cookie，配置该账号的
   SOCKS5 出口，并确认启用的账号就是准备测试的账号。多账号轮换可能使
   不同请求使用不同账号，探测报告不采集账号标识。
3. 在网关设置中选择已经安装、可运行的本地签名器 `local_spidermonkey`，
   可参考 `waa-signer/README.md`。仓库默认选择远程签名器；Cookie 是否发给
   签名服务取决于网关配置。
4. 如果网关设置了 API key，将其写入环境变量 `KEY`。没有配置 API key 时
   网关放行本机请求。不要把 Google Cookie 填到 API key。

## 探测序列

设 `BASE=http://127.0.0.1:8080`、`MODEL=gemini-3.5-flash-lite`（换成本机
账号实际可用的 ID）。每次探测记录：HTTP 状态、首批字节耗时（curl 的
`-w '%{time_starttransfer}'`）、token 用量与内容长度。

```bash
# 1. 模型目录（目录可能来自缓存，通过目录请求不能证明 Google 登录态健康）
curl -s "$BASE/v1/models" -H "Authorization: Bearer $KEY" | head -c 400

# 2. Gemini 原生：非流式
curl -s "$BASE/v1beta/models/$MODEL:generateContent" \
  -H "x-goog-api-key: $KEY" -H "Content-Type: application/json" \
  -d '{"contents":[{"role":"user","parts":[{"text":"用一句话介绍 HTTP/2"}]}]}'

# 3. Gemini 原生：SSE 流式（分块事件数应 > 1，末块带 usageMetadata）
curl -sN "$BASE/v1beta/models/$MODEL:streamGenerateContent" \
  -H "x-goog-api-key: $KEY" -H "Content-Type: application/json" \
  -d '{"contents":[{"role":"user","parts":[{"text":"数到 5"}]}]}' | head -40

# 4. OpenAI Chat：非流式 + 流式
curl -s "$BASE/v1/chat/completions" -H "Authorization: Bearer $KEY" \
  -H "Content-Type: application/json" \
  -d '{"model":"'$MODEL'","messages":[{"role":"user","content":"1+1=? 只回答数字"}]}'
curl -sN "$BASE/v1/chat/completions" -H "Authorization: Bearer $KEY" \
  -H "Content-Type: application/json" \
  -d '{"model":"'$MODEL'","stream":true,"messages":[{"role":"user","content":"数到 3"}]}' | head -30

# 5. Responses：事件流以 response.created 开始、response.completed 结束
curl -sN "$BASE/v1/responses" -H "Authorization: Bearer $KEY" \
  -H "Content-Type: application/json" \
  -d '{"model":"'$MODEL'","stream":true,"input":"2+5=?"}' | head -30

# 6. Claude Messages：非流式（流式加 "stream":true）
curl -s "$BASE/v1/messages" -H "x-api-key: $KEY" \
  -H "anthropic-version: 2023-06-01" -H "Content-Type: application/json" \
  -d '{"model":"'$MODEL'","max_tokens":64,"messages":[{"role":"user","content":"hi"}]}'

# 7. 工具定义与结果回传（只回传已知加法 2+5=7，不执行模型提出的任意函数）
curl -s "$BASE/v1/chat/completions" -H "Authorization: Bearer $KEY" \
  -H "Content-Type: application/json" -d '{
    "model":"'$MODEL'",
    "messages":[
      {"role":"user","content":"调用 add 工具计算 2+5"},
      {"role":"assistant","tool_calls":[{"id":"call_1","type":"function",
        "function":{"name":"add","arguments":"{\"a\":2,\"b\":5}"}}]},
      {"role":"tool","tool_call_id":"call_1","content":"7"}],
    "tools":[{"type":"function","function":{"name":"add",
      "parameters":{"type":"object","properties":{"a":{"type":"number"},"b":{"type":"number"}}}}}]
  }'

# 8. thinking（思考文本长度为零不能单凭一次探测证明模型没有进行思考）
curl -s "$BASE/v1beta/models/$MODEL:generateContent" \
  -H "x-goog-api-key: $KEY" -H "Content-Type: application/json" \
  -d '{"contents":[{"role":"user","parts":[{"text":"9.11 和 9.9 哪个大"}]}],
       "generationConfig":{"thinkingConfig":{"thinkingLevel":"dynamichigh"}}}'
```

## 判读要点

- **逐个请求、不自行重试**：网关内部的重试和账号轮换可能使上游请求数高于
  发出的探测数。鉴权拒绝、限流和部分网关错误应停止剩余探测；功能级 400
  保留失败结果并继续检查其他功能。
- `time_starttransfer` 是首批响应体字节耗时，可能只是 `response.created`
  等元数据，不代表模型首字时间；非流式结果也不能用于测量模型首字。
- 工具探测只验证：模型能否发起带 `tool_calls` 的响应、结果回传后能否正常
  续写（工具签名经 `extra_content.google.thought_signature` 往返，客户端需
  保留该字段）。
- Claude 的 JSON 输出探测是提示词约束；当前网关未提供 Claude 原生结构化
  输出参数，不能将通过解释为服务端强制 Schema。
- 本手册不覆盖图像/音视频生成、Live/WebSocket 或原始 WAA 报文；这些需要
  单独的能力探测或浏览器抓包。
