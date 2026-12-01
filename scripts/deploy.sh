#!/usr/bin/env bash
set -Eeuo pipefail

IFS=$'\n\t'
umask 077

image_ref=${1:-}
public_url=${2:-}
foodbox_root=${FOODBOX_ROOT:-"$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"}
incoming_dir=${3:-"$foodbox_root/.incoming"}
state_dir="$foodbox_root/.deploy-state"
backup_dir="$foodbox_root/backups"
preflight_backup_dir="$state_dir/preflight-backups"
compose_file="$foodbox_root/docker-compose.yml"
caddy_file="$foodbox_root/deploy/Caddyfile"
deploy_env="$foodbox_root/.deploy.env"
release_changed=false
db_integrity_failed=false
target_started=false
starting_stack_stopped=false
previous_is_go=false
verified_db_backup=
cutover_mode=legacy
starting_app_service=
target_app_service=app-blue
locked_snapshot_pid=
locked_snapshot_output=
final_db_backup=
writer_lock="$foodbox_root/db/.writer.lock"
# Caddy health-checks upstreams every 3 seconds; one full interval lets it see
# the new standby before the old writer stops.
readonly CADDY_SETTLE_SECONDS=4

if [[ ! $image_ref =~ ^ghcr\.io/[a-z0-9._/-]+@sha256:[a-f0-9]{64}$ ]]; then
  echo "The image must be an immutable GHCR sha256 digest." >&2
  exit 2
fi

