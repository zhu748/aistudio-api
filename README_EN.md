# aistudio-api

<p align="center">
  <a href="https://github.com/DeconstructedCube/aistudio-api"><img src="https://img.shields.io/badge/API-Gemini%20v1beta-4285F4?style=flat-square&logo=google" alt="Gemini API"></a>
  <a href="https://hub.docker.com/r/bedrockblock/aistudio-api"><img src="https://img.shields.io/badge/Docker-bedrockblock%2Faistudio--api-2496ED?style=flat-square&logo=docker" alt="Docker Hub"></a>
  <a href="https://deepwiki.com/DeconstructedCube/aistudio-api"><img src="https://img.shields.io/badge/DeepWiki-Docs-5B68E4?style=flat-square" alt="DeepWiki"></a>
  <a href="https://fastapi.tiangolo.com/"><img src="https://img.shields.io/badge/Framework-FastAPI-009688?style=flat-square&logo=fastapi" alt="FastAPI"></a>
  <a href="https://vuejs.org/"><img src="https://img.shields.io/badge/Frontend-Vue%203%20%2B%20Vite-4FC08D?style=flat-square&logo=vuedotjs" alt="Vue 3"></a>
  <a href="https://docs.astral.sh/uv/"><img src="https://img.shields.io/badge/Python-3.11%2B%20%7C%20uv-261230?style=flat-square&logo=python" alt="Python uv"></a>
  <a href="./LICENSE"><img src="https://img.shields.io/badge/License-MIT-green?style=flat-square" alt="License"></a>
</p>

<p align="center">
  Google AI Studio reverse proxy gateway that exposes native Google Gemini API interfaces.
</p>

<p align="center">
  <a href="./README.md">中文文档</a>
</p>

---

## Table of Contents

