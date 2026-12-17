#!/bin/bash
# 给 /Applications/CertFlow.app 做 ad-hoc 签名

set -euo pipefail

APP="/Applications/CertFlow.app"

if [[ ! -d "$APP" ]]; then
  echo "错误：未找到 $APP" >&2
  exit 1
fi

# App 运行中不能安全重签，先正常退出
if /usr/bin/pgrep -x "CertFlow" >/dev/null 2>&1; then
  /usr/bin/osascript -e 'tell application "CertFlow" to quit' >/dev/null 2>&1 || true
  for _ in $(seq 1 40); do
    /usr/bin/pgrep -x "CertFlow" >/dev/null 2>&1 || break
    /bin/sleep 0.25
  done
  if /usr/bin/pgrep -x "CertFlow" >/dev/null 2>&1; then
    echo "错误：CertFlow 仍在运行，请先退出后再运行本脚本。" >&2
    exit 1
  fi
fi

/usr/bin/xattr -cr "$APP" 2>/dev/null || true

if ! /usr/bin/codesign --force --sign - "$APP"; then
  echo "错误：签名失败。" >&2
  exit 1
fi

if ! /usr/bin/codesign --verify --strict "$APP"; then
  echo "错误：签名校验失败。" >&2
  exit 1
fi
