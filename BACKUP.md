# Backup

Backups, to a folder or to S3 and what speaks like it, such as R2: the plan, the choices made, and how far it is. Nothing here works until its step is checked. It reads the databases the same way as the copy for a new node, of step 9 of [CLUSTER.md](CLUSTER.md).

## Goal

A copy outside the machines that run the databases, at most a minute behind, that can go back to any moment in the last weeks. A cluster does not replace it: a `DELETE` without `WHERE` reaches both nodes at once.

Turning it on, and starting from it, take one argument each:

```sh
firecrest data --backup /mnt/disk/firecrest              # a folder
firecrest data --backup s3://bucket/firecrest            # S3, or R2 with its endpoint in the environment
firecrest new-data --restore s3://bucket/firecrest       # everything there is
firecrest new-data --restore s3://bucket/firecrest --until '2027-01-01 14:30:00'
```

Both destinations can be given at once.

## What is kept

```text
HISTORY/data/FROM-FORMAT/DATABASE-PART-SUM     the pages of each database, 8 MB at a time
HISTORY/full/FROM-TO-SUM-AT-FORMAT-PROGRAM     what a full backup has; written last
HISTORY/log/FIRST-LAST-BEFORE-AFTER            the log, in order, 16 MB at most in each piece
HISTORY/checked/WHEN-TO-SUM                    --verify restored the full backup that ends at TO
```

- **Full**: once a week, and when the log since the last one is larger than the databases, and than 64 MB. It is the same copy a joining node gets, taken while the server works. Without its file in `full/` it does not count.
- **Log**: what was committed since the last time, every minute, or sooner with 16 MB. Only commits that are confirmed, so never one that a new leader drops.
- **Names say the contents** and are never written twice with others. Two nodes that do the same backup at once do no harm.
- **Encrypted** before leaving the machine, with a key that is not kept with the backup. Without the key there is no restore, so it has to be stored somewhere else too.

## Who does it

One node: the first follower in `in_sync`, or the leader when there is none. Nodes have the same log, so whoever takes over goes on from the last name in the destination. Two separate backups would only cost twice.

A person turns backups on in the leader. It sends `backup.txt`, with the key, to the other nodes, over the same connection as the log, which is encrypted. So each node has the key, and only the leader takes `--backup`, `--backup off` and `--key-stored`.

The other nodes look at the destination as often as the one that makes the backup. So each keeps its own log until it is there, and `sys_backups` in the leader says how things are, whoever does the work. When nothing came for more than three times that long, or a full backup is a day late, a node that is not the one that should do it does it: that one may not reach the destination. `sys_alerts` in the leader says so when it is the leader that does, and it ends by itself when the right one writes again.

Nobody has to agree on who does it, because two at once do no harm. Each has only confirmed entries, so both write the same past, in pieces that may overlap, and the marks join them. The cost is some files twice. A node that follows may see pieces beyond what it knows to be confirmed: it waits, and begins nothing. Only a node with another past begins another history: after a promotion by hand, when the old leader had confirmed something alone, there are two, each one whole. A node that comes back then goes on in the one of the cluster that it joined. The same when a node begins the first history and dies, or is only slow, before it sends anything: the other cannot know of it and begins one too. Whoever finds that another went further goes on there.

A node that stops following, and does not lead yet, makes no full backup: until it opened everything it cannot tell a database that is not open from one that was dropped. What it was copying goes on when it leads.

The log of the server is not removed before it is in the backup, up to the limit that also holds for a node that is away. Past that limit the server goes on, says that the backup has a gap, and makes a new full one.

`sys_backups` shows the last full backup, the last commit in it and the last error, for an alert from outside. Backups and restores are also in `sys_events`, and `sys_alerts` says when there is no backup outside, or when it fails or is late. The server works all the same. Both come with [CLUSTER.md](CLUSTER.md).

## Restoring

1. The folder must be empty, or hold a restore that stopped, which goes on. It never writes over databases.
2. Takes the newest full backup before the moment asked, checks it, and repeats the log until there. A missing or damaged piece stops it and says up to which moment it can go.
3. Becomes a new history, with a new name, in a server without a cluster. So it never adds to the backup it came from, nor is taken for a node of the old cluster. Other nodes join it as always.

## Testing

The same log over the same full backup gives the same files, byte by byte. So a full backup, with the log up to the next one, has to become the next one. `firecrest FOLDER --verify PLACE` restores the full backup before the newest one into an empty folder and goes through all the log. At the entry where the newest one has each database, it compares the two, byte by byte. A database that was there when the log of the newest one begins has to be in it, unless it was dropped. It also reads every file of the newest one, and every page of what came out at the end. If anything differs, is missing or is damaged, it ends with an error. If not, it leaves a mark in the place, and `sys_backups` shows when that was. The folder is empty again at the end, and needs room for the databases and their indexes.

