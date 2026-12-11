#!/usr/bin/env bash
set -euo pipefail

root="$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")/.." && pwd)"
fixture="$(mktemp -d /tmp/e6akl4k-bootstrap-test.XXXXXXXX)"
trap 'rm -rf -- "$fixture"' EXIT
export fixture BOT_TOKEN='123456:bootstrap-test-not-a-token'
unset COOKIES_FILE SUDO_UID SUDO_GID SUDO_USER

# Redirect system paths and stub privileged commands; never provision this host.
mkdir -p "$fixture/etc/ssh/sshd_config.d" "$fixture/home/.ssh"
printf 'ID=debian\nVERSION_CODENAME=bookworm\n' > "$fixture/etc/os-release"
printf 'not a usable key\n' > "$fixture/home/.ssh/authorized_keys"
ssh_config="$fixture/etc/ssh/sshd_config.d/00-key-only.conf"
printf 'PasswordAuthentication yes\n' > "$ssh_config"
printf '#!/usr/bin/env bash\nprintf "passwordauthentication no\\npubkeyauthentication yes\\n"\n' > "$fixture/sshd"
chmod +x "$fixture/sshd"
sed "s@/etc/@$fixture/etc/@g; s@/usr/sbin/sshd@$fixture/sshd@g" "$root/bootstrap.sh" > "$fixture/bootstrap.sh"
cp -- "$root/deploy.sh" "$root/deploy-common.sh" "$fixture/"

sudo() { "$@"; }
env() {
  [[ " $* " == *' NEEDRESTART_SUSPEND=1 '* ]] || printf '%s\n' "$*" >> "$fixture/unsafe-apt"
}
getent() { printf 'operator:x:1000:1000::%s/home:/bin/bash\n' "$fixture"; }
systemctl() { printf '%s\n' "$*" >> "$fixture/services"; }
docker() {
  case "$*" in 'info'|'compose version') return 0 ;; esac
  printf '%s\n' "$*" >> "$fixture/docker-actions"
  return 1
}
sqlite3() { return 1; }
install() {
  if (( EUID == 0 )); then command install "$@"; return; fi
  local args=()
  while (( $# )); do
    case "$1" in -o|-g) shift ;; *) args+=("$1") ;; esac
    shift
  done
  command install "${args[@]}"
}
chown() { if (( EUID == 0 )); then command chown "$@"; fi; }
export -f sudo env getent systemctl docker sqlite3 install chown

status=0
fail() { printf 'FAIL: %s\n' "$*" >&2; status=1; }

bash "$fixture/bootstrap.sh" >/dev/null
[[ $(<"$ssh_config") == 'PasswordAuthentication yes' ]] || fail 'Bootstrap changed SSH authentication'
if grep -Eq '(^|[[:space:]])sshd?(\.service)?([[:space:]]|$)' "$fixture/services"; then
  fail 'Bootstrap tried to reload or restart SSH'
fi
[[ ! -e "$fixture/unsafe-apt" ]] || fail 'Bootstrap allowed the APT needrestart hook to run'

files=("$fixture/cookies.txt" "$fixture/vk-cookies.txt" "$fixture/yandex-cookies.txt")
for file in "${files[@]}"; do
  if [[ ! -f "$file" ]]; then fail "Bootstrap did not create ${file##*/}"; continue; fi
  [[ $(stat -c %a -- "$file") == 600 ]] || fail "${file##*/} is not private (0600)"
  if (( EUID == 0 )); then
    [[ $(stat -c '%u:%g' -- "$file") == 10001:10001 ]] || fail "${file##*/} is not owned by the app"
  fi
done
[[ $(<"$fixture/cookies.txt") == '# Netscape HTTP Cookie File' ]] || fail 'YouTube cookie header is missing'
[[ ! -s "$fixture/vk-cookies.txt" && ! -s "$fixture/yandex-cookies.txt" ]] || fail 'Provider placeholders are not empty'

rm -- "$fixture/cookies.txt"
printf 'synthetic YouTube cookie export\n' > "$fixture/export.txt"
COOKIES_FILE="$fixture/export.txt" bash "$fixture/bootstrap.sh" >/dev/null
cmp -s -- "$fixture/export.txt" "$fixture/cookies.txt" || fail 'Bootstrap did not import COOKIES_FILE'

for file in "${files[@]}"; do
  printf 'existing data: %s\n' "${file##*/}" > "$file"
  chmod 0640 "$file"
  if (( EUID == 0 )); then chown 0:10001 "$file"; fi
done
before="$(stat -c '%u:%g:%a:%i' -- "${files[@]}")"
COOKIES_FILE="$fixture/no-such-export" bash "$fixture/bootstrap.sh" >/dev/null
[[ $(stat -c '%u:%g:%a:%i' -- "${files[@]}") == "$before" ]] || fail 'Bootstrap changed existing cookie files or permissions'
for file in "${files[@]}"; do
  [[ $(<"$file") == "existing data: ${file##*/}" ]] || fail "Bootstrap changed ${file##*/} contents"
done

mv -- "$fixture/cookies.txt" "$fixture/saved"
ln -s -- "$fixture/missing-target" "$fixture/cookies.txt"
if bash "$fixture/bootstrap.sh" > "$fixture/bootstrap.log" 2>&1 ||
  [[ ! -L "$fixture/cookies.txt" || -e "$fixture/missing-target" ]]; then
  fail 'Bootstrap did not reject and preserve a dangling cookie symlink'
fi
rm -- "$fixture/cookies.txt"
mv -- "$fixture/saved" "$fixture/cookies.txt"

expect_mount_error() {
  rm -f -- "$fixture/docker-actions"
  if bash "$fixture/deploy.sh" fixture:image > "$fixture/deploy.log" 2>&1 ||
    [[ -e "$fixture/docker-actions" ]] || ! grep -Fq -- "$1" "$fixture/deploy.log"; then
    fail "Deploy did not reject ${1##*/} ($2) before image work"
  fi
}
for file in "${files[@]}"; do
  mv -- "$file" "$fixture/saved"
  expect_mount_error "$file" missing
  mkdir -- "$file"
  expect_mount_error "$file" directory
  rmdir -- "$file"
  mv -- "$fixture/saved" "$file"
done
for dir in "$fixture/downloads" "$fixture/cache"; do
  rmdir -- "$dir"
  expect_mount_error "$dir" missing
  touch -- "$dir"
  expect_mount_error "$dir" file
  rm -- "$dir"
  mkdir -- "$dir"
done

(( status == 0 )) && echo 'Bootstrap and deploy preflight fixtures passed.'
exit "$status"
