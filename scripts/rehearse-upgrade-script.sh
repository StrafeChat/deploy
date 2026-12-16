#!/usr/bin/env bash
# Runs the operator's scripts/upgrade-scylla.sh end to end against a throwaway compose
# project built from this repository's own scylla service: a populated 5.4 database is
# upgraded to 6.2 by the script, checked, then put back with --restore and checked again.
#
#   rehearse-upgrade-script.sh
#
# Synthetic data only. The project gets its own name, so it never shares a container,
# volume or network with an instance; cleanup removes the project and its volumes.
set -euo pipefail

repo=$(cd "$(dirname "$0")/.." && pwd)
work=$(mktemp -d "${TMPDIR:-/tmp}/strafe-upgrade-script-XXXXXXXX")
project=$(basename "$work" | tr '[:upper:]' '[:lower:]')
legacy='scylladb/scylla:5.4@sha256:93b06e308da821c929162b747b8293f12c46028be60ceb46daf3d1bc2fc7173a'

cleanup() {
  status=$?
  if [ "$status" != 0 ]; then (cd "$work" && docker compose logs --tail 80 scylla) || true; fi
  (cd "$work" && docker compose down -v --remove-orphans) >/dev/null 2>&1 || true
  exit "$status"
}
trap cleanup EXIT
say() { printf '\n== %s\n' "$*"; }

# The real scylla service, verbatim, plus a client container on the same internal network.
mkdir -p "$work/scripts"
cp "$repo/scripts/upgrade-scylla.sh" "$work/scripts/"
python3 - "$repo/docker-compose.yml" "$work/docker-compose.yml" "$legacy" <<'EOF'
import re, sys
src, dst, legacy = sys.argv[1:]
block = re.search(r'\n  scylla:\n.*?\n(?=  [a-z])', open(src).read(), re.S).group(0)
open(dst, 'w').write(f"""services:{block}
  client:
    image: {legacy}
    entrypoint: ["sleep", "infinity"]
    networks: [database]

volumes:
  scylla-data:
networks:
  database:
    internal: true
""")
EOF
# An instance from before SCYLLA_IMAGE existed has no such line: the compose fallback
# must keep it on 5.4.
printf 'COMPOSE_PROJECT_NAME=%s\nSCYLLA_SMP=1\nSCYLLA_MEMORY=1G\n' "$project" > "$work/.env"
cd "$work"

cql() {
  local address
  address=$(docker inspect --format '{{range .NetworkSettings.Networks}}{{.IPAddress}} {{end}}' "$(docker compose ps -q scylla)" | awk '{print $1}')
  docker compose exec -T client cqlsh "$address" -e "$1"
}
rows() {
  cql "SELECT JSON id, body FROM fixture.messages;" | sed -n 's/^ *\({.*}\) *$/\1/p' | sort
  cql "SELECT JSON total FROM fixture.counts WHERE id = 1;" | sed -n 's/^ *\({.*}\) *$/\1/p'
  cql "SELECT JSON owner FROM fixture.claims WHERE name = 'claimed';" | sed -n 's/^ *\({.*}\) *$/\1/p'
}
release() { docker compose exec -T scylla curl -sf http://localhost:10000/storage_service/scylla_release_version | tr -d '"'; }

say "A pre-SCYLLA_IMAGE instance starts on the compose fallback"
docker compose up -d --wait --wait-timeout 600
[[ "$(release)" == 5.4.* ]] || { echo "expected 5.4, got $(release)" >&2; exit 1; }
cql "CREATE KEYSPACE fixture WITH replication = {'class': 'SimpleStrategy', 'replication_factor': 1};
CREATE TABLE fixture.messages (id bigint PRIMARY KEY, body text);
CREATE TABLE fixture.counts (id int PRIMARY KEY, total counter);
CREATE TABLE fixture.claims (name text PRIMARY KEY, owner bigint);
INSERT INTO fixture.messages (id, body) VALUES (1, 'opaque-ciphertext-fixture');
INSERT INTO fixture.messages (id, body) VALUES (2, 'second');
UPDATE fixture.counts SET total = total + 7 WHERE id = 1;
INSERT INTO fixture.claims (name, owner) VALUES ('claimed', 42) IF NOT EXISTS;"
rows > before.txt
cat before.txt
[ "$(wc -l < before.txt)" = 4 ]

say "upgrade-scylla.sh --yes"
bash scripts/upgrade-scylla.sh --yes | tee upgrade.txt
grep -q 'consistent topology is on' upgrade.txt
[[ "$(release)" == 6.2.3* ]] || { echo "expected 6.2.3, got $(release)" >&2; exit 1; }
grep -q '^SCYLLA_IMAGE=scylladb/scylla:6.2.3@sha256:' .env
[[ "$(docker compose exec -T scylla curl -sf http://localhost:10000/storage_service/raft_topology/upgrade)" == *'"done"'* ]]
rows > after.txt
cmp before.txt after.txt
# Writes still work on the new release: a counter keeps its total, a claim stays single.
cql "UPDATE fixture.counts SET total = total + 1 WHERE id = 1;"
[[ "$(cql "SELECT total FROM fixture.counts WHERE id = 1;")" == *" 8"* ]]
[[ "$(cql "INSERT INTO fixture.claims (name, owner) VALUES ('claimed', 99) IF NOT EXISTS;")" == *False* ]]
ls -l backups

say "Running it again is a no-op"
bash scripts/upgrade-scylla.sh --yes | tee rerun.txt
grep -q 'nothing to do' rerun.txt

say "--restore puts the 5.4 backup back"
backup=$(ls backups/scylla-data-5.4.*.tar)
grep -qx "$legacy" "$backup.image"
bash scripts/upgrade-scylla.sh --yes --restore "$backup"
[[ "$(release)" == 5.4.* ]] || { echo "expected 5.4 after restore, got $(release)" >&2; exit 1; }
grep -qx "SCYLLA_IMAGE=$legacy" .env
rows > restored.txt
cmp before.txt restored.txt

echo
echo "PASS: upgrade-scylla.sh moved a populated 5.4 database to 6.2.3 one release at a time"
echo "  (consistent topology on, rows/counter/LWT intact, .env updated), a re-run was a no-op,"
echo "  and --restore put the pre-upgrade backup back on 5.4 with identical rows."
