#!/usr/bin/env bash
#
# Checks the remote plugin manifests for two mistakes:
#
#   1. A plugin defined in both plugins.public.yaml and plugins.private.yaml.
#      Both manifests install into the same directory, so the image would
#      silently contain whichever binary was built last. A plugin counts as
#      defined twice when the two files share a plugin key, or share a module
#      and installPath once a "-canary" suffix on the repository is ignored.
#
#   2. A public plugin whose repository is not listed in plugins.mirrors.txt.
#      Every public plugin repository needs a private mirror
#      (smartcontractkit/<repo>-canary) so a security fix can be released
#      privately. See plugins/README.md.
#
# Usage: check_plugin_manifests.sh [--skip-mirrors]
#
# Paths can be overridden with PLUGINS_PUBLIC, PLUGINS_PRIVATE and
# PLUGINS_MIRRORS. Requires yq v4 (https://github.com/mikefarah/yq).

set -euo pipefail

ROOT="$(cd "$(dirname "$0")/.." && pwd)"
PUBLIC="${PLUGINS_PUBLIC:-$ROOT/plugins.public.yaml}"
PRIVATE="${PLUGINS_PRIVATE:-$ROOT/plugins.private.yaml}"
MIRRORS="${PLUGINS_MIRRORS:-$ROOT/plugins.mirrors.txt}"

CHECK_MIRRORS=true
case "${1:-}" in
  "") ;;
  --skip-mirrors) CHECK_MIRRORS=false ;;
  *) echo "usage: $0 [--skip-mirrors]" >&2; exit 2 ;;
esac

command -v yq >/dev/null 2>&1 || { echo "yq not found" >&2; exit 2; }
for f in "$PUBLIC" "$PRIVATE"; do
  [[ -f "$f" ]] || { echo "manifest not found: $f" >&2; exit 2; }
done

failed=0
fail() {
  echo "::error::$*"
  failed=1
}

# Plugin keys, one per line, sorted.
keys() {
  yq -r '(.plugins // {}) | keys | .[]' "$1" | sort -u
}

# "<module> <installPath>" per entry, with a -canary suffix on the repository
# removed so a plugin and its private mirror compare equal.
binaries() {
  yq -r '(.plugins // {}) | .[] | .[] | .moduleURI + " " + (.installPath // ".")' "$1" \
    | sed -E 's#^(github\.com/[^/ ]+/[^/ ]+)-canary([/ ])#\1\2#' \
    | sort -u
}

# --- 1. no plugin in both manifests -------------------------------------------
while IFS= read -r key; do
  [[ -n "$key" ]] || continue
  fail "plugin '${key}' is defined in both plugins.public.yaml and plugins.private.yaml. Remove it from one of them."
done < <(comm -12 <(keys "$PUBLIC") <(keys "$PRIVATE"))

while IFS= read -r bin; do
  [[ -n "$bin" ]] || continue
  fail "module '${bin% *}' (installPath '${bin##* }') is installed by both plugins.public.yaml and plugins.private.yaml. Remove it from one of them."
done < <(comm -12 <(binaries "$PUBLIC") <(binaries "$PRIVATE"))

# --- 2. every public plugin repository has a private mirror -------------------
if [[ "$CHECK_MIRRORS" == true ]]; then
  [[ -f "$MIRRORS" ]] || { echo "mirror list not found: $MIRRORS" >&2; exit 2; }
  while IFS= read -r repo; do
    [[ -n "$repo" ]] || continue
    fail "smartcontractkit/${repo} is used in plugins.public.yaml but is not listed in plugins.mirrors.txt. Create the private mirror smartcontractkit/${repo}-canary, then add '${repo}' to the list. See plugins/README.md."
  done < <(comm -23 \
    <(yq -r '(.plugins // {}) | .[] | .[] | .moduleURI' "$PUBLIC" \
        | awk -F/ '$1 == "github.com" && $2 == "smartcontractkit" { print $3 }' | sort -u) \
    <(grep -v -E '^[[:space:]]*(#|$)' "$MIRRORS" | sort -u))
fi

if [[ "$failed" -ne 0 ]]; then
  exit 1
fi
echo "Plugin manifests OK."
