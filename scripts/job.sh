#!/usr/bin/env bash
set -Eeuo pipefail

IFS=$'\n\t'
umask 077

command_name=${1:-}
job_id=${2:-}
foodbox_root=${FOODBOX_ROOT:-"$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"}
state_dir="$foodbox_root/.deploy-state"
jobs_dir="$state_dir/jobs"

# Retention runs only after a successful deployment or rollback.
readonly KEEP_DATABASE_BACKUPS=5
readonly KEEP_PREFLIGHT_BACKUPS=5
readonly KEEP_FINISHED_JOBS=10

if [[ ! $foodbox_root =~ ^/[A-Za-z0-9._-]+(/[A-Za-z0-9._-]+)+$ ]] || \
  [[ $(realpath -m -- "$foodbox_root") != "$foodbox_root" ]]; then
  echo "FOODBOX_ROOT must be a canonical absolute path with at least two components." >&2
  exit 2
fi

if [[ ! $job_id =~ ^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$ ]]; then
  echo "The deployment job ID is invalid." >&2
  exit 2
fi

job_dir="$jobs_dir/$job_id"
status_file="$job_dir/status"
pid_file="$job_dir/pid"
log_file="$job_dir/output.log"
signature_file="$job_dir/request.sha256"
launch_marker="$job_dir/launching"
status_lock="$job_dir/status.lock"

write_status() {
  local value=$1
  local temporary
  temporary=$(mktemp "$job_dir/status.XXXXXX")
  printf '%s\n' "$value" >"$temporary"
  mv -f "$temporary" "$status_file"
}

lock_status() {
  exec 7>"$status_lock"
  flock -w 15 7
}

hash_request() {
  printf '%s\0' "$@" | sha256sum | awk '{print $1}'
}

process_is_our_job() {
  local process_id=$1
  [[ $process_id =~ ^[0-9]+$ ]] || return 1
  kill -0 "$process_id" 2>/dev/null || return 1
  [[ -r /proc/$process_id/cmdline ]] || return 1
  tr '\0' '\n' <"/proc/$process_id/cmdline" | grep -Fxq "$job_id"
}

validate_staged_deploy_dir() {
  local staged_dir=$1
  local canonical_stage
  canonical_stage=$(realpath -m "$staged_dir") || return 1
  [[ $staged_dir == "$canonical_stage" ]] &&
    [[ $(dirname "$canonical_stage") == "$foodbox_root/.incoming" ]] &&
    [[ $(basename "$canonical_stage") =~ ^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$ ]] &&
    [[ -d $staged_dir/deploy && ! -L $staged_dir/deploy ]] &&
    [[ $(realpath -m "$staged_dir/deploy") == "$staged_dir/deploy" ]] &&
    [[ -d $staged_dir/scripts && ! -L $staged_dir/scripts ]] &&
    [[ $(realpath -m "$staged_dir/scripts") == "$staged_dir/scripts" ]]
}

cleanup_staged_deploy_dir() {
  local staged_dir=$1
  validate_staged_deploy_dir "$staged_dir" || return 1
  rm -f \
    "$staged_dir/docker-compose.yml" \
    "$staged_dir/deploy/Caddyfile" \
    "$staged_dir/scripts/deploy.sh" \
    "$staged_dir/scripts/rollback.sh" \
    "$staged_dir/scripts/job.sh" \
    "$staged_dir/scripts/db_snapshot.py" \
    "$staged_dir/scripts/db_restore.py" \
    "$staged_dir/scripts/db_validate.py" || return 1
  rmdir "$staged_dir/deploy" "$staged_dir/scripts" "$staged_dir"
}

remove_oldest_directories() {
  local directory=$1
  local pattern=$2
  local keep=$3
  local listing
  local entry
  local index=0
  [[ -d $directory && ! -L $directory ]] || return 0
  listing=$(find "$directory" -mindepth 1 -maxdepth 1 -type d -name "$pattern" -printf '%f\n' |
    LC_ALL=C sort -r) || return 1
  while IFS= read -r entry; do
    [[ -n $entry ]] || continue
    index=$((index + 1))
    if ((index > keep)); then
      rm -rf -- "${directory:?}/$entry" || echo "Retention could not remove $directory/$entry." >&2
    fi
  done <<<"$listing"
}

