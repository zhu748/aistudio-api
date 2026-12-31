#!/bin/sh
set -e

CONFIG_FILE="${AISTUDIO_CONFIG_FILE:-/app/data/config.yaml}"
TEMPLATE_FILE="$(dirname -- "$0")/defaults/config.yaml"

if [ ! -f "$CONFIG_FILE" ]; then
    config_dir=$(dirname -- "$CONFIG_FILE")
    mkdir -p -- "$config_dir"
    # Install only a complete private file; concurrent initializers never overwrite.
    (
        umask 077
        tmp=$(mktemp -- "$config_dir/.config-init.XXXXXXXXXX")
        trap 'rm -f -- "$tmp"' EXIT
        cat -- "$TEMPLATE_FILE" >"$tmp"
        # GNU mv -n may return nonzero for a skipped destination.
        mv -nT -- "$tmp" "$CONFIG_FILE" || [ -f "$CONFIG_FILE" ]
        [ -f "$CONFIG_FILE" ]
        if [ ! -e "$tmp" ]; then
            echo "[entrypoint] Initialized default config.yaml at $CONFIG_FILE from $TEMPLATE_FILE"
        fi
    )
fi

# PaaS 端口注入（Render / Railway / Fly.io 等通过 PORT 下发监听端口）：
# 优先级 AISTUDIO_PORT > PORT > 默认 8080。
if [ -n "${PORT:-}" ] && [ -z "${AISTUDIO_PORT:-}" ]; then
    export AISTUDIO_PORT="$PORT"
    echo "[entrypoint] Using platform injected PORT=${PORT}"
fi

exec "$@"
