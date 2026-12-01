# Logical backups and restores

## Summary

The operator can take a logical (SQL-level) backup of a PXC cluster with MySQL Shell
(`util.dumpInstance`) and restore it with `util.loadDump`, using the existing backup and restore
custom resources.

```yaml
apiVersion: pxc.percona.com/v1
kind: PerconaXtraDBClusterBackup
metadata:
  name: logical-backup
spec:
  pxcCluster: cluster1
  storageName: s3-us-west
  type: logical
```
```yaml
apiVersion: pxc.percona.com/v1
kind: PerconaXtraDBClusterRestore
metadata:
  name: logical-restore
spec:
  pxcCluster: cluster1
  backupName: logical1
```

- **Backup:** a job dumps one PXC node straight to S3. The cluster stays up.
- **Restore:** offline, like a physical restore. The operator stops the cluster, a job loads the
  dump into `pxc-0`'s data with a standalone `mysqld`, and the cluster starts again; the other nodes
  resync by SST.

## Goals

- Logical backups to S3, on demand and on a schedule.
- Restores from a backup object or a `backupSource`, including partial restores with load filters.
- Reuse the existing CRs and workflow (storages, deadlines, backup lock, finalizers, status), and
  the physical restore's stop/start of the cluster.
- Pass MySQL Shell options without a typed field for each.
- No change to physical backups and restores.

## Non-goals

- Azure and PVC storage.
- Point-in-time recovery on top of a logical backup.
- Restoring while the cluster serves traffic.
- Backing up users and grants by default.
- PXC 5.7.

## Design

### API changes

All new fields are optional.

| Resource | Field | Description |
|---|---|---|
| Backup | `spec.type` | `full` (default) or `logical`. |
| Backup | `status.type` | Type of the backup taken. Empty means `full`. |
| Cluster | `spec.backup.schedule[].type` | Type of backup the schedule creates. |
| Cluster, backup, restore | `containerOptions.args.mysqlshDump` / `mysqlshLoad` | Extra arguments for dump / load. |
| Restore | `spec.backupSource.type` | Type of the backup at the destination. |
| Restore | `status.backupType` | Type being restored, resolved once when the restore starts. |

A logical **backup** fails when the storage is not S3 or `crVersion` is below 1.21.0.

A logical **restore** fails before the cluster is stopped when PITR is requested, `crVersion` is
below 1.21.0, the destination is not S3, PXC is older than 8.0, the dump is incomplete (no
`@.done.json`), a referenced secret is missing, or another restore of the cluster is running.

### Architectural decisions

**Backup**

- One job runs `mysqlsh util dump-instance` against a synced node (same choice
  as physical backups) and writes straight to S3. No local disk is used.
- MySQL Shell's default consistent locking is used. `wsrep_desync` is not used: a desynced node
  can fall far behind and must be reset even when the job fails.
- The job clears the destination prefix first, because mysqlsh refuses a non-empty prefix and a
  retried job reuses it.
- Users are not dumped (`--users=false`, overridable).
- A backup succeeds only when mysqlsh exits 0 and `@.done.json` exists. `@.json`, written first,
  marks a destination as logical.
- Logical backups are not PITR bases and do not reset the binlog collector's gap tracking.

**Restore**

- States: `Starting` → `Stopping Cluster` → `Restoring` → `Starting Cluster` → `Succeeded`.
  Stopping and starting reuse the physical restore's helpers (`common.StopCluster`,
  `common.StartCluster`, `common.RecordClusterSizes`).
- The data volumes of every node except `pxc-0` are deleted and Galera state files are removed from
  `pxc-0`, so the cluster bootstraps under a new UUID and the other nodes must SST from `pxc-0`.
- The restore job's pod:
  - `mysqld`: a native sidecar (Kubernetes 1.29+) from the cluster's PXC image. It runs standalone
    on `pxc-0`'s data with Galera off, bound to `127.0.0.1`, binary log off, event scheduler off,
    `local_infile` on, `sql_require_primary_key` on, and Vault keyring setup when configured.
    Kubernetes stops it cleanly when the load finishes.
  - `mysqlsh`: main container from the backup image; runs the load against `127.0.0.1`.
  - `podReplacementPolicy: Failed`, so a retry pod never mounts `pxc-0`'s volume while the old one
    still holds it. `backoffLimit: 4`.
- Before loading, the script drops the objects the load will recreate. The list comes from a dry
  run of the user's exact load, so load filters also narrow the drop. mysqlsh has no drop option,
  and `ignoreExistingObjects` keeps stale table definitions.
- No progress file is kept, so every retry starts from scratch.
- A failed job leaves the restore `Failed` and the cluster paused, like a physical restore.
- The type of a restore is resolved once. An untyped `backupSource` on S3 is logical if it has
  `@.json`.

**Options**

- User arguments come first, the script's own options last (mysqlsh keeps the last value).
  Overridable defaults are omitted when the user sets them.
- Refused, because they break consistency, the cluster or the restore: `consistent`,
  `skipConsistencyChecks`, `create_invisible_pks` compatibility, `createInvisiblePKs`, `skipBinlog`,
  `ignoreExistingObjects`, `updateGtidSet`, `progressFile`, `resetProgress`, `dryRun`, `loadDdl`,
  `loadData`, `loadIndexes`, trigger filters that would lose triggers, and every storage,
  credential and password option.
- The password reaches mysqlsh with `--passwords-from-stdin`.

## Known limitations

- S3 only; HTTPS endpoints, CA bundles, IAM roles and real AWS S3 are untested.
- A restore takes the whole cluster down, including SST of every other node: about 5 minutes for
  161 MB in testing. Partial restores too.
- `pxc-0`'s volume must hold the existing data plus the restored data.
- A failed restore leaves the cluster paused with the dumped objects dropped or partly loaded.
  Re-running the restore fixes it.
- The restore is not in the binary logs: cross-site replicas need re-seeding, and PITR needs a new
  physical backup.
- Tables without a primary key cannot be restored (refused before anything is dropped).
- A long query or DDL on the dumped node during a backup can stall writes on the whole cluster
