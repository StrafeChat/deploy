# Multi-Region Operator Runbook (St. Louis + Germany + 3rd DC)

This runbook documents how to bring up and cut over a single StrafeChat instance across
**St. Louis, Missouri** (`stlouis`, the existing primary US host), **Germany** (`germany`),
and a **third full Scylla data replica** (`third`) using the verified opt-in regional
authorities.

> **Topology note:** Earlier container rehearsals in this directory used `dallas` as a
> synthetic logical DC label. The real primary US host is in **St. Louis, Missouri**
> (`SCYLLA_LOCAL_DC=stlouis`, `STARGATE_REGION=stlouis`). Every mechanism is DC-name
> agnostic.

## 1. Topology & Prerequisites

| Component | St. Louis (`stlouis`) | Germany (`germany`) | 3rd DC (`third`) |
|---|---|---|---|
| **ScyllaDB 6.2.3 (vnodes)** | Full data replica (`RF=1`) | Full data replica (`RF=1`) | Full data replica (`RF=1`) |
| **Redis 7** | Local regional Redis | Local regional Redis | None required |
| **Equinox API + Stargate** | Local (`SCYLLA_LOCAL_DC=stlouis`) | Local (`SCYLLA_LOCAL_DC=germany`) | None required |
| **LiveKit SFU** | Regional SFU (`stlouis`) | Regional SFU (`germany`) | None required |
| **Nebula + S3/MinIO** | Local Nebula + S3 replica | Local Nebula + S3 replica | S3 replica (for 2/3 write quorum) |
| **Caddy** | Origin CA + Auth Origin Pulls | Origin CA + Auth Origin Pulls | None |

**Non-negotiables:**
- **Three full Scylla data replicas** (not a data-less witness). With `RF=1` per DC and
  global `QUORUM`/`SERIAL`, losing either St. Louis or Germany leaves 2/3 replicas alive;
  a lone minority replica fails closed.
- **Encrypted private mesh** (WireGuard / private VLAN) between all three hosts for
  Scylla inter-node (`7000`/`7001`), CQL (`9042`), and internal LiveKit API (`7880`).
  Never expose Scylla or Redis to the public internet.
- **No mixed authorities:** Never run some API/gateway replicas on Redis authorities and
  others on `REGIONAL_SCYLLA_*` authorities for the same instance. Upgrade and flip all
  replicas together.

## 2. Prepare the Live Scylla Keyspace (Zero Data Loss)

**Never drop or recreate the production keyspace, and never replay old migrations (`019`
drops `device_keys`).**

1. Take a full Scylla snapshot on St. Louis before touching topology.
2. Join the `germany` and `third` Scylla nodes into the cluster over the private mesh
   with `GossipingPropertyFileSnitch` (`dc=stlouis`, `dc=germany`, `dc=third`, `rack=rack1`).
3. Verify all three DCs appear `UN` in `nodetool status`.
4. Alter the keyspace replication to `NetworkTopologyStrategy`:
   ```cql
   ALTER KEYSPACE strafe WITH replication = {
     'class': 'NetworkTopologyStrategy',
     'stlouis': 1,
     'germany': 1,
     'third': 1
   };
   ```
5. Run `nodetool repair -pr` on every node so `germany` and `third` stream all existing
   data from `stlouis`. Confirm `nodetool status` shows balanced ownership (~33% each).
6. Apply additive migrations `066`–`075` **once** using `cmd/migrate` (never `-adopt` on a
   keyspace that already tracks `schema_migrations`, and verify `070`–`075` appear cleanly).

## 3. Configure Each Regional Stack

Use [`.env.regional.example`](.env.regional.example) as the reference for the regional
environment variables on each host:

- **Database & Event Bus:**
  - `SCYLLA_HOSTS=<local-scylla-private-ip>`
  - `SCYLLA_LOCAL_DC=stlouis` (or `germany`)
  - `STARGATE_REGION=stlouis` (or `germany`)
  - `REDIS_ADDR=redis:6379` (each region points ONLY at its own local Redis)
