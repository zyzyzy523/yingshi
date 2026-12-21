#!/usr/bin/env bash
set -euo pipefail
cd "$(dirname "$0")/.."

target="${1:-}"
case "$target" in
    windows-x64) platform=win_amd64 ;;
    macos-arm64) platform=macosx_14_0_arm64 ;;
    macos-x64) platform=macosx_14_0_x86_64 ;;
    *) echo "用法：$0 windows-x64|macos-arm64|macos-x64" >&2; exit 1 ;;
esac

cache="$PWD/build/runtime-cache"
runtime="$PWD/build/runtime"
mkdir -p "$cache" "$runtime"
downloads=$(mktemp -d "$cache/$target.XXXXXX")
trap 'rm -rf "$downloads"' EXIT

matches_checksum() {
    printf '%s  %s\n' "$1" "$2" | shasum -a 256 -c -
}

while read -r asset_target name hash url; do
    [[ "$asset_target" == "$target" ]] || continue
    if [[ -f "$cache/$name" ]] && matches_checksum "$hash" "$cache/$name"; then
        continue
    fi
    curl --fail --silent --show-error --location --retry 3 --connect-timeout 20 --max-time 300 \
        --output "$downloads/$name" "$url"
    matches_checksum "$hash" "$downloads/$name"
    mv "$downloads/$name" "$cache/$name"
    # Any previously extracted interpreter may be from a different archive.
    case "$name" in
        node-*) rm -rf "$runtime/$target/node" ;;
        python-*) rm -rf "$runtime/$target/python" ;;
        vlc-*) rm -rf "$runtime/$target/vlc" "$runtime/$target/vlc-macos" ;;
    esac
done < installer/runtime-downloads.txt

python3 -m pip install --disable-pip-version-check --no-compile --only-binary=:all: \
    --platform "$platform" --implementation cp --python-version 3.13 \
    --target "$downloads/packages" -r installer/python/requirements.txt
rm -rf "$runtime/packages-$target"
mv "$downloads/packages" "$runtime/packages-$target"
