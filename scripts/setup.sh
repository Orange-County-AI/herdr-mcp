#!/usr/bin/env bash
# `make setup`: the pinned go and the module dependencies. A claude.ai cloud
# session runs this as it starts (.claude/settings.json).
set -euo pipefail
cd "$(dirname "$0")/.."
source scripts/toolchain.sh
go mod download

# keep go on PATH for the rest of the cloud session
if [ -n "${CLAUDE_ENV_FILE:-}" ]; then
  echo "export PATH=\"$(go env GOROOT)/bin:\$PATH\"" >>"$CLAUDE_ENV_FILE"
fi
