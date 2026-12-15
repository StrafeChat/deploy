# Release-readiness remediation

The platform remains a candidate. This follows the [original review](RELEASE_READINESS.md)
and records changes made in response to it; it is not a stable-release approval.
Hosted checks and later findings are in [candidate validation](RELEASE_VALIDATION.md).

## Fixed in source

- **R1: permission snapshot reuse.** Authorization now reads Scylla per operation.
  Redis and singleflight permission snapshots are no longer reused, so failed invalidation
  or a late cache fill cannot restore old permissions for a later request. Regression
  coverage checks separate service instances after a revocation without cache cleanup.
  This increases Scylla reads; a durable revision protocol is required before caching returns.
- **R2: ID issuance after node takeover.** Each ID is now atomically reserved with lease
  ownership validation and a persistent per-node timestamp/sequence in Redis. Sequence
  state survives process handoffs, clock rollback and millisecond overflow. Failed
  reservations never fall back to the process-local generator. Fixed-node startup also
  refuses unavailable Redis. Tests cover stale and missing owners, handoff, 512 concurrent
  reservations and allocator failure. The supported authority is standalone Redis with
  noeviction, AOF and appendfsync always, checked at startup. Asynchronous replica failover
  is not supported. Every ID costs a round trip and durable Redis write.
- **R3: replay-store failure.** Federation returns a retriable 503 if nonce uniqueness
  cannot be recorded, and 401 on a replay. Signed-request tests cover a healthy store,
  a missing store and an unavailable store, and assert handlers do not run on failure.
- **R5: compiler process failure.** Mobile's typecheck wrapper now checks launch errors,
  signals and unexpected exits before reporting success. Five failure/success probes run
  in CI. The pinned web checkout is typechecked separately; the native typecheck still
  filters browser-only submodule diagnostics and does not claim to validate those under
  Metro's replacement rules.
- Periodic claims and federation outbox ownership checks now skip uncertain work on Redis
  errors. This does not provide fencing of already in-flight HTTP sends or exactly-once
  delivery; receivers must remain idempotent and tolerate causal recovery after failure.
- API and Nebula listener errors now return to the caller rather than leaving an idle
  process waiting for a shutdown signal. Nebula has a bind-conflict regression test.
- Production migration startup no longer automatically adopts an untracked schema.
  Operators must verify and explicitly adopt a known current legacy schema. Applied
  migrations must never be replayed.

## Dependencies and compatibility

Both Go scans report zero reachable vulnerabilities after updating x/net, brotli,
go-jose and Pion DTLS as applicable. The API scan still lists non-reachable package/module
findings for triage; zero reachable findings is not a security certification.

High and critical npm findings have been removed from all reviewed trees. Moderate
findings remain in mobile and desktop tooling, and TypeDoc's minimatch dependency.
TypeDoc depends on a method removed in minimatch 11; forcing that major broke docs and
was reverted to the latest compatible 10.2.x. The SDK docs build passes with that choice.
Do not claim the remaining moderate findings are fixed or accepted for stable release.

Electron is updated to 44.12.2 and electron-builder to 26.18.0; a scoped tar 8 override
has create/extract compatibility coverage and the Linux unpacked app packages successfully.
This does not validate installed-app updates, AppImage/deb/rpm installation or call media.

Expo Router remains on the SDK-compatible 57 line, using a scoped query-string 10 override
to avoid the vulnerable decoder. Hermes initially rejected its /v regular-expression
literals; Babel 7's Unicode-set transform now lowers those to /u. The Android production
export compiles to Hermes bytecode. Existing push, default-instance and play/foss settings
are preserved when adding source metadata.

## Candidate versions and gates

| Component | Candidate source version |
| --- | --- |
| equinox API / Stargate | 1.1.0-beta.1 |
| Web | 1.0.1-beta.1 |
| Nebula | 0.1.0-beta.1 |
| deploy | 0.1.0-beta.1 |
| Desktop | 1.13.2-beta.1 |
| Mobile | 0.5.5-beta.1 (native 0.5.5, Android/iOS build 17) |
| strafe.js | 2.1.1-beta.1 |

Go versions are embedded from committed files. Web build metadata and API/Nebula discovery
include source revisions; mobile adds source revision and full candidate version to public
build metadata while using a numeric native version. Source archives need their release
build to supply a revision. Dirty and unknown builds are not release artifacts.

Core CI now exists for API, web, Nebula, deploy and desktop; mobile validation includes
wrapper probes, native JS export, pinned-web types and drift checks. API integration CI
starts isolated Redis and Scylla and rehearses fresh migrations plus an idempotent rerun.
Mobile and desktop release build jobs now depend on validation; desktop's prerelease flag
comes from its package version. Version/tag consistency checks are included. The SDK's
prepublish command now includes types, lint, tests and a high-severity dependency gate.
These workflows were checked locally and have now run on the forge; see the validation
follow-up for exact commit/job results and branch-rule gaps.

## Validation and remaining work

Local checks include Go tests/vet, race-enabled Redis-backed API tests, the web build and
static checks, desktop shell tests, SDK types/lint/tests/package/smoke/docs checks, mobile
unit and static checks, production Android JS export, and compose/shell syntax checks.
See [follow-up evidence](release-evidence/2026-12-15-remediation.json) for exact results
and dependency counts.

The host's native AIO capacity is exhausted by existing workloads, so disposable Scylla
could not start even with a reduced networking allocation. Existing instances and host
limits were not modified. The later hosted migration lifecycle and cold-volume restore
rehearsals ran against isolated Scylla; the validation follow-up records integration results.

Still required: a previous-version upgrade and consistent backup/restore rehearsal;
Windows/macOS and Android/iOS native release results; packaged call/key recovery and
membership-rotation checks; a two-instance privacy/federation matrix; remaining advisory
triage including Rust and container images; load/soak measurements; a tested artifact
bundle pinned by versions/revisions/digests; and validation of outbox causal recovery when
an owner is suspended past its lease. The source inventory tool explicitly does not claim
artifact or compatibility validation.

Upgrade all old API/gateway processes together and apply the Redis persistence settings
before using the candidate. Follow the README's upgrade/backup notes. The workspace's
unversioned development compose was adjusted to the same Redis policy too. Candidate branches have since been pushed with permission and CI retains temporary build
artifacts. No release tag, public package, update feed or live deployment was published.
