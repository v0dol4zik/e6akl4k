#!/usr/bin/env bash
set -euo pipefail

root="$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")/.." && pwd)"
fixture=$(mktemp -d)
trap 'rm -rf -- "$fixture"' EXIT
unset BUILD_COMMIT BUILD_DATE BOT_TOKEN
mkdir "$fixture/source" "$fixture/archive"
cd "$fixture/source"
# Same inputs as the Docker builder: no VCS metadata or runtime configuration.
cp -R "$root"/{src,go.mod,go.sum,build-bot.sh} .
check_version() {
  local actual
  bash build-bot.sh "$fixture/musicbot"
  actual=$("$fixture/musicbot" --version)
  [[ "$actual" == "$1" ]] || { echo "expected $1, got $actual" >&2; exit 1; }
  echo "Verified $actual"
}
check_version dev
for revision in abcdef123456 abcdef123456-dirty; do
  BUILD_COMMIT="$revision" BUILD_DATE=2026-03-19 check_version "$revision (2026-03-19)"
done
if BUILD_COMMIT=abcdef123456 bash build-bot.sh "$fixture/musicbot" 2>/dev/null; then
  echo 'Accepted incomplete build metadata' >&2
  exit 1
fi

# Exercise the actual export-subst rule on the sources under test.
cp "$root/.gitattributes" .
git init -q
git add .
git -c user.name=Fixture -c user.email=fixture@example.invalid commit -qm fixture
expected=$(git log -1 --format='%h (%cs)')
git archive HEAD | tar -xf - -C "$fixture/archive"
cd "$fixture/archive"
check_version "$expected"
