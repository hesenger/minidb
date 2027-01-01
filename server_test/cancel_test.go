package server

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// slow compares each row of big with every other one, which takes minutes.
const slow = "SELECT COUNT(*) FROM big a JOIN big b ON a.id + b.id < a.n"

// fillBig makes the table of slow.
func fillBig(t *testing.T, p *pgxpool.Pool) {
	t.Helper()
	must(t, p, "CREATE TABLE big (id INT PRIMARY KEY, n INT)")
	for i := range 40 {
		rows := []string{}
		for j := range 1000 {
			rows = append(rows, fmt.Sprintf("(%d, %d)", i*1000+j, j))
		}
		must(t, p, "INSERT INTO big VALUES "+strings.Join(rows, ", "))
	}
}

// A client stops what it runs from another connection, which needs the secret of its own.
func TestCancel(t *testing.T) {
	s := fresh(t)
	p := s.pool(t, 4)
	fillBig(t, p)
	c := s.on(t, "x")
	for _, q := range []string{slow, "SELECT a.id FROM big a JOIN big b ON a.id + b.id < a.n ORDER BY a.id"} {
		done := make(chan error, 1)
		go func() { _, err := c.Exec(ctx, q); done <- err }()
		time.Sleep(200 * time.Millisecond)
		// With another secret nothing happens.
		other := s.on(t, "x")
		if err := other.PgConn().CancelRequest(ctx); err != nil {
			t.Fatal(err)
		}
		select {
		case err := <-done:
			t.Fatal("it ended by itself:", err)
		case <-time.After(300 * time.Millisecond):
		}
		began := time.Now()
		if err := c.PgConn().CancelRequest(ctx); err != nil {
			t.Fatal(err)
		}
		if err := <-done; code(err) != "57014" || time.Since(began) > time.Second {
			t.Fatal(err, time.Since(began))
		}
	}
	// A late one does nothing, and the connection goes on.
	if err := c.PgConn().CancelRequest(ctx); err != nil {
		t.Fatal(err)
	}
	var n int
	if err := c.QueryRow(ctx, "SELECT COUNT(*) FROM big").Scan(&n); err != nil || n != 40000 {
		t.Fatal(n, err)
	}
}

// Who waits for a lock can also be stopped, and the lock goes to the next one in the line.
func TestCancelWaiting(t *testing.T) {
	s := fresh(t)
	p := s.pool(t, 4)
	must(t, p, "CREATE TABLE t (id INT PRIMARY KEY, n INT)")
	must(t, p, "INSERT INTO t VALUES (1, 0)")
	tx, err := p.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, "UPDATE t SET n = 1 WHERE id = 1"); err != nil {
		t.Fatal(err)
	}
	c, next := s.on(t, "x"), s.on(t, "x")
	stopped, served := make(chan error, 1), make(chan error, 1)
	go func() { _, err := c.Exec(ctx, "UPDATE t SET n = 2 WHERE id = 1"); stopped <- err }()
	time.Sleep(100 * time.Millisecond)
	go func() { _, err := next.Exec(ctx, "UPDATE t SET n = 3 WHERE id = 1"); served <- err }()
	time.Sleep(100 * time.Millisecond)
	if err := c.PgConn().CancelRequest(ctx); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-stopped:
		if code(err) != "57014" {
			t.Fatal(err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("it still waits")
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if err := <-served; err != nil {
		t.Fatal(err)
	}
	var n int
	if err := p.QueryRow(context.Background(), "SELECT n FROM t WHERE id = 1").Scan(&n); err != nil || n != 3 {
		t.Fatal(n, err)
	}
}
