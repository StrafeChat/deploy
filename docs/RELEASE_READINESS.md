# Release readiness review — 2026-12-15

**Verdict at review: the platform is not ready for a stable release.** Existing component version
numbers do not establish platform stability. Keep development builds identifiable and
use prereleases for candidate bundles until the blockers below are resolved.

Follow-up remediation and current candidate versions are in [release progress](RELEASE_PROGRESS.md).
This document preserves the original findings.

This review covers equinox, web.strafe.chat, Nebula, deploy, desktop, mobile and strafe.js.
It reviews the local working trees, including the unpublished scale-out work. It excludes
the `strafe_chat` scaffold and the separate Strife integration. This is a source and
validation review, not a complete line-by-line security audit, production certification,
or an independent review of the cryptographic protocol.

Exact commits, branches, existing local modifications, dependency scan results and check
results are captured in [the evidence snapshot](release-evidence/2026-12-15.json).
Those results describe this snapshot; rerun checks against the actual release commit.
The desktop and mobile web submodules are different commits from the standalone web
checkout, so passing one web build does not validate both bundled clients.

## Release blockers

### R1 — permission revocation can be undone by an in-flight cache fill

**Priority: high; privacy boundary. Reproduced.**

Source: equinox `internal/modules/spaces/snapshot.go:221` (`Snapshot`), `:239`
(unconditional cache write), `:266` (`invalidateSnapshot`); the cache TTL at `:54` is
10 minutes. The permission snapshot is shared by API and gateway readers.

A cache miss reads the current room overrides. Before it stores the snapshot, another
request revokes View and deletes the cache. The first request then stores its older
snapshot after that delete. Subsequent permission checks can allow a user who has just
lost access until the next invalidation or expiry. Process-local singleflight does not
coordinate this with writers or other replicas; the race can also occur in one process.

A deterministic probe used the existing spaces visibility fixture. Immediately before
the snapshot's Redis SET, it wrote a deny override and called `invalidateSnapshot`. The
next cached snapshot still allowed the plain member to view the room. Deleting it again
and rebuilding produced the correct deny. The temporary probe source was removed after
execution; no production records were involved.

**Required:** coordinate permission writes and snapshot publication with a generation or
other concurrency protocol. A fill based on an older generation must neither be cached
nor returned as current after a completed revocation. Cover both separate service
instances sharing Redis and an in-flight gateway authorization check. Also establish a
fail-closed behavior when invalidation cannot reach Redis; logging a failed DEL leaves a
previously permissive cache readable by another replica.

### R2 — Snowflake lease loss does not stop ID generation promptly

**Priority: high for API replicas; data integrity. Source finding.**

Source: equinox `internal/cluster/snowflake.go:100` permits a fixed ID without a lease on
Redis error; `:143` renews on a ticker; `:157` only logs renewal failures. The lease lasts
30 seconds. `internal/id/snowflake.go:39` generates without checking lease validity.

If API A loses Redis access but can still write Scylla, its lease expires and API B can
acquire the same node ID. A continues generating until it eventually observes a different
owner on a successful renewal. Eviction of lease keys can create the same overlap.
Exiting after discovering the new owner is too late to establish uniqueness during the
overlap. Fixed-ID startup with Redis unavailable can remain unleased indefinitely.

**Required:** stop ID issuance before confirmed ownership expires, with validity enforced
at the generation boundary, or use an allocation scheme whose safety does not depend on
an unfenced Redis lease. Do not start an implicitly replicated process unleased. Keep
coordination keys in a non-evicting store. Test asymmetric partitions, process suspension
past TTL, Redis restart and eviction, not just simultaneous healthy starts. No actual
production ID collision was attempted during this review.

### R3 — federation replay protection fails open

**Priority: high; signed request replay. Source finding.**

Source: equinox `internal/federation/middleware.go:77` stores the signed request nonce
with SET NX, but only rejects when Redis succeeds and says the nonce already exists.
A Redis error proceeds to the handler. A nil Redis skips nonce protection entirely.

Signatures and the timestamp window are still checked, so this does not forge a peer.
It allows an otherwise valid signed request to be replayed within its timestamp window
when the nonce store is unavailable. Impact depends on the operation's idempotence.

**Required:** reject with a retriable service error when nonce uniqueness cannot be
established. Add a replay test with the nonce store unavailable, covering repeated
non-idempotent operations and distinguishing replay rejection from dependency failure.

### R4 — known dependency advisories need remediation or documented triage

