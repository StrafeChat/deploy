#!/usr/bin/env bash
# Move this instance's ScyllaDB to 6.2.3, the last open-source (AGPL) release, one
# supported step at a time: 5.4 -> 6.0 -> 6.1 -> 6.2. ScyllaDB cannot skip a release, and
# it cannot downgrade, so this takes a cold backup of the whole database first.
#
#   ./scripts/upgrade-scylla.sh                 upgrade (asks first)
#   ./scripts/upgrade-scylla.sh --yes           upgrade without asking
#   ./scripts/upgrade-scylla.sh --restore FILE  put a backup this script took back, on the
#                                               release it was taken from
#
# Run it from the deployment directory (next to docker-compose.yml and .env). The instance
# is offline while it runs: everything but the database is stopped, and started again at
# the end. Expect a few minutes per step, plus however long a copy of the data takes.
# Backups go to ./backups; keep the newest until you are happy with the upgraded instance.
# The steps and why each one is there are in docs/SCYLLA_UPGRADE.md.
set -euo pipefail

cd "$(dirname "$0")/.."

# One entry per release on the path, oldest first. Each is the newest patch of that
# release, pinned by digest: the same images the CI rehearsal steps through.
PATH_IMAGES=(
  "scylladb/scylla:6.0.4@sha256:14151ef46ddead8750a2247dfdcb47f45db5f7636f5d9cf52641e3e9cddabefe"
  "scylladb/scylla:6.1.5@sha256:2b51678a71b6a7a2556dc666022bbddf1493f1e0af8b6f959d77427d0bb573a2"
  "scylladb/scylla:6.2.3@sha256:a9d904089abe9a4f8b5b893ebb5b5bf8b5a1bd0dc6658921cf05f89d3712289c"
)
TARGET_RELEASE=6.2

bold() { printf '\n\033[1m%s\033[0m\n' "$1"; }
info() { printf '  %s\n' "$1"; }
warn() { printf '\033[33m  ! %s\033[0m\n' "$1"; }
err() { printf '\033[31m  x %s\033[0m\n' "$1" >&2; }
ok() { printf '\033[32m  ok %s\033[0m\n' "$1"; }

ASSUME_YES=0
RESTORE=""
while [ $# -gt 0 ]; do
  case "$1" in
    --yes | -y) ASSUME_YES=1 ;;
    --restore)
      RESTORE=${2:?--restore needs a backup file}
      shift
      ;;
    --help | -h)
      awk 'NR > 1 { if ($0 !~ /^#/) exit; sub(/^# ?/, ""); print }' "$0"
      exit 0
      ;;
    *)
      err "unknown option: $1"
      exit 2
      ;;
  esac
  shift
done

if [ ! -f .env ] || [ ! -f docker-compose.yml ]; then
  err "run this from the deployment directory of a set-up instance (no .env here)."
  exit 1
fi

# Write KEY=value into .env (awk, not sed: values can hold / & or |).
set_env() {
  SETUP_K="$1" SETUP_V="$2" awk '
    BEGIN { k = ENVIRON["SETUP_K"]; v = ENVIRON["SETUP_V"] }
    $0 ~ "^" k "=" { print k "=" v; found = 1; next }
    { print }
    END { if (!found) print k "=" v }
  ' .env > .env.tmp && cat .env.tmp > .env && rm -f .env.tmp
}

confirm() {
  [ "$ASSUME_YES" -eq 1 ] && return 0
  printf '\n%s [y/N] ' "$1"
  read -r reply || reply=""
  case "$reply" in y | Y | yes | YES) return 0 ;; esac
  info "aborted - nothing was changed"
  exit 1
}

