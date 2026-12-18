# Regional event delivery: implementation sequence

Status: preparation and isolated tests, 2026-12-17. Production is unchanged. This extends
Stargate's existing scoped publishers and authoritative repositories; it does not introduce
a second event system or certify independent regional Redis deployments.

## What the write audit found

| Flow | Existing durable write | Notification gap | Required behavior |
|---|---|---|---|
| Session revocation | `auth/session_repo.go`: by-user row, then token index | Process can stop before updating the index, clearing Redis, publishing SESSION_REVOKED or invoking the push hook | Canonical by-user state must dominate token indexes/caches. Connected sockets periodically revalidate. Push-hook recovery remains separate work. |
| Message creation | `messages/service.go`: repo.Create, then room/read/mention state, pushes, gateway publication, federation and bridges | A message can exist without any of those later effects | Persist a delivery intent with the message; reconcile dependent effects idempotently. A later independent journal INSERT is insufficient. |
| Scoped grants and removals | Space/room/member repository writes, then scoped publishers | Gateway can miss a permission or membership change | Reconciliation must use existing roomPermissions/CanAccessChannel. Replay must never deliver historical content using an obsolete grant. |
| Federation | Existing Scylla outbox, populated after the local mutation; Redis worker leases | Gap before outbox write; lease loss or paused sender can cause retries | Extend the existing outbox, preserve signed requests, deduplicate effects and audit ownership/fencing. Do not create a separate relay. |

The first row is implemented and regression-tested. Periodic room-access reconciliation
is prepared behind an opt-in staging switch below; durable publication/replay and the
remaining effects in the other rows are not completed features. The latest section records
an opt-in same-row message marker and manual reload recovery candidate, not automatic
replay or complete dependent-effect repair.

## Completed session authority and reconciliation

A token lookup uses the token index or Redis only to locate `(user_id, session_id)`. It
then reads `sessions_by_user` from Scylla and verifies both ids and the token hash. Missing,
replaced or revoked canonical rows cannot be authorized by a stale index/cache. Failed
canonical reads have no cache fallback. A revoke known to either row stays revoked.

This works with the current write order: the canonical row is revoked first. It deliberately
does not claim an atomic transaction across the two index partitions. Existing old backend
processes must be upgraded too: they can still trust stale data. Session renewal reads the
canonical expiry; cached old expiry cannot overwrite it at lookup.

Gateways revalidate established credentials even without a realtime notification. The first
check is spread over 15–30 seconds; subsequent checks wait 30 seconds after completion,
with a five-second timeout per check. Invalid credentials, changed identity, read failure,
timeout or a recovered worker panic close that socket. The existing person/bot resolvers
remain responsible for session expiry/revocation, bot token validity and bot/owner bans.
This is periodic enforcement, subject to scheduling, in-flight reads and database deadlines;
it is not instantaneous revocation or a room-permission revalidation protocol.

Each live socket adds periodic authoritative reads (normally token index plus canonical
session, and account lookup; bots use their existing token/ban lookups). API cache hits now
also require one canonical Scylla read. Measure regional load and WAN latency before rollout;
these correctness tests are not a capacity benchmark. No new token, payload, identity or
message-content storage is introduced. Only a hash already used for gateway authentication
is retained in connection memory until that connection closes; it is never logged.

## Durable publication contract still to implement

1. Persist mutation and recoverable delivery intent through the repository that owns the
   write. Cover normal requests, webhook/bridge posts, federation imports, system messages,
   edits and deletes. Inventory LWT and counter paths separately rather than wrapping every
   publisher after the fact. Keep `PublishToRoom`, `PublishToSpaceChannel`, `PublishToUserIn`
   and scoped grants as the publishing interface.
2. Keep journal data minimal: prefer references to existing durable state and revisions,
   not an indefinite second copy of message content. Define finite retention, deletion and
   encrypted-payload handling before adding schema. Never persist plaintext for an E2EE room.
3. Choose discoverable, bounded partitions and safe cursor advancement. An ID allocated
   before commit is not a commit watermark: a delayed writer can arrive below a cursor.
   A cursor cannot skip missing, expired, partially visible or late-written intents.
