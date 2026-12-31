#!/usr/bin/env bash
# Exercise the actual runtime entrypoint against isolated local files.
set -euo pipefail
root=$(CDPATH= cd -- "$(dirname -- "$0")/.." && pwd)
entry="$root/docker-entrypoint.sh"
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT
cd "$tmp"
export AISTUDIO_CONFIG_FILE=-relative.yaml PORT=9876

# First start creates private bytes; restarts preserve both file and port override.
out=$(env -u AISTUDIO_PORT "$entry" sh -c 'echo "$AISTUDIO_PORT"')
[[ "${out##*$'\n'}" == 9876 ]]
cmp -- "$AISTUDIO_CONFIG_FILE" "$root/defaults/config.yaml"
[[ $(stat -c %a -- "$AISTUDIO_CONFIG_FILE") == 600 ]]
echo 'user config' >"$AISTUDIO_CONFIG_FILE"
out=$(AISTUDIO_PORT=8765 "$entry" sh -c 'echo "$AISTUDIO_PORT"')
[[ "${out##*$'\n'}" == 8765 && $(<"$AISTUDIO_CONFIG_FILE") == 'user config' ]]

# A broken image must not start the service without its initial configuration.
cp "$entry" "$tmp/entry-without-defaults"
if AISTUDIO_CONFIG_FILE="$tmp/missing.yaml" "$tmp/entry-without-defaults" touch started; then exit 1; fi
[[ ! -e started && ! -e missing.yaml ]]

# Alternate control tools fault-inject only the operations performed on test files.
mkdir "$tmp/bin"
export PATH="$tmp/bin:$PATH" AISTUDIO_CONFIG_FILE="$tmp/data/config.yaml"
assert_failed_init() {
    if "$entry" true; then echo 'entrypoint ignored a failure' >&2; return 1; fi
    [[ ! -e "$AISTUDIO_CONFIG_FILE" ]]
    if compgen -G "$AISTUDIO_CONFIG_FILE.tmp.*" >/dev/null; then
        echo 'entrypoint left temporary files' >&2; return 1
    fi
}
cat >"$tmp/bin/cat" <<'SH'
#!/bin/sh
printf 'truncated fixture'
exit 1
SH
chmod +x "$tmp/bin/cat"
assert_failed_init
rm "$tmp/bin/cat"

# A real publication failure must not leave partial YAML.
printf '#!/bin/sh\nexit 1\n' >"$tmp/bin/mv"
chmod +x "$tmp/bin/mv"
assert_failed_init

# A different initializer can publish right before mv. Exercise the version
# of no-clobber that returns a nonzero status when the destination exists.
printf '#!/bin/sh\nprintf "first initializer" >"$AISTUDIO_CONFIG_FILE"\nexit 1\n' >"$tmp/bin/mv"
"$entry" true
[[ $(<"$AISTUDIO_CONFIG_FILE") == 'first initializer' ]]
if compgen -G "$AISTUDIO_CONFIG_FILE.tmp.*" >/dev/null; then exit 1; fi
