# Cluster

The plan for running minidb on two or more nodes, and how far it is. Nothing here works until its step is checked.

## Goal

Two machines, each with the application and minidb, and a tiny arbiter outside both. Losing one machine loses no confirmed commit, and the other goes on. A node can leave, be updated and come back while the cluster serves.

## How it works

- **One leader.** The others receive its log. An application talks to the node on its own machine; a node that does not lead passes the whole connection, reads too, to the one that does.
- **State.** The arbiter keeps one small object: `epoch`, `leader`, `members`, `in_sync`, `format`. It changes only by compare and swap on the epoch, so of two nodes that try, one wins. It holds no data of the databases.
- **Commit.** A commit is confirmed when it is on the disk of every node in `in_sync`. The arbiter takes no part, and can be away while nothing changes.
- **A follower fails.** The leader first takes it out of `in_sync` in the arbiter, and only then confirms commits without it.
- **The leader fails.** A node in `in_sync` waits until the leader's lease is over and then swaps itself in, with a new epoch. A node out of `in_sync` never does, because it may lack commits.
- **Lease.** The leader answers clients, reads included, only while every other node in `in_sync` confirmed it a moment ago, or while it is alone there. A node that confirms a leader promises not to replace it for that long. Clocks only measure durations.
- **Old leader.** Nodes refuse messages of an older epoch. A leader that lost its place ends its clients, drops what was not confirmed and follows the new one.
- **Uncertain swap.** When the arbiter does not answer, the swap may have happened, or may still happen much later. The node asks for a change on the same epoch again until an answer says what the epoch became, because reading the old one proves nothing. Until then the leader needs the disks and the leases that both outcomes need.
- **Uncertain commit.** When a connection ends during `COMMIT`, the client cannot know whether it happened, as in any database.
- **Joining and coming back.** From the log, when the leader still has it. If not, the leader sends each data file over the network while it works: the file only changes at a checkpoint, and a page that is about to be overwritten before it was sent is kept aside. Then the log since that checkpoint. Only then does the node enter `in_sync`.
- **Keeping the log.** The leader keeps the log until every member has it, up to a limit by size: 10 GB, or what the configuration says. A node that was away for longer than that gets a full copy.
- **Link.** Nodes prove that they know a shared key, and everything between them is encrypted.

With one node left there is one copy, until the other is back.

A cluster is not a backup. The plan for those is in [BACKUP.md](BACKUP.md), and comes after step 9.

A server without a cluster needs no arbiter and no configuration, and runs the same code as a cluster of one.

## Starting

One command per node, and the nodes work out the rest:

```sh
minidb data                            # a server alone, as always
minidb data --token                    # asks the server of this folder for a token
MINIDB_JOIN=TOKEN minidb data2         # on the second machine: makes the cluster
```

- **The token** has the address of the node and the shared key. It is a secret, and only shown when asked for. `--join TOKEN` works too, but arguments show in the list of processes, so it is also read from the environment or from a file, with `--join-file`.
- **The node that joins** learns the members, the arbiter, the versions and the databases from the other. From then on `minidb data2` is enough, because the folder remembers its cluster.
- **Its folder** has to be empty or already belong to that cluster. Any other is refused and left as it was. Two different sets of data are never merged.
- The first node leads at the beginning.
- **The arbiter** is given once, to one node, with its address and credential. The others get it through the cluster. `minidb data --arbiter https://ADDRESS#KEY`, or `--arbiter-file FILE`, in the folder of the node that leads.

## Without an arbiter

Every commit is still copied, but the roles are fixed. A follower never takes over by itself: it cannot tell a leader that died from one it does not reach. For the same reason the leader may go on alone when the follower fails. It writes down on its own disk that it did, before the first commit that the follower lacks.

Promoting a follower by hand is possible, and warns of two things:

- **Commits may be lost.** The leader may have gone on alone, and only its disk says so. A follower cannot prove that it was up to date, except when the leader itself handed over.
- **The old leader must not come back on its own.** If it starts where it does not reach the others, it would serve too. Where it does reach them, the newer epoch wins and it follows.

The simulator of step 5 confirms that without an arbiter only the leader changes anything, and that after promotions by hand the newest one wins when the nodes reach each other.

## Knowing what happened, and what is missing

- **`sys_events`**: each node writes every decision to a file of its own, limited in size: time, node, epoch, what, and why. Changes of leader and of `in_sync`, swaps in the arbiter and their answers, nodes that join or are refused, copies, updates of format, backups and restores. Never a secret. The timeline of the lab reads it.
- **`sys_alerts`**: what is wrong or missing now. Each also goes to the error output when it appears and when it ends. At least: a cluster without an arbiter, a node out of `in_sync`, only one copy, the log near its limit, no backup outside, a backup that fails or is late. None of them stops the server, and a server alone also says that it has no backup. Until there are backups, it says that this version cannot make them.

