#!/usr/bin/env bash
# Build cc-team-vue and copy its dist/ into ./web so Docker, Helm and release
# tarballs embed the SPA. Pass a dist directory to skip the build:
#   ./scripts/sync-web.sh /path/to/cc-team-vue/dist
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
WEB="$ROOT/web"
if [[ $# -gt 0 ]]; then
  SRC="$1"
else
  VUE="${CC_VUE_DIR:-$ROOT/../cc-team-vue}"
  [[ -f "$VUE/package.json" ]] || { echo "cc-team-vue not found at $VUE (set CC_VUE_DIR or pass dist dir)" >&2; exit 1; }
  ( cd "$VUE" && { [[ -d node_modules ]] || pnpm install --frozen-lockfile; } && pnpm build )
  SRC="$VUE/dist"
fi
[[ -f "$SRC/index.html" ]] || { echo "no index.html in $SRC" >&2; exit 1; }
rm -rf "$WEB"
mkdir -p "$WEB"
cp -R "$SRC/." "$WEB/"
echo "==> synced $(find "$WEB" -type f | wc -l | tr -d ' ') files into web/"
