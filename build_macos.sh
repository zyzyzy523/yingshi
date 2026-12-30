#!/usr/bin/env bash
# Build the macOS Apple Silicon application bundle and DMG installer.
set -euo pipefail
cd "$(dirname "$0")"

ROOT="$PWD"
# shellcheck source=installer/build-settings.sh
source installer/build-settings.sh
case "${1:-$(uname -m)}" in
	arm64) ARCH=arm64; GO_ARCH=arm64; MAC_BUILD="$ROOT/build/macos" ;;
	x64|x86_64) ARCH=x64; GO_ARCH=amd64; MAC_BUILD="$ROOT/build/macos-x64" ;;
	*) echo "用法：$0 [arm64|x64]" >&2; exit 1 ;;
esac
BUNDLE="$MAC_BUILD/$APP_NAME.app"
STAGE="$MAC_BUILD/dmg"
DIST="$ROOT/dist"

export CGO_ENABLED=1
export GOOS=darwin
export GOARCH="$GO_ARCH"
export GOTOOLCHAIN=local

mkdir -p "$BUNDLE/Contents/MacOS" "$BUNDLE/Contents/Resources" "$DIST"

echo "构建 macOS $ARCH 可执行文件 (版本 $VERSION)"
"$GO" build -trimpath -ldflags "-s -w $VERSION_LDFLAG" -o "$BUNDLE/Contents/MacOS/yingshi" ./cmd/yingshi

