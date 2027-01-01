package server

import (
	"fmt"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
)

// What a client sees is the same in a node that passes it on.
func TestThroughTheFollower(t *testing.T) {
	throughFollower = true
	defer func() { throughFollower = false }()
	for name, test := range map[string]func(*testing.T){
		"types": TestTypes, "errors": TestErrors, "reads": TestReadsNeverSeeHalf, "limit": TestClientLimit, "database/sql": TestDatabaseSQL,
		"broken bytes": TestBrokenBytes, "stalled client": TestStalledClient, "transaction": TestTransaction, "row locks": TestRowLocks,
		"deadlock": TestDeadlock, "transfers": TestTransfers, "lock timeout": TestLockTimeout, "expressions": TestExpressions,
	} {
		t.Run(name, test)
	}
}

// A large answer and a large statement, at the same time in both directions.
func TestPassingALot(t *testing.T) {
	_, b := pair(t)
	c := b.on(t, "main")
	exec1(t, b, "main", "CREATE TABLE t (id INT PRIMARY KEY, x TEXT)")
	want := 0
	for i := range 20 {
		var q strings.Builder
		q.WriteString("INSERT INTO t VALUES ")
		for j := range 1000 {
			if j > 0 {
				q.WriteString(", ")
			}
			fmt.Fprintf(&q, "(%d, '%s')", i*1000+j, strings.Repeat(string(rune('a'+j%26)), 1000))
		}
		if _, err := c.Exec(ctx, q.String()); err != nil {
			t.Fatal(err)
		}
		want += 1000
	}
	// Longer without a word than a node may be.
	time.Sleep(6 * time.Second)
	rows, err := c.Query(ctx, "SELECT id, x FROM t")
	if err != nil {
		t.Fatal(err)
	}
	got := 0
	for rows.Next() {
		var id int
		var x string
		if err := rows.Scan(&id, &x); err != nil {
			t.Fatal(err)
		}
		if x != strings.Repeat(string(rune('a'+id%1000%26)), 1000) {
			t.Fatalf("row %d is not what was written", id)
		}
		got++
	}
	if rows.Err() != nil || got != want {
		t.Errorf("%d rows of %d: %v", got, want, rows.Err())
	}
	// The last words of a connection that the leader ends.
	for range 20 {
		if _, err := pgx.Connect(ctx, b.dsnOf("nowhere")); code(err) != "3D000" {
			t.Errorf("a database that does not exist: %v", err)
		}
	}
}

// Whoever held a lock through a node that disappears does not hold it for ever, and a client whose
// leader froze is told.
func TestPassingEnds(t *testing.T) {
	for name, stop := range map[string]func(*server){
		"killed": func(s *server) { s.kill() },
		// As a machine without power: nothing closes the connection.
		"frozen": func(s *server) { signal(s, syscall.SIGSTOP) },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			a, b := pair(t)
			exec1(t, b, "main", "CREATE TABLE t (id INT PRIMARY KEY, v INT)", "INSERT INTO t VALUES (1, 0)")
			holder := b.on(t, "main")
			do(t, holder, "BEGIN", "BEGIN")
			do(t, holder, "UPDATE t SET v = 1 WHERE id = 1", "UPDATE 1")
			stop(b)
			limit, done := contextFor(20 * time.Second)
			defer done()
			c := a.on(t, "main")
			for {
				_, err := c.Exec(limit, "UPDATE t SET v = 2 WHERE id = 1")
				if err == nil {
					break
				}
				if limit.Err() != nil {
					t.Fatal("the lock is still held: ", err)
				}
			}
			wants(t, c, "SELECT v FROM t", 2)
		})
		t.Run("leader "+name, func(t *testing.T) {
			t.Parallel()
			a, b := pair(t)
			c := b.on(t, "main")
			stop(a)
			began := time.Now()
			limit, done := contextFor(20 * time.Second)
			defer done()
			if _, err := c.Exec(limit, "SELECT 1"); err == nil || limit.Err() != nil {
				t.Errorf("a client without its leader: %v", err)
			}
			if d := time.Since(began); d > 7*time.Second {
				t.Errorf("it took %v to tell", d)
			}
			// Nobody leads: it says who should.
			if _, err := pgx.Connect(limit, b.dsnOf("main")); code(err) != "57P03" || !strings.Contains(err.Error(), "node 1, at 127.0.0.1") {
				t.Errorf("a new client: %v", err)
			}
			if name == "frozen" {
				signal(a, syscall.SIGCONT)
			} else {
				a = restart(t, a)
			}
			inSync(t, b)
		})
	}
}

// A client that comes while nobody leads, for a moment, only waits.
func TestPassingWaitsForALeader(t *testing.T) {
	t.Parallel()
	a, b := pair(t)
	a.kill()
	done := make(chan error)
	go func() {
		c, err := pgx.Connect(ctx, b.dsnOf("main"))
		if err == nil {
			err = c.Close(ctx)
		}
		done <- err
	}()
	time.Sleep(time.Second)
	restart(t, a)
	if err := <-done; err != nil {
		t.Error(err)
	}
}

// A leader of before this existed takes no clients from here, and the client is told where it is.
func TestPassingToAnOlderLeader(t *testing.T) {
	a, b := oldPair(t, before(t))
	b.kill()
	b = restart(t, b)
	inSync(t, a)
	token, err := command(a.folder, "--token")
	if err != nil {
		t.Fatal(token)
	}
	address, _, _ := strings.Cut(token, "/")
	if c, err := pgx.Connect(ctx, b.dsnOf("main")); err == nil {
		c.Close(ctx)
	} else if code(err) != "57P03" || !strings.Contains(err.Error(), address) {
		t.Errorf("a client got %v", err)
	}
}
