# Upgrading ScyllaDB

**This deployment stays on ScyllaDB 6.2.3,** the last open-source (AGPL) release, for now.
New instances start on it: `SCYLLA_IMAGE` in `.env` names the image. An instance set up
before that setting existed runs 5.4, which is past ScyllaDB's support window and reports
15 HIGH OS-package findings. `./update.sh` keeps such an instance on 5.4, because a
populated 5.4 volume cannot jump straight to 6.2, and tells you to run the upgrade script.

```bash
./scripts/upgrade-scylla.sh
```

It stops the instance, takes a cold backup of the database into `backups/`, steps it
5.4 → 6.0.4 → 6.1.5 → 6.2.3 (turning on consistent topology at 6.0, which 6.1 requires),
checks the release and schema agreement at every step, writes the final image to
`SCYLLA_IMAGE`, and starts everything again. Running it again on 6.2 does nothing. If it
stops partway, it prints the command that puts the database back exactly as it was:

```bash
./scripts/upgrade-scylla.sh --restore backups/scylla-data-5.4.<time>.tar
```

Keep the backup until you are happy with the upgraded instance; it restores only on the
release it was taken from. CI runs this script end to end on every change to it
([Rehearsal evidence](#rehearsal-evidence)).

6.2 gets no further releases. Going past it means ScyllaDB's source-available licence
(below), which this deployment does not choose for you: the path to 2026.1 LTS is
documented and rehearsed here, but the script stops at 6.2 and the default will not move
beyond it without a decision to accept that licence. Never point a populated volume at an
image more than one step along the path.

## Supported versions (checked 2026-12-15)

ScyllaDB's [version support page](https://docs.scylladb.com/main/versioning/version-support.html)
lists these releases as supported: **2026.4** and **2026.3** (feature releases), and
**2026.1 LTS** (end of life after 2028.1 ships) and **2025.1 LTS** (end of life after
2027.1 ships). The page does not list 5.x or 6.x at all. 6.2 was the last open-source
release, and the [source-available FAQ](https://www.scylladb.com/source-available-faq) says
only that its bugs will be fixed "within the 6.2.x lifetime"; it plans no further releases.

**Past 6.2, the target would be 2026.1 LTS, at its newest patch.** 2025.1 is a required
stop on the way, but its support ends roughly three months from now.

## Licences

| Release | Licence | Self-hosting terms |
| --- | --- | --- |
| 5.4, 6.0, 6.1, 6.2 | AGPL-3.0 (the image build script's SPDX header: `AGPL-3.0-or-later`) | Free software. 6.2.x is the final AGPL release, with no further releases planned ([FAQ](https://www.scylladb.com/source-available-faq)) |
| 2025.1 and later (2026.1, 2026.4) | ScyllaDB Source Available License (`LicenseRef-ScyllaDB-Source-Available-1.0`; the image includes `/licenses/LICENSE-ScyllaDB-Source-Available.md`) | Not an open-source licence. See the terms below |

The agreement's key terms come from the [current agreement](https://www.scylladb.com/scylladb-software-license-agreement/)
(version 1.1, updated 2026-04-12) and from the copy in the
[2026.1 source tree](https://raw.githubusercontent.com/scylladb/scylladb/branch-2026.1/LICENSE-ScyllaDB-Source-Available.md)
(version 1.0):

- **Free-use cap.** Free use is capped at **10 TB of storage and 50 vCPUs in total**,
  across all of the licensee's deployments and clusters. The FAQ says there is "no
  distinction between production and non-production". Version 1.1 limits free use to
  "Never Customers": anyone with a paid ScyllaDB subscription in the past 12 months may not
  use it.
- **No SaaS.** You "may not offer the Software as a software-as-a-service (SaaS) or
  commercial database-as-a-service". You also may not use it "to compete with Licensor's
  existing or future products". A StrafeChat instance offers chat, not a database, but the
  agreement does not define these terms. **An operator running a commercial or hosted
  service should get their own legal reading.**
- **Revocable.** The licence is revocable, and the licensor may change the agreement. It
  may also add a licence key and audits, and "the License Key and Software may share
  telemetry metrics".
- **Modified versions.** Any modified version is assigned to ScyllaDB.

What this means for StrafeChat: the project does not redistribute ScyllaDB. Each operator
pulls the image from Docker Hub and accepts its licence. A small self-hosted instance falls
well inside the free tier. However, 2025.1 and later are not open source, which matters to
the project's principles. **The choice is the operator's.** You can take the supported
source-available path below, stay on AGPL 6.2.x (unsupported, no further releases), or wait
for the project to evaluate another CQL store. Moving to another CQL store has not been
evaluated or rehearsed.

### Version check in every image

Every image scanned, from 5.4 through 2026.4, runs `scylla-housekeeping` under
supervisord. Five seconds after start, and then daily, it calls
`https://i6a5h9l1kl.execute-api.us-east-1.amazonaws.com/prod/check_version` with the
running version and a generated UUID. The image's `--disable-version-check` flag only
writes `/etc/scylla.d/housekeeping.cfg`, and the service script never passes that file
(`-c`), so the call still happens. The rehearsal's scan job records this for each image in
`scylla-image-housekeeping.txt`.

The compose deployment stops it by blocking the container's egress: Scylla sits only on
the `database` network, which Docker creates `internal` (no route out, not even DNS), and the
only services attached to it are the migrations, the API and the gateway. That holds for
every image on the path, whatever its housekeeping does. An operator running Scylla
elsewhere should block its outbound traffic the same way.

## The path

Read these together: the [upgrade policy](https://docs.scylladb.com/main/versioning/upgrade-policy.html),
the "About Upgrade" pages for [2025.1](https://docs.scylladb.com/manual/branch-2025.1/upgrade/about-upgrade.md)
and [2026.1](https://docs.scylladb.com/manual/branch-2026.1/upgrade/about-upgrade.md), and
each guide below. The policy rules out skipping a major version. Before 2025.4, minor
releases had to be installed one after another, and every node had to finish one step
before the next began.

| Step | From → to | Guide | Required extra |
| --- | --- | --- | --- |
| 1 | 5.4 → 6.0 | [5.4 to 6.0](https://raw.githubusercontent.com/scylladb/scylladb/branch-6.0/docs/upgrade/upgrade-opensource/upgrade-guide-from-5.4-to-6.0/upgrade-guide-from-5.4-to-6.0-generic.rst) | After this step, **enable consistent topology updates** ([procedure](https://raw.githubusercontent.com/scylladb/scylladb/branch-6.0/docs/upgrade/upgrade-opensource/upgrade-guide-from-5.4-to-6.0/enable-consistent-topology.rst)). Schema-on-Raft is automatic in 6.0 |
| 2 | 6.0 → 6.1 | [6.0 to 6.1](https://raw.githubusercontent.com/scylladb/scylladb/branch-6.1/docs/upgrade/upgrade-opensource/upgrade-guide-from-6.0-to-6.1/upgrade-guide-from-6.0-to-6.1-generic.rst) | Consistent topology is **mandatory** in 6.1 and must already be on |
| 3 | 6.1 → 6.2 | [6.1 to 6.2](https://raw.githubusercontent.com/scylladb/scylladb/branch-6.2/docs/upgrade/upgrade-opensource/upgrade-guide-from-6.1-to-6.2/upgrade-guide-from-6.1-to-6.2-generic.rst) | None |
| 4 | 6.2 → 2025.1 | [6.2 to 2025.1](https://docs.scylladb.com/manual/branch-2025.1/upgrade/upgrade-guides/upgrade-guide-from-6.2-to-2025.1/upgrade-guide-from-6.2-to-2025.1.md) | Licence changes here |
| 5 | 2025.1 → 2026.1 | [2025.x to 2026.1](https://docs.scylladb.com/manual/branch-2026.1/upgrade/upgrade-guides/upgrade-guide-from-2025.x-to-2026.1/upgrade-guide-from-2025.x-to-2026.1.html) | **Docker only:** the 2026.1 image runs as a non-root `scylla` user (uid 998, gid 1000), so give the volume to that user first |

Use the newest patch of each release. The rehearsal pinned 6.0.4, 6.1.5, 6.2.3, 2025.1.17
and 2026.1.16. Patch upgrades within 2026.1 are supported, and 2026.1.18 had the fewest
scan findings (see below). No guide asks for `upgradesstables`. The rehearsal ran without
it and read every record back afterwards.

The 5.4 → 2026.1 image change also changes the base OS from Ubuntu to Red Hat UBI 9. ScyllaDB
documents no Docker-specific step for this. The ownership change in step 5 was found by
the rehearsal: without it, 2026.1 exits with `mkdir: cannot create directory
'/var/lib/scylla/.cassandra': Permission denied`.

## Doing it by hand (one host, compose)

`scripts/upgrade-scylla.sh` does steps 0 to 3 below. By hand is for going past 6.2, or for
seeing each step for yourself.

The whole path takes minutes of database work. Keep the application stopped from the
backup until the last step is verified. ScyllaDB's guides forbid schema changes during an
upgrade, and the migration runner makes schema changes. Run each command from the deploy
checkout. In the commands below, `<project>` is your compose project name (usually the
directory name), so the volume is `<project>_scylla-data`.

**0. Back up first.** You can roll back only by restoring a backup, because ScyllaDB
supports no downgrade. Stop the writers, drain the database, stop it, and copy the volume
cold. Copy `.env` as well. The README's Backups section lists the other volumes.

```bash
docker compose stop caddy web equinox-api equinox-stargate
docker compose exec scylla nodetool describecluster   # exactly one schema version
docker compose exec scylla nodetool drain
docker compose stop scylla
mkdir -p backups
docker run --rm -v <project>_scylla-data:/source:ro -v "$PWD/backups:/backup" alpine:3.24 \
  tar -C /source -cpf /backup/scylla-data-5.4.tar .
```

**For each step,** set the image in `.env` (the newest patch of each release, pinned by
digest as `scripts/upgrade-scylla.sh` does), then follow the commands below. An older
`docker-compose.override.yml` that sets the scylla image wins over `.env`; remove it.

```bash
SCYLLA_IMAGE=scylladb/scylla:6.0.4   # then 6.1.5, 6.2.3, 2025.1.x, 2026.1.x
```

```bash
docker compose up -d scylla
docker compose ps scylla                               # wait for "healthy"
docker compose exec scylla curl -s localhost:10000/storage_service/scylla_release_version
docker compose exec scylla nodetool status             # UN
docker compose exec scylla nodetool describecluster    # one schema version
docker compose logs scylla | grep -E ' ERROR ' || true
```

Then, before you change the image again:

```bash
docker compose exec scylla nodetool drain
docker compose exec scylla nodetool snapshot -t pre-next
docker compose stop scylla
```

After the next step is verified, remove the snapshot with
`docker compose exec scylla nodetool clearsnapshot -t pre-next`.

**1a. After 6.0 is up,** turn on consistent topology. It must say `done` before you
continue:

```bash
docker compose exec scylla sh -c 'cqlsh "$(hostname -i)" -e "select value from system.scylla_local where key = '"'"'enabled_features'"'"'"' \
  | grep SUPPORTS_CONSISTENT_TOPOLOGY_CHANGES
docker compose exec scylla curl -X POST localhost:10000/storage_service/raft_topology/upgrade
docker compose exec scylla curl -s localhost:10000/storage_service/raft_topology/upgrade   # repeat until "done"
docker compose exec scylla sh -c 'cqlsh "$(hostname -i)" -e "select upgrade_state from system.topology"'
```

The procedure says to wait at least a minute after `done` before any topology change.

**5a. Before starting 2026.1,** with Scylla stopped, give the data directory to the image's
user:

```bash
img=scylladb/scylla:2026.1.18
owner="$(docker run --rm --entrypoint id $img -u):$(docker run --rm --entrypoint id $img -g)"
docker run --rm -v <project>_scylla-data:/v alpine:3.24 chown -R "$owner" /v
```

**Finally,** run the migration runner. On an already-migrated keyspace it must do
nothing. Then start everything.

```bash
docker compose run --rm equinox-migrations      # "up to date: N migrations already applied"
docker compose up -d
```

**If a step fails:** stop the database, restore `backups/scylla-data-5.4.tar` into the
volume (emptied first), set `SCYLLA_IMAGE` back to the image it was taken on, and start it.
The rehearsal tests exactly this restore; `upgrade-scylla.sh --restore` does it for a backup
the script took.

## Rehearsal evidence

[`scripts/rehearse-scylla-upgrade.sh`](../scripts/rehearse-scylla-upgrade.sh) runs in
[`.github/workflows/scylla-upgrade-rehearsal.yml`](../.github/workflows/scylla-upgrade-rehearsal.yml)
(push on its own paths, or `workflow_dispatch` with another Equinox ref or image path). It:

- starts 5.4 on a fresh Docker volume;
- applies Equinox's 61 migrations;
- seeds opaque `device_keys`, `key_backup_versions` and `key_backup_sessions` rows, plus an
  LWT row and a counter;
- steps that same volume through each release using drain, snapshot and stop, enabling
  consistent topology on 6.0;
- after every step, compares the records and `schema_migrations` byte for byte, reruns
  `migrate`, which must be a no-op, and checks a conditional update and a counter
  increment;
- then migrates a fresh 2026.1 volume and restores the pre-upgrade backup onto 5.4.

A second job runs Equinox's full Scylla/Redis integration suite against 6.2.3, 2025.1.17
and 2026.1.16.

**Passing run:** [49689195224](https://github.com/StrafeChat/deploy/actions/runs/49689195224)
(deploy `13edf2d`, Equinox `f52e60d`), 2026-12-15. All six jobs passed.

| Step | Image | Running | Consistent topology | Records / migrations | `migrate` rerun | LWT + counter |
| --- | --- | --- | --- | --- | --- | --- |
| 0 | 5.4 | 5.4.9 | (gossip) | seeded (61 applied) | no-op | seeded |
| 1 | 6.0.4 | 6.0.4 | enabled → `done` | identical | no-op | ok |
| 2 | 6.1.5 | 6.1.5 | `done` | identical | no-op | ok |
| 3 | 6.2.3 | 6.2.3 | `done` | identical | no-op | ok |
| 4 | 2025.1.17 | 2025.1.17 | `done` | identical | no-op | ok |
| 5 | 2026.1.16 (volume chowned 106:108 → 998:1000) | 2026.1.16 | `done` | identical | no-op | ok |

- No ` ERROR ` log lines appeared at any step.
- On a fresh 2026.1 volume, the migrations created the keyspace with SimpleStrategy and
  `tablets = {'enabled': false}`, so new installs keep vnodes, and Equinox's counters and
  LWTs work there.
- The cold pre-upgrade backup restored onto 5.4 with identical records.
- Equinox's integration suite passed on 6.2.3, 2025.1.17 and 2026.1.16.

**Trivy 0.76.2, HIGH/CRITICAL, same run** (count of reported findings):

| Image | Digest | HIGH | CRITICAL |
| --- | --- | --- | --- |
| 5.4 (current default) | `sha256:93b06e30…` | 15 | 0 |
| 6.0.4 | `sha256:14151ef4…` | 15 | 0 |
| 6.1.5 | `sha256:2b51678a…` | 20 | 0 |
| 6.2.3 (last AGPL) | `sha256:a9d90408…` | 20 | 0 |
| 2025.1.17 | `sha256:2d7aedec…` | 8 | 0 |
| 2026.1.16 (rehearsed) | `sha256:925b1ff4…` | 80 (60 OS, 4 Python, 16 node_exporter) | 0 |
| 2026.1.17 | `sha256:67908375…` | 35 | 0 |
| **2026.1.18** | `sha256:f4e0ac23…` | **6** (4 OS, 2 Python) | 0 |
| 2026.4.1 | `sha256:23571012…` | 15 | 0 |

The OS-package counts swing widely between patches of the same release, so scan the exact
patch you deploy. When this page was written, 2026.1.18 had been published for less than a
day. It was scanned but not rehearsed. Patch-to-patch within 2026.1 is a supported upgrade.

A second job, `operator-script`, runs
[`scripts/rehearse-upgrade-script.sh`](../scripts/rehearse-upgrade-script.sh): a compose
project made from this repository's own scylla service (on its internal `database`
network), with no `SCYLLA_IMAGE` in `.env` so it starts on the 5.4 fallback, is populated,
then upgraded by `upgrade-scylla.sh --yes`. It checks 6.2.3 is running with consistent
topology on, `.env` names it, the rows, counter and LWT claim are intact and still behave,
a second run does nothing, and `--restore` puts the backup back on 5.4 with identical rows.

## What the rehearsal does not prove

The rehearsal covers a single node with synthetic data. It does not cover:

- a multi-node rolling upgrade, or ScyllaDB Manager backups;
- performance or compaction behaviour on a large real dataset;
- running the full API and gateway against each intermediate release (only the integration
  suite was run, against 6.2, 2025.1 and 2026.1);
- 2026.1.18 itself;
- any licence interpretation;
- the steps past 6.2 on the `database` network (only the script's path to 6.2 runs under
  compose).

The restore of non-database state (uploads, signing key, `.env`) is a separate rehearsal,
[`scripts/rehearse-instance-restore.sh`](../scripts/rehearse-instance-restore.sh): its
restore mode runs a new instance (6.2.3), its upgrade mode an instance from before
`SCYLLA_IMAGE` (5.4).
