#!/usr/bin/env bash
set -euo pipefail

(( EUID != 0 )) || { echo 'Run this fixture as a non-root user.' >&2; exit 1; }
root="$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")/.." && pwd)"
fixture="$(mktemp -d)"
trap 'find "$fixture" -name .deploy -type d -exec chmod 0700 {} \;; rm -rf -- "$fixture"' EXIT
mkdir "$fixture/bin"
export REAL_SQLITE
REAL_SQLITE=$(command -v sqlite3)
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
if [[ ${LOCK_CONTENDER:-} == yes ]]; then
  echo "$1" >> "$SIM/unexpected-sudo"
  exit 99
fi
if [[ $1 == mv && ${PAUSE_COMMIT:-} == yes ]]; then
  echo ready > "$SIM/ready"
  read -r -t 30 _ < "$SIM/resume"
fi
state="$SIM/project/.deploy"
if [[ -d "$state" ]]; then chmod 0700 "$state"; fi
trap 'if [[ -d "$state" ]]; then chmod 000 "$state"; fi' EXIT
if [[ "$1" == find && ${FAULT:-} == scan && "$2" == "$SIM/project/cache" ]]; then exit 13; fi
if [[ "$1" == find && ${FAULT:-} == state-scan && "$2" == "$state" ]]; then exit 13; fi
if [[ "$1" == test && $2 == -e && ${FAULT:-} == probe ]]; then exit 13; fi
if [[ "$1" == sqlite3 && ${FAULT:-} == terminate && ${!#} == '.backup '* ]]; then
  kill -TERM "$PPID"
fi
if [[ "$1" == ln && ${FAULT:-} == publish ]]; then exit 13; fi
if [[ "$1" == mv && -e "$SIM/fail-state-commit" ]]; then exit 13; fi
"$@"
MOCK
cat > "$fixture/bin/docker" <<'MOCK'
#!/usr/bin/env bash
set -euo pipefail
image_id() { [[ "$1" != */* ]] && cat -- "$SIM/images/$1"; }
case "$1 $2" in
  'compose version') exit 0 ;;
  'image inspect')
    if [[ ${4:-} == '{{json .Config}}' ]]; then
      if [[ ${RECEIPT_AWARE:-} == "$(image_id "${!#}")" ]]; then
        echo '{"Labels":{"io.github.e6akl4k.delivery-receipts":"1"},"WorkingDir":"/app","Env":["XDG_DATA_HOME=/app/cache"]}'
      else
        echo '{"WorkingDir":"/app","Env":["XDG_DATA_HOME=/app/cache"]}'
      fi
      exit
    fi
    image_id "${!#}"; exit ;;
  'image tag') image_id "$3" > "$SIM/images/$4"; exit ;;
esac
if [[ "$1" == stop || "$1" == start ]]; then
  [[ "$2" == -- && "$3" == fixture-container ]]
  echo "$1" >> "$SIM/lifecycle"
  if [[ "$1" == stop ]]; then
    cp "$SIM/live" "$SIM/before-stop"
    sed -i '3s/.*/stopped/' "$SIM/live"
    if [[ ${FAULT:-} == late-receipt ]]; then
      "$REAL_SQLITE" "$SIM/project/cache/musicbot.db" 'INSERT INTO delivery_receipts VALUES(9);'
    fi
  else
    cp "$SIM/before-stop" "$SIM/live"
  fi
  exit
fi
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
    *'.Mounts'*)
      [[ ${FAULT:-} != inspect ]] || exit 13
      jq -n --arg root "$SIM/project" --arg fault "${FAULT:-}" '{
        Config:{Env:["XDG_DATA_HOME=/app/cache"], WorkingDir:"/app"}, Tmpfs:{"/tmp":""},
        Mounts:(["cache","downloads"] | map({Type:"bind",Source:($root+"/"+.),Destination:("/app/"+.)}))
      } | if $fault=="wrong-source" or $fault=="stopped-source" then .Mounts[0].Source=($root+"/other")
          elif $fault=="wrong-target" then .Mounts[0].Destination="/elsewhere"
          elif $fault=="nested" then .Mounts+=[{Type:"volume",Destination:"/app/cache/musicbot.db"}]
          elif $fault=="tmpfs" then .Tmpfs["/app/cache"]=""
          elif $fault=="no-env" then del(.Config.Env)
          elif $fault=="no-mounts" then del(.Mounts)
          elif $fault=="workdir" then .Config.WorkingDir="/other"
          elif $fault=="duplicate" then .Config.Env+=["XDG_DATA_HOME=/app/cache"]
          elif $fault=="relative" then .Config.Env+=["DATABASE_PATH=./downloads/../cache//musicbot.db"]
          elif $fault=="existing-env" then .Config.Env=["XDG_DATA_HOME=", "DOWNLOAD_DIR=downloads"]
          else . end' ;;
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
    env_file="$SIM/compose-environment"
    if [[ ! -f $env_file ]]; then echo '{}' > "$env_file"; fi
    jq -n --arg root "$SIM/project" --arg fault "${FAULT:-}" --slurpfile env "$env_file" '{services:{music_bot:{
      environment:$env[0], volumes:["cache","downloads"] | map({type:"bind",source:($root+"/"+.),target:("/app/"+.)})
    }}} | .services.music_bot.volumes |= (
      if $fault=="compose-source" then .[0].source=($root+"/other")
      elif $fault=="compose-nested" then .+=[{type:"volume",target:"/app/cache/sub"}]
      elif $fault=="compose-parent" then .+=[{type:"volume",target:"/app"}]
      else . end)'
    ;;
  build)
    printf '%s\n' "$@" > "$SIM/build-args"
    printf '%s\n' "$MUSICBOT_IMAGE" >> "$SIM/builds"
    count=$(wc -l < "$SIM/builds")
    printf -v id 'sha256:%064x' "$((10 + count))"
    printf '%s\n' "$id" | tee "$SIM/images/$id" > "$SIM/images/$MUSICBOT_IMAGE"
    [[ "$BUILD_FAIL" == no ]]
    ;;
  ps)
    [[ ${FAULT:-} != daemon ]] || exit 13
    if [[ ${FAULT:-} == all-ps && $2 == --all ]]; then exit 13; fi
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
[[ " $* " == *" -readonly "* ]] || exit 14
case "${!#}" in
  'PRAGMA quick_check')
    if [[ ${FAULT:-} == vanished ]]; then rm -- "$6"; fi ;;
  '.backup '*)
    case "${FAULT:-}" in
      create) exit 13 ;;
      empty) exit 0 ;;
      invalid|sidecar)
        "$REAL_SQLITE" "$@"
        path=${!#}; path=${path#*.backup }; path=${path:1:-1}
        if [[ $FAULT == sidecar ]]; then echo incomplete > "$path-wal"; exit 0; fi
        printf 'not SQLite' > "$path"
        exit 0 ;;
    esac ;;
  'PRAGMA integrity_check')
    case "${FAULT:-}" in
      corrupt) echo 'corrupt'; exit 0 ;;
      malformed) printf 'ok\nextra\n'; exit 0 ;;
      check-error) echo ok; exit 13 ;;
    esac ;;
