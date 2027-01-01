package server

import (
	"fmt"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"minidb/arbiter/standin"
)

// register watches one row while nodes come and go. One client makes it larger, in whichever node
// takes it, and one in each node reads it: nobody may ever read less than what was confirmed
// before the read began.
type register struct {
	t               *testing.T
	sure            atomic.Int64
	stop            chan struct{}
	all             sync.WaitGroup
	lock            sync.Mutex
	last            time.Time
	longest         time.Duration
	reads, readsOfB atomic.Int64
}

func watched(t *testing.T, a, b *server) *register {
	t.Helper()
	exec1(t, a, "main", "CREATE TABLE register (id INT PRIMARY KEY, n INT)", "INSERT INTO register VALUES (1, 0)")
	r := &register{t: t, stop: make(chan struct{}), last: time.Now()}
	r.all.Add(3)
	go r.write(a, b)
	go r.read(a, &r.reads)
	go r.read(b, &r.readsOfB)
	t.Cleanup(r.end)
	return r
}

func (r *register) ended() bool {
	select {
	case <-r.stop:
		return true
	default:
		return false
	}
}

func (r *register) end() {
	if !r.ended() {
		close(r.stop)
	}
	r.all.Wait()
}

func connected(s *server) *pgx.Conn {
	c, stop := contextFor(time.Second)
	defer stop()
	conn, err := pgx.Connect(c, s.dsnOf("main"))
	if err != nil {
		return nil
	}
	return conn
}

func (r *register) write(nodes ...*server) {
	defer r.all.Done()
	var c *pgx.Conn
	at := 0
	for next := int64(1); !r.ended(); {
		if c == nil {
			at++
			if c = connected(nodes[at%len(nodes)]); c == nil {
				time.Sleep(10 * time.Millisecond)
				continue
			}
		}
		// The one before may have happened, or may still do so.
		limit, stop := contextFor(2 * time.Second)
		_, err := c.Exec(limit, fmt.Sprintf("UPDATE register SET n = %d WHERE id = 1 AND n < %d", next, next))
		stop()
		if err != nil {
			c.Close(ctx)
			c = nil
			next++
			continue
		}
		r.sure.Store(next)
		next++
		r.lock.Lock()
		r.longest = max(r.longest, time.Since(r.last))
		r.last = time.Now()
		r.lock.Unlock()
	}
	if c != nil {
		c.Close(ctx)
	}
}

func (r *register) read(s *server, count *atomic.Int64) {
	defer r.all.Done()
	var c *pgx.Conn
	for !r.ended() {
		if c == nil {
			if c = connected(s); c == nil {
				time.Sleep(10 * time.Millisecond)
				continue
			}
		}
		sure := r.sure.Load()
		var n int64
		limit, stop := contextFor(20 * time.Second)
		err := c.QueryRow(limit, "SELECT n FROM register WHERE id = 1").Scan(&n)
		stop()
		if err != nil {
			c.Close(ctx)
			c = nil
			continue
		}
		count.Add(1)
		if n < sure {
			r.t.Errorf("%s answered %d after %d was confirmed", s.folder, n, sure)
			return
		}
	}
	if c != nil {
		c.Close(ctx)
	}
}

// goesOn waits for a commit that began after now, and says how long there was none.
func (r *register) goesOn() time.Duration {
	r.t.Helper()
	began, sure := time.Now(), r.sure.Load()
	for time.Since(began) < 25*time.Second {
		// One may have been on its way.
		if r.sure.Load() > sure+1 {
			r.lock.Lock()
			defer r.lock.Unlock()
			longest := r.longest
			r.longest = 0
			return longest
		}
		time.Sleep(10 * time.Millisecond)
	}
	r.t.Fatal("no commit for 25 seconds")
	return 0
}

// leadsNow waits until a node answers clients, and has the other as it should be.
func leadsNow(t *testing.T, s *server, want string) { t.Helper(); nodes(t, s, want) }

const secondLeads, firstLeads = "1 follower in sync;2 leader in sync", "1 leader in sync;2 follower in sync"

