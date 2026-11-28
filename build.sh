#!/usr/bin/env bash
# AllIn 网关 构建脚本：编译 arm64 静态二进制并打包 KernelSU 模块 zip
set -euo pipefail

cd "$(dirname "$0")"
ROOT=$(pwd)
SRC="$ROOT/src"
MOD="$ROOT/module"
DIST="$ROOT/dist"

clean() {
    rm -rf "$DIST" "$MOD/bin/allin-gw"
    echo "已清理"
}

if [ "${1:-}" = "--clean" ]; then
    clean
fi

VERSION=$(sed -n 's/^version=//p' "$MOD/module.prop" | tr -d ' \r')
[ -z "$VERSION" ] && { echo "module.prop 缺少 version"; exit 1; }
echo "构建 $VERSION"

command -v go >/dev/null || { echo "缺少 go"; exit 1; }
command -v python3 >/dev/null || { echo "缺少 python3"; exit 1; }

# 面板与网关内嵌副本保持一致
for f in index.html app.js style.css; do
    cmp -s "$MOD/webroot/$f" "$SRC/webroot/$f" || cp -f "$MOD/webroot/$f" "$SRC/webroot/$f"
    cp -f "$MOD/webroot/$f" "$MOD/webui/$f"
done

echo "编译 linux/arm64"
mkdir -p "$MOD/bin"
( cd "$SRC" && CGO_ENABLED=0 GOOS=linux GOARCH=arm64 \
    go build -trimpath -ldflags "-s -w" -o "$MOD/bin/allin-gw" . )
chmod 755 "$MOD/bin/allin-gw" "$MOD/bin/ctl.sh"

# 校验内嵌版本标记与 module.prop 一致
MARKER=$(strings "$MOD/bin/allin-gw" | grep -o 'allin_gw_version=[0-9.]*' | head -1 | cut -d= -f2)
[ "$MARKER" = "${VERSION#v}" ] || { echo "版本标记不一致：二进制 $MARKER / module.prop $VERSION"; exit 1; }

echo "语法检查"
for f in "$MOD"/*.sh "$MOD/bin/ctl.sh" "$MOD"/META-INF/com/google/android/update-binary; do
    sh -n "$f"
done
command -v node >/dev/null && node --check "$MOD/webroot/app.js"

mkdir -p "$DIST"
OUT="$DIST/allin_gateway_${VERSION}.zip"

python3 - "$MOD" "$OUT" <<'PY'
import os, stat, sys, time, zipfile, hashlib
base, out = sys.argv[1], sys.argv[2]
items = []
for root, _, files in os.walk(base):
    for f in files:
        items.append(os.path.relpath(os.path.join(root, f), base).replace('\\', '/'))
items.sort()
with zipfile.ZipFile(out, 'w', zipfile.ZIP_DEFLATED, compresslevel=9) as z:
    for rel in items:
        p = os.path.join(base, rel)
        st = os.stat(p)
        zi = zipfile.ZipInfo(rel, time.localtime(st.st_mtime)[:6])
        zi.external_attr = (stat.S_IFREG | (0o755 if st.st_mode & stat.S_IXUSR else 0o644)) << 16
        zi.compress_type = zipfile.ZIP_DEFLATED
        with open(p, 'rb') as fh:
            z.writestr(zi, fh.read())
with zipfile.ZipFile(out) as z:
    assert z.testzip() is None
print("打包完成", len(items), "个文件")
PY

SIZE=$(stat -c %s "$OUT")
SHA=$(sha256sum "$OUT" | cut -d' ' -f1)
echo
echo "产物: $OUT"
echo "大小: $((SIZE / 1024)) KB"
echo "SHA256: $SHA"
