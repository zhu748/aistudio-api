# 2026-12 真机抓包对齐与 Trial Pro / 思考档位核实 (`CAPTURE_ALIGNMENT_2026-12.md`)

基于 `不同pro抓包.zip` 内两份 Android Chrome 157 Reqable HAR（`protrial.har`、`paid pro号.har`）、`这个.zip` 强刷抓包（`trailpro开xhigh并刷新页面.har`）与抓包内嵌的 AI Studio 前端 bundle（`_b` 基础模块 `247__b.js`、`m=AgQvWc` / `googleapis_proxy`）整理。所有账号标识、Cookie、令牌与结算账户 ID 均已脱敏。

---

## 1. 请求头对比

- 核心鉴权与必需头**无变化**：`Authorization`（`SAPISIDHASH`）、`Cookie`、`Origin`、`Content-Type: application/json+protobuf`、`X-Goog-Api-Key`（未变）、`X-Goog-AuthUser`、`X-AIStudio-Visit-Id`。
- **Trial Pro 与 Paid Pro 均发送 `X-AIStudio-G1-Tier: TIER1`**（无新增 tier header 值）。
- `gapi` JS 允许列表出现 `X-AIStudio-Quota-Tier`，但两份抓包的全部请求均未发送。
- `X-Goog-Ext-519733851-Bin`（由 `GetLoggingContext` 响应按字段号序列化得到）：
  - `paid pro号.har`：`field 1=1, field 2="L", field 6=1, field 7=4, field 8=0, field 10=4, field 12="US", field 14=1, field 15=1, field 18=0, field 19=1`
  - `protrial.har`：`field 1=0, field 2="B", field 6=1, field 7=4, field 8=0, field 10=4, field 11=3, field 12="US", field 14=1, field 15=1, field 18=0, field 19=1`
  - 静态回退（`internal/transport/headers.go`）已将 `field 14` 由 `0` 同步为 `1`。`waa-signer` 运行时仍动态请求 `GetLoggingContext`。
- 两份抓包均为 Android Chrome 157（带 `sec-ch-ua*`、`x-browser-*`、`x-client-data`）；本仓库有意保持 Firefox 152 + SpiderMonkey 152 一致指纹，不混用 Chrome 专属头。

## 2. 思考强度（Thinking Level）：显示枚举 vs `GenerateContent` wire 双口径

结合 `origin/python` 历史实测提交（`9a4eef9a`、`5453c0b5`、`4420744b`）与本次抓包内嵌前端 `m=AgQvWc`（Live / Bidi 模块）：

1. **显示层 / 目录枚举**（`ListModels[71][6]` 与 Live 模块 `_.WTi` / `_.RTi` / `I8k` / `AL`）：
   - `6=NONE`、`4=MINIMAL`、`1=LOW`、`2=MEDIUM`、`3=HIGH`、`5=EXTRA_HIGH`（`Extra High` / `xhigh`）、`7=MAX`。
   - 注：`m=AgQvWc` 中看到的 `d4c` / `s4c` 为 `/v1/bidiGenerateContent` 与 `/v1/createInteractionBidiStream`（Live/Bidi 通道），并非 `MakerSuiteService/GenerateContent` 序列化器（位于未抓到的 `_b` 基础模块中）。
2. **`GenerateContent` wire 实测口径**（真机抓包铁证）：
   - 2026-11-15 Reqable 真机抓包（`9a4eef9a`）：`gemini-4-hydrogen` UI「Extra High」实发 `[1, null, null, 6]` → **200**（双样本）；发 `5` → **400** `"Thinking level EXTRA_HIGH is not supported"`。
   - 2026-11-24 21:27 Reqable 真机抓包（`5453c0b5`，150 条 HAR）：UI `xhigh/high/medium/low` 实发 `[1, null, null, 6/3/2/1]`（`6→503`、`3→503`、`2/1→429`，均为容量/限流类错误，已过参数校验）。
