#!/usr/bin/env bash
# Install a CC Team release tarball on a systemd host.
#
#   sudo ./install.sh --config /path/to/config.yaml
#
# Copies binaries to /usr/local/bin, the unit to /etc/systemd/system, creates
# the cc-team user + /var/lib/cc-team, and enables the service.
set -euo pipefail

CONFIG=""
while [[ $# -gt 0 ]]; do
  case "$1" in
    --config) CONFIG="$2"; shift 2 ;;
    *) echo "unknown argument: $1" >&2; exit 2 ;;
  esac
done

[[ $EUID -eq 0 ]] || { echo "run as root" >&2; exit 1; }

id cc-team >/dev/null 2>&1 || useradd --system --home /var/lib/cc-team --shell /usr/sbin/nologin cc-team
install -d -o cc-team -g cc-team -m 0750 /var/lib/cc-team /var/lib/cc-team/blobs /etc/cc-team
install -d -o cc-team -g cc-team -m 0755 /usr/share/cc-team /usr/share/cc-team/web

for bin in cc-team gateway admin worker review-worker; do
  [[ -f "./$bin" ]] && install -m 0755 "./$bin" "/usr/local/bin/$bin"
done
install -m 0644 ./cc-team.service /etc/systemd/system/cc-team.service
if [[ -f ./web/index.html ]]; then
  cp -a ./web/. /usr/share/cc-team/web/
  echo "==> installed SPA assets to /usr/share/cc-team/web"
else
  echo "==> WARNING: ./web/index.html missing; admin UI will show the not-built page until you copy cc-team-vue/dist" >&2
fi

if [[ -n "$CONFIG" ]]; then
  install -m 0640 -o root -g cc-team "$CONFIG" /etc/cc-team/config.yaml
elif [[ ! -f /etc/cc-team/config.yaml ]]; then
  install -m 0640 -o root -g cc-team ./config.example.yaml /etc/cc-team/config.yaml
  echo "==> installed /etc/cc-team/config.yaml from the example; edit it before starting"
fi

systemctl daemon-reload
systemctl enable --now cc-team
systemctl --no-pager status cc-team
