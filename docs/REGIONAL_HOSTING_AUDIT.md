# Regional hosting audit — one Strafe instance in Dallas and Germany

Date: 2026-12-17. Scope: architecture/configuration audit and read-only production checks; no infrastructure or account settings changed. The recommended phases below are proposals, not a deployment or WAN validation result.

## Follow-up preparation

The operator chose preparation and testing before buying regional hosts. The accepted
full-instance target and current implementation gates are tracked in
[regional preparation](../regions/README.md). The incremental rollout below remains a
lower-complexity alternative; it does not satisfy independent regional availability.

## Recommendation

Keep one instance and one public web origin (`https://strafe.chat`). Add Germany incrementally: regional voice capacity and identical static assets first, then a regional Stargate pilot after connection recovery and partition handling are hardened. Keep the write API, authoritative Redis and ScyllaDB together in Dallas initially. Cloudflare Load Balancing can provide the public front door; it cannot make the application's state regional.

Do not deploy a second complete instance with its own database/Redis under the same hostname. Do not rename the existing federation/encryption namespace (`app.strafe.chat`) as part of regional hosting. Both regions must represent the same accounts, rooms, permissions and crypto identities.

## Observed current state

Read-only production inspection found one running container each for API, Stargate, Redis, ScyllaDB, Nebula and LiveKit. Nebula uses `STORAGE_BACKEND=fs`. The production `strafechat` keyspace uses `SimpleStrategy`, replication factor 1. These observations establish topology, not measured spare capacity or performance.

| Component | Existing support / limitation | Consequence for Germany |
|---|---|---|
| Public routing | The official Caddy overlay serves landing, web, API, gateway, CDN and LiveKit paths on the same hostname. Its replica discovery uses local Docker service DNS. | A Germany origin needs a separate deployment/overlay and explicit private upstreams; a Compose replica count cannot add another host. |
| API | Multiple processes coordinate IDs and jobs through Redis. Each ID reservation needs authoritative Redis. | Running a write API far from Redis/Scylla adds WAN dependencies; do not assume a local API means local writes. |
| Stargate | Gateways share session/user data, subscription authorization, presence and connection counts. Each subscribes to `stargate:*` on shared Redis. `STARGATE_REGION` labels events; it is not routing or replicated state. | A Germany gateway can hold and fan out European sockets, but requires the Dallas data/control plane and receives the shared event stream. |
| Database | Driver sets `gocql.Quorum`, token-aware round-robin, without a local datacenter policy. Current schema/bootstrap is single-DC. | A true multi-DC database is a separate consistency and operations project, not adding another IP to `SCYLLA_HOSTS`. |
| Redis | Global ID reservations, leases, sessions, jobs, rate limits, presence and event transport. Gateway Lua scripts explicitly do not support Redis Cluster. | Keep one authoritative Redis initially. Independent regional Redis installations would split instance state. Async failover is not approved as an ID authority. |
| Attachments / emoji | Nebula currently stores objects on Dallas disk; storage abstraction also supports S3-compatible storage. | Use safe caching of eligible assets first. Separate local object directories are not a replicated object store. |
| Voice/video | An additional `livekit-node/` deployment exists and uses a separate shared LiveKit Redis. Current template has no region-aware selector. | It adds media capacity, but automatic European placement requires more than starting the container. |