## Choices made

- **The log** is `FOLDER/log/`, in segments of 16 MB named after their first entry. Every database of the server writes to it, so its numbers are of the server, and one of them says exactly how far a node is. The epoch is 0 until there is a cluster.
- **Saving.** A database saves itself after 16 MB of its own commits, and the ones that changed little are saved when the log passes 64 MB. A database that cannot be read keeps its part of the log, and so all that comes after it, until its file is good again or it is dropped.
- **Damage** at the end of the last segment is a write that a crash cut, and no one was told of it. Anywhere else, the server does not start, because a commit would be missing.
- **A failed write** to the log stops every write until the server starts again. Reads go on in the databases that are open.
- **Moving from a log per database** happens when the server first opens the folder. `log/` only gets its first segment when all the databases are saved, so a crash in the middle starts over. From then on the version before refuses the files, instead of missing commits. To be able to go back, copy the folder first, with the server stopped.
- **`sys_events` and `sys_alerts`** are in every database. The first is `events.txt` in the folder, plain lines that can also be read with the server stopped; at 1 MB it becomes `events.1.txt`. It also has when each alert began and ended. An alert about the log comes at 256 MB until there are members that keep it.
- **Who leads starts again.** A node that loses the lead writes that down and starts its own program again, in the same process and at the same port. So nothing of before is left: no client, no commit without an answer, no page in memory. Its clients are cut off, and an unanswered commit is as uncertain as in any crash. If the program was replaced meanwhile, the new one starts. If it cannot start, the process ends with 1, and whoever watches over it has to start it. A follower that begins to lead does not start again. On macOS a write of the old program can still be on its way when the new one begins, so each file is locked through the descriptor that writes it, and the new one waits up to 3 seconds for the locks and the port.
- **Reading needs the lease.** A statement waits up to 5 seconds for it and is then refused with `57P03`. `sys_nodes`, `sys_events` and `sys_alerts` always answer. So with the arbiter away and the other node dead, the leader answers nothing until one of them is back.
- **A machine that slept** has one clock that stopped and one that did not. When the two differ by more than 0.3 seconds, the leader throws away what the others said before, and asks again. A virtual machine whose clocks both stop and are not corrected cannot notice. Then it could answer reads that are old for less than 3 seconds. It could not confirm a commit, which needs the other disk.
- **Handing over** waits until the databases of the other are nearly at the end of its log, because after a start they still go through it, and a leader serves no one before that. Then it stops new commits, waits until the other has everything and answered after that, and then changes the leader. It is tried for 12 seconds, so that a node that is catching up can take it. The order is a file in the folder, `order.txt`, and is good only for that time.
- **Promoting by hand** leaves the cluster without an arbiter, because the old one did not accept it. Give it one again afterwards, the same or another. It also works on the node that leads, which is how a lost arbiter is replaced.
- **What a node confirmed alone is never cut.** It writes down up to which entry that was. If another node was promoted without those entries, the old leader does not follow: it gets a full copy, and what it had stays in a folder aside.
- **Nobody takes over from a leader of the version before**, because it would not stop in time. A node knows from the link whether its leader can.
- **The link** seals each message with ChaCha20-Poly1305, with keys made by HKDF from the shared key and a random number of each side. There is no certificate to renew. Who copies the key can also read traffic recorded before, so the key is as secret as the data.
- **`cluster.txt`** in the folder is what a node knows of its cluster: who it is, the key, the epoch, the leader, and each member with its address and whether it is in sync. Only its owner can read it, and it is replaced as a whole. Without it a server is alone. Since format 2 it also has what the decisions need after a crash, and since format 3 what taking over needs. The version before refuses it: to go back, copy the folder first. `keep` is how many megabytes of log to keep for a node that is away, 10240 unless changed there, in the one that leads and with the server stopped.
- **The address** of a node is the only one the machine has in a network, with port 7433, or what `--token ADDRESS` and `--address ADDRESS` say. Every node has to be reachable there. The followers call the leader, and the leader calls a member that is not connected, in case that one thinks that it leads too.
- **Waiting for a follower.** One that says nothing for 1.5 seconds, connected or not, is left behind. Until then commits wait, and then go on without it. A single commit so large that it takes longer than that to reach the other disk has the same effect, and the node comes back by itself. An entry that is only on the leader is seen by no one.
- **Catching up under load.** With commits that never stop, and a disk that is farther than one takes, a node would always be a little behind. So when little is missing and the node could be in sync, new commits wait for a moment, 0.5 seconds at most and not again for 2 seconds.
- **Going on from where two logs part.** Each start of the leader gives its entries a new number, the epoch of the cluster and a count of the starts. Two logs with the same number, epoch and checksum in an entry are the same up to it, so a node says its last one, and goes back until both agree. What it has after that was never confirmed, and is cut. If its data files already have some of it, it refuses and says so, because that was confirmed: the leader was put back from an old copy of its folder. Do not do that while another node has more.
- **What a follower does.** It writes the entries, answers, and makes the same changes in its databases when they are confirmed. It goes over them again after a crash, and a page that already has one is left as it is. A database that is damaged there stops alone, and the log keeps what it lacks.
- **A full copy** is for a node that the log cannot bring up to date: the log of the leader does not go back to where that node is, a database in it began as a copy of a file, or the node has commits that the leader never had. The data files go through the link as they were at one moment for each, with the log since before the first of them. So nothing waits: when a checkpoint is about to change a page that was not sent yet, the page of before goes first to `shelf.pages`, in the folder of the leader. There is one copy at a time. While clients write it rests three times as long as it works, so that it takes longer and takes less from the commits; with no one writing it goes as fast as it can. Indexes do not go, because the node makes its own when it opens.
- **Until all of a copy is there, nothing changes** in the node that gets it. It goes to `copy/` and, if it is cut, begins again. Only when it is whole, and on the disk, the node starts its program again and puts it in place. What the node had goes to `before-ENTRY/` in its folder, which is a folder that a server alone can open. Nobody removes it but a person, and until then there is an alert. So a copy takes the room of the databases twice, or three times in a node that had some. The leader also needs room for the pages that change meanwhile, at most the size of its largest database; if its disk fills, the copy ends and gives that room back.
- **A copy that fails**, as when the disk is full, is removed at once, and an alert says why. The next try comes after 3 seconds, then 6, and so on up to a minute.
- **`CREATE DATABASE ... FROM` in a cluster** sends the file through the log, 1 MB at a time, so that every node has it. It needs every node connected, and able to read those entries.
- **Leaving.** `--drain NODE`, in the folder of the one that leads, goes on without a node before it stops, so that no commit waits for it. It counts again when it connects again. `--remove NODE` also takes it out of the cluster. It is then refused, also when another has its number, and keeps its files.
- **Times.** The leader asks each node every 0.2 s. One that is silent for 1.5 s is left behind. The lease is 3 s from when the question was sent, and the promise 4 s from when it came, which leaves room for clocks that run at different speeds. So another node takes over some 4 to 5 seconds after the leader fails.
- **A new leader waits for its own promise** before it confirms or serves anything, and remembers on its disk that it has to, in case it stops meanwhile. It was the swap that came late, after the node had promised again, that showed this in the simulator.
- **A node that enters `in_sync`** is written down as needed on the disk of the leader before the arbiter is asked, and the arbiter has to have answered a moment before. Otherwise a leader that starts again could think that it is alone while the other takes over.
- **Setting the arbiter later.** The leader puts the state there first, and the others only hear of it with that state. Nothing else changes what it has until then.
- **Epochs** count the changes. A promotion by hand jumps ahead of all that the old leader may have done alone, and includes the number of the node, so that two promotions are never equal.
- **The simulator** runs the same `decide.blood` as the nodes: `blood build minidb.sim.main -o sim --release && ./sim 1 3000` tries 12,000 runs of 100 seconds in some 90 seconds of this machine. `blood test` tries 240.
- **Clients of a follower.** Their bytes go through the link, encrypted and not looked at, to the server of the node that leads. So an application always uses `127.0.0.1`, and the limit of clients is that of the leader, whichever node they called. A statement takes some 0.06 ms more, besides the network. Without a leader, a new client waits up to 5 seconds for one and is then refused with `57P03`, and told which node should lead. When the leader changes, those connected through it are cut off, as its own are. A passed client is never passed again.
- **A connection that says nothing** is not a client that left. Each side of a passed one says every second that it is there, and ends it after 4 seconds without a word. So a machine that lost its power leaves no transaction open on the leader.
- **Giving the arbiter** leaves `arbiter.txt` in the folder, also with the server stopped. The server removes it when the arbiter has the state and the cluster has the arbiter. Another arbiter in place of a lost one needs promoting by hand first.
- **Questions to the arbiter** go one at a time and wait 2 seconds. With nothing to change each node asks every 30 seconds, only to know that it could. After 5 seconds without an answer there is an alert. There is another when the arbiter knows less than the node, as if it had been put back from a copy: then it accepts nothing, which is safe, and a node that fails stops the commits.
- **Trust.** The certificate has to be good for the system, or for the authority in the file that `SSL_CERT_FILE` names. Without HTTPS only `127.0.0.1` is accepted, for the tests.
- **A program that cannot take over** is refused in a cluster that has an arbiter, and is told to update. So update the follower first. Without an arbiter both versions work together.
- **The arbiter speaks HTTPS**, and there is a client in Blood: the package `http`, with the TLS 1.3 of AWS-LC, in C. The library comes built, checked by its hash, and makes the program 2.5 MB larger. The authors of the package say that it was not audited. So nothing will depend on it alone: requests and answers of the arbiter are also signed with HMAC-SHA256, with a key that both know and a number that is used once. Whoever could break the TLS would read who leads, and could delay or drop messages, but not invent an answer.

