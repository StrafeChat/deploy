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
