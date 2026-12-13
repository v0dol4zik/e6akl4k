#!/usr/bin/env bash
set -euo pipefail

(( EUID != 0 )) || { echo 'Run this fixture as a non-root user.' >&2; exit 1; }
root="$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")/.." && pwd)"
fixture="$(mktemp -d)"
trap 'find "$fixture" -name .deploy -type d -exec chmod 0700 {} \;; rm -rf -- "$fixture"' EXIT
mkdir "$fixture/bin"
export PATH="$fixture/bin:$PATH" LC_ALL=C GIT_CONFIG_GLOBAL=/dev/null GIT_CONFIG_NOSYSTEM=1
unset MUSICBOT_IMAGE SHUTDOWN_TIMEOUT
printf -v old 'sha256:%064x' 1
printf -v new 'sha256:%064x' 2
printf -v stale 'sha256:%064x' 3
export old new

# A mode-000 directory models state that only the privileged command can access.
cat > "$fixture/bin/sudo" <<'MOCK'
#!/usr/bin/env bash
set -eu
unset SHUTDOWN_TIMEOUT
state="$SIM/project/.deploy"
if [[ -d "$state" ]]; then chmod 0700 "$state"; fi
trap 'if [[ -d "$state" ]]; then chmod 000 "$state"; fi' EXIT
if [[ "$1" == mv && -e "$SIM/fail-state-commit" ]]; then exit 13; fi
"$@"
MOCK
cat > "$fixture/bin/docker" <<'MOCK'
#!/usr/bin/env bash
set -euo pipefail
image_id() { [[ "$1" != */* ]] && cat -- "$SIM/images/$1"; }
case "$1 $2" in
  'compose version') exit 0 ;;
  'image inspect') image_id "${!#}"; exit ;;
  'image tag') image_id "$3" > "$SIM/images/$4"; exit ;;
esac
if [[ "$1" == inspect ]]; then
  [[ "${!#}" == fixture-container ]]
  mapfile -t live < "$SIM/live"
  running=true health=${live[2]}
  if [[ "$health" == slow ]]; then
    health=starting
    if (( $(<"$SIM/elapsed") >= READY_AT )); then
      health=healthy
      sed -i '3s/slow/healthy/' "$SIM/live"
    fi
  fi
  if [[ "$health" == stopped ]]; then running=false; health=none; fi
  case "$3" in
    '{{.Config.Image}}') echo "${live[0]}" ;;
    '{{.Image}}') echo "${live[1]}" ;;
    '{{.State.Running}}') echo "$running" ;;
    *'{{.Image}}'*) echo "$running $health ${live[1]}" ;;
    *'{{.State.Running}}'*) echo "$running $health" ;;
    *'{{.State.Health.Status}}'*) echo "$health" ;;
    *) exit 99 ;;
  esac
  exit
fi
[[ "$1 $2 $4" == 'compose --project-directory -f' ]]
shift 5
[[ ${SHUTDOWN_TIMEOUT-unset} == "${EXPECTED_TIMEOUT-unset}" ]]
case "$1" in
  config)
    if [[ -f "$SIM/compose-environment" ]]; then
      jq -n --slurpfile env "$SIM/compose-environment" '{services:{music_bot:{environment:$env[0]}}}'
    else
      printf '%s\n' '{"services":{"music_bot":{"environment":{}}}}'
    fi
    ;;
  build)
    printf '%s\n' "$MUSICBOT_IMAGE" >> "$SIM/builds"
    count=$(wc -l < "$SIM/builds")
    printf -v id 'sha256:%064x' "$((10 + count))"
    printf '%s\n' "$id" | tee "$SIM/images/$id" > "$SIM/images/$MUSICBOT_IMAGE"
    [[ "$BUILD_FAIL" == no ]]
    ;;
  ps)
    if [[ -s "$SIM/live" ]]; then
      mapfile -t live < "$SIM/live"
      if [[ ${live[2]} != stopped || " $* " == *' --all '* ]]; then echo fixture-container; fi
    fi
    ;;
  up)
    id=$(image_id "$MUSICBOT_IMAGE")
    printf '%s\n' "$id" >> "$SIM/starts"
    mode=healthy
    case "$id" in
      "$old") mode=$RECOVERY ;;
      "$new") mode=$RELEASE ;;
    esac
    [[ "$mode" != fail-up ]] || exit 42
    printf '%s\n' "$MUSICBOT_IMAGE" "$id" "$mode" > "$SIM/live"
    ;;
  *) exit 99 ;;
esac
MOCK
cat > "$fixture/bin/sleep" <<'MOCK'
#!/usr/bin/env bash
elapsed=$(( $(<"$SIM/elapsed") + $1 ))
echo "$elapsed" > "$SIM/elapsed"
(( elapsed <= 280 ))
MOCK
cat > "$fixture/bin/sqlite3" <<'MOCK'
#!/usr/bin/env bash
set -eu
printf '%s\n' "$1" >> "$SIM/database-checked"
case "$2" in
  'PRAGMA quick_check') printf 'ok\n' ;;
  ".backup "*) path=${2#*.backup }; path=${path:1:-1}; cp -- "$1" "$path" ;;
  *) exit 99 ;;
esac
MOCK
chmod +x "$fixture/bin/"*

setup() {
  export SIM="$fixture/$1" RELEASE=healthy RECOVERY=healthy BUILD_FAIL=no
  project="$SIM/project"
  state="$project/.deploy"
  mkdir -p "$SIM/images" "$project/cache" "$project/downloads"
  echo 0 > "$SIM/elapsed"
  cp -- "$root"/deploy*.sh "$root/rollback.sh" "$root/docker-compose.yml" "$project/"
  printf 'BOT_TOKEN=123456:fixture-not-a-token\n' > "$project/.env"
  touch "$project/"{cookies,vk-cookies,yandex-cookies}.txt "$SIM/starts" "$SIM/builds"
  printf '%s\n' "$old" | tee "$SIM/images/$old" > "$SIM/images/fixture:old"
  printf '%s\n' "$new" | tee "$SIM/images/$new" > "$SIM/images/fixture:new"
  printf '%s\n' "$stale" | tee "$SIM/images/$stale" > "$SIM/images/fixture:running"
}
seed_history() {
  mkdir "$state"
  printf 'fixture:running\n' > "$state/current-image"
  printf 'fixture:old\n' > "$state/previous-image"
  chmod 000 "$state"
  # The running container's tag has moved since it was created.
  printf '%s\n' fixture:running "$old" healthy > "$SIM/live"
}
run() {
  rc=0
  bash "$project/$1.sh" "${@:2}" > "$SIM/output" 2>&1 || rc=$?
}
result=0
fail() {
  printf 'FAIL [%s]: %s\n' "${SIM##*/}" "$*" >&2
  tail -n 8 "$SIM/output" >&2
  result=1
}
expect_live() {
  local live
  live=$(tail -n 2 "$SIM/live" 2>/dev/null || true)
  [[ "$live" == "$1"$'\n'"$2" ]] || fail "expected live image $1 to be $2"
}
expect_state() {
  local data current previous
  if ! data=$(sudo cat "$state/images" 2>/dev/null); then fail 'no saved image pair'; return; fi
  current=${data%%$'\n'*}
  previous=${data#*$'\n'}
  if [[ "$data" == "$current" ]] ||
    [[ $(docker image inspect "$current") != "$1" || $(docker image inspect "$previous") != "$2" ]]; then
    fail 'saved current and previous image IDs do not match'
  fi
}

# Slow local API, then worst-case startup followed by a Docker probe.
for READY_AT in 90 274 280; do
  setup "slow-start-$READY_AT"
  seed_history
  export RELEASE=slow READY_AT SHUTDOWN_TIMEOUT=1m5s EXPECTED_TIMEOUT=1m5s
  run deploy fixture:new
  (( rc == 0 )) || fail 'slow healthy release rolled back'
  expect_live "$new" healthy
  expect_state "$new" "$old"
  [[ $(<"$SIM/starts") == "$new" ]] || fail 'unexpected rollback'
done

unset SHUTDOWN_TIMEOUT EXPECTED_TIMEOUT
for failure in unhealthy stopped starting fail-up; do
  setup "$failure"
  seed_history
  export RELEASE="$failure"
  run deploy fixture:new
  (( rc != 0 )) || fail 'failed deployment returned success'
  expect_live "$old" healthy
  if [[ "$failure" == starting ]]; then
    [[ $(<"$SIM/elapsed") == 280 ]] || fail 'wrong startup deadline'
    grep -q 'Healthcheck не стал healthy' "$SIM/output" || fail 'missing timeout diagnostic'
  else
    [[ $(<"$SIM/elapsed") == 0 ]] || fail 'unexpected wait before rollback'
  fi
  [[ $(<"$SIM/starts") == "$new"$'\n'"$old" ]] || fail 'did not restore the actual prior image'
  [[ $(sudo cat "$state/current-image" "$state/previous-image") == $'fixture:running\nfixture:old' ]] &&
    ! sudo test -e "$state/images" || fail 'failed deployment changed image state'
  [[ $(docker image inspect fixture:old) == "$old" ]] || fail 'previous image was lost'
done

setup slow-recovery
seed_history
export RELEASE=unhealthy RECOVERY=slow READY_AT=280
run deploy fixture:new
(( rc != 0 )) || fail 'failed deployment returned success'
expect_live "$old" healthy
[[ $(<"$SIM/elapsed") == 280 ]] || fail 'rollback lost the last probe'

setup failed-recovery
seed_history
export RELEASE=unhealthy RECOVERY=unhealthy
run deploy fixture:new
(( rc != 0 )) || fail 'failed recovery returned success'
[[ $(<"$SIM/starts") == "$new"$'\n'"$old" ]] || fail 'rollback was not attempted'
grep -qi 'rollback.*не удался' "$SIM/output" || fail 'failed recovery was not reported'
! sudo test -e "$state/images" || fail 'failed recovery wrote image state'

setup first-deploy
export RELEASE=unhealthy
run deploy fixture:new
(( rc != 0 )) || fail 'failed first deployment returned success'
[[ $(<"$SIM/starts") == "$new" ]] || fail 'tried to restore a nonexistent deployment'
grep -Fq 'образ неизвестен' "$SIM/output" || fail 'missing rollback image was not reported'
! sudo test -e "$state/images" || fail 'failed first deployment wrote image state'

setup legacy-manual
seed_history
printf '%s\n' fixture:new "$new" healthy > "$SIM/live"
run rollback
(( rc == 0 )) || fail 'normal user could not read legacy rollback state'
expect_live "$old" healthy

setup legacy-previous-only
seed_history
sudo rm "$state/current-image"
printf '%s\n' fixture:new "$new" healthy > "$SIM/live"
run rollback
(( rc == 0 )) || fail 'could not restore the saved previous image without a legacy current record'
expect_live "$old" healthy

setup successful-deploy
seed_history
run deploy fixture:new
(( rc == 0 )) || fail 'deployment failed'
expect_live "$new" healthy
expect_state "$new" "$old"
[[ $(<"$SIM/elapsed") == 0 ]] || fail 'healthy container was not accepted immediately'
saved=$(sudo cat "$state/images" 2>/dev/null || true)
export RECOVERY=unhealthy
run deploy fixture:old
(( rc != 0 )) || fail 'failed deployment with saved history returned success'
expect_live "$new" healthy
[[ $(sudo cat "$state/images" 2>/dev/null || true) == "$saved" ]] || fail 'failed deployment changed the saved pair'
export RECOVERY=healthy
touch "$SIM/fail-state-commit"
run deploy fixture:old
(( rc != 0 )) || fail 'deployment reported success after a failed state write'
expect_live "$new" healthy
[[ $(sudo cat "$state/images" 2>/dev/null || true) == "$saved" ]] || fail 'failed state write changed the saved pair'
rm -- "$SIM/fail-state-commit"
# Moving the original tag must not change what manual rollback restores.
printf '%s\n' "$stale" > "$SIM/images/fixture:old"
export RECOVERY=unhealthy
run rollback
(( rc != 0 )) || fail 'unhealthy manual rollback returned success'
expect_live "$new" healthy
[[ $(sudo cat "$state/images" 2>/dev/null || true) == "$saved" ]] || fail 'failed manual rollback changed the saved pair'
export RECOVERY=healthy
touch "$SIM/fail-state-commit"
run rollback
(( rc != 0 )) || fail 'manual rollback returned success after a failed state write'
expect_live "$new" healthy
[[ $(sudo cat "$state/images" 2>/dev/null || true) == "$saved" ]] || fail 'failed manual rollback state write changed the saved pair'
rm -- "$SIM/fail-state-commit"
export RECOVERY=healthy
run rollback
(( rc == 0 )) || fail 'manual rollback failed'
expect_live "$old" healthy
expect_state "$old" "$new"

setup invalid-state
mkdir "$state"
printf '%s\n' fixture:new > "$state/current-image"
printf '%s\n' '--invalid state' > "$state/previous-image"
chmod 000 "$state"
run rollback
(( rc != 0 )) && [[ ! -s "$SIM/starts" ]] || fail 'accepted invalid rollback state'
grep -q 'Некорректн' "$SIM/output" || fail 'invalid rollback state was not reported'
sudo rm "$state/previous-image"
run rollback
(( rc != 0 )) && [[ ! -s "$SIM/starts" ]] || fail 'accepted missing rollback state'
grep -Fq 'Нет сохранённого' "$SIM/output" || fail 'missing rollback state was not reported'

setup build-tags
printf '/.env\n/*cookies.txt\n/downloads/\n/cache/\n/backups/\n/.deploy/\n' > "$project/.gitignore"
printf 'base\n' > "$project/source.txt"
git -C "$project" init -q
git -C "$project" add .
git -C "$project" -c user.name=Fixture -c user.email=fixture@example.invalid commit -qm fixture
run deploy
(( rc == 0 )) || fail 'first local build failed'
first=$(tail -n 1 "$SIM/builds")
first_id=$(docker image inspect "$first")
[[ "$first" != *-dirty-* ]] || fail 'ignored files made a clean build dirty'
run deploy
(( rc == 0 )) || fail 'repeated local build failed'
second=$(tail -n 1 "$SIM/builds")
[[ "$first" != "$second" && $(docker image inspect "$first") == "$first_id" ]] ||
  fail 'a repeated build reused or overwrote the first tag'
printf 'staged\n' >> "$project/source.txt"
git -C "$project" add source.txt
run deploy
(( rc == 0 )) || fail 'staged build failed'
[[ $(tail -n 1 "$SIM/builds") == *-dirty-* ]] || fail 'staged change was tagged clean'
git -C "$project" reset -q -- source.txt
run deploy
(( rc == 0 )) && [[ $(tail -n 1 "$SIM/builds") == *-dirty-* ]] || fail 'unstaged change was tagged clean'
git -C "$project" checkout -- source.txt
printf 'untracked\n' > "$project/new-source.txt"
run deploy
(( rc == 0 )) && [[ $(tail -n 1 "$SIM/builds") == *-dirty-* ]] || fail 'untracked source was tagged clean'
last=$(tail -n 1 "$SIM/builds")
last_id=$(docker image inspect "$last")
state_before=$(sudo cat "$state/images" 2>/dev/null || true)
starts_before=$(<"$SIM/starts")
export BUILD_FAIL=yes
run deploy
(( rc != 0 )) || fail 'failed build returned success'
expect_live "$last_id" healthy
[[ $(<"$SIM/starts") == "$starts_before" ]] || fail 'failed build tried to change the running container'
[[ $(docker image inspect "$last") == "$last_id" ]] || fail 'failed build overwrote a deployed image'
[[ $(sudo cat "$state/images" 2>/dev/null || true) == "$state_before" ]] || fail 'failed build changed state'

setup custom-database
printf '%s\n' '{"DATABASE_PATH":"cache/custom.db"}' > "$SIM/compose-environment"
printf 'database fixture\n' > "$project/cache/custom.db"
run deploy fixture:new
(( rc == 0 )) || fail 'deployment with a custom database failed'
grep -Fxq "$project/cache/custom.db" "$SIM/database-checked" || fail 'custom database was not checked'
if ! compgen -G "$project/backups/musicbot-*.db" >/dev/null; then
  fail 'custom database was not backed up'
fi

setup unsupported-database
printf '%s\n' '{"DATABASE_PATH":"/tmp/nonpersistent.db"}' > "$SIM/compose-environment"
run deploy fixture:new
(( rc != 0 )) && [[ ! -s "$SIM/starts" ]] || fail 'started a release without a backup-able database path'

(( result == 0 )) && echo 'Deployment and rollback fixtures passed.'
exit "$result"
