package server

import (
	"fmt"
	"math/rand/v2"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"
)

// configured waits until a node has the same backup.txt as another.
func configured(t *testing.T, from, to *server) {
	t.Helper()
	for range 200 {
		a, _ := os.ReadFile(filepath.Join(from.folder, "backup.txt"))
		b, _ := os.ReadFile(filepath.Join(to.folder, "backup.txt"))
		if len(a) > 0 && string(a) == string(b) {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("the places of the backups did not arrive:\n%s", events(t, to.folder))
}

// elsewhere is the backup.txt of a node with a place that is not there, as when it cannot reach one that
// the others do.
func elsewhere(t *testing.T, s *server) []byte {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(s.folder, "backup.txt"))
	if err != nil {
		t.Fatal(err)
	}
	return regexp.MustCompile(`(?m)^to .*$`).ReplaceAll(b, []byte("to "+filepath.Join(t.TempDir(), "nowhere")))
}

// onlyHistory fails unless the place has one history, without a hole, and answers it.
func onlyHistory(t *testing.T, k keys, place string, nodes ...*server) string {
	t.Helper()
	all := histories(t, place)
	if len(all) != 1 {
		for _, s := range nodes {
			t.Log(events(t, s.folder))
		}
		t.Fatalf("histories: %v", all)
	}
	k.writtenLast(t, place, all[0])
	return all[0]
}

// The node that follows makes the backups, and whoever comes next goes on in the same history.
func TestBackupOfACluster(t *testing.T) {
	t.Parallel()
	a, b, _ := withArbiter(t)
	exec1(t, a, "main", "CREATE DATABASE x")
	exec1(t, a, "x", "CREATE TABLE t (id BIGINT PRIMARY KEY, x TEXT)", "INSERT INTO t VALUES (1, 'one')")
	place, k := backUp(t, a.folder)
	configured(t, a, b)
	for _, args := range [][]string{{"--backup", place}, {"--backup", "off"}, {"--key-stored"}} {
		if out, err := command(append([]string{b.folder}, args...)...); err == nil || !strings.Contains(out, "node 1") {
			t.Errorf("%v in the node that follows: %v %s", args, err, out)
		}
	}
	backedUp(t, a)
	happened(t, b.folder, "full backup")
	if strings.Contains(events(t, a.folder), "full backup") {
		t.Error("the one that leads made it too")
	}
	r := watched(t, a, b)
	r.goesOn()
	setting(t, a.folder, "full", "2")
	configured(t, a, b)
	// Databases come and go while the node that follows copies them.
	n := 1
	some := func(s *server) {
		t.Helper()
		for range 5 {
			n++
			exec1(t, s, "main", fmt.Sprintf("CREATE DATABASE d%d", n))
			exec1(t, s, fmt.Sprintf("d%d", n), "CREATE TABLE t (id INT PRIMARY KEY)", fmt.Sprintf("INSERT INTO t VALUES (%d)", n))
			exec1(t, s, "x", fmt.Sprintf("INSERT INTO t VALUES (%d, '%s')", n, strings.Repeat("z", 3000)))
			if n%3 == 0 {
				exec1(t, s, "main", fmt.Sprintf("DROP DATABASE d%d", n))
			}
			time.Sleep(200 * time.Millisecond)
		}
	}
	some(a)
	for range 2 {
		if out, err := command(a.folder, "--hand-over", "2"); err != nil {
			t.Fatalf("%v %s", err, out)
		}
		leadsNow(t, b, secondLeads)
		some(b)
		if out, err := command(b.folder, "--hand-over", "1"); err != nil {
			t.Fatalf("%v %s", err, out)
		}
		leadsNow(t, a, firstLeads)
		some(a)
	}
	onlyHistory(t, k, place, a, b)
	// The one that makes them dies, and the one that leads goes on.
	b.kill()
	nodes(t, a, "1 leader in sync;2 follower away")
	some(a)
	happened(t, a.folder, "goes on with")
	happened(t, a.folder, "full backup")
	b = restart(t, b)
	leadsNow(t, a, firstLeads)
	some(a)
	// Now the one that leads dies.
	r.end()
	backedUp(t, a)
	a.kill()
	nodes(t, b, "1 follower away;2 leader in sync")
	some(b)
	a = restart(t, a)
	leadsNow(t, b, secondLeads)
	some(b)
	setting(t, b.folder, "full", "1000000")
	backedUp(t, b)
	h := onlyHistory(t, k, place, a, b)
	t.Logf("%d full backups, %d pieces of the log", len(fullsOf(t, place, h)), len(names(t, filepath.Join(place, h, "log"))))
	// Every machine is lost.
	const all = "SELECT COUNT(*), MIN(id), MAX(id) FROM t"
	want := values(t, b.on(t, "x"), all)
	had := values(t, b.on(t, "main"), "SELECT name FROM sys_databases ORDER BY name")
	a.kill()
	b.kill()
	t.Log(verify(t, k, place))
	s := start(t, restore(t, k, place))
	if got := values(t, s.on(t, "x"), all); got != want {
		t.Errorf("%q and not %q", got, want)
	}
	if got := values(t, s.on(t, "main"), "SELECT name FROM sys_databases ORDER BY name"); got != had {
		t.Errorf("the databases are %q and not %q", got, had)
	}
	if got := values(t, s.on(t, fmt.Sprintf("d%d", n-n%3-1)), "SELECT id FROM t"); got != fmt.Sprint(n-n%3-1) {
		t.Error(got)
	}
}

// Any of the two dies at any moment, also in the middle of a full backup, and it is still one history,
// with all that was confirmed.
func TestBackupOfAClusterAfterKills(t *testing.T) {
	t.Parallel()
	a, b, _ := withArbiter(t)
	exec1(t, a, "main", "CREATE DATABASE x")
	exec1(t, a, "x", "CREATE TABLE big (id BIGINT PRIMARY KEY, x TEXT)")
	fill(t, a, 0, 12)
	place, k := backUp(t, a.folder)
	setting(t, a.folder, "full", "1")
	configured(t, a, b)
	// Until one of them sent something, each can begin a history without knowing of the other.
	backedUp(t, a)
	r := watched(t, a, b)
	both := func() bool {
		for _, s := range []*server{a, b} {
			if c := connected(s); c != nil {
				var n int
				err := c.QueryRow(ctx, "SELECT COUNT(*) FROM sys_nodes WHERE state = 'in sync'").Scan(&n)
				c.Close(ctx)
				if err == nil && n == 2 {
					return true
				}
			}
		}
		return false
	}
	for i := range 10 {
		for end := time.Now().Add(40 * time.Second); !both(); time.Sleep(50 * time.Millisecond) {
			if time.Now().After(end) {
				t.Fatalf("they are not in sync after kill %d\n%s\n\n%s", i, events(t, a.folder), events(t, b.folder))
			}
		}
		time.Sleep(time.Duration(rand.IntN(2000)) * time.Millisecond)
		dies := []**server{&a, &b}[rand.IntN(2)]
		(*dies).kill()
		time.Sleep(time.Duration(rand.IntN(2000)) * time.Millisecond)
		// Where the clients look for it.
		*dies = startAt(t, (*dies).folder, strings.TrimPrefix((*dies).addr, "127.0.0.1:"))
	}
	r.goesOn()
	r.end()
	sure := r.sure.Load()
	backedUp(t, a)
	h := onlyHistory(t, k, place, a, b)
	t.Logf("%d full backups, %d pieces of the log, %d commits", len(fullsOf(t, place, h)), len(names(t, filepath.Join(place, h, "log"))), sure)
	a.kill()
	b.kill()
	verify(t, k, place)
	s := start(t, restore(t, k, place))
	var n int64
	if err := s.on(t, "main").QueryRow(ctx, "SELECT n FROM register").Scan(&n); err != nil || n < sure {
		t.Errorf("%d and not %d: %v", n, sure, err)
	}
}

// When the node that has to make them cannot, the one that leads does, and says so, until it can.
func TestBackupWhenItsNodeCannot(t *testing.T) {
	t.Parallel()
	a, b := pair(t)
	m := a.on(t, "main")
	exec1(t, a, "main", "CREATE TABLE t (id INT PRIMARY KEY)")
	place, k := backUp(t, a.folder)
	configured(t, a, b)
	backedUp(t, a)
	file := filepath.Join(b.folder, "backup.txt")
	good, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	bad := elsewhere(t, b)
	change := func(text []byte) {
		t.Helper()
		if err := os.WriteFile(file+".x", text, 0o600); err != nil {
			t.Fatal(err)
		}
		os.Rename(file+".x", file)
	}
	change(bad)
	id := 0
	for round := range 2 {
		id++
		exec1(t, a, "main", fmt.Sprintf("INSERT INTO t VALUES (%d)", id))
		for range 200 {
			if strings.Count(events(t, a.folder), "\tbackup to "+place+" node: ") > round {
				break
			}
			time.Sleep(50 * time.Millisecond)
		}
		if got := values(t, m, "SELECT COUNT(*) FROM sys_alerts WHERE what LIKE '% node'"); got != "1" {
			t.Fatalf("it does not say so:\n%s", events(t, a.folder))
		}
		backedUp(t, a)
		change(good)
		for range 100 {
			id++
			exec1(t, a, "main", fmt.Sprintf("INSERT INTO t VALUES (%d)", id))
			if values(t, m, "SELECT COUNT(*) FROM sys_alerts WHERE what LIKE '% node'") == "0" {
				break
			}
			time.Sleep(200 * time.Millisecond)
		}
		alerts(t, m, "arbiter;backup key;backup to "+place+" disk")
		backedUp(t, a)
		change(bad)
	}
	change(good)
	onlyHistory(t, k, place, a, b)
	s := start(t, restore(t, k, place))
	if got := values(t, s.on(t, "main"), "SELECT COUNT(*) FROM t"); got != fmt.Sprint(id) {
		t.Errorf("%s rows and not %d", got, id)
	}
}

// What a node confirmed alone is in the backup, and then a person makes the other one lead without
// it: that is another past, in another history. The first node comes back and goes on in the new one.
func TestBackupAfterPromoting(t *testing.T) {
	t.Parallel()
	a, b := pair(t)
	exec1(t, a, "main", "CREATE TABLE t (id INT PRIMARY KEY)", "INSERT INTO t VALUES (1)")
	place, k := backUp(t, a.folder)
	configured(t, a, b)
	backedUp(t, a)
	b.kill()
	nodes(t, a, "1 leader in sync;2 follower away")
	exec1(t, a, "main", "INSERT INTO t VALUES (100)", "INSERT INTO t VALUES (101)")
	backedUp(t, a)
	first := onlyHistory(t, k, place, a, b)
	a.kill()
	b = restart(t, b)
	if out, err := command(b.folder, "--promote", "--sure"); err != nil {
		t.Fatalf("promoting: %q %v", out, err)
	}
	nodes(t, b, "1 follower away;2 leader in sync")
	exec1(t, b, "main", "INSERT INTO t VALUES (200)", "INSERT INTO t VALUES (201)", "INSERT INTO t VALUES (202)")
	backedUp(t, b)
	all := histories(t, place)
	if len(all) != 2 || all[0] != first {
		t.Fatalf("histories: %v\n%s", all, events(t, b.folder))
	}
	// The first node has entries that the other one does not, so it comes back with an empty folder.
	a.kill()
	a = start(t, filepath.Join(t.TempDir(), "a"), "--join", tokenOf(t, b.folder))
	nodes(t, b, "1 follower away;2 leader in sync;3 follower in sync")
	configured(t, b, a)
	for i := range 20 {
		exec1(t, b, "main", fmt.Sprintf("INSERT INTO t VALUES (%d)", 300+i))
		time.Sleep(300 * time.Millisecond)
	}
	backedUp(t, b)
	happened(t, a.folder, "goes on with "+all[1])
	if got := histories(t, place); len(got) != 2 {
		t.Errorf("histories: %v\n%s", got, events(t, a.folder))
	}
	for i, want := range []string{"3 1 101", "24 1 319"} {
		k.logOf(t, place, all[i], 0)
		s := start(t, restore(t, k, place, "--history", all[i]))
		if got := values(t, s.on(t, "main"), "SELECT COUNT(*), MIN(id), MAX(id) FROM t"); got != want {
			t.Errorf("history %d has %q and not %q", i, got, want)
		}
		s.kill()
	}
}

// A database comes as a copy of a file, in many entries, while full backups are made one after the
// other. With the log, each of them has it.
func TestBackupWhileADatabaseComes(t *testing.T) {
	t.Parallel()
	o := start(t, t.TempDir())
	exec1(t, o, "main", "CREATE DATABASE x")
	exec1(t, o, "x", "CREATE TABLE big (id INT PRIMARY KEY, x TEXT)")
	fill(t, o, 0, 64)
	o.kill()
	a, b := pair(t)
	place, k := backUp(t, a.folder)
	setting(t, a.folder, "full", "0")
	configured(t, a, b)
	backedUp(t, a)
	exec1(t, a, "main", "CREATE DATABASE copied FROM '"+filepath.Join(o.folder, "x.db")+"'")
	const all = "SELECT COUNT(*), MIN(id), MAX(id) FROM big"
	want := values(t, a.on(t, "copied"), all)
	time.Sleep(time.Second)
	setting(t, a.folder, "full", "1000000")
	time.Sleep(time.Second)
	backedUp(t, a)
	h := onlyHistory(t, k, place, a, b)
	a.kill()
	b.kill()
	fulls := fullsOf(t, place, h)
	first := max(0, len(fulls)-8)
	t.Logf("%d full backups", len(fulls))
	for i := len(fulls) - 1; i >= first; i-- {
		s := start(t, restore(t, k, place))
		if got := values(t, s.on(t, "copied"), all); got != want {
			t.Errorf("with full backup %d it has %q and not %q", i, got, want)
		}
		s.kill()
		os.Remove(filepath.Join(place, h, "full", fulls[i]))
	}
}

// A node that follows knows less than the place has while it does not hear the one that leads. It
// waits, and begins nothing.
func TestBackupOfANodeThatKnowsLess(t *testing.T) {
	t.Parallel()
	a, b := pair(t)
	exec1(t, a, "main", "CREATE TABLE t (id INT PRIMARY KEY)")
	place, k := backUp(t, a.folder)
	configured(t, a, b)
	for i := range 3 {
		exec1(t, a, "main", fmt.Sprintf("INSERT INTO t VALUES (%d)", i))
		backedUp(t, a)
		a.kill()
		b.kill()
		if i == 1 {
			os.Remove(filepath.Join(b.folder, "backup-state-0.txt"))
		}
		b = restart(t, b)
		time.Sleep(2500 * time.Millisecond)
		a = restart(t, a)
		inSync(t, a)
	}
	backedUp(t, a)
	onlyHistory(t, k, place, a, b)
}

// A node that began a history and died before it sent anything comes back to one that the other began.
func TestBackupThatSentNothing(t *testing.T) {
	t.Parallel()
	a, b := pair(t)
	exec1(t, a, "main", "CREATE TABLE t (id INT PRIMARY KEY)")
	place, k := backUp(t, a.folder)
	configured(t, a, b)
	backedUp(t, a)
	a.kill()
	b.kill()
	file := filepath.Join(b.folder, "backup-state-0.txt")
	state, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	for _, line := range [][2]string{{`history \S+-`, "history 20200101T000000-00000000-"}, {`piece .*`, "piece none"}, {`filling .*`, "filling 1"}} {
		state = regexp.MustCompile("(?m)^"+line[0]).ReplaceAll(state, []byte(line[1]))
	}
	os.WriteFile(file, state, 0o600)
	a, b = restart(t, a), restart(t, b)
	inSync(t, a)
	exec1(t, a, "main", "INSERT INTO t VALUES (1)")
	backedUp(t, a)
	onlyHistory(t, k, place, a, b)
}

// haveEveryDatabase fails when a full backup lacks a database that was made before its log begins: it
// would be lost, and nothing would say so.
func haveEveryDatabase(t *testing.T, k keys, place, history string) {
	t.Helper()
	log := k.logOf(t, place, history, 0)
	all := fullsOf(t, place, history)
	for _, full := range all {
		w := strings.Split(full, "-")
		from, to, there := entry(w[0]), entry(w[1]), map[string]bool{}
		for _, r := range log {
			name := string(r.bytes[41 : 41+int(r.bytes[40])])
			switch kind := r.bytes[4]; {
			case kind == 2 && r.lsn < from:
				there[name] = true
			case kind == 3 && r.lsn <= to:
				delete(there, name)
			}
		}
		text := string(k.open(t, place, history+"/full/"+full))
		for name := range there {
			if !strings.Contains(text, "\ndatabase "+name+" ") {
				t.Errorf("%s does not have %s", full, name)
			}
		}
	}
	t.Logf("%d full backups", len(all))
}

// The lead goes from one node to the other while full backups are made one after the other. Each of them
// has every database.
func TestFullBackupWhileTheLeadMoves(t *testing.T) {
	t.Parallel()
	a, b := pair(t)
	place, k := backUp(t, a.folder)
	setting(t, a.folder, "full", "0")
	configured(t, a, b)
	backedUp(t, a)
	for i := range 60 {
		exec1(t, a, "main", fmt.Sprintf("CREATE DATABASE d%d", i))
	}
	for range 8 {
		for _, to := range []struct {
			from *server
			node string
		}{{a, "2"}, {b, "1"}} {
			if out, err := command(to.from.folder, "--hand-over", to.node); err != nil {
				t.Fatalf("%v %s", err, out)
			}
			for _, want := range []string{firstLeads, secondLeads} {
				if strings.Contains(want, to.node+" leader") {
					leadsNow(t, a, want)
				}
			}
			time.Sleep(300 * time.Millisecond)
		}
	}
	backedUp(t, a)
	haveEveryDatabase(t, k, place, onlyHistory(t, k, place, a, b))
}
