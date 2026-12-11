#!/usr/bin/env bash
set -Eeuo pipefail

. "$(dirname -- "${BASH_SOURCE[0]}")/deploy-common.sh"
load_image_state
[[ -n "$state_previous" ]] || { echo "Нет сохранённого предыдущего образа." >&2; exit 1; }

previous="$(pin_image "$state_previous")"
current="$(active_image "$previous")"
if [[ "$current" == "$previous" && -n "$state_current" ]]; then
  current="$(pin_image "$state_current")"
fi
[[ "$current" != "$previous" ]] || current=""

if ! start_image "$previous"; then
  echo "Rollback не удался: $previous." >&2
  exit 1
fi
if ! save_image_state "$previous" "$current"; then
  echo "Образ $previous работает, но не удалось сохранить состояние rollback." >&2
  exit 1
fi
echo "Выполнен rollback на $previous."
