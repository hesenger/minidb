package server

import (
	"fmt"
	"math/rand/v2"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
)

// worn is a server whose log does not go back to its first entry any more. Its database x has rows
// 0 to 9 in t, with 1000 in all, and some megabytes more.
func worn(t *testing.T) *server {
	t.Helper()
	s := start(t, t.TempDir())
	exec1(t, s, "main", "CREATE DATABASE x", "CREATE DATABASE quiet")
	exec1(t, s, "quiet", "CREATE TABLE q (id INT PRIMARY KEY)", "INSERT INTO q VALUES (5)")
	exec1(t, s, "x", "CREATE TABLE t (id INT PRIMARY KEY, v INT)", "CREATE TABLE big (id BIGINT PRIMARY KEY, x TEXT)", "CREATE INDEX by_v ON t (v)")
	for i := range 10 {
		exec1(t, s, "x", fmt.Sprintf("INSERT INTO t VALUES (%d, 100)", i))
	}
	for m := 0; first(t, s.folder) == 1; m += 8 {
		if m > 200 {
			t.Fatal("the log still has everything")
		}
		fill(t, s, m, 8)
	}
	return s
}

// fill writes so many megabytes to big.
func fill(t *testing.T, s *server, from, megabytes int) {
	t.Helper()
	c := s.on(t, "x")
	defer c.Close(ctx)
	for m := from; m < from+megabytes; m++ {
		rows := make([]string, 330)
		for i := range rows {
			rows[i] = fmt.Sprintf("(%d, '%s')", m*330+i, strings.Repeat(string(rune('a'+m%26)), 3000))
		}
		if _, err := c.Exec(ctx, "INSERT INTO big VALUES "+strings.Join(rows, ", ")); err != nil {
			t.Fatal(err)
		}
	}
}

// first is the first entry in the log.
func first(t *testing.T, folder string) int {
	t.Helper()
	files, err := filepath.Glob(filepath.Join(folder, "log", "0*.log"))
	if err != nil || len(files) == 0 {
		t.Fatal("no log", err)
	}
	n := 0
	fmt.Sscan(strings.TrimLeft(strings.TrimSuffix(filepath.Base(files[0]), ".log"), "0"), &n)
	return n
}

// sums is everything that matters in worn, and in what others did to it.
func sums(t *testing.T, s *server) string {
	t.Helper()
	x := s.on(t, "x")
	defer x.Close(ctx)
	return values(t, x, "SELECT COUNT(*), SUM(v) FROM t") + " " + values(t, x, "SELECT COUNT(*), SUM(id) FROM big") + " " + values(t, x, "SELECT COUNT(*) FROM t WHERE v = 100") +
		" " + values(t, s.on(t, "quiet"), "SELECT id FROM q") + " " + values(t, s.on(t, "main"), "SELECT name FROM sys_databases ORDER BY name")
}

// same stops both, and compares what each has on its disk.
func same(t *testing.T, a, b *server) {
	t.Helper()
	a.kill()
	b.kill()
	one, two := alone(t, a.folder), alone(t, b.folder)
	if x, y := sums(t, one), sums(t, two); x != y {
		t.Errorf("one has %s and the other %s", x, y)
	}
	for _, s := range []*server{one, two} {
		if got := values(t, s.on(t, "x"), "CHECK INDEXES"); strings.Contains(got, "wrong") {
			t.Errorf("indexes of %s: %s", s.folder, got)
		}
	}
}

func asides(t *testing.T, folder string) []string {
	t.Helper()
	found, err := filepath.Glob(filepath.Join(folder, "before-*"))
	if err != nil {
		t.Fatal(err)
	}
	return found
}

func joining(t *testing.T, a *server) *server {
	t.Helper()
	return start(t, filepath.Join(t.TempDir(), "b"), "--join", tokenOf(t, a.folder))
}

// busy moves money in t and writes to big until it is stopped. What it answers waits for the end.
func busy(t *testing.T, s *server) func() {
	t.Helper()
	stop := make(chan struct{})
	var all sync.WaitGroup
	for w := range 4 {
		all.Go(func() {
			r := rand.New(rand.NewPCG(1, uint64(w)))
			var c *pgx.Conn
			defer func() {
				if c != nil {
					c.Close(ctx)
				}
			}()
			for n := 0; ; n++ {
				select {
				case <-stop:
					return
				default:
				}
				if c == nil {
					var err error
					if c, err = pgx.Connect(ctx, s.dsnOf("x")); err != nil {
						time.Sleep(20 * time.Millisecond)
						continue
					}
				}
				if err := move(c, r, 1_000_000*(w+1)+n); err != nil && c.IsClosed() {
					c = nil
				}
			}
		})
	}
	var once sync.Once
	end := func() { once.Do(func() { close(stop); all.Wait() }) }
	t.Cleanup(end)
	return end
}

