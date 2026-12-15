#!/usr/bin/env bash
# Bring up the deploy compose stack for a load run, the way a small instance with replicas
# would run it: 2 API replicas, 2 gateway replicas, Caddy in front on https://localhost
# (its internal CA), captcha off, no email verification, LiveKit with a cluster Redis.
#
# Everything is read from the environment:
#   EQUINOX_SRC, NEBULA_SRC   local checkouts to build from (required)
#   API_REPLICAS (2), GATEWAY_REPLICAS (2)
# Run from anywhere; it works in the deploy repository root and writes .env there
# (git-ignored). Throwaway: it creates fresh volumes under the compose project "sload".
set -euo pipefail
cd "$(dirname "$0")/../.."
: "${EQUINOX_SRC:?}" "${NEBULA_SRC:?}"
rand() { openssl rand -hex "$1"; }

umask 077
cat > .env <<ENV
DOMAIN=localhost
ACME_EMAIL=load@example.com
COMPOSE_PROJECT_NAME=sload
COMPOSE_PROFILES=voice,voice-cluster
EQUINOX_SRC=${EQUINOX_SRC}
NEBULA_SRC=${NEBULA_SRC}
NEBULA_UPLOAD_SECRET=$(rand 16)
TOTP_ENCRYPTION_KEY=$(rand 32)
API_REPLICAS=${API_REPLICAS:-2}
GATEWAY_REPLICAS=${GATEWAY_REPLICAS:-2}
# a lease range, wider than the replica count
SNOWFLAKE_NODE_RANGE=100-131
# pinned so the image-proxy URLs agree across replicas
MEDIA_PROXY_KEY=$(rand 32)
CAPTCHA=false
EMAIL_VERIFICATION=false
INVITE_ONLY=false
DISCORD_TEMPLATES=false
DISCOVER_FEDERATION=false
LOG_LEVEL=info
LIVEKIT_API_KEY=loadkey$(rand 4)
LIVEKIT_API_SECRET=$(rand 16)
LIVEKIT_USE_EXTERNAL_IP=false
LIVEKIT_REDIS_ADDRESS=livekit-redis:6379
LIVEKIT_REDIS_PASSWORD=$(rand 16)
ENV
# TRUSTED_PROXIES is left at its default (private ranges): nothing about the product's
# security is relaxed for this run. See load/README.md "Rate limits".

echo "== build"
docker compose build equinox-api equinox-stargate equinox-migrations nebula caddy redis

echo "== data stores"
docker compose up -d --wait scylla redis livekit-redis
docker compose run --rm equinox-migrations

echo "== services"
docker compose up -d --no-deps nebula livekit equinox-api equinox-stargate
docker compose up -d --no-deps caddy

for i in $(seq 1 90); do
  if curl -sfk https://localhost/api/ | grep -q '"strafe"'; then echo "API up after ${i}x2s"; break; fi
  sleep 2
  [ "$i" = 90 ] && { docker compose ps; docker compose logs --tail 60 caddy equinox-api; echo "API never came up"; exit 1; }
done
docker compose ps