- [Features](#features)
- [Architecture & Documentation](#architecture--documentation)
- [Quick Start](#quick-start)
  - [Android (Termux)](#android-termux)
  - [Windows](#windows)
  - [Linux / macOS](#linux--macos)
  - [Docker Deployment](#docker-deployment)
- [Obtaining & Importing Account Credentials (Cookies)](#obtaining--importing-account-credentials-cookies)
- [Third-Party Client Setup Guide (NextChat / Cherry Studio)](#third-party-client-setup-guide-nextchat--cherry-studio--one-api)
- [Configuration & Environment Variables](#configuration--environment-variables)
- [API Usage Examples](#api-usage-examples)
  - [cURL](#curl)
  - [Python SDK (google-genai)](#python-sdk-google-genai)
  - [Function Calling](#function-calling)
  - [Multi-turn tool calls](#multi-turn-tool-calls)
- [Web Management Console](#web-management-console)
- [Development & Testing](#development--testing)
- [Credits & Acknowledgments](#credits--acknowledgments)
- [License](#license)

---

## Features

| Feature | Description |
|---|---|
| **Gemini API Compatibility** | Supports `/v1beta/...` endpoints including Thinking, multimodal inputs, function calling, and image generation |
| **OpenAI / Claude Protocol Compatibility** | Additionally exposes `/v1/chat/completions` (OpenAI Chat Completions) and `/v1/messages` (Anthropic Claude Messages) endpoints: streaming & non-streaming, tool calling, multimodal images, reasoning chains (`reasoning_content` / thinking blocks), and automatic model-name mapping (`gpt-*` / `claude-*` → configured Gemini models), fully reusing account rotation and anti-truncation transport |
| **Dynamic Model Discovery** | Automatically synchronizes and discovers available models from upstream Google AI Studio |
| **Multi-Account Rotation** | Manages multiple accounts with automatic failover, tracks 429 rate limits per model independently, and resets quotas at midnight Pacific Time |
| **Runtime State Persistence** | Model usage statistics (`stats.json`) and account 429 cooldown & quota status (`rotator_state.json`) are automatically persisted to disk across restarts |
| **Downstream Parameter Fault Tolerance** | `drop_unsupported_params` automatically drops unsupported safety categories (e.g. `HARM_CATEGORY_CIVIC_INTEGRITY`) and tools to prevent 400 errors |
| **Multi-Account Probing** | Extracts and verifies sub-accounts (`u/0`, `u/1`...) automatically when importing a multi-session Cookie |
| **Built-in Tools** | Supports official tools such as Google Search, Google Maps, and Code Execution sandbox |
| **Local-Only Signing & Feature Alignment** | Browserless architecture with the embedded Go signer (SpiderMonkey 152) as the single signing engine, matched User-Agent/header binding |
| **Web Management Console** | Built-in web dashboard for account management (supporting text and JSON bundle file imports), live request metrics, and runtime `config.yaml` hot reloading |
> [!NOTE]
> **Memory Footprint**: Operating completely browserless, resident memory is only ~35 - 50 MB with sub-second cold start, running smoothly even on lightweight mobile Termux environments or entry-level servers.
## Architecture & Documentation

```
┌────────────────────────────────────────────────────────┐
│               Client (cURL / Python SDK)               │
└───────────────────────────┬────────────────────────────┘
                            │ /v1beta/models/...
┌───────────────────────────▼────────────────────────────┐
│              FastAPI HTTP Gateway (Port 8080)          │
├───────────────────────────┬────────────────────────────┤
│    Account Rotator        │    Chat & Wire Codec       │
│  (Sticky & 429 Isolation) │   (Protobuf-JSON / WAA)    │
└───────────────────────────┼────────────────────────────┘
                            │ Proof Mint & HTTP/2 Stream
┌───────────────────────────▼────────────────────────────┐
│       Browserless WAA Engine (waa-signer, local only)        │
│       Async Connection Pooling (HTTPStreamTransport)   │
└───────────────────────────┬────────────────────────────┘
                            │ HTTPS / RPC
┌───────────────────────────▼────────────────────────────┐
│         Google AI Studio (alkalimakersuite-pa)         │
└────────────────────────────────────────────────────────┘
```

Technical reference documentation:

- [System Architecture Specification (ARCHITECTURE.md)](./docs/ARCHITECTURE.md): Layered architecture, request lifecycle, wire codec, and concurrency model.
- [Wire Protocol Reverse Engineering Specification (WIRE_SPECIFICATION.md)](./docs/WIRE_SPECIFICATION.md): Protobuf-JSON array mappings, field indices, multimodal Part structures, and Schema encoding.
- [BotGuard Verification Chain (BOTGUARD_VERIFICATION_CHAIN.md)](./docs/BOTGUARD_VERIFICATION_CHAIN.md): WAA challenge handshake, content hashing, snapshot signing, and upstream validation.
- [WAA VM Architecture & Signing Specification (WAA_VM_ARCHITECTURE.md)](./docs/WAA_VM_ARCHITECTURE.md): Polymorphic instruction set, 5-stage ARX stream key derivation, DOM probes, and `!proof` TLV schema.
- [Agent & Engineering Conventions (AGENT.md)](./AGENT.md): Strict type specifications, testing standards, and development guidelines.

---

## Quick Start

> [!NOTE]
> **Out-of-the-Box Operation**: Docker/Render images ship with the compiled local WAA proof signing engine built in—start the server directly. When running from source, compile the local signer first via the platform-specific advanced guide below.
### Android (Termux)

> [!TIP]
> **Download Notice**: Always install Termux from [F-Droid](https://f-droid.org/packages/com.termux/) or [GitHub Releases](https://github.com/termux/termux-app/releases). **Do NOT install from the Google Play Store** (the Play Store build is obsolete and will produce repository update errors).

Open Termux and run the following commands step by step:

```bash
# Step 1: Update Termux environment and install git
pkg update -y && pkg install -y git

# Step 2: Clone repository and enter directory
git clone https://github.com/DeconstructedCube/aistudio-api.git
cd aistudio-api

# Step 3: Initialize Python environment & sync dependencies
bash scripts/setup-env.sh
uv sync

# Step 4: Start server (out-of-the-box)
uv run python main.py server --port 8080
```

<details>
<summary><b>[Optional Advanced] Build local native signer service (waa-signer)</b></summary>

To operate completely offline with 10-30 ms local proof minting:
```bash
pkg install -y golang zig
bash waa-signer/build.sh
```
Restart the service upon build completion; it will automatically detect and switch to the local native engine.
</details>

Once started:
1. Open your phone's browser and go to **`http://localhost:8080`** to access the Web Console;
2. Follow the [Cookie Import Guide](#obtaining--importing-account-credentials-cookies) below to import your credentials;
3. **Background Persistence Tip**: Pull down Android's notification bar, tap `Acquire Wakelock` on Termux's notification, and disable battery optimization for Termux in phone system settings to prevent sleep kills.
---

### Windows

Recommended: [Git](https://git-scm.com/) installed. Python environments are automatically managed by `uv`.

Open PowerShell or Windows Terminal:

```bat
# Step 1: Install uv package manager
powershell -ExecutionPolicy ByPass -c "irm https://astral.sh/uv/install.ps1 | iex"

# Step 2: Clone repository and enter directory
git clone https://github.com/DeconstructedCube/aistudio-api.git
cd aistudio-api

# Step 3: Sync dependencies (uv downloads required Python automatically)
uv sync

# Step 4: Start server (out-of-the-box)
uv run python main.py server --port 8080
```

<details>
<summary><b>[Optional Advanced] Build local native signer service (waa-signer.exe)</b></summary>

To enable the local native proof engine:
```powershell
# Recommended compiler install (the script also guides automatic install):
winget install GoLang.Go zig.zig

# Run build script
.\waa-signer\build.bat
```
Restart the service upon completion.
</details>

Open **`http://localhost:8080`** in your browser to access the Web Console.

---

### Linux / macOS

Open a terminal and run:

```bash
# Step 1: Install uv package manager
curl -LsSf https://astral.sh/uv/install.sh | sh

# Step 2: Clone repository and enter directory
git clone https://github.com/DeconstructedCube/aistudio-api.git
cd aistudio-api

# Step 3: Sync dependencies
uv sync

# Step 4: Start server (out-of-the-box)
uv run python3 main.py server --port 8080
```

<details>
<summary><b>[Optional Advanced] Build local native signer service</b></summary>

Prerequisite: Go 1.22+ and zig (or clang / gcc):
```bash
bash waa-signer/build.sh
```
</details>

Open **`http://localhost:8080`** in your browser to access the Web Console.
---

### Docker Deployment

> [!NOTE]
> The project's `Dockerfile` uses a multi-stage build that **automatically downloads dependencies and compiles** `waa-signer` inside the image. The container starts with the native local signing daemon enabled out of the box—no manual build steps required.

```bash
docker run -d \
  --name aistudio-api \
  --restart unless-stopped \
  -p 8080:8080 \
  -v aistudio-api-data:/app/data \
  ghcr.io/deconstructedcube/aistudio-api:latest
```
Or run with Docker Compose:

```bash
docker compose up -d
```
Open **`http://localhost:8080`** in your browser to access the Web Console.

---

## Obtaining & Importing Account Credentials (Cookies)

This service does not store your Google account password. It uses standard web session credentials with automated periodic Cookie rotation.

### Step 1: Obtain Google AI Studio Cookies

1. Visit and log in to [Google AI Studio](https://aistudio.google.com/) in your browser, ensuring you can reach the chat workspace;
2. Install the free **Cookie-Editor** browser extension (available on Chrome Web Store, Edge Add-ons, or Firefox Add-ons);
3. On the `aistudio.google.com` tab, click the Cookie-Editor extension icon;
4. Click **Export** in the bottom-right and select **Export as JSON** (or Export as Header); the data is automatically copied to your clipboard.

### Step 2: Import into Web Console

1. Access the Web Console (default `http://localhost:8080`);
2. Click **Accounts** in the left sidebar;
3. Click **"+ Import Credentials"** in the top right;
4. Paste your clipboard data into the input box and click **Confirm Import**;
5. The service will automatically test connectivity and probe any multi-login sub-accounts (`u/0`, `u/1`...) to register them for load balancing.

### Option 3: Environment Variable Injection (diskless PaaS / containers)

On platforms without persistent disks (Render Free, ephemeral Railway deploys, stateless K8s pods, ...), accounts are lost on redeploy. Set `AISTUDIO_COOKIES` to inject them at startup — fully equivalent to the web import (automatic rotation, probing, and multi-login sub-account discovery included):

```yaml
# docker-compose.yml example: multiple accounts, each with its own proxy
environment:
  - AISTUDIO_COOKIES=|
      socks5://user:pass@proxy-a.example.com:1080+SID=xxx; HSID=yyy; __Secure-3PSID=zzz
      SID=aaa; HSID=bbb; __Secure-3PSID=ccc
      SID=ddd; HSID=eee+http://proxy-b.example.com:8080
```

**Per-entry format (all three equivalent, separated by `+`):**

| Format | Example | Notes |
| --- | --- | --- |
| `proxy+cookies` | `socks5://127.0.0.1:1080+SID=xxx; HSID=yyy` | Proxy first |
| `cookies` | `SID=xxx; HSID=yyy` | No proxy — uses the global `AISTUDIO_PROXY` |
| `cookies+proxy` | `SID=xxx; HSID=yyy+http://10.0.0.1:7890` | Proxy last |

- Proxies accept full `http://` / `https://` / `socks5://` URLs or shorthand `127.0.0.1:7890` (auto-prefixed with `http://`);
- Cookie payloads accept header KV, JSON arrays (Cookie-Editor export), or Netscape text;
- Requests, cookie rotation, and liveness probes for a proxy-bound account all egress through that proxy;
- Re-injecting the same account across restarts is idempotent (deterministic session-anchor IDs); removing an entry prunes its account;
- When multi-line env vars are inconvenient, use numbered variables (`AISTUDIO_COOKIES_1`, `AISTUDIO_COOKIES_2`, ...) or point `AISTUDIO_COOKIES_FILE` at a file; within a single line, entries may also be separated by a literal `\n`.

---

## Third-Party Client Setup Guide (NextChat / Cherry Studio / One API)

The service exposes three protocol entry points — pick whichever your client supports:

| Protocol | Endpoint | Suitable Clients |
|---|---|---|
| **Google Gemini (native)** | `http://localhost:8080` (use `http://localhost:8080/v1beta` if a version prefix is required) | Gemini-protocol clients; for the [google-genai Python SDK](#python-sdk-google-genai), set `api_version` to `v1beta` |
| **OpenAI compatible** | `http://localhost:8080/v1` | NextChat / Cherry Studio / one-api / LobeChat and any client with an "OpenAI" provider |
| **Anthropic Claude compatible** | `http://localhost:8080` (Claude clients need no `/v1` suffix — the SDK appends it) | Claude Code / Anthropic SDK and any Claude-protocol client |

| Setting | Value | Description |
|---|---|---|
| **Provider / Model Type** | Google Gemini / OpenAI / Claude — any of them | All three protocols share the same account pool and model catalog |
| **API Base URL** | See table above | — |
| **API Key** | Any string (e.g. `aistudio-api`) | If `api_keys` is not set in `config.yaml`, any non-empty string works; OpenAI clients authenticate via `Authorization: Bearer`, Claude clients via `x-api-key` — both honor the same key set |
| **Supported Models** | OpenAI/Claude channels may enter Gemini model names directly (e.g. `gemini-3.7-flash`); `gpt-*` / `o1*` / `claude-*` family names are mapped to the `compat` default model | `GET /v1/models` returns OpenAI or Claude format automatically (detected via the `anthropic-version` header) |

## Configuration & Environment Variables

Open `http://localhost:8080` in your browser to access the Web Console.

### Environment Variables

Source and editable installs keep `config.yaml` and `data/` in the project root; Docker still uses `/app/data`. An ordinary wheel includes the web console and clean default config, but not the native service binaries. A fresh wheel install uses `~/.aistudio-api/config.yaml` for configuration and `~/.aistudio-api/` for logs, history, and stats. Existing `config.yaml` and `data/` paths at the old installation location take precedence independently, even if the config file is empty. Nothing is moved or overwritten. For an explicit new config path, ordinary installs use an existing deployment template first, then a readable old installation config; a source checkout’s active config is never copied as a template. If an older installation only has a working-directory `defaults/config.yaml` and no active configuration, that file remains a runtime fallback; it is neither copied nor masked by a newly seeded config.

Accounts and presets are located separately: `AISTUDIO_ACCOUNTS_DIR` first, then an existing `data/accounts` in the working directory or at the old installation location. For read-only or changing working directories, or multiple instances under one user, set absolute paths for all three: `AISTUDIO_ACCOUNTS_DIR`, `AISTUDIO_DATA_DIR`, and `AISTUDIO_CONFIG_FILE`. If old state cannot be read or written, stop the service and have someone with read access copy the state you want to keep to writable storage, then point the matching overrides at those copies.

| Variable | Type | Default | Description |
|---|---|---|---|
| `AISTUDIO_PORT` | int | `8080` | HTTP service listening port |
| `AISTUDIO_WEB_PASSWORD` | string | `""` | Web Console access password (also checks `AISTUDIO_ADMIN_PASSWORD`). When only API keys are configured (no password), the console falls back to accepting any valid API key with masked key display; when neither is configured, a random admin password is auto-generated and printed to the log on startup |
| `AISTUDIO_API_KEYS` | string | `""` | API auth keys, comma/newline separated or a JSON array (e.g. `sk-aaa,sk-bbb`); singular `AISTUDIO_API_KEY` also accepted. Merged with keys from config.yaml, survives diskless redeploys |
| `AISTUDIO_ALLOW_NO_AUTH` | bool | `false` | Explicitly opt in to fully-open mode on trusted LANs. Without any credentials the service auto-generates a random console password; set this to `1` only if you deliberately want no authentication |
| `AISTUDIO_PROXY` | string | `""` | Outbound proxy URL (`http://`, `https://`, or `socks5://`) |
| `AISTUDIO_COOKIES` | string | `""` | Account cookies injected at startup; one entry per line, each entry supports `proxy+cookies` / `cookies` / `cookies+proxy` formats |
| `AISTUDIO_COOKIES_<N>` | string | `""` | Numbered injection variables (`AISTUDIO_COOKIES_1`, `AISTUDIO_COOKIES_2`, ...) for platforms that cannot pass multi-line env vars |
| `AISTUDIO_COOKIES_FILE` | string | `""` | Path to a cookie injection file (same format as `AISTUDIO_COOKIES`, or a JSON string array) |
| `AISTUDIO_DATA_DIR` | string | `data/` | Main data directory for persistent files (`/app/data` in Docker) |
| `AISTUDIO_ACCOUNTS_DIR` | string | `data/accounts` | Directory for storing account credentials |
| `AISTUDIO_STATS_FILE` | string | `data/stats.json` | Persistent storage file for model usage metrics |
| `AISTUDIO_ROTATOR_STATE_FILE` | string | `data/rotator_state.json` | Persistent storage file for account 429 cooldowns and dispatch states |
| `AISTUDIO_CONFIG_FILE` | string | `config.yaml` | Path to model rules and default tools configuration YAML |
| `AISTUDIO_PERSIST_STATS` | bool | `true` | Persist request and token usage metrics across service restarts |
| `AISTUDIO_PERSIST_ROTATOR` | bool | `true` | Persist account 429 rate limit dates & cooldowns across restarts |
| `AISTUDIO_PROOF_SERVER_URL` | string | `http://127.0.0.1:8081` | Proof server URL override; recommended to configure servers & bound feature headers in `config.yaml` (`waa.servers`) with manual switching |
| `AISTUDIO_DEFAULT_TEXT_MODEL` | string | `gemini-3.7-flash` | Default text model |
| `AISTUDIO_TIMEZONE` | string | Auto | Wire protocol timezone (`America/Los_Angeles` by default) |
| `AISTUDIO_DUMP_REQUESTS` | bool | `false` | Dump API request/response exchanges to console logs (enabled via `DEBUG=1`) |
| `AISTUDIO_DUMP_FILE` | bool | `false` | Save client request/response dumps to disk; does not control upstream snapshots |
| `AISTUDIO_DUMP_DIR` | string | `data/dumps/` | Directory for exchange dumps and upstream snapshots |
| `AISTUDIO_UPSTREAM_SNAPSHOT_KEEP` | int | `10` | Number of successful upstream model-call snapshots to retain (0–1000). Overrides `logging.upstream_snapshot_keep` in `config.yaml`; leave blank to use the YAML setting |

If you do not need new snapshots of successful upstream model calls, set `AISTUDIO_UPSTREAM_SNAPSHOT_KEEP=0` before accepting requests. Upstream errors may still be saved.

Changing settings, clearing snapshots, or switching directories does not cancel writes already in progress. To remove existing snapshots, pause traffic and let captures finish, then clear snapshots and check the inventory with `GET /api/requests/upstream-snapshots`. The inventory covers only the current directory. Switching directories does not clear the previous one, so check it separately.

### Keeping a generation after disconnect

In **Settings → Transport & keepalive → Keep generation after disconnect**, set `network.disconnect_grace_seconds` to an integer from 0 to 120. An omitted setting means 30 seconds; 0 cancels immediately. Saving affects only newly admitted generations that opt in with a reconnect key. Ordinary requests still cancel on disconnect. The window does not extend the original request deadline or change outbound keepalive or SSE heartbeats.

Use `GET /v1/request-resume?after=N` with the original key to resume. Add `&replace=1` if the gateway still sees the old connection as attached. To stop generation immediately, send `DELETE /v1/request-resume` with the original key and API credentials.

Resuming requires a client that implements the gateway's reconnect protocol and reaches the same process. An ordinary SDK retry can start and bill another generation. The control is available in a source build or an image containing the updated dashboard. Keep the same configuration file or persistent volume to retain the setting across restarts; restarting loses the generation itself.

### OpenAI / Claude Compatibility Layer (compat)

Model-name mapping for the `/v1/chat/completions` and `/v1/messages` endpoints (hot-reloaded with `config.yaml`):

```yaml
# config.yaml
compat:
  openai:
    default_model: gemini-3.7-flash # fallback for gpt-* / o1* / chatgpt-* family names
    model_mapping: {}               # custom mapping, exact + longest-prefix match, e.g. gpt-4o: gemini-3.7-flash
  claude:
    default_model: gemini-3.7-flash # fallback for claude-* family names
    model_mapping: {}               # e.g. claude-opus: gemini-4-argon (matches claude-opus-4-1)
```

- Gemini model names (including `-at` / `-at-stream` anti-truncation variants) pass through unchanged;
- The compatibility layer shares the same account pool, model catalog, API keys, and paid-model gating as the native `/v1beta` endpoints.
- OpenAI Chat Completions and Responses accept `strict: true` on function tools for SDK compatibility; the gateway passes the schema constraints it can represent to Gemini as guidance and does not guarantee that tool names or arguments match the declaration. Check the name and validate arguments before executing a tool: in `openai-python` 3.60.0, `.parse()` rejects invalid arguments on the client for tools declared with a Pydantic helper, but may only decode JSON for a handwritten strict declaration.

---

## API Usage Examples

Supported authentication methods:
- Query param: `?key=YOUR_API_KEY`
- Header: `x-goog-api-key: YOUR_API_KEY`, `x-api-key: YOUR_API_KEY`, or `Authorization: Bearer YOUR_API_KEY`

### cURL

<details>
<summary><b>1. List Models</b></summary>

```bash
curl http://localhost:8080/v1beta/models \
  -H "x-goog-api-key: your-api-key"
```
</details>

<details>
<summary><b>2. Generate Content (Non-streaming)</b></summary>

```bash
curl http://localhost:8080/v1beta/models/gemini-3.7-flash:generateContent \
  -H "x-goog-api-key: your-api-key" \
  -H "Content-Type: application/json" \
  -d '{
    "contents": [
      {
        "role": "user",
        "parts": [{"text": "Explain quantum computing in one sentence."}]
      }
    ]
  }'
```
</details>

<details>
<summary><b>3. Stream Generate Content (SSE)</b></summary>

```bash
curl http://localhost:8080/v1beta/models/gemini-3.7-flash:streamGenerateContent?alt=sse \
  -H "x-goog-api-key: your-api-key" \
  -H "Content-Type: application/json" \
  -d '{
    "contents": [
      {
        "role": "user",
        "parts": [{"text": "Explain how Python asyncio works."}]
      }
    ]
  }'
```
</details>

<details>
<summary><b>4. OpenAI-compatible format (/v1/chat/completions)</b></summary>

```bash
curl http://localhost:8080/v1/chat/completions \
  -H "Authorization: Bearer your-api-key" \
  -H "Content-Type: application/json" \
  -d '{
    "model": "gemini-3.7-flash",
    "messages": [{"role": "user", "content": "Explain quantum computing in one sentence."}],
    "stream": true
  }'
```

- Enter a Gemini model name in `model` directly; family names like `gpt-4o` are mapped to `compat.openai.default_model` in `config.yaml`;
- Streaming emits standard `chat.completion.chunk` sequences (including `data: [DONE]`); reasoning chains stream through the `reasoning_content` delta field;
- Tool calling (`tools` / `tool_choice`), `response_format` (JSON mode), `reasoning_effort`, and image inputs (data URLs or remote URLs) are supported.
- Imported Chat history preserves a deprecated assistant `function_call` as text if there are no modern `tool_calls`; otherwise only the modern calls are forwarded. A `role: "function"` result without an ID stays text when its name matches a deprecated call in the same assistant turn (including adjacent assistant messages). It is not assigned to a same-name modern call; a matching `tool_call_id` still identifies a modern result.
- Thinking-effort parameters from all major client ecosystems are accepted and normalized to the upstream thinking level (auto-snapped to the nearest level the model supports). Equivalent forms:

| Parameter shape | Ecosystem | Example |
| --- | --- | --- |
| `reasoning_effort` | OpenAI official | `"reasoning_effort": "high"` |
| `reasoning.effort` | OpenRouter / newer gateways | `"reasoning": {"effort": "high"}` |
| `thinking.type` / `thinking.budget_tokens` | Zhipu GLM | `"thinking": {"type": "enabled", "budget_tokens": 4096}` |
| `enable_thinking` | Qwen / DashScope | `"enable_thinking": true` |
| `chat_template_kwargs.thinking` | vLLM | `"chat_template_kwargs": {"thinking": true}` |

  Level words: `minimal` / `low` / `medium` / `high` / `very_high` (aliases `xhigh` / `max`); `none` / `off` / `disabled` explicitly disables thinking; `budget_tokens` maps by token budget (≤2048 low / ≤8192 medium / ≤32768 high / larger xhigh). `reasoning.effort` on `/v1/responses` is supported as well.

On `/v1/responses`, `function_call_output.output` accepts text and bounded inline image (`input_image.image_url`) or file (`input_file.file_data`, preserving `filename`) data URLs with Base64 payloads. Remote URLs and file IDs in tool results are reported as omitted, not downloaded. Within each tool result, the gateway joins the text blocks and sends them first, then sends the retained inline attachments in their original order. It does not preserve interleaving between text and attachments. To identify a specific attachment in the text, use its position (for example, “the first image”) or its filename, if it has one.
</details>

<details>
<summary><b>5. Claude-compatible format (/v1/messages)</b></summary>

```bash
curl http://localhost:8080/v1/messages \
  -H "x-api-key: your-api-key" \
  -H "anthropic-version: 2023-06-01" \
  -H "Content-Type: application/json" \
  -d '{
    "model": "claude-sonnet-4-5",
    "max_tokens": 1024,
    "messages": [{"role": "user", "content": "Explain quantum computing in one sentence."}],
    "stream": true
  }'
```

- `claude-*` family names are mapped to `compat.claude.default_model` in `config.yaml` (Gemini model names pass through directly);
- Streaming emits the full Claude event sequence (`message_start` / `content_block_delta` / `message_delta` / `message_stop`) with thinking blocks for reasoning chains;
- The top-level `system` field is supported; `role: "system"` entries in `messages` (Claude Code's mid-conversation SessionStart hook context and environment updates) are folded into the systemInstruction in conversation order — the same policy the OpenAI layer applies to mid-conversation system/developer entries — never converted to user turns.
- Tools (`tools` / `tool_choice`), `thinking.budget_tokens` (auto-converted to Gemini thinking levels), image/PDF inputs, and `stop_sequences` are supported. Claude Messages cannot return raw images, so the gateway emits a short text notice instead. Use the native Gemini endpoint for image bytes;
- A custom tool with `strict: true` is rejected because the gateway cannot guarantee its inputs match its schema. This does not apply when `tool_choice` disables tools or selects a different tool.
- The gateway has no upstream tool-search / on-demand loading concept, so callable custom tools with `defer_loading: true` (Claude Code's advanced tool use) are declared up front like any ordinary tool, and `defer_loading` and similar extra fields never ride the wire. Tools excluded by `tool_choice` are unaffected.
- A `source.type: "content"` document supplied directly in a user message preserves each text block in order if it contains only text blocks and has no extra fields at any level.
- `text/plain` documents and inline PDFs supplied directly in a user message still work without citations. The gateway rejects `citations.enabled: true` on those documents and rejects assistant text replay with `char_location` or `page_location` citations rather than silently dropping the source locations.
- `POST /v1/messages/count_tokens` provides a rough token estimate; `GET /v1/models` returns the Claude format when the `anthropic-version` header is present.
</details>

---

### Python SDK (google-genai)

The official `google-genai` Python SDK [defaults to `v1` in 3.x](https://github.com/googleapis/python-genai/releases/tag/v3.0.0). This gateway serves native Gemini requests at `/v1beta`, so leave the version off the `base_url` and explicitly set `api_version` to `v1beta` in `http_options`:

```python
from google import genai

client = genai.Client(
    api_key="your-api-key",
    http_options={
        "api_version": "v1beta",
        "base_url": "http://localhost:8080",
    },
)

# 1. Streaming response
response = client.models.generate_content_stream(
    model="gemini-3.7-flash",
    contents="What is reactive programming?",
)
for chunk in response:
    print(chunk.text, end="", flush=True)

# 2. Non-streaming response
result = client.models.generate_content(
    model="gemini-3.7-flash",
    contents="Write a quicksort implementation in Python.",
)
print(result.text)
```

For requests identified by the Python SDK's standard `google-genai-sdk/` and
`gl-python/` labels in `X-Goog-Api-Client` or `User-Agent`, a successful
native stream carries final usage and finish reason on its last real Part.
This lets `client.chats` retain the turn. At most one Part waits for the next
Part or the end of the upstream response. Other clients keep the usual native
stream framing.

---

### Function Calling

```python
from google import genai
from google.genai import types

client = genai.Client(
    api_key="your-api-key",
    http_options={
        "api_version": "v1beta",
        "base_url": "http://localhost:8080",
    },
)

# Tool declaration
weather_tool = types.Tool(
    function_declarations=[
        types.FunctionDeclaration(
            name="get_current_weather",
            description="Get real-time weather conditions for a given location",
            parameters=types.Schema(
                type="OBJECT",
                properties={
                    "location": types.Schema(
                        type="STRING",
                        description="City name, e.g. 'San Francisco' or 'Tokyo'",
                    ),
                    "unit": types.Schema(
                        type="STRING",
                        enum=["celsius", "fahrenheit"],
                        description="Temperature unit",
                    ),
                },
                required=["location"],
            ),
        )
    ]
)

response = client.models.generate_content(
    model="gemini-3.7-flash",
    contents="What is the weather in Tokyo right now?",
    config=types.GenerateContentConfig(tools=[weather_tool]),
)

if response.function_calls:
    for call in response.function_calls:
        print(f"Tool called: {call.name}")
        print(f"Arguments: {call.args}")
```

### Multi-turn tool calls

Text is enough for display, not for the next request. Append the full model reply to the existing history in its original order, then append the tool results. Keep call IDs, names, and arguments unchanged, and leave opaque fields such as signatures on the objects that returned them. When streaming, collect the completed message or output items, not just the text deltas.

- **OpenAI Chat (`/v1/chat/completions`):** Append the whole `completion.choices[0].message` to `messages`, including any reasoning fields and every `tool_calls` entry. Keep `extra_content.google.thought_signature` on the call that returned it, if present. Append one `role: "tool"` message per result, with `tool_call_id` set to that call's `id`.
- **OpenAI Responses (`/v1/responses`):** Extend the existing `input` history with `response.output` (`history.extend(response.output)`), keeping the separate `reasoning`, `message`, and `function_call` items. Then append a `function_call_output` for each call using its `call_id`, not its output item `id`. You can request `"include": ["reasoning.encrypted_content"]`; when returned, `encrypted_content` belongs to its reasoning item. It does not replace a function call's own `extra_content.google.thought_signature`. This gateway does not support `previous_response_id` in place of a full history.
  To reuse top-level instructions on the next turn, send them again as `instructions`, separately from `input`. `response.instructions` returns only the current request's nonempty string, unchanged, up to 16,384 UTF-8 bytes. Keep your original if this field is absent: longer strings are omitted from the response, not from the request. Inline system and developer messages stay in your input history.
- **Claude Messages (`/v1/messages`):** Use the whole `message.content` array as the assistant message's content. Keep the block order, each thinking block's `signature`, and the complete `tool_use` blocks. In the following user message, match each `tool_result.tool_use_id` to the original `tool_use.id`.
- **Native Gemini (`/v1beta`):** Append the selected candidate's full `content` to `contents`, keeping all Parts in order, even empty-text Parts. Leave `thought` and `thoughtSignature` on their original Parts. Then append a user turn with a matching `functionResponse` for each call, using its name and its ID if present. Do not replay just `.text` or `.function_calls`.

**Python SDK streaming with automatic function calling:** In offline tests with Python functions passed as tools, both sync and async `models.generate_content_stream` in `google-genai` 1.68.0 could send only the last parallel call and its result on the next request. If text followed the calls, the SDK could skip that request entirely. Version 3.6.1 completed the same cases and kept both calls.

If you must stay on 1.68.0, use non-streaming `models.generate_content`. If you need streaming, disable automatic function calling, collect every Part of the selected candidate in arrival order, and keep each signature on its original Part. Return the actual tool result for each call, explicitly copying the original call ID if present. Do not substitute a placeholder at the gateway for a signature the client omitted.

**Manual tool results in Python Chat ([`google-genai` 1.68.0](https://github.com/googleapis/python-genai/blob/v1.68.0/google/genai/chats.py)):** Save the `FunctionResponse` Part you send with `chat.send_message_stream`. In local sync and async tests, `chat.get_history()` showed both the tool result and the partial reply after we fully consumed a stream ending in `MAX_TOKENS`. Before sending anything else, check `chat.get_history(curated=True)`, the history used for the next request. It can omit both, so a new text turn can carry the original signed call without its result. Resend the saved Part once as the next input only if the result is absent and this history still ends with the same completed, signed call. Keep its ID, name and payload unchanged. Do not rerun the tool or replay the partial reply or the default history. If the result is present, as in the `STOP` tests, do not resend it.

If an SDK or middleware filters unknown fields, retain the original response JSON and check the JSON actually sent on the next request. Do not rely on a cache to recover signatures in a fresh session or after rewriting history. Requests with tool calls or results in their history skip anti-truncation injection.

---

## Web Management Console

The service includes a built-in static Web Console served at `http://localhost:8080`:

- **Dashboard**: Real-time view of service health, per-model request stats, success rates, and rate-limit cooldown status.
- **Accounts**: Import Cookie credentials (single text or bundle files), auto-probe multiple accounts, switch the active account, or reset rate limits.
- **Settings**: Online editor for `config.yaml` with instant hot-reloading on save.
- **Access Control**: Enable authentication by setting `AISTUDIO_WEB_PASSWORD`.

---

## Development & Testing

Frontend code is located in `web/` (Vue 3 + TypeScript + Vite + Tailwind CSS):

```bash
cd web
bun install
bun run dev          # Start local Vite dev server (localhost:3000 -> 8080)
bun run type-check   # Run TypeScript type check
bun run lint         # Run ESLint check
bun run build        # Build production assets into src/aistudio_api/static
```

Python quality checks and tests:

```bash
# Run code style & lint check
uv run ruff check .
# Run static type checking
bun x pyright

# Run test suite
uv run pytest
```

---

## Credits & Acknowledgments

During reverse engineering, attestation protocol analysis, and gateway implementation, this project referenced and built upon the following open-source projects and community works:

- **[Mag1cFall/AIStudio2API](https://github.com/Mag1cFall/AIStudio2API)**: Provided the embedded SpiderMonkey 152 runtime and Firefox 152 DOM / WebIDL host environment implementation, along with the uTLS transport stack design. The standalone `waa-signer` module is extracted and adapted from its core logic.
- **[Lianues/aistudio-pg-bridge](https://github.com/Lianues/aistudio-pg-bridge)**: Pioneered the lightweight browserless WAA proof signing service concept and established the `/v1/proof/mint` API interface specification.
- **[spinsnow](https://waa.spinsnow.fun)**: A historical remote WAA attestation relay that informed protocol observations (remote signer support has been removed; the local engine is the only signing method).
- **[Camoufox](https://github.com/daijro/camoufox)** & **[go-browserforge](https://github.com/brainplusplus/go-browserforge)**: Provided real-world browser fingerprint datasets and anti-fingerprinting generation algorithms.

---

## License

This project is licensed under the [MIT License](./LICENSE).