**Priority: high. Scanner evidence; exploitability is not established for every entry.**

`govulncheck` v1.11.0 reports symbol-level reachability for 11 advisories in four equinox
modules and two advisories in two Nebula modules. Reported fixes include:

| Module | Installed | Scanner-reported fixed version covering listed findings |
| --- | --- | --- |
| `golang.org/x/net` | v0.59.0 | v0.64.0 |
| `github.com/andybalholm/brotli` | v1.2.2 | v1.2.7 |
| `github.com/go-jose/go-jose/v4` | v4.1.4 | v4.1.6 |
| `github.com/pion/dtls/v3` | v3.1.5 | v3.1.14 |

The latter two are equinox-only findings. Interface dispatch can overapproximate actual
reachability: a scanner trace through `sync.Once` or `io.Reader` does not itself prove a
remote exploit. Inspect actual use before assigning exposure; do not dismiss the scan
or describe every finding as confirmed exploitable.

Full lockfile `npm audit` results (package counts, including development dependencies):

| Tree | Critical | High | Moderate |
| --- | ---: | ---: | ---: |
| Standalone web | 0 | 0 | 0 |
| Mobile | 1 | 7 | 42 |
| Desktop Electron | 1 | 3 | 12 |
| strafe.js | 0 | 0 | 2 |

