package main

import (
	"bufio"
	"context"
	"database/sql"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"firecrest/arbiter/standin"
)

// node is a server that keeps its port when it starts again.
type node struct {
	number                   string
	program, folder, address string
	cmd                      *exec.Cmd
}

func freeAddress() string {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	check(err)
	defer l.Close()
	return l.Addr().String()
}

func (n *node) start(args ...string) {
	_, port, _ := net.SplitHostPort(n.address)
	n.cmd = exec.Command(n.program, append([]string{n.folder, "0", "--tds", port}, args...)...)
	errs, err := n.cmd.StderrPipe()
	check(err)
	check(n.cmd.Start())
	lines := bufio.NewReader(errs)
	_, err = listens(lines)
	check(err)
	go io.Copy(io.Discard, lines)
}

func (n *node) kill() {
	if n.cmd != nil {
		n.cmd.Process.Kill()
		n.cmd.Wait()
		n.cmd = nil
	}
}

func (n *node) order(args ...string) string {
	out, err := exec.Command(n.program, append([]string{n.folder}, args...)...).CombinedOutput()
	if err != nil {
		check(fmt.Errorf("%v: %s", args, out))
	}
	return strings.TrimSpace(string(out))
}

func (n *node) dsn() string {
	return "sqlserver://tools:x@" + n.address + "?database=main&encrypt=disable"
}

// connectTo opens one connection, which ends when it is closed.
func connectTo(c context.Context, dsn string) (*sql.Conn, error) {
	db, err := sql.Open("sqlserver", dsn)
	check(err)
	// The connection goes on without its pool, so it does not go back there.
	defer db.Close()
	return db.Conn(c)
}

func (n *node) run(qs ...string) {
	c, err := connectTo(ctx, n.dsn())
	check(err)
	defer c.Close()
	for _, q := range qs {
		_, err := c.ExecContext(ctx, q)
		check(err)
	}
}

// waitFor waits until the node that leads says this of the other.
func (n *node) waitFor(state string) {
	for end := time.Now().Add(10 * time.Minute); time.Now().Before(end); time.Sleep(20 * time.Millisecond) {
		if c, err := connectTo(ctx, n.dsn()); err == nil {
			var got string
			err := c.QueryRowContext(ctx, "SELECT state FROM sys_nodes WHERE role = 'follower'").Scan(&got)
			c.Close()
			if err == nil && got == state {
				return
			}
		}
	}
	check(fmt.Errorf("the other node is never %s", state))
}

// writers insert one row at a time, and connect again to any of the nodes when they have to.
type writers struct {
	stop context.CancelFunc
	all  sync.WaitGroup
	mu   sync.Mutex
	at   []time.Time
}

var nextRow struct {
	sync.Mutex
	n int
}

func write(clients int, nodes ...*node) *writers {
	going, stop := context.WithCancel(ctx)
	w := &writers{stop: stop}
	for i := range clients {
		w.all.Go(func() {
			var c *sql.Conn
			defer func() {
				if c != nil {
					c.Close()
				}
			}()
			for turn := i; going.Err() == nil; {
				if c == nil {
					turn++
					var err error
					if c, err = connectTo(going, nodes[turn%len(nodes)].dsn()); err != nil {
						c = nil
						time.Sleep(5 * time.Millisecond)
						continue
					}
				}
				nextRow.Lock()
				nextRow.n++
				id := nextRow.n
				nextRow.Unlock()
				if _, err := c.ExecContext(ctx, "INSERT INTO t VALUES (@p1, 'something of some bytes')", id); err == nil {
					w.mu.Lock()
					w.at = append(w.at, time.Now())
					w.mu.Unlock()
				} else {
					c.Close()
					c = nil
				}
			}
		})
	}
	return w
}

// between is how many commits there were a second, and the longest time without any.
func (w *writers) between(from, to time.Time) (float64, time.Duration) {
	w.mu.Lock()
	defer w.mu.Unlock()
	last, longest, n := from, time.Duration(0), 0
	slices.SortFunc(w.at, time.Time.Compare)
	for _, t := range append(slices.Clone(w.at), to) {
		if t.After(from) && !t.After(to) {
			longest = max(longest, t.Sub(last))
			last = t
			n++
		}
	}
	return float64(n-1) / to.Sub(from).Seconds(), longest
}

func (w *writers) end() { w.stop(); w.all.Wait() }

// measure is commits a second with so many clients, after they got going.
func measure(clients int, nodes ...*node) float64 {
	w := write(clients, nodes...)
	defer w.end()
	time.Sleep(300 * time.Millisecond)
	from := time.Now()
	time.Sleep(time.Duration(*seconds * float64(time.Second)))
	rate, _ := w.between(from, time.Now())
	return rate
}