## Updating without stopping

1. In the folder of the one that leads, `minidb FOLDER --drain NODE`. Stop the other, replace its program, start it, and wait until `sys_nodes` says `in sync`.
2. Replace the program of the one that leads, while it runs. Move the new file over the old one, and do not write into it.
3. `minidb FOLDER --hand-over`. Clients reconnect, and the one that led starts again by itself, with the new program. Whoever wants it to lead again hands over once more.

`minidb --version` says what a file is, and `started` in `sys_events` what runs. A leader of before step 9 has no `--drain`; without it, stopping the other holds the commits for a moment. The lab does all this in `update.txt`, with two nodes of an earlier commit, built from the history of the repository, that go to this version while clients move money. `go test` does it from three commits. Commits stopped for at most 0.23 seconds in six runs, on one Mac.

So that this is always possible, every step below obeys:

- The program opens the files of the version before it, also after a `kill -9`, and a test does that with the binary of the last commit.
- Nodes say their versions when they connect. Versions next to each other work together.
- A new format of the log or of the messages is only used when every member understands it, which is what `format` in the state says.
- The commit says whether the version before can open the files again.

## Measured

With `bench cluster 1000` on 2027-01-01, on one Mac with other programs running. Both nodes share its disk and there is no network between them, so two machines will be different. Two of them were not measured yet.

