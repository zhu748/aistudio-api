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
    [[ "${PREFIX:-}" == *"/com.termux/"* ]]
}

if is_termux; then
    log "Termux environment detected."

    # 1. Install necessary Termux host packages
    NEEDED_PKGS=()
    for p in ca-certificates curl golang; do
        if [[ $(dpkg-query -W -f='${db:Status-Status}' "$p" 2>/dev/null) != installed ]]; then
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
# `go` can also be an unrelated executable (e.g. the board game).
if ! version=$(cd "$PROJECT_ROOT" && go version 2>/dev/null) || [[ ! $version =~ ^go[[:space:]]version[[:space:]]go([0-9]+)\.([0-9]+) ]] ||
    (( BASH_REMATCH[1] < 1 || (BASH_REMATCH[1] == 1 && BASH_REMATCH[2] < 27) )); then
    log "未检测到 Go 1.27+。请从 https://go.dev/dl/ 安装或升级 Go。"
    exit 1
fi
log "Go toolchain ready: $version"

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
