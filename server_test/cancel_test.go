package server

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"
)

// slow compares each row of big with every other one, which takes minutes.
const slow = "SELECT COUNT(*) FROM big a JOIN big b ON a.id + b.id < a.n"

// fillBig makes the table of slow.
func fillBig(t *testing.T, p *sql.DB) {
	t.Helper()
	tdsDo(t, p, "CREATE TABLE big (id INT PRIMARY KEY, n INT)")
	for i := range 40 {
		rows := []string{}
		for j := range 1000 {
			rows = append(rows, fmt.Sprintf("(%d, %d)", i*1000+j, j))
		}
		tdsDo(t, p, "INSERT INTO big VALUES "+strings.Join(rows, ", "))
	}
}

// Who waits for a lock can also be stopped, and the lock goes to the next one in the line.
func TestCancelWaiting(t *testing.T) {
	s := fresh(t)
	p := s.pool(t, 4)
	tdsDo(t, p, "CREATE TABLE t (id INT PRIMARY KEY, n INT)")
	tdsDo(t, p, "INSERT INTO t VALUES (1, 0)")
	tx, err := p.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.ExecContext(ctx, "UPDATE t SET n = 1 WHERE id = 1"); err != nil {
		t.Fatal(err)
	}
	c, next := s.on(t, "x"), s.on(t, "x")
	stopped, served := make(chan error, 1), make(chan error, 1)
	waits, stop := context.WithCancel(ctx)
	defer stop()
	go func() { _, err := c.ExecContext(waits, "UPDATE t SET n = 2 WHERE id = 1"); stopped <- err }()
	time.Sleep(100 * time.Millisecond)
	go func() { _, err := next.ExecContext(ctx, "UPDATE t SET n = 3 WHERE id = 1"); served <- err }()
	time.Sleep(100 * time.Millisecond)
	stop()
	select {
	case err := <-stopped:
		if !errors.Is(err, context.Canceled) {
			t.Fatal(err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("it still waits")
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if err := <-served; err != nil {
		t.Fatal(err)
	}
	var n int
	if err := p.QueryRowContext(ctx, "SELECT n FROM t WHERE id = 1").Scan(&n); err != nil || n != 3 {
		t.Fatal(n, err)
	}
}
