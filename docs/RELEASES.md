# Releases and version identity

The [2026-12-15 readiness review](RELEASE_READINESS.md) blocks a stable platform release.
Core CI, source metadata and candidate version sources now implement part of this policy;
see [release progress](RELEASE_PROGRESS.md) for validation and remaining artifact gates.
[Candidate validation](RELEASE_VALIDATION.md) records hosted workflow results and remaining
branch-rule requirements.

## Components and bundles

Each repository keeps its own release line. A deployment release selects a tested set
of component versions and full commit IDs; matching version numbers across repositories
are not required. A desktop or mobile release also records its pinned web commit.
The shell's version does not certify an arbitrary instance backend as stable.

Current sources, as observed in the review:

| Component | Existing version source | Release preparation requirement |
| --- | --- | --- |
| equinox API and Stargate | `internal/buildinfo/VERSION` (`1.1.0-beta.1`) | One component version for both binaries; discovery includes source revision |
| Web | `package.json` (`1.0.1-beta.1`) | Lockfile metadata matches; `/version.json` includes version and revision |
| Nebula | `internal/buildinfo/VERSION` (`0.1.0-beta.1`) | Root endpoint includes version and source revision |
| deploy | `VERSION` (`0.1.0-beta.1`) | Source inventory tool exists; tested artifact bundle manifest remains pending |
| Desktop | Root `package.json` and `src-tauri/Cargo.toml` (`1.13.2-beta.1`) | Keep existing line, Cargo/package locks, signed feed and artifact versions consistent |
| Mobile | `package.json` (`0.5.5-beta.1`); app.json native base `0.5.5` plus `extra.releaseVersion` | Keep existing line; synchronize locks, increment Android versionCode and iOS buildNumber for distributions |
| strafe.js | `package.json` and `src/util/version.ts` (`2.1.1-beta.1`) | Synchronize lock and export; preserve current public API versioning |

Do not reset an existing published version or move an existing tag. Confirm remote release
history before choosing an initial tag for a component without local tags. Existing
stable-looking placeholders do not establish that version's release status.

## Every update and every commit

Use [Semantic Versioning 2.0.0](https://semver.org/spec/v2.0.0.html) for public releases:
patch for compatible fixes, minor for compatible features, major for incompatible public
contracts. Configuration, REST, gateway, federation and client bridge contracts count
as compatibility surfaces, along with the SDK API. Declare migration requirements in
release notes even when an API stays compatible.

Every commit is identified by its full Git revision. Every distributed build must also
carry the component version and that revision; include a dirty marker for local modified
builds, and refuse dirty release artifacts. Where a version parser permits build metadata,
use a value such as `<next-version>-dev.<sequence>+g<short-sha>` for development builds.
The full SHA remains in separate metadata because a short SHA or timestamp alone is not
a sufficient release record. Use the platform's build-number fields where its version
parser restricts SemVer metadata.

For each shipped update, make a release preparation commit that updates the component's
version sources, relevant lockfile metadata and changelog. Tag that exact tested commit
`v<version>`. Intermediate implementation and documentation commits retain Git identities;
they do not each need a public release tag. Never distribute different artifacts under an
already released version. Rebuilt artifacts need a new release identity and signatures.

Candidates use `-beta.N` or `-rc.N` on the intended next version, following the component's
existing history. Mark them prerelease in the forge and keep them out of stable update
feeds. Desktop now derives its prerelease flag from package metadata and validates the tag
before builds; its updater still consumes the latest stable release. Verify candidate
feed behavior before publishing a candidate. Do not silently change installed users from stable to a candidate channel.

A deployment bundle manifest must identify each service version, full source revision,
image digest, required schema level, compatibility constraints and the web commits
bundled by mobile/desktop. Production stable installs pin those reviewed artifacts;
`dev`, `main`, floating image tags and local source overrides remain development options.
Secrets, operator domains and `.env` contents never belong in the manifest.

## Gates for a stable candidate

1. Close the high-priority privacy, replay and ID-safety findings in the readiness review
   with regression tests, including separate replicas and dependency failures.
2. Run core CI on pull requests and candidate commits: Go tests/vet plus isolated Redis
   and Scylla integration; web types/lint/static checks/build; SDK checks/build/package;
   desktop shell tests and all platform builds; mobile types/lint/tests, override/drift,
   i18n and native builds; deploy render and fresh-install/upgrade checks.
3. Run current Go, npm, Rust and image vulnerability scans. Triage reachable high and
   critical findings before release, with specific reasoning for accepted risk.
4. Rehearse a fresh install and an upgrade from the previous supported bundle in
   disposable environments. Restore a backup into a separate instance, including
   Scylla, uploads, federation identity and TOTP wrapping configuration. Verify restored
   devices can recover encrypted history. Do not replay applied migrations or blindly
   adopt an unknown schema. Database rollback is a restore/migration plan, not just an
   image downgrade.
5. Exercise registration, login, SSO and second factor; logout/session revocation;
   account deletion; room/Section/thread permission changes and revoked gateway access;
   encrypted PM/group messages and attachments; device verification, membership rotation
   and key recovery; push privacy; and two-instance private-room federation. Include
   mixed supported client/backend versions.
6. Exercise encrypted voice/video/screen sharing across supported browsers and packaged
   desktop/mobile apps, including member removal, media-key rotation, reconnect,
   unsupported encryption refusal and LiveKit node failure. Use non-decrypting observers
   to verify ciphertext where the existing call harness prescribes it.
7. Publish a candidate only after version/source checks and artifact signing succeed.
   Verify installer signatures, update feed version binding, upgrade and uninstall on
   each supported platform. Record a bounded soak and representative load run with
   workload, duration, capacity and failure criteria, rather than asserting an unmeasured
   user limit.
8. Promote the tested candidate commit only after the matrix is complete, release notes
   explain operator actions, and rollback/restore instructions are available. Tag and
   artifact publication remain explicit release actions, separate from a local review.

A completed local test run is evidence for that checkout. It is not a substitute for
these artifact and lifecycle checks, and a numbered prerelease is not a stability claim.

## Inspecting a workspace

`python3 scripts/release-inventory.py --workspace /path/to/StrafeChat` records each
component's version, full source commit, dirty status and bundled web revision. Add
`--require-clean` to reject local modifications and untracked files, or `--stable` to also reject any
prerelease. This is source inventory only; it does not certify compatibility, create
image digests, publish artifacts or rewrite an operator's `.env`.