esac
exec "$REAL_SQLITE" "$@"
MOCK
# Repeated simulated releases need distinct seconds, except in the collision test.
cat > "$fixture/bin/date" <<'MOCK'
#!/usr/bin/env bash
set -eu
if [[ ${FAULT:-} == collision ]]; then echo 20000101T000000Z; exit; fi
echo x >> "$SIM/ticks"
printf '20260101T%06dZ\n' "$(wc -l < "$SIM/ticks")"
MOCK
chmod +x "$fixture/bin/"*

setup() {
  export SIM="$fixture/$1" RELEASE=healthy RECOVERY=healthy BUILD_FAIL=no
  unset FAULT RECEIPT_AWARE
  project="$SIM/project"
  db="$project/cache/musicbot.db"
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
seed_database() {
  "$REAL_SQLITE" "$1" "CREATE TABLE users(user_id INTEGER PRIMARY KEY, language TEXT);
    CREATE TABLE counters(name TEXT PRIMARY KEY, value INTEGER);
    INSERT INTO users VALUES(42,'ru'); INSERT INTO counters VALUES('tracks',7);"
}
seed_history() {
  seed_database "$db"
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

# Hold the first script just before committing the new image pair. Both
# contenders must fail before even the first privileged preflight/state read.
setup concurrent
seed_history
mkfifo "$SIM/ready" "$SIM/resume"
exec {ready}<>"$SIM/ready" {resume}<>"$SIM/resume"
for owner in deploy rollback; do
  PAUSE_COMMIT=yes bash "$project/$owner.sh" fixture:new > "$SIM/owner" 2>&1 &
  owner_pid=$!
  if ! read -r -t 15 -u "$ready" _; then
    cat "$SIM/owner" >&2
    echo "FAIL: $owner did not reach state commit" >&2
    exit 1
  fi
  for contender in deploy rollback; do
    rc=0
    LOCK_CONTENDER=yes timeout 5 bash "$project/$contender.sh" fixture:new > "$SIM/output" 2>&1 || rc=$?
    (( rc == 75 )) && [[ ! -e $SIM/unexpected-sudo ]] && grep -q 'deploy.*rollback' "$SIM/output" ||
      fail "$contender was not excluded by $owner (exit $rc)"
  done
  echo resume >&"$resume"
  wait "$owner_pid" || fail "$owner failed after lock contention"
  if [[ $owner == deploy ]]; then expect_state "$new" "$old"; else expect_state "$old" "$new"; fi
done
exec {ready}>&- {resume}>&-
# Failing before the switch must not leave the project locked.
export BUILD_FAIL=yes
run deploy
(( rc != 0 && rc != 75 )) || fail 'expected a build failure'
run rollback
(( rc == 0 )) || fail 'lock was not released after build failure'
expect_state "$new" "$old"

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

# Retained images without explicit receipt support must not replay a pending delivery.
seed_receipts() {
  "$REAL_SQLITE" "$db" "CREATE TABLE telegram_updates(update_id INTEGER PRIMARY KEY,status TEXT);
    CREATE TABLE delivery_receipts(update_id INTEGER PRIMARY KEY);
    INSERT INTO telegram_updates VALUES(9,'pending');"
}
setup pending-receipt
seed_history
seed_receipts
"$REAL_SQLITE" "$db" 'INSERT INTO delivery_receipts VALUES(9);'
printf '%s\n' fixture:new "$new" healthy > "$SIM/live"
run rollback
(( rc != 0 )) && grep -q 'квитанциями' "$SIM/output" && [[ ! -s $SIM/starts && ! -e $SIM/lifecycle ]] || fail 'manual rollback ignored pending receipt'
expect_live "$new" healthy
run deploy fixture:old
(( rc != 0 )) && [[ ! -s $SIM/starts && ! -e $SIM/lifecycle ]] || fail 'prebuilt downgrade ignored pending receipt'
export RECEIPT_AWARE="$old"
run rollback
(( rc == 0 )) && [[ ! -e $SIM/lifecycle ]] || fail 'compatible rollback blocked'
expect_live "$old" healthy
[[ $("$REAL_SQLITE" "$db" 'SELECT count(*) FROM delivery_receipts') == 1 ]] || fail 'receipt lost'

setup late-receipt
seed_history
seed_receipts
printf '%s\n' fixture:new "$new" healthy > "$SIM/live"
export FAULT=late-receipt
run rollback
(( rc != 0 )) && [[ ! -s $SIM/starts && $(<"$SIM/lifecycle") == $'stop\nstart' ]] || fail 'late receipt allowed unsafe switch'
expect_live "$new" healthy
! sudo test -e "$state/images" || fail 'late receipt changed image state'

setup auto-receipt
seed_history
seed_receipts
"$REAL_SQLITE" "$db" 'INSERT INTO delivery_receipts VALUES(9);'
export RELEASE=unhealthy RECEIPT_AWARE="$new"
run deploy fixture:new
(( rc != 0 )) && grep -q 'квитанциями' "$SIM/output" && [[ $(<"$SIM/starts") == "$new" ]] || fail 'automatic rollback ignored pending receipt'

setup custom-receipt
seed_history
mv "$db" "$project/downloads/musicbot.db"
db="$project/downloads/musicbot.db"
export FAULT=existing-env
printf '%s\n' '{"DATABASE_PATH":"downloads/musicbot.db"}' > "$SIM/compose-environment"
seed_receipts
"$REAL_SQLITE" "$db" "UPDATE telegram_updates SET status='quarantined'; INSERT INTO delivery_receipts VALUES(9);"
run rollback
(( rc != 0 )) && grep -q 'квитанциями' "$SIM/output" && [[ ! -s $SIM/starts && ! -e $SIM/lifecycle ]] || fail 'ignored quarantined receipt on custom path'
"$REAL_SQLITE" "$db" 'DELETE FROM delivery_receipts;'
run rollback
(( rc == 0 )) || fail 'empty receipt table blocked rollback'

setup broken-receipt
seed_history
seed_receipts
"$REAL_SQLITE" "$db" 'DROP TABLE telegram_updates;'
run rollback
(( rc != 0 )) && [[ ! -s $SIM/starts && ! -e $SIM/lifecycle ]] || fail 'receipt query error was treated as zero'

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

# An archive unpacked inside another repository must not inherit its revision.
setup archive-build
git -C "$SIM" init -q
git -C "$SIM" -c user.name=Fixture -c user.email=fixture@example.invalid commit -qm parent --allow-empty
run deploy
(( rc == 0 )) && [[ $(<"$SIM/build-args") == $'build\n--pull' ]] || fail 'archive metadata would be overridden'

expect_build_args() {
  local version="$1" date expected
  date=$(git -C "$project" show -s --format=%cs HEAD)
  printf -v expected 'build\n--pull\n--build-arg\nBUILD_COMMIT=%s\n--build-arg\nBUILD_DATE=%s' "$version" "$date"
  [[ $(<"$SIM/build-args") == "$expected" ]] || fail "incorrect metadata for $version"
}
setup build-tags
printf '/.env\n/*cookies.txt\n/downloads/\n/cache/\n/backups/\n/.deploy/\n' > "$project/.gitignore"
printf 'base\n' > "$project/source.txt"
git -C "$project" init -q
git -C "$project" add .
git -C "$project" -c user.name=Fixture -c user.email=fixture@example.invalid commit -qm fixture
run deploy
(( rc == 0 )) || fail 'first local build failed'
seed_database "$db"
first=$(tail -n 1 "$SIM/builds")
first_id=$(docker image inspect "$first")
revision=$(git -C "$project" rev-parse --short=12 HEAD)
expect_build_args "$revision"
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
expect_build_args "$revision-dirty"
git -C "$project" reset -q -- source.txt
run deploy
(( rc == 0 )) && [[ $(tail -n 1 "$SIM/builds") == *-dirty-* ]] || fail 'unstaged change was tagged clean'
expect_build_args "$revision-dirty"
git -C "$project" checkout -- source.txt
printf 'untracked\n' > "$project/new-source.txt"
run deploy
(( rc == 0 )) && [[ $(tail -n 1 "$SIM/builds") == *-dirty-* ]] || fail 'untracked source was tagged clean'
expect_build_args "$revision-dirty"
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

expect_restore() {
  local files=("$project"/backups/musicbot-*.db) restored="$SIM/restore/musicbot.db" data
  if (( rc != 0 || ${#files[@]} != 1 )) || [[ ! -s ${files[0]} ]]; then fail 'missing backup'; return; fi
  [[ $(find "$project/backups" -mindepth 1) == "${files[0]}" ]] || fail 'temporary files remain'
  [[ $(stat -c %a "${files[0]}") == 600 ]] || fail 'wrong backup permissions'
  [[ $(stat -c %h "${files[0]}") == 1 ]] || fail 'temporary link remains'
  mkdir "$SIM/restore"
  cp -- "${files[0]}" "$restored"
  data=$("$REAL_SQLITE" -readonly "$restored" 'PRAGMA integrity_check; SELECT user_id,language FROM users; SELECT name,value FROM counters;') || fail 'restore failed'
  [[ $data == "ok"$'\n42|ru\ntracks|'"$1" ]] || fail 'wrong restored data'
}

setup "custom database's project"
db="$project/cache/custom ?#%2F.db"
printf '%s\n' '{"DATABASE_PATH":"cache/custom ?#%2F.db"}' > "$SIM/compose-environment"
seed_database "$db"
before=$(stat -c '%i %a' "$db"; sha256sum "$db")
run deploy fixture:new
expect_restore 7
[[ $(stat -c '%i %a' "$db"; sha256sum "$db") == "$before" ]] || fail 'changed source file'

setup 'double "quote" and \backslash ?#%2F $(false)'
db="$project/cache/it's a \"quoted\" \\file ?#%25.db"
jq -n --arg path "cache/${db##*/}" '{DATABASE_PATH:$path}' > "$SIM/compose-environment"
seed_database "$db"
run deploy fixture:new
expect_restore 7

for variant in relative existing-env; do
  setup "$variant"
  export FAULT="$variant"
  printf '%s\n' fixture:old "$old" stopped > "$SIM/live"
  if [[ $variant == existing-env ]]; then
    echo '{"DATABASE_PATH":"downloads/musicbot.db"}' > "$SIM/compose-environment"
    db="$project/downloads/musicbot.db"
  fi
  seed_database "$db"
  run deploy fixture:new
  expect_restore 7
done

setup effective-environment
printf 'DATABASE_PATH=cache/ignored.db\n' >> "$project/.env"
printf '%s\n' '{"XDG_DATA_HOME":"", "DOWNLOAD_DIR":"/app/downloads"}' > "$SIM/compose-environment"
seed_database "$project/downloads/musicbot.db"
run deploy fixture:new
expect_restore 7

setup wal
seed_database "$db"
coproc WRITER { "$REAL_SQLITE" -batch -bail "$db"; }
writer=$WRITER_PID
printf '%s\n' 'PRAGMA journal_mode=WAL; PRAGMA wal_autocheckpoint=0;' 'UPDATE counters SET value=9;' '.print ready' >&"${WRITER[1]}"
while read -rt 5 line <&"${WRITER[0]}"; do [[ $line != ready ]] || break; done
[[ $line == ready && -s $db-wal ]]
# An isolated main file alone must still show the old value.
cp -- "$db" "$SIM/no-wal.db"
[[ $("$REAL_SQLITE" -readonly "$SIM/no-wal.db" 'SELECT value FROM counters') == 7 ]]
before=$(stat -c '%i %a' "$db"; sha256sum "$db" "$db-wal")
run deploy fixture:new
expect_restore 9
[[ $(stat -c '%i %a' "$db"; sha256sum "$db" "$db-wal") == "$before" ]] || fail 'changed WAL source'
printf '.quit\n' >&"${WRITER[1]}"
wait "$writer"

for fault in wrong-source wrong-target nested tmpfs no-env no-mounts workdir duplicate inspect \
  compose-source compose-parent compose-nested vanished sidecar terminate source no-tables internal-only \
  create invalid empty corrupt malformed check-error publish collision missing changed changed-existing; do
  setup "backup-$fault"
  seed_history
  mkdir "$project/backups"
  prior="$project/backups/musicbot-20000101T000000Z.db"
  seed_database "$prior"
  before=$(sha256sum "$prior")
  export FAULT="$fault"
  case "$fault" in
    wrong-source) mkdir "$project/other"; seed_database "$project/other/musicbot.db" ;;
    source) printf 'invalid database' > "$db" ;;
    no-tables) rm "$db"; "$REAL_SQLITE" "$db" VACUUM ;;
    internal-only)
      rm "$db"
      "$REAL_SQLITE" "$db" 'CREATE TABLE gone(id INTEGER PRIMARY KEY AUTOINCREMENT); DROP TABLE gone;' ;;
    missing) rm "$db" ;;
    changed|changed-existing)
      echo '{"DATABASE_PATH":"cache/new.db"}' > "$SIM/compose-environment"
      if [[ $fault == changed-existing ]]; then seed_database "$project/cache/new.db"; fi ;;
  esac
  run deploy fixture:new
  (( rc != 0 )) && [[ ! -s $SIM/starts ]] || fail 'backup failure allowed rollout'
  if [[ $fault == missing || $fault == vanished ]]; then [[ ! -e $db ]] || fail 'created missing database'; fi
  expect_live "$old" healthy
  ! sudo test -e "$state/images" && [[ $(sudo cat "$state/current-image" "$state/previous-image") == $'fixture:running\nfixture:old' ]] || fail 'changed state'
  [[ $(find "$project/backups" -mindepth 1) == "$prior" && $(sha256sum "$prior") == "$before" ]] || fail 'left artifacts or replaced backup'
