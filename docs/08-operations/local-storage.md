# Local Storage

This document defines local storage ownership for embedded use and the optional `yeould` HTTP daemon.

## Goals
- predictable storage location
- simple operator mental model
- safe local ownership
- easy backup and cleanup

## Database path
Yeoul should default to an explicit configured path.
Example defaults:
- embedded app: application-controlled path
- CLI quickstart: `./yeoul.ltdb`
- daemon mode: the operator supplies an explicit database path with `yeould --db`

Released Yeoul v0.10.x and the existing user-level database remain LatticeDB.
This source branch uses embedded local Rhiza for newly created databases on
Linux and macOS; other platforms fall back to Lattice. Opening an existing
LatticeDB path keeps using LatticeDB. Existing Rhiza paths on unsupported
platforms fail closed. Do not point `--create` at an existing database or
change the current user-level path implicitly. Use the explicit migration
procedure in [Storage Migration](storage-migration.md) and verify the new target
before switching an application to it.

## Storage ownership
In embedded mode, the host process owns the database. In daemon mode, one
`yeould` process owns the database and clients use its HTTP API; do not open the
same writable database from other processes. The daemon creates a missing
database only when `--create` is supplied. It defaults to the Rhiza driver in
current releases.

## Local HTTP daemon

For the single-node Kubernetes deployment, see
[Kubernetes single-node operations](kubernetes-single-node.md).

```sh
yeould --db "$HOME/.local/share/yeoul/work-memory-rhiza.ltdb" --create
```

This example creates a separate, new database. For an existing LatticeDB user
database, migrate to a new target first; do not run this command against that
existing path. The installed user-level database is not migrated by this source
change.

The `.ltdb` extension remains standard for both storage backends; the directory
contents determine the backend, not the suffix.

The default listener is `127.0.0.1:8080`. Omit `--create` to require an already
existing database. `YEOUL_HTTP_TOKEN` is optional; set it to require bearer
authentication. It is recommended when exposing a non-loopback listener outside
a trusted network boundary. The token is read from the environment, not a
command-line argument. The daemon has no built-in TLS; use a trusted TLS
boundary before exposing it beyond a local machine. There is no
physical read-only mode, generic idempotency-key replay, raw backend endpoint,
or checkpoint/admin route. See [Service API](../05-api/service-api.md) for the
route set and request limits.

## Required storage artifacts
- LatticeDB or Rhiza database files/directories, as selected by the database's
  on-disk signature and Yeoul marker
- Yeoul migration metadata
- optional policy cache
- logs and benchmark output outside the database path

Rhiza is opened in local-only mode and is not a supported clustered or
multi-version shared deployment. Rhiza permits only one Yeoul process owner,
including read-only opens. Yeoul's `ReadOnly` setting rejects application
writes, but Rhiza may still perform native recovery writes while opening a
database; it is not a physical read-only guarantee. Ordinary Rhiza mutations
are one atomic delta capped at 96 KiB encoded, including graph/search
projections and metadata. A larger mutation is rejected without splitting or
partial application; episode payloads can hit the cap earlier because their
search projection duplicates text.
Rhiza maintains the public node-local `YeoulRecord.key` property index used by
record upserts and exact-key recovery reads. Local Rhiza selects it through
`LocalGraphNodePropertyIndexes`; managed Graph profiles must declare the same
entry in immutable `Storage.local_graph_node_property_indexes` at genesis.
One public graph-stream event
containing the changed keys is committed atomically with each record delta;
recovery replays that catalog in 64-event pages and fetches records through
parameterized indexed key lookups. The Yeoul catalog is canonical recovery
metadata and must not be trimmed. Startup replay is linear in write history;
introducing a verified snapshot is deferred until measurements justify it.
A full-text query that exceeds Rhiza's result limit returns an error instead
of silently truncating candidates.

The pinned Rhiza qlog package uses Unix-only `syscall.Flock`. Yeoul
isolates the native dependency and disables Rhiza storage on Windows until that
is portable. The separate migration restriction also fails closed before
writes on Windows because directory-entry durability is unavailable through
the current Go implementation.

## Local filesystem guidance
- database path should be writable by the owning process
- avoid shared write access from multiple processes
- temporary benchmark and replay outputs should use separate working directories

## Recommended config fields
- `db_path`
- `mode` (`embedded` or optional `daemon`)
- `checkpoint_policy`
- `log_path`
- `export_path`
- `policy_path`

## Cleanup policy
Yeoul should support:
- deleting temp benchmark databases
- exporting before destructive maintenance
- dry-run reporting for retention and compaction jobs

## Native backup and restore

### Remote Rhiza backup

