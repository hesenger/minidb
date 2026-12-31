package server

import (
	"fmt"
	"math/rand/v2"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// do runs a statement and wants this tag, or this code when it fails.
func do(t *testing.T, c *pgx.Conn, q, want string) {
	t.Helper()
	tag, err := c.Exec(ctx, q)
	got := tag.String()
	if err != nil {
		got = code(err)
	}
	if got != want {
		t.Fatalf("%s: %s (%v), want %s", q, got, err, want)
	}
}

// later runs a statement that has to wait. The function it answers wants the result.
func later(t *testing.T, c *pgx.Conn, q string) func(want string) {
	t.Helper()
	done := make(chan string, 1)
	go func() {
		tag, err := c.Exec(ctx, q)
		if err != nil {
			done <- code(err)
		} else {
			done <- tag.String()
		}
	}()
	select {
	case got := <-done:
		t.Fatalf("%s: %s without waiting", q, got)
	case <-time.After(150 * time.Millisecond):
	}
	return func(want string) {
		t.Helper()
		select {
		case got := <-done:
			if got != want {
				t.Fatalf("%s: %s, want %s", q, got, want)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("%s: still waiting", q)
		}
	}
}

func one(t *testing.T, c *pgx.Conn, q string) (n int) {
	t.Helper()
	if err := c.QueryRow(ctx, q).Scan(&n); err != nil {
		t.Fatalf("%s: %v", q, err)
	}
	return n
}

func wants(t *testing.T, c *pgx.Conn, q string, want int) {
	t.Helper()
	if n := one(t, c, q); n != want {
		t.Fatalf("%s: %d, want %d", q, n, want)
	}
}

// filled has the table t with rows 0 to n-1, some 90 in each page.
func filled(t *testing.T, s *server, n int) *pgx.Conn {
	t.Helper()
	c := s.on(t, "x")
	do(t, c, "CREATE TABLE t (id INT PRIMARY KEY, v INT, x TEXT)", "CREATE TABLE")
	rows := make([]string, n)
	for i := range rows {
		rows[i] = fmt.Sprintf("(%d, 0, 'row %d')", i, i)
	}
	do(t, c, "INSERT INTO t VALUES "+strings.Join(rows, ","), fmt.Sprintf("INSERT 0 %d", n))
	return c
}

func TestTransaction(t *testing.T) {
	s := fresh(t)
	a := filled(t, s, 200)
	b := s.on(t, "x")
	do(t, a, "BEGIN", "BEGIN")
	do(t, a, "UPDATE t SET v = 1 WHERE id < 10", "UPDATE 10")
	do(t, a, "INSERT INTO t VALUES (500, 1, 'new')", "INSERT 0 1")
	do(t, a, "DELETE FROM t WHERE id = 3", "DELETE 1")
	do(t, a, "UPDATE t SET v = 2 WHERE id = 500", "UPDATE 1")
	// It sees its own changes, in every kind of query, and no one else does.
	wants(t, a, "SELECT COUNT(*) FROM t", 200)
	wants(t, a, "SELECT COUNT(*) FROM t WHERE v > 0", 10)
	wants(t, a, "SELECT SUM(v) FROM t", 11)
	wants(t, a, "SELECT COUNT(*) FROM t JOIN t u ON u.id = t.id WHERE u.v = 2", 1)
	wants(t, b, "SELECT COUNT(*) FROM t WHERE v > 0", 0)
	wants(t, b, "SELECT COUNT(*) FROM t WHERE id = 3", 1)
	do(t, a, "COMMIT", "COMMIT")
	wants(t, b, "SELECT SUM(v) FROM t", 11)
	wants(t, b, "SELECT COUNT(*) FROM t WHERE id = 3", 0)

	do(t, a, "START TRANSACTION ISOLATION LEVEL READ COMMITTED", "BEGIN")
	do(t, a, "DELETE FROM t", "DELETE 200")
	do(t, a, "INSERT INTO t VALUES (7, 9, 'again')", "INSERT 0 1")
	wants(t, a, "SELECT COUNT(*) FROM t", 1)
	do(t, a, "ROLLBACK", "ROLLBACK")
	wants(t, a, "SELECT COUNT(*) FROM t", 200)
	do(t, a, "INSERT INTO t VALUES (7, 9, 'again')", "23505")

	// After an error only the end is accepted, and nothing stays.
	do(t, a, "BEGIN", "BEGIN")
	do(t, a, "UPDATE t SET v = 100", "UPDATE 200")
	do(t, a, "INSERT INTO t VALUES (7, 9, 'again')", "23505")
	do(t, a, "SELECT id FROM t", "25P02")
	do(t, a, "COMMIT", "ROLLBACK")
	wants(t, a, "SELECT MAX(v) FROM t", 2)
	do(t, a, "BEGIN", "BEGIN")
	do(t, a, "CREATE TABLE u (id INT)", "25001")
	do(t, a, "ROLLBACK", "ROLLBACK")
	do(t, a, "BEGIN ISOLATION LEVEL SERIALIZABLE", "42000")

	// A client that leaves gives up its transaction, and its locks.
	c := s.on(t, "x")
	do(t, c, "BEGIN", "BEGIN")
	do(t, c, "UPDATE t SET v = 50 WHERE id = 1", "UPDATE 1")
	c.Close(ctx)
	do(t, b, "UPDATE t SET v = 60 WHERE id = 1 AND v = 1", "UPDATE 1")

	// What was committed, and only that, is there after a crash.
	do(t, a, "BEGIN", "BEGIN")
	do(t, a, "UPDATE t SET v = 70 WHERE id = 2", "UPDATE 1")
	do(t, b, "UPDATE t SET v = 80 WHERE id = 4", "UPDATE 1")
	before := one(t, b, "SELECT SUM(v) FROM t")
	s.cmd.Process.Kill()
	s.cmd.Wait()
	wants(t, start(t, s.folder).on(t, "x"), "SELECT SUM(v) FROM t", before)
}

func TestRowLocks(t *testing.T) {
	s := fresh(t)
	a := filled(t, s, 1000)
	b, r := s.on(t, "x"), s.on(t, "x")
	do(t, a, "BEGIN", "BEGIN")
	do(t, a, "UPDATE t SET v = 1 WHERE id = 5", "UPDATE 1")
	// The next row, in the same page, and one in another page are free, and so are the reads.
	do(t, b, "UPDATE t SET v = 1 WHERE id = 6", "UPDATE 1")
	do(t, b, "UPDATE t SET v = 1 WHERE id = 900", "UPDATE 1")
	do(t, b, "DELETE FROM t WHERE id = 7", "DELETE 1")
	wants(t, r, "SELECT v FROM t WHERE id = 5", 0)

	// The same row waits, and then is tested again as it became.
	same := later(t, b, "UPDATE t SET v = 2 WHERE id = 5 AND v = 0")
	wants(t, r, "SELECT COUNT(*) FROM t WHERE v = 0", 997)
	do(t, a, "COMMIT", "COMMIT")
	same("UPDATE 0")

	// Undone, it is as before.
	do(t, a, "BEGIN", "BEGIN")
	do(t, a, "UPDATE t SET v = 3 WHERE id = 5", "UPDATE 1")
	same = later(t, b, "UPDATE t SET v = 4 WHERE id = 5 AND v = 1")
	do(t, a, "ROLLBACK", "ROLLBACK")
	same("UPDATE 1")

	// A row that grew left its page. Who waited for it finds it, with the other columns as they are now.
	do(t, a, "BEGIN", "BEGIN")
	do(t, a, "UPDATE t SET x = '"+strings.Repeat("y", 3000)+"', v = 5 WHERE id = 5", "UPDATE 1")
	same = later(t, b, "UPDATE t SET v = 6 WHERE id = 5")
	do(t, a, "COMMIT", "COMMIT")
	same("UPDATE 1")
	wants(t, r, "SELECT COUNT(*) FROM t WHERE v = 6 AND x = '"+strings.Repeat("y", 3000)+"'", 1)

	// Deleted, there is nothing to change.
	do(t, a, "BEGIN", "BEGIN")
	do(t, a, "DELETE FROM t WHERE id = 5", "DELETE 1")
	same = later(t, b, "DELETE FROM t WHERE id = 5")
	do(t, a, "COMMIT", "COMMIT")
	same("DELETE 0")

	// The same key waits for the first to end: taken if it stays, free if not.
	for _, end := range []string{"COMMIT", "ROLLBACK"} {
		do(t, a, "BEGIN", "BEGIN")
		do(t, a, "INSERT INTO t VALUES (2000, 0, '')", "INSERT 0 1")
		do(t, b, "INSERT INTO t VALUES (2001, 0, '')", "INSERT 0 1")
		same = later(t, b, "INSERT INTO t VALUES (2000, 1, '')")
		do(t, a, end, end)
		if end == "COMMIT" {
			same("23505")
			do(t, b, "DELETE FROM t WHERE id >= 2000", "DELETE 2")
		} else {
			same("INSERT 0 1")
		}
	}
}

func TestDeadlock(t *testing.T) {
	s := fresh(t)
	a := filled(t, s, 10)
	b, c := s.on(t, "x"), s.on(t, "x")
	for i, x := range []*pgx.Conn{a, b, c} {
		do(t, x, "BEGIN", "BEGIN")
		do(t, x, fmt.Sprintf("UPDATE t SET v = %d WHERE id = %d", i+1, i), "UPDATE 1")
	}
	first := later(t, a, "UPDATE t SET v = 1 WHERE id = 1")
	second := later(t, b, "UPDATE t SET v = 2 WHERE id = 2")
	// The third would close the circle. It is undone at once, which frees the second.
	do(t, c, "UPDATE t SET v = 3 WHERE id = 0", "40P01")
	second("UPDATE 1")
	do(t, b, "COMMIT", "COMMIT")
	first("UPDATE 1")
	do(t, a, "COMMIT", "COMMIT")
	do(t, c, "ROLLBACK", "ROLLBACK")
	wants(t, c, "SELECT SUM(v) FROM t", 1+1+2)
}

// Money goes between accounts while others add it up: no total may differ, nor may a transfer be
// lost. The accounts are few, so that clients meet in the same rows and in the same page.
func TestTransfers(t *testing.T) {
	const accounts, clients, each = 40, 12, 60
	s := fresh(t)
	filled(t, s, accounts)
	p := s.pool(t, clients+4)
	must(t, p, "UPDATE t SET v = 1000")
	must(t, p, "CREATE TABLE done (id INT PRIMARY KEY)")
	var deadlocks, sums atomic.Int64
	stop := make(chan struct{})
	var readers, writers sync.WaitGroup
	for range 4 {
		readers.Go(func() {
			for {
				select {
				case <-stop:
					return
				default:
				}
				var n int
				if err := p.QueryRow(ctx, "SELECT SUM(v) FROM t").Scan(&n); err != nil || n != accounts*1000 {
					t.Errorf("sum %d %v", n, err)
					return
				}
				sums.Add(1)
			}
		})
	}
	for w := range clients {
		writers.Go(func() {
			for i := range each {
				for {
					err := transfer(p, w*each+i, rand.IntN(accounts), rand.IntN(accounts))
					if err == nil {
						break
					}
					if code(err) != "40P01" {
						t.Error(err)
						return
					}
					deadlocks.Add(1)
				}
			}
		})
	}
	writers.Wait()
	close(stop)
	readers.Wait()
	t.Logf("%d transfers, %d deadlocks, %d sums", clients*each, deadlocks.Load(), sums.Load())
	s.cmd.Process.Kill()
	s.cmd.Wait()
	c := start(t, s.folder).on(t, "x")
	wants(t, c, "SELECT SUM(v) FROM t", accounts*1000)
	wants(t, c, "SELECT COUNT(*) FROM t", accounts)
	wants(t, c, "SELECT COUNT(*) FROM done", clients*each)
}

// transfer takes 1 from an account and gives it to another. There is no arithmetic in SET, so it
// changes only what it read, and tries again when someone was faster.
func transfer(p *pgxpool.Pool, id, from, to int) error {
	return pgx.BeginFunc(ctx, p, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, "INSERT INTO done VALUES ($1)", id); err != nil {
			return err
		}
		for _, x := range []struct{ id, by int }{{from, -1}, {to, 1}} {
			for {
				var v int
				if err := tx.QueryRow(ctx, "SELECT v FROM t WHERE id = $1", x.id).Scan(&v); err != nil {
					return err
				}
				tag, err := tx.Exec(ctx, "UPDATE t SET v = $1 WHERE id = $2 AND v = $3", v+x.by, x.id, v)
				if err != nil {
					return err
				}
				if tag.RowsAffected() == 1 {
					break
				}
			}
		}
		return nil
	})
}