- **Opt-in Scylla Authorities (enable all together on every API & Stargate container):**
  - `REGIONAL_MESSAGE_RECOVERY=true`
  - `REGIONAL_ROOM_PREVIEW_RECOVERY=true`
  - `REGIONAL_SCYLLA_ID_AUTHORITY=true` (assign non-overlapping `SNOWFLAKE_NODE_ID` or `SNOWFLAKE_NODE_RANGE`, e.g. `100-199` for `stlouis`, `200-299` for `germany`)
  - `REGIONAL_SCYLLA_LEASES=true`
  - `REGIONAL_SCYLLA_AUTH_STATE=true`
  - `REGIONAL_SCYLLA_LIMITS=true`
  - `REGIONAL_SCYLLA_VOICE_ROUTING=true`
  - `REGIONAL_SCYLLA_EVENT_BUS=true`
- **Regional LiveKit (`LIVEKIT_REGIONS_JSON`):**
  - Configure both `stlouis` and `germany` entries with their public `wss://` URLs,
    private `http://` internal URLs, and independent `api_key`/`api_secret` pairs.
  - Keep `DOMAIN=app.strafe.chat` (federation & Olm identity namespace) identical on both
    regions.
- **Region picker (`REGIONS_JSON`, optional):**
  - Set the same value on every API container to let people choose their region in
    Settings -> Region. Each address must always reach that one region, bypassing geographic
    routing, and must allow the web client's origin (`CORS_ORIGINS`, `STARGATE_ALLOWED_ORIGINS`).
  - Someone who chose a region is not moved by the load balancer. When their region stops
    answering, the client goes back to the instance's own address by itself.
- **Replicated Nebula S3 (`STORAGE_BACKEND=s3_replicated`):**
  - Configure `S3_REPLICAS_JSON` with all 3 S3/MinIO endpoints (`stlouis`, `germany`, `third`),
    `S3_WRITE_QUORUM=2`, and `S3_LOCAL_REPLICA=stlouis` (on St. Louis) or `germany` (on Germany).
  - After any prolonged replica outage, run `nebula-sync` (`cmd/nebula-sync`) to backfill
    objects written while the replica was offline (add `-prune-orphans` once all 3 replicas
    are healthy to clear any 1-of-3 objects deleted on quorum during the outage).

## 4. Pre-Cutover Verification Gates (Before Routing User Traffic)

Run these against the live Germany + St. Louis + 3rd-DC staging/canary origins before
enabling geographic routing:

1. **WAN latency baseline:** Measure real cross-Atlantic p50/p95/p99 for message send,
   ACK, login/2FA, and voice join from both US and EU clients.
2. **Real E2EE voice/video call:** Have one user connect via St. Louis and another via
   Germany to the same Space voice room; confirm both receive the same `LIVEKIT_REGIONS_JSON`
   SFU URL, exchange Olm call keys, and decrypt audio/video cleanly.
3. **Nebula failover & repair:** Upload via St. Louis, stop the St. Louis S3 replica,
   verify reads fail over to Germany and 2/3 writes still succeed; restore St. Louis S3 and
   run `nebula-sync` to verify backfill.
4. **Regional outage drill:** Stop St. Louis API + Gateway + Scylla + Redis; confirm
   Germany continues serving messages, reads, and auth without interruption, then restore
   St. Louis and verify catch-up.
5. **Cloudflare ingress:** Configure Origin CA certificates covering `strafe.chat`,
   `www.strafe.chat`, and `app.strafe.chat` on both Caddy hosts with Authenticated Origin
   Pulls enabled, plus Cloudflare health checks targeting `/gateway/readyz` (expects `204`)
   and `/api/` health.

## 5. Gradual Cutover & Rollback

1. Start with **100% traffic to St. Louis**, Germany warm and passing health checks.
2. Shift a small canary weight (e.g., 10% EU traffic) to Germany; watch API 5xx, Scylla
   `SERIAL`/`QUORUM` latency, gateway `/readyz`, and LiveKit call metrics for 24–48 hours.
3. Promote to full geographic steering (Americas → `stlouis`, Europe/EMEA → `germany`)
   with automatic failover to the healthy origin.
4. **Rollback:** Shift Cloudflare routing 100% back to the healthy region and drain
   sockets on the removed region so clients reconnect cleanly and fetch fresh `READY`.
   Never delete Scylla keys, replay old migrations, or reset clocks during rollback.