// cluster measures two nodes on this machine, which share its disk.
func cluster(program string, megabytes int) {
	folder, err := os.MkdirTemp("", "firecrest")
	check(err)
	a := &node{number: "1", program: program, folder: filepath.Join(folder, "a"), address: freeAddress()}
	b := &node{number: "2", program: program, folder: filepath.Join(folder, "b"), address: freeAddress()}
	atQuit = append(atQuit, func() { a.kill(); b.kill(); os.RemoveAll(folder) })
	a.start()
	a.run("CREATE TABLE t (id INT PRIMARY KEY, x TEXT)", "CREATE TABLE big (id BIGINT PRIMARY KEY, x TEXT)")
	rates := func(what string, nodes ...*node) {
		fmt.Printf("%-44s %8.0f/s %8.0f/s\n", what, measure(1, nodes...), measure(16, nodes...))
	}
	fmt.Printf("%-44s %10s %10s\n", "INSERT of one row", "1 client", "16 clients")
	rates("a server alone", a)
	for m := range megabytes {
		rows := make([]string, 340)
		for i := range rows {
			rows[i] = fmt.Sprintf("(%d, '%s')", m*len(rows)+i, strings.Repeat("x", 3000))
		}
		a.run("INSERT INTO big VALUES " + strings.Join(rows, ", "))
	}

	token := a.order("--token", freeAddress())
	w := write(16, a)
	time.Sleep(time.Second)
	from := time.Now()
	time.Sleep(3 * time.Second)
	joins := time.Now()
	before, _ := w.between(from, joins)
	b.start("--join", token)
	copied := time.Time{}
	for copied.IsZero() {
		time.Sleep(10 * time.Millisecond)
		if text, _ := os.ReadFile(filepath.Join(b.folder, "events.txt")); strings.Contains(string(text), "\tcopied\t") {
			copied = time.Now()
		}
	}
	a.waitFor("in sync")
	synced := time.Now()
	w.end()
	during, longest := w.between(joins, copied)
	rates("two nodes", a)
	rates("two nodes, by the one that follows", b)

	keeps := standin.New(strings.Repeat("5a", 32))
	l, err := net.Listen("tcp", "127.0.0.1:0")
	check(err)
	go (&http.Server{Handler: keeps, ErrorLog: log.New(io.Discard, "", 0)}).Serve(l)
	a.order("--arbiter", "http://"+l.Addr().String()+"#"+strings.Repeat("5a", 32))
	for keeps.State("") == "" {
		time.Sleep(20 * time.Millisecond)
	}
	rates("two nodes and an arbiter", a)

	fmt.Printf("\nA node that joins, with %d MB and 16 clients\n", megabytes)
	fmt.Printf("  copied in %.1f s, in sync after %.1f s\n", copied.Sub(joins).Seconds(), synced.Sub(joins).Seconds())
	fmt.Printf("  commits: %.0f/s before, %.0f/s during the copy, never stopped for more than %.2f s\n", before, during, longest.Seconds())

	// Each of them many times, because they depend on the moment.
	fmt.Println("\nThe longest time without a commit, with 16 clients     half      worst")
	leads, follows := a, b
	stops := func(what string, times int, do func(leads, follows *node) (*node, *node)) {
		var took []time.Duration
		for range times {
			w := write(16, a, b)
			time.Sleep(time.Second)
			from := time.Now()
			leads, follows = do(leads, follows)
			// Until it works again.
			for done := 0; done < 20; time.Sleep(10 * time.Millisecond) {
				w.mu.Lock()
				done = 0
				for _, t := range w.at {
					if t.After(from.Add(200 * time.Millisecond)) {
						done++
					}
				}
				w.mu.Unlock()
			}
			_, longest := w.between(from, time.Now())
			took = append(took, longest)
			w.end()
			if follows.cmd == nil {
				follows.start()
			}
			leads.waitFor("in sync")
			time.Sleep(200 * time.Millisecond)
		}
		slices.Sort(took)
		fmt.Printf("%-50s %6.2f s %6.2f s\n", what, took[len(took)/2].Seconds(), took[len(took)-1].Seconds())
	}
	stops("handing over", 10, func(leads, follows *node) (*node, *node) { leads.order("--hand-over"); return follows, leads })
	stops("the one that follows is left out and killed", 10, func(leads, follows *node) (*node, *node) {
		leads.order("--drain", follows.number)
		follows.kill()
		return leads, follows
	})
	stops("the one that follows is killed", 10, func(leads, follows *node) (*node, *node) { follows.kill(); return leads, follows })
	stops("the one that leads is killed", 10, func(leads, follows *node) (*node, *node) {
		leads.kill()
		return follows, leads
	})
}