echo "复制运行资源"
rm -rf "$BUNDLE/Contents/Resources/web"
cp -R web "$BUNDLE/Contents/Resources/web"
cp js_host.mjs "$BUNDLE/Contents/Resources/js_host.mjs"
mkdir -p "$BUNDLE/Contents/Resources/js_runtime/vendor"
cp js_runtime/*.mjs "$BUNDLE/Contents/Resources/js_runtime/"
cp js_runtime/vendor/catpaw.cjs "$BUNDLE/Contents/Resources/js_runtime/vendor/"
cp web/assets/app-icon.icns "$BUNDLE/Contents/Resources/AppIcon.icns"

# 内置 Node.js 与 Python 运行时（站源脚本使用）。
RUNTIME_SOURCE="$ROOT/build/runtime/macos-$ARCH"
RUNTIME_CACHE="$ROOT/build/runtime-cache"
if [ ! -x "$RUNTIME_SOURCE/node/bin/node" ] || [ ! -x "$RUNTIME_SOURCE/python/bin/python3" ]; then
	mkdir -p "$RUNTIME_SOURCE/node" "$RUNTIME_SOURCE/python"
	tar xzf "$RUNTIME_CACHE/node-darwin-$ARCH.tar.gz" -C "$RUNTIME_SOURCE/node" --strip-components=1
	tar xzf "$RUNTIME_CACHE/python-darwin-$ARCH.tar.gz" -C "$RUNTIME_SOURCE/python" --strip-components=1
fi
rm -rf "$BUNDLE/Contents/Resources/runtime"
mkdir -p "$BUNDLE/Contents/Resources/runtime"
cp -R "$RUNTIME_SOURCE/node" "$BUNDLE/Contents/Resources/runtime/node"
cp -R "$RUNTIME_SOURCE/python" "$BUNDLE/Contents/Resources/runtime/python"
SITE_PACKAGES="$BUNDLE/Contents/Resources/runtime/python/lib/python3.13/site-packages"
test -d "${SITE_PACKAGES%/*}"
mkdir -p "$SITE_PACKAGES"
cp -R "$ROOT/build/runtime/packages-macos-$ARCH/." "$SITE_PACKAGES/"
cp -R installer/python/base "$SITE_PACKAGES/"

# 内置 macOS libVLC 运行库（嵌入播放器使用）。
# A copied cache may have lost its symlinks. Install into a fresh destination
# in that case: cp -R into a partial cache would create lib/lib and plugins/plugins.
VLC_DEST="$BUNDLE/Contents/Resources/runtime/vlc-macos"
if [ -f "$RUNTIME_SOURCE/vlc-macos/lib/libvlc.dylib" ] && [ -f "$RUNTIME_SOURCE/vlc-macos/lib/libvlccore.dylib" ]; then
 cp -R "$RUNTIME_SOURCE/vlc-macos" "$VLC_DEST"
else
 VOLUME=$(mktemp -d "$MAC_BUILD/vlc-mount.XXXXXX")
 hdiutil attach "$RUNTIME_CACHE/vlc-macos-$ARCH.dmg" -mountpoint "$VOLUME" -nobrowse -readonly >/dev/null
 trap 'hdiutil detach "$VOLUME" >/dev/null' EXIT
 mkdir -p "$VLC_DEST"
 cp -R "$VOLUME/VLC.app/Contents/MacOS/lib" "$VOLUME/VLC.app/Contents/MacOS/plugins" "$VLC_DEST/"
 hdiutil detach "$VOLUME" >/dev/null
 trap - EXIT
 rmdir "$VOLUME" 2>/dev/null || true
 chmod -R u+w "$VLC_DEST"
 find "$VLC_DEST/lib" -type f -name 'libvlc.*.dylib' -exec install_name_tool -change @rpath/libvlccore.dylib @loader_path/libvlccore.dylib {} \; 2>/dev/null
 find "$VLC_DEST/plugins" -type f -name '*.dylib' -print0 | xargs -0 -n 1 -P 6 install_name_tool -change @rpath/libvlccore.dylib @loader_path/../lib/libvlccore.dylib 2>/dev/null
 find "$VLC_DEST" -type f -name '*.dylib' -print0 | xargs -0 -n 1 -P 6 codesign --force --sign - 2>/dev/null
fi
test -f "$VLC_DEST/lib/libvlc.dylib"
test -f "$VLC_DEST/lib/libvlccore.dylib"

cat > "$BUNDLE/Contents/Info.plist" <<PLIST
<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
	<key>CFBundleName</key><string>$APP_NAME</string>
	<key>CFBundleDisplayName</key><string>$APP_NAME</string>
	<key>CFBundleExecutable</key><string>yingshi</string>
	<key>CFBundleIdentifier</key><string>com.yingshi.player</string>
	<key>CFBundleInfoDictionaryVersion</key><string>6.0</string>
	<key>CFBundlePackageType</key><string>APPL</string>
	<key>CFBundleVersion</key><string>$VERSION</string>
	<key>CFBundleShortVersionString</key><string>$VERSION</string>
	<key>CFBundleIconFile</key><string>AppIcon</string>
	<key>LSMinimumSystemVersion</key><string>14.0</string>
	<key>LSApplicationCategoryType</key><string>public.app-category.entertainment</string>
	<key>NSHighResolutionCapable</key><true/>
	<key>NSAppTransportSecurity</key>
	<dict>
		<key>NSAllowsLocalNetworking</key><true/>
		<key>NSAllowsArbitraryLoadsInWebContent</key><true/>
	</dict>
</dict>
</plist>
PLIST

echo "签名（ad-hoc）"
codesign --force --deep --sign - "$BUNDLE"
codesign --verify --deep --strict "$BUNDLE"

echo "制作 DMG"
rm -rf "$STAGE"
mkdir -p "$STAGE"
cp -R "$BUNDLE" "$STAGE/"
ln -s /Applications "$STAGE/Applications"
DMG="$DIST/$ARTIFACT_NAME-$VERSION-macos-$ARCH.dmg"
hdiutil create -volname "$APP_NAME" -srcfolder "$STAGE" -ov -format UDZO "$DMG" >/dev/null
(
 cd "$DIST"
 shasum -a 256 "${DMG##*/}" | tee "${DMG##*/}.sha256"
)

echo "完成：$DMG"
