#!/usr/bin/env bash
# Whole-instance backup and restore, including the state that is NOT in the database:
# Nebula's uploads (nebula-data), the federation signing key (federation-data) and the
# secrets in .env (TOTP_ENCRYPTION_KEY, NEBULA_UPLOAD_SECRET, ...).
#
#   rehearse-instance-restore.sh CANDIDATE_DEPLOY CANDIDATE_EQUINOX CANDIDATE_NEBULA \
#       [BASELINE_DEPLOY BASELINE_EQUINOX BASELINE_NEBULA]
#
# It runs this repository's docker-compose.yml (database, Redis, Nebula, migrations, API;
# no Caddy, web, gateway or voice) under a throwaway project name with a freshly generated
# .env, uses the instance through its real HTTP API, backs it up the way the README tells
# an operator to, deletes the original volumes, restores everything into a second project
# and checks what came back. Given a baseline, the instance is populated on the baseline
# (deploy compose + Equinox + Nebula) and restored onto the candidate, so the same run is
# also a previous-version -> candidate upgrade on populated volumes.
#
# Synthetic data only. Every container, volume and network belongs to the two compose
# projects this invocation names (strafe-restore-<random>); nothing else is touched.
set -euo pipefail

candidate_deploy=$(realpath "${1:?usage: rehearse-instance-restore.sh DEPLOY EQUINOX NEBULA [BASE_DEPLOY BASE_EQUINOX BASE_NEBULA]}")
candidate_equinox=$(realpath "${2:?candidate equinox checkout}")
candidate_nebula=$(realpath "${3:?candidate nebula checkout}")
if [ $# -ge 6 ]; then
  baseline_deploy=$(realpath "$4"); baseline_equinox=$(realpath "$5"); baseline_nebula=$(realpath "$6")
  mode=upgrade
else
  baseline_deploy=$candidate_deploy; baseline_equinox=$candidate_equinox; baseline_nebula=$candidate_nebula
  mode=restore
fi
for d in "$candidate_deploy" "$baseline_deploy"; do test -f "$d/docker-compose.yml"; done
for d in "$candidate_equinox" "$baseline_equinox"; do test -f "$d/cmd/migrate/main.go"; done
for d in "$candidate_nebula" "$baseline_nebula"; do test -f "$d/Dockerfile"; done

utility_image=${REHEARSAL_UTILITY_IMAGE:-alpine:3.24}
work=$(mktemp -d "${TMPDIR:-/tmp}/strafe-restore-XXXXXXXX")
evidence=${REHEARSAL_EVIDENCE_DIR:-$work/evidence}
mkdir -p "$evidence" "$work/backup"
suffix=$(basename "$work" | tr 'A-Z' 'a-z' | tr -cd 'a-z0-9')
original="strafe-restore-${suffix}-a"
restored="strafe-restore-${suffix}-b"
volumes=(scylla-data redis-data nebula-data federation-data)
services=(scylla redis nebula equinox-migrations equinox-api)
active_project=""

# Ports for this run only; the real compose file publishes neither.
cat > "$work/ports.override.yml" <<'EOF'
services:
  equinox-api:
    ports: ["127.0.0.1::4000"]
  nebula:
    ports: ["127.0.0.1::4010"]
EOF

dc() {
  # dc PROJECT DEPLOY_DIR ENV_FILE compose-args...
  docker compose -p "$1" --project-directory "$2" -f "$2/docker-compose.yml" \
    -f "$work/ports.override.yml" --env-file "$3" "${@:4}"
}
dca() { dc "$original" "$baseline_deploy" "$work/original.env" "$@"; }
dcb() { dc "$restored" "$candidate_deploy" "$work/restored.env" "$@"; }

cleanup() {
  status=$?
  for p in "$original" "$restored"; do
    if [ "$status" != 0 ] && [ -n "$(docker compose -p "$p" ps -a -q 2>/dev/null)" ]; then
      docker compose -p "$p" logs --no-color --tail 80 2>/dev/null || true
    fi
  done
  # Projects with unique random names: their containers, networks and volumes are this run's.
  if docker compose ls -a -q 2>/dev/null | grep -Fxq "$original"; then
    dca down -v --remove-orphans >/dev/null 2>&1 || true
  fi
  if docker compose ls -a -q 2>/dev/null | grep -Fxq "$restored"; then
    dcb down -v --remove-orphans >/dev/null 2>&1 || true
  fi
  for v in "${volumes[@]}"; do
    for p in "$original" "$restored"; do
      if docker volume inspect "${p}_$v" >/dev/null 2>&1 &&
        [ "$(docker volume inspect -f '{{index .Labels "com.docker.compose.project"}}' "${p}_$v")" = "$p" ]; then
        docker volume rm "${p}_$v" >/dev/null 2>&1 || true
      fi
    done
  done
  echo "Rehearsal workspace: $work (synthetic data only); evidence in $evidence"
  exit "$status"
}
trap cleanup EXIT

say() { printf '\n== %s\n' "$*"; }
set_env() {
  # set_env FILE KEY VALUE - replace or append one setting.
  local file=$1 key=$2 value=$3
  sed -i "/^${key}=/d" "$file"
  printf '%s=%s\n' "$key" "$value" >> "$file"
}
port_of() { local p; p=$("$1" port "$2" "$3" | awk 'NR==1{print; exit}'); printf '%s' "${p##*:}"; }
wait_http() {
  for _ in $(seq 1 120); do
    if curl -sf "$1" >/dev/null 2>&1; then return; fi
    sleep 2
  done
  echo "$1 did not answer" >&2
  return 1
}
redis_state() {
  # The sentinel plus every persisted snowflake clock (the durable ID reservation ledger).
  "$1" exec -T redis sh -c '
    redis-cli GET rehearsal:sentinel
    for k in $(redis-cli --scan --pattern "*cluster:snowflake-clock:*" | sort); do
      printf "%s " "$k"; redis-cli HGETALL "$k" | tr "\n" " "; echo
    done'
}
cql_rows() {
  "$1" exec -T scylla sh -c 'cqlsh "$(hostname -i | cut -d" " -f1)" -e "$0"' "$2" |
    sed -n 's/^ *\({.*}\) *$/\1/p' | sort
}
volume_manifest() {
  docker run --rm -v "$1:/v:ro" "$utility_image" sh -c 'cd /v && find . -type f ! -path "./lost+found/*" -exec sha256sum {} + | sort -k2'
}

# A small client for the instance's own HTTP API. Standard library only.
cat > "$work/client.py" <<'PY'
import base64, hashlib, hmac, json, os, struct, sys, time, urllib.error, urllib.request, uuid, zlib

api, nebula, state_path, action = sys.argv[1:5]

def call(method, path, body=None, token=None, raw=None, ctype=None, ok=(200, 201)):
    headers = {"User-Agent": "strafe-restore-rehearsal"}
    data = None
    if raw is not None:
        data, headers["Content-Type"] = raw, ctype
    elif body is not None:
        data, headers["Content-Type"] = json.dumps(body).encode(), "application/json"
    if token:
        headers["Authorization"] = "Bearer " + token
    req = urllib.request.Request(api + path, data=data, method=method, headers=headers)
    try:
        with urllib.request.urlopen(req, timeout=30) as r:
            status, payload = r.status, r.read()
    except urllib.error.HTTPError as e:
        status, payload = e.code, e.read()
    if ok and status not in ok:
        raise SystemExit(f"{method} {path}: HTTP {status} {payload[:300]!r}")
    return status, (json.loads(payload) if payload[:1] in (b"{", b"[") else payload)

def totp(secret, step):
    key = base64.b32decode(secret.upper() + "=" * (-len(secret) % 8))
    mac = hmac.new(key, struct.pack(">Q", step), hashlib.sha1).digest()
    o = mac[-1] & 0x0F
    return "%06d" % ((struct.unpack(">I", mac[o:o + 4])[0] & 0x7FFFFFFF) % 1000000)

def fresh_step(not_step):
    while int(time.time()) // 30 == not_step:
        time.sleep(1)
    return int(time.time()) // 30

def png(seed):
    w = h = 16
    rows = b"".join(b"\x00" + hashlib.sha256(seed + bytes([y])).digest()[:w * 3 // 2] * 2 for y in range(h))
    def chunk(t, d):
        return struct.pack(">I", len(d)) + t + d + struct.pack(">I", zlib.crc32(t + d) & 0xFFFFFFFF)
    return (b"\x89PNG\r\n\x1a\n" + chunk(b"IHDR", struct.pack(">IIBBBBB", w, h, 8, 2, 0, 0, 0))
            + chunk(b"IDAT", zlib.compress(rows)) + chunk(b"IEND", b""))

def nebula_get(url):
    key = url.split("/v1/", 1)[1]
    with urllib.request.urlopen(nebula + "/v1/" + key, timeout=30) as r:
        return r.read()

def login(email, password):
    _, r = call("POST", "/auth/login", {"email": email, "password": password})
    return r

def snapshot(s, token):
    """Everything the restore must bring back, as the API reports it."""
    _, me = call("GET", "/users/@me", token=token)
    _, wk = call("GET", "/.well-known/strafe")
    _, devices = call("GET", "/devices", token=token)
    _, recovery = call("GET", "/devices/backup/recovery", token=token)
    _, keys = call("GET", "/devices/backup/keys?version=" + s["backup_version"], token=token)
    avatar = nebula_get(me["avatar"])
    return {
        "user_id": me["id"], "username": me["username"], "avatar_url": me["avatar"],
        "avatar_sha256": hashlib.sha256(avatar).hexdigest(),
        "federation_key_id": wk["key_id"], "federation_public_key": wk["public_key"],
        "device_ids": sorted(d["device_id"] for d in devices),
        "backup_wrapped_private_key": recovery.get("wrapped_private_key"),
        "backup_auth_data": recovery.get("auth_data"),
        "backup_keys": keys,
    }

if action == "seed":
    run = uuid.uuid4().hex[:10]
    s = {"email": f"restore-{run}@rehearsal-mail.org", "username": f"restore{run}",
         "password": "rehearsal-" + uuid.uuid4().hex}
    call("POST", "/auth/register", {"email": s["email"], "username": s["username"],
         "password": s["password"], "date_of_birth": "1990-01-01T00:00:00Z"})
    token = login(s["email"], s["password"])["token"]
    s["token"] = token
    _, setup = call("POST", "/users/@me/2fa/totp/setup", {}, token=token)
    s["totp_secret"] = setup["secret"]
    step = int(time.time()) // 30
    call("POST", "/users/@me/2fa/totp/enable", {"code": totp(setup["secret"], step)}, token=token)
    s["totp_enabled_step"] = step
    image = png(run.encode())
    boundary = "----strafe" + run
    body = (f"--{boundary}\r\nContent-Disposition: form-data; name=\"file\"; filename=\"avatar.png\"\r\n"
            f"Content-Type: image/png\r\n\r\n").encode() + image + f"\r\n--{boundary}--\r\n".encode()
    _, me = call("POST", "/users/@me/avatar", raw=body, ctype="multipart/form-data; boundary=" + boundary, token=token)
    s["uploaded_sha256"] = hashlib.sha256(image).hexdigest()
    call("POST", "/devices", {}, token=token)
    _, v = call("POST", "/devices/backup/version", {
        "algorithm": "m.megolm_backup.v1.curve25519-aes-sha2",
        "auth_data": {"public_key": "rehearsal-public-" + run},
        "wrapped_private_key": "rehearsal-wrapped-" + uuid.uuid4().hex,
        "salt": "rehearsal-salt-" + run, "password": s["password"]}, token=token)
    s["backup_version"] = v["version"]
    call("PUT", "/devices/backup/keys?version=" + v["version"], {"rooms": {"!rehearsal:restore.example": {"sessions": {
        "session-" + run: {"first_message_index": 0, "forwarded_count": 0, "is_verified": True,
                           "session_data": {"ciphertext": uuid.uuid4().hex, "mac": run, "ephemeral": run}}}}}}, token=token)
    s["before"] = snapshot(s, token)
    assert s["before"]["avatar_sha256"] == s["uploaded_sha256"], "Nebula did not return the uploaded bytes"
    assert s["before"]["backup_wrapped_private_key"], "no recoverable backup"
    json.dump(s, open(state_path, "w"), indent=2)
    print(json.dumps(s["before"], indent=2))

elif action == "verify":
    s = json.load(open(state_path))
    checks = {}
    # A session issued before the backup still authenticates.
    status, _ = call("GET", "/users/@me", token=s["token"], ok=None)
    checks["session_issued_before_backup_still_valid"] = status == 200
    # Password then the TOTP secret, which the server must decrypt with the restored key.
    first = login(s["email"], s["password"])
    checks["login_requires_totp"] = bool(first.get("mfa_required"))
    step = fresh_step(s["totp_enabled_step"])
    status, r = call("POST", "/auth/2fa/totp", {"mfa_token": first["mfa_token"],
                     "code": totp(s["totp_secret"], step)}, ok=None)
    checks["totp_login_with_restored_key"] = status == 200 and bool(r.get("token"))
    token = r["token"] if status == 200 else s["token"]
    after = snapshot(s, token)
    for k, v in s["before"].items():
        checks["same_" + k] = after.get(k) == v
    checks["avatar_matches_original_upload"] = after["avatar_sha256"] == s["uploaded_sha256"]
    # IDs issued after the restore must sort after everything restored.
    run = uuid.uuid4().hex[:10]
    _, other = call("POST", "/auth/register", {"email": f"after-{run}@rehearsal-mail.org", "username": f"after{run}",
                    "password": "rehearsal-" + uuid.uuid4().hex, "date_of_birth": "1990-01-01T00:00:00Z"})
    checks["new_ids_after_restored_ids"] = int(other["id"]) > int(s["before"]["user_id"])
    print(json.dumps({"after": after, "checks": checks}, indent=2))
    failed = [k for k, ok in checks.items() if not ok]
    if failed:
        raise SystemExit("FAILED: " + ", ".join(failed))

elif action == "wrong-key":
    # With a different TOTP_ENCRYPTION_KEY the same account cannot finish a TOTP login.
    s = json.load(open(state_path))
    first = login(s["email"], s["password"])
    status, r = call("POST", "/auth/2fa/totp", {"mfa_token": first["mfa_token"],
                     "code": totp(s["totp_secret"], int(time.time()) // 30)}, ok=None)
    print(json.dumps({"status": status, "body": r if isinstance(r, dict) else str(r)[:200]}))
    # 500 is the decryption failure; 401 would be a rejected code (wrong reason to pass).
    if status != 500:
        raise SystemExit(f"expected the TOTP secret to be undecryptable (HTTP 500), got HTTP {status}")
PY

make_env() {
  # A fresh instance's .env, as setup.sh would leave it, from that deploy's .env.example.
  cp "$1/.env.example" "$2"
  set_env "$2" DOMAIN restore.rehearsal.example
  set_env "$2" ACME_EMAIL admin@rehearsal.example
  set_env "$2" NEBULA_UPLOAD_SECRET "$(openssl rand -hex 32)"
  set_env "$2" TOTP_ENCRYPTION_KEY "$(openssl rand -hex 32)"
  set_env "$2" CAPTCHA false
  # A key pair, as setup.sh writes one: a release before f52e60d (equinox) refuses to start
  # with LIVEKIT_URL set - which compose always does - and no keys. LiveKit itself is not
  # started (no voice profile); nothing here makes a call.
  set_env "$2" LIVEKIT_API_KEY "rehearsal$suffix"
  set_env "$2" LIVEKIT_API_SECRET "$(openssl rand -hex 32)"
  set_env "$2" EMAIL_VERIFICATION false
  set_env "$2" SMTP_HOST ""
  set_env "$2" SEED_EMOJI false
  set_env "$2" COMPOSE_PROFILES ""
  set_env "$2" EQUINOX_SRC "$3"
  set_env "$2" NEBULA_SRC "$4"
  chmod 600 "$2"
}

say "Populate the original instance ($mode: $(git -C "$baseline_deploy" rev-parse --short HEAD) / equinox $(git -C "$baseline_equinox" rev-parse --short HEAD) / nebula $(git -C "$baseline_nebula" rev-parse --short HEAD))"
make_env "$baseline_deploy" "$work/original.env" "$baseline_equinox" "$baseline_nebula"
active_project=$original
dca up -d --build "${services[@]}"
api="http://127.0.0.1:$(port_of dca equinox-api 4000)"
neb="http://127.0.0.1:$(port_of dca nebula 4010)"
wait_http "$api/.well-known/strafe"
wait_http "$neb/health"
python3 -I "$work/client.py" "$api" "$neb" "$work/state.json" seed | tee "$evidence/seeded.json"
dca exec -T redis redis-cli SET rehearsal:sentinel "sentinel-$suffix" >/dev/null
docker run --rm -v "${original}_federation-data:/d:ro" "$utility_image" sha256sum /d/federation.key | cut -d' ' -f1 > "$work/federation-key.sha256"
cql_rows dca "SELECT JSON name FROM strafechat.schema_migrations;" > "$work/migrations-before.txt"
test -s "$work/migrations-before.txt"

say "Back up: stop writers, make Redis durable, drain Scylla, stop, copy every volume and .env"
dca stop equinox-api
# README "Upgrading": an older Redis ran without AOF; turn it on in place and wait for the
# rewrite before stopping, or the candidate (appendonly yes) would start from an empty log.
dca exec -T redis redis-cli CONFIG SET appendonly yes >/dev/null
for _ in $(seq 1 60); do
  info=$(dca exec -T redis redis-cli INFO persistence)
  if grep -q 'aof_rewrite_in_progress:0' <<<"$info" && grep -q 'aof_last_bgrewrite_status:ok' <<<"$info" &&
    grep -q 'aof_enabled:1' <<<"$info"; then break; fi
  sleep 1
done
redis_state dca > "$work/redis-before.txt"
grep -q "sentinel-$suffix" "$work/redis-before.txt"
dca exec -T scylla nodetool drain
dca stop
for v in "${volumes[@]}"; do
  volume_manifest "${original}_$v" > "$work/manifest-before-$v.txt"
  docker run --rm -v "${original}_$v:/source:ro" -v "$work/backup:/backup" "$utility_image" \
    tar -C /source -cpf "/backup/$v.tar" .
done
cp "$work/original.env" "$work/backup/.env"
(cd "$work/backup" && sha256sum ./*.tar .env > SHA256SUMS)
ls -la "$work/backup" | tee "$evidence/backup-listing.txt"
wc -l "$work"/manifest-before-*.txt | tee "$evidence/backup-file-counts.txt"

say "Lose the original host: remove its containers and volumes"
dca down -v --remove-orphans
for v in "${volumes[@]}"; do ! docker volume inspect "${original}_$v" >/dev/null 2>&1; done

say "Restore into a new project on the candidate ($(git -C "$candidate_deploy" rev-parse --short HEAD) / equinox $(git -C "$candidate_equinox" rev-parse --short HEAD) / nebula $(git -C "$candidate_nebula" rev-parse --short HEAD))"
(cd "$work/backup" && sha256sum -c SHA256SUMS)
cp "$work/backup/.env" "$work/restored.env"
# The only edits an operator makes on upgrade: which source to build.
set_env "$work/restored.env" EQUINOX_SRC "$candidate_equinox"
set_env "$work/restored.env" NEBULA_SRC "$candidate_nebula"
for v in "${volumes[@]}"; do
  docker volume create --label "com.docker.compose.project=$restored" \
    --label "com.docker.compose.volume=$v" "${restored}_$v" >/dev/null
  docker run --rm -v "${restored}_$v:/restore" -v "$work/backup:/backup:ro" "$utility_image" \
    tar -C /restore -xpf "/backup/$v.tar"
  volume_manifest "${restored}_$v" > "$work/manifest-after-$v.txt"
  cmp "$work/manifest-before-$v.txt" "$work/manifest-after-$v.txt"
done
active_project=$restored
dcb up -d --build scylla redis nebula
redis_state dcb > "$work/redis-after.txt"
cmp "$work/redis-before.txt" "$work/redis-after.txt"
dcb up -d --build equinox-api
dcb logs --no-color equinox-migrations > "$evidence/restored-migrations.log" 2>&1 || true
api="http://127.0.0.1:$(port_of dcb equinox-api 4000)"
neb="http://127.0.0.1:$(port_of dcb nebula 4010)"
wait_http "$api/.well-known/strafe"
wait_http "$neb/health"
cql_rows dcb "SELECT JSON name FROM strafechat.schema_migrations;" > "$work/migrations-after.txt"
if [ "$mode" = restore ]; then
  cmp "$work/migrations-before.txt" "$work/migrations-after.txt"
else
  # Every migration the baseline applied is still recorded; the candidate may add more.
  test -z "$(comm -23 "$work/migrations-before.txt" "$work/migrations-after.txt")"
  comm -13 "$work/migrations-before.txt" "$work/migrations-after.txt" > "$evidence/migrations-added-by-candidate.txt"
fi
docker run --rm -v "${restored}_federation-data:/d:ro" "$utility_image" sha256sum /d/federation.key | cut -d' ' -f1 |
  cmp - "$work/federation-key.sha256"
python3 -I "$work/client.py" "$api" "$neb" "$work/state.json" verify | tee "$evidence/verified.json"

say "Negative control: the same restore with a different TOTP_ENCRYPTION_KEY"
TOTP_ENCRYPTION_KEY=$(openssl rand -hex 32) dcb up -d equinox-api
api="http://127.0.0.1:$(port_of dcb equinox-api 4000)"
wait_http "$api/.well-known/strafe"
python3 -I "$work/client.py" "$api" "$neb" "$work/state.json" wrong-key | tee "$evidence/wrong-key.json"
dcb up -d equinox-api
api="http://127.0.0.1:$(port_of dcb equinox-api 4000)"
wait_http "$api/.well-known/strafe"

for f in redis-before.txt migrations-before.txt migrations-after.txt federation-key.sha256; do
  # Hashes, migration names and the synthetic Redis sentinel only; no secrets.
  cp "$work/$f" "$evidence/$f"
done
echo
echo "PASS ($mode): a populated instance was backed up (scylla-data, redis-data, nebula-data,"
echo "  federation-data and .env), its volumes deleted, and restored into a new project on the"
echo "  candidate. Volume file manifests and the federation.key hash match; the discovery"
echo "  document serves the same key id and public key; the uploaded avatar is byte-identical"
echo "  through Nebula; a session issued before the backup still works; the TOTP secret"
echo "  decrypts under the restored TOTP_ENCRYPTION_KEY (and not under another key); the"
echo "  device list, wrapped backup key and backed-up room-key ciphertext are unchanged; the"
echo "  Redis ID clocks survive; migration tracking is intact; new IDs sort after restored ones."
echo "Single host, synthetic data, filesystem storage. Not covered: S3 buckets, Caddy"
echo "certificates (caddy-data), a client actually decrypting its key backup, federation peers"
echo "re-verifying the key, or a live (non-stopped) backup."
