#!/usr/bin/env bash
set -euo pipefail
root="$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")/.." && pwd)"
fixture=$(mktemp -d)
trap 'rm -rf -- "$fixture"' EXIT
cp "$root/docker-compose.yml" "$fixture/"
cd "$fixture"
unset SHUTDOWN_TIMEOUT COMPOSE_PROFILES
compose=(docker compose)
if ! command -v docker >/dev/null; then compose=(docker-compose); fi
check() {
  printf '%s\n' "$1" > .env
  "${compose[@]}" -p fixture -f docker-compose.yml config --format json |
    jq -e --arg app "$2" --arg grace "$3" '.services.music_bot |
      .init and .environment.SHUTDOWN_TIMEOUT == $app and .stop_grace_period == $grace' >/dev/null
}
check '' 30s 41s
check SHUTDOWN_TIMEOUT= 30s 41s
for profile in telegram-bot-api bgutil-pot yandex-relay telegram-bot-api,bgutil-pot,yandex-relay; do
  export COMPOSE_PROFILES=$profile
  check SHUTDOWN_TIMEOUT=1m15s 1m15s 1m26s
done
check SHUTDOWN_TIMEOUT=500ms 500ms 11.5s
check SHUTDOWN_TIMEOUT=+1.25s +1.25s 12.25s
check SHUTDOWN_TIMEOUT=1ns 1ns 11.000000001s
export SHUTDOWN_TIMEOUT=2m
check SHUTDOWN_TIMEOUT=15s 2m 2m11s
export SHUTDOWN_TIMEOUT=''
check SHUTDOWN_TIMEOUT=15s 30s 41s
# Some invalid inputs still form a parseable concatenation. They must reach
# the app unchanged for strict validation, never as the 30s fallback.
for value in 0 0s -1s 1m5 invalid 2562047h47m16s 999999999999999999999s; do
  if rendered=$(SHUTDOWN_TIMEOUT="$value" "${compose[@]}" -p fixture -f docker-compose.yml config --format json 2>/dev/null); then
    [[ $value != 2562047h47m16s && $value != 999999999999999999999s ]]
    jq -e --arg v "$value" '.services.music_bot.environment.SHUTDOWN_TIMEOUT == $v' <<< "$rendered" >/dev/null
  fi
done
