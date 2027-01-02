package server

import (
	"context"
	"fmt"
	"math/rand/v2"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// freeAddress is where no one listens.
func freeAddress(t *testing.T) string {
	t.Helper()
	l, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	return l.Addr().String()
}

// command runs Firecrest until it ends by itself.
func command(args ...string) (string, error) {
	c, stop := context.WithTimeout(ctx, 15*time.Second)
	defer stop()
	out, err := exec.CommandContext(c, "../firecrest", args...).CombinedOutput()
	return strings.TrimSpace(string(out)), err
}

func tokenOf(t *testing.T, folder string) string {
	t.Helper()
	args := []string{folder, "--token"}
	if _, err := os.Stat(filepath.Join(folder, "cluster.txt")); err != nil {
		args = append(args, freeAddress(t))
	}
	out, err := command(args...)
	if err != nil {
		t.Fatalf("no token: %s", out)
	}
	return out
}

// pair is a leader and a node that joined it.
func pair(t *testing.T) (a, b *server) {
	t.Helper()
	a = start(t, t.TempDir())
	b = start(t, filepath.Join(t.TempDir(), "b"), "--join", tokenOf(t, a.folder))
	inSync(t, a)
	return a, b
}

func inSync(t *testing.T, a *server) {
	t.Helper()
	nodes(t, a, "1 leader in sync;2 follower in sync")
}

// nodesOf is how a node sees them, or why it does not say: one that loses or takes the lead cuts its
// clients off, in the middle of anything.
func nodesOf(a *server) string {
	c, err := pgx.Connect(ctx, a.dsnOf("main"))
	if err != nil {
		return err.Error()
	}
	defer c.Close(ctx)
	rows, _ := c.Query(ctx, "SELECT node, role, state FROM sys_nodes ORDER BY node")
	all, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (string, error) {
		v, err := r.Values()
		return strings.Trim(fmt.Sprintln(v...), "\n"), err
	})
	if err != nil {
		return err.Error()
	}
	return strings.Join(all, ";")
}

// patience is how many times, 50 milliseconds apart, something is looked for that has to happen: a
// minute, because a full copy takes long while other tests use the disk.
const patience = 1200

