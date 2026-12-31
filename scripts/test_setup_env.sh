#!/usr/bin/env bash
# Exercise setup and local output paths without installing packages or using the network.
set -euo pipefail
setup=$(CDPATH= cd -- "$(dirname -- "$0")" && pwd)/setup-env.sh
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT
export PATH="$tmp:$PATH" PREFIX=''
cd "$tmp" # toolchain selection must follow the project's go.mod, not the caller
export EXPECTED_PWD="$(cd "$(dirname "$setup")/.." && pwd)"
cat > "$tmp/go" <<'SH'
#!/bin/sh
[ "$PWD" = "$EXPECTED_PWD" ] || exit 1
printf '%s\n' "$VERSION"
exit "$RETURN"
SH
chmod +x "$tmp/go"
check_version() {
  local result=0
  VERSION=$1 RETURN=$2 bash "$setup" >setup.log 2>&1 || result=$?
  if [[ $result != "$3" ]]; then cat setup.log; exit 1; fi
  if [[ $result != 0 ]] && grep -q '环境就绪' setup.log; then exit 1; fi
}
check_version 'go version go1.27.4 linux/amd64' 0 0
check_version 'go version go1.26.9 linux/amd64' 0 1
check_version 'go version devel go1.28-ffb3e574 Thu Aug 29 20:16:26 2024 +0000 linux/amd64' 0 0
check_version 'go version devel go1.26-ffb3e574 Thu Aug 29 20:16:26 2024 +0000 linux/amd64' 0 1
check_version 'Go: Unknown option: version' 1 1
check_version 'unrelated command' 0 1

# A residual dpkg record (e.g. package removed with config files left) is not installed.
printf '#!/bin/sh\necho "$*" >>"$PKG_CALLS"\n' >"$tmp/pkg"
cat >"$tmp/dpkg-query" <<'SH2'
#!/bin/sh
[ "$2" = '-f=${db:Status-Status}' ] || exit 1
if [ "$3" = ca-certificates ]; then printf 'config-files'; else printf 'installed'; fi
SH2
chmod +x "$tmp/dpkg-query" "$tmp/pkg"
export PREFIX=/data/data/com.termux/files/usr VERSION='go version go1.27.4 linux/arm64' RETURN=0 PKG_CALLS="$tmp/packages"
bash "$setup" >"$tmp/setup.log" 2>&1
[[ $(<"$PKG_CALLS") == $'update -y\ninstall -y ca-certificates' ]]

# A relative invocation must not search the caller's CDPATH or capture cd output.
(cd "$EXPECTED_PWD" && CDPATH=. PREFIX='' bash scripts/setup-env.sh) >"$tmp/setup.log" 2>&1

# With an output directory containing spaces, clean must remove only that directory.
mkdir neighbor output 'neighbor output'
touch neighbor/keep output/keep 'neighbor output/built'
make -f "$EXPECTED_PWD/Makefile" BIN_DIR='neighbor output' clean
[[ -f neighbor/keep && -f output/keep && ! -e 'neighbor output' ]]