func move(c *pgx.Conn, r *rand.Rand, id int) error {
	limit, done := contextFor(10 * time.Second)
	defer done()
	tx, err := c.Begin(limit)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	from, to := r.IntN(10), r.IntN(10)
	if from == to {
		to = (to + 1) % 10
	}
	var v, w int
	// SET only takes plain values, so the rows are read first and must not have changed.
	if err := tx.QueryRow(limit, "SELECT v FROM t WHERE id = $1", from).Scan(&v); err != nil {
		return err
	}
	if err := tx.QueryRow(limit, "SELECT v FROM t WHERE id = $1", to).Scan(&w); err != nil {
		return err
	}
	for _, q := range []string{
		fmt.Sprintf("UPDATE t SET v = %d WHERE id = %d AND v = %d", v-1, from, v), fmt.Sprintf("UPDATE t SET v = %d WHERE id = %d AND v = %d", w+1, to, w),
	} {
		if tag, err := tx.Exec(limit, q); err != nil || tag.RowsAffected() != 1 {
			return fmt.Errorf("changed meanwhile: %v", err)
		}
	}
	if _, err := tx.Exec(limit, fmt.Sprintf("INSERT INTO big VALUES (%d, '%s')", id, strings.Repeat("z", 3000))); err != nil {
		return err
	}
	return tx.Commit(limit)
}

// A server that ran for long gets a second node while clients write, and databases come and go.
func TestJoiningByCopy(t *testing.T) {
	t.Parallel()
	a := worn(t)
	token := tokenOf(t, a.folder)
	nodes(t, a, "1 leader in sync")
	end := busy(t, a)
	stop := make(chan struct{})
	var all sync.WaitGroup
	all.Go(func() {
		m := a.on(t, "main")
		for n := 0; ; n++ {
			select {
			case <-stop:
				return
			default:
			}
			for _, q := range []string{"CREATE DATABASE comes", "DROP DATABASE comes"} {
				if _, err := m.Exec(ctx, q); err != nil {
					t.Errorf("%s: %v", q, err)
					return
				}
				time.Sleep(3 * time.Millisecond)
			}
		}
	})
	b := start(t, filepath.Join(t.TempDir(), "b"), "--join", token)
	inSync(t, a)
	happened(t, a.folder, "everything to node 2")
	happened(t, b.folder, "there was nothing here before")
	close(stop)
	all.Wait()
	time.Sleep(300 * time.Millisecond)
	end()
	inSync(t, a)
	if got := sums(t, b); !strings.HasPrefix(got, "10 1000 ") || !strings.Contains(got, " 5 quiet;x") {
		t.Errorf("through the other: %s", got)
	}
	if found := asides(t, b.folder); len(found) > 0 {
		t.Errorf("an empty node kept %v", found)
	}
	for _, left := range []string{"copy", "shelf.pages"} {
		for _, s := range []*server{a, b} {
			if _, err := os.Stat(filepath.Join(s.folder, left)); err == nil {
				t.Errorf("%s was left in %s", left, s.folder)
			}
		}
	}
	same(t, a, b)
}

// A node was away for longer than the log is kept.
func TestAwayForTooLong(t *testing.T) {
	t.Parallel()
	a := worn(t)
	b := joining(t, a)
	inSync(t, a)
	a.kill()
	b.kill()
	plan := regexp.MustCompile(`(?m)^keep .*`).ReplaceAllString(planOf(t, a.folder), "keep 20")
	if err := os.WriteFile(filepath.Join(a.folder, "cluster.txt"), []byte(plan), 0o600); err != nil {
		t.Fatal(err)
	}
	a = restart(t, a)
	had := first(t, a.folder)
	exec1(t, a, "x", "INSERT INTO t VALUES (10, 0)")
	fill(t, a, 300, 90)
	if first(t, a.folder) == had {
		t.Fatal("the log was kept")
	}
	b = restart(t, b)
	inSync(t, a)
	found := asides(t, b.folder)
	if len(found) != 1 {
		t.Fatalf("kept aside: %v", found)
	}
	happened(t, b.folder, "what was here before goes to")
	b.says(t, "alert: files of before")
	same(t, a, b)
}