remove_old_finished_jobs() {
  local listing
  local entry
  local index=0
  [[ -d $jobs_dir && ! -L $jobs_dir ]] || return 0
  listing=$(find "$jobs_dir" -mindepth 2 -maxdepth 2 -type f -name status -printf '%T@ %h\n' |
    LC_ALL=C sort -rn) || return 1
  while IFS= read -r entry; do
    entry=${entry#* }
    [[ -n $entry && $entry != "$job_dir" ]] || continue
    [[ $(dirname "$entry") == "$jobs_dir" ]] || continue
    index=$((index + 1))
    if ((index > KEEP_FINISHED_JOBS)); then
      rm -rf -- "$entry" || echo "Retention could not remove $entry." >&2
    fi
  done <<<"$listing"
}

remove_unreferenced_releases() {
  local releases_dir="$state_dir/releases"
  local pointer
  local entry
  [[ -d $releases_dir && -f $state_dir/previous-release ]] || return 0
  pointer=$(<"$state_dir/previous-release")
  [[ $pointer =~ ^release-[A-Za-z0-9]+$ && -d $releases_dir/$pointer ]] || return 1
  for entry in "$releases_dir"/release-*; do
    [[ -d $entry && ! -L $entry && $(basename "$entry") != "$pointer" ]] || continue
    rm -rf -- "$entry" || echo "Retention could not remove $entry." >&2
  done
}

release_image_reference() {
  local line
  [[ -f $1 ]] || return 1
  line=$(grep -m 1 '^FOODBOX_IMAGE=' "$1") || return 1
  printf '%s\n' "${line#FOODBOX_IMAGE=}"
}

compose_caddy_image() {
  [[ -f $1 ]] || return 1
  awk '$1 == "image:" && $2 ~ /^caddy:[^@]+@sha256:[a-f0-9]+$/ { print $2; exit }' "$1"
}

# Digest-only pulls have no tag and look dangling, so `docker image prune`
# would delete rollback images. Only foodbox and Caddy images are considered,
# each is removed explicitly by ID, and anything the current release, the
# previous release, or any container references is kept.
remove_unreferenced_release_images() {
  local current_image
  local previous_image
  local repository
  local generation
  local reference
  local identifier
  local output
  local container
  local names
  local name
  local owned
  local protected
  local -a references=()
  local -A keep=()

  current_image=$(release_image_reference "$foodbox_root/.deploy.env") || return 1
  [[ $current_image =~ ^(ghcr\.io/[a-z0-9._/-]+)@sha256:[a-f0-9]{64}$ ]] || return 1
  repository=${BASH_REMATCH[1]}
  references+=("$current_image")
  if reference=$(compose_caddy_image "$foodbox_root/docker-compose.yml") && [[ -n $reference ]]; then
    references+=("$reference")
  fi
  if [[ -f $state_dir/previous-release ]]; then
    generation=$(<"$state_dir/previous-release")
    [[ $generation =~ ^release-[A-Za-z0-9]+$ ]] || return 1
    previous_image=$(release_image_reference "$state_dir/releases/$generation/deploy.env") || return 1
    [[ $previous_image =~ ^ghcr\.io/[a-z0-9._/-]+@sha256:[a-f0-9]{64}$ ]] || return 1
    references+=("$previous_image")
    if reference=$(compose_caddy_image "$state_dir/releases/$generation/docker-compose.yml") &&
      [[ -n $reference ]]; then
      references+=("$reference")
    fi
  fi

  identifier=$(docker image inspect --format '{{.Id}}' "$current_image") || return 1
  [[ -n $identifier ]] || return 1
  keep[$identifier]=1
  for reference in "${references[@]}"; do
    if identifier=$(docker image inspect --format '{{.Id}}' "$reference" 2>/dev/null) &&
      [[ -n $identifier ]]; then
      keep[$identifier]=1
    fi
  done
  output=$(docker ps --all --quiet --no-trunc) || return 1
  while IFS= read -r container; do
    [[ -n $container ]] || continue
    identifier=$(docker inspect --format '{{.Image}}' "$container") || return 1
    [[ -n $identifier ]] || return 1
    keep[$identifier]=1
  done <<<"$output"

  output=$(docker image ls --all --quiet --no-trunc) || return 1
  output=$(LC_ALL=C sort -u <<<"$output")
  while IFS= read -r identifier; do
    [[ -n $identifier && -z ${keep[$identifier]:-} ]] || continue
    names=$(docker image inspect \
      --format '{{range .RepoDigests}}{{println .}}{{end}}{{range .RepoTags}}{{println .}}{{end}}' \
      "$identifier") || continue
    owned=false
    protected=false
    while IFS= read -r name; do
      [[ -n $name ]] || continue
      case $name in
        "$repository"@* | "$repository":* | caddy@* | caddy:* | docker.io/library/caddy@* | docker.io/library/caddy:*)
          owned=true
          ;;
      esac
      for reference in "${references[@]}"; do
        if [[ $name == *"@${reference##*@}" ]]; then
          protected=true
        fi
      done
    done <<<"$names"
    if [[ $owned == true && $protected != true ]]; then
      if docker image rm "$identifier" >/dev/null; then
        echo "Removed unreferenced release image $identifier."
      else
        echo "Retention kept image $identifier because Docker refused to remove it." >&2
      fi
    fi
  done <<<"$output"
}

