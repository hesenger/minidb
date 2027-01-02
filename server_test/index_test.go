package server

import (
	"database/sql"
	"fmt"
	"math/rand/v2"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

// sound compares every index of a database with its table, and answers how many there are,
// besides the ones of the system.
func sound(t *testing.T, s *server, database string) (n int) {
	t.Helper()
	rows, err := s.on(t, database).QueryContext(ctx, "CHECK INDEXES")
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		var table, index string
		var entries int64
		var problem *string
		if err := rows.Scan(&table, &index, &entries, &problem); err != nil {
			t.Fatal(err)
		}
		if problem != nil {
			t.Errorf("index %q of %s: %s", index, table, *problem)
		}
		if !strings.HasPrefix(table, "sys_") {
			n++
		}
	}
	if rows.Err() != nil {
		t.Fatal(rows.Err())
	}
	return n
}

// Many clients want the same keys of a unique index, and change them too: one gets each.
func TestUniqueIndexRace(t *testing.T) {
	s := fresh(t)
	p := s.pool(t, 16)
	tdsDo(t, p, "CREATE TABLE t (id INT PRIMARY KEY, a INT, b TEXT)")
	tdsDo(t, p, "CREATE UNIQUE INDEX u ON t (b, a DESC)")
	tdsDo(t, p, "INSERT INTO t VALUES (0, 999, 'x')")
	const keys = 60
	var won [keys]atomic.Int32
	var wg sync.WaitGroup
	for n := range 16 {
		wg.Go(func() {
			for k := range keys {
				q := "INSERT INTO t VALUES (@p1, @p2, 'x')"
				if n%4 == 0 {
					// The row comes from another key instead.
					tdsDo(t, p, "INSERT INTO t VALUES (@p1, @p1, 'y')", 1000+n*keys+k)
					q = "UPDATE t SET b = 'x', a = @p2 WHERE id = @p1"
				}
				_, err := p.ExecContext(ctx, q, 1000+n*keys+k, k)
				if err == nil {
					won[k].Add(1)
				} else if code(err) != "2601" {
					t.Error(err)
				}
			}
		})
	}
	wg.Wait()
	for k := range won {
		if n := won[k].Load(); n != 1 {
			t.Errorf("%d clients got key %d", n, k)
		}
	}
	if n := sound(t, s, "x"); n != 2 {
		t.Errorf("%d indexes", n)
	}
}

// Rows that no one changes are always found, while others split the pages around them, and a
// transaction that is undone leaves nothing.
func TestReadDuringSplits(t *testing.T) {
	s := fresh(t)
	p := s.pool(t, 12)
	tdsDo(t, p, "CREATE TABLE t (id INT PRIMARY KEY, a INT, b TEXT)")
	tdsDo(t, p, "CREATE INDEX i ON t (a, b)")
	for from := 0; from < 4000; from += 500 {
		var v []string
		for i := from; i < from+500; i++ {
			v = append(v, fmt.Sprintf("(%d, %d, 'still')", i*100, i*100))
		}
		tdsDo(t, p, "INSERT INTO t VALUES "+strings.Join(v, ","))
	}
	end := time.Now().Add(3 * time.Second)
	var wg sync.WaitGroup
	for n := range 4 {
		wg.Go(func() {
			for i := 0; time.Now().Before(end); i++ {
				tx, err := p.BeginTx(ctx, nil)
				if err != nil {
					t.Error(err)
					return
				}
				var v []string
				for range 20 {
					id := rand.IntN(4000)*100 + 1 + n*20 + rand.IntN(20)
					v = append(v, fmt.Sprintf("(%d, %d, 'moving %s')", id, id, strings.Repeat("z", rand.IntN(300))))
				}
				_, err = tx.ExecContext(ctx, "INSERT INTO t VALUES "+strings.Join(v, ","))
				if err == nil && i%3 == 1 {
					_, err = tx.ExecContext(ctx, "DELETE FROM t WHERE a BETWEEN @p1 AND @p1 + 5000 AND b LIKE 'moving%'", rand.IntN(400_000))
				}
				if err != nil && code(err) != "2627" && code(err) != "1205" {
					t.Error(err)
				}
				if err != nil || i%4 == 0 {
					tx.Rollback()
				} else if err := tx.Commit(); err != nil {
					t.Error(err)
				}
			}
		})
	}
	var reads atomic.Int64
	for range 6 {
		wg.Go(func() {
			for time.Now().Before(end) {
				from := rand.IntN(3900)
				var one, some int
				err := p.QueryRowContext(ctx, "SELECT COUNT(*) FROM t WHERE id = @p1", from*100).Scan(&one)
				if err == nil {
					err = p.QueryRowContext(ctx, "SELECT COUNT(*) FROM t WHERE a >= @p1 AND a < @p2 AND b = 'still'", from*100, (from+50)*100).Scan(&some)
				}
				if err != nil || one != 1 || some != 50 {
					t.Errorf("from %d: %d and %d rows, %v", from, one, some, err)
					return
				}
				reads.Add(1)
			}
		})
	}
	wg.Wait()
	t.Logf("%d reads", reads.Load())
	sound(t, s, "x")
}