// The leader dies, the other takes its place, and it comes back as a follower. Then again.
func TestTakingOver(t *testing.T) {
	t.Parallel()
	a, b, arbiter := withArbiter(t)
	r := watched(t, a, b)
	r.goesOn()
	a.kill()
	if gap := r.goesOn(); gap < 3*time.Second || gap > 9*time.Second {
		t.Errorf("no commits for %v", gap)
	}
	leadsNow(t, b, "1 follower away;2 leader in sync")
	if got := arbiter.State(""); !strings.Contains(got, "leader 2\n") {
		t.Errorf("the arbiter has:\n%s", got)
	}
	// The place of the client is the same.
	old := a.folder
	a = startWith(t, "../minidb", old)
	leadsNow(t, b, secondLeads)
	happened(t, a.folder, "node 2 leads")
	if _, err := pgx.Connect(ctx, a.dsnOf("main")); code(err) != "57P03" {
		t.Errorf("the one that led takes clients: %v", err)
	}
	r.goesOn()
	r.end()
	exec1(t, b, "main", "CREATE DATABASE later", "CREATE TABLE t (id INT PRIMARY KEY)", "INSERT INTO t VALUES (1)")
	b.kill()
	leadsNow(t, a, "1 leader in sync;2 follower away")
	exec1(t, a, "main", "INSERT INTO t VALUES (2)")
	exec1(t, a, "later", "CREATE TABLE l (id INT PRIMARY KEY)")
	b = restart(t, b)
	leadsNow(t, a, firstLeads)
	wants(t, a.on(t, "main"), "SELECT n FROM register", int(r.sure.Load()))
	bothHave(t, a, b, 2)
}

// While the leader answers nobody takes its place, however long it is and with clients or without.
func TestNobodyTakesOver(t *testing.T) {
	t.Parallel()
	a, b, arbiter := withArbiter(t)
	before := arbiter.State("")
	time.Sleep(6 * time.Second)
	r := watched(t, a, b)
	time.Sleep(6 * time.Second)
	r.goesOn()
	r.end()
	if got := arbiter.State(""); got != before {
		t.Errorf("the arbiter has:\n%s\nand not:\n%s", got, before)
	}
}

// A node that lacks commits never leads, nor does one that cannot ask.
func TestWhoDoesNotTakeOver(t *testing.T) {
	t.Parallel()
	a, b, arbiter := withArbiter(t)
	exec1(t, a, "main", "CREATE TABLE t (id INT PRIMARY KEY)")
	b.kill()
	nodes(t, a, "1 leader in sync;2 follower away")
	exec1(t, a, "main", "INSERT INTO t VALUES (1)")
	a.kill()
	b = restart(t, b)
	time.Sleep(7 * time.Second)
	if got := arbiter.State(""); !strings.Contains(got, "leader 1\n") {
		t.Errorf("the arbiter has:\n%s", got)
	}
	a = restart(t, a)
	inSync(t, a)
	wants(t, a.on(t, "main"), "SELECT COUNT(*) FROM t", 1)

	arbiter.Set(standin.Away)
	a.kill()
	time.Sleep(7 * time.Second)
	if c := connected(b); c != nil {
		t.Error("it leads without the arbiter")
	}
	// It is asked, it does it, and no one hears it: whoever asks again finds out.
	arbiter.Set(standin.Deaf)
	time.Sleep(3 * time.Second)
	if c := connected(b); c != nil {
		t.Error("it leads without an answer")
	}
	arbiter.Set(standin.Works)
	leadsNow(t, b, "1 follower away;2 leader in sync")
	exec1(t, b, "main", "INSERT INTO t VALUES (2)")
	a = restart(t, a)
	leadsNow(t, b, secondLeads)
	bothHave(t, a, b, 2)
}

// The leader stops as a whole for a while, and still thinks that it leads when it goes on.
func TestLeaderThatFroze(t *testing.T) {
	t.Parallel()
	a, b, _ := withArbiter(t)
	r := watched(t, a, b)
	open := a.on(t, "main")
	values(t, open, "SELECT n FROM register")
	for range 2 {
		r.goesOn()
		signal(a, syscall.SIGSTOP)
		r.goesOn()
		signal(a, syscall.SIGCONT)
		leadsNow(t, b, secondLeads)
		r.goesOn()
		// And back, the same way.
		signal(b, syscall.SIGSTOP)
		r.goesOn()
		signal(b, syscall.SIGCONT)
		leadsNow(t, a, firstLeads)
	}
	// Who was connected was cut off.
	limit, stop := contextFor(5 * time.Second)
	defer stop()
	if _, err := open.Exec(limit, "SELECT n FROM register"); err == nil || limit.Err() != nil {
		t.Errorf("a client of before: %v", err)
	}
	happened(t, a.folder, "starting again")
	r.end()
}

