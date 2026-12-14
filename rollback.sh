#!/usr/bin/env bash
set -Eeuo pipefail

. "$(dirname -- "${BASH_SOURCE[0]}")/deploy-common.sh"
load_image_state
[[ -n "$state_previous" ]] || { echo "Нет сохранённого предыдущего образа." >&2; exit 1; }

previous="$(pin_image "$state_previous")"
current="$(active_image "$previous")"
recovery_image="$current"
if [[ "$current" == "$previous" && -n "$state_current" ]]; then
  current="$(pin_image "$state_current")"
fi
[[ "$current" != "$previous" ]] || current=""

restore_current() {
  if [[ -z "$recovery_image" || "$recovery_image" == "$previous" ]]; then
    echo "Нет другого известного рабочего образа для восстановления." >&2
  elif prepare_image "$recovery_image" && start_image "$recovery_image"; then
    echo "Возвращён рабочий образ: $recovery_image." >&2
  else
    echo "Восстановить рабочий образ не удалось: $recovery_image." >&2
  fi
}

prepare_image "$previous"
if ! start_image "$previous"; then
  echo "Rollback не удался: $previous." >&2
  restore_current
  exit 1
fi
if ! save_image_state "$previous" "$current"; then
  echo "Не удалось сохранить состояние rollback на $previous." >&2
  restore_current
  exit 1
fi
echo "Выполнен rollback на $previous."
