#!/usr/bin/env bash
#
# Checks that no plugin is defined in both plugins.public.yaml and
# plugins.private.yaml. Both manifests install into the same directory, so the
# image would silently contain whichever binary was built last. A plugin counts
# as defined twice when the two files share a plugin key, or share a module and
# installPath once a "-canary" suffix on the repository is ignored.
#
# Usage: check_plugin_manifests.sh
#
# Paths can be overridden with PLUGINS_PUBLIC and PLUGINS_PRIVATE.
# Requires yq v4 (https://github.com/mikefarah/yq).

set -euo pipefail

ROOT="$(cd "$(dirname "$0")/.." && pwd)"
PUBLIC="${PLUGINS_PUBLIC:-$ROOT/plugins.public.yaml}"
PRIVATE="${PLUGINS_PRIVATE:-$ROOT/plugins.private.yaml}"

[[ $# -eq 0 ]] || { echo "usage: $0" >&2; exit 2; }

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

# Read both manifests before comparing. A yq failure (for example on malformed
# YAML) stops the script here instead of being read as "no plugins".
public_keys="$(keys "$PUBLIC")"
private_keys="$(keys "$PRIVATE")"
public_binaries="$(binaries "$PUBLIC")"
private_binaries="$(binaries "$PRIVATE")"

while IFS= read -r key; do
  [[ -n "$key" ]] || continue
  fail "plugin '${key}' is defined in both plugins.public.yaml and plugins.private.yaml. Remove it from one of them."
done < <(comm -12 <(printf '%s\n' "$public_keys") <(printf '%s\n' "$private_keys"))

while IFS= read -r bin; do
  [[ -n "$bin" ]] || continue
  fail "module '${bin% *}' (installPath '${bin##* }') is installed by both plugins.public.yaml and plugins.private.yaml. Remove it from one of them."
done < <(comm -12 <(printf '%s\n' "$public_binaries") <(printf '%s\n' "$private_binaries"))

if [[ "$failed" -ne 0 ]]; then
  exit 1
fi
echo "Plugin manifests OK."
