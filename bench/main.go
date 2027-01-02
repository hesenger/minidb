// Command bench measures Firecrest next to SQLite, and compares their answers:
//
//	blood build -o firecrest && cd bench
//	go run .                                  # clients at the same time
//	go run . compare_sqlite [SECONDS] [SEED]  # random queries, and with -driver tds as a client of SQL Server
//	go run . shop [SCALE]                     # reports on a small shop with made-up data
//	go run . indexes [ROWS]                   # what an index gives and costs, 500000 rows by default
//	go run . like [ROWS]                      # LIKE beside =, 125000 rows by default
//	go run . tables                           # many CREATE TABLE and ALTER TABLE in one batch
//	go run . backup [MEGABYTES]               # what the backups cost to commits, their size, and a restore
//	go run . cluster [MEGABYTES]              # two nodes: commits, joining, and how long changes stop them
//	go run . compare_pages NEW_FOLDER         # pages of 4, 8 and 16 KB
//
// SCALE multiplies the rows; without it there are 10 cities, 40 customers, 300 sales and 30 refunds.
//
// Without a command it measures clients that change the same rows, rows of one page and rows of
// different pages, and how much the writes hold back the reads. It does the same in Firecrest and in
// SQLite. Both have to reach the disk before a commit returns. SQLite runs in this process, in WAL
// mode. Both find a row by the index of the primary key.
package main

import (
	"context"
	"database/sql"
	"flag"
	"fmt"
	"math/rand/v2"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	_ "github.com/jackc/pgx/v5/stdlib"
	_ "github.com/mattn/go-sqlite3"
)

const (
	rows = 20_000
	// A page has some 30 rows, so these are in different pages.
	apart = 1000
)

var (
	ctx     = context.Background()
	seconds = flag.Float64("seconds", 2, "how long each scenario runs")
)

// openFirecrest starts a server with an empty database.
func openFirecrest(program string) (*sql.DB, func(), error) {
	s := start(program, "")
	db, err := sql.Open("pgx", "postgres://x@"+s.address+"/main?sslmode=disable")
	return db, s.stop, err
}

func openSQLite(folder string) (*sql.DB, func(), error) {
	// A transaction that will write says so when it begins. Otherwise it can fail in the middle,
	// when someone else wrote after its first read.
	db, err := sql.Open("sqlite3", "file:"+filepath.Join(folder, "bench.db")+"?_journal_mode=WAL&_synchronous=FULL&_busy_timeout=20000&_txlock=immediate")
	return db, func() {}, err
}

// client is one connection.
type client struct {
	*sql.Conn
	n int
}

func connect(db *sql.DB, driver string, n int) client {
	c, err := db.Conn(ctx)
	check(err)
	if driver == "sqlite" {
		// Without these a sync on macOS stops at the cache of the disk; Firecrest goes to the end.
		_, err = c.ExecContext(ctx, "PRAGMA fullfsync = 1; PRAGMA checkpoint_fullfsync = 1")
		check(err)
	}
	return client{c, n}
}

// result is what a group of clients did.
type result struct {
	took   []time.Duration
	failed int
	first  error
}

func (r result) at(part float64) float64 {
	if len(r.took) == 0 {
		return 0
	}
	return float64(r.took[int(part*float64(len(r.took)-1))].Microseconds()) / 1000
}

func (r result) String() string {
	s := fmt.Sprintf("%8.0f/s  %8.1f %8.1f %8.1f ms", float64(len(r.took)) / *seconds, r.at(0.5), r.at(0.95), r.at(1))
	if r.failed > 0 {
		s += fmt.Sprintf("  %d failed: %v", r.failed, r.first)
	}
	return s
}

// group is some clients that repeat the same work.
type group struct {
	clients int
	work    func(c client, turn int) error
}

// run has the groups work at the same time.
func run(db *sql.DB, driver string, groups ...group) []result {
	out := make([]result, len(groups))
	var mu sync.Mutex
	var ready, done sync.WaitGroup
	start := make(chan struct{})
	for g, group := range groups {
		for n := range group.clients {
			ready.Add(1)
			done.Go(func() {
				c := connect(db, driver, n)
				defer c.Close()
				ready.Done()
				<-start
				var mine result
				end := time.Now().Add(time.Duration(*seconds * float64(time.Second)))
				for turn := 1; time.Now().Before(end); turn++ {
					began := time.Now()
					if err := group.work(c, turn); err != nil {
						mine.failed++
						mine.first = err
					} else {
						mine.took = append(mine.took, time.Since(began))
					}
				}
				mu.Lock()
				defer mu.Unlock()
				out[g].took = append(out[g].took, mine.took...)
				out[g].failed += mine.failed
				if mine.first != nil {
					out[g].first = mine.first
				}
			})
		}
	}
	ready.Wait()
	close(start)
	done.Wait()
	for _, r := range out {
		slices.Sort(r.took)
	}
	return out
}

