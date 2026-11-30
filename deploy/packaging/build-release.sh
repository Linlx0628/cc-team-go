#!/usr/bin/env bash
# Build static Linux binaries and a versioned tarball with systemd unit.
#
#   ./deploy/packaging/build-release.sh [version]
#
# Output: dist/cc-team-<version>-linux-<arch>.tar.gz (+ .sha256)
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
VERSION="${1:-$(git -C "$ROOT" describe --tags --always --dirty 2>/dev/null || echo 0.1.0-dev)}"
COMMIT="$(git -C "$ROOT" rev-parse --short HEAD 2>/dev/null || echo unknown)"
BUILD_DATE="$(date -u +%Y-%m-%dT%H:%M:%SZ)"
ARCH="${ARCH:-amd64}"
OUT="$ROOT/dist"
LDFLAGS="-s -w -X 'cc-team-go/internal/version.Version=${VERSION}' -X 'cc-team-go/internal/version.Commit=${COMMIT}' -X 'cc-team-go/internal/version.BuildDate=${BUILD_DATE}'"

mkdir -p "$OUT"
STAGE="$(mktemp -d)"
trap 'rm -rf "$STAGE"' EXIT

for cmd in cc-team gateway admin worker review-worker; do
  echo "==> building $cmd (linux/$ARCH)"
  (cd "$ROOT" && CGO_ENABLED=0 GOOS=linux GOARCH="$ARCH" \
    go build -trimpath -ldflags "$LDFLAGS" -o "$STAGE/$cmd" "./cmd/$cmd")
done

cp "$ROOT/deploy/packaging/cc-team.service" "$STAGE/cc-team.service"
cp "$ROOT/config.example.yaml" "$STAGE/config.example.yaml"
if [[ -d "$ROOT/web" ]]; then
  cp -R "$ROOT/web" "$STAGE/web"
else
  echo "==> WARNING: web/ missing; run scripts/sync-web.sh before packaging to embed the SPA" >&2
fi
cp "$ROOT/deploy/packaging/install.sh" "$STAGE/install.sh"
chmod +x "$STAGE/install.sh"

NAME="cc-team-${VERSION}-linux-${ARCH}"
tar -C "$STAGE" -czf "$OUT/$NAME.tar.gz" .
(cd "$OUT" && sha256sum "$NAME.tar.gz" > "$NAME.tar.gz.sha256")
echo "==> wrote $OUT/$NAME.tar.gz"
