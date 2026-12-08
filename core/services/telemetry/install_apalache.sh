#!/usr/bin/env bash
set -euo pipefail

version="${1:-0.62.4}"
dest="${QUINT_HOME:-$HOME/.quint}/apalache-dist-${version}"
binary="${dest}/apalache/bin/apalache-mc"
if [[ -x "$binary" ]]; then
  exit 0
fi

# Quint 0.35.0 uses tar 7's stream API, which tar 8 removed. Use system tar
# with the official checksum instead of Quint's downloader.
archive="$(mktemp)"
trap 'rm -f "$archive"' EXIT
curl -fsSL "https://github.com/apalache-mc/apalache/releases/download/v${version}/apalache.tgz" -o "$archive"
if command -v sha256sum >/dev/null 2>&1; then
  echo '8ac8488422c30d552735bae11b92a2d014d8e02e8608702acc08f9a2d8a9abb2  '"$archive" | sha256sum -c -
else
  echo '8ac8488422c30d552735bae11b92a2d014d8e02e8608702acc08f9a2d8a9abb2  '"$archive" | shasum -a 256 -c -
fi
mkdir -p "$dest"
tar -xzf "$archive" -C "$dest"