3. **当前项目处理（与 `origin/python` `4420744b` 一致，并获 2026-12 真机验证）**：
   - **`trailpro开xhigh并刷新页面.har` 实测铁证**：`gemini-helium` 开启 `xhigh` 后实发 `GC[3] = [null,null,null,32768,1,0.95,64,null×6,1,null,null,[1,null,null,6],null×28,1]` → **HTTP 200**，证实 `thinkingConfig` wire 档位为 **`6`**。
   - **更正 `32768` 默认值误判（`247__b.js` + `231_AgQvWc.js` 源码 + 用户截图实锤）**：`gemini-helium` / `gemini-4-neon` / `gemini-4-hydrogen` 的 UI 默认 `Output length` **确实是 `65536`**（`outputTokenLimit = row[6] = 65536`，仅 `gemini-4-carbon` 为 `32768`）；`row[85]`（proto field 86）实为自动续写上限 **`1048576`**（UI 提示 *"Up to 1,048,576. Responses beyond 65,536 tokens continue automatically in multiple parts, so they take longer."*），能力 `91`（`row[64]`，`output_continuation`）控制 `GC[45]=1`。抓包首包之所以出现 `32768`，是因为浏览器在 `GC[45]` 为真且目标 `maxOutputTokens > 32768` 时，会把总目标存入 `BYb` 并把**第 0 轮**线速请求切成 `32768`，结束时若收到 `continuationToken`（candidate 字段 9）且 `finishReason === 22`（或 `finishReason === 2` 且本轮上限 `< BYb`），再携请求顶层字段 `17` 续写下一轮 `Math.min(BYb, (round+1)*32768)`。`internal/modeldefs/defaults.go` 已恢复 `BrowserDefaultMaxTokens` 默认 **`65536`**（仅受 `outputTokenLimit` 钳制）。
   - 注：JS `_.WTi` 中预留了 `7=MAX`（`"Max"`），但 2026-12 全量 51 个模型目录均未启用（仅出现 `default: [1,2,3,4]`、`levels: [1,2,3,4,5,6]`）。
   - `internal/gateway/discovery.go` 的 `translateDisplayThinkingLevelsToWire` 在目录缓存入口执行幂等 `5 -> 6` 转换：**仅当列表含 `5` 且不含 `6` 时**才把 `5` 转为 `6`（`defaultThinkingLevel == 5` 同理转为 `6`），因此 `gemini-4-neon` / `gemini-helium` / `gemini-4-hydrogen` 会从 `[..., 5]` 归一化为 `[..., 6]`，而 Live 模型的 `[6, 4, 1, 2, 3]` 原样保留不被改写。
   - `internal/wire/types.go`、`internal/modeldefs/defaults.go`、`internal/application/normalize.go`、`internal/api/routes_config.go`、`web/src/components/config/{types,schema}.ts` 均维持 wire 口径（`VERY_HIGH=5`、`EXTRA_HIGH=6`，`xhigh`/`extra_high`/`max` → `6`）。

## 3. 模型目录变化（`ListModels` 51 条 vs 原静态 41 条去重）

- **Trial Pro 与 Paid Pro 返回的 `ListModels` 逐字节完全一致**（均为 `254225` 字节）。
- **新增 `generateContent`/图像/音频模型（已同步进 `models_static.json`）**：
  - `gemini-helium`（免费，别名 `featured-helium`，`1048576/65536`，默认 `3`，目录档位 `[4,1,2,3,5]` → 静态/wire `[4,1,2,3,6]`，`[83]=1`，`[85]=1048576`）
  - `gemini-nano-banana-3`（付费 `paid=2, [82]=[1,3], [95]=1`，`131072/65536`，默认 `2`，档位 `[4,2,3]`）
  - `lyria-4`（付费 `paid=2, [82]=[1,3], [95]=1`，`1048576/65536`）
  - `gemini-transcribe-1`（免费，`1048576/262144`）
- **其他新增非 `generateContent` 模型（按 `parseModelRow` 过滤规则暂不暴露到 `/v1/models`）**：
  `gemini-decision-1`、`gemini-decision-2`、`gemini-live-1`、`gemini-4-live`、`gemini-live-duplex-1`、`gemini-4-live-translate`、`gemini-transcribe-live-1`、`genie-4`。