// line passes what comes to another address, while it is not cut.
type line struct {
	net.Listener
	// slow is how long everything takes to arrive.
	slow  time.Duration
	lock  sync.Mutex
	cut   bool
	conns []net.Conn
}

func newLine(t *testing.T, to string, slow time.Duration) *line {
	t.Helper()
	l, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	out := &line{Listener: l, slow: slow}
	t.Cleanup(func() { l.Close(); out.set(true) })
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			d, err := net.Dial("tcp", to)
			out.lock.Lock()
			if err != nil || out.cut {
				c.Close()
				if d != nil {
					d.Close()
				}
			} else {
				out.conns = append(out.conns, c, d)
				go out.carry(c, d)
				go out.carry(d, c)
			}
			out.lock.Unlock()
		}
	}()
	return out
}

// carry passes what comes from one to the other, each piece some time after it came.
func (l *line) carry(to, from net.Conn) {
	type piece struct {
		at    time.Time
		bytes []byte
	}
	way := make(chan piece, 10_000)
	go func() {
		defer close(way)
		for {
			b := make([]byte, 64*1024)
			n, err := from.Read(b)
			if err != nil {
				return
			}
			way <- piece{time.Now().Add(l.slow), b[:n]}
		}
	}()
	for p := range way {
		time.Sleep(time.Until(p.at))
		to.Write(p.bytes)
	}
	to.Close()
}

func (l *line) set(cut bool) {
	l.lock.Lock()
	defer l.lock.Unlock()
	l.cut = cut
	if cut {
		for _, c := range l.conns {
			c.Close()
		}
		l.conns = nil
	}
}

