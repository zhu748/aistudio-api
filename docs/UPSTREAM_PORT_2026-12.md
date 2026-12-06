# 上游特性对齐与移植记录 (2026-12)

本文记录一次针对上游仓库 `DeconstructedCube/aistudio-api` 的差异审计结果，以及本轮实际移植进本仓库的能力。审计结论以代码为事实标准（AGENT.md §1）：所有"上游有 / 本仓库无"的判断均以两仓库当前 HEAD 的源码交叉验证。

- 本仓库：`zhu748/aistudio-api`（`main`，功能上是上游的超集）
- 上游：`DeconstructedCube/aistudio-api`（`master`）

---

## 1. 结论摘要

| 能力 | 上游 | 本仓库（移植前） | 处理 |
|---|---|---|---|
| 思考强度（thinkingLevel） | 基础版：`_parse_thinking_level` 仅做 MINIMAL/off 校验 | **更完整**：6 档 `ThinkingLevel` + 目录感知 `snap_thinking_level_to_supported` + Gemini 4 预算校验 + 前端"思考强度等级"下拉 | 无需移植（本仓库更强） |
| TTS 语音合成（speechConfig） | 有完整链路 | 无（目录已列出 TTS 模型，但无 wire 通路） | **本轮移植** |
| 视频生成参数（videoConfig） | 有 | 仅有 `videoMetadata` 输出解析 | **本轮移植** |
| 音频片段合并（PCM→WAV） | 有 | 无 | **本轮移植** |
| Windows 系统代理 / ALL_PROXY | 有（winreg） | 仅环境变量 + 端口探测 | **本轮移植** |
| 配额家族（ListQuotaModels） | 有 | 无 | **本轮移植** |
| 头部大小写折叠（headers.py） | 有 `merge_header_case_insensitive` | 已有更完整的白名单折叠 + 规范名回写（`transport.py`） | 无需移植 |
| countTokens / 图片输出 / 媒体分辨率 / 抗截断 / 请求历史 / WAA 健康检查 | 部分或较弱 | 已具备或更强 | 无需移植 |
| Decisions API（`/v1beta/decisions`） | 有 | 无 | 暂不移植（见 §4） |
| 一键安装脚本（install.sh/bat/ps1、start.sh/bat） | 有 | 无 | 不移植（本仓库用 `scripts/setup-env.sh` + `uv`） |

---

## 2. TTS 语音合成

上游 generation_config 槽位 14 是**多态输出模态槽**：图片生成用图片枚举编码，语音合成恒为 `[3]`，视频生成 `[4]`（纯视频）或 `[4, 1]`（视频 + 文本）。移植后本仓库同时支持三种语义。

### 2.1 wire 槽位（`wire_spec.GenerationConfigIndex`）

| 槽位 | 常量 | 语义 |
|---|---|---|
| 14 | `RESPONSE_MODALITIES`（与 `IMAGE_OUTPUT_MODE` 同槽） | 输出模态多态槽 |
| 15 | `SPEECH_CONFIG` | 语音配置 |
| 24 | `VIDEO_CONFIG` | 视频生成参数 |

`AistudioGenerationConfig` 对应新增 `response_modalities` / `speech_config` / `video_config` 属性，`wire_codec.build_request` 通过 `generation_config_overrides` 的 `setattr` 通路自动落到对应槽位，无需改动编码主流程。

### 2.2 请求面（`api/schemas.py`）

`GeminiGenerationConfig` 新增 `speechConfig` 与 `videoConfig`，类型分别为 `GeminiSpeechConfig`、`GeminiVideoConfig`，与 Gemini 官方 REST 形态一致：

- `speechConfig.voiceConfig.prebuiltVoiceConfig.voiceName`
- `speechConfig.languageCode`
- `speechConfig.multiSpeakerVoiceConfig.speakerVoiceConfigs[]` + `mode`（`VERBATIM`=1 / `CONVERSATIONAL`=2）
- `videoConfig.aspectRatio` / `duration` / `resolution`（`task` 目前无对应槽位，按 drop 策略忽略）

### 2.3 归一化（`application/chat_service.py`）

