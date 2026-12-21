#!/usr/bin/env bash
# Real APIs/gateways on one isolated same-instance, three-DC database. No instance
# .env, existing containers, keyspaces or migrations are adopted.
set -euo pipefail
source_dir=$(realpath "${1:?usage: rehearse-regional-app.sh /path/to/equinox}")
test -f "$source_dir/cmd/migrate/main.go"
if [ -r /proc/sys/fs/aio-max-nr ] && [ -r /proc/sys/fs/aio-nr ]; then
  free_aio=$(( $(cat /proc/sys/fs/aio-max-nr) - $(cat /proc/sys/fs/aio-nr) ))
  [ "$free_aio" -ge 196608 ] || { echo 'Need 196608 free AIO slots; use the disposable workflow. Host settings unchanged.' >&2; exit 1; }
fi
here=$(cd "$(dirname "$0")/../regions" && pwd)
work=$(mktemp -d "${TMPDIR:-/tmp}/strafe-regional-app-XXXXXXXX")
name=$(basename "$work")
image=${REHEARSAL_SCYLLA_IMAGE:-scylladb/scylla:6.2.3@sha256:a9d904089abe9a4f8b5b893ebb5b5bf8b5a1bd0dc6658921cf05f89d3712289c}
redis_image=${REHEARSAL_REDIS_IMAGE:-redis:7-alpine}
containers=(); volumes=(); network=""
cleanup() {
  status=$?
  if [ "$status" != 0 ]; then
    for node in "${containers[@]}"; do docker logs --tail 70 "$node" >> "$work/failure.log" 2>&1 || true; done
  fi
  if ((${#containers[@]})); then docker rm -f "${containers[@]}" >/dev/null 2>&1 || true; fi
  if ((${#volumes[@]})); then docker volume rm "${volumes[@]}" >/dev/null 2>&1 || true; fi
  if [ -n "$network" ]; then docker network rm "$network" >/dev/null 2>&1 || true; fi
  echo "Evidence: $work (synthetic app data; owned resources removed)"
  exit "$status"
}
trap cleanup EXIT
trap 'exit 130' INT
trap 'exit 143' TERM
(cd "$source_dir" && CGO_ENABLED=0 go build -tags regionalfault -o "$work/api" ./cmd/api && CGO_ENABLED=0 go build -o "$work/stargate" ./cmd/stargate && CGO_ENABLED=0 go build -o "$work/migrate" ./cmd/migrate && CGO_ENABLED=0 go build -o "$work/reconcile-room" ./cmd/reconcile-room && CGO_ENABLED=0 go build -o "$work/reconcile-messages" ./cmd/reconcile-messages && CGO_ENABLED=0 go build -o "$work/reconcile-reads" ./cmd/reconcile-reads && CGO_ENABLED=0 go test -c -o "$work/messages-test" ./internal/modules/messages && CGO_ENABLED=0 go test -c -o "$work/rooms-test" ./internal/modules/rooms && CGO_ENABLED=0 go test -c -o "$work/cluster-test" ./internal/cluster)
git -C "$source_dir" rev-parse HEAD > "$work/equinox-revision.txt"
printf '%s\n' "$image" > "$work/scylla-image.txt"
network=$(docker network create --label strafe.regional-app="$name" "$name")
ip() { docker inspect --format '{{range .NetworkSettings.Networks}}{{.IPAddress}}{{end}}' "$1"; }
cql() { docker exec "$1" cqlsh "$(ip "$1")" -e "$2"; }
ready_db() {
  for attempt in $(seq 1 120); do
    if cql "$1" 'SELECT data_center FROM system.local;' >/dev/null 2>&1; then return; fi
    sleep 2
  done
  echo 'Disposable database not ready' >&2; return 1
}
seed=""
for dc in dallas germany third; do
  node="$name-$dc"
  mkdir -p "$work/$dc"
  printf 'dc=%s\nrack=rack1\nprefer_local=true\n' "$dc" > "$work/$dc/rack.properties"
  volume=$(docker volume create --label strafe.regional-app="$name"); volumes+=("$volume")
  containers+=("$node")
  args=(--smp 1 --memory 1G --overprovisioned 1 --developer-mode 1 --endpoint-snitch GossipingPropertyFileSnitch)
  if [ -n "$seed" ]; then args+=(--seeds "$seed"); fi
  docker run -d --name "$node" --network "$network" --label strafe.regional-app="$name" \
    -v "$volume:/var/lib/scylla" -v "$work/$dc/rack.properties:/etc/scylla/cassandra-rackdc.properties:ro" "$image" "${args[@]}" >/dev/null
  ready_db "$node"
  if [ -z "$seed" ]; then seed=$(ip "$node"); fi
done
dallas="$name-dallas"; germany="$name-germany"; third="$name-third"
for attempt in $(seq 1 60); do
  if docker exec "$third" nodetool status > "$work/topology.txt" && awk '$1=="UN" {n++} END {exit n!=3}' "$work/topology.txt"; then break; fi
  [ "$attempt" != 60 ] || exit 1
  sleep 2
done
# This database cluster was just created. Refuse any existing fixture keyspace;
# then create NTS directly, not SimpleStrategy followed by a live conversion.
if cql "$third" 'DESCRIBE KEYSPACE regional_app_fixture;' >/dev/null 2>&1; then
  echo 'Fixture keyspace already exists; refusing migration' >&2; exit 1
fi
cql "$third" "CREATE KEYSPACE regional_app_fixture WITH replication = {'class':'NetworkTopologyStrategy','dallas':1,'germany':1,'third':1} AND tablets = {'enabled':false};" > "$work/schema.txt"
docker cp "$work/migrate" "$third:/tmp/regional-migrate"
docker cp "$source_dir/migrations" "$third:/tmp/regional-migrations"
docker exec -e ENV_FILE=/dev/null -e FEDERATION=false -e TOTP_ENCRYPTION_KEY="$(printf '%064d' 0)" "$third" \
  /tmp/regional-migrate -hosts "$(ip "$third")" -keyspace regional_app_fixture -dir /tmp/regional-migrations > "$work/migrations.log" 2>&1
MESSAGES_TEST_SCYLLA="$(ip "$third"):9042" "$work/messages-test" -test.run 'TestLiveGateway(Recovery|Sweep|Receipt|Preview)' -test.v > "$work/live-recovery.log" 2>&1
ROOM_PREVIEW_TEST_SCYLLA="$(ip "$third"):9042" "$work/rooms-test" -test.run TestLiveRoomPreview -test.v > "$work/live-preview.log" 2>&1
CLUSTER_TEST_SCYLLA="$(ip "$third"):9042" "$work/cluster-test" -test.run 'TestLiveScylla(Snowflake|Lease|JobClaim|FederationNonce|AuthState|RateLimiter|ConnCap|VoiceRouter|EventBus)' -test.v > "$work/live-cluster.log" 2>&1
cat > "$work/lk-stub.go" <<'EOF'
package main
import (
	"log"
	"net/http"
)
func main() {
	http.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/protobuf")
		w.WriteHeader(http.StatusOK)
	})
	log.Fatal(http.ListenAndServe(":7880", nil))
}
EOF
(cd "$work" && CGO_ENABLED=0 go build -o "$work/lk-stub" "$work/lk-stub.go")
for lkdc in dallas germany; do
  lknode="$name-$lkdc-lk"; containers+=("$lknode")
  docker run -d --name "$lknode" --network "$network" --restart=no --user "$(id -u):$(id -g)" \
    --label strafe.regional-app="$name" --entrypoint /tmp/lk-stub -v "$work/lk-stub:/tmp/lk-stub:ro" "$image" >/dev/null
done
livekit_regions_json=$(printf '{"dallas":{"public_url":"ws://dallas-lk.regional.test","internal_url":"http://%s:7880","api_key":"dallas-key","api_secret":"dallas-secret-0123456789abcdef0123456789"},"germany":{"public_url":"ws://germany-lk.regional.test","internal_url":"http://%s:7880","api_key":"germany-key","api_secret":"germany-secret-0123456789abcdef012345678"}}' "$(ip "$name-dallas-lk")" "$(ip "$name-germany-lk")")
for rdc in dallas germany; do
  rcache="$name-$rdc-redis"; containers+=("$rcache")
  rvol=$(docker volume create --label strafe.regional-app="$name"); volumes+=("$rvol")
  docker run -d --name "$rcache" --network "$network" --label strafe.regional-app="$name" \
    -v "$rvol:/data" "$redis_image" redis-server --appendonly yes --appendfsync always --maxmemory-policy noeviction >/dev/null
  for attempt in $(seq 1 30); do
    if docker exec "$rcache" redis-cli ping | grep -q PONG; then break; fi
    [ "$attempt" != 30 ] || exit 1
    sleep 1
  done
done
docker inspect --format '{{.Image}}' "$name-dallas-redis" > "$work/redis-image-id.txt"
start_app() {
  local dc=$1 binary=$2 node_id=$3 node="$name-$1-$2"
  containers+=("$node")
  mkdir -p "$work/fault/$dc"
  docker run -d --name "$node" --network "$network" --restart=no --user "$(id -u):$(id -g)" \
    --label strafe.regional-app="$name" --entrypoint "/tmp/$binary" -v "$work/$binary:/tmp/$binary:ro" \
    -v "$work/reconcile-reads:/tmp/reconcile-reads:ro" -v "$work/reconcile-messages:/tmp/reconcile-messages:ro" -v "$work/reconcile-room:/tmp/reconcile-room:ro" -v "$work/fault/$dc:/tmp/regionalfault" \
    -e REGIONAL_MESSAGE_RECOVERY=true -e REGIONAL_ROOM_PREVIEW_RECOVERY=true -e REGIONAL_SCYLLA_ID_AUTHORITY=true -e REGIONAL_SCYLLA_LEASES=true -e REGIONAL_SCYLLA_AUTH_STATE=true -e REGIONAL_SCYLLA_LIMITS=true -e REGIONAL_SCYLLA_VOICE_ROUTING=true -e REGIONAL_SCYLLA_EVENT_BUS=true -e LIVEKIT_REGIONS_JSON="$livekit_regions_json" -e STARGATE_MAX_CONNS_PER_USER=4 -e REGIONAL_FAULT_DIR=/tmp/regionalfault \
    -e ENV_FILE=/dev/null -e FEDERATION_DOMAIN=regional.test \
    -e FEDERATION_PUBLIC_URL=http://regional.test -e FEDERATION_GATEWAY_URL=ws://regional.test/events \
    -e FEDERATION_ALLOW_INSECURE=true -e FEDERATION_SIGNING_KEY=AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA= \
    -e CAPTCHA=false -e INVITE_ONLY=false -e EMAIL_VERIFICATION=false -e EMAIL_BLOCK_DISPOSABLE=false \
    -e PM_POLICY=open -e TOTP_ENCRYPTION_KEY="$(printf '%064d' 0)" \
    -e SCYLLA_HOSTS="$(ip "$name-$dc")" -e SCYLLA_LOCAL_DC="$dc" -e SCYLLA_KEYSPACE=regional_app_fixture \
    -e REDIS_ADDR="$(ip "$name-$dc-redis"):6379" -e REDIS_CACHE_PREFIX=regionalapp: \
    -e SNOWFLAKE_NODE_ID="$node_id" -e STARGATE_REGION="$dc" -e STARGATE_RECHECK_ROOMS=true \
    -e STARGATE_ALLOWED_ORIGINS=http://regional.test -e PORT=4000 -e STARGATE_PORT=4001 "$image" >/dev/null
}
start_app dallas api 101
start_app germany api 102
start_app dallas stargate 201
start_app germany stargate 202
for dc in dallas germany; do
  for attempt in $(seq 1 90); do
    if [ "$(curl --max-time 2 -s -o /dev/null -w '%{http_code}' "http://$(ip "$name-$dc-api"):4000/users/@me")" = 401 ] && \
      [ "$(curl --max-time 2 -s -o /dev/null -w '%{http_code}' "http://$(ip "$name-$dc-stargate"):4001/readyz")" = 204 ]; then break; fi
    [ "$attempt" != 90 ] || { echo "Regional apps did not start: $dc" >&2; exit 1; }
    sleep 1
  done
done
REGIONAL_APP_DISPOSABLE=1 REGIONAL_APP_LABEL="$name" REGIONAL_APP_WORK="$work" \
  REGIONAL_API_DALLAS="http://$(ip "$name-dallas-api"):4000" REGIONAL_API_GERMANY="http://$(ip "$name-germany-api"):4000" \
  REGIONAL_GATEWAY_DALLAS="ws://$(ip "$name-dallas-stargate"):4001/events" REGIONAL_GATEWAY_GERMANY="ws://$(ip "$name-germany-stargate"):4001/events" \
  REGIONAL_CONTAINER_DALLAS_DB="$(docker inspect --format '{{.Id}}' "$dallas")" \
  REGIONAL_CONTAINER_GERMANY_DB="$(docker inspect --format '{{.Id}}' "$germany")" \
  REGIONAL_CONTAINER_DALLAS_API="$(docker inspect --format '{{.Id}}' "$name-dallas-api")" \
  REGIONAL_CONTAINER_GERMANY_API="$(docker inspect --format '{{.Id}}' "$name-germany-api")" \
  REGIONAL_CONTAINER_DALLAS_GATEWAY="$(docker inspect --format '{{.Id}}' "$name-dallas-stargate")" \
  REGIONAL_CONTAINER_GERMANY_GATEWAY="$(docker inspect --format '{{.Id}}' "$name-germany-stargate")" \
  REGIONAL_CONTAINER_DALLAS_REDIS="$(docker inspect --format '{{.Id}}' "$name-dallas-redis")" \
  REGIONAL_CONTAINER_GERMANY_REDIS="$(docker inspect --format '{{.Id}}' "$name-germany-redis")" \
  node "$here/app-recovery.mjs" > "$work/app-recovery.log" 2>&1 || { cat "$work/app-recovery.log"; exit 1; }
cat "$work/app-recovery.log"
