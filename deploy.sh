#!/usr/bin/env bash
set -Eeuo pipefail

. "$(dirname -- "${BASH_SOURCE[0]}")/deploy-common.sh"
TARGET_IMAGE="${1:-${MUSICBOT_IMAGE:-}}"

for command in docker jq sqlite3; do
  command -v "$command" >/dev/null 2>&1 || { echo "$command не найден. Сначала запусти ./bootstrap.sh" >&2; exit 1; }
done
$SUDO docker compose version >/dev/null
for path in .env cookies.txt vk-cookies.txt yandex-cookies.txt; do
  [[ -f "$PROJECT_DIR/$path" ]] || { echo "Нужен обычный файл $PROJECT_DIR/$path. Проверь путь и запусти ./bootstrap.sh" >&2; exit 1; }
done
for path in downloads cache; do
  [[ -d "$PROJECT_DIR/$path" ]] || { echo "Нужен каталог $PROJECT_DIR/$path. Проверь путь и запусти ./bootstrap.sh" >&2; exit 1; }
done

local_build=false
if [[ -z "$TARGET_IMAGE" ]]; then
  local_build=true
  build_args=()
  # An unpacked archive may itself live under an unrelated Git checkout.
  if [[ -e "$PROJECT_DIR/.git" ]] && version="$(git -C "$PROJECT_DIR" rev-parse --short=12 HEAD 2>/dev/null)"; then
    commit_date="$(git -C "$PROJECT_DIR" show -s --no-show-signature --format=%cs "$version")"
    worktree="$(git -C "$PROJECT_DIR" status --porcelain=v1 --untracked-files=normal)"
    if [[ -n "$worktree" ]]; then version="$version-dirty"; fi
    build_args=(--build-arg "BUILD_COMMIT=$version" --build-arg "BUILD_DATE=$commit_date")
  else
    version=local
  fi
  read -r build_id < /proc/sys/kernel/random/uuid
  TARGET_IMAGE="musicbot:$version-$build_id"
fi

load_image_state
previous_image="$(active_image "$TARGET_IMAGE")"

if [[ "$local_build" == true ]]; then
  echo "Собираю локальный образ $TARGET_IMAGE"
  compose_image "$TARGET_IMAGE" build --pull "${build_args[@]}"
elif ! $SUDO docker image inspect -- "$TARGET_IMAGE" >/dev/null 2>&1; then
  echo "Получаю образ $TARGET_IMAGE"
  $SUDO docker pull -- "$TARGET_IMAGE"
fi

database_path="$(image_database "$TARGET_IMAGE")"
available_kb="$(df -Pk "$PROJECT_DIR" | awk 'NR==2 {print $4}')"
(( available_kb >= 524288 )) || { echo "Для безопасного деплоя нужно минимум 512 MiB свободного места." >&2; exit 1; }

backup_dir="$PROJECT_DIR/backups"
for directory in "$backup_dir" "$PROJECT_DIR/cache" "$PROJECT_DIR/downloads"; do
  canonical="$($SUDO realpath -m -- "$directory")"
  [[ "$canonical" == "$directory" ]] || { echo "Недопустимая ссылка: $directory" >&2; exit 1; }
done
$SUDO install -d -m 0700 "$backup_dir" "$state_dir"

# Check the complete result and sqlite3's exit status (pipefail).
sqlite_check() {
  $SUDO sqlite3 -batch -bail -init /dev/null -readonly "$1" "$2" | cmp -s - <(printf 'ok\n')
}