// Clients that change rows of the same page, and then of different pages, never wait for each other.
func TestSamePage(t *testing.T) {
	const clients = 8
	s := fresh(t)
	filled(t, s, 2000)
	for _, step := range []int{1, 200} {
		conns := make([]*pgx.Conn, clients)
		for i := range conns {
			conns[i] = s.on(t, "x")
			do(t, conns[i], "BEGIN", "BEGIN")
			do(t, conns[i], fmt.Sprintf("UPDATE t SET v = %d WHERE id = %d", step, i*step), "UPDATE 1")
		}
		// All are open at once. They end in the opposite order.
		for i := range conns {
			do(t, conns[clients-1-i], "COMMIT", "COMMIT")
		}
		wants(t, conns[0], fmt.Sprintf("SELECT COUNT(*) FROM t WHERE v = %d", step), clients)
	}
}

func TestLockTimeout(t *testing.T) {
	s := fresh(t)
	a := filled(t, s, 10)
	b, c := s.on(t, "x"), s.on(t, "x")
	do(t, b, "SET lock_timeout = 400", "SET")
	do(t, a, "BEGIN", "BEGIN")
	do(t, a, "UPDATE t SET v = 1 WHERE id = 1", "UPDATE 1")

	// Waits for the time it was given, and no more. The whole transaction is undone.
	do(t, b, "BEGIN", "BEGIN")
	do(t, b, "UPDATE t SET v = 2 WHERE id = 2", "UPDATE 1")
	began := time.Now()
	gone := later(t, b, "UPDATE t SET v = 2 WHERE id = 1")
	next := later(t, c, "UPDATE t SET v = 3 WHERE id = 1")
	gone("55P03")
	if took := time.Since(began); took < 400*time.Millisecond || took > 900*time.Millisecond {
		t.Errorf("gave up after %s", took)
	}
	do(t, b, "SELECT id FROM t", "25P02")
	// Its other lock is free before it says ROLLBACK.
	do(t, a, "UPDATE t SET v = 1 WHERE id = 2", "UPDATE 1")
	do(t, b, "ROLLBACK", "ROLLBACK")

	// Who gave up left the line, so the next one gets the lock, and its own limit still counts.
	do(t, a, "COMMIT", "COMMIT")
	next("UPDATE 1")
	wants(t, a, "SELECT v FROM t WHERE id = 1", 3)
	wants(t, a, "SELECT v FROM t WHERE id = 2", 1)
	do(t, b, "UPDATE t SET v = 4 WHERE id = 1", "UPDATE 1")

	// A lock that comes in time is used, also for a key.
	do(t, a, "BEGIN", "BEGIN")
	do(t, a, "INSERT INTO t VALUES (50, 0, '')", "INSERT 0 1")
	inTime := later(t, b, "INSERT INTO t VALUES (50, 0, '')")
	do(t, a, "ROLLBACK", "ROLLBACK")
	inTime("INSERT 0 1")

	do(t, b, "SET lock_timeout TO 0", "SET")
	do(t, a, "BEGIN", "BEGIN")
	do(t, a, "UPDATE t SET v = 5 WHERE id = 1", "UPDATE 1")
	forever := later(t, b, "UPDATE t SET v = 6 WHERE id = 1")
	time.Sleep(600 * time.Millisecond)
	do(t, a, "COMMIT", "COMMIT")
	forever("UPDATE 1")
}

// Locks that come at the same moment as the limit are neither lost nor given twice.
func TestLockTimeoutRace(t *testing.T) {
	s := fresh(t)
	filled(t, s, 1)
	var won, late atomic.Int64
	var wg sync.WaitGroup
	for range 12 {
		c := s.on(t, "x")
		do(t, c, "SET lock_timeout = 8", "SET")
		wg.Go(func() {
			for end := time.Now().Add(2 * time.Second); time.Now().Before(end); {
				_, err := c.Exec(ctx, "UPDATE t SET v = 1 WHERE id = 0")
				if err == nil {
					won.Add(1)
				} else if code(err) == "55P03" {
					late.Add(1)
				} else {
					t.Error(err)
					return
				}
			}
		})
	}
	wg.Wait()
	t.Logf("%d in time, %d late", won.Load(), late.Load())
	if won.Load() == 0 || late.Load() == 0 {
		t.Error("there was no race")
	}
	do(t, s.on(t, "x"), "UPDATE t SET v = 2 WHERE id = 0", "UPDATE 1")
}