remove_dangling_anonymous_volumes() {
  local output
  local volume
  output=$(docker volume ls --quiet --filter dangling=true) || return 1
  while IFS= read -r volume; do
    [[ $volume =~ ^[a-f0-9]{64}$ ]] || continue
    docker volume rm "$volume" >/dev/null || echo "Retention could not remove volume $volume." >&2
  done <<<"$output"
}

apply_retention() {
  exec 5>"$state_dir/deploy.lock"
  if ! flock -w 300 5; then
    echo "Retention skipped because another deployment holds the deployment lock." >&2
    return 1
  fi
  remove_oldest_directories "$foodbox_root/backups" 'db-*' "$KEEP_DATABASE_BACKUPS" ||
    echo "Database backup retention did not complete." >&2
  remove_oldest_directories "$state_dir/preflight-backups" 'db-*' "$KEEP_PREFLIGHT_BACKUPS" ||
    echo "Preflight backup retention did not complete." >&2
  remove_unreferenced_releases || echo "Release state retention did not complete." >&2
  remove_old_finished_jobs || echo "Deployment job retention did not complete." >&2
  remove_unreferenced_release_images || echo "Image retention was skipped." >&2
  remove_dangling_anonymous_volumes || echo "Volume retention did not complete." >&2
  exec 5>&-
}

launch_job() {
  local job_pid
  local temporary_pid
  exec 8>"$job_dir/launch.lock"
  flock -w 15 8
  if [[ -f $status_file ]]; then
    echo "Deployment job $job_id has already completed."
    return 0
  fi
  if [[ -f $pid_file ]]; then
    job_pid=$(<"$pid_file")
    if process_is_our_job "$job_pid"; then
      echo "Deployment job $job_id is already running."
      return 0
    fi
    echo "Deployment job $job_id stopped without recording a result." >&2
    if lock_status; then
      if [[ ! -f $status_file ]]; then
        write_status 21
      fi
    fi
    return 0
  fi

  if [[ -f $launch_marker ]]; then
    echo "Deployment job $job_id has an indeterminate launch state." >&2
    if lock_status; then
      if [[ ! -f $status_file ]]; then
        write_status 21
      fi
    fi
    return 0
  fi

  printf 'launching\n' >"$launch_marker"
  nohup env FOODBOX_ROOT="$foodbox_root" \
    bash "$job_dir/job.sh" run "$job_id" \
    </dev/null >>"$log_file" 2>&1 8>&- &
  job_pid=$!
  temporary_pid=$(mktemp "$job_dir/pid.XXXXXX")
  printf '%s\n' "$job_pid" >"$temporary_pid"
  mv -f "$temporary_pid" "$pid_file"
  echo "Started deployment job $job_id with PID $job_pid."
}

