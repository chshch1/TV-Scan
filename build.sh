#!/usr/bin/env bash
# 一键构建：还原图标 → 生成 .syso 资源（exe 图标 + 高 DPI manifest）→ 编译 扫描工具.exe
set -euo pipefail
cd "$(dirname "$0")"

mkdir -p icons
if [ ! -f icons/app.ico ]; then
  base64 -d icons/app.ico.b64 > icons/app.ico
  echo "已还原 icons/app.ico"
fi

if ! command -v rsrc >/dev/null 2>&1; then
  echo "安装 rsrc..."
  go install github.com/akavel/rsrc@latest
fi
RSRC="$(command -v rsrc || true)"
if [ -z "$RSRC" ]; then
  RSRC="$(go env GOPATH)/bin/rsrc"
fi
"$RSRC" -manifest app.manifest -ico icons/app.ico -o rsrc_windows_amd64.syso

GOOS=windows GOARCH=amd64 CGO_ENABLED=0 \
  go build -trimpath -ldflags="-H windowsgui -s -w" -o 扫描工具.exe .
ls -l 扫描工具.exe