func set(c client, id, v int) error {
	r, err := c.ExecContext(ctx, "UPDATE t SET v = ? WHERE id = ?", v, id)
	if err != nil {
		return err
	}
	if n, err := r.RowsAffected(); err != nil || n != 1 {
		return fmt.Errorf("%d rows changed: %v", n, err)
	}
	return nil
}

// update changes a row, each client the one `row` says.
func update(row func(n int) int) func(client, int) error {
	return func(c client, turn int) error { return set(c, row(c.n), turn) }
}

// visit is a transaction as an application does it: it reads, thinks for 5 ms and writes two rows.
func visit(row func(n int) int) func(client, int) error {
	return func(c client, turn int) error {
		tx, err := c.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		defer tx.Rollback()
		id := row(c.n)
		inside := func(id int) error {
			_, err := tx.ExecContext(ctx, "UPDATE t SET v = ? WHERE id = ?", turn, id)
			return err
		}
		if err := inside(id); err != nil {
			return err
		}
		var v int
		if err := tx.QueryRowContext(ctx, "SELECT v FROM t WHERE id = ?", id).Scan(&v); err != nil {
			return err
		}
		if v != turn {
			return fmt.Errorf("read %d after writing %d", v, turn)
		}
		time.Sleep(5 * time.Millisecond)
		if err := inside(id + 1); err != nil {
			return err
		}
		return tx.Commit()
	}
}

// report reads the whole table. The condition is always true, and there so that SQLite does not
// read only the index.
func report(c client, _ int) error {
	var n, sum int
	if err := c.QueryRowContext(ctx, "SELECT COUNT(*), SUM(id) FROM t WHERE v >= 0").Scan(&n, &sum); err != nil {
		return err
	}
	if n != rows || sum != rows*(rows-1)/2 {
		return fmt.Errorf("%d rows that add up to %d", n, sum)
	}
	return nil
}

// whole changes every row of u at once, and same makes sure no one sees that half done.
func whole(c client, turn int) error {
	_, err := c.ExecContext(ctx, "UPDATE u SET v = ?", turn)
	return err
}

func same(c client, _ int) error {
	var low, high int
	if err := c.QueryRowContext(ctx, "SELECT MIN(v), MAX(v) FROM u").Scan(&low, &high); err != nil {
		return err
	}
	if low != high {
		return fmt.Errorf("half of a transaction: %d and %d", low, high)
	}
	return nil
}

func fill(db *sql.DB, driver string) {
	c := connect(db, driver, 0)
	defer c.Close()
	for _, table := range []string{"t", "u"} {
		_, err := c.ExecContext(ctx, "CREATE TABLE "+table+" (id BIGINT PRIMARY KEY, v INT, filler TEXT)")
		check(err)
		for from := 0; from < rows; from += 1000 {
			values := make([]string, 1000)
			for i := range values {
				values[i] = fmt.Sprintf("(%d, 0, '%s')", from+i, strings.Repeat("x", 100))
			}
			_, err := c.ExecContext(ctx, "INSERT INTO "+table+" VALUES "+strings.Join(values, ","))
			check(err)
		}
	}
}

func bench(driver string, db *sql.DB) {
	db.SetMaxIdleConns(64)
	fill(db, driver)
	fmt.Printf("\n%-46s %10s  %8s %8s %8s\n", driver, "", "half", "95%", "worst")
	show := func(name string, r result) { fmt.Printf("%-46s %v\n", name, r) }
	oneRow := func(int) int { return 7 }
	onePage := func(n int) int { return 2000 + 2*n }
	manyPages := func(n int) int { return n * apart }
	show("UPDATE, 1 client", run(db, driver, group{1, update(oneRow)})[0])
	show("UPDATE, 16 clients, the same row", run(db, driver, group{16, update(oneRow)})[0])
	show("UPDATE, 16 clients, rows of the same page", run(db, driver, group{16, update(onePage)})[0])
	show("UPDATE, 16 clients, different pages", run(db, driver, group{16, update(manyPages)})[0])
	show("transaction, 16 clients, the same row", run(db, driver, group{16, visit(oneRow)})[0])
	show("transaction, 16 clients, the same page", run(db, driver, group{16, visit(onePage)})[0])
	show("transaction, 16 clients, different pages", run(db, driver, group{16, visit(manyPages)})[0])
	show("8 clients read, no one writes", run(db, driver, group{8, report})[0])
	r := run(db, driver, group{8, report}, group{16, update(manyPages)})
	show("8 clients read, 16 write", r[0])
	show("  those writes", r[1])
	show("8 clients read a table, no one writes", run(db, driver, group{8, same})[0])
	r = run(db, driver, group{8, same}, group{2, whole})
	show("8 clients read it, 2 change all of it", r[0])
	show("  those writes", r[1])
}