The embedded Go API can opt a Rhiza database into remote backup with
`Config.RhizaBackup`. Supported providers are `s3`, `gcs`, and `azure`; configure
the provider's bucket, a nonblank `Prefix`, and credentials using
`RhizaBackupConfig`. Assign a unique prefix to each database and keep it
unchanged when restoring. This setting
does not affect LatticeDB, in-memory databases, the CLI, or the HTTP daemon.
Without it, Yeoul does not configure remote backup.
For S3, `Endpoint` must be `host:port` without a URL scheme; `Insecure` selects
HTTP instead of HTTPS. Azure authentication uses either a storage account key
or a connection string, not both.

### Historical release and fixture baseline

Published Yeoul v0.12.0 used Rhiza v0.20.0; Yeoul v0.13.0 used Rhiza v0.21.0.
The prior Yeoul v0.14.0 controlled-DR and compatibility baseline used Rhiza
v0.21.2. The following v0.21.2 notes describe that historical baseline, not the
current source dependency. Rhiza v0.21.2 does not change the public API,
identity, receipt, or local archive format from v0.21.0/v0.21.1. It narrowly
reconciles an ambiguous local-maintenance release acknowledgement only when
stable remote readback proves the exact expected free control at a changed
object version; it does not force-unlock an already orphaned held token. A
valid, quiesced v0.21.0 binding can therefore be reopened with v0.21.2 using the
same database path, identity, and archive configuration; this is not a
conversion and does not require a fresh archive. Preserve single-writer
ownership during the handoff. There is no automatic migration/adoption from
pre-v0.21.0 archive formats. Keep Yeoul v0.12.0 with its matching database and
archive unless a separately validated migration is available. The
[Rhiza v0.21.2 release contract](https://github.com/mrchypark/rhiza/releases/tag/v0.21.2)
states that unsupported or partial archives are rejected without modification.
Yeoul has no separate archive-format validator; compatibility with other
existing archives is not guaranteed. Existing `.ltdb` extensions and database
paths do not need renaming.

### Current source dependencies

Rhiza v0.51.0 keeps archive compression and inline archive tails opt-in and
unsupported for Local and managed deployments; Yeoul leaves both disabled.
v0.51.0 is for new clusters and fresh Local stores only. Start with an empty
data directory and a new archive prefix. Do not reuse an earlier release's
WAL, shared archive, or Local backup archive. Preserve earlier installations
for logical export with the matching old binaries, and do not mix peer
versions or perform a rolling upgrade.

The current source dependencies are Rhiza v0.51.0 and `latticedb-go` v0.17.2;
Rhiza requires Go 1.27.5. The read-only Local WAL inspection and pending
recorder recovery behavior documented for Rhiza v0.23.0 remains part of the
Local path. The
[v0.28.0 release](https://github.com/mrchypark/rhiza/releases/tag/v0.28.0)
upgraded the LatticeDB Go SDK and changed the Graph catalog format, and
[v0.29.0](https://github.com/mrchypark/rhiza/releases/tag/v0.29.0) added profile
references and multi-namespace operator support. The upstream operator-managed
guide sets [v0.30.4](https://github.com/mrchypark/rhiza/releases/tag/v0.30.4) as
the minimum release for those options; v0.30.4 ships distroless images,
`go-sqlite3` v0.39.0, and a checkpoint drain fix. [v0.37.0](https://github.com/mrchypark/rhiza/releases/tag/v0.37.0)
adds Helm and Kustomize operator installation guidance and the optional
`managedruntime.OpenAppFromEnvironment` embedded application path. Yeoul's
managed HA deployment uses that embedded managed path; the local single-writer
Rhiza path remains direct Rhiza without an operator-managed host. A catalog
written by v0.17.0 is rejected by v0.16.1, including read-only opens; rolling
back the SDK or running mixed-version HA is unsupported. Back up and retain the
original before upgrading stored Graph data. Do not use this dependency update
to migrate an existing user database: migration requires a separately
qualified plan and isolated validation. Rhiza v0.27.6 separately included
local-WAL compaction concurrency and recovery fixes, Darwin checkpoint clone
fixes, and SQL result-retention barrier updates. Neither release establishes
Yeoul Local object-store recovery, Local emptyDir WAL compaction, or managed HA
qualification.

The [v0.42.0 release](https://github.com/mrchypark/rhiza/releases/tag/v0.42.0)
supports GuardOnly scaling. Apply the matching CRDs and operator RBAC before
scaling the RhizaCluster, never its Deployment. Do not overlap scaling with
guarded recovery. Existing clusters keep their codec settings. Managed learner paths
and operator seal or fork of learner generations remain unsupported.

The [v0.41.0 release](https://github.com/mrchypark/rhiza/releases/tag/v0.41.0)
adds immutable managed Graph property indexes with indexed-recovery safeguards
and refreshes Go and Rust dependencies. Yeoul declares only
`YeoulRecord.key`. Indexed recovery verifies policy and lookup before binding a
replacement fork; unsupported indexed whole-generation recovery is rejected
before disrupting the source.

The [v0.40.0 release](https://github.com/mrchypark/rhiza/releases/tag/v0.40.0)
improves direct HA reads, receipt handling and write batching, and revalidates
stale operator scale-out approvals. Its optional archive compression and inline
archive tails are disabled for Yeoul; older readers cannot open those formats.

The following provider-run evidence is historical and applies to the Rhiza
v0.21.1/v0.21.2 baseline, not v0.51.0. Rhiza local backup uses `BeforeAck`: a
successful write acknowledgement means the corresponding archive durability
work completed before the acknowledgement was returned. This is not a claim of
provider parity or a guarantee against
provider-side loss, misconfiguration, or credential revocation. Validate the
selected provider and recovery process in the deployment environment. In
particular, the upstream
[`TestEmbeddedObjectStorageCheckpointAndTailTotalLoss`](https://github.com/mrchypark/rhiza/blob/v0.21.1/embedded_object_storage_checkpoint_test.go#L116)
failed in the historical [S3 provider job](https://github.com/mrchypark/rhiza/actions/runs/40697711614/job/122848820051)
with `Local maintenance control changed during read`; the same test passed for
GCS and Azure in that job, and a later [upstream provider run](https://github.com/mrchypark/rhiza/actions/runs/40700300657/job/122857983882)
passed. Rhiza v0.21.2 adds the narrowly scoped maintenance-release ACK
reconciliation described above. The historical failed run remains relevant
evidence; this fix is not a blanket S3 recovery guarantee or a new live-cloud
qualification. Yeoul's separate three-provider recovery tests do not establish
production-cloud parity.

Exactly one Yeoul process may own the database and remote backup namespace,
including while restoring. Do not run concurrent writers or restore against a
namespace another writer is using. Rhiza's default node and cluster identity
are not a Yeoul database identity: reusing a bucket/prefix can make unrelated
databases share recovery material. Yeoul does not identify a valid archive
that belongs to a different database; selecting the correct unique prefix is
the operator's responsibility.

`RestoreIfMissing` is a separate, explicit recovery opt-in. It may create a
missing local Rhiza directory so Rhiza can recover it from the configured
remote archive. It cannot be combined with `CreateIfMissing`. Startup fails if
the restored Rhiza catalog does not contain Yeoul's canonical state metadata;
an absent or empty archive must not turn into a silently initialized empty
database. For first-time creation, use `CreateIfMissing` with
`RhizaBackup`, then use `RestoreIfMissing` for a later missing-local-data
recovery. Never use `CreateIfMissing` to recover an existing remote-backed
database.

Yeoul writes a sibling `.yeoul-rhiza-restore-pending` marker before opening a
database for `RestoreIfMissing`. It removes that marker only after the restored
catalog, canonical Yeoul state metadata, and state validation all succeed. If
restore fails or the process stops before validation completes, ordinary opens
(including `CreateIfMissing` and Lattice driver selection) fail closed. Preserve
the marker and local artifacts; verify the bucket, unique prefix, credentials,
and provider availability, then retry with the same `RhizaBackup` and
`RestoreIfMissing` settings. Do not delete the marker or local data to force a
fresh database.

For Rhiza, quiesce the owner and copy its complete native directory and Yeoul
storage marker. A migration target with a pending migration marker is
incomplete and must not be opened or used.

The supported full-fidelity backup is a quiesced native-directory copy:

1. Stop every Yeoul process that can open the database, so no writer holds the
   database or its ownership lock.
2. Copy the whole database file set to a new path. A LatticeDB database is a
   directory named after the database path (for example `yeoul.ltdb/`) plus any
   sibling namespace entries sharing that name, such as
   `yeoul.ltdb.yeoul-migration.lock`. Copy the directory contents and the
   sibling entries together; do not copy only the top-level file.
3. Exclude process-scoped `*.lock` files, or omit them from the copy. They are
   recreated on the next open, and a stale copied lock is not meaningful.
4. Restore by pointing a new database path at the copied file set, or by
   replacing the original while every process is stopped.

This preserves records, revision history, and historical query results. It is
verified by `pkg/yeoul/native_backup_test.go`, which copies a quiesced database
and confirms matching counts, revisions, and as-of query results after reopen.

`yeoul admin export` is not a temporal backup. It refuses to produce an
importable snapshot when revision history, inactive facts, or lifecycle metadata
are present, and import re-ingests records at new times. Keep the native copy as
the full-fidelity backup and use `admin export` only for logical record transfer.

## Corruption posture
Yeoul should assume the underlying database is authoritative and must be opened only through supported ownership paths.
If corruption or lock conflict is suspected, operator tooling should stop and inspect rather than trying hidden repairs.