// The log passes its limit while a copy is on its way, so the copy is of no use, and another is made.
func TestLogLimitDuringACopy(t *testing.T) {
	t.Parallel()
	a := worn(t)
	token := tokenOf(t, a.folder)
	a.kill()
	plan := regexp.MustCompile(`(?m)^keep .*`).ReplaceAllString(planOf(t, a.folder), "keep 20")
	if err := os.WriteFile(filepath.Join(a.folder, "cluster.txt"), []byte(plan), 0o600); err != nil {
		t.Fatal(err)
	}
	a = restart(t, a)
	b := start(t, filepath.Join(t.TempDir(), "b"), "--join", token)
	happened(t, b.folder, "\tcopying\t")
	signal(b, syscall.SIGSTOP)
	fill(t, a, 300, 60)
	signal(b, syscall.SIGCONT)
	happened(t, a.folder, "the log no longer has entry")
	inSync(t, a)
	same(t, a, b)
}

// The node that confirmed commits alone, and lost the lead to one promoted by hand, comes back with
// what the other has. What only it had is still on its disk.
func TestComingBackWithOtherCommits(t *testing.T) {
	t.Parallel()
	a, b := pair(t)
	exec1(t, a, "main", "CREATE DATABASE x", "CREATE TABLE t (id INT PRIMARY KEY)", "INSERT INTO t VALUES (1)")
	b.kill()
	happened(t, a.folder, "node 2 does not answer")
	exec1(t, a, "main", "INSERT INTO t VALUES (2)", "INSERT INTO t VALUES (3)")
	exec1(t, a, "x", "CREATE TABLE only (id INT PRIMARY KEY)")
	a.kill()
	b = restart(t, b)
	if out, err := command(b.folder, "--promote", "--sure"); err != nil {
		t.Fatal(out)
	}
	nodes(t, b, "1 follower away;2 leader in sync")
	exec1(t, b, "main", "INSERT INTO t VALUES (7)")
	a = restart(t, a)
	nodes(t, b, secondLeads)
	happened(t, a.folder, "when it was alone, and the leader has them only up to")
	happened(t, b.folder, "when it was alone, and the leader has them only up to")
	found := asides(t, a.folder)
	if len(found) != 1 {
		t.Fatalf("kept aside: %v", found)
	}
	happened(t, a.folder, "what was here before goes to "+found[0])
	wants(t, start(t, found[0]).on(t, "main"), "SELECT SUM(id) FROM t", 6)
	wants(t, a.on(t, "main"), "SELECT SUM(id) FROM t", 8)
	// And it can lead again, without the other.
	if out, err := command(b.folder, "--hand-over"); err != nil {
		t.Error(out)
	}
	nodes(t, a, firstLeads)
	b.kill()
	nodes(t, a, "1 leader in sync;2 follower away")
	wants(t, a.on(t, "main"), "SELECT SUM(id) FROM t", 8)
}

// Either side dies at any moment of a copy, and in the end both have the same.
func TestCopyThatIsCut(t *testing.T) {
	t.Parallel()
	a := worn(t)
	token := tokenOf(t, a.folder)
	end := busy(t, a)
	folder := filepath.Join(t.TempDir(), "b")
	b := start(t, folder, "--join", token)
	for i := range 12 {
		time.Sleep(time.Duration(50+rand.IntN(500)) * time.Millisecond)
		if i%4 == 3 {
			a.kill()
			a = restartAt(t, a)
		} else {
			b.kill()
			b = start(t, folder, "--join", token)
		}
	}
	end()
	inSync(t, a)
	same(t, a, b)
}

// restartAt starts a server at the same port, for the clients that it had.
func restartAt(t *testing.T, s *server) *server {
	t.Helper()
	_, port, _ := strings.Cut(s.addr, ":")
	again := startAt(t, s.folder, port)
	if again.addr != s.addr {
		t.Fatalf("it is at %s and not %s", again.addr, s.addr)
	}
	return again
}

