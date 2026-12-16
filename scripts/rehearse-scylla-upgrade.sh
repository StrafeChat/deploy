#!/usr/bin/env bash
# Steps ONE populated, throwaway Scylla volume through ScyllaDB's documented upgrade path,
# one version at a time, the way docs/SCYLLA_UPGRADE.md tells an operator to.
#
#   rehearse-scylla-upgrade.sh /path/to/equinox
#
# Synthetic data only: it creates its own Docker volume and containers (labelled
# strafe.release-rehearsal), never connects to an existing database, never adopts a schema
# and never reads an instance's .env. Cleanup removes only what this invocation created.
#
# REHEARSAL_SCYLLA_PATH overrides the path (space-separated images, oldest first). The
# default is the documented sequence: 5.4 -> 6.0 -> 6.1 -> 6.2 -> 2025.1 -> 2026.1. Patch
# releases are pinned; take the newest patch of each when you do it for real.
set -euo pipefail

source_dir=$(realpath "${1:?usage: rehearse-scylla-upgrade.sh /path/to/equinox}")
test -f "$source_dir/cmd/migrate/main.go"
read -r -a path <<<"${REHEARSAL_SCYLLA_PATH:-scylladb/scylla:5.4 scylladb/scylla:6.0.4 scylladb/scylla:6.1.5 scylladb/scylla:6.2.3 scylladb/scylla:2025.1.17 scylladb/scylla:2026.1.16}"
utility_image=${REHEARSAL_UTILITY_IMAGE:-alpine:3.24}
work=$(mktemp -d "${TMPDIR:-/tmp}/strafe-scylla-upgrade-XXXXXXXX")
evidence=${REHEARSAL_EVIDENCE_DIR:-$work/evidence}
mkdir -p "$evidence"
name=$(basename "$work")
keyspace=release_fixture
created_volumes=()
created_containers=()
current=""

