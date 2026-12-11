#!/usr/bin/env bash
set -Eeuo pipefail

. "$(dirname -- "${BASH_SOURCE[0]}")/deploy-common.sh"
TARGET_IMAGE="${1:-${MUSICBOT_IMAGE:-}}"

for command in docker sqlite3; do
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

compose_image "$TARGET_IMAGE" config --quiet
available_kb="$(df -Pk "$PROJECT_DIR" | awk 'NR==2 {print $4}')"
(( available_kb >= 524288 )) || { echo "Для безопасного деплоя нужно минимум 512 MiB свободного места." >&2; exit 1; }

database_path="$PROJECT_DIR/cache/musicbot.db"
backup_dir="$PROJECT_DIR/backups"
$SUDO install -d -m 0700 "$backup_dir" "$state_dir"
timestamp="$(date -u +%Y%m%dT%H%M%SZ)"
if $SUDO test -f "$database_path"; then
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