// A crash at each step of putting the copy in its place.
func TestCrashWhileUsingTheCopy(t *testing.T) {
	a := worn(t)
	b := joining(t, a)
	inSync(t, a)
	exec1(t, a, "x", "INSERT INTO t VALUES (10, 1)")
	b.kill()
	a.kill()
	want := sums(t, alone(t, b.folder))
	old := alone(t, b.folder)
	exec1(t, old, "x", "INSERT INTO t VALUES (11, 1)")
	old.kill()
	rename := func(from, to string) {
		t.Helper()
		if err := os.Rename(from, to); err != nil {
			t.Fatal(err)
		}
	}
	files := func(folder, pattern string) []string {
		found, _ := filepath.Glob(filepath.Join(folder, pattern))
		return found
	}
	for step, happens := range map[string]func(at, copied string){
		"whole": func(at, copied string) {},
		"some away": func(at, copied string) {
			os.Mkdir(at+"/before-9", 0o755)
			rename(at+"/main.db", at+"/before-9/main.db")
		},
		"log away": func(at, copied string) {
			os.MkdirAll(at+"/before-9/log", 0o755)
			for _, f := range append(files(at, "*.db"), files(at, "*.idx")...) {
				rename(f, at+"/before-9/"+filepath.Base(f))
			}
			for _, f := range files(at, "log/*.log") {
				rename(f, at+"/before-9/log/"+filepath.Base(f))
			}
		},
		"some in place": func(at, copied string) {
			os.MkdirAll(at+"/before-9/log", 0o755)
			for _, f := range append(files(at, "*.db"), files(at, "*.idx")...) {
				rename(f, at+"/before-9/"+filepath.Base(f))
			}
			for _, f := range files(at, "log/*.log") {
				rename(f, at+"/before-9/log/"+filepath.Base(f))
			}
			os.WriteFile(copied+"/moved", nil, 0o600)
			rename(copied+"/x.db", at+"/x.db")
		},
		"all in place": func(at, copied string) {
			os.MkdirAll(at+"/before-9/log", 0o755)
			for _, f := range append(files(at, "*.db"), files(at, "*.idx")...) {
				rename(f, at+"/before-9/"+filepath.Base(f))
			}
			for _, f := range files(at, "log/*.log") {
				rename(f, at+"/before-9/log/"+filepath.Base(f))
			}
			for _, f := range append(files(copied, "*.db"), files(copied, "log/*.log")...) {
				rename(f, at+strings.TrimPrefix(f, copied))
			}
			os.Remove(copied + "/whole")
		},
		// What came is not all there is: what was here stays.
		"half a copy": func(at, copied string) { os.Remove(copied + "/whole"); os.Truncate(copied+"/x.db", 8192) },
	} {
		t.Run(step, func(t *testing.T) {
			at := filepath.Join(t.TempDir(), "n")
			if err := os.CopyFS(at, os.DirFS(old.folder)); err != nil {
				t.Fatal(err)
			}
			copied := filepath.Join(at, "copy")
			os.MkdirAll(copied+"/log", 0o755)
			for _, f := range append(files(b.folder, "*.db"), files(b.folder, "log/*.log")...) {
				bytes, err := os.ReadFile(f)
				if err != nil {
					t.Fatal(err)
				}
				os.WriteFile(copied+strings.TrimPrefix(f, b.folder), bytes, 0o644)
			}
			os.WriteFile(copied+"/whole", []byte("before-9\n"), 0o600)
			happens(at, copied)
			s := start(t, at)
			nodes(t, s, "2 leader in sync")
			has := sums(t, s)
			if step == "half a copy" {
				if has == want || len(asides(t, at)) > 0 {
					t.Errorf("it used half a copy: %s", has)
				}
				return
			}
			if has != want {
				t.Errorf("it has %s and not %s", has, want)
			}
			if _, err := os.Stat(copied); err == nil {
				t.Error("the copy is still there")
			}
			s.kill()
			before := start(t, at+"/before-9")
			wants(t, before.on(t, "x"), "SELECT COUNT(*) FROM t", 12)
		})
	}
}

