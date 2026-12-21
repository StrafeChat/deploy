# Same-instance regional app baseline

This is an isolated application integration test, not a production rollout. Run
`scripts/rehearse-regional-app.sh /path/to/equinox` on a disposable Linux amd64 host,
or dispatch `Regional app rehearsal`. The workflow pins the prepared backend candidate
`5d6944960ccc05048f63ff0e5ba6dda90a3d87af`; it does not silently follow a moving branch.

The harness creates three Scylla DCs with NTS RF one each, global QUORUM/SERIAL,
two API processes and two Stargate processes for one instance. They share one domain,
throwaway signing seed, keyspace and Redis. Coordinators are restricted to the process's
own DC. A separate third data replica preserves quorum when Dallas or Germany stops.
The shared Redis uses AOF, appendfsync always and noeviction; it is still a single dependency.

Only new labelled Docker resources and generated volumes are used, with no published
ports. The actual migration tool applies the backend schema once to a verified absent,
fresh keyspace on this disposable cluster. It never reads an instance `.env`, adopts an
existing schema or replays live migrations. The known signing seed and zero TOTP key are
fixture-only values. No real account, E2EE key material or production source data is used.
Created resources are removed on exit. Evidence includes the exact backend revision,
image identifiers, topology, migration log and assertion results; no session/token dump.

The Node test uses real REST APIs and gateway WebSockets to require:

- Both API regions advertise the same instance/signing identity and accept the same session
  and Space id, without federation mirrors.
- Message writes from either API reach the other gateway; PMs keep their E2EE default.
  A synthetic opaque ciphertext payload survives while supplied plaintext is discarded in
  an opted-in encrypted room. This is serialization coverage, not real ratchet encryption.
- Killing actual shared Redis Pub/Sub connections closes old gateway sockets. While clients
  are offline, creates, edits, deletion and a permission revocation are acknowledged.
  Fresh READY plus bounded canonical history must expose the current create/edit state,
  omit deleted messages and refuse newly private history/subscriptions.
- Germany can acknowledge/read/deliver a message with Dallas's API, gateway and database
  stopped. After return, Dallas's quorum read sees the survivor's acknowledged message.
  The reverse region-loss scenario must also continue through Dallas.

This baseline recovers current state through REST history after reconnect. It does not
implement durable publication intent, automatic missed-event replay, an atomic READY
snapshot/cursor boundary or recovery of push/federation/bridge side effects. History is
bounded to fewer than one hundred fixture messages; full paging/retention and client merge
behavior remain gates. One shared Redis stays healthy during region-loss checks; no claim
of independent regional ID authority, security state or job failover is made.

All nodes share a runner. Independent-host WAN latency, storage/power failures, object
replication, regional LiveKit routing, actual client encryption and production-sized load
are outside this test. A passing baseline is the starting point for application mutation/
publication recovery tests; it does not make the existing single-host production topology
regional or production-ready.