case "$command_name" in
  start)
    operation=${3:-}
    shift 3
    mkdir -p "$jobs_dir"

    temporary_dir=$(mktemp -d "$jobs_dir/.job.XXXXXX")
    install -m 700 "$0" "$temporary_dir/job.sh"
    mkdir "$temporary_dir/bundle"

    case "$operation" in
      deploy)
        image_ref=${1:-}
        public_url=${2:-}
        staged_dir=${3:-}
        if [[ ! $image_ref =~ ^ghcr\.io/[a-z0-9._/-]+@sha256:[a-f0-9]{64}$ ]] ||
          [[ ! $public_url =~ ^https://[A-Za-z0-9.-]+/?$ ]] ||
          ! validate_staged_deploy_dir "$staged_dir"; then
          rm -rf "$temporary_dir"
          echo "The deployment job arguments are invalid." >&2
          exit 2
        fi
        for relative_path in \
          docker-compose.yml deploy/Caddyfile scripts/deploy.sh scripts/rollback.sh scripts/job.sh \
          scripts/db_snapshot.py scripts/db_restore.py scripts/db_validate.py; do
          if [[ ! -f $staged_dir/$relative_path || -L $staged_dir/$relative_path ]]; then
            rm -rf "$temporary_dir"
            echo "The staged deployment bundle is incomplete." >&2
            exit 2
          fi
        done
        mkdir -p "$temporary_dir/bundle/deploy" "$temporary_dir/bundle/scripts"
        install -m 600 "$staged_dir/docker-compose.yml" "$temporary_dir/bundle/docker-compose.yml"
        install -m 600 "$staged_dir/deploy/Caddyfile" "$temporary_dir/bundle/deploy/Caddyfile"
        install -m 700 "$staged_dir/scripts/deploy.sh" "$temporary_dir/bundle/scripts/deploy.sh"
        install -m 700 "$staged_dir/scripts/rollback.sh" "$temporary_dir/bundle/scripts/rollback.sh"
        install -m 700 "$staged_dir/scripts/job.sh" "$temporary_dir/bundle/scripts/job.sh"
        install -m 700 "$staged_dir/scripts/db_snapshot.py" "$temporary_dir/bundle/scripts/db_snapshot.py"
        install -m 700 "$staged_dir/scripts/db_restore.py" "$temporary_dir/bundle/scripts/db_restore.py"
        install -m 700 "$staged_dir/scripts/db_validate.py" "$temporary_dir/bundle/scripts/db_validate.py"
        bundle_digest=$(sha256sum "$temporary_dir/bundle/docker-compose.yml" \
          "$temporary_dir/bundle/deploy/Caddyfile" "$temporary_dir/bundle/scripts/"*.sh \
          "$temporary_dir/bundle/scripts/"*.py | awk '{print $1}')
        request_signature=$(hash_request "$operation" "$image_ref" "$public_url" "$bundle_digest")
        printf '%s\n' "$image_ref" >"$temporary_dir/image-ref"
        printf '%s\n' "$public_url" >"$temporary_dir/public-url"
        ;;
      rollback)
        public_url=${1:-}
        runner=${2:-"$foodbox_root/scripts/rollback.sh"}
        if [[ ! $public_url =~ ^https://[A-Za-z0-9.-]+/?$ ]] || [[ ! -f $runner ]]; then
          rm -rf "$temporary_dir"
          echo "The rollback job arguments are invalid." >&2
          exit 2
        fi
        install -m 700 "$runner" "$temporary_dir/bundle/rollback.sh"
        if [[ ! -f $foodbox_root/scripts/db_snapshot.py || ! -f $foodbox_root/scripts/db_restore.py || \
          ! -f $foodbox_root/scripts/db_validate.py ]]; then
          rm -rf "$temporary_dir"
          echo "The database snapshot helper is missing." >&2
          exit 2
        fi
        install -m 700 "$foodbox_root/scripts/db_snapshot.py" "$temporary_dir/bundle/db_snapshot.py"
        install -m 700 "$foodbox_root/scripts/db_restore.py" "$temporary_dir/bundle/db_restore.py"
        install -m 700 "$foodbox_root/scripts/db_validate.py" "$temporary_dir/bundle/db_validate.py"
        runner_digest=$(sha256sum "$temporary_dir/bundle/rollback.sh" | awk '{print $1}')
        snapshot_digest=$(sha256sum "$temporary_dir/bundle/db_snapshot.py" | awk '{print $1}')
        restore_digest=$(sha256sum "$temporary_dir/bundle/db_restore.py" | awk '{print $1}')
        validate_digest=$(sha256sum "$temporary_dir/bundle/db_validate.py" | awk '{print $1}')
        request_signature=$(hash_request "$operation" "$public_url" "$runner_digest" \
          "$snapshot_digest" "$restore_digest" "$validate_digest")
        printf '%s\n' "$public_url" >"$temporary_dir/public-url"
        ;;
      *)
        rm -rf "$temporary_dir"
        echo "The deployment job operation is invalid." >&2
        exit 2
        ;;
    esac
    printf '%s\n' "$operation" >"$temporary_dir/operation"
    printf '%s\n' "$request_signature" >"$temporary_dir/request.sha256"
    : >"$temporary_dir/output.log"

    if ! mv -T "$temporary_dir" "$job_dir" 2>/dev/null; then
      rm -rf "$temporary_dir"
      if [[ ! -f $signature_file ]] || [[ $(<"$signature_file") != "$request_signature" ]]; then
        echo "Job ID $job_id already belongs to a different request." >&2
        exit 2
      fi
      if [[ $operation == deploy ]] && ! cleanup_staged_deploy_dir "$staged_dir"; then
        echo "The duplicate operation-owned staging directory could not be cleared safely." >&2
        exit 11
      fi
      echo "Deployment job $job_id already exists; reattaching."
      launch_job
      exit 0
    fi

    if [[ $operation == deploy ]] && ! cleanup_staged_deploy_dir "$staged_dir"; then
      echo "The operation-owned staging directory could not be cleared safely." >&2
      exit 11
    fi

    launch_job
    ;;

  run)
    operation=$(<"$job_dir/operation")
    result=2
    rm -f "$launch_marker"
    # Invoked by the EXIT trap below.
    # shellcheck disable=SC2317,SC2329
    finish_job() {
      local shell_status=$?
      if [[ -f $status_file ]] || ! lock_status; then
        return
      fi
      if [[ ! -f $status_file ]]; then
        if [[ $result == 2 && $shell_status != 0 ]]; then
          result=$shell_status
        fi
        write_status "$result"
      fi
    }
    trap finish_job EXIT
    set +e
    if [[ $operation == deploy ]]; then
      image_ref=$(<"$job_dir/image-ref")
      public_url=$(<"$job_dir/public-url")
      bash "$job_dir/bundle/scripts/deploy.sh" "$image_ref" "$public_url" "$job_dir/bundle"
      result=$?
    elif [[ $operation == rollback ]]; then
      public_url=$(<"$job_dir/public-url")
      bash "$job_dir/bundle/rollback.sh" "$public_url"
      result=$?
    fi
    if [[ $result == 0 ]]; then
      apply_retention || echo "Retention did not run; the $operation result is unchanged." >&2
    fi
    set -e
    # Serialize terminal publication with status classification so a stale
    # liveness check cannot overwrite a completed result.
    if lock_status; then
      if [[ ! -f $status_file ]]; then
        write_status "$result"
      fi
    fi
    exit "$result"
    ;;

  status)
    if ! lock_status; then
      echo "Could not lock deployment job status." >&2
      exit 11
    fi
    if [[ -f $status_file ]]; then
      result=$(<"$status_file")
      if [[ ! $result =~ ^[0-9]+$ ]]; then
        echo "INVALID"
        exit 2
      fi
      echo "EXIT:$result"
      exit 0
    fi
    if [[ -f $launch_marker ]]; then
      if [[ -f $pid_file ]]; then
        running_pid=$(<"$pid_file")
        if kill -0 "$running_pid" 2>/dev/null; then
          echo "RUNNING"
          exit 0
        fi
      fi
      write_status 21
      echo "EXIT:21"
      exit 0
    fi
    if [[ -f $pid_file ]]; then
      running_pid=$(<"$pid_file")
      if process_is_our_job "$running_pid"; then
        echo "RUNNING"
        exit 0
      fi
      write_status 21
      echo "EXIT:21"
      exit 0
    fi
    echo "UNKNOWN"
    exit 2
    ;;

  log)
    if [[ -f $log_file ]]; then
      tail -n 100 "$log_file"
    else
      echo "No log exists for deployment job $job_id." >&2
      exit 2
    fi
    ;;

  *)
    echo "Usage: job.sh {start|status|log} JOB_ID ..." >&2
    exit 2
    ;;
esac