// A database that begins as a copy of a file is also made in the other node.
func TestDatabaseFromAFileInACluster(t *testing.T) {
	t.Parallel()
	from := worn(t)
	from.kill()
	file, _ := filepath.Abs(filepath.Join(from.folder, "x.db"))
	a, b := pair(t)
	m := a.on(t, "main")
	eventually(t, m, "CREATE DATABASE x FROM '"+file+"'")
	exec1(t, a, "main", "CREATE DATABASE quiet")
	exec1(t, a, "quiet", "CREATE TABLE q (id INT PRIMARY KEY)", "INSERT INTO q VALUES (5)")
	exec1(t, a, "x", "UPDATE t SET v = 99 WHERE id = 1")
	inSync(t, a)
	if strings.Contains(events(t, b.folder), "\tcopied\t") {
		t.Error("it came with a full copy, and not through the log")
	}
	// The other goes over it again when it starts.
	b.kill()
	b = restart(t, b)
	inSync(t, a)
	exec1(t, a, "x", "UPDATE t SET v = 101 WHERE id = 2")
	// With a node away it would not know of the file.
	b.kill()
	nodes(t, a, "1 leader in sync;2 follower away")
	run(t, m, "CREATE DATABASE other FROM '"+file+"'", "0A000")
	b = restart(t, b)
	inSync(t, a)
	same(t, a, b)
}

// One that came from a file before there was a cluster is not in the log, so the node that meets it
// there asks for everything.
func TestJoiningAfterADatabaseFromAFile(t *testing.T) {
	t.Parallel()
	from := worn(t)
	from.kill()
	a := start(t, t.TempDir())
	exec1(t, a, "main", "CREATE DATABASE x FROM '"+filepath.Join(from.folder, "x.db")+"'", "CREATE DATABASE quiet")
	exec1(t, a, "quiet", "CREATE TABLE q (id INT PRIMARY KEY)", "INSERT INTO q VALUES (5)")
	if first(t, a.folder) != 1 {
		t.Fatal("the log does not have everything")
	}
	b := joining(t, a)
	happened(t, b.folder, "x began as a copy of a file")
	happened(t, a.folder, "copied\teverything to node 2")
	inSync(t, a)
	same(t, a, b)
}

// Leaving a node out on purpose stops no commit, and it comes back by itself. Taking it away is for
// good, and another can take its number.
func TestLeavingOutAndRemoving(t *testing.T) {
	for _, has := range []bool{true, false} {
		t.Run(fmt.Sprintf("arbiter %v", has), func(t *testing.T) {
			t.Parallel()
			var a, b *server
			if has {
				a, b, _ = withArbiter(t)
			} else {
				a, b = pair(t)
			}
			for _, bad := range [][]string{{a.folder, "--drain", "1"}, {a.folder, "--remove", "7"}, {a.folder, "--drain"}, {b.folder, "--remove", "2"}} {
				if out, err := command(bad...); err == nil {
					t.Errorf("%v: %s", bad, out)
				}
			}
			exec1(t, a, "main", "CREATE TABLE t (id INT PRIMARY KEY)")
			c := a.on(t, "main")
			longest := time.Duration(0)
			insert := func(from, to int) {
				t.Helper()
				for i := from; i < to; i++ {
					began := time.Now()
					do(t, c, fmt.Sprintf("INSERT INTO t VALUES (%d)", i), "INSERT 0 1")
					longest = max(longest, time.Since(began))
				}
			}
			insert(0, 50)
			if out, err := command(a.folder, "--drain", "2"); err != nil || !strings.Contains(out, "stop it now") {
				t.Fatalf("%q %v", out, err)
			}
			insert(50, 60)
			plan := planOf(t, a.folder)
			time.Sleep(time.Second)
			if now := planOf(t, a.folder); now != plan {
				t.Errorf("it does not stay out:\n%s\n%s", plan, now)
			}
			if got := values(t, c, "SELECT state FROM sys_nodes WHERE node = 2"); got != "left out" {
				t.Errorf("the one left out is %s", got)
			}
			happened(t, a.folder, "node 2 was left out by hand")
			longest = 0
			signal(b, syscall.SIGKILL)
			insert(60, 200)
			if longest > time.Second {
				t.Errorf("a commit took %v", longest)
			}
			b = restart(t, b)
			inSync(t, a)

			out, err := command(a.folder, "--remove", "2")
			if err != nil || !strings.Contains(out, "not in the cluster any more") {
				t.Fatalf("%q %v", out, err)
			}
			nodes(t, a, "1 leader in sync")
			insert(200, 210)
			happened(t, b.folder, "node 2 is not in the cluster any more")
			if _, err := pgx.Connect(ctx, b.dsnOf("main")); code(err) != "57P03" {
				t.Errorf("a client of the one that was removed: %v", err)
			}
			b.kill()
			n := joining(t, a)
			inSync(t, a)
			insert(210, 220)
			b = restart(t, b)
			happened(t, b.folder, "another has its number now")
			time.Sleep(time.Second)
			inSync(t, a)
			b.kill()
			// What was on its way when it was removed may still have come.
			m := alone(t, b.folder).on(t, "main")
			wants(t, m, "SELECT COUNT(*) FROM t WHERE id < 200", 200)
			wants(t, m, "SELECT COUNT(*) FROM t WHERE id >= 210", 0)
			bothHave(t, a, n, 220)
		})
	}
}