- **弃用并入别名（槽位 `[56]`）**：
  - `gemini-4-argon` → `gemini-4-neon` 的弃用别名；
  - `gemini-omni-1.1-flash` → `gemini-omni-1.2-flash` 的弃用别名；
  - `gemini-2.5-flash` / `gemini-2.0-flash` / `gemini-1.5-flash` / `learnlm-*` → `gemini-4-hydrogen`；
  - `gemini-2.5-pro` / `gemini-1.5-pro` / `gemini-exp-1206` → `gemini-4-neon`。
  - `models_static.json` 已移除尾部 4 条重复占位条目，保留原有 `gemini-4-argon` 主条以兼容既有离线配置与测试；在线 `mergeExtraModels` 改为同时检查别名，避免重复追加。
- **元数据漂移**：
  - `gemini-4-neon` / `gemini-4-hydrogen` / `gemini-4-carbon` 显示名去掉 `"4"`（`Gemini Neon` / `Gemini Hydrogen` / `Gemini Carbon`）。
  - `gemini-4-neon` / `gemini-4-hydrogen` / `gemini-helium` 静态 `thinkingLevels` 均为 wire 口径 `[..., 6]`。
  - `gemini-3.5-flash-lite`、`gemini-3.1-flash-lite` 补齐 `unknownFlag13=1`（`[83]=1`）。
  - `gemini-3.1-flash-lite-image` 记录 `paidCode=1`（`[77]=1`）。
  - `gemini-3.5-live-translate-preview` 上下文改为 `16384/32768`。

## 4. Trial Pro / Paid Pro / Ultra 分级定谳（`_b` 源码 + 双账号抓包实锤）

1. **`GetAiStudioBenefitTier` 自动识别规则（已落地）**：
   - 抓包实测对照：**Paid Pro** 返回 **`[1, null, 1]`**，**Trial Pro** 返回 **`[1, null, 0]`**；两者请求头**均发 `X-AIStudio-G1-Tier: TIER1`**（与前端 `MCa` / `QCa` 源码一致）。
   - `_b` 源码（`_.OE`）确认：
     - 槽位 `[0]`（field 1）：`0=Free`、`1=Pro`、`2=Ultra`、`3=Plus`（前端将 `3` 折算为 `0` 不发 tier 头；项目保留 `Plus→TIER0` 兼容）。
     - 槽位 `[2]`（field 3，bool）：**`0`/`false` = Trial（试用），`1`/`true`/缺省 = Paid（正式付费）**；前端 `fi = (tier !== 0) && !isPaidSub`，标签显示 `"Pro Trial"` / `"Ultra Trial"`。
   - `ParseBenefitTierDetails` / `ParseBenefitTierResponse` 已自动把 `[1, *, 0/false]` 识别为 **`Pro_Trial`**，`[2, *, 0/false]` 记录调试日志（待需时可扩展 `Ultra_Trial`）。
2. **`ListModels` + `_.nya` 精确门控真值表（已落地）**：
   - `_b` 源码确认 Model proto 字段：`row[77]`=`paid`（`field 78 == 2`）、`row[82]`=`accessModes`（`field 83`，`a.da()`）、`row[87]`=`altAccessModes`（`field 88`，`a.ia()`，仅在实验开关 `C2a` 开启时接管）、`row[95]`=`restrictedPaidFlag`（`field 96`，bool，`a.aa()`，**为真即拦截 Trial 账号**）。
   - 精确条件：`e = (row[95] == 1) && (slot[2] == 0)`；当 `e` 为真时返回 `BLOCKED_LACKS_TIER`：
     - **免费**（`paid=false` 且 `[82]` 空）：`Free` / `Plus` / `Pro_Trial` / `Pro` / `Ultra` 全放行（如 `gemini-helium`、`gemini-4-hydrogen`、`gemini-3.8-flash`、`gemini-3.5-flash-lite`、`gemini-3.1-flash-lite`）。
     - **`[82]=[1,3]` 且 `[95]` 为空**：`Pro_Trial` / `Pro` / `Ultra` / `Ultra_20X` 放行（如 `gemini-3.1-pro-preview`、`gemini-3.6-flash`、`gemini-3-flash-preview`、`gemini-3.1-flash-image`、`gemini-2.5-flash-image`、`deep-research-*`）。
     - **`[82]=[1,3]` 且 `[95]=1`**：仅 `Pro` / `Ultra` / `Ultra_20X` 放行，**拦截 `Pro_Trial`**（如 `gemini-4-neon`、`gemini-nano-banana-3`、`gemini-nano-banana-2.1`、`gemini-3-pro-image`、`lyria-4`、`lyria-3.5`、`lyria-3-pro-preview`、`lyria-3-clip-preview`、`gemini-omni-1.2-flash`）。
     - **`[82]=[1,4]`**：仅 `Ultra` / `Ultra_20X` 放行，拦截 `Pro` 与 `Pro_Trial`（如 `gemini-4-carbon`）。