// throughLines starts both again, and everything between them goes through lines.
func throughLines(t *testing.T, a, b *server, slow time.Duration) (*server, *server, []*line) {
	t.Helper()
	a.kill()
	b.kill()
	address := regexp.MustCompile(`(?m)^address (.*)$`)
	at := map[string]*line{}
	var all []*line
	for _, s := range []*server{a, b} {
		here := address.FindStringSubmatch(planOf(t, s.folder))[1]
		at[here] = newLine(t, here, slow)
		all = append(all, at[here])
	}
	for _, s := range []*server{a, b} {
		plan := planOf(t, s.folder)
		for here, l := range at {
			plan = regexp.MustCompile(`(?m)^(member \d+ \S+ )`+regexp.QuoteMeta(here)).ReplaceAllString(plan, "${1}"+l.Addr().String())
		}
		if err := os.WriteFile(filepath.Join(s.folder, "cluster.txt"), []byte(plan), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	a, b = restart(t, a), restart(t, b)
	inSync(t, a)
	return a, b, all
}

// The other disk is farther than a commit takes here, and commits never stop: it is always a little
// behind, and gets in all the same.
func TestFollowerThatIsFar(t *testing.T) {
	t.Parallel()
	a, b := pair(t)
	exec1(t, a, "main", "CREATE DATABASE x")
	exec1(t, a, "x", "CREATE TABLE t (id INT PRIMARY KEY)")
	a, b, _ = throughLines(t, a, b, 30*time.Millisecond)
	b.kill()
	happened(t, a.folder, "node 2 does not answer")
	stop := make(chan struct{})
	var all sync.WaitGroup
	p := a.pool(t, 8)
	for w := range 8 {
		all.Go(func() {
			for n := w; ; n += 8 {
				select {
				case <-stop:
					return
				default:
				}
				if _, err := p.Exec(ctx, fmt.Sprintf("INSERT INTO t VALUES (%d)", n)); err != nil {
					t.Error(err)
					return
				}
			}
		})
	}
	time.Sleep(500 * time.Millisecond)
	restart(t, b)
	began := time.Now()
	inSync(t, a)
	t.Logf("in sync after %v, with %s rows", time.Since(began), values(t, a.on(t, "x"), "SELECT COUNT(*) FROM t"))
	close(stop)
	all.Wait()
}

// Both live and do not reach each other. Whoever the arbiter hears first goes on, and only that.
func TestNodesThatDoNotReachEachOther(t *testing.T) {
	t.Parallel()
	a, b, arbiter := withArbiter(t)
	a, b, lines := throughLines(t, a, b, 0)
	r := watched(t, a, b)
	set := func(cut bool) {
		for _, l := range lines {
			l.set(cut)
		}
	}
	for i := range 5 {
		r.goesOn()
		// With the arbiter away nobody goes on, and then both ask at once.
		if i > 0 {
			arbiter.Set(standin.Away)
		}
		set(true)
		if i > 0 {
			time.Sleep(6 * time.Second)
			arbiter.Set(standin.Works)
		}
		r.goesOn()
		set(false)
		began := time.Now()
		for strings.Count(arbiter.State(""), "in-sync") != 2 {
			if time.Since(began) > 20*time.Second {
				t.Fatalf("they did not find each other:\n%s\n%s", events(t, a.folder), events(t, b.folder))
			}
			time.Sleep(50 * time.Millisecond)
		}
	}
	r.end()
	t.Logf("%d and %d reads, and the arbiter has:\n%s", r.reads.Load(), r.readsOfB.Load(), arbiter.State(""))
}

// On purpose, with clients, and back.
func TestHandingOver(t *testing.T) {
	for _, has := range []bool{true, false} {
		t.Run(fmt.Sprintf("arbiter %v", has), func(t *testing.T) {
			t.Parallel()
			var a, b *server
			if has {
				a, b, _ = withArbiter(t)
			} else {
				a, b = pair(t)
			}
			r := watched(t, a, b)
			r.goesOn()
			r.goesOn()
			order := func(s *server, want string, args ...string) {
				t.Helper()
				out, err := command(append([]string{s.folder, "--hand-over"}, args...)...)
				if !strings.Contains(out, want) || (err == nil) != strings.Contains(want, " leads, from") {
					t.Errorf("handing over: %q %v", out, err)
				}
			}
			order(b, "node 1 leads, at 127.0.0.1")
			for i := range 3 {
				order(a, "node 2 leads, from epoch", "2")
				gap := r.goesOn()
				order(b, "node 1 leads, from epoch")
				back := r.goesOn()
				if gap > 2500*time.Millisecond || back > 2500*time.Millisecond {
					t.Errorf("no commits for %v and %v", gap, back)
				}
				t.Logf("turn %d: no commits for %v and %v", i, gap, back)
				leadsNow(t, a, firstLeads)
			}
			r.end()
			b.kill()
			nodes(t, a, "1 leader in sync;2 follower away")
			if out, err := command(a.folder, "--hand-over"); err == nil || !strings.Contains(out, "no node is in sync") {
				t.Errorf("handed over to no one: %q %v", out, err)
			}
			exec1(t, a, "main", "INSERT INTO register VALUES (2, 0)")
			a.kill()
			if files, _ := filepath.Glob(filepath.Join(a.folder, "order*")); len(files) > 0 {
				t.Errorf("the order is still there: %v", files)
			}
		})
	}
}

// Without an arbiter only a person changes who leads.
func TestPromoting(t *testing.T) {
	t.Parallel()
	a, b := pair(t)
	r := watched(t, a, b)
	r.goesOn()
	a.kill()
	time.Sleep(6 * time.Second)
	if c := connected(b); c != nil {
		t.Error("it took the place by itself")
	}
	out, err := command(b.folder, "--promote")
	if err == nil || !strings.Contains(out, "Commits may be lost") || !strings.Contains(out, "it was in sync") || !strings.Contains(out, "--promote --sure") {
		t.Errorf("it does not warn: %q %v", out, err)
	}
	if out, err = command(b.folder, "--promote", "--sure"); err != nil || !strings.Contains(out, "node 2 leads, from epoch 1.") {
		t.Errorf("promoting: %q %v", out, err)
	}
	r.goesOn()
	a = restart(t, a)
	leadsNow(t, b, secondLeads)
	r.goesOn()
	r.end()
	happened(t, b.folder, "promoted by hand")

	// The one that led went on alone, and its commits are known only to it: nothing is thrown away.
	exec1(t, b, "main", "CREATE TABLE t (id INT PRIMARY KEY)")
	a.kill()
	nodes(t, b, "1 follower away;2 leader in sync")
	exec1(t, b, "main", "INSERT INTO t VALUES (1)", "INSERT INTO t VALUES (2)")
	b.kill()
	a = restart(t, a)
	out, err = command(a.folder, "--promote")
	if err == nil || !strings.Contains(out, "node 2 at 127.0.0.1") {
		t.Errorf("it does not warn: %q %v", out, err)
	}
	if out, err = command(a.folder, "--promote", "--sure"); err != nil {
		t.Errorf("promoting: %q %v", out, err)
	}
	nodes(t, a, "1 leader in sync;2 follower away")
	exec1(t, a, "main", "INSERT INTO t VALUES (7)")
	b = restart(t, b)
	happened(t, b.folder, "when it was alone, and the leader has them only up to")
	if c := connected(b); c != nil {
		t.Error("the old one serves")
	}
	nodes(t, a, "1 leader in sync;2 follower away")
	b.kill()
	wants(t, alone(t, b.folder).on(t, "main"), "SELECT COUNT(*) FROM t", 2)
	wants(t, a.on(t, "main"), "SELECT SUM(id) FROM t", 7)
}

// The arbiter is lost for ever, and the cluster gets another.
func TestAnotherArbiter(t *testing.T) {
	t.Parallel()
	a, b, arbiter := withArbiter(t)
	exec1(t, a, "main", "CREATE TABLE t (id INT PRIMARY KEY)")
	arbiter.Set(standin.Away)
	if out, err := command(a.folder, "--promote"); err == nil || !strings.Contains(out, "without its arbiter") {
		t.Errorf("it does not warn: %q %v", out, err)
	}
	if out, err := command(a.folder, "--promote", "--sure"); err != nil {
		t.Errorf("promoting: %q %v", out, err)
	}
	inSync(t, a)
	exec1(t, a, "main", "INSERT INTO t VALUES (1)")
	alerts(t, a.on(t, "main"), "arbiter;backup")
	other := standin.New(arbiterKey)
	url := serveArbiter(t, other)
	give(t, a, url)
	knows(t, a, url)
	knows(t, b, url)
	alerts(t, a.on(t, "main"), "backup")
	a.kill()
	leadsNow(t, b, "1 follower away;2 leader in sync")
	exec1(t, b, "main", "INSERT INTO t VALUES (2)")
	// The old one is back, and knows nothing that matters.
	arbiter.Set(standin.Works)
	a = restart(t, a)
	leadsNow(t, b, secondLeads)
	bothHave(t, a, b, 2)
}

// An order that was left behind, by a program that was stopped, is not done later.
func TestOldOrders(t *testing.T) {
	a, b := pair(t)
	now := time.Now().UnixMilli()
	for _, order := range []string{
		"promote", fmt.Sprintf("promote %d", now-1000), fmt.Sprintf("promote %d", now+3_600_000), "nothing at all", "",
	} {
		file := filepath.Join(b.folder, "order.txt")
		if err := os.WriteFile(file, []byte(order+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		for range 40 {
			if _, err := os.Stat(file); err != nil {
				break
			}
			time.Sleep(50 * time.Millisecond)
		}
		if _, err := os.Stat(file); err == nil {
			t.Errorf("%q is still there", order)
		}
	}
	// Neither when it was left for a server that did not run.
	b.kill()
	if err := os.WriteFile(filepath.Join(b.folder, "order.txt"), fmt.Appendf(nil, "promote %d\n", time.Now().UnixMilli()+10_000), 0o600); err != nil {
		t.Fatal(err)
	}
	b = restart(t, b)
	inSync(t, a)
	if got := planOf(t, b.folder); !strings.Contains(got, "\nleader 1\n") {
		t.Errorf("it took the lead:\n%s", got)
	}
	b.kill()
	if out, err := command(b.folder, "--promote", "--sure"); err == nil || !strings.Contains(out, "no server runs") {
		t.Errorf("promoted without a server: %q %v", out, err)
	}
}