done

for marker in daemon all-ps scan probe state-scan state-unreadable state-malformed state-nul truncated \
  stopped-source parent-link control stopped previous pair backup storage directory dangling unreadable; do
  setup "missing-$marker"
  export FAULT="$marker"
  case "$marker" in
    state-scan) mkdir "$state" ;;
    truncated) mkdir "$state"; echo fixture:old > "$state/images" ;;
    state-unreadable) mkdir "$state"; printf 'fixture:old\n\n' > "$state/images"; chmod 000 "$state/images" ;;
    state-malformed) mkdir "$state"; printf 'fixture:old\n\n\n' > "$state/images" ;;
    state-nul) mkdir "$state"; printf 'fixture:old\0\n\n' > "$state/images" ;;
    stopped-source)
      seed_database "$db"
      printf '%s\n' fixture:old "$old" stopped > "$SIM/live" ;;
    parent-link)
      mkdir "$project/cache/real"
      ln -s real "$project/cache/link"
      seed_database "$project/cache/real/musicbot.db"
      echo '{"DATABASE_PATH":"cache/link/musicbot.db"}' > "$SIM/compose-environment" ;;
    control) echo '{"DATABASE_PATH":"cache/invalid\n.db"}' > "$SIM/compose-environment" ;;
    stopped) printf '%s\n' fixture:old "$old" stopped > "$SIM/live" ;;
    pair) mkdir "$state"; printf 'fixture:old\n\n' > "$state/images" ;;
    backup) mkdir "$project/backups"; seed_database "$project/backups/musicbot-20000101T000000Z.db" ;;
    previous) mkdir "$state"; echo fixture:old > "$state/previous-image" ;;
    storage) seed_database "$project/downloads/old.db" ;;
    directory) mkdir "$db" ;;
    dangling) ln -s nonexistent "$db" ;;
    unreadable) seed_database "$db"; chmod 000 "$db" ;;
  esac
  if [[ $marker == state-* || $marker == truncated ]]; then seed_database "$db"; fi
  run deploy fixture:new
  (( rc != 0 )) && [[ ! -s $SIM/starts ]] || fail 'unsafe first install'
done

setup fresh
run deploy fixture:new
(( rc == 0 )) && [[ ! -e $db && $(<"$SIM/starts") == "$new" ]] || fail 'first install failed or created source'

setup unsupported-database
printf '%s\n' '{"DATABASE_PATH":"/tmp/nonpersistent.db"}' > "$SIM/compose-environment"
run deploy fixture:new
(( rc != 0 )) && [[ ! -s "$SIM/starts" ]] || fail 'started a release without a backup-able database path'

(( result == 0 )) && echo 'Deployment and rollback fixtures passed.'
exit "$result"