The [first full app run](https://github.com/StrafeChat/deploy/actions/runs/50229896197)
passed all seventeen assertions at deploy `c4ea3be13977ccf1a050c69addf0afa9abc838ca`
and equinox `5d6944960ccc05048f63ff0e5ba6dda90a3d87af`, alongside
[configuration/image CI](https://github.com/StrafeChat/deploy/actions/runs/50229897014).
The fresh schema was applied once. Both APIs advertised one signing identity and accepted
one session/Space id. Real gateway delivery crossed regions; transport interruption closed
old sockets; canonical history after reconnect exposed current creates/edits without deleted
messages. Fresh READY/history/subscription checks enforced access revoked during the gap.
Germany continued with Dallas's API/gateway/database stopped; returning Dallas read the
acknowledged survivor message, then Dallas continued with Germany stopped. PM defaults and
encrypted-room ciphertext-only serialization passed. See
[recorded evidence and limits](evidence/2026-12-18-regional-app-baseline.json).

Next is the originating API's mutation/publication gap: proving recovery after the writer
has died, including edits/deletes and current authorization, through the existing publisher
interfaces. The passing REST-history baseline does not close that gap. Shared Redis,
production IDs/jobs, object replication, voice, real clients and independent hosts remain
separate gates. Production is unchanged.


## Opt-in message write/publication recovery candidate

Equinox's `regional-foundation` candidate adds migration 066, a nullable UUID on the
existing message row. `REGIONAL_MESSAGE_RECOVERY=true` enables markers in the main
message repository's inserts, edits and soft deletions. Each marker is in the **same
CQL statement** as its mutation. It stores no message copy, recipient list or user data;
it survives a soft deletion while the existing content scrub still runs. One revision
replaces the preceding marker; clearing it creates an ordinary Scylla cell tombstone.
The flag defaults false. The first candidate left markers after successful publication;
the latest candidate clears the exact revision for ordinary local room creates, edits and
deletions after Redis accepts their normal event. Other writer paths remain conservative.

`cmd/reconcile-room -room ID -max-rows 1000` requires that flag and explicitly scans
one partition (hard ceiling 10000 rows, including deleted rows). It refuses a partition
larger than the bound without publishing or clearing. Pending markers produce one
`ROOM_STATE_INVALIDATE` through the existing scoped room publisher. This internal Redis
control is reserved against client relays and **never forwarded as a client EVENT**.
Only sockets subscribed to that room close; clients reconnect, reauthorize and fetch
canonical history. No old create, edit or deleted message text is replayed. All gateways
must understand this control before the writer flag is enabled; mixed versions are not
certified. The command uses ordinary global QUORUM/SERIAL and reads current room scope.

After Redis accepts publication, exact-UUID conditional clears preserve a concurrent
newer mutation. Publication failure keeps every marker; partial clear failure can be
retried. An empty pass publishes nothing. Redis acceptance is not a client acknowledgement.
There is deliberately no periodic API worker. The finite paged sweep described below
adds discovery without room ids; other writer paths and client acknowledgements still need
work before automatic production use.

The disposable workflow alone builds the API with `-tags regionalfault`. Normal builds
contain no fault-injection environment behavior. A mounted synthetic control file parks
the mutation after its database write and before service effects/publication. The harness
SIGKILLs that exact owned API, never retries the uncertain HTTP mutation, checks canonical
state through the surviving API, invokes the explicit recovery command there, then checks
socket closure, clean rerun and current history after reconnect. It tests creates, edits
and deletions, including a real publication failure. A separate real-Scylla repository test
exercises conditional clear during a concurrent edit, bounded-scan refusal, failed
publication and recovery of a scrubbed deleted row. It creates/drops only its own new test
keyspace and never replays application migrations.

This candidate repairs the fixture's **notification/reload gap**. It does not repair
room last-message indexes, read/mention counts, push, uploads, thread hooks, federation,
bridges, pins, reactions or every repository construction path. Reconnecting also drops
other subscriptions held on that socket; full clients must be exercised for merge, history
paging and reconnect behavior. This is a controlled staging mechanism, not automatic
regional failover or a production event delivery guarantee. Production remains unchanged.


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


## Finite paged sweeps without room IDs

`cmd/reconcile-messages -page-size 128 -max-pages 100 -passes 1 -min-age 30s`
requires the same staging flag. It scans only message keys and the existing nullable UUID,
with explicit native driver pages (1..256 rows), not automatic unbounded driver fetches.
It groups eligible markers by room **within each page**, loads current room scope, uses
the existing scoped invalidation publisher and clears exact revisions. A page error stops
the pass; a retry can duplicate an invalidation, but cannot clear a newer edit's marker.
Missing room scope or an unsupported marker revision fails the page instead of silently
certifying recovery. Budget exhaustion fails explicitly even if some earlier pages succeeded.

Each of 1..10 requested passes starts from the beginning. No permanent message-ID, timestamp
or page-state watermark can strand an edit or delayed write behind an earlier cursor.
A process restart likewise starts over; the current candidate stores no checkpoint file or
new table. Work is limited to 1..10000 pages per pass and a ten-minute sweep context. Large
or continuously changing datasets need capacity and completion work before deployment.
Full scans repeat the read cost of all message keys, even when very few are pending.

Normal ordinary local room create/edit/delete service calls now carry their exact mutation
revision to publication. Only successful Redis publication can clear that revision; an
older publication cannot clear a concurrent newer mutation. Publication or conditional-clear
failure leaves work for a later sweep; it does not turn an already committed mutation into
an HTTP error inviting a duplicate retry. No new schema beyond migration 066 is needed.
With only the message-recovery flag this marker is **gateway notification intent only**.
The additional preview flag below also gates completion on local room preview repair.
Neither mode certifies counters, push, federation, bridges or other dependent effects.
Targeted user delivery and other repository callers remain unadapted and may leave markers
even after a successful event. They are not certified for periodic online use yet.

The marker-age grace is a clock-based heuristic to reduce interruptions of in-flight
requests, not a lease, a death detector or an authorization proof. A slow live publisher
can still overlap a sweep; future-dated markers wait for clock/time correction. Overlapping
sweeps can duplicate socket invalidations. No daemon or scheduler is enabled in production.
The finite command discovers and processes leftovers automatically **once invoked**; it
is not independent-host failover, a client acknowledgement protocol or an online rollout.

The expanded rehearsal uses two-row pages and two complete passes. It verifies that ordinary
healthy creates/edits/deletes leave no marker and cause no recovery reconnect, that a page
budget limit cannot claim completion, and that create/edit/delete writer-death markers are
found without room IDs. A real-Scylla test edits an already processed row behind the cursor
and proves the next full pass still finds it. The same test verifies bounded native paging
and deferred young markers; another verifies exact normal completion cannot erase a newer
edit. Previous privacy, failed publication and regional outage checks remain required.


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


## Opt-in local room preview projection

`REGIONAL_ROOM_PREVIEW_RECOVERY=true` requires `REGIONAL_MESSAGE_RECOVERY=true` and
additive migration 067. Both flags default false. **All API/gateway processes and room
writers must upgrade and enable the preview flag together** before using this protocol;
legacy writers that omit its revision are not safe participants. Production remains off.
The new column is one nullable UUID on the existing room row; no message content, user
preferences or new recipient data are copied or stored.

For local space text rooms, the central room repository's last-message update/clear methods
now derive the newest surviving message from canonical history instead of blindly writing
the caller's message ID. They use native descending clustering order and read only IDs and
deleted timestamps. A bounded scan examines at most 4096 deleted candidates; an additional
row causes an explicit failure rather than falsely certifying an empty room. PMs, group
PMs, threads, voice rooms and mirrored spaces retain their existing paths.

A repair reads the room's revision **before** reading history, then conditionally writes
the derived pointer and a fresh UUID only while revision, room type and space identity
still match. A changed revision retries, up to eight attempts. Even an unchanged pointer
gets a new revision: checking only the pointer would allow a stale repair after another
writer changed it and back (the ABA problem). Identity conditions prevent an absent room
with a null revision from being recreated by the conditional write. No person read cursor
is rolled back or advanced to make a preview appear correct.

Ordinary opted-in message completion repairs this projection before clearing its exact
recovery marker. A repair error retains the marker even if Redis already accepted the
normal message event. Both recovery commands repair the projection before scoped socket
invalidation and marker clearing. A fresh READY can then use the existing room field to
render the preview/unread pointer. Staging delete payloads use the canonical surviving
pointer, rather than an older before-ID lookup. This remains an optimistic protocol across
message and room partitions, not a cross-partition transaction or an atomic client snapshot.
A concurrent message that has not yet projected must retain its own recovery intent; all
participating writers and processes must follow that rule before rollout.

The expanded fixture checks a demonstrably stale pointer immediately after a create/delete
writer crash, its corrected value after paged recovery, and the corrected pointer in a fresh
READY after create/edit/delete recovery. Live Scylla tests cover a newer concurrent
projection, unchanged-pointer ABA, empty history, scan refusal, unsupported PM/mirror paths,
and deletion of the room during repair. Another test verifies that failed preview repair
retains the message marker and successful repair permits exact completion.

This increment covers the local space-text last-message projection. It does **not** repair
PM participant indexes, own-read state, mention counters, push, thread counts, upload claims,
federation/bridge effects or markerless historical inconsistencies. Existing counters must
not be blindly replayed. Other writers' durable-intent coverage, production-sized contention,
full client merge behavior and capacity remain gates, as do the other regional launch items.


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


## Local PM and group-PM preview recovery

The preview candidate now also supports local PMs (including self-notes) and group PMs
that have no federation room mapping. It uses the same existing room UUID and conditional
identity/revision write, with a nullable space identity. It reads only message IDs and
deleted timestamps; encrypted content stays opaque. No migration beyond 067 is added.
Mapped private rooms retain their legacy path; a private room that becomes federated loses
its local projection stamp in sidebar reads, using bounded batched mapping lookups.

For a successfully projected private room, sidebar REST and READY use the shared room's
last-message pointer, including an explicit empty result, instead of the duplicated cached
`rooms_by_user.last_message_id`. The existing per-person row still supplies membership,
read cursor, mention baseline, mute and notification preferences. Its preview copy is not
rewritten by recovery. This removes a multi-partition preview fanout from the recovery path,
rather than risking half-written rows or recreating a row for a removed member. An unstamped
room or disabled recovery flag keeps the previous sidebar behavior. Recovered private rooms
are additionally checked against current participants before sidebar inclusion; a failed
participant read cannot admit a removed person through a stale per-person row.

Ordinary private-room last-message update/clear calls use the canonical room projection
under the opt-in flag. Completing an ordinary mutation or running either recovery command
repairs that projection before exact marker completion. The normal deletion event uses the
canonical surviving pointer. No read cursor is advanced or rolled back, no mute/notification
setting is overwritten, and no counter increment is replayed by this repair. User-created
PM and group-PM encryption defaults and their existing key-sharing rules remain intact.

Live tests cover private-room revision races, empty history, stale per-person preview data,
personal-state preservation, no row recreation for a stale removed-member fanout, mapped-room
exclusion and sidebar filtering. The expanded regional fixture kills the PM writer after
create/delete commits, repairs through Germany, checks both participants' READY/sidebar
pointers, preserves the recipient's read and notification settings, and confirms ciphertext
stays opaque. It also verifies empty PM previews and group-PM removal after a recovery pass.
These are server metadata tests, not actual client ratchet/decryption certification.

The finite sweeper remains explicitly invoked, with both flags off by default. Every backend
writer must participate before enabling it. Legacy raw cached preview copies may remain
stale on disk and are intentionally ignored only for a trusted local projection. Read/mention
counter recovery, other effect/writer coverage, markerless backfill, actual clients, capacity,
shared Redis, independent hosts, voice, objects and rollout remain gates. Production is
unchanged.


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


## Private read-cursor concurrency foundation

The next candidate adds migration **068**, an additive `read_membership_revision` UUID
on `rooms_by_user`. With `REGIONAL_ROOM_PREVIEW_RECOVERY=true`, each private-room creation
and participant join writes a new membership token in the existing insertion batch.
Private-room read writes, including sender auto-read, compare the saved cursor, joined
stamp and token before advancing. A concurrent newer cursor wins; a removed row cannot be
upserted; a leave/rejoin with the same millisecond timestamp still has a different token.
Existing rows with a null token can advance while retaining their original membership
stamp; a row lacking that stamp is refused. Conditional conflicts retry at most eight
times, then fail rather than falling back to an unconditional write. No message content
is copied or read by this primitive.

A losing/stale conditional write is a no-op: the ACK service does not reset its mention
baseline, publish a backwards ACK or enqueue a read push for that attempt. An acknowledgement
against an empty private room cannot plant a future cursor. An old ACK no longer clears
stranded mentions when the loaded room still has newer unread messages.

This is a **persisted private-cursor prerequisite**, not complete read/mention recovery.
Cursor persistence, mention baseline snapshots, Redis publication and read push jobs remain
separate effects. A process can still die between them, concurrent message/counter writes
can race a baseline snapshot, and two successful writers can publish events out of order.
The separate baseline upsert can also race a membership removal; this primitive alone
does not make the whole ACK transaction safe to replay or certify all personal-row writes.
No mention counter is replayed, and no new recovery worker is enabled. Space-room cursors
retain their previous write path. Mapped/federated private-room behavior, timestamp-bound
membership outside this opt-in writer set, legacy writers, and actual client merging are
not certified. All private-room writers must upgrade together, apply migration 068 once,
and share the opt-in flag before testing this candidate on an instance. Flags remain off
by default; production is unchanged.


## Private read-cursor foundation verified

The [read-cursor rehearsal](https://github.com/StrafeChat/deploy/actions/runs/50311710327)
passed **76 regional assertions**, using deploy `1f68f3d2581c4cf171ae867c246e3939d4ab191b`
and equinox `3cc5fcc9208172f6de19ca84e33fa2ab13559257`. Both APIs retained the highest
of concurrent PM acknowledgements; a later stale acknowledgement could not move the
persisted cursor backwards. Empty private rooms rejected future cursor advancement,
departed group members could not acknowledge, fresh READY retained the cursor, and Germany
retained it without Dallas. Earlier process-kill recovery and either-region outage checks
also passed.

Eleven live repository test groups passed. Seven new cursor subcases cover a competing
newer ACK, removal, rejoin, same-timestamp rejoin, null initial cursor, duplicate ACK and
missing membership stamp, with personal settings/baselines preserved by the conditional
cursor primitive. The fresh fixture applied 66 migrations once, including additive 068.
[Backend CI](https://github.com/StrafeChat/equinox/actions/runs/50311638639),
[115 federation privacy checks](https://github.com/StrafeChat/equinox/actions/runs/50311638650)
and [deploy CI](https://github.com/StrafeChat/deploy/actions/runs/50311711493) passed.
See [recorded evidence](evidence/2026-12-18-private-read-cursor.json).

This establishes the private cursor write boundary. Durable recovery of read publication
and safe mention accounting remain next; the separate effects and client ordering limits
above are still launch blockers. Both flags remain off by default. Production is unchanged.


## Pending private read-publication recovery

Migration **069** adds `rooms_by_user.read_gateway_dirty uuid`. Under the existing
`REGIONAL_ROOM_PREVIEW_RECOVERY` flag, the conditional private-room cursor write captures
this UUID in the **same CQL statement** as cursor advancement. A private-room creation/join
clears the marker in its insertion alongside the fresh membership UUID. Ordinary explicit
ACKs and sender auto-read capture their own revision before the mutation, then clear only
that revision after the normal scoped `MESSAGE_ACK` publisher returns success. A failure
keeps the marker without turning an already committed ACK into a request failure. Direct
repository writers without a receipt conservatively leave their marker for recovery.

The explicit finite `reconcile-reads` command scans bounded native pages of personal-row
keys and marker UUIDs, never message content, read values or mention counters. Every full
pass restarts at the beginning, so updates behind a previous cursor are not permanently
skipped. Publication failure returns no next-page cursor and retains pending work; exact
UUID completion cannot clear a newer ACK or recreate a removed personal row. Page budgets
fail with partial-progress status rather than falsely claiming completion. Grace is only
a minimum marker age, not a slow-writer ownership guarantee.

Recovery sends the existing internal `ROOM_STATE_INVALIDATE` control through the affected
account's own Redis channel. The gateway accepts only a server-originated, scoped control
on its matching user route (or the existing matching room route), without subscription
grants. It closes that account's sessions to force fresh READY and canonical state, never
forwards the control as client content and never closes other participants merely because
they share the room. The control carries no saved cursor or message content and grants no
room access, including if a participant left before recovery. Only the exact pending
marker is cleared after Redis accepts publication. This does not prove client receipt.

Both regional recovery flags remain off by default. All API/gateway writers must upgrade
together and migrations 067–069 must be applied once before opting in. The new finite
command has no scheduler. A normal production build contains no read-crash barrier; the
isolated regionalfault build can stop an ACK after cursor commit for the disposable test.
No production configuration, migration or data is changed by this rehearsal.

This recovers **gateway read-state reloads**, not the entire ACK transaction. Mention
baseline updates and read push jobs remain separate effects and are not replayed. A
successful normal publication may still race another successful writer's publication;
actual client event merging is not certified. Space-room cursor writes, other effects,
mapped/federated private behavior, old writers, contention/capacity, independent-host WAN
and clock failures, shared Redis, objects, voice, fencing and rollout remain gates.


## Pending private read-publication recovery verified

The [read-publication rehearsal](https://github.com/StrafeChat/deploy/actions/runs/50315823155)
passed **87 regional assertions** using deploy `01d513a3bfa0365b6edbeb7ca03abaebee59f021`
and equinox `4cc9e2b1d199f6331b78b36d6c3b2389657ecd98`. The API was SIGKILLed after
persisting Bob's PM read cursor and its pending marker, before normal ACK publication or
HTTP acknowledgement. Germany discovered the marker without account or room IDs. An
initial failed Redis publication retained it; successful recovery closed Bob's sessions on
both gateways while Alice remained connected. Fresh READY used the already saved cursor,
preserving mute and notification settings. Repeated recovery and a stale ACK caused no
reconnect churn. Healthy ACKs left no pending markers; page-budget exhaustion refused to
claim a complete sweep. Earlier message crash recovery and either-region outage checks
remained green.

Thirteen live repository test groups passed. The new read-recovery tests cover capture in
the cursor write, publication failure, a concurrent newer ACK, exact normal completion,
removed-row protection, healthy no-op recovery, marker grace, unsupported revisions, and
updates behind a previous paging cursor. Gateway tests verify own-account routing and
reject forged/misrouted controls, with no internal event delivered as client content. The
fresh fixture applied 67 migrations once, including 069. [Backend CI](https://github.com/StrafeChat/equinox/actions/runs/50315753443),
[115 federation privacy checks](https://github.com/StrafeChat/equinox/actions/runs/50315753278)
and [deployment CI](https://github.com/StrafeChat/deploy/actions/runs/50315824105) passed.
See [recorded evidence](evidence/2026-12-18-private-read-publication-recovery.json).

Gateway read-state reload recovery is now verified within this opt-in writer set. Mention
accounting and read-push/phone notification cleanup remain separate unfinished effects;
successful event ordering and actual client merging remain uncertified. The other regional
launch gates above still apply. Both flags remain off by default, the recovery command is
explicitly invoked, and production is unchanged.


## Read-push queue loss-window fix

The next backend candidate makes `push.EnqueueRead` atomic at the existing Redis queue.
Previously it deleted `push:sent:<user>:<room>` before appending to `push:jobs`. An API death
or failed stream append between those operations lost the only hint that cleanup was
needed. A single Lua script now checks the showing marker, appends first, then consumes
it. Append failure retains the marker; a lost response after the script commits can be
retried without duplicating a job, unless another delivery has established a new marker.
This uses the existing queue and payload, not a new notification system or message copy.

Four real-Redis tests cover failed append/retry, reply loss after actual enqueue, 32
concurrent producers, and invalid-cursor rejection without consuming a marker. The full
push suite runs against a fresh owned Redis database with AOF/appendfsync always and
noeviction. The exact large read ID survives queue serialization. No migration is added.

This deliberately stops at queue acceptance. The current regional read marker and
`reconcile-reads` continue to cover gateway publication only; delayed phone cleanup is
not added to that recovery pass. Code inspection of the current native clients found
that Android filters notifications by read message ID but iOS removes a whole room group.
That iOS behavior and notification-arrival ordering must be fixed and device-tested before
replaying old cleanup jobs. The boolean showing marker also does not encode the newest
unread message. No actual phone-delivery certification, automatic retry scheduler, producer
crash-before-enqueue recovery, or mention accounting is claimed. Production is unchanged.


## Read-push atomic enqueue verified

Equinox `f7854d88c39017c0a3e3c66b109421d0848402fb` passed local build, vet, the full
Go suite and the relevant race checks. All **49 push test groups** passed with the race
detector against a fresh owned Redis 7 container using AOF/appendfsync always/noeviction.
The four new fault cases verify a failed stream append retains the marker, a lost response
after actual enqueue does not duplicate on retry, 32 simultaneous producers consume one
marker once, and invalid cursors leave pending cleanup intact. Large message IDs retain
full precision. [Backend CI](https://github.com/StrafeChat/equinox/actions/runs/50329867530)
and [115 federation privacy checks](https://github.com/StrafeChat/equinox/actions/runs/50329867549)
passed. See [evidence](evidence/2026-12-18-read-push-atomic-enqueue.json).

The prior 87-assertion regional app run remains the last full regional rehearsal, at its
recorded source revision; this queue-only change was tested through live Redis and backend
CI rather than claiming a new regional app run. No migrations, production settings, flags,
mobile files or automatic retry behavior changed. The next phone-cleanup gate is iOS
read-up-to filtering and device verification, before adding delayed cleanup to regional
recovery. Mention accounting and other launch gates remain open.


## iOS bounded read-cleanup candidate

Mobile `83c5476d3ffca8545dd8d53c5727ce4b65ae4fc1` carries the read-up-to message ID in the
existing removal action. Both the app's silent-push subscriber and the Notification Service
Extension pass that bound to one shared removal selector. It selects only delivered
notifications in the target account/room whose rendered message ID is at or before the
cursor. Decimal IDs are compared as strings, preserving adjacent large snowflakes. Missing,
malformed or non-message metadata is retained rather than guessed to be read. A read payload
without a valid cursor cannot request removal. Call-end and explicit user room/account
clearing keep their existing unbounded behavior.

The native adapter removes only selected request identifiers. The same selector computes
remaining room conversations, so a newer retained message keeps its room in the badge.
The extension already stores the necessary message ID in rendered notification routing;
no new stored content, crypto changes, dependencies, schemas, translations or releases are
introduced. Six new Swift test cases cover delayed and repeated cleanup, exact large IDs,
account isolation, unknown metadata, malformed cursors, badge retention and call-end/manual
clearing. Existing decryption/renderer tests now expect the read bound to survive processing.

This candidate addresses notifications present when iOS takes its delivered-notification
snapshot. It does not certify physical-device APNs behavior, simultaneous OS replacement
between snapshot and removal, read-before-message arrival, or delivery while the app is
suspended. Backend delayed phone cleanup remains disabled; the regional gateway recovery
marker still does not certify phone cleanup. The previous regional/backend evidence retains
its recorded source revisions. Production and released clients are unchanged.


## iOS bounded read-cleanup verified

[Mobile CI](https://github.com/StrafeChat/mobile/actions/runs/50389340105) passed all
three jobs (`checks`, `ios`, `android`) on branch `regional-ios-read-cleanup` at commit
`83c5476d3ffca8545dd8d53c5727ce4b65ae4fc1`. On macOS, all **41 shared Swift tests** in
`StrafePushSharedPackageTests` passed (0 failures), including all 6 new
`PushReadCleanupTests` cases and the updated `PushProcessorTests` and `PushRendererTests`.
The unsigned iOS simulator build of `Strafe.app` compiled both removal paths and verified
`StrafeNotificationService.appex` is embedded and executable. JavaScript checks (132 suites,
1,505 tests, typecheck, lint, i18n, overrides, drift, Android export, npm audit, web
typecheck) and the Android debug APK compatibility build also passed. See
[evidence](evidence/2026-12-18-ios-bounded-read-cleanup.json).

Native unit/compile verification is complete, but physical-device APNs delivery,
read-before-message arrival ordering, suspended-app behavior, and rollout of updated iOS
clients remain open gates before enabling delayed phone cleanup in regional recovery.
Mention accounting and the other regional launch gates remain open. Production and
released clients are unchanged.


## Atomic, membership-bound private mention baselines verified

Equinox `a18cb0e17bdfb3cf2b9c6e5e913394dc41c8ba4f` closes the private-room mention-baseline
crash and concurrency gaps under the existing `REGIONAL_ROOM_PREVIEW_RECOVERY` flag without
a new migration:

- **Caught-up ACKs commit atomically:** When `UpdateReadState` advances a local private room
  to or past `rooms.last_message_id`, it snapshots `room_mention_counts` before the LWT and
  writes `last_read_message_id`, monotonic `mention_count_baseline`, and `read_gateway_dirty`
  in the same conditional CQL statement. An API `SIGKILL` after cursor persistence no longer
  leaves a caught-up room with a stranded unread mention badge after `reconcile-reads`.
- **Partial ACKs preserve newer mentions:** When `lastReadMessageID < rooms.last_message_id`,
  `UpdateReadState` advances `last_read_message_id` and `read_gateway_dirty` without touching
  `mention_count_baseline`, so acknowledging an older message does not swallow unread mentions
  in newer messages.
- **Monotonic, membership-bound baseline updates:** `SetMentionCountBaseline` on flagged local
  private rooms uses `advancePrivateMentionBaseline`, binding to `joined_at` and
  `read_membership_revision`, refusing backwards overwrites (`ErrMentionBaselineUnchanged`),
  capturing `read_gateway_dirty` (so `clearStrandedMentions` also recovers interrupted clears),
  and never resurrecting a removed `rooms_by_user` row or mutating a later rejoin.
- **Clean group-PM rejoin seeding:** `AddParticipant` on flagged local private rooms seeds
  `mention_count_baseline` from `room_mention_counts`, preventing pre-leave mentions from
  resurfacing on rejoin.
- **Read-boundary delete rollback guard:** `rollbackDeletedMentionsSync` skips users whose
  `LastReadMessageID >= msg.ID`, preventing deletion of an already-read message from consuming
  a newer unread mention.

The [expanded regional rehearsal](https://github.com/StrafeChat/deploy/actions/runs/50634974274)
passed **92 regional assertions** using deploy `00021ab699de3b64dc6985bb8b182fbf83c87832`
and equinox `a18cb0e17bdfb3cf2b9c6e5e913394dc41c8ba4f`. All **16 live repository test groups**
(including 11 new mention-baseline concurrency, partial-ACK, removed-row, rejoin/same-timestamp-rejoin,
and baseline-seeding cases), [Backend CI](https://github.com/StrafeChat/equinox/actions/runs/50634892758),
[115 federation privacy checks](https://github.com/StrafeChat/equinox/actions/runs/50634892716),
and [deployment CI](https://github.com/StrafeChat/deploy/actions/runs/50634974481) passed.
See [recorded evidence](evidence/2026-12-20-private-mention-baselines.json).

`room_mention_counts` increments on message create and decrements on unread delete remain
separate non-idempotent Scylla counter writes; they are not coupled to message commit/delete
LWTs, and racing create-vs-ACK or delete-vs-ACK counter mutations remain open limits.
Space-room read cursors/baselines, delayed phone cleanup device verification, client event
merging, and the remaining regional launch gates remain open. Both flags remain off by
default and production is unchanged.


## Space-room read cursor, mention-baseline and publication recovery verified

Equinox `35d6512c1987d6083346e527d30d34e5ea2d67b7` extends the same `REGIONAL_ROOM_PREVIEW_RECOVERY`
guarantees to space rooms (`TypeSpaceText`, `TypeSpaceVoice`, `TypeThread`) with no new migration:

- **First-write and CAS monotonic cursors:** `advanceSpaceReadCursor` inserts `rooms_by_user`
  with `IF NOT EXISTS` on first write (retrying cleanly into CAS if two regions race) and
  updates subsequent writes with conditional LWTs while preserving `muted`/`notify_mode`.
- **Atomic caught-up mention baselines & partial-ACK protection:** Caught-up space ACKs
  (`lastReadMessageID >= rooms.last_message_id`) commit `last_read_message_id`, monotonic
  `mention_count_baseline`, and `read_gateway_dirty` in one LWT; partial space ACKs advance
  the cursor without clearing unread mentions in newer messages. Empty space rooms ignore
  future cursor advancement.
- **Guarded standalone baselines, `AckAll`, and clean non-ACK callers:** `SetMentionCountBaseline`
  uses `advanceSpaceMentionBaseline` (monotonic, captures `read_gateway_dirty`, zero target is
  a no-op without creating a row). `AckAll` captures and completes per-room `ReadMutationReceipt`s
  and skips unchanged rooms; `markPreJoinHistoryRead` and `StoreFederated` complete their
  markers immediately because they publish no `MESSAGE_ACK`.

The [expanded regional rehearsal](https://github.com/StrafeChat/deploy/actions/runs/50637571280)
passed **103 regional assertions** and **18 live repository test groups** (including 7 new
space-read and space-baseline cases) using deploy `8885b4177d79974aee1c9d8e42af7661bc18f8a9`
and equinox `35d6512c1987d6083346e527d30d34e5ea2d67b7`. [Backend CI](https://github.com/StrafeChat/equinox/actions/runs/50637491780),
[Federation E2E](https://github.com/StrafeChat/equinox/actions/runs/50637491830), and
[deployment CI](https://github.com/StrafeChat/deploy/actions/runs/50637571571) passed.
See [recorded evidence](evidence/2026-12-20-space-read-recovery.json).

Counter-level mention increments/decrements on create/delete, delayed phone cleanup device
verification, client event merging, and the remaining regional launch gates remain open.
Both flags remain off by default and production is unchanged.


## Client out-of-order event merging verified

Web `75a52e0a366ff0b881c1125bfb4acc88f86b90d1` hardens the shared SolidJS client stores
(`src/stores/readState.ts`, `rooms.ts`, `spaces.ts`, `messages.ts`) against out-of-order
multi-region event delivery and reconnect races:

- **Monotonic `last_message_id` on create and stale-delete guard:** `updateRoomLastMessage`
  and `updateSpaceRoomLastMessage` only advance `last_message_id` monotonically; stale
  `MESSAGE_DELETE` events with an older target cannot rewind a newer `last_message_id`.
- **Partial and stale `MESSAGE_ACK` handling:** `ackRoomFromEvent` advances `lastReadMessageId`
  monotonically and preserves `mentionCount` when the ACK is older than the room's latest
  known message; caught-up ACKs clear `mentionCount`. `applyIncomingMentionSignal` ignores
  mentions on already-read or deleted messages.
- **Stale edit and delete-resurrection guards:** `updateMessageFromEvent` ignores stale
  `MESSAGE_UPDATE` payloads with older `updated_at` timestamps; `removeMessageFromEvent`
  records bounded per-room tombstones so late or in-flight async creates/edits cannot
  resurrect deleted messages.

`npm run check:event-merge` exercises all six scenarios plus authoritative `READY`
reconciliation in headless Chromium and is wired into [Web CI](https://github.com/StrafeChat/web.strafe.chat/actions/runs/50640235440),
which passed. See [recorded evidence](evidence/2026-12-20-client-event-merge.json).
Mobile and desktop submodule pin updates, live multi-region E2EE session re-sync, and the
remaining backend/infrastructure regional gates remain open. Production is unchanged.


## Durable Scylla SERIAL Snowflake ID authority verified

Equinox `77cac9a84781831167d269d771928a2007d74479` implements Row 1 of the regional
Redis-replacement requirements: an opt-in, Scylla-backed durable Snowflake ID authority
(`REGIONAL_SCYLLA_ID_AUTHORITY=true`, defaulting `false`) with additive migration
`070_snowflake_authority.cql` (`snowflake_nodes` table):

- **Global SERIAL claims & monotonic fencing:** Each `node_id` (0–1023) is leased via
  `IF NOT EXISTS` on first claim and `IF owner_token = ? AND generation = ? AND lease_expires_at = ?`
  on takeover, incrementing `generation` monotonically on every takeover. A paused (`SIGSTOP`)
  or partitioned holder fails closed with `ErrSnowflakeOwnershipLost` and cannot release or
  interfere with the new owner. Transient startup quorum errors retry until the claim
  deadline and fail closed if quorum is unavailable.
- **Durable high-water windows & fresh cross-node timestamps:** Reservations advance
  `(last_ms, last_seq)` via global SERIAL LWT before dispensing (up to 64 slots within a
  millisecond), refreshing immediately whenever wall-clock time moves to a new millisecond
  so cross-region snowflakes stay chronologically ordered. Backwards clock skew, clean
  release + immediate re-claim, 4,096/ms sequence rollover, and uncertain/timed-out commits
  never produce duplicate IDs.
- **Zero Redis ID dependency:** Both Dallas (node 101) and Germany (node 102) ran the full
  3-DC rehearsal on `REGIONAL_SCYLLA_ID_AUTHORITY=true` with zero `cluster:snowflake*` keys
  in Redis, surviving repeated API `SIGKILL` restarts, Dallas loss/rejoin, and Germany loss.

The [expanded 3-DC rehearsal](https://github.com/StrafeChat/deploy/actions/runs/50645767968)
passed **105 regional assertions**, applied **68 migrations** cleanly (including `070`),
and passed all **4 live Scylla cluster tests** (`TestLiveScyllaSnowflakeExclusiveClaimAndRange`,
`TestLiveScyllaSnowflakeTakeoverPauseAndClockSkew`, `TestLiveScyllaSnowflakeCleanReleaseAndSeqRollover`,
`TestLiveScyllaSnowflakeUncertainReplySkipsWithoutDuplicate`) alongside all 18 prior live
repository test groups. [Backend CI](https://github.com/StrafeChat/equinox/actions/runs/50645740280),
[Federation E2E](https://github.com/StrafeChat/equinox/actions/runs/50645740342), and
[deployment CI](https://github.com/StrafeChat/deploy/actions/runs/50645768173) passed.
See [recorded evidence](evidence/2026-12-20-scylla-snowflake-authority.json).

The existing Redis allocator remains the default and is not retired yet (mixed Redis and
Scylla ID authorities must not share the same node range). Remaining Redis authorities
(pub/sub, periodic job leases, rate limits, voice routing) and infrastructure gates remain
open. Production is unchanged.


## Durable Scylla SERIAL leases, job claims & federation nonces verified

Equinox `f9c426a76c7f2b3e9adf9b04264e4ade229927ab` implements Row 5 of the regional
Redis-replacement requirements: opt-in Scylla SERIAL CAS ownership for periodic job claims
(`cluster.Claim`), exclusive leases (`cluster.NewLease`, used by federation outbox workers),
and cross-region federation replay-nonce deduplication (`REGIONAL_SCYLLA_LEASES=true`,
defaulting `false`) with additive migration `071_cluster_leases_and_nonces.cql`
(`cluster_leases` and `federation_nonces` tables):

- **Periodic job claims (`cluster.Claim`):** Global SERIAL CAS on `cluster_leases`
  (`job:<name>`) with 9/10 round TTL; fails closed (`false`) on Scylla unavailability so
  outages never trigger duplicate sweeps across replicas.
- **Fenced exclusive leases (`cluster.Lease`):** Global SERIAL CAS with strictly monotonic
  `generation` fencing. `Renew` enforces continuous ownership—failing closed after any TTL
  lapse even before another process takes over—and `Release` clears ownership only while
  `(owner_token, generation)` still matches.
- **Cross-region federation replay nonces (`ClaimFederationNonce`):** Global SERIAL
  `INSERT ... IF NOT EXISTS USING TTL` on `federation_nonces`, rejecting replays across all
  regions (`401`) and failing closed (`503`) if Scylla is unavailable.

The [expanded 3-DC rehearsal](https://github.com/StrafeChat/deploy/actions/runs/50648399296)
passed **106 regional assertions**, applied **69 migrations** cleanly (including `071`),
verified zero Redis `cluster:job:*`, `cluster:lease:*`, `cluster:snowflake*`, and
`fed:nonce:*` keys, and passed all **25 live Scylla test groups** (including
`TestLiveScyllaLeaseExclusivityTakeoverAndFencing`, `TestLiveScyllaJobClaimPerRoundAndExpiry`,
and `TestLiveScyllaFederationNonceReplayProtection`). [Backend CI](https://github.com/StrafeChat/equinox/actions/runs/50648351663),
[Federation E2E](https://github.com/StrafeChat/equinox/actions/runs/50648351688), and
[deployment CI](https://github.com/StrafeChat/deploy/actions/runs/50648399186) passed.
See [recorded evidence](evidence/2026-12-20-scylla-leases-and-nonces.json).

Mixed Redis and Scylla lease/nonce authorities must not run simultaneously across replicas
of the same instance. Remaining Redis authorities (pub/sub, auth/security transient state,
rate limits, voice routing) and infrastructure gates remain open. Production is unchanged.


## Durable Scylla SERIAL auth ephemeral state verified

Equinox `53901a64095a6863c5bf2b103d49b3fc3182da7a` moves single-use auth and security
ephemeral state off single-Redis onto durable Scylla SERIAL CAS (`REGIONAL_SCYLLA_AUTH_STATE=true`,
defaulting `false`) with additive migration `072_auth_ephemeral_state.cql`
(`auth_ephemeral_state` table with explicit `expires_at` timestamps and Scylla TTLs):

- **SSO OIDC state, tickets & step-up tokens (`sso.NewScyllaStore`):** `Put`/`Get`/`Take`/`Del`
  on `auth_ephemeral_state` (`sso` namespace); `Take` uses global SERIAL
  `DELETE ... IF value = ? AND expires_at = ?` so concurrent completions across regions
  yield at most one winner and are ABA-safe.
- **Altcha CAPTCHA replay guard (`captcha.NewScyllaReplayGuard`):** Global SERIAL
  `ClaimOnce` (`INSERT ... IF NOT EXISTS USING TTL` with expired-row CAS takeover) blocks
  replays across regions.
- **2FA / WebAuthn / Email auth tokens (`auth` service):** Pending MFA logins, MFA
  attempt counters (global SERIAL CAS `Incr` with strict attempt cap), TOTP replay guards
  (global SERIAL `ClaimOnce`), WebAuthn login/registration ceremonies, email verification
  and single-use password-reset tokens, email send cooldowns, and `email:changed` revival
  markers all run on `ScyllaAuthState` with zero Redis dependency.

The [expanded 3-DC rehearsal](https://github.com/StrafeChat/deploy/actions/runs/50651351057)
passed **112 regional assertions**, applied **70 migrations** cleanly (including `072`),
verified cross-region TOTP enrollment on Dallas, Dallas-issued pending MFA login completed
on Germany, cross-region TOTP code replay rejection on Dallas, and zero Redis `mfa:*`,
`webauthn:*`, `sso:*`, `captcha:spent:*`, and `email:*` keys.
[Backend CI](https://github.com/StrafeChat/equinox/actions/runs/50651224299) (including
live Scylla `TestLiveScyllaAuthState*` concurrency/expiry/replay tests),
[Federation E2E](https://github.com/StrafeChat/equinox/actions/runs/50651224300), and
[deployment CI](https://github.com/StrafeChat/deploy/actions/runs/50651351735) passed.
See [recorded evidence](evidence/2026-12-20-scylla-auth-state.json).

Mixed Redis and Scylla auth-state authorities must not run simultaneously across replicas
of the same instance. Remaining Redis authorities (gateway pub/sub, presence/rate limits/connection
caps, voice routing) and infrastructure gates remain open. Production is unchanged.


## Durable Scylla SERIAL security rate limits & gateway connection caps verified

Equinox `9a58002211c8133124f40cd90181b3dc233ff344` separates cosmetic presence/activity
(which remains regional in Redis with bounded staleness) from globally enforced security
rate limits and cross-region per-account gateway connection caps (`REGIONAL_SCYLLA_LIMITS=true`,
defaulting `false`), with additive migration `073_gateway_connections.cql`
(`gateway_user_connections` table with partition-level `version bigint static` SERIAL fencing):

- **Global security rate limits (`securityLimiter` / `ScyllaRateLimiter`):** Enforces
  atomic Scylla SERIAL fixed-window budgets across all regions on auth, 2FA/MFA, email
  requests, SSO, OAuth token, invite check, and report endpoints (reusing
  `auth_ephemeral_state` from migration `072`), returning `429` with `Retry-After` once
  spent and failing closed (`503`) if Scylla is unavailable.
- **Cross-region gateway connection caps (`ScyllaConnCap`):** Enforces
  `STARGATE_MAX_CONNS_PER_USER` (default `25`) across all regional gateways using
  partition-level static-version SERIAL CAS so simultaneous opens on Dallas and Germany
  cannot exceed the cap. Live sockets renew `lease_expires_at` on the 10s heartbeat loop
  (`IF conn_count > 0`) without clobbering concurrent `Acquire`/`Release` counts, crashed
  gateways' slots auto-expire after `nodeTTL` (30s), and Scylla errors fail closed.

The [expanded 3-DC rehearsal](https://github.com/StrafeChat/deploy/actions/runs/50852960850)
passed **117 regional assertions**, applied **71 migrations** cleanly (including `073`),
and passed all **13 live Scylla cluster tests** (including
`TestLiveScyllaRateLimiterConcurrentAndWindowReset`,
`TestLiveScyllaConnCapCrossNodeConcurrentAndExpiry`, and all 4 `TestLiveScyllaAuthState*`
tests) against the 3-DC Scylla fixture. Splitting 10 invite-check requests across Dallas
and Germany hit `429` on both regions on the 11th/12th requests; opening 2 Dallas + 2
Germany sockets under `STARGATE_MAX_CONNS_PER_USER=4` refused the 5th socket, closing a
Dallas socket freed a slot for Germany, and zero Redis `presence:node:*:conns` keys were
created. [Backend CI](https://github.com/StrafeChat/equinox/actions/runs/50852820163),
[Federation E2E](https://github.com/StrafeChat/equinox/actions/runs/50852820152), and
[deployment CI](https://github.com/StrafeChat/deploy/actions/runs/50852964053) passed.
See [recorded evidence](evidence/2026-12-21-scylla-limits-and-conncap.json).

Mixed Redis and Scylla limit/connection-cap authorities must not run simultaneously across
replicas of the same instance. Remaining regional gates (gateway pub/sub durable transport,
regional LiveKit voice routing, Nebula object replication, independent-host WAN latency,
and rollout) remain open. Production is unchanged.


## Durable Scylla SERIAL regional voice routing verified

Equinox `38cb98123db14aa47384e0a54de5990719591b7b` implements Row 6 of the regional
requirements: opt-in Scylla SERIAL LiveKit room placement authority
(`REGIONAL_SCYLLA_VOICE_ROUTING=true`, defaulting `false`) and multi-region LiveKit pool
configuration (`LIVEKIT_REGIONS_JSON`), with additive migration `074_voice_room_routing.cql`
(`voice_room_routes` table with `generation`-fenced SERIAL CAS):

- **Shared server-side placement (`ScyllaVoiceRouter.AssignOrGet`):** Places each active
  voice room in the initiating region via global SERIAL `INSERT ... IF NOT EXISTS`, so
  members joining via Dallas or Germany all receive tokens and URLs for the exact same
  LiveKit SFU and exchange E2EE call keys in one room.
- **Generation-fenced failover & release:** If an empty room's assigned region is
  unreachable, `Failover` reassigns it to the healthy local region (`IF generation = ?`).
  When the last participant leaves (or the reconciler empties the room), `Release` clears
  the route (`IF generation = ?`) so the next call is placed freshly near its initiator.
- **Preserved LiveKit enforcement & E2EE:** Moderation (`SetPermission`, `MuteSource`,
  `RemoveParticipant`), reconciler sweeps, and webhook verification (`LiveKitPool.ReceiveWebhook`
  across all regional key pairs) all target the room's authoritative LiveKit server without
  weakening publish/subscribe grants or client E2EE call-key rotation.

The [expanded 3-DC rehearsal](https://github.com/StrafeChat/deploy/actions/runs/50857239452)
passed **121 regional assertions**, applied **72 migrations** cleanly (including `074`),
and passed all **15 live Scylla cluster tests** (including
`TestLiveScyllaVoiceRouterConcurrentPlacement` and
`TestLiveScyllaVoiceRouterFailoverAndReleaseFencing`) against the 3-DC Scylla fixture.
Dallas placed a space voice room on `ws://dallas-lk.regional.test`, Germany joined the
same placement without split-brain, leaving released the route, and Germany then placed
the room freshly on `ws://germany-lk.regional.test` with Dallas joining that placement.
[Backend CI](https://github.com/StrafeChat/equinox/actions/runs/50857097632),
[Federation E2E](https://github.com/StrafeChat/equinox/actions/runs/50857098218), and
[deployment CI](https://github.com/StrafeChat/deploy/actions/runs/50857240951) passed.
See [recorded evidence](evidence/2026-12-21-scylla-voice-routing.json).

Real mixed-region WebRTC/LiveKit media calls still require independent-host WAN testing.
Remaining regional gates (Nebula replicated S3 object storage, mobile/desktop web submodule
pins, gateway durable transport, independent-host WAN latency, and rollout) remain open.
Production is unchanged.


## Nebula quorum-replicated multi-region S3 backend verified

Nebula `2bc49b2b931217d2dce55aca7430264c10aa3723` (`regional-replicated-storage`) adds an
opt-in quorum-replicated multi-region S3 object store (`STORAGE_BACKEND=s3_replicated`,
configured via `S3_REPLICAS_JSON`, `S3_WRITE_QUORUM`, and `S3_LOCAL_REPLICA`; existing `fs`
and single-bucket `s3` backends remain unchanged):

- **Quorum writes with rollback:** `Put` writes concurrently to all configured S3 replicas
  and requires at least `S3_WRITE_QUORUM` (default strict majority `n/2 + 1`)
  acknowledgements. Sub-quorum puts fail closed (`ErrInsufficientReplicas`) and best-effort
  roll back partial writes on the minority that succeeded.
- **Local-first read failover:** `Stat` and `Open` (including byte-range reads) read from
  `S3_LOCAL_REPLICA` first, fail over across healthy replicas during single-region outages,
  and distinguish quorum-confirmed `ErrNotFound` from majority outages
  (`ErrInsufficientReplicas`).
- **Fail-closed quorum deletion:** `Delete` fans out concurrently to all replicas and
  fails closed unless at least `S3_WRITE_QUORUM` replicas confirm deletion/absence,
  preventing silent partial-delete resurrection.

[Nebula CI](https://github.com/StrafeChat/nebula/actions/runs/50861378822) passed
(`go test -race ./...`, `go vet ./...`, `go build ./cmd/...`, and `govulncheck`), including
3-replica fault-injection tests for single-replica failover, majority-outage rollback,
outage-vs-404 distinction, quorum deletion, concurrent access, and config validation.
See [recorded evidence](evidence/2026-12-21-nebula-replicated-s3.json).

Offline-replica anti-entropy backfill, live multi-region S3/MinIO WAN latency, and
backup/restore drills remain operational rollout gates. Production is unchanged.


## Independent regional Redis & durable Scylla cross-region event bus verified

Equinox `5c0948a39f144f4536463278dbc93e3abbe58e95` removes the final shared-Redis
dependency from the regional application stack via an opt-in durable Scylla cross-region
gateway event bus (`REGIONAL_SCYLLA_EVENT_BUS=true`, defaulting `false`) and additive
migration `075_regional_event_bus.cql` (`regional_gateway_events` 1-minute time buckets
with `TimeUUID` ordering and 300-second TTL):

- **Unchanged caller interface:** `PublishToRoom`, `PublishToSpaceChannel`,
  `PublishToUserIn`, `PublishToUsersIn`, `PublishToSpace`, `PublishToUser`, and
  `PublishToUsers` publish to local regional Redis for sub-millisecond local delivery and
  append to `regional_gateway_events` at `QUORUM`, failing closed on Redis or Scylla error
  so recovery markers remain intact.
- **Cross-region gateway tailing & fail-closed fencing:** Stargate gateways tail
  `[curBucket-1, curBucket]` every 100 ms (handling minute boundaries and clock skew),
  skip `origin_region == local region`, deliver remote-region events and
  `roomStateInvalidate` controls through `Hub.handleRedisMessage`, and fence admissions +
  close sockets (`fenceEventBus`) if Scylla polling fails continuously for 5 seconds.
- **Zero shared Redis in 3-DC rehearsal:** Dallas (`dallas-redis`) and Germany
  (`germany-redis`) run completely independent Redis instances. Stopping **all four**
  Dallas containers (`DALLAS_GATEWAY`, `DALLAS_API`, `DALLAS_DB`, `DALLAS_REDIS`) leaves
  Germany writing, reading, and delivering messages uninterrupted; after Dallas recovers,
  stopping **all four** Germany containers (`GERMANY_GATEWAY`, `GERMANY_API`, `GERMANY_DB`,
  `GERMANY_REDIS`) leaves Dallas uninterrupted.

The [zero-shared-Redis 3-DC rehearsal](https://github.com/StrafeChat/deploy/actions/runs/50868724997)
passed **121 regional assertions**, applied **73 migrations** cleanly (including `075`),
and passed all **16 live Scylla cluster tests** (including
`TestLiveScyllaEventBusPublishAndIncrementalPoll`). [Backend CI](https://github.com/StrafeChat/equinox/actions/runs/50865494149),
[Federation E2E](https://github.com/StrafeChat/equinox/actions/runs/50865494173), and
[deployment CI](https://github.com/StrafeChat/deploy/actions/runs/50868725741) passed.
See [recorded evidence](evidence/2026-12-21-independent-regional-redis-event-bus.json).

All seven application-level Redis-authority rows in [README.md](README.md) now have
opt-in Scylla / replicated-S3 implementations verified in CI and 3-DC staging. Remaining
launch gates are physical/infrastructure: independent-host WAN p95/p99 testing, real
mixed-region LiveKit E2EE media calls, Nebula S3 anti-entropy/backup drills, physical iOS
APNs verification, origin protection/Cloudflare health checks, and gradual cutover.
Production is unchanged.
