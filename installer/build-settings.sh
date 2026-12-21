# Shared settings for the installer scripts. Source from the project root.
if [[ -z "${GO:-}" ]]; then
    if [[ -x "$PWD/.tools/go/bin/go" ]]; then
        GO="$PWD/.tools/go/bin/go"
    else
        GO=go
    fi
fi
VERSION="${YINGSHI_VERSION:-$(sed -n 's/^var Version = "\([^"]*\)"/\1/p' internal/server/app.go)}"
# NSIS uses four 16-bit numeric fields for the Windows file version.
if [[ ! "$VERSION" =~ ^(0|[1-9][0-9]{0,4})\.(0|[1-9][0-9]{0,4})\.(0|[1-9][0-9]{0,4})$ ]]; then
    echo "版本号应为三段数字，例如 1.0.8" >&2
    exit 1
fi
IFS=. read -r major minor patch <<< "$VERSION"
if (( major > 65535 || minor > 65535 || patch > 65535 )); then
    echo "版本号的每一段不得超过 65535" >&2
    exit 1
fi
VERSION_LDFLAG="-X yingshi/internal/server.Version=$VERSION"
APP_NAME="好看视频"
ARTIFACT_NAME="${YINGSHI_ARTIFACT_NAME:-$APP_NAME}"