Older full backups than those two, and the log before them, are not read again. Each was the newest once.

It should run on a machine of its own, on a schedule, that is on only for that. It has the key and reads all the data, so it must be a place trusted with them. What watches it has to complain also when it did not run.

## Removing old ones

Only Firecrest removes, once a day, and only files with the names that it writes. Any moment of the last 35 days can come back: so everything stays from the newest full backup that is older than that. Everything also stays from the last full backup that passed `--verify`, and that still has all its files and its log. Until one did, nothing is removed, and `sys_alerts` says so. It also does when what was verified last is older than the 35 days, because then it holds everything after it.

The list of a full backup goes first, then the files that only it needs, and then the log, from its beginning. So when this stops in the middle, what is left can be restored like before, and the next time it goes on.

`old` in `backup.txt` is the 35 days, in seconds, and 0 removes nothing.

A history that another server wrote with the same key goes away when it ended before the 35 days, and the one of now has a full backup from before that. Until then, and while another server still writes there, it is treated like the own one. One in a format that this version does not read stays, and a person has to remove it.

A rule of the bucket that deletes by age is dangerous: if backups stop, it goes on until the last good one is gone.

The credential of the servers should not be able to delete or replace, or the bucket should lock objects for some days. Then whoever breaks into a server cannot destroy the backups. A server that may not remove says so in `sys_alerts` and goes on making backups. Then something else has to remove the old ones: for example, a credential that only another machine has. Say it with `old 0`.

## Choices made

- **Turning it on** is a command that ends, like `--token`: `firecrest data --backup PLACE`. It leaves `backup.txt` in the folder, which only its owner can read, and the server notices, running or not. It says all the places there are from then on, two at most, and `--backup off` ends the backups. `every`, `full`, `old` and `keep` in that file are how many seconds the log waits, how many seconds later there is another full backup, for how many seconds old ones stay, and how many megabytes of it stay for a place that is away, in a server without a cluster.
- **The key** is made by the first `--backup` and shown there, once. The server only keeps it in `backup.txt`. `FIRECREST_BACKUP_KEY`, or a file with `--key-file`, gives one that exists. An alert stays until a person says that it is stored in another place, with `--key-stored`. The last part of the name of each history tells which key it is of, without saying anything about the key.
- **How a file is sealed.** AES-256-GCM, with a key for each file that comes from the key of the backups, the whole name of the file, and its header. The name and the header have checksums of the contents that only the owner of the key can make. So a key never seals two different things, no number used once has to be remembered, and a file that is cut, changed, renamed, or taken from another place, backup or history does not open.
- **Packed first**, with the zstd of the standard library of Blood, because what is encrypted does not get smaller any more. The header says how, and how much comes out. Nothing is unpacked before it is known to be as it was written, and never to more than it may be: 8 MB for a part of a data file. Each file is unpacked again before it leaves, and when that does not give the same, or is not smaller, it goes as it is. What comes out of a part is also compared with its checksum in the full backup.
- **Indexes do not go.** `NAME.idx` has nothing that the data does not, so a restore makes them again, and `sys_events` says how long it took for each database. Their definitions are in the data.
- **How pieces hang together.** A full backup lists the checksum of each of its parts, in order. Each entry of the log has a mark made from its bytes and the mark of the entry before, and the name of a piece has the marks at both of its ends. So a missing piece is a hole that the names already show, and pieces of two different pasts never fit.
- **Who can read the place** sees the names of the databases, sizes and times, and not the data. Who can write there can remove files, or put old ones back. A restore notices anything that is missing in the middle. It also notices that the last pieces of the log were removed when a full backup or a mark of `--verify` says that the log went further, and says until when it can go. When those were removed too, or when there was none after the last pieces, it cannot know: nothing in a place can prove that nothing is missing at its end. So compare the moment that it says with `sys_backups`, while there is still a server, or with what people remember.
- **Never two pasts in one history.** Before it writes, a server looks at what came after its last piece. Pieces of another server have to agree with its own log, by the marks, and then it goes on after them. If they do not, if the log does not have what is needed to compare, or if its last piece is gone, it begins a new history, with a full backup, and leaves the other as it is. The same when its own log does not have the last entry that it sent, which it checks when it starts. So do a leader that confirmed alone, a folder that was put back from an old copy, and a copy of it that runs somewhere else. Two servers that write at exactly the same moment can both leave a piece in the same history. The marks keep those apart too, and both begin a new history when they look again.
- **A hole** is the same: when the place was away for so long that the log passed its limit, the entries that it lacks are gone, `sys_events` says which, and a new history begins.
- **Large databases** go in files of 8 MB, so nothing needs the multipart of S3, and little memory is used. A full backup that stops goes on under the same name: the files that are there, and would be the same, are not sent again. The databases are read again, because their files changed.
- **An entry** of the log is never cut, so a commit of more than 16 MB makes a piece as large as it is.
- **A folder** has to have `firecrest-backups.txt`, which `--backup` leaves there. So when its disk is not there the server does not write in the folder below it. There is an alert when it is on the same disk as the databases.
- **`CREATE DATABASE ... FROM`** sends the file through the log while there are backups, as in a cluster.
- **A restore** works in `restore/`, in a folder that was empty. It brings the data files of the newest full backup that is whole at the moment asked, and goes after it through the log as a node that follows a leader does, so there is no second way of doing what the log says. Every piece has to open, have the entries that its name says, and follow from the one before. Stopped at any point, the same command goes on. Parts that are there are checked and not brought again. A server refuses the folder until the restore ends.
- **The moment** of `--until` is in UTC and is part of what comes back. The entries are taken in their order until the first one that is later, so also when the clock of the server went back, nothing comes without what was before it.
- **What is missing or damaged** in the log stops the restore, unless it is after the moment asked, and the message says until when it can go. It never goes around a hole by itself. For a damaged full backup it does, with the one before it and more of the log, and says so.
- **Which history**: of those made with the key, the one that gets closest to the moment, and of two that get there, the newest. It names the others, and `--history` chooses.
- **What comes back is a new server**, alone and without backups, with a log that begins after the last entry restored. Since it has no entry of the past, it can neither join the old cluster nor go on with the old history, and its first backup begins another.
- **Versions.** The format of the backups is a number that goes up when anything in them changes, and a program reads its own and the one before. The name of each full backup says its format and the version of the program that made it, so a restore knows before it writes anything, also without reading the file. It refuses one of another format, and says which version made it. Restore with that version, and then update one version at a time. A piece of the log in a later format is found only when its turn comes, and stops the restore in the same way. Format 10 began anew, and is the first one that it reads.
- **After an update** that changes the format, the server makes a full backup at once, in the same history. **The older ones that are kept still need a program that reads them**: the version that made them, or the one after it. So keep those programs for as long as the backups. Between the update and the new full backup, the log of both versions is needed, and only the new program reads both.
- **Commits** go first: while clients write, a full backup rests three times as long as it works.

