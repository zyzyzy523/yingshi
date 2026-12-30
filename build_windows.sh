#!/usr/bin/env bash
# Build the Windows x64 installer. Video playback uses Media Foundation for
# decoding and D3D11 (ANGLE) for rendering through the system Edge window;
# FFmpeg is intentionally not bundled.
set -euo pipefail
cd "$(dirname "$0")"

ROOT="$PWD"
# shellcheck source=installer/build-settings.sh
source installer/build-settings.sh
STAGE="$ROOT/build/windows/stage"
DIST="$ROOT/dist"
RUNTIME="$ROOT/build/runtime/windows-x64"
CACHE="$ROOT/build/runtime-cache"

export CGO_ENABLED=0
export GOOS=windows
export GOARCH=amd64
export GOTOOLCHAIN=local

mkdir -p "$STAGE" "$DIST"

echo "构建 Windows x64 可执行文件 (版本 $VERSION)"
"$GO" build -trimpath -ldflags "-s -w -H windowsgui $VERSION_LDFLAG" -o "$STAGE/好看视频.exe" ./cmd/yingshi

# 内置 Node.js / Python 运行时，站源脚本无需用户另装环境。
if [ ! -f "$RUNTIME/node/node.exe" ] || [ ! -f "$RUNTIME/python/python.exe" ]; then
	mkdir -p "$RUNTIME/node" "$RUNTIME/python" "$ROOT/build/runtime/tmp-node"
	rm -rf "$ROOT/build/runtime/tmp-node"/*
	unzip -oq "$CACHE/node-win-x64.zip" -d "$ROOT/build/runtime/tmp-node"
	cp -R "$ROOT/build/runtime/tmp-node"/node-*/. "$RUNTIME/node/"
	rm -rf "$RUNTIME/node/node_modules" "$RUNTIME/node/npm.cmd" "$RUNTIME/node/npx.cmd" "$RUNTIME/node/corepack.cmd"
	tar xzf "$CACHE/python-win-x64.tar.gz" -C "$RUNTIME/python" --strip-components=1
fi
# 内置 libVLC（Windows 优先播放引擎）。
if [ ! -f "$RUNTIME/vlc/libvlc.dll" ]; then
	mkdir -p "$RUNTIME/vlc" "$ROOT/build/runtime/tmp-vlc"
	rm -rf "$ROOT/build/runtime/tmp-vlc"/*
	unzip -oq "$CACHE/vlc-win64.zip" -d "$ROOT/build/runtime/tmp-vlc"
	cp -R "$ROOT/build/runtime/tmp-vlc"/vlc-*/. "$RUNTIME/vlc/"
	rm -rf "$ROOT/build/runtime/tmp-vlc"
fi

echo "复制运行资源"
rm -rf "$STAGE/web" "$STAGE/runtime"
cp -R web "$STAGE/web"
cp js_host.mjs "$STAGE/js_host.mjs"
mkdir -p "$STAGE/js_runtime/vendor"
cp js_runtime/*.mjs "$STAGE/js_runtime/"
cp js_runtime/vendor/catpaw.cjs "$STAGE/js_runtime/vendor/"
cp web/assets/app-icon.ico "$STAGE/app-icon.ico"
mkdir -p "$STAGE/runtime"
cp -R "$RUNTIME/node" "$STAGE/runtime/node"
cp -R "$RUNTIME/python" "$STAGE/runtime/python"
cp -R "$RUNTIME/vlc" "$STAGE/runtime/vlc"
SITE_PACKAGES="$STAGE/runtime/python/Lib/site-packages"
mkdir -p "$SITE_PACKAGES"
cp -R "$ROOT/build/runtime/packages-windows-x64/." "$SITE_PACKAGES/"
cp -R installer/python/base "$SITE_PACKAGES/"

echo "生成安装包"
{
	printf '\xef\xbb\xbf'
	cat installer/windows/yingshi.nsi
} > "$ROOT/build/windows/generated.nsi"
OUTPUT="$DIST/$ARTIFACT_NAME-$VERSION-Windows-x64-Setup.exe"
makensis -V2 \
	-DSTAGE="$STAGE" \
	-DOUTFILE="$OUTPUT" \
	-DVERSION="$VERSION" \
	-DICON="$ROOT/web/assets/app-icon.ico" \
	"$ROOT/build/windows/generated.nsi"
(
	cd "$DIST"
	shasum -a 256 "${OUTPUT##*/}" | tee "${OUTPUT##*/}.sha256"
)
echo "完成：$OUTPUT"