cleanup() {
  status=$?
  if [ "$status" != 0 ] && [ -n "$current" ]; then
    docker logs --tail 120 "$current" 2>&1 || true
  fi
  if ((${#created_containers[@]})); then docker rm -f "${created_containers[@]}" >/dev/null 2>&1 || true; fi
  if ((${#created_volumes[@]})); then docker volume rm "${created_volumes[@]}" >/dev/null 2>&1 || true; fi
  echo "Rehearsal workspace: $work (synthetic data only); evidence in $evidence"
  exit "$status"
}
trap cleanup EXIT

say() { printf '\n== %s\n' "$*"; }
new_volume() {
  local volume
  volume=$(docker volume create --label strafe.release-rehearsal="$name")
  created_volumes+=("$volume")
  printf '%s' "$volume"
}

# grep -q under pipefail can turn a producer's SIGPIPE into a false failure.
pipe_has() { ( set +o pipefail; "$@" | grep -q -- "$PAT" ); }

# Starts $2 on volume $3 as container $1 and waits for CQL. A first start after an
# upgrade rewrites system tables, so it gets a longer budget than a cold start.
start_db() {
  local container_id
  container_id=$(docker run -d --name "$1" --label strafe.release-rehearsal="$name" \
    -p 127.0.0.1::9042 -v "$3:/var/lib/scylla" "$2" \
    --smp 1 --memory 1G --overprovisioned 1 --developer-mode 1)
  created_containers+=("$container_id")
  current=$1
  for _ in $(seq 1 150); do
    if ( set +o pipefail; docker exec "$1" curl -sf http://localhost:10000/storage_service/native_transport 2>/dev/null | grep -q true ); then
      return
    fi
    if [ "$(docker inspect -f '{{.State.Running}}' "$1")" != true ]; then
      echo "$2 exited during start" >&2
      return 1
    fi
    sleep 2
  done
  echo "$2 did not accept CQL in time" >&2
  return 1
}
stop_db() {
  docker logs "$1" > "$evidence/$1.log" 2>&1 || true
  docker stop --time 120 "$1" >/dev/null
  docker rm "$1" >/dev/null
}
cql() {
  local address
  address=$(docker inspect --format '{{range .NetworkSettings.Networks}}{{.IPAddress}}{{end}}' "$1")
  test -n "$address"
  docker exec "$1" cqlsh "$address" -e "$2"
}
# Only the JSON rows, sorted: cqlsh's table framing, warnings and colour differ between
# releases, the row values must not.
cql_rows() { cql "$1" "$2" | sed -n 's/^ *\({.*}\) *$/\1/p' | sort; }
rest() { docker exec "$1" curl -sf "${@:3}" "http://localhost:10000$2"; }
migrate() {
  local port
  port=$(docker port "$1" 9042/tcp | awk 'NR==1{print; exit}')
  port=${port##*:}
  ENV_FILE=/dev/null FEDERATION=false TOTP_ENCRYPTION_KEY=$(printf '%064d' 0) \
    "$work/migrate" -hosts 127.0.0.1 -port "$port" -keyspace "$keyspace" \
    -dir "$source_dir/migrations" "${@:2}"
}
read_fixture() {
  {
    cql_rows "$1" "SELECT JSON user_id, device_id, keys_json FROM $keyspace.device_keys WHERE user_id=1;"
    cql_rows "$1" "SELECT JSON user_id, version, wrapped_private_key, auth_data FROM $keyspace.key_backup_versions WHERE user_id=1 AND version=1;"
    cql_rows "$1" "SELECT JSON room_id, session_id, session_data FROM $keyspace.key_backup_sessions WHERE user_id=1 AND version=1;"
    cql_rows "$1" "SELECT JSON name FROM $keyspace.schema_migrations;"
  }
}
schema_agreement() {
  # One schema version line ("<uuid>: [addresses]") under "Schema versions".
  local versions
  versions=$(docker exec "$1" nodetool describecluster | grep -cE '^[[:space:]]+[0-9a-f-]{36}: \[' || true)
  [ "$versions" = 1 ] || { docker exec "$1" nodetool describecluster; echo "schema disagreement" >&2; return 1; }
}
node_up() { ( set +o pipefail; docker exec "$1" nodetool status | grep -qE '^UN ' ); }
release_version() { rest "$1" /storage_service/scylla_release_version | tr -d '"'; }
topology_state() { cql_rows "$1" "SELECT JSON upgrade_state FROM system.topology;" 2>/dev/null | awk 'NR==1{print; exit}'; }
lwt_and_counter() {
  # A conditional update that must apply exactly once per step (Equinox uses LWT for
  # usernames, invites and claims) and a counter that must keep its total (mentions,
  # thread message counts).
  local applied
  applied=$(cql "$1" "UPDATE $keyspace.key_backup_versions SET salt='step-$2' WHERE user_id=1 AND version=2 IF salt='step-$(($2 - 1))';" | grep -c True || true)
  [ "$applied" = 1 ] || { echo "LWT did not apply at step $2" >&2; return 1; }
  cql "$1" "UPDATE $keyspace.thread_counters SET message_count = message_count + 1 WHERE room_id = 9;" >/dev/null
  local count
  count=$(cql_rows "$1" "SELECT JSON message_count FROM $keyspace.thread_counters WHERE room_id = 9;")
  [ "$count" = "{\"message_count\": $(($2 + 1))}" ] || { echo "counter is $count at step $2" >&2; return 1; }
}

(cd "$source_dir" && go build -o "$work/migrate" ./cmd/migrate)
git -C "$source_dir" rev-parse HEAD > "$evidence/equinox-revision.txt"
printf 'step\timage\tdigest\trelease\ttopology\tstart_seconds\tfixture\tmigrate_rerun\tlwt_counter\n' > "$evidence/steps.tsv"

volume=$(new_volume)
say "Step 0: ${path[0]} on a fresh volume, Equinox migrations, synthetic records"
docker pull -q "${path[0]}" >/dev/null
started=$SECONDS
start_db "$name-0" "${path[0]}" "$volume"
migrate "$name-0" -create-keyspace
cql "$name-0" "INSERT INTO $keyspace.device_keys (user_id, device_id, keys_json) VALUES (1,2,'opaque-device-fixture');
INSERT INTO $keyspace.key_backup_versions (user_id,version,algorithm,auth_data,wrapped_private_key,salt) VALUES (1,1,'m.megolm_backup.v1.curve25519-aes-sha2','{\"public_key\":\"fixture\"}','opaque-wrapped-key-fixture','fixture-salt');
INSERT INTO $keyspace.key_backup_sessions (user_id,version,room_id,session_id,session_data) VALUES (1,1,'!fixture:example.test','session','{\"ciphertext\":\"opaque-session-fixture\"}');
INSERT INTO $keyspace.key_backup_versions (user_id,version,salt) VALUES (1,2,'step-0') IF NOT EXISTS;
UPDATE $keyspace.thread_counters SET message_count = message_count + 1 WHERE room_id = 9;" >/dev/null
read_fixture "$name-0" > "$work/before.txt"
test -s "$work/before.txt"
grep 'opaque-device-fixture' "$work/before.txt" >/dev/null
migrate "$name-0"
read_fixture "$name-0" > "$work/step-0-rerun.txt"
cmp "$work/before.txt" "$work/step-0-rerun.txt"
cp "$work/before.txt" "$evidence/fixture.txt"
printf '0\t%s\t%s\t%s\t%s\t%s\tseeded\tno-op\tseeded\n' "${path[0]}" \
  "$(docker image inspect -f '{{index .RepoDigests 0}}' "${path[0]}")" "$(release_version "$name-0")" \
  "$(topology_state "$name-0" || true)" "$((SECONDS - started))" >> "$evidence/steps.tsv"

# The operator's backup before the first upgrade: a cold copy of the whole data directory,
# taken with the node drained and stopped. Restoring it is the only way back once a step
# has completed (ScyllaDB does not support downgrades).
schema_agreement "$name-0"
docker exec "$name-0" nodetool drain
stop_db "$name-0"
docker run --rm -v "$volume:/source:ro" -v "$work:/backup" "$utility_image" tar -C /source -cpf /backup/pre-upgrade.tar .

previous="$name-0"
for i in $(seq 1 $((${#path[@]} - 1))); do
  image=${path[$i]}
  say "Step $i: $image on the same volume"
  docker pull -q "$image" >/dev/null
  if [ "$i" != 1 ]; then
    # Per the guides: schema agreement, drain, snapshot, stop - then the new binary.
    schema_agreement "$previous"
    docker exec "$previous" nodetool drain
    docker exec "$previous" nodetool snapshot -t "pre-step-$i" >/dev/null
    stop_db "$previous"
  fi
  container="$name-$i"
  # Up to 2025.1 the image is Ubuntu and starts as root; from 2026.1 it is UBI and runs as
  # the image's own scylla user, which cannot write a data directory the older image
  # created. Hand the volume to that user first (docs/SCYLLA_UPGRADE.md, step 5).
  image_user=$(docker image inspect -f '{{.Config.User}}' "$image")
  echo "image user: ${image_user:-root}"
  docker run --rm -v "$volume:/v" "$utility_image" stat -c 'volume owner before: %u:%g' /v
  if [ -n "$image_user" ] && [ "$image_user" != root ] && [ "$image_user" != 0 ]; then
    owner="$(docker run --rm --entrypoint id "$image" -u):$(docker run --rm --entrypoint id "$image" -g)"
    docker run --rm -v "$volume:/v" "$utility_image" chown -R "$owner" /v
    echo "volume handed to $image_user ($owner)"
  fi
  started=$SECONDS
  start_db "$container" "$image" "$volume"
  elapsed=$((SECONDS - started))
  version=$(release_version "$container")
  echo "running $version"
  node_up "$container"
  schema_agreement "$container"

  # 6.0 turns on schema-on-Raft; consistent topology must then be enabled by hand, and 6.1
  # refuses to run without it (upgrade-guide-from-6.0-to-6.1, "Before You Upgrade").
  case "$version" in
    6.0.*)
      ( set +o pipefail; cql "$container" "SELECT value FROM system.scylla_local WHERE key = 'group0_upgrade_state';" | tee "$evidence/step-$i-group0.txt" | grep -q use_post_raft_procedures )
      for _ in $(seq 1 60); do
        if ( set +o pipefail; cql "$container" "SELECT value FROM system.scylla_local WHERE key = 'enabled_features';" | grep -q SUPPORTS_CONSISTENT_TOPOLOGY_CHANGES ); then break; fi
        sleep 5
      done
      ( set +o pipefail; cql "$container" "SELECT value FROM system.scylla_local WHERE key = 'enabled_features';" | grep -q SUPPORTS_CONSISTENT_TOPOLOGY_CHANGES )
      rest "$container" /storage_service/raft_topology/upgrade -X POST >/dev/null
      for _ in $(seq 1 90); do
        if ( set +o pipefail; rest "$container" /storage_service/raft_topology/upgrade | grep -q '"done"' ); then break; fi
        sleep 2
      done
      ( set +o pipefail; rest "$container" /storage_service/raft_topology/upgrade | grep -q '"done"' )
      # "Wait at least one minute before issuing any topology changes."
      sleep 60
      ;;
  esac
  topology=$(topology_state "$container" || true)
  case "$version" in
    5.*) ;;
    *) printf '%s' "$topology" | grep '"done"' >/dev/null || { echo "consistent topology not enabled on $version: $topology" >&2; exit 1; } ;;
  esac

  read_fixture "$container" > "$work/step-$i.txt"
  cmp "$work/before.txt" "$work/step-$i.txt"
  migrate "$container"
  read_fixture "$container" > "$work/step-$i-rerun.txt"
  cmp "$work/before.txt" "$work/step-$i-rerun.txt"
  migrate "$container" -dry-run 2>&1 | tee "$evidence/step-$i-dry-run.txt"
  lwt_and_counter "$container" "$i"
  if [ "$i" != 1 ]; then docker exec "$container" nodetool clearsnapshot -t "pre-step-$i" >/dev/null; fi
  docker logs "$container" 2>&1 | grep -E ' ERROR ' > "$evidence/step-$i-errors.txt" || true
  printf '%s\t%s\t%s\t%s\t%s\t%s\tidentical\tno-op\tok\n' "$i" "$image" \
    "$(docker image inspect -f '{{index .RepoDigests 0}}' "$image")" "$version" "$topology" "$elapsed" >> "$evidence/steps.tsv"
  previous=$container
done
final_image=${path[$((${#path[@]} - 1))]}
docker exec "$previous" nodetool describecluster > "$evidence/final-describecluster.txt"
cql "$previous" "SELECT * FROM system_schema.scylla_keyspaces;" > "$evidence/final-keyspace-storage.txt" 2>&1 || true
stop_db "$previous"

say "Fresh install: Equinox migrations on an empty $final_image volume"
fresh=$(new_volume)
start_db "$name-fresh" "$final_image" "$fresh"
migrate "$name-fresh" -create-keyspace
cql "$name-fresh" "INSERT INTO $keyspace.key_backup_versions (user_id,version,salt) VALUES (1,2,'step-0') IF NOT EXISTS;
UPDATE $keyspace.thread_counters SET message_count = message_count + 1 WHERE room_id = 9;" >/dev/null
lwt_and_counter "$name-fresh" 1
migrate "$name-fresh"
cql "$name-fresh" "DESCRIBE KEYSPACE $keyspace;" | sed -n '1,3p' > "$evidence/fresh-keyspace.txt"
cql "$name-fresh" "SELECT * FROM system_schema.scylla_keyspaces;" >> "$evidence/fresh-keyspace.txt" 2>&1 || true
stop_db "$name-fresh"

say "Rollback = restore: the pre-upgrade backup on ${path[0]} again"
restored=$(new_volume)
docker run --rm -v "$restored:/restore" -v "$work:/backup:ro" "$utility_image" tar -C /restore -xpf /backup/pre-upgrade.tar
start_db "$name-restored" "${path[0]}" "$restored"
read_fixture "$name-restored" > "$work/restored.txt"
cmp "$work/before.txt" "$work/restored.txt"
stop_db "$name-restored"
current=""

column -t -s $'\t' "$evidence/steps.tsv" || cat "$evidence/steps.tsv"
echo
echo "PASS: one populated volume upgraded ${path[*]}, one documented step at a time:"
echo "  schema agreement, drain, snapshot and a clean start at every step; consistent topology"
echo "  enabled on 6.0 before 6.1; opaque key-backup/device records and schema_migrations identical"
echo "  after every step; migrate re-run a no-op; LWT and counters correct; fresh install on"
echo "  $final_image migrates; the pre-upgrade backup restores on ${path[0]}."
echo "Single node, synthetic data. It does not run the application against each version, test a"
echo "multi-node rolling upgrade, ScyllaDB Manager backups, or measure performance."
