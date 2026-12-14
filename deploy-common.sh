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

# Normalize both Docker and Compose metadata to the same storage contract.
# Keep resolved environments (which may contain secrets) off the command line.
resolve_database() {
  local path
  path="$(jq -ser --arg root "$PROJECT_DIR" --arg mode "$1" '
    def environment:
      select(type == "array" and length > 0 and all(.[]; test("^[^=]+="))) |
      map(capture("\\A(?<key>DATABASE_PATH|XDG_DATA_HOME|DOWNLOAD_DIR)=(?<value>.*)\\z"; "m")) |
      select(length == (unique_by(.key) | length)) | from_entries;
    def nonempty: gsub("^\\s+|\\s+$"; "") | select(length > 0);
    def storage($name):
      [.mounts[] | select(.target == ("/app/" + $name))] |
      length == 1 and .[0].type == "bind" and .[0].source == ($root + "/" + $name);
    if $mode == "compose" then
      select(length == 2) | .[0] as $image | .[1].services.music_bot |
      select((.working_dir // $image.WorkingDir) == "/app") |
      select([.configs[]?, .secrets[]?, $image.Volumes[]?] | length == 0) |
      {env:(($image.Env | environment) + (.environment | objects)),
       mounts:(.volumes + [.tmpfs[]? | {target:split(":")[0]}])}
    else
      select(length == 1) | .[0] | select(.Config.WorkingDir == "/app" and has("Tmpfs")) |
      {env:(.Config.Env | environment),
       mounts:([.Mounts[] | {type:.Type, source:.Source, target:.Destination}] +
               [(.Tmpfs // {}) | keys[] | {target:.}])}
    end |
    select(storage("cache") and storage("downloads")) |
    select(all(.mounts[].target;
      startswith("/") and (test("//|/\\.{1,2}(/|$)|/$|^/app$|^/app/(cache|downloads)/") | not))) |
    .env | select(all(.DATABASE_PATH, .XDG_DATA_HOME, .DOWNLOAD_DIR;
      . == null or (type == "string" and (test("[[:cntrl:]]") | not)))) |
    (.DATABASE_PATH // "" | nonempty) //
    (((.XDG_DATA_HOME // "" | nonempty) // (.DOWNLOAD_DIR // "" | nonempty) // "downloads") + "/musicbot.db")
  ')" || return
  [[ "$path" == /* ]] || path="/app/$path"
  realpath -ms -- "$path"
}

# Used by normal releases, explicit rollback and both failure recovery paths.
image_database() (
  local image="$1" container_db database_path canonical container metadata previous_db
  [[ ! "$PROJECT_DIR" =~ [[:cntrl:]] ]] || exit 1
  container_db="$( {
    $SUDO docker image inspect --format '{{json .Config}}' -- "$image" &&
      compose_image "$image" config --format json
  } | resolve_database compose)" || {
    echo "Не удалось определить DATABASE_PATH из Compose." >&2; exit 1;
  }
  case "$container_db" in
    /app/cache/*|/app/downloads/*) database_path="$PROJECT_DIR/${container_db#/app/}" ;;
    *) echo "DATABASE_PATH должен находиться внутри /app/cache или /app/downloads для резервного копирования." >&2; exit 1 ;;
  esac
  # Symlinks may resolve differently inside a bind mount, including dangling links.
  canonical="$($SUDO realpath -m -- "$database_path")" || return
  [[ "$canonical" == "$database_path" && "$container_db" != */.musicbot-sessions-* ]] || {
    echo "DATABASE_PATH содержит ссылку или временный каталог." >&2; exit 1;
  }

  container="$(compose_image "$image" ps --all -q music_bot)" || return
  if [[ -n "$container" ]]; then
    [[ "$container" != *$'\n'* ]] || { echo "Найдено несколько контейнеров music_bot." >&2; exit 1; }
    metadata='{"Config":{{json .Config}},"Mounts":{{json .Mounts}},"Tmpfs":{{json .HostConfig.Tmpfs}}}'
    previous_db="$($SUDO docker inspect --format "$metadata" "$container" | resolve_database existing)" || {
      echo "Не удалось проверить DATABASE_PATH и тома существующего контейнера." >&2; exit 1;
    }
    [[ "$previous_db" == "$container_db" ]] || {
      echo "DATABASE_PATH отличается от пути в существующем контейнере. Проверьте данные перед сменой пути." >&2; exit 1;
    }
  fi
  printf '%s\n' "$database_path"
)

# Pre-receipt installations have no such table. Never treat a failed query as zero.
legacy_queue_clear() {
  local db="$1" present pending
  local -a sql=(sqlite3 -batch -bail -init /dev/null -readonly "$db")
  present="$($SUDO "${sql[@]}" "SELECT count(*) FROM sqlite_master WHERE type='table' AND name='delivery_receipts'")" || return
  [[ "$present" != 0 ]] || return 0
  [[ "$present" == 1 ]] || return 1
  pending="$($SUDO "${sql[@]}" "SELECT count(*) FROM delivery_receipts r JOIN telegram_updates u USING(update_id) WHERE u.status!='done'")" || return
  if [[ "$pending" != 0 ]]; then
    echo 'Запуск старого образа запрещён: есть незавершённые выдачи с квитанциями. Восстановите очередь совместимым образом; не удаляйте квитанции.' >&2
    return 1
  fi
}

prepare_image() {
  local image="$1" db capable container
  db="$(image_database "$image")" || return
  if ! $SUDO test -f "$db" || ! $SUDO test -s "$db"; then
    echo 'Невозможно проверить состояние очереди SQLite.' >&2
    return 1
  fi
  capable="$($SUDO docker image inspect --format '{{json .Config}}' -- "$image" |
    jq -er 'if .Labels["io.github.e6akl4k.delivery-receipts"] == "1" then "yes" else "no" end')" || return
  [[ "$capable" != yes ]] || return 0
  legacy_queue_clear "$db" || return
  # A receipt may commit while the old process drains. Close the window
  # before replacing the container; restart it intact if the second check fails.
  container="$(compose_image "$image" ps -q music_bot)" || return
  [[ -n "$container" ]] || return 0
  [[ "$container" != *$'\n'* ]] || return 1
  $SUDO docker stop -- "$container" >/dev/null || return
  if ! legacy_queue_clear "$db"; then
    $SUDO docker start -- "$container" >/dev/null || echo 'Не удалось вернуть исходный контейнер.' >&2
    return 1
  fi
}
