# Backup

The plan for backups, to a folder or to S3 and what speaks like it, such as R2. Nothing here works until its step is checked. It comes after step 9 of [CLUSTER.md](CLUSTER.md), whose copy of the databases it uses.

## Goal

A copy outside the machines that run the databases, at most a minute behind, that can go back to any moment in the last weeks. A cluster does not replace it: a `DELETE` without `WHERE` reaches both nodes at once.

Turning it on, and starting from it, take one argument each:

```sh
minidb data --backup /mnt/disk/minidb              # a folder
minidb data --backup s3://bucket/minidb            # S3, or R2 with its endpoint in the environment
minidb new-data --restore s3://bucket/minidb       # everything there is
minidb new-data --restore s3://bucket/minidb --until '2027-01-01 14:30:00'
```

Both destinations can be given at once.

## What is kept

```text
HISTORY/full/INDEX/DATABASE.db    every database as of a checkpoint
HISTORY/full/INDEX/manifest       sizes, checksums, index of each database, version; written last
HISTORY/log/FIRST-LAST            the log in between, in order
```

- **Full**: once a week, and when the log has grown more than the databases. It is the same copy a joining node gets, taken while the server works. Without its manifest it does not count.
- **Log**: what was committed since the last time, every minute, or sooner with 16 MB. Only commits that are confirmed, so never one that a new leader drops.
- **Names say the contents** and are never written twice. Two nodes that do the same backup at once do no harm.
- **Encrypted** before leaving the machine, with a key that is not kept with the backup. Without the key there is no restore, so it has to be stored somewhere else too.

## Who does it

One node: a follower in `in_sync`, or the leader when there is none. Nodes have the same log, so whoever takes over goes on from the last name in the destination. Two separate backups would only cost twice.

The log of the server is not removed before it is in the backup, up to the limit that also holds for a node that is away. Past that limit the server goes on, says that the backup has a gap, and makes a new full one.

`sys_backups` shows the last full backup, the last commit in it and the last error, for an alert from outside. Backups and restores are also in `sys_events`, and `sys_alerts` says when there is no backup outside, or when it fails or is late. The server works all the same. Both come with [CLUSTER.md](CLUSTER.md).

## Restoring

1. The folder must be empty, or hold a restore that stopped, which goes on. It never writes over databases.
2. Takes the newest full backup before the moment asked, checks it, and repeats the log until there. A missing or damaged piece stops it and says up to which moment it can go.
3. Becomes a new history, with a new name, in a server without a cluster. So it never adds to the backup it came from, nor is taken for a node of the old cluster. Other nodes join it as always.

## Testing

The same log over the same full backup gives the same files, byte by byte. So a full backup, with the log up to the next one, has to become the next one. `minidb FOLDER --verify DESTINATION` restores to a temporary folder, makes that comparison, reads every page and ends with an error if anything differs.

It should run on a machine of its own, on a schedule, that is on only for that. It has the key and reads all the data, so it must be a place trusted with them. What watches it has to complain also when it did not run.

## Removing old ones

Only minidb removes, and never the last full backup that passed `--verify`, nor the log after it. Kept by default: 35 days. A rule of the bucket that deletes by age is dangerous: if backups stop, it goes on until the last good one is gone.

The credential of the servers should not be able to delete or replace, or the bucket should lock objects for some days. Then whoever breaks into a server cannot destroy the backups.

## Steps

- [ ] B1. **Full and log to a folder**, and `sys_backups`.
- [ ] B2. **`--restore`** from a folder, also `--until`, and going on after a `kill -9`.
- [ ] B3. **S3 and R2**: the same over HTTPS, tested against a server of the lab that fails and answers late.
- [ ] B4. **`--verify`** and removing old ones.
- [ ] B5. **In the cluster**: the follower does it, and goes on after a takeover. In the lab, a button that loses every machine and starts again from the backup.

Step 2 of the cluster prepares for this: each commit in the log says when it happened, and a closed segment never changes.