The Electron runtime is pinned to 44.7.0 and is included in an affected range for
[GHSA-jr5w-w6x2-84p9](https://github.com/advisories/GHSA-jr5w-w6x2-84p9).
Although npm classifies Electron as a development dependency, its runtime ships in the
Linux app. Other findings include build tooling such as cross-spawn and tar; distinguish
build-time exposure from shipped runtime exposure. Mobile's suggested fixes include a
major Expo Router upgrade, which requires SDK compatibility review.

**Required:** update and validate affected dependencies, document any non-reachable or
accepted findings with justification, and scan the built containers and Rust dependency
tree too. Do not use an unreviewed `npm audit fix --force` upgrade as release evidence.
See the evidence JSON for advisory identifiers and scanner-reported fix ranges.

### R5 — the mobile typecheck gate can falsely report success

**Priority: medium; release validation integrity. Reproduced.**

Source: mobile `scripts/typecheck.mjs:13` invokes npx and parses diagnostic text, but
never checks `spawnSync.error`, termination signal or unexplained nonzero status before
printing `typecheck ok` at `:31`.

A temporary npx shim printed `compiler failed to start` and exited 1. Running the
unchanged wrapper with that shim first on PATH exited 0 and printed `typecheck ok`.
This means a failed compiler launch can produce a green CI check.

The normal run also ignored 130 errors under the pinned web submodule. Some may be
expected because Metro replaces browser modules; the wrapper suppresses the whole
submodule path, so its success is not a full proof of shared-code type correctness.
Its comment assumes the web repository has CI, but that checkout has no CI workflow.

**Required:** fail on process errors/signals and unexpected nonzero exits. Permit only
explicitly understood diagnostics from unreachable browser modules, and validate the
actual pinned web sources separately. Add failure-injection coverage for the wrapper.

### R6 — a stable deployment is not reproducibly identified or gated

**Priority: medium; release operations. Observed configuration.**

- equinox, standalone web, Nebula and deploy have no checked-in `.github/workflows`
  validation jobs at the reviewed commits. Remote branch protection was not inspected.
- Compose and `.env.example` build services from moving `#dev` refs by default.
  Pinning is supported, but there is no tested bundle manifest identifying a compatible
  set of component versions and exact source revisions.
- The API defaults `VERSION` to `1.0.0`; its Docker build does not stamp a reviewed
  component version. The web package also says `1.0.0`; `/version.json` exposes a build
  timestamp, which detects a new build but does not identify its source revision.
- Nebula and deploy have no semantic release source in this checkout. Desktop already
  has v1.13.1 tags locally, mobile v0.5.4, and the SDK package is 2.1.0; these independent
  version lines must be preserved rather than reset.
- Desktop's release workflow hardcodes `prerelease: false`; a future prerelease tag
  needs corresponding workflow/channel handling before it is used.

**Required:** add mandatory validation jobs and protected release gates; stamp binaries
and images with component version and revision; record a tested bundle of pinned refs;
verify tags match version sources, lockfiles and artifact metadata. Follow
[the release policy](RELEASES.md). This review does not create stable tags.

### R7 — upgrade, restore and encrypted client recovery evidence is incomplete

**Priority: medium; evidence gap, not a claim that these features are broken.**

The default Go suite skips opt-in Scylla tests. A disposable Scylla 5.4 container was
attempted, but could not start because the host had exhausted native AIO request capacity.
The container was removed; host limits and existing databases were left alone. Thus this
review did not execute Scylla-backed history, account mutation or webhook-store checks.

There is no completed fresh-install -> previous release -> candidate upgrade -> restore
rehearsal in this review. Production compose still passes `-adopt` to migrations: a legacy
untracked schema can have every current migration recorded without execution. That must
remain a deliberate operator decision supported by schema verification, not a stable
release shortcut. Never replay old migrations; migration 019 destroys device key material.

LiveKit cluster transport checks from the preceding work are not Strafe client E2EE
recovery tests. This review did not package or exercise Windows/macOS/Android/iOS builds,
restore keys on real devices, or run a federated mixed-client call/reconnect scenario.
An inability to decrypt after a rejoin must not be solved with a plaintext fallback.

**Required:** run database integration tests in isolated CI, rehearse upgrades and a
restore from backup, verify migration adoption behavior, and execute the cross-client
privacy/authentication/E2EE/federation matrix in RELEASES.md against candidate artifacts.

## Additional findings to resolve before claiming replica reliability

- equinox `internal/federation/outbox.go:283` intentionally returns true on a lease
  acquisition error. Multiple replicas can therefore deliver at once during a Redis
  outage. A sender can also outlive an expired lease. Healthy-path two-replica tests do
  not establish ordering or exactly-once delivery under failure. Require ownership to
  send, fence stale owners where necessary, and test idempotence plus causal ordering
  during interruption. Exactly-once delivery across HTTP requires more than a lease.
- `cluster.Claim` allows every replica to run on Redis error; the claim TTL also does
  not fence a slow round. Audit each job's idempotence rather than relying on the claim
  as an exclusivity guarantee.
- compose's application Redis uses `allkeys-lru` for both caches and coordination.
  Capacity monitoring reduces eviction likelihood but does not make leases or replay
  nonces safe. Separate the workloads or establish a non-evicting coordination design.
- The API and Nebula start the listener in a goroutine and then wait for a shutdown
  signal. A bind failure logs an error but leaves the process alive. Propagate startup
  errors and use readiness that checks required dependencies.
- Ten-minute permission cache TTL, missing generation checks and failed invalidation
  deserve similar review in other security-sensitive cache-aside paths.

## What did pass

| Repository/path | Validation result |
| --- | --- |
| equinox | `go test ./...`, `go vet ./...` passed; database opt-ins skipped |
| equinox with disposable Redis 7 | Cluster, Stargate, federation, auth, push, webhooks passed `-race -count=1`; separate logical databases |
| Nebula | Tests and vet passed; S3 tests use a stub |
| Standalone web | Types, lint, i18n, permission bits, default avatars, theme CSS and production build passed |
| Mobile | Nominal typecheck, lint, 132 Jest suites / 1500 tests, i18n, override and permission-bit checks passed |
| Desktop Electron | 121 tests passed, including updater-related checks |
| strafe.js | Types, lint, 21 test files / 296 tests, build and package validation passed |
| deploy | Both compose files rendered; setup/update shell syntax passed |

Web lint has 110 warnings and mobile lint 13, including reactivity/hook warnings that
need classification. Mobile tests also emit act/open-handle warnings. These passing
commands must not be represented as zero-warning or end-to-end platform validation.

The reviewed architecture has useful safeguards: explicit OAuth scope admission,
central room visibility resolution, server-enforced voice permissions, Olm-distributed
media keys, guarded outbound HTTP, encrypted key backup trust checks, signed desktop
updates and mobile override drift checks. Passing tests support specific behaviors;
they do not close the failure cases above.

## Recommended order

1. Fix R1 and add a permanent regression test; verify revocation across gateway/API nodes.
2. Fix R3 and R2, then prove Redis outage/partition behavior and outbox safety.
3. Triage and patch R4; rebuild and rerun relevant native and server checks.
4. Fix R5, add core CI and release identity/bundle checks in R6.
5. Complete R7 in isolated environments, publish a candidate, run a bounded soak with
   recorded results, and reconsider stable only after every blocker is closed.

No stable version was assigned or tag created because the requested readiness condition
was not met. The policy defines how subsequent updates and commits should be identified
without changing or downgrading existing release histories.