backup_database() (
  local timestamp temporary escaped sidecars final
  timestamp="$(date -u +%Y%m%dT%H%M%SZ)"
  final="$backup_dir/musicbot-$timestamp.db"
  temporary="$($SUDO mktemp -- "$backup_dir/.musicbot.XXXXXXXX")"
  trap '$SUDO rm -f -- "$temporary" "$temporary"-{journal,wal,shm}' EXIT
  trap 'exit 1' HUP INT TERM
  # SQLite dot commands interpret backslash escapes inside double quotes.
  escaped=${temporary//\\/\\\\}
  escaped=${escaped//\"/\\\"}
  $SUDO sqlite3 -batch -bail -init /dev/null -readonly "$database_path" ".backup \"$escaped\""
  # The writer has exited. Never verify through a WAL or a hot journal
  # that would be discarded when linking just the main file.
  sidecars="$($SUDO find "$backup_dir" -maxdepth 1 -name "${temporary##*/}-*" -printf x -quit)"
  [[ -z "$sidecars" ]] || { echo "У копии SQLite остались временные файлы." >&2; exit 1; }
  # Even a new, empty SQLite database can pass integrity_check.
  if ! $SUDO test -s "$temporary" || ! sqlite_check "$temporary" 'PRAGMA integrity_check' ||
    ! sqlite_check "$temporary" "SELECT 'ok' FROM sqlite_master WHERE type='table' AND name NOT GLOB 'sqlite_*' LIMIT 1"; then
    echo "Резервная копия SQLite пуста или не прошла integrity_check." >&2
    exit 1
  fi
  # Link the verified, root-only mktemp file atomically, never replacing a backup.
  sidecars="$($SUDO find "$backup_dir" -maxdepth 1 -name "${final##*/}-*" -printf x -quit)"
  [[ -z "$sidecars" ]] || { echo "Обнаружены файлы предыдущей копии SQLite." >&2; exit 1; }
  $SUDO ln -T -- "$temporary" "$final"
)

database_existed=false
container="$(compose_image "$TARGET_IMAGE" ps --all -q music_bot)"
if $SUDO test -e "$database_path"; then
  database_existed=true
  if ! $SUDO test -f "$database_path" || ! $SUDO test -s "$database_path"; then
    echo "DATABASE_PATH не является непустым обычным файлом." >&2
    exit 1
  fi
  sqlite_check "$database_path" 'PRAGMA quick_check' || { echo "SQLite quick_check не прошёл." >&2; exit 1; }
  backup_database
else
  # A failed test is not evidence of absence. Require the normal negative
  # status and independently confirm that the storage trees are empty.
  status=$?
  (( status == 1 )) || exit "$status"
  # Bootstrap creates empty storage. Any files (including links and WAL sidecars)
  # or deployment history make a missing database ambiguous, not a fresh install.
  stored="$($SUDO find "$PROJECT_DIR/cache" "$PROJECT_DIR/downloads" "$backup_dir" ! -type d -printf x -quit)"
  if [[ -n "$container$previous_image$state_current$state_previous$stored" ]]; then
    echo "Ожидаемая база SQLite не найдена. Проверьте DATABASE_PATH и каталоги данных." >&2
    exit 1
  fi
fi

release_image="$(pin_image "$TARGET_IMAGE")"
next_previous="$previous_image"
if [[ "$release_image" == "$previous_image" ]]; then
  next_previous=""
  if [[ -n "$state_previous" ]]; then next_previous="$(pin_image "$state_previous")"; fi
fi
[[ "$next_previous" != "$release_image" ]] || next_previous=""

# Only a verified first installation may lack a database.
if [[ -n "$container$previous_image$state_current$state_previous" || "$database_existed" == true ]]; then
  prepare_image "$release_image"
fi
if start_image "$release_image"; then
  if save_image_state "$release_image" "$next_previous"; then
    echo "Развёрнут образ $TARGET_IMAGE ($release_image)."
    if [[ -n "$next_previous" ]]; then echo "Rollback: ./rollback.sh"; fi
    exit 0
  fi
  echo "Не удалось сохранить состояние деплоя." >&2
fi

if [[ -z "$previous_image" ]]; then
  echo "Предыдущий образ неизвестен; rollback невозможен." >&2
elif prepare_image "$previous_image" && start_image "$previous_image"; then
  echo "Rollback выполнен: $previous_image." >&2
else
  echo "Автоматический rollback не удался: $previous_image." >&2
fi
exit 1
