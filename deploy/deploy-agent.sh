#!/usr/bin/env bash

set -Eeuo pipefail
umask 022

readonly APP_ROOT=/opt/esketit-agent
readonly RELEASES_DIR="$APP_ROOT/releases"
readonly CURRENT_LINK="$APP_ROOT/current"
readonly INCOMING_DIR=/var/tmp/esketit_music_server/incoming
readonly SERVICE_NAME=esketit-agent.service
readonly SYSTEMCTL=/usr/bin/systemctl
readonly HEALTH_URL=http://127.0.0.1:8312/healthz

incomplete_release=""
switch_dir=""
rollback_target=""

die() {
  printf 'ERROR: %s\n' "$*" >&2
  exit 1
}

switch_current() {
  ln -sfn -- "$1" "$switch_dir/current" &&
    mv -Tf -- "$switch_dir/current" "$CURRENT_LINK"
}

restart_worker() {
  sudo -n "$SYSTEMCTL" restart "$SERVICE_NAME"
}

worker_is_healthy() {
  "$SYSTEMCTL" is-active --quiet "$SERVICE_NAME" &&
    [[ "$(curl -fsS --max-time 2 "$HEALTH_URL" 2>/dev/null)" == '{"status":"ok"}' ]]
}

wait_for_health() {
  local attempt
  for ((attempt = 1; attempt <= 30; attempt++)); do
    if worker_is_healthy; then
      return 0
    fi
    sleep 1
  done
  return 1
}

cleanup() {
  local status=$?
  trap - EXIT
  set +e

  if ((status != 0)) && [[ -n "$rollback_target" ]]; then
    printf 'Restoring previous agent release %s\n' "$rollback_target" >&2
    if switch_current "$rollback_target" && restart_worker && wait_for_health; then
      printf 'Previous agent release is healthy\n' >&2
    else
      printf 'ERROR: Agent rollback failed. Check %s on the VPS.\n' "$SERVICE_NAME" >&2
    fi
  fi

  if [[ -n "$switch_dir" ]]; then
    rm -rf -- "$switch_dir"
  fi
  if [[ -n "$incomplete_release" ]]; then
    rm -rf -- "$incomplete_release"
  fi
  exit "$status"
}

release_is_ready() {
  local release_dir=$1 revision=$2
  [[ -x "$release_dir/venv/bin/uvicorn" && -r "$release_dir/REVISION" ]] &&
    [[ "$(cat "$release_dir/REVISION")" == "$revision" ]]
}

prepare_release() {
  local release_dir=$1 revision=$2 previous_release=$3
  local archive="$INCOMING_DIR/agent-$revision.tar.gz"

  if release_is_ready "$release_dir" "$revision"; then
    rm -f -- "$archive"
    printf 'Agent release %s is already staged\n' "$revision"
    return
  fi

  [[ "$release_dir" != "$previous_release" ]] || die "agent release $revision is current and has no valid REVISION marker"
  [[ -s "$archive" && ! -L "$archive" ]] || die "missing agent release archive: $archive"

  # Create the venv at its final path so installed entry points keep valid shebangs.
  rm -rf -- "$release_dir"
  mkdir -- "$release_dir"
  incomplete_release="$release_dir"
  tar --extract --gzip --file="$archive" --directory="$release_dir" --no-same-owner
  python3 -m venv "$release_dir/venv"
  "$release_dir/venv/bin/python" -m pip --disable-pip-version-check install --no-input "$release_dir/agent"
  "$release_dir/venv/bin/python" -c 'from esketit_agent.api import application'

  printf '%s\n' "$revision" > "$release_dir/REVISION"
  incomplete_release=""
  rm -f -- "$archive"
  printf 'Staged agent release %s\n' "$revision"
}

activate_release() {
  local release_dir=$1 revision=$2 previous_release=$3

  release_is_ready "$release_dir" "$revision" || die "agent release $revision has not been staged"
  if [[ "$release_dir" == "$previous_release" ]]; then
    if ! worker_is_healthy; then
      restart_worker
      wait_for_health || die "current agent release $revision did not become healthy"
    fi
  else
    switch_dir="$(mktemp -d "$APP_ROOT/.switch.XXXXXXXX")"
    rollback_target="$previous_release"
    switch_current "$release_dir"
    restart_worker
    wait_for_health || die "agent release $revision did not become healthy at $HEALTH_URL"
    rollback_target=""
  fi

  printf 'Agent release %s is healthy\n' "$revision"
}

main() {
  (($# == 2)) || die "usage: $0 {prepare|activate} <git-sha>"
  local operation=$1 revision=$2 previous_release
  [[ "$operation" == prepare || "$operation" == activate ]] || die "unknown operation: $operation"
  [[ "$revision" =~ ^[0-9a-f]{40}$ ]] || die "expected a full lowercase Git SHA"
  ((EUID != 0)) || die "run as the production SSH deployment user"
  [[ -w "$APP_ROOT" && -w "$RELEASES_DIR" ]] || die "grant the deployment user access to $APP_ROOT and $RELEASES_DIR"

  exec 9>"$APP_ROOT/.deploy.lock"
  flock -n 9 || die "another agent deployment is running"
  trap cleanup EXIT
  trap 'exit 129' HUP
  trap 'exit 130' INT
  trap 'exit 143' TERM

  [[ "$("$SYSTEMCTL" show --property=User --value "$SERVICE_NAME")" == esketit_agent ]] ||
    die "configure $SERVICE_NAME to run as esketit_agent"
  sudo -n -l "$SYSTEMCTL" restart "$SERVICE_NAME" >/dev/null ||
    die "grant the deployment user passwordless restart of $SERVICE_NAME"

  [[ -L "$CURRENT_LINK" ]] || die "bootstrap $CURRENT_LINK using the VPS runbook"
  previous_release="$(readlink -f -- "$CURRENT_LINK")"
  [[ "$(dirname -- "$previous_release")" == "$RELEASES_DIR" && -x "$previous_release/venv/bin/uvicorn" ]] ||
    die "$CURRENT_LINK must reference an installed agent release in $RELEASES_DIR"

  case "$operation" in
    prepare) prepare_release "$RELEASES_DIR/$revision" "$revision" "$previous_release" ;;
    activate) activate_release "$RELEASES_DIR/$revision" "$revision" "$previous_release" ;;
  esac
}

main "$@"
