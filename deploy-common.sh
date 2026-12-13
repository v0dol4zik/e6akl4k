# Sourced by deploy.sh and rollback.sh.
PROJECT_DIR="$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)"
COMPOSE_FILE="$PROJECT_DIR/docker-compose.yml"
state_dir="$PROJECT_DIR/.deploy"
SUDO=""
if (( EUID != 0 )); then
  command -v sudo >/dev/null 2>&1 || { echo "Нужны root или sudo." >&2; exit 1; }
  SUDO="sudo"
fi

# Both entry points source this file before touching Docker or release state.
# Lock the project directory itself: .deploy can be missing or root-only.
# Keep the descriptor open through health checks, recovery and state commit.
command -v flock >/dev/null 2>&1 || { echo "Нужен flock из util-linux." >&2; exit 1; }
exec {release_lock_fd}<"$PROJECT_DIR"
flock -n -E 75 "$release_lock_fd" || {
  lock_status=$?
  if (( lock_status == 75 )); then
    echo "Уже выполняется deploy или rollback в $PROJECT_DIR. Повторите позже." >&2
  fi
  exit "$lock_status"
}

compose_image() {
  # Preserve an exported override across sudo, but leave .env in control if unset.
  local -a overrides=(MUSICBOT_IMAGE="$1")
  if [[ -v SHUTDOWN_TIMEOUT ]]; then overrides+=(SHUTDOWN_TIMEOUT="$SHUTDOWN_TIMEOUT"); fi
  $SUDO env "${overrides[@]}" docker compose --project-directory "$PROJECT_DIR" -f "$COMPOSE_FILE" "${@:2}"
}

read_image_state_file() {
  local path="$state_dir/$1" kind
  # Unlike test -e, a successful directory scan distinguishes ENOENT from errors.
  kind="$($SUDO find "$state_dir" -mindepth 1 -maxdepth 1 -name "$1" -printf '%y')" || return
  [[ -n "$kind" ]] || return 0
  # Validate before command substitution strips trailing newlines and NULs.
  if [[ "$kind" != f ]] || ! $SUDO cat -- "$path" | LC_ALL=C awk -v file="$1" '
    NR > 1 && (file != "images" || NR > 2) { exit 1 }
    NR == 1 && !length { exit 1 }
    /[^[:graph:]]/ || /^-/ { exit 1 }
    { print }
    END { if (!NR || (file == "images" && NR != 2)) exit 1 }
  '; then
    echo "Некорректный файл состояния: $path" >&2
    return 1
  fi
}

load_image_state() {
  local saved kind
  kind="$($SUDO find "$PROJECT_DIR" -mindepth 1 -maxdepth 1 -name .deploy -printf '%y')" || return
  state_current="" state_previous=""
  [[ -n "$kind" ]] || return 0
  [[ "$kind" == d ]] || { echo "Некорректный каталог состояния: $state_dir" >&2; return 1; }
  saved="$(read_image_state_file images)" || return
  if [[ -n "$saved" ]]; then
    state_current="${saved%%$'\n'*}"
    state_previous=""
    if [[ "$saved" == *$'\n'* ]]; then state_previous="${saved#*$'\n'}"; fi
  else
    state_current="$(read_image_state_file current-image)" || return
    state_previous="$(read_image_state_file previous-image)" || return
  fi
}

save_image_state() (
  local temporary
  temporary="$($SUDO mktemp -- "$state_dir/.images.XXXXXXXX")" || return
  trap '$SUDO rm -f -- "$temporary"' EXIT
  printf '%s\n' "$1" "$2" | $SUDO tee "$temporary" >/dev/null || return
  $SUDO mv -fT -- "$temporary" "$state_dir/images"
)

pin_image() {
  local id tag
  if ! id="$($SUDO docker image inspect --format '{{.Id}}' -- "$1")" || [[ ! "$id" =~ ^sha256:[0-9a-f]{64}$ ]]; then
    echo "Не найден локальный образ $1." >&2
    return 1
  fi
  tag="musicbot:retained-${id#sha256:}"
  if [[ "$1" == musicbot:retained-* && "$1" != "$tag" ]]; then
    echo "Сохранённый тег $1 не соответствует образу $id." >&2
    return 1
  fi
  $SUDO docker image tag "$id" "$tag" || return
  printf '%s\n' "$tag"
}

inspect_music_bot() {
  $SUDO docker inspect --format '{{.State.Running}} {{if .State.Health}}{{.State.Health.Status}}{{else}}none{{end}} {{.Image}}' "$1"
}

active_image() {
  local container status
  container="$(compose_image "$1" ps -q music_bot)" || return
  if [[ -n "$container" ]]; then
    status="$(inspect_music_bot "$container")" || return
    if [[ "$status" == 'true healthy '* ]]; then
      pin_image "${status##* }"
      return
    fi
  fi
  if [[ -n "$state_current" ]]; then pin_image "$state_current"; fi
}

start_image() {
  local image="$1" expected="sha256:${1#musicbot:retained-}" container status elapsed
  if [[ "$($SUDO docker image inspect --format '{{.Id}}' -- "$image")" != "$expected" ]]; then
    echo "Локальный образ $image недоступен или изменён." >&2
    return 1
  fi
  if ! compose_image "$image" up -d --no-build --remove-orphans; then
    echo "Не удалось запустить контейнер: $image." >&2
    return 1
  fi
  container="$(compose_image "$image" ps --all -q music_bot)" || return
  [[ -n "$container" ]] || { echo "Контейнер не создан: $image." >&2; return 1; }
  # Dockerfile start period + a probe already in flight, next interval,
  # next probe and inspection slack. Never sleep after the last inspection.
  local deadline=$((240 + 3 + 30 + 3 + 4))
  for (( elapsed = 0; elapsed <= deadline; elapsed += 2 )); do
    status="$(inspect_music_bot "$container")" || return
    case "$status" in
      "true healthy $expected") return 0 ;;
      "true starting $expected")
        if (( elapsed == deadline )); then break; fi
        sleep 2 || return ;;
      'false '*) echo "Контейнер остановился: $image." >&2; return 1 ;;
      "true unhealthy $expected") echo "Healthcheck завершился ошибкой: $image." >&2; return 1 ;;
      *) echo "Нет healthcheck или запущен другой образ: $image ($status)." >&2; return 1 ;;
    esac
  done
  echo "Healthcheck не стал healthy за отведённое время: $image." >&2
  return 1
}