| `INSERT` of one row | 1 client | 16 clients |
|---|---:|---:|
| A server alone | 373/s | 2,706/s |
| Two nodes | 216/s | 1,572/s |
| Two nodes, by the one that follows | 227/s | 2,112/s |
| Two nodes and an arbiter | 189/s | 2,444/s |

The numbers of two nodes vary by a third from one run to the next.

| The longest time without a commit, in 10 times, with 16 clients | half | worst |
|---|---:|---:|
| Handing over | 0.16 s | 0.26 s |
| The one that follows is left out and killed | 0.01 s | 0.01 s |
| The one that follows is killed | 1.54 s | 1.55 s |
| The one that leads is killed | 4.09 s | 4.12 s |

A node that joined got 1,000 MB in 13 seconds, and was in sync 1.5 seconds later. Meanwhile commits went from 3,652 to 2,801 a second, and never stopped for more than 0.02 seconds.

`go run . -random 40m -seed 4000` in `lab/` did 41 runs, in which nodes were killed, paused, updated, removed and joined, and the arbiter went away, while clients moved money. All 1,310,706 confirmed transfers were there in the end, and on the disk of each node. With a fault planted, a leader that confirms without the other disk, it stopped in the first run. Before, a run in which everything was left to chance did not find that fault in some seven minutes, so now it often makes the leader go while the other lacks commits. It does not try a power failure, a slow network, or a disk that returns other bytes than it was given.

## Steps

Each is a commit, or a few, that could go to production.

- [x] 1. **Lab.** `lab/`, a Go program that runs real servers on this machine and serves a page to watch them: start, kill, pause and resume a node, run a load, see a timeline, and check all the time that no confirmed transfer is lost and that the total never changes. Scenarios are text files, recorded from the page or written by hand, that also run under `go test`. It starts with one node and grows with each step.
- [x] 2. **One log for the server**, in segments, with the epoch and the time in each record, instead of one per database. A closed segment never changes. Opens the logs of the version before.
- [x] 3. **Link between nodes**: key, encryption, versions. With it come `sys_events` and `sys_alerts`, which every later step adds to.
- [x] 4. **Replication** with fixed roles, as without an arbiter: `--token`, `--join`, a commit waits for both disks, and the leader goes on alone when the follower fails.
- [x] 5. **Decisions**, with an arbiter and without, as code without network, disk or clock, tested by a simulator that loses, delays and repeats messages, stops nodes, and has an arbiter that fails or answers without certainty. Any failure replays from its seed, in the page of the lab.
- [x] 6. **Arbiter**: a Cloudflare Durable Object in `arbiter/`, run here with `wrangler dev`, and a stand-in inside the lab for the tests. Given to one node, known by all. A follower that fails leaves `in_sync`, and comes back through the log.
- [x] 7. **Taking over**: lease, new leader, old leader that returns, handing over on purpose, and promoting by hand.
- [x] 8. **Passing connections** to the leader.
- [x] 9. **Nodes that come and go**, with the copy over the network.
- [x] 10. **Updating without stopping**, as a scenario of the lab that goes from one version to the next under load.
- [x] 11. **Measuring** commits, takeover and joining, and a long random run of everything.
