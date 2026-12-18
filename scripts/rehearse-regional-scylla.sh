#!/usr/bin/env bash
# Disposable three-DC substrate rehearsal. Synthetic rows only; no ports are exposed,
# no existing volumes/networks are adopted, and no instance .env or migration is read.
set -euo pipefail
fixture="$(cd "$(dirname "${BASH_SOURCE[0]}")/../regions" && pwd)/replay_fixture.py"
# Existing Scylla installations can already consume the host AIO allowance. Fail
# before creating resources; never silently change an operator's kernel settings.
if [ -r /proc/sys/fs/aio-max-nr ] && [ -r /proc/sys/fs/aio-nr ]; then
  free_aio=$(( $(cat /proc/sys/fs/aio-max-nr) - $(cat /proc/sys/fs/aio-nr) ))
  if [ "$free_aio" -lt 262144 ]; then
    echo 'Need at least 262144 free Linux AIO slots for four disposable Scylla nodes.' >&2
    echo 'Use the Regional Scylla rehearsal workflow or provision a dedicated test host; no host settings changed.' >&2
    exit 1
  fi
fi
work=$(mktemp -d "${TMPDIR:-/tmp}/strafe-regional-XXXXXXXX")
name=$(basename "$work")
image=${REHEARSAL_SCYLLA_IMAGE:-scylladb/scylla:6.2.3@sha256:a9d904089abe9a4f8b5b893ebb5b5bf8b5a1bd0dc6658921cf05f89d3712289c}
network=""
containers=()
volumes=()
cleanup() {
  status=$?
  if [ "$status" != 0 ]; then
    for node in "${containers[@]}"; do docker logs --tail 35 "$node" >> "$work/failure.log" 2>&1 || true; done
  fi
  if ((${#containers[@]})); then docker rm -f "${containers[@]}" >/dev/null 2>&1 || true; fi
  if ((${#volumes[@]})); then docker volume rm "${volumes[@]}" >/dev/null 2>&1 || true; fi
  if [ -n "$network" ]; then docker network rm "$network" >/dev/null 2>&1 || true; fi
  echo "Evidence: $work (synthetic database only; resources removed)"
  exit "$status"
}
trap cleanup EXIT
trap 'exit 130' INT
trap 'exit 143' TERM
# Compile only the separately pinned experimental module; no production dependency.
(
  cd "$(dirname "$fixture")/cdc-reader"
  go test -race ./...
  go vet ./...
  CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -o "$work/bounded-reader" .
)
network=$(docker network create --label strafe.regional-rehearsal="$name" "$name")
record() { echo "$1" | tee -a "$work/passed.txt"; }
node_ip() { docker inspect --format '{{range .NetworkSettings.Networks}}{{.IPAddress}}{{end}}' "$1"; }
ready() {
  local address
  address=$(node_ip "$1")
  for attempt in $(seq 1 120); do
    if docker exec "$1" cqlsh "$address" -e 'SELECT data_center FROM system.local;' >/dev/null 2>&1; then return; fi
    if docker logs --tail 50 "$1" 2>&1 | grep -q 'entered FATAL state'; then
      echo "Scylla process failed during startup: $1" >&2
      return 1
    fi
    sleep 2
  done
  echo "Scylla readiness timed out: $1" >&2
  return 1
}
cql() { local address; address=$(node_ip "$1"); docker exec "$1" cqlsh "$address" -e "$2"; }
start() {
  local dc=$1 seed=${2:-} label=${3:-$1} volume node
  node="$name-$label"
  mkdir -p "$work/$label"
  printf 'dc=%s\nrack=rack1\nprefer_local=true\n' "$dc" > "$work/$label/cassandra-rackdc.properties"
  volume=$(docker volume create --label strafe.regional-rehearsal="$name")
  volumes+=("$volume")
  containers+=("$node")
  args=(--smp 1 --memory 1G --overprovisioned 1 --developer-mode 1 --endpoint-snitch GossipingPropertyFileSnitch)
  if [ -n "$seed" ]; then args+=(--seeds "$seed"); fi
  docker run -d --name "$node" --network "$network" --label strafe.regional-rehearsal="$name" \
    -v "$volume:/var/lib/scylla" -v "$work/$label/cassandra-rackdc.properties:/etc/scylla/cassandra-rackdc.properties:ro" \
    "$image" "${args[@]}" >/dev/null
  echo "Waiting for synthetic DC $dc"
  ready "$node"
}
echo "$image" > "$work/image.txt"
start dallas
seed=$(docker inspect --format '{{range .NetworkSettings.Networks}}{{.IPAddress}}{{end}}' "$name-dallas")
start germany "$seed"
start third "$seed"
dallas="$name-dallas"; germany="$name-germany"; third="$name-third"
# Three real data replicas, not a data-less witness. QUORUM needs any two.
for attempt in $(seq 1 60); do
  if docker exec "$dallas" nodetool status | tee "$work/topology.txt" | awk '$1=="UN" {n++} END {exit n!=3}'; then break; fi
  if [ "$attempt" = 60 ]; then echo 'Three nodes did not become healthy' >&2; exit 1; fi
  sleep 2
 done
cql "$dallas" "CREATE KEYSPACE regional_fixture WITH replication = {'class':'NetworkTopologyStrategy','dallas':1,'germany':1,'third':1} AND tablets = {'enabled': false}; CREATE TABLE regional_fixture.probe (key text PRIMARY KEY, value text); CREATE TABLE regional_fixture.claims (key text PRIMARY KEY, value text); CREATE TABLE regional_fixture.delivery_probe (key text PRIMARY KEY, value text) WITH cdc = {'enabled':true,'ttl':600};" > "$work/schema.txt"
for node in "$dallas" "$germany" "$third"; do
  for attempt in $(seq 1 30); do
    if cql "$node" 'SELECT * FROM regional_fixture.probe; SELECT * FROM regional_fixture.claims;' >/dev/null 2>&1; then break; fi
    if [ "$attempt" = 30 ]; then exit 1; fi
    sleep 2
  done
 done
write() { cql "$1" "CONSISTENCY QUORUM; INSERT INTO regional_fixture.probe (key,value) VALUES ('opaque-fixture','$2');" >/dev/null; }
read_value() { cql "$1" "CONSISTENCY QUORUM; SELECT value FROM regional_fixture.probe WHERE key='opaque-fixture';" | grep -Fq "$2"; }
# Race two real global SERIAL claims. Exactly one INSERT IF NOT EXISTS may win.
cql "$dallas" "CONSISTENCY QUORUM; SERIAL CONSISTENCY SERIAL; INSERT INTO regional_fixture.claims (key,value) VALUES ('one-claim','dallas') IF NOT EXISTS;" > "$work/claim-dallas.txt" &
first_claim=$!
cql "$germany" "CONSISTENCY QUORUM; SERIAL CONSISTENCY SERIAL; INSERT INTO regional_fixture.claims (key,value) VALUES ('one-claim','germany') IF NOT EXISTS;" > "$work/claim-germany.txt" &
second_claim=$!
wait "$first_claim"
wait "$second_claim"
winners=$(grep -hE '^[[:space:]]*True([[:space:]]*\||[[:space:]]*$)' "$work/claim-dallas.txt" "$work/claim-germany.txt" | wc -l)
[ "$winners" -eq 1 ] || { echo 'Global SERIAL claim did not have exactly one winner' >&2; exit 1; }
record 'global_serial_claim_has_one_winner'
write "$dallas" initial
read_value "$germany" initial
read_value "$third" initial
record 'cross_region_quorum_read_write'
# CDC feasibility only: a lagging reader finds database-captured changes without an
# application publish. This intentionally scans a tiny synthetic log, not a proposed
# production consumer or cursor algorithm. QUORUM log reads overlap QUORUM writes.
cdc_write() { cql "$1" "CONSISTENCY QUORUM; INSERT INTO regional_fixture.delivery_probe (key,value) VALUES ('$2','$2');" > "$work/cdc-write-$2.txt"; }
cdc_read() {
  local node=$1 marker=$2
  cql "$node" 'CONSISTENCY QUORUM; SELECT JSON * FROM regional_fixture.delivery_probe_scylla_cdc_log;' > "$work/cdc-read-$marker.txt"
  grep -Fq "\"value\": \"$marker\"" "$work/cdc-read-$marker.txt"
}
cdc_write "$dallas" captured-before-reader
cdc_read "$germany" captured-before-reader
record 'cdc_change_captured_without_application_publish'
docker stop -t 10 "$dallas" >/dev/null
write "$germany" survived-dallas
read_value "$third" survived-dallas
record 'dallas_loss_survivors_read_write'
# The producing coordinator is gone before the lagging reader asks for its change.
cdc_read "$third" captured-before-reader
cdc_write "$germany" captured-with-dallas-down
cdc_read "$third" captured-with-dallas-down
record 'cdc_acknowledged_changes_readable_without_dallas'
docker start "$dallas" >/dev/null
ready "$dallas"
read_value "$dallas" survived-dallas
record 'dallas_return_observes_acknowledged_write'
docker stop -t 10 "$germany" >/dev/null
write "$dallas" survived-germany
read_value "$third" survived-germany
record 'germany_loss_survivors_read_write'
cdc_write "$dallas" captured-with-germany-down
cdc_read "$third" captured-with-germany-down
record 'cdc_acknowledged_changes_readable_without_germany'
docker start "$germany" >/dev/null
ready "$germany"
read_value "$germany" survived-germany
record 'germany_return_observes_acknowledged_write'
# The executable runs inside our third-DC container. No DB ports or operator .env.
docker cp "$work/bounded-reader" "$third:/tmp/bounded-reader" >/dev/null
docker exec -e REGIONAL_DISPOSABLE=1 -e REGIONAL_TOPOLOGY=1 -e REGIONAL_QUORUM=1 -e REGIONAL_PAUSED=1 -e REGIONAL_SCAN=1 -e REGIONAL_RANGES=1 -e REGIONAL_HOST="$(node_ip "$third")" "$third" /tmp/bounded-reader > "$work/bounded-reader.jsonl" 2>&1 &
reader_pid=$!
for attempt in $(seq 1 100); do
  if docker exec "$third" test -f /tmp/strafe-cdc-bootstrap-ready; then break; fi
  if ! kill -0 "$reader_pid" 2>/dev/null || [ "$attempt" = 100 ]; then
    cat "$work/bounded-reader.jsonl"; echo 'Reader did not reach bootstrap barrier' >&2; exit 1
  fi
  sleep 2
 done
# Same third DC, RF remains one there: four nodes do not mean four data replicas.
start third "$seed" third-extra
extra="$name-third-extra"
for attempt in $(seq 1 60); do
  if docker exec "$dallas" nodetool status | tee "$work/topology-after-bootstrap.txt" | awk '$1=="UN" {n++} END {exit n!=4}'; then break; fi
  if [ "$attempt" = 60 ]; then echo 'Fourth node did not join' >&2; exit 1; fi
  sleep 2
 done
docker exec "$third" touch /tmp/strafe-cdc-bootstrap-done
for attempt in $(seq 1 180); do
  if docker exec "$third" test -f /tmp/strafe-cdc-quorum-ready; then break; fi
  if ! kill -0 "$reader_pid" 2>/dev/null || [ "$attempt" = 180 ]; then
    cat "$work/bounded-reader.jsonl"; echo 'Reader did not reach quorum barrier' >&2; exit 1
  fi
  sleep 2
 done
# The two third-DC nodes together hold only ONE replica per partition.
docker stop -t 10 "$dallas" "$germany" >/dev/null
cql "$third" 'SELECT data_center FROM system.local;' > "$work/quorum-survivor.txt"
if cql "$third" "CONSISTENCY QUORUM; SELECT value FROM regional_fixture.probe WHERE key='opaque-fixture';" > "$work/quorum-read-refused.txt" 2>&1; then
  echo 'Survivor acknowledged a read without quorum' >&2; exit 1
fi
grep -Eq 'Unavailable|ReadTimeout|ReadFailure|OperationTimedOut' "$work/quorum-read-refused.txt"
docker exec "$third" touch /tmp/strafe-cdc-quorum-down
for attempt in $(seq 1 60); do
  if docker exec "$third" test -f /tmp/strafe-cdc-quorum-checked; then break; fi
  if ! kill -0 "$reader_pid" 2>/dev/null || [ "$attempt" = 60 ]; then
    cat "$work/bounded-reader.jsonl"; echo 'Reader did not prove quorum-loss fencing' >&2; exit 1
  fi
  sleep 2
 done
docker start "$dallas" "$germany" >/dev/null
ready "$dallas"
ready "$germany"
for attempt in $(seq 1 40); do
  if cql "$third" "CONSISTENCY QUORUM; SELECT value FROM regional_fixture.bounded_probe WHERE key='same-partition';" > "$work/quorum-restored.txt" 2>&1; then break; fi
  if [ "$attempt" = 40 ]; then echo 'Authoritative read did not recover' >&2; exit 1; fi
  sleep 2
 done
grep -Fq 'pending-before-quorum-loss' "$work/quorum-restored.txt"
docker exec "$third" touch /tmp/strafe-cdc-quorum-restored
if wait "$reader_pid"; then
  cat "$work/bounded-reader.jsonl"
else
  cat "$work/bounded-reader.jsonl"; exit 1
fi
record 'bounded_cdc_real_bootstrap_generation_switch_and_saved_restart'
record 'live_cdc_quorum_loss_refuses_progress_and_recovers_pending_marker'
record 'paused_writer_below_cursor_recovered_by_idempotent_partition_reconciliation'
record 'canonical_full_ring_scan_resumes_and_recurs_without_partition_manifest'
record 'bounded_token_range_rounds_and_competing_worker_handoff'

# Restart real child processes against actual captured CDC rows. All acknowledged
# fixture inserts are finished: the manifest is closed, not a live-stream watermark.
cql "$third" 'CONSISTENCY QUORUM; SELECT JSON * FROM regional_fixture.delivery_probe_scylla_cdc_log;' > "$work/replay-input.txt"
python3 "$fixture" rehearse "$work/replay-input.txt" "$work" | tee -a "$work/passed.txt"
# Real log expiration, not a fabricated expired timestamp. Base data has no TTL.
cql "$third" "CREATE TABLE regional_fixture.expiry_probe (key text PRIMARY KEY, value text) WITH cdc = {'enabled':true,'ttl':8};" > "$work/expiry-schema.txt"
cql "$third" "CONSISTENCY QUORUM; INSERT INTO regional_fixture.expiry_probe (key,value) VALUES ('expires-from-log','base-remains'); SELECT JSON * FROM regional_fixture.expiry_probe_scylla_cdc_log;" > "$work/expiry-before.txt"
python3 "$fixture" manifest "$work/expiry-before.txt" "$work/expiry-manifest.json"
for attempt in $(seq 1 30); do
  cql "$third" 'CONSISTENCY QUORUM; SELECT JSON * FROM regional_fixture.expiry_probe_scylla_cdc_log;' > "$work/expiry-after.txt"
  if ! grep -q '"cdc$stream_id"' "$work/expiry-after.txt"; then break; fi
  if [ "$attempt" = 30 ]; then echo 'CDC retention did not expire within fixture budget' >&2; exit 1; fi
  sleep 2
 done
if python3 "$fixture" consume "$work/expiry-after.txt" "$work/expiry-manifest.json" "$work/expired.sqlite"; then
  echo 'Expired known history was accepted' >&2; exit 1
else
  status=$?
  [ "$status" -eq 42 ] || exit "$status"
fi
[ ! -e "$work/expired.sqlite" ] || { echo 'Fenced reader created effect state' >&2; exit 1; }
cql "$third" "CONSISTENCY QUORUM; SELECT value FROM regional_fixture.expiry_probe WHERE key='expires-from-log';" > "$work/expiry-base.txt"
grep -Fq 'base-remains' "$work/expiry-base.txt"
record 'actual_cdc_expiry_fences_known_manifest_while_base_row_remains'
# Separate process/deadline after CDC capture/retention assertions. Source rows in
# scan_source have no TTL, so this longer fault phase never extends CDC policy.
docker exec -e REGIONAL_DISPOSABLE=1 -e REGIONAL_RANGE_FAULT=controller -e REGIONAL_HOST="$(node_ip "$third")" "$third" /tmp/bounded-reader > "$work/range-faults.jsonl" 2>&1 &
rangefault_pid=$!
for attempt in $(seq 1 100); do
  if docker exec "$third" test -f /tmp/strafe-range-fault/quorum-ready; then break; fi
  if ! kill -0 "$rangefault_pid" 2>/dev/null || [ "$attempt" = 100 ]; then
    cat "$work/range-faults.jsonl"; echo 'Range fault worker did not reach outage barrier' >&2; exit 1
  fi
  sleep 2
 done
docker stop -t 10 "$dallas" "$germany" >/dev/null
cql "$third" 'SELECT data_center FROM system.local;' > "$work/range-fault-survivor.txt"
if cql "$third" "CONSISTENCY QUORUM; SELECT value FROM regional_fixture.probe WHERE key='opaque-fixture';" > "$work/range-fault-quorum-refused.txt" 2>&1; then
  echo 'Range fault survivor acknowledged without quorum' >&2; exit 1
fi
grep -Eq 'Unavailable|ReadTimeout|ReadFailure|OperationTimedOut' "$work/range-fault-quorum-refused.txt"
docker exec "$third" touch /tmp/strafe-range-fault/quorum-down
for attempt in $(seq 1 60); do
  if docker exec "$third" test -f /tmp/strafe-range-fault/quorum-checked; then break; fi
  if ! kill -0 "$rangefault_pid" 2>/dev/null || [ "$attempt" = 60 ]; then
    cat "$work/range-faults.jsonl"; echo 'Range fault worker did not refuse unavailable authority' >&2; exit 1
  fi
  sleep 2
 done
docker start "$dallas" "$germany" >/dev/null
ready "$dallas"
ready "$germany"
for attempt in $(seq 1 40); do
  if cql "$third" "CONSISTENCY QUORUM; SELECT value FROM regional_fixture.probe WHERE key='opaque-fixture';" > "$work/range-fault-quorum-restored.txt" 2>&1; then break; fi
  if [ "$attempt" = 40 ]; then echo 'Range fault quorum did not recover' >&2; exit 1; fi
  sleep 2
 done
docker exec "$third" touch /tmp/strafe-range-fault/quorum-restored
if wait "$rangefault_pid"; then
  cat "$work/range-faults.jsonl"
else
  cat "$work/range-faults.jsonl"; exit 1
fi
record 'range_worker_sigkill_replays_without_duplicate_receipts'
record 'range_source_progress_and_handoff_refuse_without_quorum_then_recover'
docker exec -e REGIONAL_DISPOSABLE=1 -e REGIONAL_RANGE_FAULT=uncertain -e REGIONAL_HOST="$(node_ip "$third")" "$third" /tmp/bounded-reader > "$work/uncertain-transitions.jsonl" 2>&1
cat "$work/uncertain-transitions.jsonl"
record 'uncertain_handoff_and_checkpoint_resolve_with_serial_reads'
if docker exec -e REGIONAL_DISPOSABLE=1 -e REGIONAL_RANGE_FAULT=durable -e REGIONAL_HOST="$(node_ip "$third")" "$third" /tmp/bounded-reader > "$work/durable-plans.jsonl" 2>&1; then
  cat "$work/durable-plans.jsonl"
else
  cat "$work/durable-plans.jsonl"; exit 1
fi
record 'durable_plans_recovered_by_fresh_processes_after_controller_sigkill'
if docker exec -e REGIONAL_DISPOSABLE=1 -e REGIONAL_RANGE_FAULT=scheduler -e REGIONAL_HOST="$(node_ip "$third")" "$third" /tmp/bounded-reader > "$work/scheduler.jsonl" 2>&1; then
  cat "$work/scheduler.jsonl"
else
  cat "$work/scheduler.jsonl"; exit 1
fi
record 'scheduler_discovers_random_jobs_and_resumes_after_sigkill_without_restarting_finished_work'
# Recovery-plan availability is tested separately from source checkpoint outages.
docker exec -e REGIONAL_DISPOSABLE=1 -e REGIONAL_RANGE_FAULT=plan-faults -e REGIONAL_HOST="$(node_ip "$third")" "$third" /tmp/bounded-reader > "$work/plan-faults.jsonl" 2>&1 &
planfault_pid=$!
for attempt in $(seq 1 100); do
  if docker exec "$third" test -f /tmp/strafe-plan-faults/quorum-ready; then break; fi
  if ! kill -0 "$planfault_pid" 2>/dev/null || [ "$attempt" = 100 ]; then
    cat "$work/plan-faults.jsonl"; echo 'Plan fault controller did not reach outage barrier' >&2; exit 1
  fi
  sleep 2
 done
docker stop -t 10 "$dallas" "$germany" >/dev/null
cql "$third" 'SELECT data_center FROM system.local;' > "$work/plan-fault-survivor.txt"
if cql "$third" "CONSISTENCY QUORUM; SELECT value FROM regional_fixture.probe WHERE key='opaque-fixture';" > "$work/plan-fault-quorum-refused.txt" 2>&1; then
  echo 'Plan fault survivor acknowledged without quorum' >&2; exit 1
fi
grep -Eq 'Unavailable|ReadTimeout|ReadFailure|OperationTimedOut' "$work/plan-fault-quorum-refused.txt"
docker exec "$third" touch /tmp/strafe-plan-faults/quorum-down
for attempt in $(seq 1 60); do
  if docker exec "$third" test -f /tmp/strafe-plan-faults/quorum-checked; then break; fi
  if ! kill -0 "$planfault_pid" 2>/dev/null || [ "$attempt" = 60 ]; then
    cat "$work/plan-faults.jsonl"; echo 'Plan fault controller did not refuse unavailable authority' >&2; exit 1
  fi
  sleep 2
 done
docker start "$dallas" "$germany" >/dev/null
ready "$dallas"
ready "$germany"
for attempt in $(seq 1 40); do
  if cql "$third" "CONSISTENCY QUORUM; SELECT value FROM regional_fixture.probe WHERE key='opaque-fixture';" > "$work/plan-fault-quorum-restored.txt" 2>&1; then break; fi
  if [ "$attempt" = 40 ]; then echo 'Plan fault quorum did not recover' >&2; exit 1; fi
  sleep 2
 done
docker exec "$third" touch /tmp/strafe-plan-faults/quorum-restored
if wait "$planfault_pid"; then
  cat "$work/plan-faults.jsonl"
else
  cat "$work/plan-faults.jsonl"; exit 1
fi
record 'competing_plan_stage_commit_retire_and_recovery_processes_have_one_winner'
record 'lost_plan_stage_and_retirement_replies_preserve_exact_authoritative_recovery'
record 'plan_stage_and_retirement_refuse_without_quorum_then_recover_exact_state'
if docker exec -e REGIONAL_DISPOSABLE=1 -e REGIONAL_RANGE_FAULT=grants -e REGIONAL_HOST="$(node_ip "$third")" "$third" /tmp/bounded-reader > "$work/takeover-grants.jsonl" 2>&1; then
  cat "$work/takeover-grants.jsonl"
else
  cat "$work/takeover-grants.jsonl"; exit 1
fi
record 'one_use_takeover_grants_fence_competing_starts_and_unauthorized_restarts'
record 'four_scheduler_sigkills_preserve_bounded_range_turns_then_authorized_resume'
if docker exec -e REGIONAL_DISPOSABLE=1 -e REGIONAL_RANGE_FAULT=grant-faults -e REGIONAL_HOST="$(node_ip "$third")" "$third" /tmp/bounded-reader > "$work/grant-faults.jsonl" 2>&1; then
  cat "$work/grant-faults.jsonl"
else
  cat "$work/grant-faults.jsonl"; exit 1
fi
record 'grant_issue_consume_crashes_and_lost_replies_recover_without_reusing_authority'
record 'grant_issue_consume_refuse_without_quorum_then_recover_exact_authority'
# A separate labelled worker, not a database container, is disconnected and
# stopped by the verified local adapter. Host controller never adopts live data.
worker="$name-worker"
containers+=("$worker")
mkdir -m 700 "$work/fence-control"
worker_owner=$(python3 -c 'import uuid; print(uuid.uuid4())')
worker_id=$(docker create --name "$worker" --network "$network" --restart=no --user "$(id -u):$(id -g)" \
  --label strafe.regional-rehearsal="$name" --label strafe.worker-owner="$worker_owner" \
  --label strafe.worker-task=118 --label strafe.worker-epoch=2 \
  --entrypoint /tmp/bounded-reader -v "$work/bounded-reader:/tmp/bounded-reader:ro" \
  -v "$work/fence-control:/tmp/strafe-worker-fence" \
  -e REGIONAL_DISPOSABLE=1 -e REGIONAL_RANGE_FAULT=fence-worker \
  -e REGIONAL_HOST="$(node_ip "$third")" -e REGIONAL_FENCE_OWNER="$worker_owner" \
  -e REGIONAL_FENCE_DIR=/tmp/strafe-worker-fence "$image")
if REGIONAL_DISPOSABLE=1 REGIONAL_RANGE_FAULT=fence-controller REGIONAL_HOST="$(node_ip "$third")" \
  REGIONAL_FENCE_CONTAINER="$worker_id" REGIONAL_FENCE_REHEARSAL="$name" \
  REGIONAL_FENCE_OWNER="$worker_owner" REGIONAL_FENCE_NETWORK="$network" \
  REGIONAL_FENCE_DIR="$work/fence-control" "$work/bounded-reader" > "$work/worker-fence.jsonl" 2>&1; then
  cat "$work/worker-fence.jsonl"
else
  cat "$work/worker-fence.jsonl"; docker logs "$worker"; exit 1
fi
record 'live_disconnected_worker_refuses_takeover_until_verified_exact_generation_stop'
record 'verified_replacement_finishes_and_restarted_stale_worker_cannot_change_progress'
docker stop -t 10 "$germany" "$third" "$extra" >/dev/null
# Prove Dallas is running, then require the acknowledged-write path to refuse no quorum.
cql "$dallas" 'SELECT data_center FROM system.local;' >/dev/null
if write "$dallas" must-not-acknowledge > "$work/minority.txt" 2>&1; then
  echo 'Minority node acknowledged a QUORUM write' >&2; exit 1
fi
if ! grep -Eq 'Unavailable|WriteTimeout|WriteFailure|OperationTimedOut' "$work/minority.txt"; then
  echo 'Minority failed for an unexpected reason; inspect minority.txt' >&2; exit 1
fi
record 'minority_refuses_quorum_write'
# A timeout may leave an unacknowledged write behind; do not assert rollback/exactly-once.
record 'PASS: substrate, CDC capture and closed-manifest crash replay only; no application, open-stream checkpoint, Redis or WAN certification'
