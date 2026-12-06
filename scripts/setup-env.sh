#!/usr/bin/env bash
# Environment setup for aistudio-api.
# Detects host platform and checks the Go toolchain.
#
# On Termux:
#   - Ensures essential Termux packages (golang, ca-certificates, curl).
#
# On Desktop / Docker / Linux / macOS / Windows:
#   - Verifies Go >= 1.27 (go.mod requirement) and prints guidance.

set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "$0")" && pwd)"
PROJECT_ROOT="$(cd "${SCRIPT_DIR}/.." && pwd)"

log() { printf '[setup-env] %s\n' "$*" >&2; }

is_termux() {
    [[ -n "${PREFIX:-}" && "${PREFIX}" == *"/com.termux"* ]] || command -v pkg >/dev/null 2>&1
}

if is_termux; then
    log "Termux environment detected."

    # 1. Install necessary Termux host packages
    NEEDED_PKGS=()
    for p in ca-certificates curl golang; do
        if ! command -v "${p}" >/dev/null 2>&1 && ! dpkg -s "${p}" >/dev/null 2>&1; then
            NEEDED_PKGS+=("${p}")
        fi
    done

    if [[ ${#NEEDED_PKGS[@]} -gt 0 ]]; then
        log "Installing missing Termux packages: ${NEEDED_PKGS[*]}"
        pkg update -y
        pkg install -y "${NEEDED_PKGS[@]}"
    fi
fi

# 2. Verify the Go toolchain (go.mod requires go 1.27)
if command -v go >/dev/null 2>&1; then
    GO_VER_RAW="$(go version | awk '{print $3}' | sed 's/^go//; s/[^0-9.].*$//')"
    IFS='.' read -r GO_MAJOR GO_MINOR _ <<< "${GO_VER_RAW}"
    GO_MAJOR="${GO_MAJOR:-0}"
    GO_MINOR="${GO_MINOR:-0}"
    if (( GO_MAJOR < 1 || (GO_MAJOR == 1 && GO_MINOR < 27) )); then
        log "检测到 Go ${GO_VER_RAW}，但 go.mod 要求 >= 1.27。"
        if is_termux; then
            log "  Termux: pkg upgrade golang（或安装 golang-1.27 侧加载）"
        else
            log "  请从 https://go.dev/dl/ 安装最新版 Go。"
        fi
    else
        log "Go toolchain ready: $(go version)"
    fi
else
    log "未检测到 Go。"
    if is_termux; then
        log "  Termux: pkg install -y golang"
    else
        log "  请从 https://go.dev/dl/ 安装 Go 1.27+。"
    fi
fi

# 3. WAA Signer status check and guidance
SIGNER_BIN="${PROJECT_ROOT}/waa-signer/bin/waa-signer"
if [ ! -f "${SIGNER_BIN}" ]; then
    log ""
    log "=================================================================="
    log "【可选推荐】构建本地高性能 WAA 签名服务 (waa-signer):"
    log "  若需使用本地原生 SpiderMonkey 152 毫秒级签名并脱离外部依赖:"
    log "    bash waa-signer/build.sh"
    if is_termux; then
        log "  (Termux 环境可通过 'pkg install -y golang zig' 一键就绪编译器)"
    else
        log "  (需要 Go 1.27+ 以及 zig 或 clang/gcc 编译器)"
    fi
    log "  [提示] 若跳过编译，可在 config.yaml 或环境变量 AISTUDIO_WAA_SERVER / AISTUDIO_PROOF_SERVER_URL 中配置远程签名节点。"
    log "=================================================================="
    log ""
else
    log "已检测到本地 WAA 签名服务产物: ${SIGNER_BIN}"
fi

log "环境就绪。启动服务: go run ./cmd/aistudio-api   （或 make build && ./bin/aistudio-api）"
