#!/usr/bin/env bash
set -Eeuo pipefail

IFS=$'\n\t'
umask 077

public_url=${1:-}
foodbox_root=${FOODBOX_ROOT:-"$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"}
state_dir="$foodbox_root/.deploy-state"
backup_dir="$foodbox_root/backups"
compose_file="$foodbox_root/docker-compose.yml"
caddy_file="$foodbox_root/deploy/Caddyfile"
deploy_env="$foodbox_root/.deploy.env"
previous_pointer="$state_dir/previous-release"
snapshot_helper="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)/db_snapshot.py"
restore_helper="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)/db_restore.py"
validate_helper="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)/db_validate.py"
target_started=false
verified_db_backup=
transaction_dir=
writer_lock="$foodbox_root/db/.writer.lock"
cutover_mode=stop-first
starting_app_service=
target_app_service=
locked_snapshot_pid=
locked_snapshot_output=
final_db_backup=
# Caddy health-checks upstreams every 3 seconds; one full interval lets it see
# the new standby before the old writer stops.
readonly CADDY_SETTLE_SECONDS=4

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

for required_file in \
  "$compose_file" \
  "$caddy_file" \
  "$deploy_env" \
  "$previous_pointer" \
  "$foodbox_root/.env" \
  "$snapshot_helper" \
  "$restore_helper" \
  "$validate_helper"; do
  if [[ ! -f $required_file ]]; then
    echo "Rollback state is incomplete: $required_file" >&2
    exit 20
  fi
done

if [[ ! -d $foodbox_root/db || ! -f $foodbox_root/db/db.json ]]; then
  echo "The production database directory or db.json is missing." >&2
  exit 20
fi
if ! command -v python3 >/dev/null || ! command -v docker >/dev/null || ! \
  command -v flock >/dev/null || ! command -v curl >/dev/null || ! sudo -n true; then
  echo "Docker, curl, flock, python3, and passwordless sudo are required." >&2
  exit 20
fi

mkdir -p "$backup_dir"
canonical_backup_dir=$(realpath "$backup_dir")
exec 9>"$state_dir/deploy.lock"
if ! flock -w 300 9; then
  echo "Another deployment still holds the deployment lock." >&2
  exit 20
fi

previous_generation=$(<"$previous_pointer")
if [[ ! $previous_generation =~ ^release-[A-Za-z0-9]+$ ]]; then
  echo "Rollback state points to an invalid release generation." >&2
  exit 20
fi
previous_dir="$state_dir/releases/$previous_generation"
for required_file in \
  "$previous_dir/docker-compose.yml" \
  "$previous_dir/Caddyfile" \
  "$previous_dir/deploy.env"; do
  if [[ ! -f $required_file ]]; then
    echo "The previous Go release is incomplete: $required_file" >&2
    exit 20
  fi
done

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

ensure_compose_images() {
  local -a compose=("$@")
  local images
  local image
  images=$("${compose[@]}" config --images) || return 1
  [[ -n $images ]] || return 1
  while IFS= read -r image; do
    [[ $image =~ ^[A-Za-z0-9][A-Za-z0-9._/:@-]*@sha256:[a-f0-9]{64}$ ]] || return 1
    if ! docker image inspect "$image" >/dev/null 2>&1 && ! docker pull "$image" >/dev/null; then
      return 1
    fi
  done <<<"$images"
}

compose_is_stopped() {
  local -a compose=("$@")
  local containers
  local container
  local running
  containers=$("${compose[@]}" ps --all --quiet) || return 1
  while IFS= read -r container; do
    [[ -n $container ]] || continue
    running=$(docker inspect --format '{{.State.Running}}' "$container") || return 1
    [[ $running == false ]] || return 1
  done <<<"$containers"
}

compose_file_uses_slots() {
  grep -Eq '^  app-blue:( |$)' "$1" && grep -Eq '^  app-green:( |$)' "$1"
}

app_service_names() {
  local -a compose=("$@")
  local services
  local service
  services=$("${compose[@]}" config --services) || return 1
  while IFS= read -r service; do
    if [[ $service =~ ^app(-blue|-green)?$ ]]; then
      printf '%s\n' "$service"
    fi
  done <<<"$services"
}

