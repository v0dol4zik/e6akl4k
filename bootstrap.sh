#!/usr/bin/env bash
set -Eeuo pipefail

PROJECT_DIR="$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)"
APP_UID=10001
APP_GID=10001
OWNER_UID="${SUDO_UID:-$(id -u)}"
OWNER_GID="${SUDO_GID:-$(id -g)}"
SUDO=""
if (( EUID != 0 )); then
  command -v sudo >/dev/null 2>&1 || { echo "Нужны root или sudo." >&2; exit 1; }
  SUDO="sudo"
fi

[[ -r /etc/os-release ]] || { echo "Не удалось определить ОС." >&2; exit 1; }
. /etc/os-release
[[ "${ID:-}" == debian || "${ID:-}" == ubuntu ]] || { echo "Поддерживаются Debian и Ubuntu." >&2; exit 1; }
[[ -n "${VERSION_CODENAME:-}" ]] || { echo "В /etc/os-release отсутствует VERSION_CODENAME." >&2; exit 1; }

# Do not let APT's needrestart hook restart SSH during bootstrap.
$SUDO env DEBIAN_FRONTEND=noninteractive NEEDRESTART_SUSPEND=1 apt-get update
$SUDO env DEBIAN_FRONTEND=noninteractive NEEDRESTART_SUSPEND=1 apt-get install -y ca-certificates curl jq sqlite3 util-linux
if ! command -v docker >/dev/null 2>&1; then
  architecture="$(dpkg --print-architecture)"
  key_file="$(mktemp)"
  curl -fsSL "https://download.docker.com/linux/$ID/gpg" -o "$key_file"
  $SUDO install -d -m 0755 /etc/apt/keyrings
  $SUDO install -m 0644 "$key_file" /etc/apt/keyrings/docker.asc
  rm -f "$key_file"
  printf 'deb [arch=%s signed-by=/etc/apt/keyrings/docker.asc] https://download.docker.com/linux/%s %s stable\n' "$architecture" "$ID" "$VERSION_CODENAME" | $SUDO tee /etc/apt/sources.list.d/docker.list >/dev/null
  $SUDO env DEBIAN_FRONTEND=noninteractive NEEDRESTART_SUSPEND=1 apt-get update
  $SUDO env DEBIAN_FRONTEND=noninteractive NEEDRESTART_SUSPEND=1 apt-get install -y docker-ce docker-ce-cli containerd.io docker-buildx-plugin docker-compose-plugin
fi
$SUDO systemctl enable --now docker
$SUDO docker info >/dev/null
if ! $SUDO docker compose version >/dev/null 2>&1; then
  $SUDO env DEBIAN_FRONTEND=noninteractive NEEDRESTART_SUSPEND=1 apt-get install -y docker-compose-plugin \
    || $SUDO env DEBIAN_FRONTEND=noninteractive NEEDRESTART_SUSPEND=1 apt-get install -y docker-compose-v2
fi
$SUDO docker compose version >/dev/null

env_file="$PROJECT_DIR/.env"
if [[ ! -f "$env_file" ]]; then
  token="${BOT_TOKEN:-}"
  if [[ -z "$token" && -t 0 ]]; then
    read -r -s -p "BOT_TOKEN от @BotFather: " token
    echo
  fi
  [[ "$token" =~ ^[0-9]{6,}:[A-Za-z0-9_-]{20,}$ ]] || { echo "Передай корректный BOT_TOKEN." >&2; exit 1; }
  temporary="$(mktemp)"
  printf 'BOT_TOKEN=%s\n' "$token" > "$temporary"
  $SUDO install -o "$OWNER_UID" -g "$OWNER_GID" -m 0600 "$temporary" "$env_file"
  rm -f "$temporary"
fi

for name in cookies.txt vk-cookies.txt yandex-cookies.txt; do
  cookies_file="$PROJECT_DIR/$name"
  [[ -f "$cookies_file" ]] && continue
  (
    temporary="$($SUDO mktemp -- "$cookies_file.XXXXXXXX")"
    trap '$SUDO rm -f -- "$temporary"' EXIT
    if [[ "$name" == cookies.txt ]]; then
      if [[ -n "${COOKIES_FILE:-}" ]]; then
        [[ -f "$COOKIES_FILE" ]] || { echo "Не найден COOKIES_FILE=$COOKIES_FILE" >&2; exit 1; }
        $SUDO cp -- "$COOKIES_FILE" "$temporary"
      else
        printf '# Netscape HTTP Cookie File\n' | $SUDO tee "$temporary" >/dev/null
      fi
    fi
    $SUDO chown "$APP_UID:$APP_GID" "$temporary"
    $SUDO chmod 0600 "$temporary"
    # Publish the completed file without replacing an existing path.
    $SUDO ln -T -- "$temporary" "$cookies_file"
  )
done

$SUDO install -d -o "$APP_UID" -g "$APP_GID" -m 0700 "$PROJECT_DIR/downloads" "$PROJECT_DIR/cache"
$SUDO chmod 0600 "$env_file"
echo "Bootstrap завершён. Теперь запусти ./deploy.sh [registry/image:tag]"