if [[ ! $public_url =~ ^https://([A-Za-z0-9.-]+)/?$ ]]; then
  echo "The public URL must use standard HTTPS port 443 and contain no path." >&2
  exit 2
fi
domain=${BASH_REMATCH[1]}

if [[ ! $foodbox_root =~ ^/[A-Za-z0-9._-]+(/[A-Za-z0-9._-]+)+$ ]] || \
  [[ $(realpath -m -- "$foodbox_root") != "$foodbox_root" ]]; then
  echo "FOODBOX_ROOT must be a canonical absolute path with at least two components." >&2
  exit 2
fi

canonical_incoming=$(realpath -m "$incoming_dir")
job_bundle=${canonical_incoming#"$state_dir/jobs/"}
if [[ $canonical_incoming != "$foodbox_root"/.incoming/* ]] && \
  [[ ! $job_bundle =~ ^[A-Za-z0-9][A-Za-z0-9._-]{0,127}/bundle$ ]]; then
  echo "The staging directory must be inside $foodbox_root/.incoming." >&2
  exit 2
fi
incoming_dir=$canonical_incoming
snapshot_helper="$incoming_dir/scripts/db_snapshot.py"
restore_helper="$incoming_dir/scripts/db_restore.py"
validate_helper="$incoming_dir/scripts/db_validate.py"

if [[ ! -d $incoming_dir/deploy || -L $incoming_dir/deploy ]] || \
  [[ $(realpath -m "$incoming_dir/deploy") != "$incoming_dir/deploy" ]] || \
  [[ ! -d $incoming_dir/scripts || -L $incoming_dir/scripts ]] || \
  [[ $(realpath -m "$incoming_dir/scripts") != "$incoming_dir/scripts" ]]; then
  echo "The staging bundle contains an unsafe directory." >&2
  exit 2
fi

for required_file in \
  "$incoming_dir/docker-compose.yml" \
  "$incoming_dir/deploy/Caddyfile" \
  "$incoming_dir/scripts/deploy.sh" \
  "$incoming_dir/scripts/rollback.sh" \
  "$incoming_dir/scripts/job.sh" \
  "$incoming_dir/scripts/db_snapshot.py" \
  "$incoming_dir/scripts/db_restore.py" \
  "$incoming_dir/scripts/db_validate.py" \
  "$foodbox_root/.env"; do
  if [[ ! -f $required_file || -L $required_file ]]; then
    echo "Required deployment file is missing: $required_file" >&2
    exit 2
  fi
done

if [[ ! -d $foodbox_root/db || ! -f $foodbox_root/db/db.json ]]; then
  echo "The production database directory or db.json is missing; refusing to create empty state." >&2
  exit 20
fi

mkdir -p "$foodbox_root/deploy" "$foodbox_root/scripts" "$state_dir" "$backup_dir" \
  "$preflight_backup_dir"

atomic_install() {
  local source=$1
  local destination=$2
  local mode=$3
  local temporary
  temporary=$(mktemp "$(dirname "$destination")/.$(basename "$destination").XXXXXX")
  if ! install -m "$mode" "$source" "$temporary"; then
    rm -f "$temporary"
    return 1
  fi
  mv -f "$temporary" "$destination"
}

snapshot_database() {
  local destination=${1:-$backup_dir}
  sudo -n python3 "$snapshot_helper" "$foodbox_root/db" "$destination" \
    "$(id -u)" "$(id -g)"
}

restore_database_after_integrity_failure() {
  sudo -n python3 "$restore_helper" "$verified_db_backup" "$foodbox_root/db" "$backup_dir"
}

database_matches_snapshot() {
  sudo -n python3 "$validate_helper" --exact "$verified_db_backup" "$foodbox_root/db"
}

compose_is_stopped() {
  local -a compose_command=("$@")
  local services
  local service
  local containers
  local container
  local running
  services=$("${compose_command[@]}" config --services) || return 1
  [[ -n $services ]] || return 1
  while IFS= read -r service; do
    [[ -n $service ]] || continue
    containers=$("${compose_command[@]}" ps --all --quiet "$service") || return 1
    while IFS= read -r container; do
      [[ -n $container ]] || continue
      running=$(docker inspect --format '{{.State.Running}}' "$container") || return 1
      [[ $running == false ]] || return 1
    done <<<"$containers"
  done <<<"$services"
}

stop_compose_and_verify() {
  local -a compose_command=("$@")
  "${compose_command[@]}" stop --timeout 30 && compose_is_stopped "${compose_command[@]}"
}

compose_file_uses_slots() {
  grep -Eq '^  app-blue:( |$)' "$1" && grep -Eq '^  app-green:( |$)' "$1"
}

app_service_names() {
  local -a compose_command=("$@")
  local services
  local service
  services=$("${compose_command[@]}" config --services) || return 1
  while IFS= read -r service; do
    if [[ $service =~ ^app(-blue|-green)?$ ]]; then
      printf '%s\n' "$service"
    fi
  done <<<"$services"
}

running_app_services() {
  local -a compose_command=("$@")
  local services
  local service
  local containers
  local container
  local running
  services=$(app_service_names "${compose_command[@]}") || return 1
  [[ -n $services ]] || return 1
  while IFS= read -r service; do
    containers=$("${compose_command[@]}" ps --all --quiet "$service") || return 1
    while IFS= read -r container; do
      [[ -n $container ]] || continue
      running=$(docker inspect --format '{{.State.Running}}' "$container") || return 1
      if [[ $running == true ]]; then
        printf '%s\n' "$service"
      fi
    done <<<"$containers"
  done <<<"$services"
}

service_is_running() {
  local service=$1
  shift
  local running
  running=$(running_app_services "$@") || return 0
  [[ $'\n'$running$'\n' == *$'\n'"$service"$'\n'* ]]
}

exactly_one_writer_is_running() {
  local running
  running=$(running_app_services "$@") || return 1
  [[ -n $running && $running != *$'\n'* ]]
}

stop_app_services_and_verify() {
  local -a compose_command=("$@")
  local services
  local running
  local -a app_services=()
  services=$(app_service_names "${compose_command[@]}") || return 1
  [[ -n $services ]] || return 1
  mapfile -t app_services <<<"$services"
  "${compose_command[@]}" stop --timeout 30 "${app_services[@]}" || return 1
  running=$(running_app_services "${compose_command[@]}") || return 1
  [[ -z $running ]]
}

stop_app_service_and_verify() {
  local service=$1
  shift
  "$@" stop --timeout 30 "$service" && ! service_is_running "$service" "$@"
}

wait_for_writer_promotion() {
  local service=$1
  shift
  local -a compose_command=("$@")
  local attempt
  local logs
  for ((attempt = 0; attempt < 60; attempt++)); do
    logs=$("${compose_command[@]}" logs --no-log-prefix "$service" 2>/dev/null) || logs=
    if [[ $logs == *'"msg":"database writer lock acquired"'* ]]; then
      return 0
    fi
    sleep 0.5
  done
  echo "$service did not acquire the database writer lock." >&2
  return 1
}

# Caddy stays up across app swaps. Recreating it is left to Compose and only
# happens when its own service definition changes; the Caddyfile is applied
# with a graceful reload.
reconcile_caddy() {
  local -a compose_command=("$@")
  local attempt
  "${compose_command[@]}" up \
    -d --no-deps --pull never --wait --wait-timeout 60 caddy || return 1
  for ((attempt = 0; attempt < 10; attempt++)); do
    if "${compose_command[@]}" exec -T caddy \
      caddy reload --config /etc/caddy/Caddyfile --adapter caddyfile >/dev/null; then
      return 0
    fi
    sleep 1
  done
  echo "Caddy did not accept the release configuration." >&2
  return 1
}

# A writer started at or after 09:00 Asia/Seoul schedules its first Slack
# notification for the next day, and a writer stopped mid-send loses the
# message, so the writer never changes hands between 08:55 and 09:05.
readonly NOTIFICATION_WINDOW_START=$((8 * 3600 + 55 * 60))
readonly NOTIFICATION_WINDOW_END=$((9 * 3600 + 5 * 60))
wait_outside_notification_window() {
  local now
  local seconds
  while true; do
    now=$(date -u +%s) || return 1
    seconds=$(((now + 9 * 3600) % 86400))
    if ((seconds < NOTIFICATION_WINDOW_START || seconds >= NOTIFICATION_WINDOW_END)); then
      return 0
    fi
    echo "Waiting $((NOTIFICATION_WINDOW_END - seconds))s until 09:05 Asia/Seoul before the writer changes hands, so the 09:00 Slack notification is not skipped."
    sleep "$((NOTIFICATION_WINDOW_END - seconds))"
  done
}

# Containers of services that the active Compose file no longer defines are
# removed by name through the Compose file that defined them, and only once
# every one of them is proven stopped. Compose orphan removal is never used, so
# a slot the active file still defines is never removed implicitly.
remove_retired_services() {
  local -a active_compose=(
    docker compose --project-directory "$foodbox_root" --env-file "$2" -f "$1"
  )
  local -a retired_compose=(
    docker compose --project-directory "$foodbox_root" --env-file "$4" -f "$3"
  )
  local active_services
  local retired_services
  local service
  local containers
  local container
  local running
  local -a retired=()
  active_services=$("${active_compose[@]}" config --services) || return 1
  retired_services=$("${retired_compose[@]}" config --services) || return 1
  while IFS= read -r service; do
    if [[ -z $service || $'\n'$active_services$'\n' == *$'\n'"$service"$'\n'* ]]; then
      continue
    fi
    containers=$("${retired_compose[@]}" ps --all --quiet "$service") || return 1
    while IFS= read -r container; do
      [[ -n $container ]] || continue
      running=$(docker inspect --format '{{.State.Running}}' "$container") || return 1
      if [[ $running != false ]]; then
        echo "Retired service $service still has a running container." >&2
        return 1
      fi
    done <<<"$containers"
    retired+=("$service")
  done <<<"$retired_services"
  if ((${#retired[@]} > 0)); then
    echo "Removing stopped containers of retired services:" "${retired[@]}"
    "${retired_compose[@]}" rm --force "${retired[@]}" || return 1
  fi
}

# The old writer releases db/.writer.lock when it exits. A blocked flock waiter
# acquires it before the new standby's next one-second poll, so the snapshot
# contains every write of the old writer and none of the new one. If the new
# writer wins instead, the waiter times out and the cutover is recovered.
start_locked_final_snapshot() {
  locked_snapshot_output=$(mktemp "$state_dir/snapshot.XXXXXX")
  # The lock file is opened read-only: root must never create it, because a
  # root-owned 0600 lock file would keep the app UID from ever taking it.
  (
    trap - ERR
    # shellcheck disable=SC2016
    exec sudo -n bash -c 'exec 9<"$1" && flock --wait 60 9 && shift && exec "$@"' locked-snapshot \
      "$writer_lock" python3 "$snapshot_helper" "$foodbox_root/db" "$backup_dir" "$(id -u)" "$(id -g)"
  ) >"$locked_snapshot_output" &
  locked_snapshot_pid=$!
}

writer_lock_is_present() {
  if [[ -f $writer_lock && ! -L $writer_lock ]]; then
    return 0
  fi
  echo "The database writer lock file is missing; the final snapshot never creates it." >&2
  return 1
}

finish_locked_final_snapshot() {
  local status=0
  wait "$locked_snapshot_pid" || status=$?
  locked_snapshot_pid=
  final_db_backup=$(<"$locked_snapshot_output")
  rm -f "$locked_snapshot_output"
  [[ $status == 0 && $final_db_backup == "$backup_dir"/db-* && -f $final_db_backup/manifest.json ]]
}

cancel_locked_final_snapshot() {
  if [[ -n $locked_snapshot_pid ]]; then
    kill "$locked_snapshot_pid" 2>/dev/null || true
    wait "$locked_snapshot_pid" 2>/dev/null || true
    locked_snapshot_pid=
    rm -f "$locked_snapshot_output"
  fi
}

exec 9>"$state_dir/deploy.lock"
if ! flock -w 300 9; then
  echo "Another deployment still holds the deployment lock." >&2
  exit 20
fi

if compgen -G "$state_dir/transaction.*" >/dev/null || \
  compgen -G "$state_dir/rollback.*" >/dev/null; then
  echo "An unresolved deployment or rollback transaction exists; inspect production before deployment." >&2
  exit 20
fi

chmod 600 "$foodbox_root/.env"
transaction_dir=$(mktemp -d "$state_dir/transaction.XXXXXX")
preserve_transaction=false
cleanup_safe_transaction_on_exit() {
  local status=$?
  local cleanup_failed=false
  trap - EXIT
  if [[ $preserve_transaction != true && -d $transaction_dir ]]; then
    rm -f "$transaction_dir/docker-compose.yml" "$transaction_dir/Caddyfile" \
      "$transaction_dir/deploy.env" || cleanup_failed=true
    rmdir "$transaction_dir" || cleanup_failed=true
    if [[ $cleanup_failed == true ]]; then
      echo "Could not clear deployment transaction state." >&2
      exit 11
    fi
  fi
  exit "$status"
}
trap cleanup_safe_transaction_on_exit EXIT
before_compose=false
before_caddy=false
before_env=false

if [[ -f $compose_file ]]; then
  cp -p "$compose_file" "$transaction_dir/docker-compose.yml"
  before_compose=true
fi
if [[ -f $caddy_file ]]; then
  cp -p "$caddy_file" "$transaction_dir/Caddyfile"
  before_caddy=true
fi
if [[ -f $deploy_env ]]; then
  cp -p "$deploy_env" "$transaction_dir/deploy.env"
  before_env=true
fi

if [[ $before_compose != true ]]; then
  echo "The active production Compose file is missing; refusing a deployment without rollback state." >&2
  exit 20
fi
if [[ $before_env == true && $before_caddy != true ]]; then
  echo "The active Go release has no Caddy configuration; refusing to change it." >&2
  exit 20
fi
if [[ $before_env == true ]]; then
  previous_is_go=true
  current_compose=(
    docker compose --project-directory "$foodbox_root" --env-file "$deploy_env" -f "$compose_file"
  )
else
  current_compose=(
    docker compose --project-directory "$foodbox_root" --env-file "$foodbox_root/.env" -f "$compose_file"
  )
fi
if ! "${current_compose[@]}" config --quiet; then
  echo "The active production Compose configuration is invalid; the release was not changed." >&2
  exit 20
fi

restore_file() {
  local existed=$1
  local saved=$2
  local destination=$3

  if [[ $existed == true ]]; then
    atomic_install "$saved" "$destination" 600
  else
    rm -f "$destination"
  fi
}

restore_previous_release() {
  cancel_locked_final_snapshot
  if [[ $target_started == true && -f $deploy_env && -f $compose_file ]]; then
    local failed_compose=(
      docker compose --project-directory "$foodbox_root" --env-file "$deploy_env" -f "$compose_file"
    )
    if [[ $previous_is_go == true ]]; then
      # Caddy keeps running and holds requests while the app slots swap back.
      if ! stop_app_services_and_verify "${failed_compose[@]}" && \
        ! stop_app_services_and_verify "${failed_compose[@]}"; then
        echo "The failed release could not be stopped safely." >&2
        return 1
      fi
      if ! remove_retired_services "$transaction_dir/docker-compose.yml" "$transaction_dir/deploy.env" \
        "$compose_file" "$deploy_env"; then
        echo "Stopped containers of the failed release's services were left in place." >&2
      fi
    else
      if ! stop_compose_and_verify "${failed_compose[@]}"; then
        echo "The first target-stop attempt was not conclusive; retrying." >&2
      fi
      if ! compose_is_stopped "${failed_compose[@]}" && \
        ! stop_compose_and_verify "${failed_compose[@]}"; then
        echo "The failed release could not be stopped safely." >&2
        return 1
      fi
    fi
  elif [[ $starting_stack_stopped != true ]]; then
    if [[ $previous_is_go == true ]]; then
      if ! stop_app_services_and_verify "${current_compose[@]}"; then
        echo "The starting release could not be confirmed stopped; database recovery was not attempted." >&2
        return 1
      fi
    elif ! stop_compose_and_verify "${current_compose[@]}"; then
      echo "The starting release could not be confirmed stopped; database recovery was not attempted." >&2
      return 1
    fi
  fi
  if [[ $previous_is_go != true ]]; then
    db_integrity_failed=true
  elif ! database_is_preserved; then
    db_integrity_failed=true
  fi
  if [[ $db_integrity_failed == true ]]; then
    if ! restore_database_after_integrity_failure || ! database_matches_snapshot; then
      echo "The verified database snapshot could not be restored and validated safely." >&2
      return 1
    fi
  fi

  if [[ $previous_is_go != true ]]; then
    restore_file "$before_compose" "$transaction_dir/docker-compose.yml" "$compose_file" || return 1
    restore_file "$before_caddy" "$transaction_dir/Caddyfile" "$caddy_file" || return 1
    restore_file "$before_env" "$transaction_dir/deploy.env" "$deploy_env" || return 1
    if ! compose_is_stopped "${current_compose[@]}" || ! database_matches_snapshot; then
      echo "The first cutover recovery could not prove an exact stopped state." >&2
      return 1
    fi
    echo "The first Go cutover failed. The failed target is stopped, retry state and the database are protected, and the retired runtime will not be restarted." >&2
    return 2
  fi

  echo "Restoring the exact Go release that was active before this deployment." >&2
  restore_file "$before_compose" "$transaction_dir/docker-compose.yml" "$compose_file" || return 1
  restore_file "$before_caddy" "$transaction_dir/Caddyfile" "$caddy_file" || return 1
  restore_file "$before_env" "$transaction_dir/deploy.env" "$deploy_env" || return 1

  local recovery_ok=true
  local recovery_compose=(
    docker compose --project-directory "$foodbox_root" --env-file "$deploy_env" -f "$compose_file"
  )
  if ! "${recovery_compose[@]}" config --quiet; then
    recovery_ok=false
  elif ! ensure_compose_images_available "${recovery_compose[@]}"; then
    recovery_ok=false
  elif ! "${recovery_compose[@]}" up \
    -d --no-deps --force-recreate --pull never --wait --wait-timeout 90 "$starting_app_service"; then
    recovery_ok=false
  elif compose_file_uses_slots "$compose_file" && \
    ! wait_for_writer_promotion "$starting_app_service" "${recovery_compose[@]}"; then
    recovery_ok=false
  elif ! reconcile_caddy "${recovery_compose[@]}"; then
    recovery_ok=false
  elif ! go_release_is_healthy; then
    recovery_ok=false
  elif ! database_and_api_are_consistent; then
    recovery_ok=false
  elif ! exactly_one_writer_is_running "${recovery_compose[@]}"; then
    recovery_ok=false
  fi

  if [[ $recovery_ok != true ]]; then
    echo "CRITICAL: deployment failed and the previous release did not recover successfully." >&2
    "${recovery_compose[@]}" ps >&2 || true
    return 1
  fi

  echo "The previous Go release is running and passed disk, API, health, and UI checks." >&2
}

# Used while the starting writer still runs and holds db/.writer.lock: the new
# slot has only ever been a read-only standby, so removing it and restoring the
# configuration files is the whole recovery.
abort_before_switch() {
  cancel_locked_final_snapshot
  echo "Aborting before the cutover; the starting release kept the database writer lock." >&2
  local failed_compose=(
    docker compose --project-directory "$foodbox_root" --env-file "$deploy_env" -f "$compose_file"
  )
  if ! "${failed_compose[@]}" rm --stop --force "$target_app_service" && \
    ! "${failed_compose[@]}" rm --stop --force "$target_app_service"; then
    echo "The standby target could not be removed." >&2
    return 1
  fi
  if service_is_running "$target_app_service" "${failed_compose[@]}"; then
    echo "The standby target is still running." >&2
    return 1
  fi
  restore_file "$before_compose" "$transaction_dir/docker-compose.yml" "$compose_file" || return 1
  restore_file "$before_caddy" "$transaction_dir/Caddyfile" "$caddy_file" || return 1
  restore_file "$before_env" "$transaction_dir/deploy.env" "$deploy_env" || return 1
  local recovery_compose=(
    docker compose --project-directory "$foodbox_root" --env-file "$deploy_env" -f "$compose_file"
  )
  if ! "${recovery_compose[@]}" config --quiet || ! reconcile_caddy "${recovery_compose[@]}" || \
    ! go_release_is_healthy || ! database_is_preserved || ! database_and_api_are_consistent || \
    ! exactly_one_writer_is_running "${recovery_compose[@]}"; then
    echo "CRITICAL: the starting release failed verification after the aborted cutover." >&2
    "${recovery_compose[@]}" ps >&2 || true
    return 1
  fi
  echo "The starting Go release kept serving and passed disk, API, health, and UI checks." >&2
}
cleanup_transaction() {
  local failed=false
  rm -f "$transaction_dir/docker-compose.yml" "$transaction_dir/Caddyfile" \
    "$transaction_dir/deploy.env" || failed=true
  rmdir "$transaction_dir" || failed=true
  [[ $failed == false ]]
}

finish_transaction_cleanup() {
  local outcome=$1
  if ! cleanup_transaction; then
    echo "The runtime outcome is known, but deployment transaction cleanup failed." >&2
    exit 11
  fi
  preserve_transaction=false
  exit "$outcome"
}

cleanup_incoming_bundle() {
  [[ -d $incoming_dir/deploy && ! -L $incoming_dir/deploy ]] &&
    [[ $(realpath -m "$incoming_dir/deploy") == "$incoming_dir/deploy" ]] &&
    [[ -d $incoming_dir/scripts && ! -L $incoming_dir/scripts ]] &&
    [[ $(realpath -m "$incoming_dir/scripts") == "$incoming_dir/scripts" ]] || return 1
  rm -f \
    "$incoming_dir/docker-compose.yml" \
    "$incoming_dir/deploy/Caddyfile" \
    "$incoming_dir/scripts/deploy.sh" \
    "$incoming_dir/scripts/rollback.sh" \
    "$incoming_dir/scripts/job.sh" \
    "$incoming_dir/scripts/db_snapshot.py" \
    "$incoming_dir/scripts/db_restore.py" \
    "$incoming_dir/scripts/db_validate.py" || return 1
  rmdir "$incoming_dir/deploy" "$incoming_dir/scripts" "$incoming_dir"
}

probe_url() {
  local url=$1
  local expected=$2
  shift 2
  local body
  body=$(mktemp "$state_dir/probe.XXXXXX")
  if ! curl \
    --silent --show-error --output "$body" --write-out '%{http_code}' \
    --retry 12 --retry-delay 5 --retry-all-errors \
    --connect-timeout 5 --max-time 10 \
    "$@" "$url" | grep -qx '200'; then
    rm -f "$body"
    return 1
  fi
  if ! grep -Fq "$expected" "$body"; then
    rm -f "$body"
    return 1
  fi
  rm -f "$body"
}

probe_json() {
  local url=$1
  local contract=$2
  shift 2
  local body
  body=$(mktemp "$state_dir/probe.XXXXXX")
  if ! curl \
    --silent --show-error --output "$body" --write-out '%{http_code}' \
    --retry 12 --retry-delay 5 --retry-all-errors \
    --connect-timeout 5 --max-time 10 \
    "$@" "$url" | grep -qx '200'; then
    rm -f "$body"
    return 1
  fi
  if ! python3 - "$contract" "$body" <<'PY'
import json
import sys

contract, path = sys.argv[1:]
with open(path, encoding="utf-8") as response:
    value = json.load(response)
if not isinstance(value, dict) or set(value) != {"status", "error", "data"}:
    raise SystemExit(1)
if value["status"] != 200 or value["error"] is not None:
    raise SystemExit(1)
if contract == "health":
    health = value["data"]
    if not isinstance(health, dict) or health.get("ready") is not True or \
            not set(health) <= {"ready", "version"}:
        raise SystemExit(1)
elif contract == "menu":
    if not isinstance(value["data"], list):
        raise SystemExit(1)
else:
    raise SystemExit(1)
PY
  then
    rm -f "$body"
    return 1
  fi
  rm -f "$body"
}

go_release_is_healthy() {
  probe_json "https://${domain}/healthz" health --resolve "${domain}:443:127.0.0.1" &&
    probe_json "https://${domain}/api/menu" menu --resolve "${domain}:443:127.0.0.1" &&
    probe_url "https://${domain}/" '<div id="app">' --resolve "${domain}:443:127.0.0.1" &&
    probe_json "${public_url%/}/healthz" health &&
    probe_json "${public_url%/}/api/menu" menu &&
    probe_url "${public_url%/}/" '<div id="app">'
}

database_and_api_are_consistent() {
  local api_body
  local status
  api_body=$(mktemp "$state_dir/api.XXXXXX")
  status=$(curl --silent --show-error --output "$api_body" --write-out '%{http_code}' \
    --connect-timeout 5 --max-time 15 --resolve "${domain}:443:127.0.0.1" \
    "https://${domain}/api/menu") || {
    rm -f "$api_body"
    return 1
  }
  if [[ $status != 200 ]]; then
    rm -f "$api_body"
    return 1
  fi
  if ! sudo -n python3 - "$verified_db_backup/data/db.json" "$foodbox_root/db/db.json" "$api_body" <<'PY'
import datetime
import json
import sys

snapshot_path, current_path, api_path = sys.argv[1:]

def load_database(path):
    with open(path, encoding="utf-8") as database:
        rows = json.load(database)
    if not isinstance(rows, list):
        raise SystemExit(1)
    result = {}
    previous = None
    for row in rows:
        if not isinstance(row, dict) or set(row) != {"date", "menus", "valid"}:
            raise SystemExit(1)
        date = row["date"]
        if not isinstance(date, list) or len(date) != 3 or any(type(value) is not int for value in date):
            raise SystemExit(1)
        parsed = datetime.date(*date)
        if parsed in result or (previous is not None and parsed < previous):
            raise SystemExit(1)
        if row["menus"] is not None and (
                not isinstance(row["menus"], list) or
                any(not isinstance(item, str) for item in row["menus"])
        ):
            raise SystemExit(1)
        if type(row["valid"]) is not bool:
            raise SystemExit(1)
        result[parsed] = row
        previous = parsed
    return rows, result

snapshot_rows, snapshot = load_database(snapshot_path)
current_rows, current = load_database(current_path)
for date, row in snapshot.items():
    if current.get(date) != row:
        raise SystemExit(1)
with open(api_path, encoding="utf-8") as response:
    envelope = json.load(response)
if not isinstance(envelope, dict) or set(envelope) != {"status", "error", "data"}:
    raise SystemExit(1)
if envelope["status"] != 200 or envelope["error"] is not None or not isinstance(envelope["data"], list):
    raise SystemExit(1)
expected = [{
    "date": f'{row["date"][0]:04d}-{row["date"][1]:02d}-{row["date"][2]:02d}',
    "menus": row["menus"] if row["menus"] is not None else [],
    "isValid": row["valid"],
} for row in reversed(current_rows)]
data = envelope["data"]
# Releases with the Wednesday lunch plan add lunchPlan to every menu object;
# older releases omit it. Either shape is accepted, but not a mixture.
if any(not isinstance(item, dict) for item in data):
    raise SystemExit(1)
if len({"lunchPlan" in item for item in data}) > 1:
    raise SystemExit(1)
for item in data:
    plan = item.pop("lunchPlan", None)
    if plan is not None and (not isinstance(plan, str) or not plan or item.get("isValid") is not True):
        raise SystemExit(1)
if data != expected:
    raise SystemExit(1)
PY
  then
    rm -f "$api_body"
    return 1
  fi
  rm -f "$api_body"
}

database_is_preserved() {
  sudo -n python3 "$validate_helper" "$verified_db_backup" "$foodbox_root/db"
}

ensure_compose_images_available() {
  local -a compose_command=("$@")
  local images_output
  local image
  if ! images_output=$("${compose_command[@]}" config --images) || [[ -z $images_output ]]; then
    return 1
  fi
  while IFS= read -r image; do
    [[ -n $image ]] || continue
    if [[ ! $image =~ ^[A-Za-z0-9._/-]+:[A-Za-z0-9._-]+@sha256:[a-f0-9]{64}$ ]] && \
      [[ ! $image =~ ^ghcr\.io/[a-z0-9._/-]+@sha256:[a-f0-9]{64}$ ]]; then
      echo "Recovery image is not pinned by digest: $image" >&2
      return 1
    fi
    if ! docker image inspect "$image" >/dev/null 2>&1 && ! docker pull "$image" >/dev/null; then
      return 1
    fi
  done <<<"$images_output"
}

recover_or_exit() {
  local recovery_status
  trap - ERR
  if [[ $cutover_mode == overlap && $starting_stack_stopped != true ]]; then
    if abort_before_switch; then
      echo "Deployment failed before the cutover, and the starting release was verified healthy." >&2
      finish_transaction_cleanup 10
    fi
    echo "Manual intervention is required on the production server." >&2
    exit 11
  fi
  if restore_previous_release; then
    echo "Deployment failed, but the previous release was verified healthy." >&2
    finish_transaction_cleanup 10
  else
    recovery_status=$?
  fi
  if [[ $previous_is_go != true && $recovery_status == 2 ]]; then
    echo "The first Go cutover is safely stopped. Correct the failure and retry deployment." >&2
    finish_transaction_cleanup 12
  fi
  echo "Manual intervention is required on the production server." >&2
  exit 11
}

handle_unexpected_error() {
  local line_number=$1
  trap - ERR
  echo "Deployment command failed unexpectedly near line $line_number." >&2
  if [[ $release_changed == true ]]; then
    recover_or_exit
  fi
  if [[ $starting_stack_stopped == true ]]; then
    echo "The starting stack was stopped before transaction state became recoverable; manual inspection is required." >&2
    exit 11
  fi
  exit 20
}

trap 'handle_unexpected_error "$LINENO"' ERR

if ! command -v python3 >/dev/null; then
  echo "python3 is required for production response validation." >&2
  exit 20
fi
if ! sudo -n true; then
  echo "Passwordless sudo is required for atomic database integrity recovery." >&2
  exit 20
fi

if [[ $previous_is_go == true ]]; then
  echo "Verifying that every immutable image for the active Go release is recoverable."
  if ! ensure_compose_images_available "${current_compose[@]}"; then
    echo "The active Go release cannot be reproduced from immutable images; the release was not changed." >&2
    exit 20
  fi
fi

echo "Ensuring immutable application and Caddy images are available before changing the release."
if ! docker image inspect "$image_ref" >/dev/null 2>&1 && ! docker pull "$image_ref"; then
  echo "The immutable application image is unavailable locally and could not be pulled." >&2
  exit 20
fi

caddy_image=$(awk '$1 == "image:" && $2 ~ /^caddy:[^@]+@sha256:[a-f0-9]+$/ { print $2; exit }' \
  "$incoming_dir/docker-compose.yml")
if [[ ! $caddy_image =~ ^caddy:[A-Za-z0-9._-]+@sha256:[a-f0-9]{64}$ ]]; then
  echo "The staged Compose file has no immutable Caddy image." >&2
  exit 20
fi
if ! docker image inspect "$caddy_image" >/dev/null 2>&1 && ! docker pull "$caddy_image"; then
  echo "The immutable Caddy image is unavailable locally and could not be pulled." >&2
  exit 20
fi

if ! compose_file_uses_slots "$incoming_dir/docker-compose.yml"; then
  echo "The staged Compose file does not define the app-blue and app-green release slots." >&2
  exit 20
fi
if [[ $previous_is_go == true ]]; then
  cutover_mode=stop-first
  if ! starting_running=$(running_app_services "${current_compose[@]}"); then
    echo "The active application containers could not be inspected; the release was not changed." >&2
    exit 20
  fi
  if compose_file_uses_slots "$compose_file"; then
    starting_app_service=app-blue
    if [[ $starting_running == app-blue || $starting_running == app-green ]]; then
      starting_app_service=$starting_running
      # The lock file proves the running slot is a lock-aware writer, so a
      # standby can start beside it without a second writer.
      if [[ -f $writer_lock && ! -L $writer_lock ]]; then
        cutover_mode=overlap
      fi
    fi
    if [[ $starting_app_service == app-blue ]]; then
      target_app_service=app-green
    fi
  else
    starting_app_service=app
  fi
fi
echo "Cutover mode: $cutover_mode; target slot: $target_app_service."
if [[ $cutover_mode == overlap ]] && ! docker run --rm --network none --entrypoint /bin/sh \
  -v "$foodbox_root/db:/data" "$image_ref" -c 'test -w /data'; then
  echo "The new image cannot write to $foodbox_root/db; the active release was not changed." >&2
  exit 20
fi

if ! verified_db_backup=$(snapshot_database "$preflight_backup_dir"); then
  echo "Could not create and verify the pre-stop database snapshot; the active release was not changed." >&2
  exit 20
fi
if [[ $verified_db_backup != "$preflight_backup_dir"/db-* || \
  ! -f $verified_db_backup/manifest.json ]]; then
  echo "The database snapshot helper returned an invalid pre-stop generation path." >&2
  exit 20
fi
echo "Verified pre-stop database snapshot: $verified_db_backup"

rollback_generation=
if [[ $previous_is_go == true ]]; then
  releases_dir="$state_dir/releases"
  mkdir -p "$releases_dir"
  next_state=$(mktemp -d "$releases_dir/.next.XXXXXX")
  install -m 600 "$transaction_dir/docker-compose.yml" "$next_state/docker-compose.yml"
  install -m 600 "$transaction_dir/Caddyfile" "$next_state/Caddyfile"
  install -m 600 "$transaction_dir/deploy.env" "$next_state/deploy.env"
  printf 'go\n' >"$next_state/kind"
  chmod 600 "$next_state"/*
  rollback_generation=$(basename "$next_state" | sed 's/^\.next\./release-/')
  mv -T "$next_state" "$releases_dir/$rollback_generation"
fi

if [[ $before_env == true ]]; then
  starting_compose=(
    docker compose --project-directory "$foodbox_root" --env-file "$deploy_env" -f "$compose_file"
  )
else
  starting_compose=(
    docker compose --project-directory "$foodbox_root" --env-file "$foodbox_root/.env" -f "$compose_file"
  )
fi

if [[ $cutover_mode != overlap ]] && ! wait_outside_notification_window; then
  echo "The notification window could not be checked; the active release was not changed." >&2
  exit 20
fi

preserve_transaction=true
if [[ $cutover_mode != overlap ]]; then
  if [[ $cutover_mode == stop-first ]]; then
    echo "Stopping the current app writer before starting the new writer; Caddy keeps holding requests."
    if ! stop_app_services_and_verify "${starting_compose[@]}"; then
      echo "The first stop attempt did not prove that every starting app container stopped; retrying." >&2
      if ! stop_app_services_and_verify "${starting_compose[@]}"; then
        echo "The starting writer could not be confirmed stopped; manual intervention is required." >&2
        exit 11
      fi
    fi
  else
    echo "Stopping the current stack before changing database ownership or starting the new writer."
    if ! stop_compose_and_verify "${starting_compose[@]}"; then
      echo "The first stop attempt did not prove that every starting container stopped; retrying." >&2
      if ! stop_compose_and_verify "${starting_compose[@]}"; then
        echo "The starting writer could not be confirmed stopped; manual intervention is required." >&2
        exit 11
      fi
    fi
  fi
  starting_stack_stopped=true

  if ! final_db_backup=$(snapshot_database); then
    echo "The writer is stopped, but the final database snapshot failed; manual intervention is required." >&2
    exit 11
  fi
  if [[ $final_db_backup != "$backup_dir"/db-* || ! -f $final_db_backup/manifest.json ]]; then
    echo "The writer is stopped, but the snapshot helper returned an invalid final generation path." >&2
    exit 11
  fi
  verified_db_backup=$final_db_backup
  echo "Verified final stopped-writer database snapshot: $verified_db_backup"
fi
release_changed=true

if [[ $cutover_mode != overlap ]]; then
  if ! docker run --rm --network none --entrypoint /bin/sh \
    -v "$foodbox_root/db:/data" "$image_ref" -c 'test -w /data'; then
    echo "Migrating the database bind mount to the non-root app UID/GID 10001."
    docker run --rm --network none --user 0 --entrypoint /bin/sh \
      -v "$foodbox_root/db:/data" "$image_ref" -c 'chown -R 10001:10001 /data'
  fi

  if ! docker run --rm --network none --entrypoint /bin/sh \
    -v "$foodbox_root/db:/data" "$image_ref" -c 'test -w /data'; then
    echo "The app user still cannot write to $foodbox_root/db after ownership migration." >&2
    recover_or_exit
  fi
fi

atomic_install "$incoming_dir/docker-compose.yml" "$compose_file" 600
atomic_install "$incoming_dir/deploy/Caddyfile" "$caddy_file" 600
atomic_install "$incoming_dir/scripts/deploy.sh" "$foodbox_root/scripts/deploy.sh" 700
atomic_install "$incoming_dir/scripts/rollback.sh" "$foodbox_root/scripts/rollback.sh" 700
atomic_install "$incoming_dir/scripts/job.sh" "$foodbox_root/scripts/job.sh" 700
atomic_install "$incoming_dir/scripts/db_snapshot.py" "$foodbox_root/scripts/db_snapshot.py" 700
atomic_install "$incoming_dir/scripts/db_restore.py" "$foodbox_root/scripts/db_restore.py" 700
atomic_install "$incoming_dir/scripts/db_validate.py" "$foodbox_root/scripts/db_validate.py" 700

next_env=$(mktemp "$foodbox_root/.deploy.env.XXXXXX")
printf 'FOODBOX_IMAGE=%s\nDOMAIN=%s\n' "$image_ref" "$domain" >"$next_env"
chmod 600 "$next_env"
mv -f "$next_env" "$deploy_env"

compose=(docker compose --project-directory "$foodbox_root" --env-file "$deploy_env" -f "$compose_file")

if ! "${compose[@]}" config --quiet; then
  recover_or_exit
fi

deployment_ok=true
target_started=true
if [[ $cutover_mode == overlap ]]; then
  echo "Starting $target_app_service as a read-only standby beside $starting_app_service."
  if ! "${compose[@]}" up \
    -d --no-deps --force-recreate --pull never --wait --wait-timeout 90 "$target_app_service" || \
    ! reconcile_caddy "${compose[@]}"; then
    echo "The standby target did not become ready behind Caddy." >&2
    recover_or_exit
  fi
  sleep "$CADDY_SETTLE_SECONDS"
  if ! wait_outside_notification_window || ! writer_lock_is_present; then
    recover_or_exit
  fi
  start_locked_final_snapshot
  sleep 1
  echo "Stopping $starting_app_service so $target_app_service takes over the database writer lock."
  if ! stop_app_service_and_verify "$starting_app_service" "${compose[@]}" && \
    ! stop_app_service_and_verify "$starting_app_service" "${compose[@]}"; then
    echo "The starting writer could not be confirmed stopped." >&2
    recover_or_exit
  fi
  starting_stack_stopped=true
  if ! finish_locked_final_snapshot; then
    echo "The final writer-locked database snapshot failed." >&2
    recover_or_exit
  fi
  verified_db_backup=$final_db_backup
  echo "Verified final writer-locked database snapshot: $verified_db_backup"
elif ! reconcile_caddy "${compose[@]}" || ! "${compose[@]}" up \
  -d --no-deps --force-recreate --pull never --wait --wait-timeout 90 "$target_app_service"; then
  deployment_ok=false
fi

if [[ $deployment_ok == true ]] && ! wait_for_writer_promotion "$target_app_service" "${compose[@]}"; then
  deployment_ok=false
fi

if ! database_is_preserved; then
  echo "The new release changed or invalidated preserved database records." >&2
  db_integrity_failed=true
  deployment_ok=false
fi

if [[ $deployment_ok == true ]] && ! go_release_is_healthy; then
  deployment_ok=false
fi

if [[ $deployment_ok == true ]] && ! database_and_api_are_consistent; then
  echo "Database preservation or API parity validation failed." >&2
  deployment_ok=false
fi

if [[ $deployment_ok == true ]] && ! exactly_one_writer_is_running "${compose[@]}"; then
  echo "The new release does not have exactly one running database writer." >&2
  deployment_ok=false
fi

if [[ $deployment_ok != true ]]; then
  "${compose[@]}" ps >&2 || true
  "${compose[@]}" logs --tail 100 >&2 || true
  recover_or_exit
fi

retired_env="$foodbox_root/.env"
if [[ $before_env == true ]]; then
  retired_env="$transaction_dir/deploy.env"
fi
retired_services_removed=true
if ! remove_retired_services "$compose_file" "$deploy_env" \
  "$transaction_dir/docker-compose.yml" "$retired_env"; then
  retired_services_removed=false
fi

if [[ -n $rollback_generation ]]; then
  next_pointer=$(mktemp "$state_dir/previous-release.XXXXXX")
  printf '%s\n' "$rollback_generation" >"$next_pointer"
  mv -f "$next_pointer" "$state_dir/previous-release"
else
  rm -f "$state_dir/previous-release"
fi

release_changed=false
trap - ERR

if ! cleanup_transaction; then
  echo "Deployment succeeded, but transaction cleanup failed." >&2
  exit 11
fi
preserve_transaction=false
if ! cleanup_incoming_bundle; then
  echo "Deployment succeeded, but the operation-owned bundle could not be cleared." >&2
  exit 11
fi

if [[ $retired_services_removed != true ]]; then
  echo "The release is live and verified, but containers of services it no longer defines could not be proven stopped and removed; manual inspection is required." >&2
  exit 11
fi

echo "Deployment completed and passed public /healthz, /api/menu, and / checks."