running_app_services() {
  local -a compose=("$@")
  local services
  local service
  local containers
  local container
  local running
  services=$(app_service_names "${compose[@]}") || return 1
  [[ -n $services ]] || return 1
  while IFS= read -r service; do
    containers=$("${compose[@]}" ps --all --quiet "$service") || return 1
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
  local -a compose=("$@")
  local services
  local running
  local -a app_services=()
  services=$(app_service_names "${compose[@]}") || return 1
  [[ -n $services ]] || return 1
  mapfile -t app_services <<<"$services"
  "${compose[@]}" stop --timeout 30 "${app_services[@]}" || return 1
  running=$(running_app_services "${compose[@]}") || return 1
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
  local -a compose=("$@")
  local attempt
  local logs
  for ((attempt = 0; attempt < 60; attempt++)); do
    logs=$("${compose[@]}" logs --no-log-prefix "$service" 2>/dev/null) || logs=
    if [[ $logs == *'"msg":"database writer lock acquired"'* ]]; then
      return 0
    fi
    sleep 0.5
  done
  echo "$service did not acquire the database writer lock." >&2
  return 1
}

start_release_writer() {
  local service=$1
  shift
  local -a compose=("$@")
  "${compose[@]}" up -d --no-deps --force-recreate --pull never --wait --wait-timeout 90 "$service" || return 1
  if compose_file_uses_slots "$compose_file"; then
    wait_for_writer_promotion "$service" "${compose[@]}" || return 1
  fi
}

# Caddy stays up across app swaps. Recreating it is left to Compose and only
# happens when its own service definition changes; the Caddyfile is applied
# with a graceful reload.
reconcile_caddy() {
  local -a compose=("$@")
  local attempt
  "${compose[@]}" up \
    -d --no-deps --pull never --wait --wait-timeout 60 caddy || return 1
  for ((attempt = 0; attempt < 10; attempt++)); do
    if "${compose[@]}" exec -T caddy \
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
# writer wins instead, the waiter times out and the rollback is recovered.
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
  [[ $status == 0 ]] && snapshot_is_valid "$final_db_backup"
}

cancel_locked_final_snapshot() {
  if [[ -n $locked_snapshot_pid ]]; then
    kill "$locked_snapshot_pid" 2>/dev/null || true
    wait "$locked_snapshot_pid" 2>/dev/null || true
    locked_snapshot_pid=
    rm -f "$locked_snapshot_output"
  fi
}

stop_compose_and_verify() {
  local -a compose=("$@")
  "${compose[@]}" stop --timeout 30 && compose_is_stopped "${compose[@]}"
}