// The leader of the version before cannot send a copy, nor can a node of the version before take
// one. Both say so, and nothing else changes.
func TestCopyWithTheVersionBefore(t *testing.T) {
	old := before(t)
	t.Parallel()
	a := worn(t)
	token := tokenOf(t, a.folder)
	b := startWith(t, old, filepath.Join(t.TempDir(), "b"), "--join", token)
	for range 50 {
		if strings.Contains(events(t, b.folder), "\tcopied\t") {
			t.Skip("the program in MINIDB_BEFORE is not that old")
		}
		if strings.Contains(events(t, a.folder), "is too old for that") {
			break
		}
		time.Sleep(200 * time.Millisecond)
	}
	happened(t, a.folder, "is too old for that")
	exec1(t, a, "x", "INSERT INTO t VALUES (10, 0)")
	// Updated, it gets the copy.
	b.kill()
	b = start(t, b.folder, "--join", token)
	inSync(t, a)
	same(t, a, b)
}

// Files that the version before left at a kill become a cluster, and its pair is updated.
func TestCopyOfFilesOfTheVersionBefore(t *testing.T) {
	old := before(t)
	t.Parallel()
	o := startWith(t, old, t.TempDir())
	exec1(t, o, "main", "CREATE DATABASE x", "CREATE DATABASE quiet")
	exec1(t, o, "quiet", "CREATE TABLE q (id INT PRIMARY KEY)", "INSERT INTO q VALUES (5)")
	exec1(t, o, "x", "CREATE TABLE t (id INT PRIMARY KEY, v INT)", "CREATE TABLE big (id BIGINT PRIMARY KEY, x TEXT)", "INSERT INTO t VALUES (1, 100)")
	for m := 0; first(t, o.folder) == 1; m += 8 {
		if m > 200 {
			t.Fatal("the log still has everything")
		}
		fill(t, o, m, 8)
	}
	signal(o, syscall.SIGKILL)
	o.cmd.Wait()
	a := start(t, o.folder)
	b := joining(t, a)
	inSync(t, a)
	happened(t, b.folder, "there was nothing here before")
	same(t, a, b)
}

// The one that leads changes while a third gets its copy, and the new one sends it.
func TestLeaderChangesDuringACopy(t *testing.T) {
	t.Parallel()
	a := worn(t)
	b := joining(t, a)
	inSync(t, a)
	c := joining(t, a)
	for _, s := range []*server{b, a, b} {
		time.Sleep(time.Duration(rand.IntN(200)) * time.Millisecond)
		to := "2"
		if s == a {
			to = "1"
		}
		from := a
		if s == a {
			from = b
		}
		// It may already lead.
		command(from.folder, "--hand-over", to)
	}
	there := ""
	for end := time.Now().Add(40 * time.Second); there != "3" && time.Now().Before(end); time.Sleep(100 * time.Millisecond) {
		// It starts again to use the copy.
		if m, err := pgx.Connect(ctx, c.dsnOf("main")); err == nil {
			var n int
			if m.QueryRow(ctx, "SELECT COUNT(*) FROM sys_nodes WHERE state = 'in sync'").Scan(&n) == nil {
				there = fmt.Sprint(n)
			}
			m.Close(ctx)
		}
	}
	if there != "3" {
		t.Errorf("%s in sync:\n%s", there, events(t, c.folder))
	}
	a.kill()
	same(t, b, c)
}

// smallDisk is a disk of its own, of so many megabytes.
func smallDisk(t *testing.T, megabytes int) string {
	t.Helper()
	if runtime.GOOS != "darwin" {
		t.Skip("only macOS makes a disk without being root")
	}
	image, at := filepath.Join(t.TempDir(), "disk.dmg"), t.TempDir()
	for _, args := range [][]string{
		{"create", "-quiet", "-size", fmt.Sprintf("%dm", megabytes), "-fs", "HFS+", "-volname", "minidb-test", image},
		{"attach", "-quiet", "-nobrowse", "-mountpoint", at, image},
	} {
		if out, err := exec.Command("hdiutil", args...).CombinedOutput(); err != nil {
			t.Fatalf("hdiutil %v: %v %s", args, err, out)
		}
	}
	t.Cleanup(func() { exec.Command("hdiutil", "detach", "-quiet", "-force", at).Run() })
	return at
}