container() { docker compose ps -q scylla; }
# CQL listens on the container's own address, never on loopback.
cql() {
  local c address
  c=$(container)
  address=$(docker inspect --format '{{range .NetworkSettings.Networks}}{{.IPAddress}} {{end}}' "$c" | awk '{print $1}')
  docker exec "$c" cqlsh "$address" -e "$1"
}
rest() { docker exec "$(container)" curl -sf "${@:2}" "http://localhost:10000$1"; }
# Captured, then matched: grep -q at the end of a pipe can SIGPIPE the producer, which
# pipefail turns into a false failure.
topology_done() { [[ "$(rest /storage_service/raft_topology/upgrade || true)" == *'"done"'* ]]; }
has_feature() { [[ "$(cql "SELECT value FROM system.scylla_local WHERE key = 'enabled_features';" || true)" == *"$1"* ]]; }
release() { rest /storage_service/scylla_release_version | tr -d '"'; }
# Through the REST API, not nodetool: from 6.0 nodetool is a native tool that needs its
# own async I/O capacity, and on a host whose fs.aio-max-nr the running database already
# uses up it aborts ("Could not setup Async I/O"). The REST API is what nodetool calls.
schema_agreement() {
  local versions
  versions=$(rest /storage_proxy/schema_versions || true)
  if [ "$(printf '%s' "$versions" | grep -o '"key"' | wc -l)" != 1 ]; then
    printf '%s\n' "$versions" >&2
    err "the schema is not in agreement - not touching the database."
    return 1
  fi
}
# --wait holds until the healthcheck (CQL accepting clients) passes. A first start after
# an upgrade rewrites system tables, so allow it a while.
start_db() {
  set_env SCYLLA_IMAGE "$1"
  docker compose up -d --no-deps --wait --wait-timeout 900 scylla
}
stop_db() {
  rest /storage_service/drain -X POST >/dev/null
  docker compose stop --timeout 120 scylla
}
volume_name() {
  docker inspect -f '{{range .Mounts}}{{if eq .Destination "/var/lib/scylla"}}{{.Name}}{{end}}{{end}}' "$(docker compose ps -a -q scylla)"
}

# ------------------------------------------------------------------------- restore ----

if [ -n "$RESTORE" ]; then
  [ -f "$RESTORE" ] || { err "no such file: $RESTORE"; exit 1; }
  [ -f "$RESTORE.image" ] || { err "$RESTORE.image is missing - it names the release the backup was taken on."; exit 1; }
  image=$(cat "$RESTORE.image")
  [ -n "$(docker compose ps -a -q scylla)" ] || { err "no scylla container here to restore into."; exit 1; }
  volume=$(volume_name)
  bold "Restore"
  info "backup:  $RESTORE"
  info "release: $image"
  info "volume:  $volume (everything in it is replaced)"
  confirm "Stop the instance and replace the database with this backup?"
  docker compose stop
  tar -tf "$RESTORE" >/dev/null || { err "$RESTORE is not a readable tar archive"; exit 1; }
  docker run --rm -i --entrypoint sh -v "$volume:/restore" "$image" \
    -c 'find /restore -mindepth 1 -delete && tar -C /restore -xpf -' < "$RESTORE"
  set_env SCYLLA_IMAGE "$image"
  docker compose up -d --wait --wait-timeout 900
  ok "restored; ScyllaDB is back on $image"
  exit 0
fi

# ------------------------------------------------------------------------- upgrade ----

bold "ScyllaDB"
if [ -z "$(docker compose ps -a -q scylla)" ]; then
  err "this instance has no database container yet - a new instance already starts on 6.2."
  exit 1
fi
current_image=$(docker inspect -f '{{.Config.Image}}' "$(docker compose ps -a -q scylla)")
if [ -z "$(docker compose ps -q --status running scylla)" ]; then
  info "starting the database to see which release it is on"
  docker compose up -d --no-deps --wait --wait-timeout 900 scylla
fi
version=$(release)
info "running $version ($current_image)"

# A database already on 6.0 starts again at the 6.0 step, which turns consistent topology
# on before 6.1 if an earlier run did not get that far (6.1 must not be the release that
# does it). A 6.1 database already has it.
case "$version" in
  5.4.* | 6.0.*) start=0 ;;
  6.1.*) start=1 ;;
  6.2.*)
    ok "already on $TARGET_RELEASE - nothing to do"
    exit 0
    ;;
  *)
    err "this script moves 5.4, 6.0 or 6.1 to $TARGET_RELEASE; $version is not one of them."
    err "see docs/SCYLLA_UPGRADE.md."
    exit 1
    ;;
