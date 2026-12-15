# Candidate validation — 2026-12-15

Strafe remains a prerelease candidate. This continues [release progress](RELEASE_PROGRESS.md)
with hosted CI, native builds, database lifecycle checks and image scans. Candidate branches
were pushed with the operator's permission. No stable tag, release feed, public package or
production deployment was created.

## What the next checks found

- **Go build selection:** GitHub's cached Go 1.26.11 failed the vulnerability gate with
  five standard-library findings. CI, Docker builders and the minimum Go version now use
  1.26.12. Local tests and scans were repeated with the official 1.26.12 toolchain, instead
  of relying on the workstation's custom Go version string. The fixed standard-library
  version is recorded in the [Go vulnerability database](https://pkg.go.dev/vuln/GO-2026-7051).
- **Container packages:** API and Nebula images now use Alpine 3.24 and apply available
  package updates during the build. Merely changing the base tag left seven high findings;
  upgrading its installed packages removed those findings. Both resulting local images
  report zero findings in the current Trivy OS/binary scan. Alpine 3.20 is past its normal
  support period; see [Alpine release support](https://alpinelinux.org/releases/).
- **Rust:** updated compatible TLS, JSON, URL, cookie, certificate and executor packages,
  and Tauri's updater to 2.14.1, which uses ZIP 9.9.0. `cargo audit` now reports zero
  vulnerabilities, with five unmaintained dependencies and one GLib soundness warning.
  Target-specific dependency checks found all six warning packages absent from the
  Windows and macOS Rust trees; they remain in the Linux Tauri dependency graph. The
  shipping Linux shell is Electron. Recheck this if the supported shell targets change.
- **Mobile translations:** i18next is now 27.2.13, eliminating its inherited-built-in
  mutation advisory. Removed obsolete test-only `showSupportNotice` options. All 132
  suites / 1,500 tests, types, lint, six-locale checks and override/drift checks pass.
  Full-tree npm findings fell from 33 to 32, all moderate.
- **Windows packaging:** normalized CRLF before comparing Cargo versions, with
  positive and negative LF/CRLF process tests. MSI then refused the SemVer `beta.1`
  suffix; prereleases now select NSIS and stable releases select NSIS/MSI, in both
  CI and the release workflow. The application keeps its full SemVer identity. Both
  selections are covered by process tests. Desktop's 124 shell tests pass.
- **Android tools:** made SDK/NDK installation explicit before Gradle, with bounded
  retries and checks for the requested NDK version and compiler. The initial hosted
  build failed while unpacking Google's NDK download, before application compilation.
- **Database fixtures:** the first full integration run exposed old fixtures, rather
  than application schema failures: absent announcement/message columns, a tablets
  setting unavailable in Scylla 5.4, and a version-specific error-message assertion.
  Fixtures now include the relevant real migrations and support both error forms.
  A later stale test call omitted the webhook repository's explicit field list; it now
  names its changed columns and also proves a stale avatar update cannot restore an old
  profile or token. The full [integration run passed](https://github.com/StrafeChat/equinox/actions/runs/49630910818),
  including actual repository reads/writes and chunk-size assertions.

## Database lifecycle and restore

`cmd/migrate/lifecycle_test.go` creates a fresh random keyspace, applies all 61 migration
files, stores opaque device-key and wrapped-backup fixtures, reruns tracked migrations,
applies one synthetic additive migration, and checks the original records survive. It
also removes tracking **only in that disposable fixture** and verifies both normal and
dry-run invocations refuse an untracked schema. It never adopts or migrates an operator's
keyspace. The lifecycle check passed against real Scylla in hosted CI.

The [cold restore rehearsal](../scripts/rehearse-database.sh) passed in
[hosted CI](https://github.com/StrafeChat/deploy/actions/runs/49628672268). It starts new
containers and Docker-generated volumes, seeds synthetic records, stops both stores at
one boundary, copies the cold volumes, and starts a second Scylla/Redis pair. Device-key,
wrapped-backup and backed-up-session records, migration tracking and Redis ID clock state
match before/after, including after a migration rerun on the restored copy. Cleanup only
removes container IDs and volumes created by that invocation.

This proves preservation of opaque database records in this single-node fixture. It does
not prove a previous supported bundle upgrade, client decryption/key recovery, a distributed
Scylla backup, or restoration of uploads, federation identity and TOTP configuration.
Those remain separate gates. The workstation AIO limit remained 65536; the local blocked
container was not used for evidence and no existing database was modified.

## Native and storage checks

A local Android Play release APK built successfully for x86_64, with native version
0.5.5 and build 17. This local checkout contained unrelated untracked files; the APK is a
validation build, not a distributable release. The production Hermes export and all mobile
static/unit checks also passed. Hosted builds at `4ed76e5` passed for Android Play, Android
FOSS and the iOS Simulator ([run](https://github.com/StrafeChat/mobile/actions/runs/49629163667)).
An iOS Simulator build is not a signed physical-device release.

Desktop CI builds Windows and both macOS architectures without updater artifacts or
publisher credentials. At `7c4891f`, Windows (NSIS) and Apple-silicon macOS passed
([run](https://github.com/StrafeChat/desktop/actions/runs/49631569652)); the Intel macOS job
never got a hosted runner, twice, so it did not run. It last passed at `0edd7d0`
([run](https://github.com/StrafeChat/desktop/actions/runs/49629032331)); the one change
since that reaches macOS is passing `--bundles app,dmg` explicitly, which Apple silicon
exercised. Re-run it before counting Intel macOS for this revision. It checks the macOS app's ad hoc signature and microphone/camera
entitlements. Installers are retained as temporary Actions artifacts; no GitHub release or
update manifest is written. This does not validate installation, upgrades, real media,
membership-key rotation or reconnect behavior on those operating systems.

The rebuilt Nebula container passed actual HTTP checks for its exact version/revision,
unauthorized-upload refusal, PUT/GET byte preservation, HEAD, byte ranges and forcing HTML
**message attachments** to download. The smoke used only synthetic data in a new container.
S3 interoperability and multiple Nebula replicas still need a separate live rehearsal.

## Load measurement

`BenchmarkSnowflakeReservation` exercises the production allocator, including Redis's
`appendfsync always`, with serial and parallel callers. Two 10-second samples per mode on
the busy i7-10700 Linux workstation measured:

| Mode | Time per allocation | Approximate throughput |
| --- | --- | --- |
| Serial | 7.27–7.46 ms | 134–137 IDs/s |
| Parallel, Go default concurrency 16 | 0.936–1.034 ms | 967–1,069 IDs/s |

The test used a dedicated Redis database and passed. Other builds and databases shared
the host, so these are bounded observations, not a capacity promise or production API
benchmark. ID reservations are a scaling bottleneck worth measuring on the intended disk
and deployment hardware. Full API/gateway/LiveKit load and soak remain open.

## Runtime images and LiveKit

A Trivy scan of the images the deployment runs (HIGH/CRITICAL only) found:

| Image | Before | Now |
| --- | --- | --- |
| `livekit/livekit-server` | v1.13: 10 high | **v1.14.0: none** |
| Caddy | `caddy:2-alpine` (2.11.9): OS packages plus binary modules | built in `images/caddy`: 1 (go-jose v3, see below) |
| Redis | `redis:7-alpine` (7.4.12): 7 high (busybox, OpenSSL) | built in `images/redis`: none |
| Web runtime | `nginx:1.30-alpine`: 3 high (busybox) | the web Dockerfile's `apk upgrade` stage: none |

Trivy understated Caddy. `govulncheck -mode=binary` on upstream's 2.11.9 binary, which was
built with Go 1.27.3, finds **18** vulnerabilities with vulnerable symbols present,
including excessive CPU in `ReverseProxy` trailer forwarding, IDNA and HTTP/2, an HTTP/1
`MaxBytesReader` crash, and OpenTelemetry, chi and compress issues. Caddy is the
internet-facing TLS terminator here, so `images/caddy` compiles the same release with
Go 1.27.5 and patched modules (go.mod pins them). It reports v2.11.9 with the 128 standard
modules, passes `caddy validate` on the Caddyfile, balanced three API replicas evenly in the
whoami harness and upgraded a WebSocket through `/gateway` (101). Four findings remain,
all in `go-jose/v3`, which has no fixed release; it is linked only through Caddy's internal
CA (`caddypki` → smallstep `authority`), which this deployment never configures. Deploy CI
builds the image, validates the Caddyfile with it and fails on any other govulncheck
finding; the same gate fails the upstream binary.

Every image applied `apk upgrade` once and Docker then reused that layer, so a later
rebuild kept the first build's packages. API, Nebula, web, Caddy and Redis now take an
`OS_PACKAGES_REFRESH` build argument, and `update.sh` builds with `--pull` and a new value
each run; a repeated value was confirmed to reuse the cache and a new one to re-fetch the
package index. Redis stays on 7.4: 8.x changes the licence and the on-disk format, a
decision for the operator rather than a rebuild.

LiveKit 1.14.0 was rechecked against these configurations with two nodes in separate Docker
networks sharing only Redis: all six test rooms carried media while signalling through one
node; killing the other node mid-call brought its rooms back on the survivor 13-14 s later
with the same identities; an empty Redis address still runs a single node without
contacting Redis; and a stop waits for the last call to end (20 s for a call with 19 s
left). These use LiveKit's load tester, not Strafe's encrypted clients.

## Security and remaining gates

Scylla's deployment image remains **5.4**, with 15 high OS-package findings in the scanned
digest. It must not receive a stable-release exemption just because the application scans
pass. Select a supported Scylla version and rehearse its documented upgrade sequence;
do not replace a populated 5.4 volume's image with a distant release in one step. Consult
[Scylla version support](https://docs.scylladb.com/main/versioning/version-support.html)
and [upgrade policy](https://docs.scylladb.com/main/versioning/upgrade-policy.html).

Remaining moderate npm findings primarily involve glob/minimatch tooling, with css-what
also under react-native-svg. The application imports that package only for locally
generated QR primitives; remote images use expo-image. This limits the observed selector
parser exposure, but is not an exemption for future consumers of untrusted SVG/CSS.
The SDK keeps a TypeDoc-compatible minimatch version because a forced major upgrade broke
its docs build. See the [selector parser advisory](https://github.com/advisories/GHSA-2xp8-p559-r942),
[minimatch advisory](https://github.com/advisories/GHSA-g3hv-75wg-m249), and
[glob advisory](https://github.com/advisories/GHSA-c6wh-w8c3-cv3g).

Still required before stable approval:

- Complete native build results and installed-package/update/signature verification.
- Packaged encrypted calls, key recovery/rotation and non-decrypting media probes.
- Two-instance privacy/federation and supported mixed-version client/backend checks.
- Causal recovery after a suspended federation outbox owner resumes after takeover.
- A full upgrade/restore including encrypted client recovery and non-database state.
- Supported database/image selection and remaining dependency-warning triage.
- Representative whole-stack load/soak and LiveKit node-failure measurements.
- Required branch checks and a tested, signed artifact bundle pinned by immutable digests.

Local image identifiers and Actions artifact digests are evidence, not a promoted platform
bundle. [Machine-readable evidence](release-evidence/2026-12-15-validation.json) records
source identities, checks, scans and hosted job state at collection time. A queued or
in-progress job must never be counted as a pass.