probe_url() {
  local url=$1
  local expected=$2
  shift 2
  local body
  local status
  body=$(mktemp "$state_dir/probe.XXXXXX")
  status=$(curl --silent --show-error --output "$body" --write-out '%{http_code}' \
    --retry 12 --retry-delay 5 --retry-all-errors \
    --connect-timeout 5 --max-time 10 "$@" "$url") || {
    rm -f "$body"
    return 1
  }
  if [[ $status != 200 ]] || ! grep -Fq "$expected" "$body"; then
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
  local status
  body=$(mktemp "$state_dir/probe.XXXXXX")
  status=$(curl --silent --show-error --output "$body" --write-out '%{http_code}' \
    --retry 12 --retry-delay 5 --retry-all-errors \
    --connect-timeout 5 --max-time 10 "$@" "$url") || {
    rm -f "$body"
    return 1
  }
  if [[ $status != 200 ]] || ! python3 - "$contract" "$body" <<'PY'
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

release_is_healthy() {
  probe_json "https://${domain}/healthz" health --resolve "${domain}:443:127.0.0.1" &&
    probe_json "https://${domain}/api/menu" menu --resolve "${domain}:443:127.0.0.1" &&
    probe_url "https://${domain}/" '<div id="app">' --resolve "${domain}:443:127.0.0.1" &&
    probe_json "${public_url%/}/healthz" health &&
    probe_json "${public_url%/}/api/menu" menu &&
    probe_url "${public_url%/}/" '<div id="app">'
}

database_is_preserved() {
  sudo -n python3 "$validate_helper" "$verified_db_backup" "$foodbox_root/db"
}

database_matches_snapshot() {
  sudo -n python3 "$validate_helper" --exact "$verified_db_backup" "$foodbox_root/db"
}

snapshot_database() {
  sudo -n python3 "$snapshot_helper" "$foodbox_root/db" "$backup_dir" \
    "$(id -u)" "$(id -g)"
}

snapshot_is_valid() {
  local snapshot=$1
  local canonical_snapshot
  canonical_snapshot=$(realpath -m "$snapshot") || return 1
  [[ $snapshot == "$canonical_snapshot" ]] &&
    [[ $(dirname "$canonical_snapshot") == "$canonical_backup_dir" ]] &&
    [[ $(basename "$canonical_snapshot") =~ ^db-[0-9]{8}T[0-9]{6}Z-[0-9]+$ ]] &&
    [[ -f $canonical_snapshot/manifest.json ]] &&
    [[ -f $canonical_snapshot/data/db.json ]]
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
  if [[ $status != 200 ]] || ! sudo -n python3 - \
    "$verified_db_backup/data/db.json" "$foodbox_root/db/db.json" "$api_body" <<'PY'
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
        if not isinstance(date, list) or len(date) != 3 or any(type(item) is not int for item in date):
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

_, snapshot = load_database(snapshot_path)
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

install_release() {
  local release_dir=$1
  atomic_install "$release_dir/docker-compose.yml" "$compose_file" 600 &&
    atomic_install "$release_dir/Caddyfile" "$caddy_file" 600 &&
    atomic_install "$release_dir/deploy.env" "$deploy_env" 600
}

starting_compose=(
  docker compose --project-directory "$foodbox_root" --env-file "$deploy_env" -f "$compose_file"
)
target_compose=(
  docker compose --project-directory "$foodbox_root" --env-file "$previous_dir/deploy.env" \
    -f "$previous_dir/docker-compose.yml"
)

if compgen -G "$state_dir/transaction.*" >/dev/null || \
  compgen -G "$state_dir/rollback.*" >/dev/null; then
  echo "An unresolved deployment or rollback transaction exists; inspect production before manual rollback." >&2
  exit 20
fi

if ! "${starting_compose[@]}" config --quiet || ! "${target_compose[@]}" config --quiet; then
  echo "The starting or target Go Compose configuration is invalid." >&2
  exit 20
fi

echo "Ensuring every immutable image for the target and recovery releases is available."
if ! ensure_compose_images "${target_compose[@]}" || ! ensure_compose_images "${starting_compose[@]}"; then
  echo "A rollback or recovery image is mutable, unavailable, or could not be pulled." >&2
  exit 20
fi

if ! starting_running=$(running_app_services "${starting_compose[@]}"); then
  echo "The active application containers could not be inspected; rollback was not started." >&2
  exit 20
fi
if compose_file_uses_slots "$compose_file"; then
  starting_app_service=app-blue
  if [[ $starting_running == app-blue || $starting_running == app-green ]]; then
    starting_app_service=$starting_running
  fi
else
  starting_app_service=app
fi
if compose_file_uses_slots "$previous_dir/docker-compose.yml"; then
  target_app_service=app-blue
  if [[ $starting_app_service == app-blue ]]; then
    target_app_service=app-green
  fi
  # Overlap only between lock-aware slot releases with exactly one running
  # writer; anything else stops the writer first.
  if [[ $starting_app_service != app && $starting_running == "$starting_app_service" && \
    -f $writer_lock && ! -L $writer_lock ]]; then
    cutover_mode=overlap
  fi
else
  target_app_service=app
fi
echo "Rollback mode: $cutover_mode; target service: $target_app_service."

if ! verified_db_backup=$(snapshot_database); then
  echo "Could not create and verify a full database snapshot; rollback was not started." >&2
  exit 20
fi
if ! snapshot_is_valid "$verified_db_backup"; then
  echo "The database snapshot helper returned an invalid generation path." >&2
  exit 20
fi
echo "Verified database snapshot: $verified_db_backup"

transaction_dir=$(mktemp -d "$state_dir/rollback.XXXXXX")
preserve_transaction=false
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
    echo "The runtime outcome is known, but rollback transaction cleanup failed." >&2
    exit 11
  fi
  preserve_transaction=false
  exit "$outcome"
}
cleanup_safe_transaction_on_exit() {
  local status=$?
  trap - EXIT
  if [[ $preserve_transaction != true && -d $transaction_dir ]]; then
    if ! cleanup_transaction; then
      echo "Could not clear rollback transaction state." >&2
      exit 11
    fi
  fi
  exit "$status"
}
trap cleanup_safe_transaction_on_exit EXIT
install -m 600 "$compose_file" "$transaction_dir/docker-compose.yml"
install -m 600 "$caddy_file" "$transaction_dir/Caddyfile"
install -m 600 "$deploy_env" "$transaction_dir/deploy.env"

releases_dir="$state_dir/releases"
mkdir -p "$releases_dir"
next_state=$(mktemp -d "$releases_dir/.next.XXXXXX")
install -m 600 "$transaction_dir/docker-compose.yml" "$next_state/docker-compose.yml"
install -m 600 "$transaction_dir/Caddyfile" "$next_state/Caddyfile"
install -m 600 "$transaction_dir/deploy.env" "$next_state/deploy.env"
reciprocal_generation=$(basename "$next_state" | sed 's/^\.next\./release-/')
mv -T "$next_state" "$releases_dir/$reciprocal_generation"

protect_database_after_failed_restart() {
  local -a compose=("$@")
  if database_is_preserved; then
    return 0
  fi
  echo "CRITICAL: the restarted writer changed or lost data from the verified snapshot." >&2
  if ! stop_app_services_and_verify "${compose[@]}"; then
    echo "CRITICAL: the restarted writer could not be stopped before database recovery." >&2
    "${compose[@]}" ps >&2 || true
    return 1
  fi
  if ! sudo -n python3 "$restore_helper" "$verified_db_backup" "$foodbox_root/db" "$backup_dir" || \
    ! database_matches_snapshot; then
    echo "CRITICAL: the original verified snapshot could not be restored exactly." >&2
    return 1
  fi
  echo "The original database snapshot was restored exactly and the writer remains stopped." >&2
}

restore_starting_release() {
  cancel_locked_final_snapshot
  echo "The rollback failed; restoring the Go release that was active when it started." >&2

  if [[ $target_started == true ]]; then
    local -a failed_target=(
      docker compose --project-directory "$foodbox_root" --env-file "$deploy_env" -f "$compose_file"
    )
    # Caddy keeps running and holds requests while the app slots swap back.
    if ! stop_app_services_and_verify "${failed_target[@]}" && \
      ! stop_app_services_and_verify "${failed_target[@]}"; then
      echo "CRITICAL: the failed rollback target could not be stopped safely." >&2
      return 1
    fi
    if ! remove_retired_services "$transaction_dir/docker-compose.yml" "$transaction_dir/deploy.env" \
      "$compose_file" "$deploy_env"; then
      echo "Stopped containers of the failed rollback target's services were left in place." >&2
    fi
    target_started=false
  fi

  if ! database_is_preserved; then
    echo "Database integrity changed; restoring the complete verified snapshot." >&2
    if ! sudo -n python3 "$restore_helper" "$verified_db_backup" "$foodbox_root/db" "$backup_dir" || \
      ! database_matches_snapshot; then
      echo "CRITICAL: the verified database snapshot could not be restored safely." >&2
      return 1
    fi
  fi

  install_release "$transaction_dir" || return 1
  local -a recovery_compose=(
    docker compose --project-directory "$foodbox_root" --env-file "$deploy_env" -f "$compose_file"
  )
  if ! "${recovery_compose[@]}" config --quiet || \
    ! start_release_writer "$starting_app_service" "${recovery_compose[@]}" || \
    ! reconcile_caddy "${recovery_compose[@]}"; then
    echo "CRITICAL: the starting Go release did not restart." >&2
    "${recovery_compose[@]}" ps >&2 || true
    protect_database_after_failed_restart "${recovery_compose[@]}" || true
    return 1
  fi
  if ! release_is_healthy || ! database_is_preserved || ! database_and_api_are_consistent || \
    ! exactly_one_writer_is_running "${recovery_compose[@]}"; then
    echo "CRITICAL: the restored Go release failed health, API, or database checks." >&2
    "${recovery_compose[@]}" ps >&2 || true
    protect_database_after_failed_restart "${recovery_compose[@]}" || true
    return 1
  fi
  echo "The starting Go release was restored and verified." >&2
}

# Used while the starting writer still runs and holds db/.writer.lock: the
# target slot has only ever been a read-only standby, so removing it and
# restoring the configuration files is the whole recovery.
abort_before_switch() {
  cancel_locked_final_snapshot
  echo "The rollback failed before the cutover; the starting release kept the database writer lock." >&2
  local -a failed_target=(
    docker compose --project-directory "$foodbox_root" --env-file "$deploy_env" -f "$compose_file"
  )
  if ! "${failed_target[@]}" rm --stop --force "$target_app_service" && \
    ! "${failed_target[@]}" rm --stop --force "$target_app_service"; then
    echo "CRITICAL: the standby rollback target could not be removed." >&2
    return 1
  fi
  if service_is_running "$target_app_service" "${failed_target[@]}"; then
    echo "CRITICAL: the standby rollback target is still running." >&2
    return 1
  fi
  target_started=false
  install_release "$transaction_dir" || return 1
  local -a recovery_compose=(
    docker compose --project-directory "$foodbox_root" --env-file "$deploy_env" -f "$compose_file"
  )
  if ! "${recovery_compose[@]}" config --quiet || ! reconcile_caddy "${recovery_compose[@]}" || \
    ! release_is_healthy || ! database_is_preserved || ! database_and_api_are_consistent || \
    ! exactly_one_writer_is_running "${recovery_compose[@]}"; then
    echo "CRITICAL: the starting Go release failed verification after the aborted rollback." >&2
    "${recovery_compose[@]}" ps >&2 || true
    return 1
  fi
  echo "The starting Go release kept serving and was verified." >&2
}

restart_starting_after_snapshot_failure() {
  echo "The final stopped-state snapshot failed; restarting the unchanged Go release." >&2
  if ! start_release_writer "$starting_app_service" "${starting_compose[@]}"; then
    echo "CRITICAL: the unchanged Go release did not restart." >&2
    "${starting_compose[@]}" ps >&2 || true
    protect_database_after_failed_restart "${starting_compose[@]}" || true
    return 1
  fi
  if ! database_is_preserved; then
    protect_database_after_failed_restart "${starting_compose[@]}" || true
    return 1
  fi
  if ! release_is_healthy || ! database_is_preserved || ! database_and_api_are_consistent || \
    ! exactly_one_writer_is_running "${starting_compose[@]}"; then
    echo "CRITICAL: the restarted Go release failed health, API, database, or writer checks." >&2
    if ! stop_app_services_and_verify "${starting_compose[@]}"; then
      echo "CRITICAL: the unverified writer could not be stopped safely." >&2
      "${starting_compose[@]}" ps >&2 || true
      return 1
    fi
    protect_database_after_failed_restart "${starting_compose[@]}" || true
    "${starting_compose[@]}" ps >&2 || true
    return 1
  fi
  echo "The unchanged Go release was restarted and verified." >&2
}

active_target_compose=(
  docker compose --project-directory "$foodbox_root" --env-file "$deploy_env" -f "$compose_file"
)

target_is_healthy() {
  start_release_writer "$target_app_service" "${active_target_compose[@]}" &&
    reconcile_caddy "${active_target_compose[@]}" &&
    release_is_healthy && database_is_preserved && database_and_api_are_consistent &&
    exactly_one_writer_is_running "${active_target_compose[@]}"
}

if [[ $cutover_mode != overlap ]] && ! wait_outside_notification_window; then
  echo "The notification window could not be checked; rollback was not started." >&2
  exit 20
fi

rollback_ok=true
preserve_transaction=true
if [[ $cutover_mode == overlap ]]; then
  echo "Starting $target_app_service as a read-only standby beside $starting_app_service."
  target_started=true
  if ! install_release "$previous_dir" || ! "${active_target_compose[@]}" config --quiet || \
    ! "${active_target_compose[@]}" up \
      -d --no-deps --force-recreate --pull never --wait --wait-timeout 90 "$target_app_service" || \
    ! reconcile_caddy "${active_target_compose[@]}"; then
    if abort_before_switch; then
      finish_transaction_cleanup 10
    fi
    echo "Manual intervention is required on the production server." >&2
    exit 11
  fi
  sleep "$CADDY_SETTLE_SECONDS"
  if ! wait_outside_notification_window || ! writer_lock_is_present; then
    if abort_before_switch; then
      finish_transaction_cleanup 10
    fi
    echo "Manual intervention is required on the production server." >&2
    exit 11
  fi
  start_locked_final_snapshot
  sleep 1
  echo "Stopping $starting_app_service so $target_app_service takes over the database writer lock."
  if ! stop_app_service_and_verify "$starting_app_service" "${active_target_compose[@]}" && \
    ! stop_app_service_and_verify "$starting_app_service" "${active_target_compose[@]}"; then
    echo "The active writer could not be proven stopped." >&2
    if abort_before_switch; then
      finish_transaction_cleanup 10
    fi
    echo "Manual intervention is required on the production server." >&2
    exit 11
  fi
  if ! finish_locked_final_snapshot; then
    echo "The final writer-locked database snapshot failed." >&2
    rollback_ok=false
  else
    verified_db_backup=$final_db_backup
    echo "Verified final writer-locked database snapshot: $verified_db_backup"
    if ! wait_for_writer_promotion "$target_app_service" "${active_target_compose[@]}" || \
      ! release_is_healthy || ! database_is_preserved || ! database_and_api_are_consistent || \
      ! exactly_one_writer_is_running "${active_target_compose[@]}"; then
      rollback_ok=false
    fi
  fi
else
  echo "Stopping the active Go writer before starting the previous writer; Caddy keeps holding requests."
  if ! stop_app_services_and_verify "${starting_compose[@]}"; then
    echo "The first stop attempt did not prove that every starting app container stopped; retrying." >&2
    if ! stop_app_services_and_verify "${starting_compose[@]}"; then
      echo "CRITICAL: the active writer could not be proven stopped; no target was started." >&2
      exit 11
    fi
  fi

  if ! final_db_backup=$(snapshot_database) || ! snapshot_is_valid "$final_db_backup"; then
    if restart_starting_after_snapshot_failure; then
      finish_transaction_cleanup 10
    fi
    echo "Manual intervention is required on the production server." >&2
    exit 11
  fi
  verified_db_backup=$final_db_backup
  echo "Verified stopped-state database snapshot: $verified_db_backup"

  if ! install_release "$previous_dir"; then
    rollback_ok=false
  else
    target_started=true
    if ! "${active_target_compose[@]}" config --quiet || ! target_is_healthy; then
      rollback_ok=false
    fi
  fi
fi

if [[ $rollback_ok != true ]]; then
  if ! restore_starting_release; then
    echo "Manual intervention is required on the production server." >&2
    exit 11
  fi
  finish_transaction_cleanup 10
fi

retired_services_removed=true
if ! remove_retired_services "$compose_file" "$deploy_env" \
  "$transaction_dir/docker-compose.yml" "$transaction_dir/deploy.env"; then
  retired_services_removed=false
fi

next_pointer=$(mktemp "$state_dir/previous-release.XXXXXX")
printf '%s\n' "$reciprocal_generation" >"$next_pointer"
if ! mv -f "$next_pointer" "$previous_pointer"; then
  rm -f "$next_pointer"
  if ! restore_starting_release; then
    echo "Manual intervention is required on the production server." >&2
    exit 11
  fi
  finish_transaction_cleanup 10
fi

if ! cleanup_transaction; then
  echo "Rollback succeeded, but transaction cleanup failed." >&2
  exit 11
fi
preserve_transaction=false

if [[ $retired_services_removed != true ]]; then
  echo "The rollback target is live and verified, but containers of services it no longer defines could not be proven stopped and removed; manual inspection is required." >&2
  exit 11
fi

echo "Go rollback completed and passed public /healthz, /api/menu, and / checks."