esac
steps=("${PATH_IMAGES[@]:$start}")

volume=$(volume_name)
used=$(docker exec "$(container)" du -sh /var/lib/scylla | cut -f1)
mkdir -p backups
free=$(df -h backups | awk 'NR==2 {print $4}')
info "database volume: $volume ($used); free space for the backup: $free"
info "path: $version -> $(printf '%s ' "${steps[@]%%@*}" | sed 's/scylladb\/scylla://g')"
schema_agreement

running_services=$(docker compose ps --services --status running | grep -vx scylla || true)
confirm "The instance goes offline while this runs. Back up the database and upgrade it?"

stamp=$(date -u +%Y%m%dT%H%M%SZ)
backup="backups/scylla-data-${version%%-*}-$stamp.tar"
failed() {
  status=$?
  [ "$status" = 0 ] && return
  err "the upgrade stopped (exit $status). The instance's other services were left stopped."
  if [ -f "$backup.image" ]; then
    err "to put the database back exactly as it was before this run:"
    err "  ./scripts/upgrade-scylla.sh --restore $backup"
  fi
  err "docker compose logs scylla shows what the database said."
}
trap failed EXIT

bold "Stopping the instance"
if [ -n "$running_services" ]; then
  # shellcheck disable=SC2086 # one service name per word
  docker compose stop $running_services
fi

bold "Backing up the database ($backup)"
# Cold: drained and stopped, so the copy is consistent. ScyllaDB cannot downgrade, so this
# copy, restored on the release it came from, is the only way back.
stop_db
# Streamed out rather than written through a bind mount, so the file belongs to whoever
# runs this script (not root) and is private from the moment it exists.
umask 077
docker run --rm --entrypoint tar -v "$volume:/source:ro" "$current_image" -C /source -cpf - . > "$backup"
printf '%s\n' "$current_image" > "$backup.image"
tar -tf "$backup" >/dev/null
ok "backup written ($(du -h "$backup" | cut -f1))"

for image in "${steps[@]}"; do
  tag=${image%%@*}
  tag=${tag##*:}
  bold "ScyllaDB $tag"
  start_db "$image"
  version=$(release)
  case "${version%%-*}" in
    "$tag") ;;
    *)
      err "expected $tag, the database says $version"
      exit 1
      ;;
  esac
  ok "running $version"
  schema_agreement

  # 6.0 moves the schema onto Raft by itself; consistent topology has to be turned on by
  # hand, and 6.1 refuses to start without it (ScyllaDB's 6.0 -> 6.1 guide).
  # A release string is "6.0.4-0.20240919.7d421abec43d": compare its plain x.y.z part.
  # Any 6.x step finds it off only if an earlier one missed it; turn it on there too
  # rather than carry on without it.
  plain=${version%%-*}
  if [[ "$plain" == 6.* ]] && ! topology_done; then
    info "turning on consistent topology"
    for _ in $(seq 1 60); do
      if has_feature SUPPORTS_CONSISTENT_TOPOLOGY_CHANGES; then break; fi
      sleep 5
    done
    rest /storage_service/raft_topology/upgrade -X POST >/dev/null
    for _ in $(seq 1 90); do
      if topology_done; then break; fi
      sleep 2
    done
    if ! topology_done; then
      err "consistent topology did not finish turning on"
      exit 1
    fi
    # "Wait at least one minute before issuing any topology changes."
    sleep 60
    ok "consistent topology is on"
  fi

  if [ "$image" != "${steps[${#steps[@]} - 1]}" ]; then
    schema_agreement
    stop_db
  fi
done

if ! topology_done; then
  err "consistent topology is not on after the upgrade - not starting the instance."
  exit 1
fi

bold "Starting the instance"
trap - EXIT
docker compose up -d --wait --wait-timeout 900
bold "Done"
ok "ScyllaDB is on $(release); SCYLLA_IMAGE in .env now names it"
info "the backup from before the upgrade is $backup"
info "delete it once you are happy with the instance; it restores only on $current_image"
