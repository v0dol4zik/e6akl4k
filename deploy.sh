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
  if version="$(git -C "$PROJECT_DIR" rev-parse --short=12 HEAD 2>/dev/null)"; then
    worktree="$(git -C "$PROJECT_DIR" status --porcelain=v1 --untracked-files=normal)"
    if [[ -n "$worktree" ]]; then version="$version-dirty"; fi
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
  compose_image "$TARGET_IMAGE" build --pull
elif ! $SUDO docker image inspect -- "$TARGET_IMAGE" >/dev/null 2>&1; then
  echo "Получаю образ $TARGET_IMAGE"
  $SUDO docker pull -- "$TARGET_IMAGE"
fi

# Compose resolves env_file and interpolation; never print its resolved config.
container_db="$(compose_image "$TARGET_IMAGE" config --format json | jq -er '
  def nonempty: select(type == "string" and (gsub("^\\s+|\\s+$"; "") | length > 0)) | gsub("^\\s+|\\s+$"; "");
  .services.music_bot.environment as $env |
  ($env.DATABASE_PATH | nonempty) // (
    (if $env | has("XDG_DATA_HOME") then ($env.XDG_DATA_HOME | nonempty) else "/app/cache" end) //
    ($env.DOWNLOAD_DIR | nonempty) // "downloads"
    | . + "/musicbot.db"
  ) | select(test("[[:cntrl:]]") | not)
')" || { echo "Не удалось определить DATABASE_PATH из Compose." >&2; exit 1; }
[[ "$container_db" == /* ]] || container_db="/app/$container_db"
container_db="$(realpath -ms -- "$container_db")"
case "$container_db" in
  /app/cache/*) mount_root="$PROJECT_DIR/cache"; database_path="$mount_root/${container_db#/app/cache/}" ;;
  /app/downloads/*) mount_root="$PROJECT_DIR/downloads"; database_path="$mount_root/${container_db#/app/downloads/}" ;;
  *) echo "DATABASE_PATH должен находиться внутри /app/cache или /app/downloads для резервного копирования." >&2; exit 1 ;;
esac
mount_root="$($SUDO realpath -m -- "$mount_root")"
database_path="$($SUDO realpath -m -- "$database_path")"
[[ "$database_path" == "$mount_root/"* ]] || { echo "DATABASE_PATH выходит за пределы каталога данных." >&2; exit 1; }
available_kb="$(df -Pk "$PROJECT_DIR" | awk 'NR==2 {print $4}')"
(( available_kb >= 524288 )) || { echo "Для безопасного деплоя нужно минимум 512 MiB свободного места." >&2; exit 1; }

backup_dir="$PROJECT_DIR/backups"
$SUDO install -d -m 0700 "$backup_dir" "$state_dir"
timestamp="$(date -u +%Y%m%dT%H%M%SZ)"
if $SUDO test -e "$database_path"; then
  $SUDO test -f "$database_path" || { echo "DATABASE_PATH не является обычным файлом." >&2; exit 1; }
  $SUDO sqlite3 "$database_path" "PRAGMA quick_check" | grep -qx ok || { echo "SQLite quick_check не прошёл." >&2; exit 1; }
  $SUDO sqlite3 "$database_path" ".backup '$backup_dir/musicbot-$timestamp.db'"
  $SUDO chmod 0600 "$backup_dir/musicbot-$timestamp.db"
fi

release_image="$(pin_image "$TARGET_IMAGE")"
next_previous="$previous_image"
if [[ "$release_image" == "$previous_image" ]]; then
  next_previous=""
  if [[ -n "$state_previous" ]]; then next_previous="$(pin_image "$state_previous")"; fi
fi
[[ "$next_previous" != "$release_image" ]] || next_previous=""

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
elif start_image "$previous_image"; then
  echo "Rollback выполнен: $previous_image." >&2
else
  echo "Автоматический rollback не удался: $previous_image." >&2
fi
exit 1