## With a real bucket

- **What it asks** is only `PutObject`, `GetObject`, `ListObjectsV2` and, for old backups, `DeleteObject`, with the signature version 4 and the bucket in the path. Who asks needs `s3:PutObject`, `s3:GetObject`, for the bucket `s3:ListBucket`, and `s3:DeleteObject` if the server is to remove the old ones. In a bucket with versions, what is removed still takes room until a rule ends the old versions. Use a bucket for the backups only, and credentials that reach nothing else. They go from the environment of `--backup` to `backup.txt`, next to the key. Temporary credentials, with `AWS_SESSION_TOKEN`, are only for `--restore`.
- **R2** has the address `https://ACCOUNT.r2.cloudflarestorage.com` in `AWS_ENDPOINT_URL`, and its region is `auto`, which is used when there is none. Its documentation says that it takes `start-after`, `delimiter` and `Content-MD5`, and that it has no Object Lock in this API.
- **Every file goes with its `Content-MD5`**, because AWS refuses files without a checksum in a bucket with Object Lock.
- **Directory buckets** of S3 Express do not work: they have no `start-after`, no order, and no bucket in the path.
- **A request** is made four times before it counts as a failure. After that the server waits for a second, and then twice as long each time, up to a minute.

This was only tried with the server of the tests, which was written from the same documentation. Before trusting a real bucket, try there:

1. `--backup`, `sys_backups` after some minutes, and `--restore` into an empty folder, with S3 and with R2. This checks the signature, the certificates and the lists.
2. A wrong secret, a bucket that does not exist, another region, and the clock of the machine wrong by 20 minutes: `sys_alerts` has to say what is wrong.
3. More than 1000 files in one folder of a history, so that the list comes in parts with a real token.
4. A full backup of some gigabytes over the real line, with the network going away in the middle.
5. `--verify`, and then a removal with `old` at some minutes. Credentials that cannot remove, and a bucket with Object Lock or versions.
6. How many requests are made in a day, and what they cost. An idle server makes one a minute; one that is written to makes three.

## Steps

- [x] B1. **Full and log to a folder**, and `sys_backups`.
- [x] B2. **`--restore`** from a folder, also `--until`, and going on after a `kill -9`.
- [x] B3. **S3 and R2**: the same over HTTPS, tested against a server of the tests that checks the signatures, and fails, answers late, cuts, loses answers and damages data. Never tried with a real bucket: see below.
- [x] B4. **`--verify`** and removing old ones.
- [x] B5. **In the cluster**: the follower does it, and goes on after a takeover. In the lab, a button that loses every machine and starts again from the backup.

Step 2 of the cluster prepares for this: each commit in the log says when it happened, and a closed segment never changes.
