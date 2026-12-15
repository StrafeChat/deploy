#!/usr/bin/env bash
# A cold-volume restore of synthetic data in new containers. Never connects to an
# operator's database, adopts a schema, or reads an instance's .env or storage.
set -euo pipefail

source_dir=$(realpath "${1:?usage: rehearse-database.sh /path/to/equinox}")
test -f "$source_dir/cmd/migrate/main.go"
work=$(mktemp -d "${TMPDIR:-/tmp}/strafe-release-XXXXXXXX")
name=$(basename "$work")
db="$name-db"
cache="$name-redis"
db_restore="$name-db-restored"
cache_restore="$name-redis-restored"
created_volumes=()
created_containers=()
scylla_image=${REHEARSAL_SCYLLA_IMAGE:-scylladb/scylla:5.4}
redis_image=${REHEARSAL_REDIS_IMAGE:-redis:7-alpine}
utility_image=${REHEARSAL_UTILITY_IMAGE:-alpine:3.24}

cleanup() {
  status=$?
  if [ "$status" != 0 ]; then
    for container in "${created_containers[@]}"; do
      docker logs --tail 60 "$container" 2>/dev/null || true
    done
  fi
  if ((${#created_containers[@]})); then docker rm -f "${created_containers[@]}" >/dev/null 2>&1 || true; fi
  if ((${#created_volumes[@]})); then docker volume rm "${created_volumes[@]}" >/dev/null 2>&1 || true; fi
  echo "Rehearsal workspace: $work (synthetic data only)"
  exit "$status"
}
trap cleanup EXIT

# Unnamed volumes get Docker-generated names, so this cannot adopt an existing one.
for variable in db_volume cache_volume db_copy cache_copy; do
  volume=$(docker volume create --label strafe.release-rehearsal="$name")
  created_volumes+=("$volume")
  printf -v "$variable" '%s' "$volume"
done

start_db() {
  local container_id
  container_id=$(docker run -d --name "$1" --label strafe.release-rehearsal="$name" \
    -p 127.0.0.1::9042 -v "$2:/var/lib/scylla" "$scylla_image" \
    --smp 1 --memory 1G --overprovisioned 1 --developer-mode 1)
  created_containers+=("$container_id")
  for attempt in $(seq 1 90); do
    if docker exec "$1" curl -sf http://localhost:10000/storage_service/native_transport | grep -q true; then
      return
    fi
    sleep 2
  done
  echo "Disposable Scylla did not become ready" >&2
  return 1
}
start_cache() {
  local container_id
  container_id=$(docker run -d --name "$1" --label strafe.release-rehearsal="$name" \
    -v "$2:/data" "$redis_image" redis-server --appendonly yes \
    --appendfsync always --maxmemory-policy noeviction)
  created_containers+=("$container_id")
  for attempt in $(seq 1 30); do
    if docker exec "$1" redis-cli ping | grep -q PONG; then return; fi
    sleep 1
  done
  return 1
}
cql() {
  local address
  address=$(docker inspect --format '{{range .NetworkSettings.Networks}}{{.IPAddress}}{{end}}' "$1")
  test -n "$address"
  docker exec "$1" cqlsh "$address" -e "$2"
}
migrate() {
  local port
  port=$(docker port "$1" 9042/tcp)
  port=${port##*:}
  ENV_FILE=/dev/null FEDERATION=false TOTP_ENCRYPTION_KEY=$(printf '%064d' 0) \
    "$work/migrate" -hosts 127.0.0.1 -port "$port" -keyspace release_fixture \
    -dir "$source_dir/migrations" "${@:2}"
}
read_fixture() {
  cql "$1" 'SELECT keys_json FROM release_fixture.device_keys WHERE user_id=1 AND device_id=2;
SELECT wrapped_private_key FROM release_fixture.key_backup_versions WHERE user_id=1 AND version=1;
SELECT session_data FROM release_fixture.key_backup_sessions WHERE user_id=1 AND version=1;
SELECT count(*) FROM release_fixture.schema_migrations;'
}

(cd "$source_dir" && go build -o "$work/migrate" ./cmd/migrate)
git -C "$source_dir" rev-parse HEAD > "$work/source-revision.txt"
start_db "$db" "$db_volume"
start_cache "$cache" "$cache_volume"
migrate "$db" -create-keyspace
cql "$db" "INSERT INTO release_fixture.device_keys (user_id, device_id, keys_json) VALUES (1,2,'opaque-device-fixture');
INSERT INTO release_fixture.key_backup_versions (user_id,version,wrapped_private_key) VALUES (1,1,'opaque-wrapped-key-fixture');
INSERT INTO release_fixture.key_backup_sessions (user_id,version,room_id,session_id,session_data) VALUES (1,1,'!fixture:example.test','session','opaque-session-fixture');" >/dev/null
docker exec "$cache" redis-cli HSET release:cluster:snowflake-clock:7 ms 2000000000000 seq 41 >/dev/null
read_fixture "$db" > "$work/before.txt"
docker exec "$cache" redis-cli HGETALL release:cluster:snowflake-clock:7 > "$work/redis-before.txt"
migrate "$db"
read_fixture "$db" > "$work/rerun.txt"
cmp "$work/before.txt" "$work/rerun.txt"

# No application writers exist. Stop both stores before copying either volume, so
# the backup has one consistent boundary and includes Redis's ID reservation state.
docker stop --time 60 "$db" "$cache" >/dev/null
for kind in db redis; do
  if [ "$kind" = db ]; then
    original="$db_volume"; clone="$db_copy"
  else
    original="$cache_volume"; clone="$cache_copy"
  fi
  docker run --rm -v "$original:/source:ro" -v "$work:/backup" "$utility_image" \
    tar -C /source -cpf "/backup/$kind.tar" .
  docker run --rm -v "$clone:/restore" -v "$work:/backup:ro" "$utility_image" \
    tar -C /restore -xpf "/backup/$kind.tar"
done
start_db "$db_restore" "$db_copy"
start_cache "$cache_restore" "$cache_copy"
read_fixture "$db_restore" > "$work/after.txt"
docker exec "$cache_restore" redis-cli HGETALL release:cluster:snowflake-clock:7 > "$work/redis-after.txt"
cmp "$work/before.txt" "$work/after.txt"
cmp "$work/redis-before.txt" "$work/redis-after.txt"
migrate "$db_restore"
read_fixture "$db_restore" > "$work/restored-rerun.txt"
cmp "$work/before.txt" "$work/restored-rerun.txt"
docker image inspect --format '{{json .RepoDigests}}' "$scylla_image" "$redis_image" "$utility_image" > "$work/images.txt"
echo 'PASS: fresh migrations, tracked rerun, cold Scylla/Redis volume clone, opaque key records and ID clock retained.'
echo 'This does not validate client decryption, uploads, federation identity, TOTP configuration, a previous release upgrade or a production backup procedure.'
