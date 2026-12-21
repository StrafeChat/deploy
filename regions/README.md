# One instance across regions — preparation status

This directory describes the regional implementation path approved for preparation and
staging on 2026-12-17. It is **not a production-ready regional deployment**. No new hosts
are required to run the isolated database rehearsal. See [the preceding audit](../docs/REGIONAL_HOSTING_AUDIT.md).

## Target and consistency rule

**St. Louis, Missouri** (existing primary US host; earlier container rehearsals below used
`dallas` as a synthetic logical DC label) and **Germany** run API, gateway and media
capacity for the same instance and public origin, backed by a three-DC Scylla cluster
(`stlouis`, `germany`, and a third full data replica). See
[MULTI_REGION_RUNBOOK.md](MULTI_REGION_RUNBOOK.md) and
[`.env.regional.example`](.env.regional.example) for the operator cutover guide.
Accounts, rooms, federation signing identity and E2EE identity remain unchanged.
The target can continue serving acknowledged data after losing either region; it must
refuse operations when it cannot establish authority rather than accept split-brain writes.

The first correctness baseline keeps global Scylla QUORUM and SERIAL, with coordinators
selected locally. It removes a *specific Dallas machine* from database availability once
replication is configured, but does not remove inter-region latency from strong reads/writes.
Fast local writes and independent operation on both sides of a network split cannot be
promised alongside immediate globally consistent permissions and unique claims. Optimizing
that later needs explicit ownership/fencing rules, not switching every query to LOCAL_QUORUM.
[Scylla consistency definitions](https://docs.scylladb.com/manual/stable/cql/consistency.html).

## Prepared and testable now

- `SCYLLA_LOCAL_DC` selects the exact Scylla DC for API/gateway coordinators. Unknown or
  unavailable local coordinators cause connection failure; ingress must route to another
  healthy regional deployment. Empty preserves existing single-host behavior. This setting
  creates no replicas and changes no schema.
- Global QUORUM/SERIAL remain explicit. No configuration to weaken these has been added.
- [`rehearse-regional-scylla.sh`](../scripts/rehearse-regional-scylla.sh) creates a disposable
  Docker network, volumes and three Scylla nodes, one per simulated datacenter. It uses a
  synthetic NetworkTopologyStrategy keyspace with one replica per DC and tablets explicitly
  disabled. Scylla 6.2.3's default tablet mode rejected the global LWT claim during the
  rehearsal; vnodes are required for this version's LWT/counter support. Do not drop or
  recreate a production keyspace to change its storage mode. No existing instance
  configuration, keyspace, keys, migration history or storage volume is read or modified.

Run from the deploy checkout:

```sh
./scripts/rehearse-regional-scylla.sh
```

A dedicated Linux test host needs at least 262144 free AIO slots. The script checks
this without changing host settings; the manual GitHub workflow configures its own
disposable runner. A failed preflight is not a cluster correctness result.

The rehearsal requires an x86-64 Linux host, Docker, Python 3 and Go 1.27.5 or newer.
The manual workflow installs its pinned Go toolchain. The separate CDC reader module
is compiled for Linux amd64 and copied only into the disposable third-DC container.
Allow roughly 4 GiB for the Scylla processes plus host/Docker overhead. The image is pinned;
`REHEARSAL_SCYLLA_IMAGE` can explicitly select another version for compatibility testing.
All created containers, volumes and the network are removed on exit. Evidence remains in
an isolated temporary directory printed at completion. Tests cover a concurrent global SERIAL uniqueness claim, cross-DC reads/writes,
Dallas loss, Germany loss, returning-node reads and refusing a write without quorum. A
write timeout is uncertain, not a promise that the mutation was rolled back.

These containers share one machine: they do not measure geographical latency, independent
power/storage failure, packet loss, or production throughput. The script is a database
substrate rehearsal, not an application certification. Its synthetic schema does not
exercise every Strafe table, LWT, permission mutation or E2EE recovery flow.

## Backend verification

The database-routing foundation is equinox commit
`8dc466789d4506876b2324b8686322ab4644b343`. Local `go build ./...`, `go vet ./...`
and `go test ./...` passed, and opt-in read-only checks connected to an existing Scylla DC
and rejected a nonexistent DC. [Backend CI](https://github.com/StrafeChat/equinox/actions/runs/50111118734)
and [federation E2E](https://github.com/StrafeChat/equinox/actions/runs/50111118811)
also passed. Use that commit or a descendant for staging; older images do not implement
the new setting. These checks are separate from the three-DC substrate rehearsal below.

## Gateway interruption safeguard

Equinox `e43ad8d` adds an event-stream admission fence. Until Redis confirms the subscription,
new gateway connections receive 503. A detected read error, timeout or re-subscription
closes old sockets; authentication crossing that gap cannot register after recovery.
Reconnecting people authenticate directly against Scylla rather than the session cache,
and obtain a fresh READY and subscriptions. `GET /readyz` on the gateway port reports only
this event-stream readiness (204/503); it is not a whole-region health check and no
production ingress configuration has been changed.

Local `go test -race ./...`, `go vet ./...` and `go build ./cmd/...` passed. The Stargate
suite also passed against a disposable Redis. [CI, including database integration](https://github.com/StrafeChat/equinox/actions/runs/50114545695)
and [two-instance privacy tests](https://github.com/StrafeChat/equinox/actions/runs/50114545670)
passed for this commit. Fault tests terminate only the test's named
Pub/Sub TCP connection and verify that its WebSocket closes, the subscription recovers,
fresh authentication runs and a revoked identity is refused. They also cover idle ping
survival, cancellation, refusing admissions before readiness, and authentication in flight
across a recovered gap. These are single-host fault tests, not WAN or complete regional
failover certification.

This is a safeguard while durable publication/replay is prepared. It does not replay missed
events, make mutation plus publication atomic, or detect a publish that never reached Redis.
Detection is bounded by read/network timeouts and process scheduling, not instantaneous.
A fresh READY is not an atomic snapshot plus event cursor. API caches, node-registry leases,
connection caps, IDs and other Redis responsibilities in the table below remain open.
Do not replace the shared Redis with independent regional Redis deployments yet.

## Substrate rehearsal result

[The three-DC run](https://github.com/StrafeChat/deploy/actions/runs/50112591799) passed on
2026-12-17. [Recorded evidence](evidence/2026-12-17-scylla.json) includes the exact image,
replication/consistency settings, both CAS results and the minority-write refusal. Dallas
and Germany loss/rejoin scenarios passed. Returning-node quorum reads prove access to
acknowledged data through the recovered coordinator; they do not prove every local replica
has fully converged. The first two attempts exposed harness startup configuration and
Scylla tablet/LWT compatibility issues; those were corrected before this passing run.

## Durable delivery preparation

[The event delivery implementation sequence](EVENT_DELIVERY.md) records the write audit,
canonical session authority/revalidation and the passing three-DC CDC feasibility test.
The session safeguards recover account revocation without relying on notification.
CDC capture survived either named region being unavailable in the synthetic fixture;
production consumer checkpoints, authorization-aware replay and application delivery remain open.
The rehearsal now also tests closed-manifest process-crash replay and known-history expiry;
see the event-delivery document for the deliberately limited scope. A separately pinned
Go experiment adds generation discovery, bounded polling, a delayed older mutation and
restart from per-stream Scylla progress. The extended rehearsal now bootstraps a fourth node in the third DC while polling,
requires a new active generation and stream ID, and restarts from its saved progress.
The [live bootstrap run](https://github.com/StrafeChat/deploy/actions/runs/50171373747)
passed with six markers consumed once and a changed stream id;
[recorded evidence](evidence/2026-12-17-cdc-bootstrap.json) describes its limits.
The [quorum-loss run](https://github.com/StrafeChat/deploy/actions/runs/50173581008)
also passed: failed source polls, refused guarded progress, ten seconds fenced with no new
acknowledged checkpoints, then recovery of a pending acknowledged marker. See
[quorum evidence](evidence/2026-12-17-cdc-quorum.json). This is test-controller fencing;
production consumer readiness and application replay remain unimplemented. The checkpoint write amplification has an
[isolated coalescing fix](evidence/2026-12-17-cdc-checkpoint-coalescing.json), verified with
unchanged polling intervals and the full failure rehearsal. Aggregate checkpoint budgets,
source polling/backoff and measured capacity remain production gates.
The [paused-writer rehearsal](https://github.com/StrafeChat/deploy/actions/runs/50180111366)
confirmed that an acknowledged late insert can fall below a saved CDC cursor; authoritative
repair of a known immutable partition recovered it idempotently. See
[repair evidence](evidence/2026-12-17-paused-writer-repair.json). A [subsequent full-ring scan rehearsal](evidence/2026-12-18-recurring-canonical-scan.json)
verifies canonical discovery and resumable recurrence for synthetic immutable rows. Scalable
scan scheduling, edit/delete handling and authorization-aware application replay remain open. This is an isolated recovery candidate, not production paused-writer coverage.
Opt-in periodic room-access reconciliation is prepared, with shared deadlines and bounded
authorization concurrency. It remains disabled pending capacity and WAN tests.

## Required application changes before regional launch

Prefer extending existing Scylla-backed repositories and the gateway publishing interface;
Redis must become regional acceleration/transport rather than the only durable authority.
The following are design requirements, not features already implemented:

| Existing Redis responsibility | Required replacement / behavior |
|---|---|
| ID reservations and writer ownership | Audited durable Scylla CAS/high-water authority with global serial claims and fencing. Prove uniqueness through crash, retries, paused processes and restore before retiring the existing allocator. |
| Sessions, bans and authorization caching | Authoritative replicated records; bounded invalidation/revalidation tied to durable revisions. Regional cache misses or uncertainty fail closed. A revoked session must not remain valid on another region's cached view. |
| Gateway event transport | Durable publication and per-consumer checkpoints/replay. Existing `PublishToRoom`, `PublishToSpaceChannel`, `PublishToUserIn` and scoped grants remain the caller interface. Redis may wake consumers, but losing Pub/Sub cannot lose state/revocations. Audit atomic recording or reconciliation with the originating mutation; two independent writes are not an atomic outbox. |
| Presence, activity, rate limits and connection caps | Define cross-region ownership and counters, bounded staleness for cosmetic presence, and globally enforced security limits. Separate cosmetic state from authorization. |
| Periodic jobs, federation outbox leases and nonces | Durable ownership with fencing and idempotent effects. Replay/nonces and expired leases cannot silently become region-local. |
| Voice routing | Regional placement at server-side room creation; shared assignment for all members; replicated routing authority and regional recovery. Preserve the existing LiveKit permission enforcement and all client E2EE/key rotation. |
| Uploads / attachments | Replicated authoritative object storage with tested failure semantics, retention/deletion and backups. A remote filesystem mirror alone is not sufficient; compatible S3 storage is supported, but one S3 endpoint may itself remain a single-region dependency. |

All application state read during a request must be classified. Audit remaining Redis
consumers, OAuth/SSO single-use state, WebAuthn challenges, 2FA step-up, push queues, session
revocation, room grants and permission removals. No global-to-local consistency rewrite or
new coordination dependency is approved implicitly by this preparation.

## Host topology to validate before purchase

The rehearsal uses three **full data replicas** in distinct logical DCs, not two data hosts
plus a data-less witness. With RF 1 in each DC and global QUORUM, any two of three replicas
can answer; a lone replica refuses authoritative writes. This is the smallest demonstration
of losing either named region while retaining a majority. It has no within-region host
redundancy. Production sizing and additional replicas need workload and fault-domain tests.

With only one Dallas and one Germany replica, QUORUM requires both; that layout cannot
provide the automatic independent-region survival being requested. More replicas split
only between those two regions still require a carefully designed ownership/consistency
policy; a small third *coordination-only* host does not count as Scylla data quorum.

Do not buy a tiny witness expecting it to hold the third database replica. Choose a third
failure location and storage budget only after measuring the staging footprint. No hosts,
paid Cloudflare features or storage were purchased here.

## Launch gates and rollout

1. Finish and test each authority/replay change above; add dependency-aware readiness and
   fencing for gateways whose control/event view is uncertain.
2. Rehearse actual Strafe schema/data on an isolated clone, without replaying destructive
   migrations or replacing the production keyspace. Prove username/invite single-use
   claims, roles, kicks, bans, session revocations and private-room visibility under faults.
3. Test persisted messages, retry idempotence, event ordering/gaps, media reconnect and
   encrypted history/key recovery from web, desktop and mobile.
4. Test partition and crash matrices: lose Dallas, Germany, third region, majority/minority
   split, delayed/duplicated events, paused writer, full disk, restore and rolling versions.
   Fail closed when authority is unavailable. Do not claim exactly-once effects from leases.
5. Validate replicated object availability/deletion and mixed-region E2EE calls. Use real
   independent machines to measure WAN p95/p99; local container timings cannot substitute.
6. Confirm host/storage costs and access; add encrypted private links and origin protection.
   Preserve `strafe.chat` and compatibility endpoints. Add weighted ingress, then geography,
   with Cloudflare health checks compatible with Origin CA and Authenticated Origin Pulls.
7. Cut over a small cohort only after every gate passes. Return new traffic to the healthy
   region on failure, drain sockets/calls and rebuild state after reconnect. Never delete
   keys or reset Redis clocks as a rollback action.

Production remains on the existing topology until those gates are met. The first code
change and database rehearsal are intentionally insufficient to advertise full regional
availability.

## Canonical discovery and recurring scan rehearsal

The optional `REGIONAL_SCAN=1` phase now scans a separate synthetic source table directly,
without a partition index or expected-row manifest. It uses manual full-ring paging,
persists the opaque page state and completed-pass count in Scylla, applies idempotent
conditional receipts before CAS progress, and recreates the scanner after an injected
interruption. A row inserted behind the cursor must be missed in pass one, recovered in
pass two, and add nothing in pass three. Stale workers cannot overwrite newer progress.
See [the scan protocol and limits](EVENT_DELIVERY.md#resumable-canonical-discovery-rehearsal).
This is one sequential fixture task, not production scan scheduling or application delivery.


The [canonical scan run](https://github.com/StrafeChat/deploy/actions/runs/50187539887) passed
at `9c032e098fc373ce0c36f6315ca00a2e45f102d3`, along with configuration/image CI. Three
completed passes committed fifteen pages: twelve original receipts, one late-row repair,
then zero new effects. The interrupted page replay also added zero new effects. See
[recorded results and limits](evidence/2026-12-18-recurring-canonical-scan.json). The next scan
milestone is bounded token-range scheduling and recovery under competing/failed workers,
not enabling production application replay.

## Bounded scan tasks and handoff rehearsal

The optional `REGIONAL_RANGES=1` phase divides the immutable fixture into four complete
fixed token ranges. Each gets one page per scheduling round and persists its own cursor,
pass and owner epoch. The rehearsal races two explicit replacement claims after an
interrupted page, fences the old worker's progress, resumes idempotently and checks that
small ranges finish while a large partition is still being scanned. It then completes two
passes over all ranges. See [the ownership contract and limits](EVENT_DELIVERY.md#bounded-token-range-turns-and-explicit-worker-handoff).
This is a test-controller handoff, not an automatic regional recovery service.


The [range handoff rehearsal](https://github.com/StrafeChat/deploy/actions/runs/50199487857)
passed at `e43d9d0b87474d5984e850f421ec07301c0752eb`. All four ranges completed two passes
with thirty-seven receipts; the replacement race had one winner, old progress was fenced,
and replay produced no new receipts. Small ranges completed before the hot range. See
[evidence and remaining limits](evidence/2026-12-18-token-range-handoff.json). Next are actual
process-death and quorum-loss tests during handoff, plus restartable scheduling and a safe
takeover policy. No production service or regional infrastructure was changed.

## Worker crash and quorum-loss fault phase

The rehearsal now runs a separate range-fault controller after the CDC retention tests.
It SIGKILLs only its own child worker after acknowledged receipts and before its checkpoint,
replays the interrupted page under a replacement owner, then stops two disposable data
replicas. Source reads, progress reads, checkpoints and handoffs must refuse without quorum.
After restoration, owner and saved position are reread before continuation; two passes must
converge without duplicate receipts. See [the fault protocol and limits](EVENT_DELIVERY.md#worker-process-death-and-ownership-quorum-loss-rehearsal).
Automatic takeover and ambiguous commits are not certified by this phase.


The [worker crash/quorum run](https://github.com/StrafeChat/deploy/actions/runs/50202153188)
passed at `0c38899d2f7509be3c6dfd257e163c39088b28c1`: real owned-child SIGKILL, idempotent
page recovery, refusal of all four operations without quorum, verified unchanged state
after restoration, and thirty-seven receipts after two passes. See
[results and limits](evidence/2026-12-18-worker-crash-quorum.json). Next is recovery when a
handoff or checkpoint may commit but its acknowledgement is lost; automatic takeover,
restartable scheduling and application delivery remain gated. Production is unchanged.

## Uncertain reply resolution

The `REGIONAL_RANGE_FAULT=uncertain` phase suppresses acknowledgements after real conditional
writes and checks their exact outcomes with a global SERIAL read. An unobserved or competing
transition cannot silently advance work; duplicate exact CAS retries cannot increment the
cursor or owner twice. A separate pre-submission failure must replay page receipts without
duplication. See [the resolver contract and injection limits](EVENT_DELIVERY.md#resolving-uncertain-ownership-and-checkpoint-replies).
This models lost replies at the adapter boundary; wire/Paxos fault injection and durable
transition plans across controller restart remain open.


The [uncertain-reply run](https://github.com/StrafeChat/deploy/actions/runs/50207528691)
passed at `f5f273b8173db1a870399a341428e17b1a34ebcd`: suppressed real acknowledgements
resolved correctly, exact duplicate retries did not advance twice, unobserved/competing
results stopped continuation, and thirty-seven receipts converged across two passes.
Global SERIAL outcome reads also refused without quorum. See
[evidence and limits](evidence/2026-12-18-uncertain-transitions.json). Next is preserving
attempt identity and expected state durably across controller restart. This is still
isolated preparation; application replay and production rollout remain gated.

## Durable controller restart rehearsal

The `REGIONAL_RANGE_FAULT=durable` phase stores a bounded pending/completed transition plan
beside the synthetic owner/cursor. One conditional write advances progress and records
completion together. Three controllers are SIGKILLed at staging/commit barriers, and three
fresh replacement processes recover using only task ids and database state. Each must
reject stale plans, retire acknowledged metadata and converge on thirty-seven receipts
across two passes. See [the same-row protocol and limits](EVENT_DELIVERY.md#durable-same-row-recovery-plans-across-controller-death).
This remains an isolated protocol experiment; production mutation journals and scheduler
discovery/takeover are not implemented by it.


The [durable-plan run](https://github.com/StrafeChat/deploy/actions/runs/50214388641)
passed at `8c90f4bb58a50209d6a949695a7423e52f32724c`. Three fresh processes recovered after
three controller SIGKILLs. Each task completed two scans with thirty-seven receipts and
no second-pass effects; stored plans were retired and stale replays refused. See
[results and scope](evidence/2026-12-18-durable-controller-plans.json). Next is finding and
scheduling unfinished jobs after restart without a hardcoded fixture task list. Production,
application mutation journals and automatic regional takeover remain unchanged/unimplemented.

## Restartable job discovery rehearsal

The scheduler phase discovers random task ids from canonical fixture metadata, validates
full-ring coverage, resolves mixed pending/completed plans and schedules unfinished scans
using persisted revisions. It kills its own scheduler after a committed page, starts a fresh
replacement with only the group id and verifies a completed campaign restarts as a no-op.
See [protocol and limits](EVENT_DELIVERY.md#database-discovered-jobs-and-restartable-finite-scheduling).
This is a frozen finite fixture campaign with explicit recovery startup; automatic regional
takeover and production application delivery remain gated.

The [scheduler rehearsal](https://github.com/StrafeChat/deploy/actions/runs/50217563390)
passed at `9bf17e0e8da2e392d8d70ac566bc9d93ecc1bf9c`, alongside
[configuration/image CI](https://github.com/StrafeChat/deploy/actions/runs/50217564898).
Four random jobs were discovered, both unresolved plan states recovered, and a fresh
process finished after scheduler SIGKILL with only the group id supplied. All thirty-seven
receipts converged; an initially finished task stayed unchanged and a completed campaign
restart committed zero pages/effects. All earlier fault phases passed. See
[results and limits](evidence/2026-12-18-restartable-job-discovery.json). Next are concurrent
recovery and plan-stage/retirement faults before defining unattended takeover. Actual
application delivery and the remaining launch gates above still apply; production is unchanged.

## Recovery-plan concurrency and availability rehearsal

A separate plan-fault phase races independent processes through staging, commit, retirement
and complete recovery, requiring one winner and one fenced contender each time. It also
suppresses successful stage/retire replies, then removes database quorum during stage and
retire attempts. Canonical reads after restoration must preserve exact progress and plan
slots before continuation. See [protocol and limits](EVENT_DELIVERY.md#competing-plan-recovery-and-unavailable-stagingretirement).
These are bounded synthetic transition tests; automatic regional takeover and full
application delivery remain separate launch gates.

The [plan-fault rehearsal](https://github.com/StrafeChat/deploy/actions/runs/50219503973)
passed at `df9ba9e70a5b34d44483c66308babfc39c0d45a9`, alongside
[configuration/image CI](https://github.com/StrafeChat/deploy/actions/runs/50219503745).
Eight independent processes produced one winner and one fenced contender for each of
staging, commit, retirement and complete recovery. Suppressed replies preserved exact
canonical recovery. Stage/retire/SERIAL reads refused without quorum; restored plan slots
and progress matched before explicit continuation, and both tasks recovered exactly.
All earlier fault phases passed. See [evidence and scope](evidence/2026-12-18-plan-concurrency-availability.json).
Next is defining and testing scheduler takeover authority and bounded scheduling under
competing startup/repeated failures; these operation-level races alone do not authorize
automatic regional takeover. Application delivery and the remaining launch gates still apply.
Production is unchanged.

## One-use scheduler takeover grants

The grant fixture narrows restart authority to a persisted one-use grant for an exact job
state. Consuming it atomically stores the existing recoverable handoff plan. Competing
starts and stale grant replays must fail safely; four acknowledged-page scheduler crashes
must serve all four ranges before reclaim. Ungranted restart cannot change progress, and
explicit grant renewal follows confirmed process death before finishing the campaign.
See [authority rules and limits](EVENT_DELIVERY.md#one-use-scheduler-takeover-authority).
This prepares a safe authorization boundary; automatic failure detection and production
regional takeover are not enabled.

The [takeover-grant rehearsal](https://github.com/StrafeChat/deploy/actions/runs/50221693689)
passed at `fe96d31d541156876b48423162ffb00bfb0af7b5`, alongside
[configuration/image CI](https://github.com/StrafeChat/deploy/actions/runs/50221695258).
Competing starts had one winner and a zero-page loser. Four joined scheduler SIGKILLs
served four distinct ranges; consumed-grant replay and ungranted restart were refused
without changed progress. Explicit renewal after confirmed process death allowed all four
jobs to finish, and completed jobs refused grants/restarts. All earlier fault phases passed.
See [verified evidence and limits](evidence/2026-12-18-one-use-takeover-grants.json).
Next are faults during grant issuance/consumption and a verifiable quiescence/failure-detection
policy. Automatic regional takeover and production application delivery remain gated;
production is unchanged.

## Grant crash/reply-loss faults and quiescence policy

The grant-fault phase kills issuer/consumer processes after grant writes and requires fresh
processes, supplied only task ids, to recover exact canonical authority. Lost replies must
not permit grant replacement/reuse or adoption of a dead claimant. The existing quorum
outage now checks grant issuance and consumption too. See
[fault boundaries](EVENT_DELIVERY.md#grant-issuance-and-consumption-fault-boundaries) and
[required quiescence evidence](EVENT_DELIVERY.md#quiescence-required-before-grant-issuance).
Confirmed local child exit is tested; remote stop/fencing and automatic failure detection
remain unimplemented. A heartbeat timeout or unreachable host cannot authorize takeover.

The [grant-fault rehearsal](https://github.com/StrafeChat/deploy/actions/runs/50224277741)
passed at `37daf143214f6432515e305eedc07368e3430cfb`, alongside
[configuration/image CI](https://github.com/StrafeChat/deploy/actions/runs/50224278469).
Two joined SIGKILLs and three fresh recovery processes preserved exact grant/plan authority.
Lost replies could not replace or reuse grants; dead claimants required separate fresh
authority. Already-cancelled requests preserved observed state. Grant issue/consume refused
during actual quorum loss and recovered exact authority after restoration. All earlier
fault phases passed. See [evidence and limits](evidence/2026-12-18-grant-fault-boundaries.json).
The quiescence policy is documented; remote stop/fencing verification is not implemented.
Next is a controlled stop/fencing interface and testing a still-running but disconnected
worker before any unattended takeover. Production and automatic failover remain unchanged.

## Verified local stop adapter

A dedicated worker container is disconnected from the disposable database network while
remaining alive. The rehearsal must refuse takeover until the exact labelled generation
is stopped and its exit verified. A replacement then finishes the campaign; explicitly
restarting the old generation must fail before source I/O and leave progress unchanged.
See [adapter rules and limits](EVENT_DELIVERY.md#verified-local-worker-stopping-and-a-disconnected-live-worker).
This is local Docker verification, not remote VPS power-fencing or automatic failover.

Preparation remains at the recovery-foundation/lab stage. Production still depends on
Dallas. The remaining major work is application message/event recovery and shared jobs/IDs,
replicated object availability, regional voice, full-app/independent-host fault tests, then
host provisioning and gradual rollout. Passing another synthetic recovery phase does not
complete those application and infrastructure gates.

The [verified-stop rehearsal](https://github.com/StrafeChat/deploy/actions/runs/50226487128)
passed at `00a5d95a26ed96f7146a6052661fbaf95e37de31`, alongside
[configuration/image CI](https://github.com/StrafeChat/deploy/actions/runs/50226488197).
An actually disconnected worker remained alive and could not authorize takeover. A wrong
worker-generation stop was refused without mutation. Verified exit of the exact labelled
container permitted a fresh grant; its replacement completed two passes at epoch three.
Restarting the old container failed before source work and left completed state unchanged.
All earlier fault phases passed. See [evidence and limits](evidence/2026-12-18-verified-local-worker-stop.json).
Next is application-level message/event recovery in an isolated multi-region Strafe stack.
Provider-specific remote fencing remains an infrastructure rollout gate. Production is
unchanged; this remains preparation, not a completed regional deployment.

## Actual application integration baseline

The separate [regional app rehearsal](APP_RECOVERY.md) builds pinned real API and gateway
binaries against a fresh three-DC application schema. It checks same-instance identity,
message delivery, current create/edit/delete history after gateway transport interruption,
permission revocation and either simulated region stopping. A single shared Redis remains
an explicit dependency. This is canonical REST catch-up after reconnect; durable publication
and full client encryption are not claimed by it. Production remains unchanged.

The [first real app rehearsal](https://github.com/StrafeChat/deploy/actions/runs/50229896197)
passed seventeen assertions at deploy `c4ea3be13977ccf1a050c69addf0afa9abc838ca`
with the pinned backend candidate. Cross-region messages, reconnect history after offline
create/edit/delete, revoked private-room access and either simulated region stopping all
passed. Returning Dallas read the message acknowledged by Germany during the outage.
See [evidence](evidence/2026-12-18-regional-app-baseline.json) and
[application scope/next gap](APP_RECOVERY.md). Next is recovery when the API dies between
mutation and publication. Shared Redis and the other application/infrastructure launch
gates remain open. Production is unchanged.


## Message write/publication recovery proven in staging

The [expanded regional app rehearsal](https://github.com/StrafeChat/deploy/actions/runs/50232450969)
passed **40 assertions** at deploy `f0c3c7aa0fa9a091ab9a5348c88bb49f0d8b2dc4`,
using equinox `f689dd14ded9e7c9afdf7565459dc76b56386dbc`. The harness killed an
API after each create, edit and deletion was committed but before its HTTP acknowledgement
or gateway publication. The other regional API could read the committed state. Explicit
bounded recovery published an internal room invalidation, closed affected old sockets,
conditionally cleared markers and became a no-op on rerun. Reconnected observers fetched
current history, including edits and excluding deletions; no internal control became a
client content frame. A failed publication retained the pending marker.

The real-Scylla repository test also passed conditional clear during a concurrent edit,
scan-bound refusal and recovery of scrubbed deleted rows. The original transport-gap,
private-room revocation and either-region loss checks still passed. The fresh schema applied
64 migrations once. [Backend CI](https://github.com/StrafeChat/equinox/actions/runs/50232114805),
[115 federation privacy assertions](https://github.com/StrafeChat/equinox/actions/runs/50232114615)
and [deployment configuration/image CI](https://github.com/StrafeChat/deploy/actions/runs/50232451930)
passed. See [recorded evidence](evidence/2026-12-18-message-write-recovery.json) and
[the recovery contract](APP_RECOVERY.md).

This closes the deterministic **manual notification/reload recovery** fixture gap, not the
whole mutation-effects problem. The flag remains off by default; no automatic worker runs.
Next is discoverable bounded recovery and idempotent repair of room last-message/dependent
state before automatic use. Full client history/reconnect behavior, other writers/effects,
shared Redis, objects, voice, independent hosts and rollout remain gates. Production is
unchanged.


## Paged message discovery and normal publication completion

The [expanded rehearsal](https://github.com/StrafeChat/deploy/actions/runs/50234618799)
passed **42 assertions** at deploy `8aafd575b5dabd42ee506fae38eaeb56b729026c`,
using equinox `4396d61b46fa95251d8ed492b1bed36e870bc8e5`. Two-row pages and two
complete passes found create/edit/delete crash leftovers without room IDs. Healthy ordinary
create/edit/delete publications cleared their own revisions and caused no recovery reconnects.
A one-page budget correctly refused to claim scan completion. Previous failed-publication,
permission-revocation, transport-gap and either-region outage assertions still passed.

Three live-Scylla repository tests passed, including exact publication completion against a
concurrent newer edit and discovery of an edit made behind an already processed cursor on
the next complete pass. [Backend CI](https://github.com/StrafeChat/equinox/actions/runs/50234546828),
[115 federation privacy checks](https://github.com/StrafeChat/equinox/actions/runs/50234546760)
and [deployment CI](https://github.com/StrafeChat/deploy/actions/runs/50234619193) passed.
See [evidence and bounds](evidence/2026-12-18-paged-message-recovery.json).

This is finite, explicitly invoked staging discovery, with no production scheduler. Other
writer paths, full-scan capacity and slow-writer overlap remain gates. The marker covers
notification only; next is safe, idempotent repair of room last-message/dependent state.
Client behavior, shared Redis, objects, voice, independent hosts and rollout remain open.
Production is unchanged.


## Local space-room preview recovery verified

The [preview recovery rehearsal](https://github.com/StrafeChat/deploy/actions/runs/50304199560)
passed **50 regional assertions** at deploy `549a04b99145913c2f411a606f518f3e64ff100f`,
using equinox `b13da91117ca03f49dcd1abbb8e6afa7c615edd2`. Create/delete writer crashes
left demonstrably stale room last-message pointers. Paged recovery through the surviving
region repaired them from canonical surviving history; fresh READY carried the correct
pointer after create/edit/delete recovery. Existing healthy-client, privacy, publication
failure and either-region outage checks remained green.

Eight live repository tests passed, including newer concurrent projections, unchanged-pointer
ABA, deletion of the room during repair, empty history, bounded-scan refusal, unsupported
PM/mirror paths and marker retention after preview failure. The fresh application keyspace
applied 65 migrations once. [Backend CI](https://github.com/StrafeChat/equinox/actions/runs/50304061653),
[115 federation privacy checks](https://github.com/StrafeChat/equinox/actions/runs/50304061964)
and [deployment CI](https://github.com/StrafeChat/deploy/actions/runs/50304200458) passed.
See [recorded evidence](evidence/2026-12-18-room-preview-recovery.json).

`REGIONAL_ROOM_PREVIEW_RECOVERY` remains off by default and requires the message recovery
flag, migration 067 and all writers participating in the revision protocol together. This
repairs local space-text previews, without changing anyone's read cursor. Next are PM
participant preview indexes and safe read/mention-state recovery; those counters must not
be blindly replayed. Other writer coverage, client merge behavior, capacity, shared Redis,
objects, voice, independent hosts, fencing and rollout remain gates. Production is unchanged.


## PM sidebar preview recovery verified

The [private-preview rehearsal](https://github.com/StrafeChat/deploy/actions/runs/50308776406)
passed **70 regional assertions** at deploy `aa67f50053db6d3aeee47bf757753ee4eef2d39d`,
using equinox `659f0fc75a42193e83473a2a7af52ccb81d0f7cb`. Encrypted PM create/delete
writer crashes recovered through the surviving API. Both participants' fresh READY/sidebar
pointers matched canonical history, with the recipient's read cursor and mute/notification
settings preserved. Empty PM previews cleared, departed group-PM membership stayed absent
from sidebar/READY, and history access remained forbidden. Earlier space-room, privacy,
failed-publication and either-region outage checks also passed.

Ten live repository test groups passed, including separate PM/group PM revision-race
subcases, stale personal preview copies, no removed-row recreation and mapped-room exclusion.
[Backend CI](https://github.com/StrafeChat/equinox/actions/runs/50308192564),
[115 federation privacy checks](https://github.com/StrafeChat/equinox/actions/runs/50308192799)
and [deployment CI](https://github.com/StrafeChat/deploy/actions/runs/50308774476) passed.
No migration beyond 067 was needed. See [evidence](evidence/2026-12-18-private-preview-recovery.json).

The repair uses the shared canonical room pointer for trusted local private-room sidebars;
it deliberately leaves duplicate raw preview caches and personal state untouched. Read/mention
effect recovery is next. Other writer coverage, markerless backfill, actual clients, capacity,
shared Redis, objects, voice, independent hosts, fencing and rollout remain gates. Both flags
remain off by default and no production scheduler runs. Production is unchanged.


## Private read-cursor foundation verified

The [latest rehearsal](https://github.com/StrafeChat/deploy/actions/runs/50311710327)
passed 76 regional assertions, including cross-region PM cursor concurrency and persistence
without Dallas. Seven live cursor race cases passed, including same-timestamp leave/rejoin.
Migration 068 and the existing opt-in preview flag are required together across all writers.
See [the contract and limits](APP_RECOVERY.md#private-read-cursor-concurrency-foundation)
and [evidence](evidence/2026-12-18-private-read-cursor.json).

This guards persisted private cursors; interrupted read-event delivery, mention baseline
races and client event ordering remain unresolved. No production configuration or data
changed, and no automatic recovery worker was enabled. Safe read/mention effect recovery
is the next regional application gate.


## Pending private read-publication recovery verified

The [latest rehearsal](https://github.com/StrafeChat/deploy/actions/runs/50315823155)
passed 87 regional assertions. A PM ACK writer died after cursor commit; Germany recovered
its same-row marker, reloaded both affected account sessions, and left the other participant
connected. Failed publication retained work; repeated recovery caused no reconnect churn.
Thirteen live repository test groups and all backend/federation/deploy CI checks passed.
See [the protocol and limits](APP_RECOVERY.md#pending-private-read-publication-recovery)
and [evidence](evidence/2026-12-18-private-read-publication-recovery.json).

Migration 069 is additive and required before opting in across all writers/gateways. Both
flags remain off by default; no automatic worker or production setting changed. Mention
accounting, read push cleanup, client ordering and the remaining regional launch gates are
still open.


## Read-push atomic enqueue verified

Cleanup job insertion and showing-marker consumption now use one Redis script. All 49
Redis-backed push test groups, backend CI and 115 federation privacy checks passed.
See [the queue contract and limits](APP_RECOVERY.md#read-push-queue-loss-window-fix)
and [evidence](evidence/2026-12-18-read-push-atomic-enqueue.json).

Automatic delayed phone cleanup remains gated: the inspected iOS implementation removes
the whole room notification group and must protect newer unread notifications first.
The existing regional recovery command still covers gateway reloads only. No production
or mobile changes were made.


## iOS bounded read-cleanup verified

[Mobile CI](https://github.com/StrafeChat/mobile/actions/runs/50389340105) passed all
three jobs (`checks`, `ios`, `android`) on `regional-ios-read-cleanup` (`83c5476`): all 41
shared Swift tests (including 6 new `PushReadCleanupTests`), 1,505 JS tests, the unsigned
iOS simulator build with embedded `StrafeNotificationService.appex`, and the Android debug
APK build passed. See [the contract](APP_RECOVERY.md#ios-bounded-read-cleanup-verified)
and [evidence](evidence/2026-12-18-ios-bounded-read-cleanup.json). Physical-device APNs
verification, arrival-order testing, and client rollout remain open before enabling
delayed phone cleanup.


## Private mention baselines verified

The [latest rehearsal](https://github.com/StrafeChat/deploy/actions/runs/50634974274)
passed **92 regional assertions** and **16 live repository test groups** on equinox
`a18cb0e17bdfb3cf2b9c6e5e913394dc41c8ba4f`, alongside [Backend CI](https://github.com/StrafeChat/equinox/actions/runs/50634892758),
[115 federation privacy checks](https://github.com/StrafeChat/equinox/actions/runs/50634892716),
and [deploy CI](https://github.com/StrafeChat/deploy/actions/runs/50634974481). Caught-up
private ACKs now commit cursor, monotonic mention baseline, and `read_gateway_dirty`
atomically in one LWT; partial ACKs preserve newer unread mentions; standalone baseline
writes cannot move backwards or resurrect removed memberships; group-PM rejoins seed
baselines from current counters; and delete rollback skips already-read messages. See
[the contract and limits](APP_RECOVERY.md#atomic-membership-bound-private-mention-baselines-verified)
and [evidence](evidence/2026-12-20-private-mention-baselines.json).

No new migration was needed; both flags remain off by default and production is unchanged.
Counter-level mention increments/decrements on create/delete, space-room read/mention
recovery, physical-device iOS push testing, client event merging, and the remaining
regional launch gates are still open.


## Space-room read and baseline recovery verified

The [latest rehearsal](https://github.com/StrafeChat/deploy/actions/runs/50637571280)
passed **103 regional assertions** and **18 live repository test groups** on equinox
`35d6512c1987d6083346e527d30d34e5ea2d67b7`, alongside [Backend CI](https://github.com/StrafeChat/equinox/actions/runs/50637491780),
[Federation E2E](https://github.com/StrafeChat/equinox/actions/runs/50637491830), and
[deploy CI](https://github.com/StrafeChat/deploy/actions/runs/50637571571). Space rooms
(`TypeSpaceText`, `TypeSpaceVoice`, `TypeThread`) now share the same monotonic cursor,
atomic caught-up mention baseline, partial-ACK protection, `AckAll` receipt completion,
and `reconcile-reads` crash recovery as private rooms, with no new migration. See
[the contract and limits](APP_RECOVERY.md#space-room-read-cursor-mention-baseline-and-publication-recovery-verified)
and [evidence](evidence/2026-12-20-space-read-recovery.json).

Both flags remain off by default and production is unchanged. Counter-level create/delete
mention races, physical-device iOS push verification, client event merging, shared Redis,
objects, voice, independent hosts, and rollout remain open launch gates.


## Client out-of-order event merging verified

[Web CI](https://github.com/StrafeChat/web.strafe.chat/actions/runs/50640235440) passed
on `web.strafe.chat` `dev` (`75a52e0`), including the new `check:event-merge` browser
regression check. Shared SolidJS stores now enforce monotonic room previews on create,
preserve newer mentions on partial `MESSAGE_ACK`, ignore late mentions on already-read
messages, reject stale `MESSAGE_UPDATE` edits, prevent late creates/edits from
resurrecting deleted messages, and ignore stale `MESSAGE_DELETE` preview rewinds. See
[the contract and limits](APP_RECOVERY.md#client-out-of-order-event-merging-verified)
and [evidence](evidence/2026-12-20-client-event-merge.json). Production is unchanged.


## Durable Scylla SERIAL Snowflake ID authority verified

The [latest 3-DC rehearsal](https://github.com/StrafeChat/deploy/actions/runs/50645767968)
passed **105 regional assertions**, applied **68 migrations** (including additive
`070_snowflake_authority.cql`), and passed all **4 live Scylla cluster tests** on equinox
`77cac9a84781831167d269d771928a2007d74479`, alongside [Backend CI](https://github.com/StrafeChat/equinox/actions/runs/50645740280),
[Federation E2E](https://github.com/StrafeChat/equinox/actions/runs/50645740342), and
[deploy CI](https://github.com/StrafeChat/deploy/actions/runs/50645768173). Under
`REGIONAL_SCYLLA_ID_AUTHORITY=true` (off by default), regional APIs lease fenced snowflake
node IDs and reserve durable high-water windows via global Scylla SERIAL LWTs with zero
Redis ID keys, surviving API `SIGKILL`s, paused-holder fencing, backwards clock skew,
4,096/ms sequence rollover, uncertain replies, and either-region outages. See
[the contract and limits](APP_RECOVERY.md#durable-scylla-serial-snowflake-id-authority-verified)
and [evidence](evidence/2026-12-20-scylla-snowflake-authority.json). Production is unchanged.


## Durable Scylla SERIAL leases, job claims & federation nonces verified

The [latest 3-DC rehearsal](https://github.com/StrafeChat/deploy/actions/runs/50648399296)
passed **106 regional assertions**, applied **69 migrations** (including additive
`071_cluster_leases_and_nonces.cql`), and passed all **25 live Scylla test groups** on
equinox `f9c426a76c7f2b3e9adf9b04264e4ade229927ab`, alongside [Backend CI](https://github.com/StrafeChat/equinox/actions/runs/50648351663),
[Federation E2E](https://github.com/StrafeChat/equinox/actions/runs/50648351688), and
[deploy CI](https://github.com/StrafeChat/deploy/actions/runs/50648399186). Under
`REGIONAL_SCYLLA_LEASES=true` (off by default), periodic job claims, federation outbox
leases (with monotonic `generation` fencing and continuous-ownership `Renew`), and
federation replay nonces run on global Scylla SERIAL CAS with zero Redis lease/job/nonce
keys. See [the contract and limits](APP_RECOVERY.md#durable-scylla-serial-leases-job-claims--federation-nonces-verified)
and [evidence](evidence/2026-12-20-scylla-leases-and-nonces.json). Production is unchanged.


## Durable Scylla SERIAL auth ephemeral state verified

The [latest 3-DC rehearsal](https://github.com/StrafeChat/deploy/actions/runs/50651351057)
passed **112 regional assertions** and applied **70 migrations** (including additive
`072_auth_ephemeral_state.cql`) on equinox `53901a64095a6863c5bf2b103d49b3fc3182da7a`,
alongside [Backend CI](https://github.com/StrafeChat/equinox/actions/runs/50651224299),
[Federation E2E](https://github.com/StrafeChat/equinox/actions/runs/50651224300), and
[deploy CI](https://github.com/StrafeChat/deploy/actions/runs/50651351735). Under
`REGIONAL_SCYLLA_AUTH_STATE=true` (off by default), SSO OIDC state/tickets/step-up tokens,
Altcha CAPTCHA replay guards, MFA pending logins/attempts, TOTP replay guards, WebAuthn
ceremonies, and email verification/reset tokens run on global Scylla SERIAL CAS with zero
Redis auth-state keys, verified across Dallas and Germany. See
[the contract and limits](APP_RECOVERY.md#durable-scylla-serial-auth-ephemeral-state-verified)
and [evidence](evidence/2026-12-20-scylla-auth-state.json). Production is unchanged.


## Durable Scylla SERIAL security rate limits & gateway connection caps verified

The [latest 3-DC rehearsal](https://github.com/StrafeChat/deploy/actions/runs/50852960850)
passed **117 regional assertions**, applied **71 migrations** (including additive
`073_gateway_connections.cql`), and passed all **13 live Scylla cluster tests** on equinox
`9a58002211c8133124f40cd90181b3dc233ff344`, alongside [Backend CI](https://github.com/StrafeChat/equinox/actions/runs/50852820163),
[Federation E2E](https://github.com/StrafeChat/equinox/actions/runs/50852820152), and
[deploy CI](https://github.com/StrafeChat/deploy/actions/runs/50852964053). Under
`REGIONAL_SCYLLA_LIMITS=true` (off by default), security-critical API rate limits and
cross-region gateway per-account connection caps run on global Scylla SERIAL CAS (failing
closed on Scylla errors, with zero Redis per-node connection counter keys), while cosmetic
presence/activity remains regional in Redis. See
[the contract and limits](APP_RECOVERY.md#durable-scylla-serial-security-rate-limits--gateway-connection-caps-verified)
and [evidence](evidence/2026-12-21-scylla-limits-and-conncap.json). Production is unchanged.


## Durable Scylla SERIAL regional voice routing verified

The [latest 3-DC rehearsal](https://github.com/StrafeChat/deploy/actions/runs/50857239452)
passed **121 regional assertions**, applied **72 migrations** (including additive
`074_voice_room_routing.cql`), and passed all **15 live Scylla cluster tests** on equinox
`38cb98123db14aa47384e0a54de5990719591b7b`, alongside [Backend CI](https://github.com/StrafeChat/equinox/actions/runs/50857097632),
[Federation E2E](https://github.com/StrafeChat/equinox/actions/runs/50857098218), and
[deploy CI](https://github.com/StrafeChat/deploy/actions/runs/50857240951). Under
`REGIONAL_SCYLLA_VOICE_ROUTING=true` and `LIVEKIT_REGIONS_JSON` (off by default), voice
rooms are placed once via global Scylla SERIAL CAS so members joining from Dallas and
Germany share one LiveKit SFU without split-brain, with generation-fenced failover and
empty-room release. See
[the contract and limits](APP_RECOVERY.md#durable-scylla-serial-regional-voice-routing-verified)
and [evidence](evidence/2026-12-21-scylla-voice-routing.json). Production is unchanged.


## Nebula quorum-replicated multi-region S3 backend verified

[Nebula CI](https://github.com/StrafeChat/nebula/actions/runs/50876184893) passed on
`regional-replicated-storage` (`cb90f43b6916266afcd0705f9a4953f16a81b4ed`). Opt-in
`STORAGE_BACKEND=s3_replicated` (`S3_REPLICAS_JSON`, `S3_WRITE_QUORUM`, `S3_LOCAL_REPLICA`)
provides majority-quorum multi-region S3 writes with sub-quorum rollback, local-first read
failover distinguishing outages from `404`, fail-closed quorum deletion, background
quorum-verified read-repair, and zombie-safe anti-entropy backfill via `cmd/nebula-sync`. See
[the contract and limits](APP_RECOVERY.md#nebula-quorum-replicated-multi-region-s3-backend-verified)
and [evidence](evidence/2026-12-21-nebula-replicated-s3.json). Production is unchanged.


## Independent regional Redis & durable Scylla cross-region event bus verified

The [latest 3-DC rehearsal](https://github.com/StrafeChat/deploy/actions/runs/50868724997)
passed **121 regional assertions**, applied **73 migrations** (including additive
`075_regional_event_bus.cql`), and passed all **16 live Scylla cluster tests** on equinox
`5c0948a39f144f4536463278dbc93e3abbe58e95` with **two completely independent regional Redis
instances** (`dallas-redis` and `germany-redis`, zero shared Redis), alongside
[Backend CI](https://github.com/StrafeChat/equinox/actions/runs/50865494149),
[Federation E2E](https://github.com/StrafeChat/equinox/actions/runs/50865494173), and
[deploy CI](https://github.com/StrafeChat/deploy/actions/runs/50868725741). Under
`REGIONAL_SCYLLA_EVENT_BUS=true` (off by default), cross-region gateway events and
invalidations flow through `regional_gateway_events` in Scylla with fail-closed gateway
fencing, surviving full loss of Dallas (API + Gateway + Scylla + Dallas Redis) and full
loss of Germany (API + Gateway + Scylla + Germany Redis). See
[the contract and limits](APP_RECOVERY.md#independent-regional-redis--durable-scylla-cross-region-event-bus-verified)
and [evidence](evidence/2026-12-21-independent-regional-redis-event-bus.json). Production is unchanged.