- `_normalize_gemini_modalities`：`AUDIO` → `[3]`，`VIDEO` → `[4]`/`[4, 1]`；图片仍返回 `AistudioImageOutputMode` 枚举（保持既有行为）。
- `encode_speech_config_to_wire`：`[voice, languageCode, multiSpeaker]`；未指定音色时回落上游默认 `Zephyr`（空音色会被上游 400）。
- `_normalize_gemini_video_config`：`{"video_config": [aspectRatio, duration, resolution]}`。
- `_apply_speech_output_overrides`：TTS 模型（模型名含 `tts`）未声明模态时按纯语音生成，并补默认音色；**纯语音生成时强制 `thinking_config=None`、`max_tokens=None`**——上游对语音请求携带这两个参数直接 400，而 profile 的浏览器默认档会自动注入它们。

### 2.4 响应面（`infrastructure/gateway/wire_parser.py`）

上游把整段语音切成多个裸 PCM 片段下发（`audio/L16; rate=24000`，16 bit 单声道小端），非流式聚合必须拼回一段并补 WAV 头：

- `pcm_to_wav(pcm_data, sample_rate=24000, channels=1, bit_depth=16)`
- `_is_pcm_audio(mime)`：仅裸 PCM 参与合并；`audio/wav` 等容器**原样透传**（多个 WAV 拼接不是合法容器，二次套头会直接损坏音频）
- `merge_audio_images` / `_merge_audio_response_parts`：合并**连续**的 PCM 片段，保留首个片段的位置与思维签名，并同步改写 `inline_data`

聚合入口 `parse_response` 同时合并三处，缺一不可：

- `ordered_parts`（Gemini 响应的主下发通道，`streaming` 与 `api_service_gemini` 都按它下发）
- `candidate.images`
- `candidate.reasoning_images`

流式路径不做合并（与上游一致）：客户端按 chunk 收到原始音频片段，自行按序拼接。

### 2.5 抗截断

`anti_truncation` 遇到 `response_modalities` 时标记 `skip_reason="media-output"` 并跳过续写——续写会产出第二段音频/视频，无法与原响应拼接。

---

## 3. 代理与配额家族

### 3.1 代理发现顺序（`config.discover_proxy_url`）

`AISTUDIO_PROXY` → `HTTPS_PROXY`/`https_proxy` → `HTTP_PROXY`/`http_proxy` → `ALL_PROXY`/`all_proxy` → `network.proxy_url` → **Windows 系统代理（winreg）** → 本地端口探测（7890/7897/10808/10809/2080）。

Windows 分支仅在 `sys.platform == "win32"` 下读取 `HKCU\Software\Microsoft\Windows\CurrentVersion\Internet Settings`，支持 `http=...;https=...;socks=...` 列表形式与 `socks5://` 前缀；Termux 宿主上该分支恒不生效。

### 3.2 配额家族

同一配额家族的模型共用当日额度。`ModelDiscoveryService` 现在会在目录刷新后顺带拉取 `ListQuotaModels`（`alkalimakersuite-pa.clients6.google.com`，`MakerSuiteService/ListQuotaModels`），解析出 `模型 → 家族` 映射：

- `get_quota_family_siblings(model_id)`：同族兄弟（含自身，已去 `models/` 前缀并小写化）
- 拉取失败只记录日志，**不影响目录刷新**；按 `_cache_ttl` 节流

`AccountStats` 据此把冷却从单模型扩展到整族：任一模型 429 后同族兄弟一起判为不可用，剩余时间取兄弟最大值。映射缺失时行为与移植前完全一致（退化为单模型冷却）。

---

## 4. 有意未移植

- **Decisions API**（`POST /v1beta/decisions`，`gemini-decision-1`）：整条链路需新增路由、请求/响应模型、wire 编码与解析约 250 行，服务于一个专用决策模型，当前无客户端需求，暂不移植。
- **一键安装脚本**：本仓库以 `scripts/setup-env.sh` + `uv sync` 为唯一安装路径，另加脚本会产生两套入口。
- **`headers.merge_header_case_insensitive`**：本仓库 `transport.strip_to_aistudio_fingerprint` 已按白名单折叠并回写规范名，覆盖面更大。

---

## 5. 验证

新增测试：

- `tests/unit/test_speech_and_video_generation.py`（22 项）：槽位常量、模态编码、speech wire 形态（含多说话人与默认音色）、TTS 默认参数与 thinking/max 抑制、`build_request` 端到端确认语音请求不带 thinking/maxOutputTokens 槽位、videoConfig、`pcm_to_wav` 头、音频合并与 WAV 透传
- `tests/unit/test_quota_family_cooldown.py`（4 项）：家族解析、脏数据容错、同族冷却联动、无映射时行为不变

全量 `tests/unit` 与移植前基线对比：失败集合完全一致（均为既有失败，与本轮改动无关），通过数增加 26。