const usage = `usage: go run . [-firecrest PROGRAM] [-seconds N] [-driver firecrest|sqlite]
       go run . [-firecrest PROGRAM] [-driver tds] compare_sqlite [SECONDS] [SEED]
       go run . [-firecrest PROGRAM] shop [SCALE]
       go run . [-firecrest PROGRAM] [-seconds N] [-driver firecrest|sqlite] indexes [ROWS]
       go run . [-firecrest PROGRAM] like [ROWS]
       go run . [-firecrest PROGRAM] [-seconds N] cluster [MEGABYTES]
       go run . [-firecrest PROGRAM] [-seconds N] backup [MEGABYTES]
       go run . compare_pages NEW_FOLDER
`

func main() {
	only := flag.String("driver", "", "firecrest or sqlite; both when empty. tds, for compare_sqlite, is firecrest as SQL Server")
	program := flag.String("firecrest", "../firecrest", "the server to measure")
	flag.Usage = func() {
		fmt.Fprint(os.Stderr, usage)
		flag.PrintDefaults()
	}
	flag.Parse()
	interrupted := make(chan os.Signal, 1)
	signal.Notify(interrupted, os.Interrupt, syscall.SIGPIPE)
	go func() { <-interrupted; quit(130) }()

	command := flag.Arg(0)
	switch {
	case command == "compare_sqlite" && flag.NArg() <= 3:
		length, seed, err := 20.0, rand.Int64N(1e6), error(nil)
		if flag.NArg() > 1 {
			length, err = strconv.ParseFloat(flag.Arg(1), 64)
			check(err)
		}
		if flag.NArg() > 2 {
			seed, err = strconv.ParseInt(flag.Arg(2), 10, 64)
			check(err)
		}
		compareSQLite(*program, *only, length, seed)
	case command == "shop" && flag.NArg() <= 2:
		scale, err := 1, error(nil)
		if flag.NArg() > 1 {
			scale, err = strconv.Atoi(flag.Arg(1))
			check(err)
		}
		shop(*program, max(scale, 1))
	case command == "indexes" && flag.NArg() <= 2:
		count, err := 500_000, error(nil)
		if flag.NArg() > 1 {
			count, err = strconv.Atoi(flag.Arg(1))
			check(err)
		}
		indexes(*program, *only, max(count, 1000))
	case command == "like" && flag.NArg() <= 2:
		count, err := 125_000, error(nil)
		if flag.NArg() > 1 {
			count, err = strconv.Atoi(flag.Arg(1))
			check(err)
		}
		like(*program, max(count, 1000))
	case command == "tables" && flag.NArg() == 1:
		tables(*program)
	case command == "cluster" && flag.NArg() <= 2:
		megabytes := 300
		if flag.NArg() == 2 {
			var err error
			megabytes, err = strconv.Atoi(flag.Arg(1))
			check(err)
		}
		// With less the log still has everything, and the node would join without a copy.
		cluster(*program, max(megabytes, 120))
	case command == "backup" && flag.NArg() <= 2:
		megabytes := 300
		if flag.NArg() == 2 {
			var err error
			megabytes, err = strconv.Atoi(flag.Arg(1))
			check(err)
		}
		backup(*program, max(megabytes, 10))
	case command == "compare_pages" && flag.NArg() == 2:
		comparePages(flag.Arg(1))
	case command == "":
		compareClients(*program, *only)
	default:
		flag.Usage()
		quit(1)
	}
	quit(0)
}

func compareClients(program, only string) {
	for _, driver := range []string{"firecrest", "sqlite"} {
		if only != "" && only != driver {
			continue
		}
		folder, err := os.MkdirTemp("", "bench")
		check(err)
		open := openSQLite
		if driver == "firecrest" {
			open = func(string) (*sql.DB, func(), error) { return openFirecrest(program) }
		}
		db, stop, err := open(folder)
		check(err)
		bench(driver, db)
		db.Close()
		stop()
		check(os.RemoveAll(folder))
	}
}