Code/document evidence (repository-relative links): [replicas and limits](../README.md#running-replicas), [additional media nodes](../README.md#more-livekit-nodes), [official Caddy overlay](../instances/strafe.chat/Caddyfile), [node template](../livekit-node/docker-compose.yml), [load harness](../load/README.md). Application source (permalinks): [gateway event bus](https://github.com/StrafeChat/equinox/blob/ba6e329476fdc5468395f645e8966b5437646c53/internal/stargate/hub.go), [node registry](https://github.com/StrafeChat/equinox/blob/ba6e329476fdc5468395f645e8966b5437646c53/internal/stargate/nodes.go), [ID authority](https://github.com/StrafeChat/equinox/blob/ba6e329476fdc5468395f645e8966b5437646c53/internal/cluster/snowflake.go), [database driver](https://github.com/StrafeChat/equinox/blob/ba6e329476fdc5468395f645e8966b5437646c53/internal/db/scylla.go), [gateway authorization and READY](https://github.com/StrafeChat/equinox/blob/ba6e329476fdc5468395f645e8966b5437646c53/cmd/stargate/main.go), [voice join](https://github.com/StrafeChat/equinox/blob/ba6e329476fdc5468395f645e8966b5437646c53/internal/modules/voice/service.go) and [room creation](https://github.com/StrafeChat/equinox/blob/ba6e329476fdc5468395f645e8966b5437646c53/internal/modules/voice/livekit.go). These findings were checked against the local source and production topology; future code may change them.

## Cloudflare options

### Load Balancing: routing, availability, and published prices

Cloudflare Load Balancing selects healthy pools and endpoints; it can serve a single public hostname with origins in both locations. This routes requests, not application data or distributed state. [Product overview](https://developers.cloudflare.com/load-balancing/), [traffic steering](https://developers.cloudflare.com/load-balancing/understand-basics/traffic-steering/).

| Policy | What it actually selects | Plan/cost evidence and limits |
| --- | --- | --- |
| Geo | Explicit country/region-to-pool mappings, with pools in failover order. Unmapped locations use broader/default mappings. | Current policy docs restrict **data-center/PoP** mapping to Enterprise. Public pricing sells country/region geo routing as a self-service add-on for an additional $10/month. |
| Proximity | Closest physical pool; configure latitude/longitude for every pool. This is geographic distance, not measured application latency. | Reference architecture lists Proximity under Enterprise and explicitly says traffic-steering policies can also be obtained as self-service add-ons. No fixed public standalone Proximity price was established. |
| Dynamic | Lowest pool RTT profile from health-monitor probes, using an exponentially weighted average; absent data uses failover order. | Reference architecture lists Dynamic under Enterprise and also permits self-service traffic-steering add-ons. Requires **All Regions** monitoring (or Enterprise All Data Centers); allow ten minutes to build the first profile. No fixed public standalone Dynamic price was established. |

Sources: [Geo](https://developers.cloudflare.com/load-balancing/understand-basics/traffic-steering/steering-policies/geo-steering/), [Proximity](https://developers.cloudflare.com/load-balancing/understand-basics/traffic-steering/steering-policies/proximity-steering/), [Dynamic](https://developers.cloudflare.com/load-balancing/understand-basics/traffic-steering/steering-policies/dynamic-steering/), [plan statements in reference architecture](https://developers.cloudflare.com/reference-architecture/architectures/load-balancing/).

Published Free/Pro/Business Load Balancing pricing: **$5/month includes up to two origins**, then $5/month per additional origin up to 20; first 500,000 DNS requests included, then $0.50 per additional 500,000. Geo routing is **another $10/month**. Monitoring defaults to 60 seconds and one location; 30-second checks add $10/month, 15-second checks add $15/month; up to three monitoring locations adds $10/month, up to five adds $15/month. Enterprise uses custom pricing. Thus the listed two-origin base plus geo option is **$15/month before usage, monitoring upgrades, or other subscriptions**. [Official application-services pricing](https://www.cloudflare.com/plans/application-services/).

**Entitlements:** the reference architecture labels advanced policies Enterprise but then explicitly allows self-service add-ons for its traffic-steering methods. Do not assume $15 buys Dynamic/Proximity: confirm the actual account's available add-ons and monitoring costs before purchasing. PoP-level Geo control remains Enterprise-specific. New API-managed geographic configurations are directed toward [pool sets](https://developers.cloudflare.com/load-balancing/understand-basics/traffic-steering/pool-sets/).

### WebSockets, affinity, and failover

WebSockets work on all plans. The upgraded connection remains between client and its selected origin; **inference:** a Dallas socket is not migrated live to Germany by steering changes. On breakage the client must reconnect and restore application subscriptions/state. Cloudflare itself can terminate sockets during network code releases, and idle sockets need heartbeats. Its WebSocket guide recommends Load Balancing session affinity because reconnects otherwise may select another origin. **Argo is explicitly incompatible with WebSockets**; do not promise Argo acceleration for Stargate or LiveKit WebSocket signaling. [WebSockets](https://developers.cloudflare.com/network/websockets/).

Affinity can use a `__cflb` cookie, cookie plus client-IP fallback, or HTTP headers. Cookie sessions default to 23 hours; an expired cookie or unhealthy endpoint causes reselection. Affinity applies to proxied load balancers, not DNS-only mode. “Zero-Downtime Failover” retries requests/selects another endpoint; it is not documented as transferring an established WebSocket or its in-memory state. [Session affinity](https://developers.cloudflare.com/load-balancing/understand-basics/session-affinity/).

### Tunnel is an origin connector, not a regional application cluster

Tunnel uses outbound `cloudflared` connections so an origin need not expose a public IP. It is distinct from Argo Smart Routing. Tunnel replicas provide connector redundancy: Cloudflare chooses the geographically closest replica and retries others on failure, without a configurable steering guarantee. For health-based site selection Cloudflare directs users to Load Balancing, normally with multiple tunnels. Replicas do not replicate Redis, ScyllaDB, chat sessions, or SFU room state (application-level inference). [Tunnel overview](https://developers.cloudflare.com/cloudflare-one/networks/connectors/cloudflare-tunnel/), [replicas versus Load Balancing](https://developers.cloudflare.com/cloudflare-one/networks/connectors/cloudflare-tunnel/configure-tunnels/tunnel-availability/).

### LiveKit media: HTTP proxy, Spectrum, TURN, and hosted SFU differ

- Ordinary orange-cloud proxying supports listed **HTTP/HTTPS** ports. UDP media or TURN is not made proxyable simply by choosing port 443. DNS-only media hostnames connect directly to origins; Spectrum is the separate TCP/UDP proxy product. [Network ports](https://developers.cloudflare.com/fundamentals/reference/network-ports/).
- For an existing LiveKit IP/DNS origin, general TCP/UDP Spectrum requires **Spectrum Enterprise access**, separate from the zone's Enterprise plan; obtain a quote. As of December 16, Pro/Business additionally allow one single-port TCP and one single-port UDP **Worker-origin beta** app: this is not general IP-origin LiveKit support. [Protocols per plan](https://developers.cloudflare.com/spectrum/protocols-per-plan/).
- Current Spectrum docs do allow TCP/UDP private origins through Tunnel virtual networks, but require a single private IP and disallow port ranges, hostname origins, multiple direct addresses, and Proxy Protocol for that path. Therefore “Spectrum never works with Tunnel” is outdated; an ordinary published HTTP tunnel still is not equivalent to unrestricted public UDP forwarding. [Spectrum limitations](https://developers.cloudflare.com/spectrum/reference/limitations/).
- Cloudflare Realtime **TURN** is a managed WebRTC relay usable separately from its SFU. It offers UDP, TCP, and TLS endpoints and helps clients reach an SFU through restrictive NAT/firewalls; it does not choose a LiveKit room's hosting region. [TURN service](https://developers.cloudflare.com/realtime/turn/). Current pricing is $0.05/GB egress with a **shared SFU/TURN 1,000 GB monthly free allowance**; ingress is free, and TURN-to-Realtime-SFU/Stream traffic is not double charged. [Pricing](https://developers.cloudflare.com/realtime/sfu/platform/pricing/), [TURN billing FAQ](https://developers.cloudflare.com/realtime/turn/faq/).
- Realtime **SFU** is Cloudflare-hosted media infrastructure, using its own HTTPS APIs and WebRTC publications/subscriptions. It is not a transparent proxy or regional routing switch for self-hosted LiveKit. Replacing LiveKit would require a separately assessed application integration and must preserve StrafeChat's existing per-sender E2EE; no compatibility is established here. [SFU overview](https://developers.cloudflare.com/realtime/sfu/).

Boundary: nearest API/WebSocket origin does not establish nearest media SFU, cross-region shared state, live failover of active calls, or Germany-only processing/residency. Those require application/deployment analysis beyond Cloudflare routing documentation.


## Proposed first architecture

The public name stays `strafe.chat`; geographic routing selects a Dallas or Germany HTTPS origin. Each origin runs Caddy with the same certificates/trust policy and compatible frontend release.

- `/`, app pages, hashed frontend assets: identical static web/landing build on both origins; cache only eligible static assets.
- `/api/*`, discovery and control-plane services: Dallas initially. Germany Caddy can forward these over the private link; this preserves correctness, not local write latency.
- `/gateway/*`: Dallas gateway or a validated Germany gateway, connected to the same authoritative Dallas Redis and Scylla. Never expose either database publicly.
- `/cdn/*`: eligible object caching with Dallas Nebula as origin. Preserve private/encrypted attachment access semantics; no blanket cache rule on authenticated responses, APIs or account pages.
- `/livekit/*`: regional signaling once room placement is implemented, with direct media to the selected LiveKit node. Service APIs/webhooks still operate as one cluster.
- Private links: WireGuard or an equivalent encrypted private network, firewall-restricted database/Redis access, secrets delivered outside Git. Preserve trusted-client-IP handling across Cloudflare and Caddy so rate limits do not collapse users onto a proxy's address or accept spoofed headers.

One hostname can route to different machines without redirects, new accounts or another browser storage origin. Existing clients using old service URLs must continue working. The `app.strafe.chat` compatibility host also needs an explicit routing policy; otherwise installed clients using it remain Dallas-only.

## Alternative without Cloudflare Load Balancing

Geo-aware authoritative DNS plus regional Caddy origins can keep the same public hostname, with health checks and a deliberate DNS-TTL/failover policy. Plain multiple A records do not implement reliable geographic preference or health-based failover. A single reverse proxy in Dallas forwarding to Germany keeps Dallas on the request path, so it is not a substitute for regional ingress. Cloudflare is an optional front door for this instance, not a new requirement for self-hosters.

## What improves, and what does not

Regional gateways can reduce Dallas client socket count, per-client fan-out, and some regional connection overhead. They do not eliminate the trip to Dallas for a persisted message. A European user's send still reaches the Dallas write API, commits there, publishes through Redis, then arrives at the regional gateway. Handshakes/READY and subscription checks may also incur several WAN reads. The current wildcard event subscription sends the shared event stream across the private link even for channels with no German listeners, so measure WAN egress rather than assuming it shrinks.

Static caching can improve load times and reduce asset traffic. A Germany SFU can improve a Europe-heavy call's media path and offload bandwidth, subject to placement. Neither feature makes Dallas outages survivable for the instance's write/control plane.

## Voice placement finding

Strafe's voice join calls `LiveKit.EnsureRoom`, which invokes `CreateRoom` against the configured internal LiveKit endpoint *before* returning the join response. Therefore georouting the browser's signaling connection alone does not establish a suitable room region: the room may already have been allocated through Dallas.

Implement an explicit server-controlled placement policy at room creation (regional internal signaling/API entry points plus a region-aware node selector, or an equivalently validated placement mechanism). Record/reuse the assignment for the lifetime of the call. Later participants join that same room/node; do not choose a separate independent room for each participant's nearest region. The self-hosted LiveKit model described by its documentation places one room on one node. Mixed US/EU calls therefore retain a geography tradeoff. All existing media E2EE and membership-change key rotation must remain intact. [LiveKit distributed routing and regions](https://docs.livekit.io/transport/self-hosting/distributed/).

## Gates before exposing a Germany gateway

1. Dependency-aware readiness: a gateway is healthy only while it can reach its authority and safely authorize/serve connections. Cloudflare/Caddy should remove unhealthy origins for *new* connections. The current instance uses Authenticated Origin Pulls and an Origin CA certificate: configure probe Host/SNI and Cloudflare's Simulate Zone support appropriately instead of disabling mTLS to make checks pass. [Cloudflare monitor architecture](https://developers.cloudflare.com/reference-architecture/architectures/load-balancing/).
2. Partition fencing and recovery: close/drain or fence sockets whose event/control-plane view is uncertain, then reconnect and rebuild READY/subscriptions. Node heartbeats currently log errors, and their successful re-registration alone is not state replay. Prove session revocation and room/role access losses cannot be missed permanently.
3. Realtime reconciliation: Redis Pub/Sub is at-most-once; reconnecting its subscription is not replaying lost events. A durable cursor/replay mechanism or forced client reinitialization/resync needs design and tests, including existing sockets during a partial outage. [Redis delivery semantics](https://redis.io/docs/latest/develop/pubsub/).
4. Graceful updates: drain gateway sockets with jittered reconnects, avoid simultaneous region restarts, and preserve one pinned compatible release. An established WebSocket cannot be transferred live to another VPS by a load balancer.
5. Monitoring without message content: socket count by region, send-to-peer p50/p95/p99, READY time, message persistence latency, Pub/Sub health, Redis RTT/AOF latency, disconnect/reconnect rate, dependency failures, CPU/RAM and bandwidth.

These are audit risks and acceptance requirements, not a newly reproduced production exploit or a claim that the current code has passed WAN failure testing.

## Why full active-active should wait

Scylla supports multi-DC topologies and local consistency choices, but changing our driver globally to `LOCAL_QUORUM` could expose stale cross-region permissions, bans, sessions or relationship state. Classify authoritative/security data and write ownership first; audit LWT/serial semantics, read-your-write guarantees, conflict behavior, repair, backup/restore and failure recovery. [Scylla consistency definitions](https://docs.scylladb.com/manual/stable/cql/consistency.html).

The current durable Redis ID allocator is another global write dependency. Do not introduce independent allocators or automatically fail over to an async replica that can lose acknowledged reservations. Redesigning that authority requires its own safety proof and tests. Regional Redis caches alone do not solve it.

Distributed data availability needs quorum/failure-domain planning. One Dallas VPS plus one Germany VPS is not enough to claim transparent, independent survival of either region. Moving databases can increase complexity and cost before it improves the user's measured latency.

## Rollout and acceptance plan

1. **Measure Dallas first.** Compare EU and US probes with the same workloads: public asset load, login/READY, send-to-peer event latency, voice RTT/jitter/loss, resource usage. Use staging for synthetic accounts/load; never disable production registration protections to run the existing load harness.
2. **Add Germany networking and media pilot.** Private tunnel, controlled origin ingress, deployment identity, monitoring and staged LiveKit routing/placement. Validate both clients in one call, joins/leaves, mute/kick, E2EE key changes, reconnection and EU/US participants.
3. **Add a small gateway cohort.** Implement readiness/fencing first. Test inter-region packet loss, a severed tunnel, a dead gateway, missed revocations, reconnection storms, browser/mobile resume, and rolling updates. Begin with weighted traffic before geographic preference.
4. **Consider broader data distribution only if metrics justify it.** Separate proposal for multi-DC Scylla, authority design and storage replication; no database migration is authorized by this audit.

Rollback: remove Germany from new-connection routing, drain its active gateways/calls, return all control paths to Dallas, and keep the public hostname and existing identity unchanged. Do not reset databases, keys or Redis clocks. Germany removal must not require account recreation.

No infrastructure was purchased, deployed or reconfigured during this audit.