// The disk of the node that joins fills during the copy. Nothing else suffers, half a copy does not
// stay there, and with more room it gets all of it.
func TestFullDiskDuringACopy(t *testing.T) {
	t.Parallel()
	disk := smallDisk(t, 400)
	ballast := filepath.Join(disk, "ballast")
	if err := os.WriteFile(ballast, make([]byte, 340<<20), 0o600); err != nil {
		t.Fatal(err)
	}
	a := worn(t)
	token := tokenOf(t, a.folder)
	end := busy(t, a)
	b := start(t, filepath.Join(disk, "b"), "--join", token)
	b.says(t, "alert: leader: "+filepath.Join(disk, "b", "copy"))
	b.says(t, "alert ended: copy")
	nodes(t, a, "1 leader in sync;2 follower away")
	if _, err := os.Stat(filepath.Join(disk, "b", "copy", "x.db")); err == nil && !strings.Contains(events(t, b.folder), "\tcopied\t") {
		t.Error("half a copy takes the room")
	}
	wants(t, a.on(t, "x"), "SELECT SUM(v) FROM t", 1000)
	wants(t, b.on(t, "x"), "SELECT SUM(v) FROM t", 1000)
	os.Remove(ballast)
	b.says(t, "alert: copy: ")
	for range 600 {
		if strings.Contains(events(t, b.folder), "\tcopied\t") {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	inSync(t, a)
	end()
	same(t, a, b)
}

// A node with commits that no one else has, and a leader of a version that cannot send a copy: it
// says so and keeps what it has, until the leader is updated.
func TestAskingAnOlderLeaderForACopy(t *testing.T) {
	old := before(t)
	if out, _ := exec.Command(old, "--help").CombinedOutput(); strings.Contains(string(out), "--drain") {
		t.Skip("the program in MINIDB_BEFORE can send a copy")
	}
	t.Parallel()
	a, b := oldPair(t, old)
	b.kill()
	happened(t, a.folder, "node 2 does not answer")
	exec1(t, a, "main", "INSERT INTO t VALUES (1, 'only here')", "INSERT INTO t VALUES (2, 'only here')")
	a.kill()
	b = startWith(t, old, b.folder)
	if out, err := exec.Command(old, b.folder, "--promote", "--sure").CombinedOutput(); err != nil {
		t.Fatal(string(out))
	}
	nodes(t, b, "1 follower away;2 leader in sync")
	a = restart(t, a)
	happened(t, a.folder, "the program of the other node is too old for that")
	a.kill()
	wants(t, alone(t, a.folder).on(t, "main"), "SELECT COUNT(*) FROM t", 3)
	a = restart(t, a)
	b.kill()
	b = restart(t, b)
	nodes(t, b, secondLeads)
	if found := asides(t, a.folder); len(found) != 1 {
		t.Errorf("kept aside: %v", found)
	}
	bothHave(t, b, a, 1)
}

// A node that just started still goes through the log when it is in sync. It gets the lead only when
// it can answer soon.
func TestHandingOverToOneThatJustStarted(t *testing.T) {
	t.Parallel()
	a, b := pair(t)
	exec1(t, a, "main", "CREATE DATABASE x")
	exec1(t, a, "x", "CREATE TABLE t (id INT PRIMARY KEY)")
	p := a.pool(t, 32)
	var all sync.WaitGroup
	for w := range 32 {
		all.Go(func() {
			for i := range 500 {
				if _, err := p.Exec(ctx, fmt.Sprintf("INSERT INTO t VALUES (%d)", w*500+i)); err != nil {
					t.Error(err)
					return
				}
			}
		})
	}
	all.Wait()
	b.kill()
	b = restart(t, b)
	inSync(t, a)
	if out, err := command(a.folder, "--hand-over"); err != nil {
		t.Fatal(out)
	}
	began := time.Now()
	wants(t, b.on(t, "x"), "SELECT COUNT(*) FROM t", 16000)
	if took := time.Since(began); took > time.Second {
		t.Errorf("the new leader answers after %v", took)
	}
}
