#!/usr/bin/env bash
set -euo pipefail
cd "$(dirname "$0")"
GO="${GO:-./.tools/go/bin/go}"
"$GO" run ./cmd/yingshi desktop