// nodes waits until the leader sees them like this.
func nodes(t *testing.T, a *server, want string) {
	t.Helper()
	got := ""
	for range patience {
		if got = nodesOf(a); got == want {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("the nodes are %q and not %q", got, want)
}

// alone opens a copy of what a node has on its disk as the only node of its cluster.
func alone(t *testing.T, folder string, args ...string) *server {
	t.Helper()
	to := t.TempDir()
	if err := os.CopyFS(to, os.DirFS(folder)); err != nil {
		t.Fatal(err)
	}
	plan := planOf(t, to)
	node := regexp.MustCompile(`(?m)^node (\d+)$`).FindStringSubmatch(plan)[1]
	plan = regexp.MustCompile(`(?m)^(member|wary|arbiter) .*\n`).ReplaceAllString(plan, "")
	plan = regexp.MustCompile(`(?m)^leader .*`).ReplaceAllString(plan, "leader "+node)
	plan = regexp.MustCompile(`(?m)^address .*`).ReplaceAllString(plan, "address 127.0.0.1:0") + "member " + node + " x 127.0.0.1:1 in-sync\n"
	if err := os.WriteFile(filepath.Join(to, "cluster.txt"), []byte(plan), 0o600); err != nil {
		t.Fatal(err)
	}
	s := start(t, to, args...)
	nodes(t, s, node+" leader in sync")
	return s
}

func alerts(t *testing.T, c *pgx.Conn, want string) {
	t.Helper()
	got := ""
	for range 60 {
		if got = values(t, c, "SELECT what FROM sys_alerts ORDER BY what"); got == want {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Errorf("the alerts are %q and not %q", got, want)
}

func planOf(t *testing.T, folder string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(folder, "cluster.txt"))
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func events(t *testing.T, folder string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(folder, "events.txt"))
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func happened(t *testing.T, folder, what string) {
	t.Helper()
	for range patience {
		if strings.Contains(events(t, folder), what) {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("no %q in the events:\n%s", what, events(t, folder))
}

func exec1(t *testing.T, s *server, database string, qs ...string) {
	t.Helper()
	c := s.on(t, database)
	defer c.Close(ctx)
	for _, q := range qs {
		if _, err := c.Exec(ctx, q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
}

func TestTwoNodes(t *testing.T) {
	a := start(t, t.TempDir())
	// What was there before the cluster also goes.
	exec1(t, a, "main", "CREATE DATABASE x", "CREATE DATABASE gone", "CREATE TABLE m (id INT PRIMARY KEY)", "INSERT INTO m VALUES (7)")
	exec1(t, a, "x", "CREATE TABLE t (id INT PRIMARY KEY, name TEXT)", "INSERT INTO t VALUES (1, 'before')")
	token := tokenOf(t, a.folder)
	if again, err := command(a.folder, "--token"); err != nil || again != token {
		t.Errorf("another token: %q %v", again, err)
	}
	key := strings.Split(token, "/")[2]
	file := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(file, []byte(token+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	folder := filepath.Join(t.TempDir(), "b")
	b := start(t, folder, "--join-file", file)
	inSync(t, a)

	exec1(t, a, "x", "INSERT INTO t VALUES (2, 'after')", "UPDATE t SET name = 'changed' WHERE id = 1")
	exec1(t, a, "main", "DROP DATABASE gone", "CREATE DATABASE y")
	exec1(t, a, "y", "CREATE TABLE t (id INT PRIMARY KEY)", "INSERT INTO t VALUES (3)")
	// The same name again is another database.
	exec1(t, a, "main", "DROP DATABASE y", "CREATE DATABASE y")
	exec1(t, a, "y", "CREATE TABLE u (id INT PRIMARY KEY)", "INSERT INTO u VALUES (4)")

	c := a.on(t, "main")
	_, err := c.Exec(ctx, "CREATE DATABASE z FROM '/nowhere'")
	if code(err) != "58P01" {
		t.Errorf("a database from a file that is not there: %v", err)
	}
	alerts(t, c, "arbiter;backup")
	// Commits done here are on the other disk, whatever happens now.
	a.kill()
	b.kill()
	for _, s := range []*server{a, b} {
		info, err := os.Stat(filepath.Join(s.folder, "cluster.txt"))
		if err != nil || info.Mode().Perm() != 0o600 {
			t.Errorf("cluster.txt is %v %v", info.Mode(), err)
		}
		if strings.Contains(events(t, s.folder)+s.said.text.String(), key) {
			t.Error("the key was written")
		}
	}
	for _, from := range []string{a.folder, b.folder} {
		s := alone(t, from)
		if got := list(t, s.on(t, "main")); got != "[x y]" {
			t.Errorf("databases %q", got)
		}
		if got := files(t, s.folder); slices.Contains(got, "gone.db") || !slices.Contains(got, "y.db") {
			t.Errorf("files %q", got)
		}
		for _, q := range [][3]string{{"main", "SELECT id FROM m", "7"}, {"x", "SELECT id, name FROM t ORDER BY id", "1 changed;2 after"}, {"y", "SELECT id FROM u", "4"}} {
			if got := values(t, s.on(t, q[0]), q[1]); got != q[2] {
				t.Errorf("%s: %s: %q", from, q[1], got)
			}
		}
	}

	// From now on the folder is enough, and it is still the same node.
	a2, b2 := restart(t, a), restart(t, b)
	inSync(t, a2)
	// Each start has its own entries, also when nothing else changed.
	term, epoch := regexp.MustCompile(`(?m)^term .*`), regexp.MustCompile(`(?m)^epoch .*`)
	was := planOf(t, a.folder)
	a2.kill()
	b2.kill()
	a2 = restart(t, a)
	now := planOf(t, a.folder)
	if term.FindString(now) == term.FindString(was) || epoch.FindString(now) != epoch.FindString(was) {
		t.Errorf("a start went from %s to %s", term.FindString(was), term.FindString(now))
	}
	restart(t, b)
	inSync(t, a2)
	exec1(t, a2, "x", "INSERT INTO t VALUES (3, 'later')")
}

// restart starts a killed server on the same folder.
func restart(t *testing.T, s *server) *server { return start(t, s.folder) }

func signal(s *server, sig syscall.Signal) { s.cmd.Process.Signal(sig) }

// A commit answers when it is on both disks, or when it is written down that there is only one.
func TestFollowerThatStops(t *testing.T) {
	a, b := pair(t)
	exec1(t, a, "main", "CREATE TABLE t (id INT PRIMARY KEY)")
	signal(b, syscall.SIGSTOP)
	defer signal(b, syscall.SIGCONT)
	c := a.on(t, "main")
	began := time.Now()
	done := later(t, c, "INSERT INTO t VALUES (1)")
	time.Sleep(time.Second)
	if strings.Contains(planOf(t, a.folder), "behind") {
		t.Error("left behind too soon")
	}
	// No one sees it yet.
	wants(t, a.on(t, "main"), "SELECT COUNT(*) FROM t", 0)
	done("INSERT 0 1")
	took := time.Since(began)
	if !strings.Contains(planOf(t, a.folder), "behind") || took < 1200*time.Millisecond || took > 5*time.Second {
		t.Errorf("the commit took %v, and the plan is:\n%s", took, regexp.MustCompile(`key .*`).ReplaceAllString(planOf(t, a.folder), "key"))
	}
	nodes(t, a, "1 leader in sync;2 follower away")
	alerts(t, c, "arbiter;backup;copies;node 2")
	// Alone it is as fast as always.
	began = time.Now()
	for i := range 20 {
		exec1(t, a, "main", fmt.Sprintf("INSERT INTO t VALUES (%d)", i+2))
	}
	if d := time.Since(began); d > 3*time.Second {
		t.Errorf("20 commits alone took %v", d)
	}
	signal(b, syscall.SIGCONT)
	inSync(t, a)
	happened(t, a.folder, "in sync")
	a.kill()
	b.kill()
	wants(t, alone(t, b.folder).on(t, "main"), "SELECT COUNT(*) FROM t", 21)

	// The leader starts without the other, after giving it some time.
	a = restart(t, a)
	nodes(t, a, "1 leader in sync;2 follower away")
	exec1(t, a, "main", "INSERT INTO t VALUES (100)")
	restart(t, b)
	inSync(t, a)
}

// Nodes die at any moment under load. What the client was told that is done is in the leader, and
// in the follower whenever the leader has it as in sync.
func TestNodesThatDie(t *testing.T) {
	a, b := pair(t)
	exec1(t, a, "main", "CREATE TABLE t (id INT PRIMARY KEY, n INT)")
	const clients = 6
	done := make([]int, clients)
	for i := range clients {
		exec1(t, a, "main", fmt.Sprintf("INSERT INTO t VALUES (%d, 0)", i))
	}
	check := func(who string, s *server) {
		c := s.on(t, "main")
		for i := range clients {
			// One more may be done without the answer.
			if n := one(t, c, fmt.Sprintf("SELECT n FROM t WHERE id = %d", i)); n < done[i] || n > done[i]+1 {
				t.Errorf("client %d: %s has %d of %d", i, who, n, done[i])
			}
		}
	}
	for round := range 6 {
		stop := make(chan bool)
		var wg sync.WaitGroup
		for i := range clients {
			wg.Add(1)
			go func() {
				defer wg.Done()
				p, err := pgxpool.New(ctx, a.dsnOf("main"))
				if err != nil {
					return
				}
				defer p.Close()
				for {
					select {
					case <-stop:
						return
					default:
					}
					c, cancel := context.WithTimeout(ctx, 10*time.Second)
					_, err := p.Exec(c, "UPDATE t SET n = $1 WHERE id = $2", done[i]+1, i)
					cancel()
					if err != nil {
						return
					}
					done[i]++
				}
			}()
		}
		time.Sleep(time.Duration(200+rand.IntN(600)) * time.Millisecond)
		switch round % 3 {
		case 0: // Both at once.
			b.kill()
			a.kill()
		case 1: // The follower goes and comes back, and then both.
			b.kill()
			time.Sleep(time.Duration(rand.IntN(2500)) * time.Millisecond)
			b = restart(t, b)
			time.Sleep(time.Duration(rand.IntN(800)) * time.Millisecond)
			a.kill()
			b.kill()
		case 2: // The follower stays away.
			b.kill()
			time.Sleep(2500 * time.Millisecond)
			a.kill()
		}
		close(stop)
		wg.Wait()
		is := strings.Count(planOf(t, a.folder), "in-sync")
		t.Logf("round %d: %v, %d in sync", round, done, is)
		if is == 2 {
			check("the follower", alone(t, b.folder))
		}
		a, b = restart(t, a), restart(t, b)
		inSync(t, a)
		check("the leader", a)
		c := a.on(t, "main")
		for i := range clients {
			done[i] = one(t, c, fmt.Sprintf("SELECT n FROM t WHERE id = %d", i))
		}
	}
}

func TestJoinIsRefused(t *testing.T) {
	a := start(t, t.TempDir())
	token := tokenOf(t, a.folder)
	parts := strings.Split(token, "/")

	full := t.TempDir()
	if err := os.WriteFile(filepath.Join(full, "notes"), []byte("mine"), 0o600); err != nil {
		t.Fatal(err)
	}
	other := start(t, t.TempDir())
	tokenOf(t, other.folder)
	other.kill()
	for _, c := range [][3]string{
		{full, token, "is not empty"},
		{other.folder, token, "belongs to another cluster"},
		{filepath.Join(t.TempDir(), "n"), "nonsense", "that is not a token"},
		{filepath.Join(t.TempDir(), "n"), "somewhere/" + parts[1] + "/" + parts[2], "that is not a token"},
	} {
		before := fmt.Sprint(files(t, c[0]))
		out, err := command(c[0], "0", "--join", c[1])
		if err == nil || !strings.Contains(out, c[2]) {
			t.Errorf("join said %q %v", out, err)
		}
		if after := fmt.Sprint(files(t, c[0])); after != before {
			t.Errorf("the folder had %s and has %s", before, after)
		}
	}

	// A wrong key gets nowhere, and the right one does, for the same folder name.
	wrong := strings.Repeat("0", 64)
	b := start(t, filepath.Join(t.TempDir(), "b"), "--join", parts[0]+"/"+parts[1]+"/"+wrong)
	b.says(t, "alert: leader")
	happened(t, a.folder, "node refused")
	nodes(t, a, "1 leader in sync")
	b.kill()

	// Dying while joining does not make another node.
	folder := filepath.Join(t.TempDir(), "c")
	for range 5 {
		c := start(t, folder, "--join", token)
		time.Sleep(time.Duration(rand.IntN(150)) * time.Millisecond)
		c.kill()
	}
	start(t, folder, "--join", token)
	inSync(t, a)
}

func files(t *testing.T, folder string) (out []string) {
	t.Helper()
	es, err := os.ReadDir(folder)
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	for _, e := range es {
		out = append(out, e.Name())
	}
	return out
}

// The leader can lose the end of its log with the power, before its own sync, when the follower
// already has it. No one was told about those commits.
func TestEntriesTheLeaderLost(t *testing.T) {
	a, b := pair(t)
	exec1(t, a, "main", "CREATE TABLE t (id INT PRIMARY KEY)", "INSERT INTO t VALUES (1)")
	a.kill()
	size := lastSegment(t, a.folder)
	a = restart(t, a)
	inSync(t, a)
	exec1(t, a, "main", "INSERT INTO t VALUES (2)", "INSERT INTO t VALUES (3)")
	a.kill()
	b.kill()
	name := newest(t, a.folder)
	if err := os.Truncate(name, size); err != nil {
		t.Fatal(err)
	}
	a = restart(t, a)
	nodes(t, a, "1 leader in sync;2 follower away")
	exec1(t, a, "main", "INSERT INTO t VALUES (4)")
	b = restart(t, b)
	inSync(t, a)
	happened(t, b.folder, "entries dropped")
	exec1(t, a, "main", "INSERT INTO t VALUES (5)")
	a.kill()
	b.kill()
	if got := values(t, alone(t, b.folder).on(t, "main"), "SELECT id FROM t ORDER BY id"); got != "1;4;5" {
		t.Errorf("the follower has %q", got)
	}
}

func newest(t *testing.T, folder string) string {
	t.Helper()
	names, _ := filepath.Glob(filepath.Join(folder, "log", "*.log"))
	if len(names) == 0 {
		t.Fatal("no log")
	}
	return names[len(names)-1]
}

func lastSegment(t *testing.T, folder string) int64 {
	t.Helper()
	info, err := os.Stat(newest(t, folder))
	if err != nil {
		t.Fatal(err)
	}
	return info.Size()
}

// A damaged database in the follower does not stop the others, and loses nothing that the log has.
func TestDamagedDatabaseInTheFollower(t *testing.T) {
	a, b := pair(t)
	exec1(t, a, "main", "CREATE DATABASE x", "CREATE DATABASE y")
	for _, d := range []string{"x", "y"} {
		exec1(t, a, d, "CREATE TABLE t (id INT PRIMARY KEY)", "INSERT INTO t VALUES (1)")
	}
	file := filepath.Join(b.folder, "x.db")
	eventuallyExists(t, filepath.Join(b.folder, "y.db"))
	b.kill()
	// Killed in the middle of a checkpoint, it would repair the file.
	b = restart(t, b)
	inSync(t, a)
	b.kill()
	os.Remove(file + ".pages")
	good, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	bad := append([]byte{}, good...)
	copy(bad[4:], "XXXX")
	if err := os.WriteFile(file, bad, 0o600); err != nil {
		t.Fatal(err)
	}
	// It may have stopped during the first checkpoint, which would repair the file.
	os.Remove(file + ".pages")
	b = restart(t, b)
	b.says(t, "alert: database x")
	inSync(t, a)
	for _, d := range []string{"x", "y"} {
		exec1(t, a, d, "INSERT INTO t VALUES (2)")
	}
	// Enough for both to forget the beginning of the log, which the damaged one still needs.
	exec1(t, a, "main", "CREATE TABLE t (id INT PRIMARY KEY, x TEXT)")
	churn(t, a, "main", 200)
	for range 100 {
		if size, _ := logged(t, a.folder); size < 60<<20 {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	time.Sleep(300 * time.Millisecond)
	a.kill()
	b.kill()
	if size, _ := logged(t, b.folder); size < 80<<20 {
		t.Errorf("the log of the follower has %d MB", size>>20)
	}
	if err := os.WriteFile(file, good, 0o600); err != nil {
		t.Fatal(err)
	}
	s := alone(t, b.folder)
	for _, d := range []string{"x", "y"} {
		wants(t, s.on(t, d), "SELECT COUNT(*) FROM t", 2)
	}
}

// churn writes some half a megabyte at a time to the log, in the table t with a column x.
func churn(t *testing.T, s *server, database string, times int) {
	t.Helper()
	c := s.on(t, database)
	text := strings.Repeat("x", 3500)
	for i := range times {
		if _, err := c.Exec(ctx, "DELETE FROM t WHERE id >= 0"); err != nil {
			t.Fatal(err)
		}
		rows := make([]string, 120)
		for j := range rows {
			rows[j] = fmt.Sprintf("(%d, '%s%d')", j, text, i)
		}
		if _, err := c.Exec(ctx, "INSERT INTO t VALUES "+strings.Join(rows, ",")); err != nil {
			t.Fatal(err)
		}
	}
}

func eventuallyExists(t *testing.T, file string) {
	t.Helper()
	for range 100 {
		if _, err := os.Stat(file); err == nil {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("no %s", file)
}

// The log that the follower keeps gets shorter too, because it saves its databases.
func TestTheLogOfTheFollowerGetsShorter(t *testing.T) {
	a, b := pair(t)
	exec1(t, a, "main", "CREATE TABLE t (id INT PRIMARY KEY, x TEXT)", "INSERT INTO t VALUES (0, '')")
	churn(t, a, "main", 220)
	var size [2]int64
	for range 100 {
		for i, s := range []*server{a, b} {
			size[i], _ = logged(t, s.folder)
		}
		if size[0] < 60<<20 && size[1] < 60<<20 {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Logf("the logs have %d and %d MB", size[0]>>20, size[1]>>20)
	if size[0] >= 60<<20 || size[1] >= 60<<20 {
		t.Error("too long")
	}
	a.kill()
	b.kill()
	wants(t, alone(t, b.folder).on(t, "main"), "SELECT COUNT(*) FROM t", 120)
}

// A leader put back from an old copy of its folder does not have what was confirmed since. The
// follower has it, and keeps it aside when it gets what the leader has.
func TestLeaderFromAnOldCopy(t *testing.T) {
	a, b := pair(t)
	exec1(t, a, "main", "CREATE TABLE t (id INT PRIMARY KEY, x TEXT)")
	a.kill()
	old := t.TempDir()
	if err := os.CopyFS(old, os.DirFS(a.folder)); err != nil {
		t.Fatal(err)
	}
	a = restart(t, a)
	inSync(t, a)
	// Enough for the follower to save its database.
	churn(t, a, "main", 60)
	a.kill()
	a = start(t, old)
	happened(t, b.folder, "the databases here have entry")
	inSync(t, a)
	b.says(t, "alert: files of before")
	found := asides(t, b.folder)
	if len(found) != 1 {
		t.Fatalf("kept aside: %v", found)
	}
	wants(t, start(t, found[0]).on(t, "main"), "SELECT COUNT(*) FROM t", 120)
}

// The same, when the follower only has it in its log: what the leader has counts, also where both
// have entries with the same numbers.
func TestSameNumbersOtherEntries(t *testing.T) {
	a, b := pair(t)
	exec1(t, a, "main", "CREATE TABLE t (id INT PRIMARY KEY)")
	a.kill()
	old := t.TempDir()
	if err := os.CopyFS(old, os.DirFS(a.folder)); err != nil {
		t.Fatal(err)
	}
	a = restart(t, a)
	inSync(t, a)
	exec1(t, a, "main", "INSERT INTO t VALUES (1)", "INSERT INTO t VALUES (2)")
	a.kill()
	b.kill()
	a = start(t, old)
	nodes(t, a, "1 leader in sync;2 follower away")
	exec1(t, a, "main", "INSERT INTO t VALUES (3)", "INSERT INTO t VALUES (4)", "INSERT INTO t VALUES (5)")
	b = restart(t, b)
	inSync(t, a)
	b.kill()
	if got := values(t, alone(t, b.folder).on(t, "main"), "SELECT id FROM t ORDER BY id"); got != "3;4;5" {
		t.Errorf("the follower has %q", got)
	}
}

func contextFor(d time.Duration) (context.Context, context.CancelFunc) {
	return context.WithTimeout(ctx, d)
}