3. **补充观察**：
   - `trailpro开xhigh并刷新页面.har` 的 `ListBillingAccounts` 返回 `[]`（Paid Pro 有结算账号记录），`GetUserPreferences` 槽位 `[0]` 为 `1`（Paid Pro 为 `2`），但核心判别仍以 `GetAiStudioBenefitTier[2]` 为第一权威。
   - `row[82]` 与 `row[87]` 现已拆分保存（`gemini-4-neon` 为 `[82]=[1,3]` / `[87]=[1,3,4]`，`gemini-3.1-flash-lite` 为 `[82]=None` / `[87]=[1,3]`），仅以 `row[82]` 作为默认门控权威。

---

## 5. 遗留事项与待抓包验证项

### 5.1 多轮 `continuationToken` 自动续写（需实包抓包验证后再实现）
- **已知前端机制（`247__b.js`）**：
  - 含能力 `91`（`output_continuation`）的模型发请求时置 `GC[45]=1`；当目标 `maxOutputTokens > 32768` 时，浏览器把总预算存入 `BYb` 并将**第 0 轮**线速 `GC[3]` 设为 `32768`。
  - 流结束时若收到 `continuationToken`（candidate 字段 `9` / 下标 `8`），且 `finishReason === 22`（`FinishContinuing`）或 `finishReason === 2` 且本轮上限 `< BYb`，则克隆原请求、把 token 写入顶层字段 `17`（下标 `16`），并将 `GC[3]` 抬至 `Math.min(BYb, (round + 1) * 32768)` 后发起下一轮 `GenerateContent`。
  - `o8b` 会跨轮累加输出 / 思考 / 总 token 用量（字段 `2` / `10` / `8` / `3`）。
- **现状与差距**：
  - `internal/gateway/discovery.go` 目前仅将 `row[85] != nil` 记为 `unknownFlag45 = 1`，尚未保存具体上限数值 **`1048576`**。
  - `internal/wire/codec.go` 仍按 `unknownFlag45 = 1` 注入 `GC[45] = 1`；`internal/modeldefs/defaults.go` 已恢复 `BrowserDefaultMaxTokens` 默认 `65536`（仅受 `outputTokenLimit` 钳制）。
  - `internal/gateway/client.go` 尚未实现多轮 `continuationToken` 自动续写循环。
- **待实包确认的关键问题**：
  1. 单包直发 `GC[3]=65536` + `GC[45]=1`（不切 32k）时上游的真实行为：直接输出满 65k、在 32k 处以 `finishReason=22`/`2` 停住，还是报错；
  2. `cand[8]` / `req[16]` 在 `application/json+protobuf` 中的真实编码形态（bytes/base64/嵌套结构）、续写轮是否保持原 `contents` 不变、请求头与 `WAA` 签名是否逐轮重签；
  3. 续写轮的 `usage` 是否确为增量、`thought` / `thoughtSignature` 在分片边界是否会被截断。
- **复现抓包方法**：使用免费的 `gemini-helium`，将 `Output length` 设为 `65536`（或更高），诱导生成明显超过 32k token 的长响应，在 Reqable 中捕获连续两次 `GenerateContent`（含第二轮携带的续写 token）。

### 5.2 其他遗留
- **`Ultra_Trial`（`GetAiStudioBenefitTier` 返回 `[2, *, 0/false]`）**：当前仅在 `internal/accounts/probes.go` 输出调试日志，未升格为独立账号分级；待取得真实 Ultra 试用号抓包后再评估是否扩展。
- **前端校验**：本次工作环境未安装 `web/node_modules`，`web/src/components/` 的改动待本地或 CI 运行 `vue-tsc` / `eslint` 校验。