// work writes in a table with indexes until the server goes away, and makes and drops one.
func work(c *sql.Conn, seed int) {
	for i := 0; ; i++ {
		id := rand.IntN(3000)
		var err error
		switch rand.IntN(12) {
		case 0:
			_, err = c.ExecContext(ctx, "DELETE FROM t WHERE id BETWEEN @p1 AND @p1 + 20", id)
		case 1, 2, 3:
			_, err = c.ExecContext(ctx, "UPDATE t SET a = @p2, b = @p3 WHERE id = @p1", id, rand.IntN(50), strings.Repeat("u", rand.IntN(1200)))
		case 4:
			if seed == 0 {
				c.ExecContext(ctx, "DROP INDEX extra ON t")
				_, err = c.ExecContext(ctx, "CREATE INDEX extra ON t (b, id DESC)")
			}
		default:
			_, err = c.ExecContext(ctx, "INSERT INTO t VALUES (@p1, @p2, @p3)", id, rand.IntN(50), fmt.Sprint(rand.IntN(1000)))
		}
		if err != nil && c.PingContext(ctx) != nil {
			return
		}
	}
}

// The server dies at any moment, and the indexes are as their tables when it is back. Without
// FIRECREST_LONG it dies a few times.
func TestIndexesAfterKill(t *testing.T) {
	folder := t.TempDir()
	s := start(t, folder)
	exec1(t, s, "main", "CREATE TABLE t (id INT PRIMARY KEY, a INT, b TEXT)", "CREATE INDEX by_a ON t (a, b)")
	times := 6
	if os.Getenv("FIRECREST_LONG") != "" {
		times = 40
	}
	for range times {
		var wg sync.WaitGroup
		for n := range 6 {
			c := s.on(t, "main")
			wg.Go(func() { work(c, n) })
		}
		time.Sleep(time.Duration(100+rand.IntN(900)) * time.Millisecond)
		s.kill()
		wg.Wait()
		s = start(t, folder)
		if n := sound(t, s, "main"); n < 2 {
			t.Errorf("%d indexes", n)
		}
	}
	if text := events(t, folder); strings.Contains(text, "indexes made again") {
		t.Errorf("a crash is not a reason to make the indexes again:\n%s", text)
	}
}

// A file that is not there, or is damaged, or is of the past, is made again, and it says so.
func TestIndexFileInDoubt(t *testing.T) {
	folder := t.TempDir()
	s := start(t, folder)
	insert := func(from int) {
		for i := from; i < from+200; i++ {
			exec1(t, s, "main", fmt.Sprintf("INSERT INTO t VALUES (%d, %d)", i, i%7))
		}
		s.end(t, syscall.SIGTERM)
	}
	exec1(t, s, "main", "CREATE TABLE t (id INT PRIMARY KEY, a INT)", "CREATE INDEX by_a ON t (a)")
	insert(0)
	// Starting brings into the files what was only in the log.
	s = start(t, folder)
	insert(200)
	file := filepath.Join(folder, "main.idx")
	past, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	s = start(t, folder)
	insert(400)
	for i, spoil := range []func() error{
		func() error { return os.Remove(file) },
		func() error { return os.WriteFile(file, past, 0o600) },
		func() error { return os.Truncate(file, 9000) },
		func() error {
			b, err := os.ReadFile(file)
			if err != nil {
				return err
			}
			b[len(b)/2] ^= 1
			return os.WriteFile(file, b, 0o600)
		},
	} {
		if err := spoil(); err != nil {
			t.Fatal(err)
		}
		s = start(t, folder)
		if n := sound(t, s, "main"); n != 2 {
			t.Errorf("%d indexes", n)
		}
		if got := values(t, s.on(t, "main"), "SELECT COUNT(*) FROM t WHERE id = 599"); got != "1" {
			t.Errorf("found %s rows", got)
		}
		if got := strings.Count(events(t, folder), "indexes made again"); got != i+1 {
			t.Errorf("%d events of %d", got, i+1)
		}
		s.end(t, syscall.SIGTERM)
	}
}

// A copy of a database brings its indexes, which are not in the copied file.
func TestCopyWithIndexes(t *testing.T) {
	old := start(t, t.TempDir())
	exec1(t, old, "main", "CREATE TABLE t (id INT PRIMARY KEY, a INT)", "CREATE UNIQUE INDEX u ON t (a DESC)", "INSERT INTO t VALUES (1, 10), (2, 20)")
	old.kill()
	s := start(t, t.TempDir())
	exec1(t, s, "main", "CREATE DATABASE copy FROM '"+filepath.Join(old.folder, "main.db")+"'")
	if n := sound(t, s, "copy"); n != 2 {
		t.Errorf("%d indexes", n)
	}
	if _, err := s.on(t, "copy").ExecContext(ctx, "INSERT INTO t VALUES (3, 20)"); code(err) != "2601" {
		t.Error(err)
	}
}

// A node that follows has the same indexes, from the copy and from the log.
func TestIndexesFollow(t *testing.T) {
	a := start(t, t.TempDir())
	exec1(t, a, "main", "CREATE TABLE t (id INT PRIMARY KEY, a INT, b TEXT)", "CREATE INDEX by_a ON t (a)", "INSERT INTO t VALUES (1, 1, 'one')")
	b := start(t, filepath.Join(t.TempDir(), "b"), "--join", tokenOf(t, a.folder))
	inSync(t, a)
	exec1(t, a, "main", "CREATE INDEX by_b ON t (b DESC, a)", "INSERT INTO t VALUES (2, 1, 'two'), (3, 2, 'three')",
		"UPDATE t SET b = 'other' WHERE id = 1", "REINDEX t", "DROP INDEX by_a ON t", "DELETE FROM t WHERE id = 3")
	inSync(t, a)
	a.kill()
	b.kill()
	for _, s := range []*server{a, b} {
		one := alone(t, s.folder)
		if n := sound(t, one, "main"); n != 2 {
			t.Errorf("%d indexes", n)
		}
		if got := values(t, one.on(t, "main"), "SELECT id FROM t WHERE b = 'other'"); got != "1" {
			t.Errorf("found %q", got)
		}
	}
}