4. Respect Scylla's transaction limits. A multi-partition logged batch provides eventual
   all-or-none completion, **not cross-partition isolation**. A conditional batch requires
   one table and partition. A timeout can leave an uncertain outcome; reconcile before retry.
   The current message partition and global journal partition cannot simply be placed in
   one conditional batch. [Scylla batch semantics](https://docs.scylladb.com/manual/master/cql/dml/batch.html),
   [conditional batch constraints](https://gocql-driver.docs.scylladb.com/stable/statements/lightweight-transactions.html).
5. Poll durable state without requiring a Redis notification. Redis can wake consumers;
   losing it must not strand an intent. Checkpoint only after the intended effect is handled.
   Assume retries and duplicates; define stable event ids and client/effect deduplication.
6. Read current authorization before replaying content or grants. Preserve scopes and
   private-room viewer rules on local and federated paths. Fence a consumer when its control
   state is uncertain. Expired cursors require a fresh authoritative snapshot, not silent skips.
7. Define the READY snapshot/cursor/subscription handshake. A successful READY alone is
   not an atomic snapshot boundary. Do not replay old grants or deleted messages blindly.
8. Reconcile after the originating request has died, not only while it is alive. Include
   idempotent room last-message/read state and notification effects; counters and external
   push delivery cannot be called exactly once merely because a lease was held.

## Fault gates

Completed: canonical row changes with a deliberately stale token index; stale Redis hits;
canonical read failure; healthy gateway rechecks; revoked credentials with no notification;
changed identity; person/bot authority errors, timeouts and recovered panics. Database tests
create and remove only their own temporary keyspace. No production migrations are replayed.

Before durable delivery ships: kill immediately after mutation, after intent persistence,
during publication and before checkpoint; delay an earlier writer beyond a later cursor;
lose a wakeup; expire retention; lose quorum; change room access before replay; delete/edit
before delayed delivery; pause a lease holder; retry pushes/counters; reconnect through READY.
Verify web, desktop and mobile behavior on duplicates and ordering. Then repeat with the
actual schema on the three-DC fixture and independent hosts for WAN/capacity measurements.

## CDC feasibility experiment

The synthetic three-DC rehearsal now includes a separate `delivery_probe` table with CDC
and a 600-second log retention. It writes through one region, reads the captured change
through another, then repeats with Dallas and Germany individually unavailable. Reads and
writes both use global QUORUM. Scylla documents synchronous CDC capture at the base write's
consistency level and requires overlapping read consistency; see
[CDC consistency](https://docs.scylladb.com/manual/stable/features/cdc/cdc-consistency.html).
Failed/unacknowledged writes can have divergent base/log visibility, so CDC alone is not a
complete recovery protocol. Topology transitions, repair and retries still need testing.

This experiment scans only a tiny synthetic log. It does not implement stream generation
tracking, safe time windows, production consumer checkpoints, comprehensive TTL-gap detection, event mapping,
auth checks, or the READY handshake. It is a candidate for database-owned capture, not a
selected production event transport. CDC duplicates changed columns for its retention period;
enabling it on real tables requires a privacy/retention and capacity audit first.
No extra database, Kafka service or application package has been added.

The [three-DC CDC run](https://github.com/StrafeChat/deploy/actions/runs/50117736013) passed
on 2026-12-17 using the pinned Scylla 6.2.3 image. [Recorded evidence](evidence/2026-12-17-cdc.json)
contains the captured rows and all passed phases. The earlier quorum/SERIAL/minority tests
also passed in this run. It does not certify a production CDC reader or safe checkpoints.

The session implementation is equinox `6d161d3baf5bc539c0bc300c8f51d54c86c1987a`,
pushed to `dev`. Local race tests, build and vet passed, together with tests against a
real Scylla using isolated keyspaces. [Backend CI and database integration](https://github.com/StrafeChat/equinox/actions/runs/50117581660)
and [two-instance privacy tests](https://github.com/StrafeChat/equinox/actions/runs/50117581613)
also passed. Existing session-index/cache fault tests were observed failing before the fix.
The no-notification WebSocket tests exercise the existing resolver contract with controlled
credential/authority failures; they are not a full live-database regional gateway test.

## Prepared room-access reconciliation

Equinox `5d6944960ccc05048f63ff0e5ba6dda90a3d87af` (including `607e1e2` and
`14c4741`) adds `STARGATE_RECHECK_ROOMS=true` as an **opt-in staging** setting.
It defaults to false and is passed through compose without enabling it on production.
During the existing periodic credential pass, it checks held room/space subscriptions with
the same subscription authorizer used for joins. No access is inferred from cached scopes.
A denied or inconclusive pass closes that socket so it must authenticate and obtain READY
again. Concurrent unsubscribes and newer authoritative grants cannot be revoked by an
older read.

One five-second deadline covers credentials, permission checks and waiting for capacity.
At most four authorization calls run per socket and 32 across one gateway process; each
call can itself perform multiple parallel database reads. The budget multiplies with gateway
replicas. It does not deduplicate checks across a person's sockets or batch by space.
Large accounts, slow quorums or overload may time out and cause reconnect churn. Batch
optimization and load/WAN measurements are launch gates, not optional tuning after launch.
The periodic delay remains 15–30 seconds initially, then 30 seconds after a completed pass.
This does not provide immediate revocation, an atomic READY boundary, or durable replay.

Two always-active resolver/admission fixes are independent of the staging switch:

- A failed or missing thread-parent metadata read fails the permission snapshot instead
  of losing the inherited Section deny. A recovered override-reader panic also fails the
  snapshot rather than treating an unfilled override set as authoritative.
- READY checks canonical space membership before trusting a `spaces_by_user` locator.
  A stale index cannot re-subscribe a removed member to the space on reconnect. If READY
  assembly fails, the socket closes and its slot is released instead of advertising an
  empty account as a successful READY; reconnect can retry authoritative reads.

Local fault tests observed both permission-snapshot failures before the fix. Reconciliation
coverage includes denial, read errors, timeouts, recovered panics, grant/unsubscribe races,
shared deadline and concurrency limits, default-off behavior and unrelated-socket survival.
The two-instance fixture now runs with the staging switch enabled and includes a guarded,
disposable-keyspace-only membership deletion at origin and mirror, without API calls or
publication, while leaving locator indexes stale. It checks closure, absence of revocation
notifications, a still-valid account session, fresh READY excluding the stale space, and
continued content delivery to another member.

[The live two-instance test](https://github.com/StrafeChat/equinox/actions/runs/50124402359)
passed with **115 assertions and no failures**. [Recorded evidence](evidence/2026-12-17-room-reconciliation.json)
describes the scope and limits. The first attempt removed only the mirror row; normal
federation resync correctly repaired it from the still-valid origin member. The fixture was
corrected to revoke at the authority too, then confirmed no revocation notification arrived.
This is a single-host two-instance integration test, not same-instance WAN failover.

[Backend CI and database integration](https://github.com/StrafeChat/equinox/actions/runs/50124402364)
also passed at this head, as did the [compose/configuration and image checks](https://github.com/StrafeChat/deploy/actions/runs/50123283987).
The verified backend head is on `dev`. Production remains unchanged and periodic room
reconciliation remains disabled by default.


## Closed-manifest crash replay experiment

`regions/replay_fixture.py` extends the disposable rehearsal with a deliberately bounded
experiment. After all three acknowledged marker writes finish, it captures their actual
CDC row identities (stream id, timeuuid, batch sequence) in a fixed manifest. A separate
process scans the complete tiny log and records idempotent synthetic effects in SQLite,
then commits a separate progress receipt. Processes exit abruptly before the effect,
after the committed effect but before progress, and after progress. Each is restarted
twice; the expected result is three effects and three progress receipts, without duplicates.
No gateway events, notifications or user data are sent or stored by this fixture.

The rehearsal also creates a separate CDC table with eight-second log retention and no
base-row TTL. It captures a known manifest, waits for real log expiry, and requires the
reader to refuse that manifest before opening its effect database. The base row must still
be readable. Missing known history is a request to rebuild from authoritative state; this
fixture does not implement that rebuild. `cdc$ttl` describes the base mutation's TTL and
is not used as a log-retention deadline.

This proves only the tested local receipt/retry contract. A closed manifest knows exactly
which rows must exist; a production stream does not have that oracle. Missing unknown rows,
late/backdated writes, stream-generation changes, complete batches and safe confidence
windows remain unresolved here. Full scans and local SQLite receipts are test machinery,
not a proposed production journal or distributed checkpoint store. An external effect
needs its own idempotency contract; this experiment makes no exactly-once delivery claim.
The [CDC log schema](https://docs.scylladb.com/manual/stable/features/cdc/cdc-log-table.html)
and [Scylla CDC reader](https://github.com/scylladb/scylla-cdc-go) remain the primary
references for a future bounded, generation-aware reader.


[The extended three-DC rehearsal](https://github.com/StrafeChat/deploy/actions/runs/50167547848)
passed at deploy `3150eca968448429fd5cf3db28b0bdac82250009`, including all three crash
points, missing-known-input refusal, actual log expiry with the base row retained,
region-loss capture and minority-write refusal. [Deploy configuration/image CI](https://github.com/StrafeChat/deploy/actions/runs/50167550078)
also passed. [Recorded evidence](evidence/2026-12-17-cdc-replay.json) separates those results
from the additional local crash-boundary and duplicate/conflict checks. These are process
crashes, not host power-loss or distributed consumer-failover certification. Production
remains unchanged. The next reader milestone is generation-aware bounded polling and a
proven late-write/retention policy before mapping any application events into replay.

## Bounded CDC reader experiment

The separately pinned Go module in `regions/cdc-reader` uses Scylla's existing CDC reader
for stream-generation discovery and time-bounded stream queries. It is compiled and run
only against the disposable `regional_fixture` schema; no production dependency or CDC
setting changes. The reader and its progress/effect queries explicitly use global QUORUM;
coordinators are restricted to the fixture's third DC. The upstream reader's default
LOCAL_QUORUM is deliberately overridden.

The fixture keeps a 30-second confidence delay and two-second query windows. It writes a
newer timestamp, starts polling, then writes an older timestamp into the **same partition**
three seconds later. Both changes must be consumed. This is a bounded delayed-write test,
not evidence that arbitrarily backdated writes are safe. The controlled timestamps, default
write timeout and single-host clocks fit inside the confidence budget. Production must
inventory every explicit timestamp and timeout override, bound clock skew and late replica
visibility, and test those bounds before cursor advancement can be trusted.

Synthetic effects and per-stream progress are persisted separately in the temporary Scylla
keyspace. Progress follows the effect. Empty windows also save progress after processing
prior rows. The reader is stopped and recreated using saved generation/stream progress;
a fresh marker must arrive without Redis wakeups or repeat callbacks for earlier markers.
This restart is graceful; abrupt process crash/deduplication remains the preceding separate
experiment. Synthetic receipt upserts do not establish external-effect idempotence.

A fixture policy rejects progress older than the 600-second retention less a 40-second
reserve, future timestamps beyond two seconds, read uncertainty and backwards advancement.
It checks the previous position before saving an empty-window checkpoint too. Policy errors
on empty windows cancel the fixture rather than allowing the library's retry/log behavior
to keep it apparently healthy. Missing stream progress starts from the later of the known
application start and generation start; an expired unknown interval is refused. This is
conservative, not a complete retention proof, and the fixed retention is valid only for the
table created by this harness. Schema changes, restored/missing checkpoints and replicas
with late writes need additional handling before production.

The dependency is pinned to Scylla CDC commit `0b528195ae189f16635d556f645588e7e9fedf78`
and its Scylla gocql replacement. No local fork of discovery/window logic is introduced.
[Upstream reader configuration](https://github.com/scylladb/scylla-cdc-go/blob/0b528195ae189f16635d556f645588e7e9fedf78/reader.go)
documents confidence-window assumptions and retention clipping; the guard here refuses
expired progress instead of treating clipped history as successfully replayed.
Actual generation switching during node bootstrap/decommission, independent consumer
ownership, quorum loss during polling, authorization and the READY boundary remain gates.


Timestamp audit at backend `5d6944960ccc05048f63ff0e5ba6dda90a3d87af`: searching Go/CQL
sources found no `USING TIMESTAMP`, `USING TIMEOUT` or `WithTimestamp` overrides. This does
**not** establish a late-write bound. The pinned backend Scylla gocql v1.15.3 enables
`DefaultTimestamp` by default; the database connection sets a five-second client timeout
and two backoff retries. Driver timeouts do not prevent a paused process from later
submitting an older client timestamp. Production CDC advancement therefore still needs an
enforced timestamp-age protocol or independent reconciliation for those writes. Merely
choosing a larger confidence window is insufficient for an arbitrarily paused writer.
Changing timestamps on existing repositories also changes retry/LWW behavior and is not
silently included in this experiment.


[The corrected bounded-reader run](https://github.com/StrafeChat/deploy/actions/runs/50170117767)
passed at deploy `0116bd9ba892df9f66ffa36ed0b3fc475f287ad6`: each of the newer,
delayed-older and after-restart markers was consumed once, three durable receipts remained,
and saved generation/stream progress was reused. Earlier substrate, region-loss, crash and
actual expiry checks passed in the same run. [Configuration/image CI](https://github.com/StrafeChat/deploy/actions/runs/50170118784)
also passed. [Recorded evidence](evidence/2026-12-17-bounded-cdc.json) includes the initial
shutdown failure and its correction: normal child-reader cancellation must not cancel the
parent fixture and suppress the restart phase. Regression tests cover both intentional
stop and real uncertainty. Actual topology-driven generation switching, polling through
quorum loss and the production late-writer policy remain next gates. No production setting,
user table, migration or application publisher changed.


## Real bootstrap generation-switch rehearsal

The next fixture extends the same bounded reader without changing production code. The
shell waits until the live reader consumes `before-bootstrap`, then adds a fourth node
in the existing third DC. NTS replication stays Dallas 1 / Germany 1 / third 1: this is
four nodes holding three replicas per partition, not a new four-replica quorum rule.
The AIO preflight now requires 262144 free slots; memory budget is roughly four GiB plus
host/build overhead. No host kernel setting is changed outside the disposable CI runner.

After all four nodes report UN, the fixture queries generation metadata at QUORUM and
waits past the newer generation's activation timestamp before writing `after-bootstrap`.
The same reader must consume it, persist that newer generation and use a different stream
id for the same base partition. It then restarts from saved progress and consumes
`after-generation-restart`. All six marker callbacks and synthetic durable receipts must
occur once. Initial delayed-write/restart and later crash/retention/minority checks remain.
The minority test stops both nodes in the third DC, so it still leaves just Dallas's one
replica. The additional node is removed with the other disposable resources on exit.

This tests real bootstrap and observed generation/stream transition, not just a mocked
metadata row. The old marker is fully consumed before bootstrap begins; arbitrary
in-flight batches at a boundary, decommission, failed/bootstrap recovery, old metadata
expiry and quorum loss while polling still need separate fault cases. The six-minute
reader deadline and ten-minute log TTL bound this experiment; production late-writer,
retention/restore, ownership, authorization and READY requirements remain unchanged.
[Scylla CDC generation changes](https://docs.scylladb.com/manual/stable/features/cdc/cdc-stream-changes.html)
describes why node bootstrap creates a new generation and why its activation must be awaited.


[The live bootstrap run](https://github.com/StrafeChat/deploy/actions/runs/50171373747)
passed at deploy `873361e0ce4c6f4968085413be761a3686a1742e`, as did
[configuration/image CI](https://github.com/StrafeChat/deploy/actions/runs/50171373750).
Four nodes reached UN. The same partition changed from stream
`d0386da7906dc1ce092aba04d0000f21` before bootstrap to
`d0386da7906dc1ce0379b5acd0001321` afterward, and the post-restart marker used that new
stream too. The new generation activated at `2026-12-17T22:22:53.762Z`. All six callbacks
and durable receipts passed exactly once within the observed fixture run; this does not
establish exactly-once application delivery. Earlier delayed-write, crash replay, actual
retention expiry, regional-loss and minority refusal phases also passed.
[Recorded evidence](evidence/2026-12-17-cdc-bootstrap.json) captures the checks and limits.
This closes the one-successful-bootstrap generation-transition test; the next fault gate
is quorum loss while polling, followed by timestamp-age/paused-writer enforcement before
production event mapping. Production remains unchanged.


## Live polling through quorum loss

The disposable fixture now keeps its reader running after the generation/restart phase,
acknowledges `pending-before-quorum-loss`, then asks the shell to stop Dallas and Germany.
Both third-DC nodes remain running, but together hold only one of the three replicas per
partition. A survivor's local system query must work while an explicit QUORUM read fails.
The confidence delay gives the shell time to remove quorum before consuming the pending
marker; if the marker races disruption, the fixture refuses to count this as a valid case.

The test observes a real background CDC-poll or checkpoint authority failure. A fixture
query observer counts only live source-query authority errors, excluding intentional
cancellation, unrelated queries and later diagnostic probes. Guarded checkpoint reads and
writes separately count authority failures. The controller stops and joins the reader if
the library would otherwise keep retrying. Empty-window failures also fence that child
reader; their error no longer cancels the fixture parent needed to orchestrate recovery.
This is test-controller fencing, not implemented production consumer readiness/admission.

While quorum is absent, a bounded query of the known CDC stream and guarded checkpoint
advancement must both refuse for an availability/timeout error, not succeed or fail from
bad query syntax. The stopped reader remains fenced for ten seconds, with no newly
acknowledged checkpoints or pending-marker callback. The confirmed-progress counter counts
successful checkpoint writes only; it does not assert that failed/in-flight writes left
all replicas byte-for-byte unchanged. Timeouts remain uncertain and can have partial effects.
No local-consistency fallback or diagnostic ONE read is used to claim authoritative state.

After the shell restarts both regions and verifies an authoritative QUORUM read containing
the pending marker, the reader is recreated from saved progress. It must recover that
previously acknowledged marker and consume `after-quorum-recovery`, leaving eight observed
marker callbacks and durable synthetic receipts once each. The reader's total deadline is
eight minutes, within this fixture's ten-minute CDC retention. This short outage does not
test retention expiry during a long partition, a paused writer, distributed ownership,
external effects, application authorization or READY replay.


[The quorum-loss run](https://github.com/StrafeChat/deploy/actions/runs/50173581008)
passed at deploy `11f3595181e8afda6e4c8d20e9690f6c3219c9f0`, as did
[configuration/image CI](https://github.com/StrafeChat/deploy/actions/runs/50173581939).
The survivor reported QUORUM requiring two replicas with one alive. The observer recorded
4,822 background CDC source-query authority failures before controller fencing (checkpoint
workers did not report an authority failure first in this run). Both explicit source and
guarded progress probes refused. Acknowledged checkpoint count stayed at 1,434,814 during
the ten-second fenced interval; that count includes healthy polling before the outage.
After restoration, the pending acknowledged marker and new recovery marker were each
consumed once, leaving eight observed callbacks and eight synthetic durable receipts.
Earlier bootstrap, delayed-write, crash replay, actual expiry and minority phases passed.
[Recorded evidence](evidence/2026-12-17-cdc-quorum.json) separates these guarantees from
partial/uncertain writes and production fencing, which this fixture does not implement.

The high checkpoint count is a capacity finding, not a production configuration to copy:
the experiment polls every 100ms and immediately persists per-stream empty-window progress.
Production needs bounded/coalesced checkpointing, retry/concurrency budgets and measured
load, while retaining effect-before-progress and expiry fencing. This adds a capacity gate;
it does not invalidate the observed refusal/recovery assertions. The next correctness gate
remains paused-writer/timestamp-age enforcement or independent late-write reconciliation.
Long outages beyond retention, distributed consumer ownership, application event mapping,
authorization and READY recovery remain open. Production remains unchanged.


## Empty-window checkpoint coalescing

A deterministic test of the real consumer `Empty` path reproduced the write amplification:
100 empty callbacks made 100 durable calls before the fix. The unchanged polling/generation
configuration remains the integration baseline. The fixture consumer now persists empty
watermarks at most once per five seconds per consumer instance (and suppresses duplicate
watermarks). It still attempts durable progress immediately **after every handled synthetic
effect**. It never queues effects behind the empty-window timer or marks them handled first.

Only successful writes start the suppression interval. Failed checkpoints retain their
fencing/error path and can be retried immediately; a backwards empty watermark is refused.
Skipped empty watermarks are not advertised as durable, and `End` does not silently flush
through a cancelled or uncertain context. A restart may scan those already-checked empty
windows again, starting from the actual saved position; its first empty checkpoint is not
suppressed by an earlier consumer's timer. Known-change progress remains immediate, so
this experiment still requires each marker callback once across graceful restarts.

Counters distinguish consumer instances, empty callbacks, saved/coalesced empty watermarks,
handled-change progress and acknowledged per-stream writes. The rehearsal requires one
immediate handled checkpoint for every marker, accounting matching the underlying guarded
acknowledgements, and at least half of empty callbacks coalesced under its aggressive test
polling configuration. This threshold is a fixture regression signal, not a production SLA.
The initial generation-switch, delayed-write, crash, retention, quorum-loss and recovery
checks run unchanged. No production code, polling interval, consistency or retention is
changed by this experiment.

This reduces idle checkpoint writes, not source-poll or generation discovery traffic.
It adds a possible five-second empty-window replay interval per consumer and is not a
global checkpoint/concurrency budget across processes or streams. Production still needs
bounded aggregate load, jitter/backoff and measured capacity. The guarded repository still
reads authority before each actual save and rejects expired/uncertain progress; coalescing
is not a new authorization or retention proof. Paused-writer/timestamp-age safety remains
a separate correctness gate before application replay.


[The coalescing rehearsal](https://github.com/StrafeChat/deploy/actions/runs/50176395349)
passed at deploy `d5f3ae5677c652f96973f54384be0cfc3ab550eb`, as did
[configuration/image CI](https://github.com/StrafeChat/deploy/actions/runs/50176398284).
It observed 1,854,251 empty callbacks: 1,814,830 were coalesced and 39,421 saved progress.
All eight handled markers checkpointed immediately; 39,429 acknowledged per-stream writes
matched that accounting. There were 4,864 consumer instances across generations/restarts.
These are counts from this fixture run, not a normalized throughput comparison with the
prior run or a production capacity estimate. The polling intervals were unchanged.

All eight marker callbacks and synthetic receipts occurred once, with a real bootstrap
stream change, saved-progress restarts, quorum-loss refusal/recovery, ten-second fencing,
crash replay and actual retention-expiry checks passing. Race tests/vet passed locally and
on the rehearsal runner. [Evidence](evidence/2026-12-17-cdc-checkpoint-coalescing.json)
records the observed red/green feedback loop and scope. The root cause was unconditional
persistence of every empty callback; per-consumer coalescing addresses that amplification.
No debug-only logs, local dependency fork or production setting was added. Source polling,
aggregate checkpoint budgets and backoff/jitter still require capacity work. Paused-writer
safety remains the next correctness gate; production remains unchanged.


## Paused writer and authoritative immutable-partition repair

The fixture adds a separate CDC table containing one known partition of immutable operation
rows. It starts a reader, consumes an anchor to learn the stream, captures a timestamped
insert for a new operation and holds submission until **saved durable stream progress** is
more than one second past that timestamp. It then submits the held request at QUORUM.
This models a writer paused after choosing a timestamp; it does not alter host clocks or
claim to freeze a process with SIGSTOP. Existing production timestamps/retry behavior stay
unchanged.

The late base row and its CDC entry must both be readable at QUORUM, with the entry below
the saved cursor. A later fence marker in the same source partition must be consumed, yet
the late marker must remain absent from callbacks. This is a required counterexample to
relying on forward CDC progress alone, including with a larger confidence window.

The recovery experiment stops the reader and scans the **known source partition** at
QUORUM, with a 100-row limit (oversized or failed reads refuse before applying receipts).
It reconciles each immutable operation into a synthetic receipt keyed by partition and
operation id using global SERIAL `INSERT IF NOT EXISTS`, checking existing values on a
retry. The first scan must recover exactly the missed operation; a second scan must add
nothing. Reusing its operation id with different data must refuse without changing the
receipt. Reader restart from unchanged saved progress must then consume a fresh marker;
all four logical operations must have one receipt each.

The conditional receipt is itself the synthetic effect; it is not an exactly-once wrapper
for a push, external action or counter. Repair does not rewind CDC, advance its cursor to
hide a gap, require a Redis wakeup or change the original mutation's timestamp. It does
not depend on a pre-recorded manifest of expected source rows. That distinguishes it from
the earlier closed-manifest experiment, but it still knows exactly which partition to scan.

This demonstrates the recovery shape for immutable state only. Production needs exhaustive
partition discovery (an arbitrary old writer cannot be excluded by a recent-ID/time scan),
bounded recurring scans and persisted scan ownership/progress, current authorization before
any delivery, and explicit handling of edits, deletes and retention. Source paging is not
an atomic snapshot; a concurrent or later insertion needs a subsequent complete pass.
An immutable-value conflict is an error, never silently overwritten. Clock-skew/write
visibility bounds, partial-write outcomes and backups still need testing. Application
replay remains gated on that complete protocol. The parent reader deadline is nine minutes
and the new phase has its own three-minute deadline, within this synthetic ten-minute log
retention; production retention policy is unchanged.


[The paused-writer run](https://github.com/StrafeChat/deploy/actions/runs/50180111366)
passed at deploy `61347818a33d728d7e675645a3c9db5568f91f66`, as did
[configuration/image CI](https://github.com/StrafeChat/deploy/actions/runs/50180113264).
The held timestamp was `2026-12-17T23:15:46.760299536Z`. Its acknowledged CDC row
`ca4dc02e-fa6f-11f1-85f2-a0ded1a2c36e` appeared below saved cursor
`cd52fe6e-fa6f-11f1-8080-808080808080`. The later fence and restart marker used the same
source stream as the anchor (`c31e5760ed7ceed777b3abeb84001001`), while the late operation
never reached the forward CDC callback. The first authoritative scan recovered one receipt,
the second recovered none, the conflicting retry was refused, and all four logical
operations had one acknowledged receipt. This verifies the fixed-partition recovery shape;
it does not make forward CDC complete for paused writers.

[Recorded evidence](evidence/2026-12-17-paused-writer-repair.json) includes the counterexample,
repair checks and limits. Earlier bootstrap, coalescing, quorum loss, crash and actual expiry
phases also passed in the same run; local race tests and vet passed. Production remains
unchanged. The next implementation gate is durable discovery and resumable recurring
reconciliation over all eligible immutable source partitions, with bounded ownership and
current authorization before delivery. Edits/deletes, retention, external effects and READY
still need their own complete protocols before application replay can ship.


## Resumable canonical discovery rehearsal

The isolated `REGIONAL_SCAN=1` phase extends discovery beyond the preceding known-partition
repair. A separate immutable synthetic table has twelve partitions; the scanner reads the
base table itself with a full-ring SELECT. It has no list of partition ids and no secondary
index whose independent write could be missed. The controller knows the seeded fixture
size only to assert coverage. This first implementation is one sequential task, not
parallel token-range ownership or a production scanner.

Manual paging disables driver auto-prefetch, requests three rows per page and rejects a
page over sixteen rows before effects. Every page is fully read and closed successfully
before applying any receipts. Failed source/progress reads or conflicting immutable values
refuse progress. An empty intermediate page continues using its returned state; only an
empty next-state marks a completed pass and resets scanning to the beginning. The fixture
caps the number of pages and has a 45-second deadline inside the existing nine-minute
reader budget. Production policy and CDC retention remain unchanged.

Progress stores revision, pass, opaque state and a contract hash identifying the exact
query, page setting, protocol 4 and source table UUID. The fixture pins protocol 4. A
recreated scanner refuses an incompatible contract rather than using an opaque state with
a different query/schema/protocol. The table UUID comes from local schema metadata; this
is not proof of cluster-wide schema agreement or safe live schema changes. Do not expose
or log paging state: it may contain primary-key data. See the pinned driver's
[manual paging documentation](https://gocql-driver.docs.scylladb.com/v1.20.0/statements/paging.md)
and Scylla's [full-table range paging explanation](https://www.scylladb.com/2018/11/01/more-efficient-range-scan-paging-with-scylla-3-0/).

All source/effect/progress data use global QUORUM; conditional receipts and cursor updates
use global SERIAL. Receipt identity is `(scope, operation)`, and retry verifies the stored
immutable value. Receipts are the synthetic effects themselves. A revision CAS guards
progress after **all** page effects. It prevents a stale worker overwriting newer progress,
but it is not exclusive worker ownership and cannot fence external actions. Concurrent
workers may repeat idempotent receipts. An uncertain save stops the attempt; a subsequent
attempt must reread durable progress. No error silently resets a cursor or weakens consistency.

The controller commits page one, inserts a clustering row behind that page, then injects
an interruption after page-two receipts and before progress. It verifies unchanged durable
progress, reconstructs the scanner, and requires zero new effects on replay of that page.
An attempted stale progress write must fail. The first completed pass must discover all
twelve original rows without the late row, the second must recover exactly that row, and
the third must create nothing. The final thirteen receipts are reread from Scylla. A
query-contract mismatch must refuse reuse. This is an injected interruption and object
reconstruction, not an OS process-kill test. Existing separate process-crash tests remain.

Paging is not a snapshot. Recurring passes catch retained, eventually visible immutable
rows after the scan passes their location, without needing a bound on writer pause time.
There is no bounded detection latency under continuous overload, no recovery guarantee
for a row deleted/expired before a pass reaches it, and no historical edit/delete replay.
Real tables need bounded token-range scheduling, fair recurrence and byte/work budgets,
ownership/recovery tests through quorum loss and topology changes, schema-upgrade policy,
retention/deletion semantics, current authorization and the existing publishing path.
Production remains unchanged; this fixture must not be wired into delivery as-is.


[The canonical discovery run](https://github.com/StrafeChat/deploy/actions/runs/50187539887)
passed at deploy `9c032e098fc373ce0c36f6315ca00a2e45f102d3`; its
[configuration/image CI](https://github.com/StrafeChat/deploy/actions/runs/50187541689)
also passed. The scanner committed fifteen pages across three full passes. The first
found twelve original receipts, the second added one late-row receipt, and the third
added none. Replaying the interrupted second page created zero new receipts; stale
progress and incompatible contract attempts were refused. Final receipt count was thirteen.
Earlier CDC/bootstrap/quorum loss, paused-writer repair, process-crash and real-expiry tests
all passed in the same run. Local race tests and vet passed.

[Recorded evidence](evidence/2026-12-18-recurring-canonical-scan.json) captures these results
and their scope. Production remains unchanged. Next comes bounded token-range scheduling
and recovery under competing/failed workers, with fair recurring coverage. Immutable
receipt convergence is still only one building block: application edits/deletes, retention,
authorization, existing publisher integration and READY require complete protocols.

## Bounded token-range turns and explicit worker handoff

`REGIONAL_RANGES=1` extends the same isolated immutable source fixture. Four fixed,
non-overlapping inclusive ranges cover the entire signed 64-bit token domain, including
both endpoints. Each task binds its opaque page state to the exact query, bounds, source
table UUID, protocol and page setting. It reuses the preceding bounded page/effect-before-
progress implementation; receipt identity remains the full `(scope, operation)` key.
Token range behavior is described in Scylla's
[token function documentation](https://docs.scylladb.com/manual/stable/cql/functions.html).

A sequential round gives each unfinished range one page turn; completed ranges wait until
all ranges are scheduled for the next target pass. Twenty-four extra rows in one partition
make a deliberately hot range. After five rounds, the other ranges must have completed
pass one while the hot range is still pending. This proves bounded page turns in a small
fixture, not latency fairness: one slow query still occupies its timeout, and page row caps
do not bound large payload bytes. Parallelism, adaptive ranges, durable scheduling across
controller restart and measured load remain open.

Each range has its own Scylla progress row with owner identity, epoch and revision. All
initialization, handoffs and progress writes are conditional, using global SERIAL with
QUORUM acknowledgements. A handoff compares the observed owner/epoch/revision/contract,
changes owner, increments epoch and revision, and preserves the page state and pass.
Checkpoint writes compare that identity as well as revision. Old workers refuse a load
with a different owner/epoch; an already-running page cannot commit its checkpoint after
handoff. There is no TTL, client-clock lease, unconditional ownership write or Redis claim.
Uncertain writes stop the attempt; a replacement must reread state, not assume a timeout
means rollback. See Scylla's [conditional write semantics](https://docs.scylladb.com/manual/stable/features/lwt.html).

The test controller pauses a worker after receipts and before its checkpoint. Two
replacement goroutines race against the same observed ownership record; exactly one must
win, and the other must receive the explicit ownership-conflict error. The old checkpoint
must fail with that error. Reconstructed work under the winning identity starts at the
unchanged page position and adds zero receipts when repeating the interrupted page. The
old identity must also refuse later loads and saves. Two passes over all four ranges must
converge on thirty-seven receipts, with no new receipts in pass two.

This is **explicit test-controller takeover**, not an automatic failure detector, elapsed-
time lease or production worker service. A stale worker may still finish idempotent receipt
writes between a load and its refused checkpoint. Ownership of progress does not fence a
push, counter or external side effect; the receipts themselves remain the synthetic
effects. No application publisher is changed. Next gates include actual process death,
quorum loss during handoff/progress, restartable scheduling, work/byte budgets and a safe
operational takeover policy. Edits/deletes, retention and authorization before application
delivery remain separate requirements. The phase has its own 45-second deadline within
the existing nine-minute reader deadline; source CDC retention and production stay unchanged.


[The token-range handoff run](https://github.com/StrafeChat/deploy/actions/runs/50199487857)
passed at deploy `e43d9d0b87474d5984e850f421ec07301c0752eb`, along with
[configuration/image CI](https://github.com/StrafeChat/deploy/actions/runs/50199489622).
Four ranges completed two passes in thirty committed pages, yielding thirty-seven final
receipts. Exactly one competing replacement won. The old worker's checkpoint and later
loads/saves were refused; takeover preserved scan position and its repeated page added
zero receipts. All other ranges completed pass one while the hot range remained pending.
The second pass created no receipts. Local race tests/vet and all earlier fault phases
also passed. See [recorded evidence](evidence/2026-12-18-token-range-handoff.json).

The scheduler still has a target-pass barrier, and a failed read aborts its round. Fair
recurring scheduling across controller restart and independent failed-range isolation are
not implemented. Next fault gates are actual worker-process death and loss of quorum
during ownership/progress transitions, followed by a durable operational takeover policy.
Production remains unchanged; passing this fixture does not enable application replay.

## Worker process death and ownership quorum-loss rehearsal

A separate `REGIONAL_RANGE_FAULT=controller` execution runs after the CDC capture,
closed-manifest replay and actual-expiry assertions. It has a three-minute deadline and
uses the retained immutable scan source; it does not increase CDC retention or the
existing reader's nine-minute deadline. The shell still owns only disposable containers,
networks and volumes. No production process, environment, schema or data is touched.

The controller creates a separate synthetic receipt table and progress task, then starts
one child of its own executable. The child opens its own Scylla session and scans one page.
After all conditional receipts have been acknowledged, a file barrier blocks its checkpoint.
The parent kills **that child only**, joins it, and requires an OS SIGKILL exit status.
It rereads unchanged durable progress, explicitly hands ownership to a replacement epoch,
and repeats the interrupted page with zero new receipts before saving its position.
This is a real process kill, unlike the preceding goroutine-pause handoff experiment.

Once partial-pass progress is saved, a shell barrier stops Dallas and Germany. The two
third-DC nodes still hold only one data replica per partition. A surviving-node probe must
prove that Scylla itself refuses global QUORUM. The controller separately requires database
availability errors from its source page query, owned-progress read, conditional checkpoint
and conditional handoff. A stale-owner conflict, unrelated error or success does not count
as the required quorum refusal. There is no ONE/LOCAL_QUORUM fallback or ownership TTL.

The shell restores both nodes and proves a successful global QUORUM read before releasing
the controller. The controller rereads owner/epoch, revision, pass, contract and page state;
all must match the saved partial-pass position. It never assumes a failed request rolled
back. Only then may another explicit handoff proceed. Two complete passes must converge
on thirty-seven receipts, with no new receipts in pass two. The killed identity must fail
both owned-progress reads and checkpoint writes after recovery.

This tests complete quorum unavailability after two nodes are confirmed stopped. It does
not inject a lost acknowledgement after a Paxos proposal/commit, crash inside Scylla, a
one-way WAN partition, disk loss or restoration from backup. Those ambiguous-commit and
storage cases need separate tests. The controller still triggers handoffs explicitly;
automatic failure detection, restartable scheduling, fairness across repeated passes and
an operational takeover policy remain open. Progress fencing still does not fence external
side effects; receipts are the synthetic effects. Application authorization, edits/deletes,
retention and publisher integration remain gated. Production remains unchanged.


[The process-crash and ownership-quorum run](https://github.com/StrafeChat/deploy/actions/runs/50202153188)
passed at deploy `0c38899d2f7509be3c6dfd257e163c39088b28c1`, alongside
[configuration/image CI](https://github.com/StrafeChat/deploy/actions/runs/50202151816).
The child exited from SIGKILL, its unsaved page replay added zero receipts, and all four
source/progress/handoff operations refused without quorum. After restoration, the saved
owner/epoch and cursor fields were unchanged. A subsequent explicit handoff reached epoch
three; the killed identity could neither load nor save progress. Two complete passes
converged on thirty-seven receipts, with no new receipts in pass two.

[Recorded evidence](evidence/2026-12-18-worker-crash-quorum.json) includes the earlier fault
phases, which also passed in this run. Local race tests/vet passed. Replacement execution
uses the controller's independent session; no memory or session from the killed worker is
reused. This run proves neither general rollback on failure nor safe recovery from a lost
commit acknowledgement. The next protocol gate is ambiguous handoff/checkpoint outcomes:
reread durable identity and position to decide whether an uncertain transition committed,
without blind retries or unconditional cursor/owner resets. Restartable scheduling and an
operational takeover policy still follow. Production remains unchanged.

## Resolving uncertain ownership and checkpoint replies

The separate `REGIONAL_RANGE_FAULT=uncertain` fixture adds explicit expected-before and
expected-after transition records in caller memory. A handoff preserves position and
increments both epoch and revision; a checkpoint preserves owner/epoch and increments
revision while moving within a pass or finishing exactly one pass. Invalid transition
plans are refused before submission. All underlying writes remain conditional global
SERIAL operations with QUORUM acknowledgements.

On an availability error or conditional conflict, resolution reads exactly one progress
partition at **global SERIAL**. Ordinary QUORUM is insufficient to resolve a conditional
write that may still be completing; see Scylla's
[Reading with Paxos and LWT error handling](https://docs.scylladb.com/manual/stable/features/lwt.html).
There is no cache, QUORUM or ONE fallback for that outcome read. Failed reads stop the
attempt. Its complete owner/epoch/revision/pass/contract/state must match the requested
after-state to recognize success. A different transition, newer checkpoint, changed query
contract or owner is refused rather than adopted.

If the before-state is observed, the result is explicitly **unobserved**, not rollback or
success. A delayed original request can still arrive after that read. Only the identical
original CAS may be retried: its old owner/epoch/revision/contract preconditions ensure
that the original and retry cannot both advance progress. An exact duplicate whose CAS
now conflicts can be recognized by its exact after-state; no unconditional write or
second epoch/revision increment is used. The resolver performs no automatic retry loop.
A successful resolution is a point-in-time observation, not permanent ownership; later
loads and checkpoints continue checking owner/epoch/revision.

The integration injector discards a real successful database acknowledgement at the
**adapter-to-caller boundary**, replacing it with `ErrTimeoutNoResponse`. This is a
controlled response-suppression experiment, not TCP packet loss, a failed Scylla
coordinator or mid-Paxos fault injection. It exercises a lost handoff reply and checkpoint
reply, duplicate checkpoint CAS, a failure before submitting a checkpoint after receipts,
and a competing owner winning instead of the requested transition. The source has
thirty-seven immutable rows; two full passes must converge without new receipts on the
second. The earlier real quorum-loss phase also requires the SERIAL outcome read itself
to refuse while quorum is absent. Unit tests cover unresolved reads, mismatched state,
superseded epochs and a delayed original arriving after an unobserved result.

Transition plans are retained in memory in this fixture. Persisting recoverable attempt
identity/plans across controller restart, integrating a durable scheduler and safe takeover
policy, and injecting actual wire/coordinator/storage faults remain open. No new durable
journal or production API is added here. Receipt convergence still does not authorize
external effects or bypass current application permissions, retention or E2EE. Production
remains unchanged.


[The uncertain-transition run](https://github.com/StrafeChat/deploy/actions/runs/50207528691)
passed at deploy `f5f273b8173db1a870399a341428e17b1a34ebcd`, along with
[configuration/image CI](https://github.com/StrafeChat/deploy/actions/runs/50207530090).
Suppressed successful handoff/checkpoint replies were resolved by exact global SERIAL
state; an exact duplicate checkpoint caused no extra revision. The unobserved case stopped
without moving progress, its repeated page added zero receipts, and a competing owner was
refused. Two passes converged on thirty-seven receipts at epoch three, with no second-pass
effects. SERIAL outcome resolution also refused during the real quorum-loss phase.
All earlier fault phases, local race tests and vet passed.

[Recorded evidence](evidence/2026-12-18-uncertain-transitions.json) distinguishes adapter
response suppression from actual network/Paxos fault injection. Expected transition plans
remain in caller memory. Next is durable attempt identity and expected state across
controller restart, with safe recovery rather than blind resubmission; restartable scheduling
and operational takeover policy still follow. Production remains unchanged.

## Durable same-row recovery plans across controller death

The separate `REGIONAL_RANGE_FAULT=durable` phase extends only the synthetic progress
schema. New tasks use a plan-aware protocol with one pending or completed plan per range,
in the **same row** as owner, epoch and cursor. Legacy fixture tasks remain separate; raw
legacy writers must never be mixed into these planned tasks. This is not production
mutation/outbox integration or a new application journal.

A versioned plan stores its random id, task id and exact before/after ownership/position.
It contains cursor/identity metadata, never a second copy of source message content. JSON
is capped at 64 KiB, rejects unknown/trailing fields and is validated against the regenerated
source query/table UUID/protocol/receipt-table contract. Corrupt data, changed contracts,
wrong tasks, inconsistent slots and superseded ownership refuse recovery. Plan bodies and
opaque cursor bytes are never logged or passed through child environment variables.

Staging conditionally fills a vacant pending slot while matching owner/epoch/revision and
contract. Applying the plan is one global SERIAL/QUORUM LWT on that row: owner/cursor advance,
the exact pending id/body are checked, the pending slot is cleared and the plan moves into
the completion slot atomically. There is no independent write between cursor advancement
and recording its completion. A new plan cannot overwrite an unacknowledged completion.
After a global SERIAL read confirms the exact completed result, conditional retirement
clears the completion metadata. Slots are bounded and retained until resolution/acknowledgement;
there is no TTL that silently erases unfinished work. Logical removal does not promise
physical erasure from commit logs, tombstones or backups.

A fresh recovery process reads the whole row at global SERIAL. A valid pending plan is
applied with its original conditional preconditions; an exact completed plan is recognized
without applying twice. Every read/write failure stops without deleting uncertain state.
After verifying completion, the process retires it. A delayed original plan can neither
reapply nor restage after retirement because its id, owner/epoch and revision preconditions
are stale. Concurrent recovery can conservatively stop on a conflict; it does not reset
progress or infer rollback.

The orchestrator starts and SIGKILLs three owned controller processes at acknowledged
barriers: staged handoff before application, committed checkpoint before acknowledgement,
and staged checkpoint before application (with receipts already durable). Three distinct
replacement executables open fresh database sessions. They receive only task ids and
regenerate the query contract; no original plan, owner or cursor is supplied in memory,
arguments, environment or barrier files. Replacements must classify pending versus completed
correctly, retire metadata, reject stale plan replay and finish two scans with thirty-seven
receipts per task and zero new effects in pass two. Handoff recovery must reach epoch two
once; checkpoint recovery must keep epoch one.

This runs after all CDC retention assertions under its own two-minute deadline. Existing
log retention, production schema and migrations are unchanged. Covered crash points are
acknowledged staging/commit barriers; actual lost wire acknowledgements, quorum loss during
plan-stage/retire, concurrent recoverers, task discovery, automatic takeover, restartable
scheduling and fair repeated coverage remain open. External side effects, application
permissions, edits/deletes and retention still require their own delivery protocol.


[The durable controller-plan run](https://github.com/StrafeChat/deploy/actions/runs/50214388641)
passed at deploy `8c90f4bb58a50209d6a949695a7423e52f32724c`, alongside
[configuration/image CI](https://github.com/StrafeChat/deploy/actions/runs/50214385643).
Three owned controllers exited from SIGKILL; three fresh executables/session pairs recovered
using only task ids and Scylla state. Staged handoff and staged checkpoint plans applied
once; the committed checkpoint was recognized without reapplication. All three tasks
finished two passes with thirty-seven receipts each and zero second-pass effects. Stale
plans could neither reapply nor restage, plan slots were logically retired, and owner
epochs were two for the handoff task and one for each checkpoint task. Checkpoint crash
barriers required positive acknowledged receipts. All earlier fault phases, local race
tests and vet also passed.

[Recorded evidence](evidence/2026-12-18-durable-controller-plans.json) includes results and
limits. Next is durable task discovery and restartable scheduling, including stable tasks
with no pending plan and tasks awaiting recovery, rather than relying on the fixture's
known task list. Concurrent recovery and stage/retirement faults still need explicit tests.
Production remains unchanged; no application publisher or live schema has been altered.

## Database-discovered jobs and restartable finite scheduling

The synthetic range progress row also stores immutable campaign metadata: group UUID,
version, source-table UUID, inclusive token bounds and target pass count. A manually paged
QUORUM scan discovers task identifiers by group; SERIAL reads then load each authoritative
row and its pending/completed plan. Before any recovery or source effects, validation requires
unique tasks, one compatible contract and an exact, nonoverlapping full-ring cover. Discovery
is bounded to 128 rows/pages and 16 campaign tasks; source scheduling has 128 page turns.
Missing, incompatible or oversized campaigns stop without resetting cursors. These are
fixture limits, not a production job registry or scalable polling design.

Each startup recovers stored plans, then chooses unfinished work by persisted revision
(with task id as a stable tie-breaker). An explicit, planned ownership handoff claims a task
once per process; subsequently losing that owner stops the process. A completed finite
campaign causes no claims, progress writes or source effects. The rehearsal seeds four
random task ids: stable unfinished, pending checkpoint, completed-but-unacknowledged
checkpoint and already finished. One fresh scheduler receives only the group id, discovers
all four, recovers both plans and commits a page before its own child process is SIGKILLed.
Another executable/session discovers and finishes the campaign. A third invocation must be
a no-op, and the initially finished task must remain byte-for-byte unchanged in progress.
All thirty-seven source rows must have one immutable receipt.

Campaign configuration is frozen during this test. Discovery is not a snapshot; dynamic
membership/configuration changes, continuous campaign renewal, fair scheduling under
repeated crashes, concurrent schedulers and unattended owner-death detection remain open.
Replacement startup is operator-controlled after the old process is known dead. This does
not authorize automatic takeover on a timeout. Source content, production schema,
application delivery and live infrastructure remain unchanged.

[The scheduler run](https://github.com/StrafeChat/deploy/actions/runs/50217563390) passed at
`9bf17e0e8da2e392d8d70ac566bc9d93ecc1bf9c`. The first process discovered four random tasks,
resolved one pending and one completed plan, and committed one page before SIGKILL. Its
replacement received only the group id, discovered all four and committed twenty-three
remaining pages. The seeded finished task was untouched. A third fresh invocation discovered
all four finished tasks with zero pages or effects and no changed progress. Final immutable
receipts numbered thirty-seven. Earlier fault phases, configuration/image CI, local race
tests and vet passed. [Evidence](evidence/2026-12-18-restartable-job-discovery.json) records
these observations and limits. Concurrent recovery and stage/retirement faults remain the
next protocol checks; this does not certify unattended takeover or production delivery.

## Competing plan recovery and unavailable staging/retirement

The `REGIONAL_RANGE_FAULT=plan-faults` phase starts eight independent contender
executables/sessions in four pairs. A barrier holds each pair after both have read the same
canonical row. They race distinct handoff plans into the empty pending slot, commit the
same pending plan, retire the same completion, and execute the complete recovery path from
the same observed pending row. Each pair must have exactly one success and one ownership
conflict. Saved progress must advance once per handoff, and the winning plan must remain
identical through commit. Recovery from an observed row always uses that row's exact CAS
preconditions; a loser stops rather than adopting another plan or retrying new work.

The same fixture suppresses successful staging and retirement acknowledgements at the
adapter boundary. Staging returns a timeout, then canonical recovery must find and apply
the exact stored plan. Retirement returns a timeout, then a SERIAL read must show the exact
after-state with empty plan slots. Stale staging, commit and retirement are refused. The
caller does not infer success or rollback from the timeout, and this injection does not
model an actual interrupted TCP connection or a Paxos round in flight.

Two additional task rows isolate a staging attempt from a retirement attempt. Before the
outage one has empty slots and the other holds an acknowledged completion. The script
stops the Dallas and Germany disposable database nodes and verifies quorum unavailable.
Staging, retirement and SERIAL outcome reads must all return availability errors. After
both nodes return, authoritative reads must match every pre-outage progress and plan-slot
field before explicit continuation. The original exact staging operation is then retried
and recovered; the retained completion is recognized and retired. Both final rows must
match their exact expected after-state with no retained plan. The unchanged observation
is an assertion about this run, not a general guarantee that a timeout rolled back or that
a delayed request can never arrive.

This phase uses synthetic ownership transitions only, after the CDC retention tests, with
its own four-minute deadline. It does not certify arbitrary concurrent scheduler startup,
unattended owner-death detection, leases, dynamic campaign configuration, fairness under
repeated crashes, real wire/Paxos interruption, or application side effects. Production
schemas, encryption keys, publishers and infrastructure remain unchanged.

[The plan concurrency/availability run](https://github.com/StrafeChat/deploy/actions/runs/50219503973)
passed at `df9ba9e70a5b34d44483c66308babfc39c0d45a9`. Each of four independent-process
pairs had one successful operation and one ownership conflict, including complete recovery
from the same observed pending row. Progress advanced once. A suppressed stage reply left
the exact recoverable plan; a suppressed retirement reply left empty slots and exact
committed progress, with stale replay refused. During actual quorum loss, stage, retirement
and SERIAL resolution all refused. After restoration, all saved progress and slot fields
matched pre-outage observations before explicit continuation; both tasks then recovered
with exact expected progress and empty slots. Earlier fault phases, local race tests, vet
and configuration/image CI passed. [Recorded results and limits](evidence/2026-12-18-plan-concurrency-availability.json)
distinguish adapter reply suppression from actual quorum unavailability. Scheduler-level
takeover authority, arbitrary competing startup and repeated-failure scheduling remain
open, alongside application delivery. No production topology or schema was changed.

## One-use scheduler takeover authority

The grant scheduler uses the existing discovery, revision-based turns and durable plan
recovery engine, with a narrower claim policy. A bounded, strictly decoded grant occupies
the same progress row as the cursor. It binds a fresh UUID, task, source-query contract and
all fields of the observed owner/epoch/revision/pass/paging state. The fixture issues grants
only for stable unfinished tasks after it has quiesced their old workers. A missed heartbeat,
clock deadline or network timeout never creates authority. Grant issuance is not exposed as
a production API or automatic failure detector.

A single global SERIAL LWT consumes the exact grant and stores the exact pending handoff
plan atomically. The claimant's fresh process identity goes into that plan, which then uses
the existing commit/retire protocol. No grant is reusable if the process fails after
consumption; the pending plan remains recoverable. A different process may finish that
stored transition, but does not thereby become the new owner. It still needs its own fresh
grant before scanning as a replacement. Ordinary planned checkpoints cannot stage while a
grant is outstanding. Raw legacy fixture writers must not be mixed into granted jobs.

The `grants` rehearsal creates four full-ring range jobs and grants each once. Two scheduler
executables are held after observing the same first job, then race its grant. One must commit
one page; the other must refuse with zero pages. The winner is SIGKILLed and joined. Three
further scheduler executables each commit one page before SIGKILL. Persisted revision-based
selection must serve four distinct ranges before any reclaim, and every job must show one
consumed grant, one handoff and one saved page. A stale observed grant replay must fail.
A fifth fresh startup, without renewed grants, must refuse with every job byte-for-byte
unchanged. The controller then explicitly renews grants after all old workers are confirmed
dead. A fresh process must finish all four jobs at epoch three, and a completed restart must
be a no-op. Finished jobs refuse new grants. Earlier discovery and fault fixtures retain
their explicitly quiesced-controller claim policy; both policies share the same engine.

This is per-task authority, not a campaign-wide leader election. Arbitrarily timed starters
can claim different granted tasks or conservatively stop one another while recovering a
plan; uninterrupted scheduling/liveness for that case is not certified. The four crash points
are after acknowledged pages, not arbitrary points in every operation. Fairness under
unbounded repeated crashes, grant consumption/issuance wire faults, proof of remote process
quiescence, grant revocation and unattended region failure detection remain open. Replayed
source effects are only immutable idempotent fixture receipts; no lease or grant can by
itself fence an arbitrary external effect. Production schema, publishers and topology are
unchanged.

[The one-use grant run](https://github.com/StrafeChat/deploy/actions/runs/50221693689)
passed at `fe96d31d541156876b48423162ffb00bfb0af7b5`. Two starts observed the same job;
one committed a page and the other refused with zero pages. Four scheduler executables were
SIGKILLed and joined after one page each. All four ranges received a turn; their state was
verified at epoch two/revision two with consumed grants and no retained plan. A stale grant
replay and fresh ungranted scheduler could not change any row. After explicit grant renewal
following known process death, a fresh scheduler committed twenty-six remaining pages and
finished all four jobs at epoch three. An additional completed restart committed zero pages
or effects and changed no saved fields; finished jobs refused grants. This phase reused the
already-reconciled immutable receipt table and produced zero new receipts, as expected.
Earlier fault phases, local race tests/vet and configuration/image CI passed.
[Evidence and scope](evidence/2026-12-18-one-use-takeover-grants.json) retain the distinction
between explicit per-task authority and automatic regional failover. Issuance/consumption
faults and verifiable quiescence/failure detection remain next; production is unchanged.

## Grant issuance and consumption fault boundaries

The `grant-faults` phase SIGKILLs two owned processes at acknowledged conditional-write
barriers: one after grant issuance and one after grant consumption but before handoff
application. Three fresh replacement executables/sessions receive only a task id. They
validate current source/campaign metadata and recover entirely from canonical SERIAL reads;
no expected grant id, owner, paging cursor or plan crosses the barrier file, arguments or
environment. The issuer crash must leave an unconsumed grant usable once. The consumer
crash must leave exactly its pending plan, which recovery finishes without adopting that
dead claimant's identity. Trying to claim again without a fresh grant must fail with
unchanged state. Only a separate explicit renewal allows another handoff.

An adapter suppresses successful issuance and consumption acknowledgements for a third
task. An uncertain issuer cannot replace its stored grant, and an uncertain consumer cannot
reuse it. A third fresh recovery process must finish the exact stored plan and still require
fresh takeover authority. Already-cancelled contexts also exercise the actual issuance and
consumption functions; SERIAL rereads must observe unchanged authority in those attempts.
These observations never imply that a cancellation or timeout generally rolled back.

Grant-specific conditional writes also run during the existing real quorum-loss phase.
One task has no grant and another has an acknowledged unconsumed grant. Issuance and
consumption must refuse without quorum. On restoration, every owner/cursor/plan/grant field
must match the saved authoritative state before continuation. Explicit continuation must
consume each grant once and reach exactly epoch two/revision one with empty slots. This
adds no extra outage cycle, retention extension, production migration or live schema change.

Crash points are after acknowledged writes, and suppressed replies are at the adapter
boundary; actual wire interruption or mid-Paxos failure is not certified. Production
application effects and remote-host quiescence remain separate gates.

## Quiescence required before grant issuance

The takeover policy remains explicit and fail-closed. Grant issuance requires the previous
worker generation to be quiescent, not merely suspected dead. In the disposable harness,
accepted evidence is an owned child's confirmed exit joined with `Wait`, bound to the
specific task/owner generation; initial `unassigned` rows have never launched a worker.
A PID, host name, elapsed deadline, missed heartbeat, closed socket, failed health check or
inability to reach a machine alone is insufficient. Redis loss or a Cloudflare routing
change cannot create takeover authority.

For future remote deployment, the controller must first inhibit supervisor/host automatic
restart, then obtain a verified process stop or out-of-band host fence tied to the exact
worker generation. If the controller cannot establish that, it must not renew a grant.
A disconnected but possibly running host must remain fenced from restarting its old
workers before it is brought back. No remote proof mechanism or autonomous detector has
been implemented or certified by these local process tests.

Even confirmed process death does not cancel a database request already in flight. After
quiescence, canonical SERIAL reads must resolve any pending/completed plan and revalidate
source/campaign identity before a grant can be issued against the exact current revision.
Conditional issuance prevents a stale observation from authorizing changed work; an
outstanding grant blocks ordinary planned checkpoint staging. All writers of granted jobs
must obey this protocol. Arbitrary external effects still require their own idempotence or
authority check at the effect destination; stopping a process and incrementing an epoch do
not create exactly-once delivery.

This is a rollout prerequisite, not a production remote-stop feature. An eventual operator
action should record only actor, affected task/worker generation and stop/fence outcome
through the established operational audit path, without copying message content, device
keys or source payload. No new telemetry, audit table or hosted-only dependency is added
here. Automatic regional takeover remains disabled until remote quiescence and the
application-level delivery/failure tests are implemented and verified.

[The grant fault-boundary run](https://github.com/StrafeChat/deploy/actions/runs/50224277741)
passed at `37daf143214f6432515e305eedc07368e3430cfb`. Two owned child processes were
SIGKILLed after acknowledged issuance/consumption, then three fresh processes recovered
using only task ids. Unconsumed authority was usable once; consumed authority recovered its
exact pending plan without adopting the dead claimant. Suppressed successful replies could
neither replace nor reuse a grant. Already-cancelled issuance/consumption calls returned
cancellation and authoritative rereads matched saved state. Explicit post-recovery renewal
advanced each affected task once. During actual quorum loss, grant issuance and consumption
refused; all authority/progress fields matched after restoration, followed by exact claims.
Earlier fault phases, local race tests/vet and configuration/image CI passed.
[Recorded evidence](evidence/2026-12-18-grant-fault-boundaries.json) distinguishes these
observations from real wire/Paxos interruption and remote quiescence proof. The next gate is
a controlled worker stop/fencing interface with disconnected-but-live-worker tests, not
automatic authorization from failed health checks. Production is unchanged.

## Verified local worker stopping and a disconnected live worker

The `fence-controller` phase runs on the disposable Linux runner and controls one dedicated
worker container, separate from all database nodes. The worker checkpoints one page, then
polls its canonical ownership without further source effects. The controller removes its
Docker network and requires a reported database availability failure while Docker confirms
the process remains running with no attached networks. Disconnection cannot produce a
stop proof or permit a new grant. A wrong-generation stop request must refuse without
stopping the worker or changing canonical authority.

The `workerStopper` interface has a local Docker adapter restricted to fixture task 118.
Before any stop command it verifies the full immutable container id, unique rehearsal
label, task/owner/epoch labels and restart policy `no`. It stops that exact container, waits
for exit and rereads runtime state. Running/PID/status, exit code and start-generation
observations must agree; only then does it return an in-memory verified-stop value. Grant
issuance through the stop-controlled entry point requires that value to match the canonical
task, owner and epoch. A missing proof or proof for a different generation is refused.
The existing raw grant helper remains for explicitly quiesced historical fixtures and
initial never-started owners; this adapter is not a new production grant API.

After the verified stop, exact progress must be unchanged. Explicit grant issuance and
consumption move a replacement to epoch three, and it must complete two source passes.
The controller deliberately reconnects and restarts the old container with its stale owner
and epoch. That generation must fail the ownership read before any source page, exit, and
leave the completed progress byte-for-byte unchanged. This demonstrates local runtime
verification plus database fencing; network loss alone remains insufficient authority.

The worker runs as the runner's unprivileged uid/gid, without a Docker socket or exposed
ports. Only the host controller can operate Docker. The script tracks this uniquely labelled
container alongside its own existing resources and removes it on exit. The test grants no
access to production containers and changes no instance settings or migrations.

This assumes exclusive operator control of the disposable Docker daemon and stable trust
in its runtime metadata. There is no atomic transaction between runtime stop and database
grant issuance, and an external administrator could manually restart a container; the stale
restart test covers the supported planned-worker path, not arbitrary side effects. No
remote VPS provider, out-of-band power fence, supervisor migration, host-loss detector,
malicious runtime, nested process tree or wire/Paxos fault is certified. A real regional
rollout still needs provider-specific verified fencing/restart inhibition. Actual Strafe
message/event delivery and full-client failure tests remain separate integration gates.

[The verified local-stop run](https://github.com/StrafeChat/deploy/actions/runs/50226487128)
passed at `00a5d95a26ed96f7146a6052661fbaf95e37de31`. The worker reported database
unavailability after actual network removal while its process remained running. That state
and a missing proof could not authorize a grant; wrong-generation stopping did not mutate
the worker or canonical state. The adapter verified the exact runtime generation and restart
policy, stopped it, waited for exit and returned generation-bound authority. Saved progress
was unchanged. Explicit grant/claim then produced an epoch-three replacement, which committed
twenty-five remaining pages and completed two passes. Deliberate reconnection/restart of the
old container failed ownership before source-page I/O and changed no completed fields.
Earlier fault phases, local race tests/vet and configuration/image CI passed.
[Recorded evidence](evidence/2026-12-18-verified-local-worker-stop.json) retains the local
Docker and synthetic-effect limits. The next integration gate is actual Strafe message/event
recovery; remote provider fencing remains required before rollout. Production is unchanged.

## Actual application baseline across simulated regions

The [regional app run](https://github.com/StrafeChat/deploy/actions/runs/50229896197)
passed seventeen real REST/WebSocket assertions at deploy
`c4ea3be13977ccf1a050c69addf0afa9abc838ca`, using equinox
`5d6944960ccc05048f63ff0e5ba6dda90a3d87af`. Two API/gateway pairs shared one instance
identity and a fresh NTS application keyspace on three data replicas. Cross-region delivery,
old-socket closure after actual Pub/Sub interruption, current create/edit/delete history
on reconnect, and private-room revocation before READY/history/subscription all passed.
Either named region's API, gateway and database could stop while the other acknowledged,
read and delivered messages. Returning Dallas's quorum reads saw survivor-acknowledged data.

[Evidence](evidence/2026-12-18-regional-app-baseline.json) and
[harness contract](APP_RECOVERY.md) distinguish canonical history catch-up from durable
event replay. The mutation/publication gap at the top of this document remains open: there
was no deterministic writer death between the message write and its dependent effects.
Shared Redis remained healthy, and real client ratchets, side-effect repair and independent
host/WAN testing remain gates. Configuration/image CI and local syntax checks passed.
Production is unchanged.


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
