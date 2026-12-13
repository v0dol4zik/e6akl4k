#!/usr/bin/env bash
# Shared by the Docker build stage and the release-toolchain test.
set -euo pipefail

ldflags='-s -w'
if [[ -n ${BUILD_COMMIT:-} || -n ${BUILD_DATE:-} ]]; then
  if [[ ! ${BUILD_COMMIT:-} =~ ^[0-9a-f]{7,64}(-dirty)?$ || ! ${BUILD_DATE:-} =~ ^[0-9]{4}-[0-9]{2}-[0-9]{2}$ ]]; then
    echo 'Expected BUILD_COMMIT=<git hash>[-dirty] and BUILD_DATE=YYYY-MM-DD.' >&2
    exit 1
  fi
  ldflags+=" -X main.buildCommit=$BUILD_COMMIT -X main.buildDate=$BUILD_DATE"
fi
# Omit both overrides for git archive: export-subst already filled the values.
CGO_ENABLED=0 GOOS=linux go build -trimpath -ldflags="$ldflags" -o "${1:?output path required}" ./src/bot
