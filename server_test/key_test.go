package server

import (
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// Many clients want the same keys: each key must have one owner, also after kill -9.
func TestContestedKey(t *testing.T) {
	s := fresh(t)
	p := s.pool(t, 20)
	tdsDo(t, p, "CREATE TABLE t (id INT PRIMARY KEY, who INT)")
	const keys = 60
	var won atomic.Int64
	var wg sync.WaitGroup
	for q := range 20 {
		wg.Go(func() {
			for id := range keys {
				if _, err := p.ExecContext(ctx, "INSERT INTO t VALUES (@p1, @p2)", id, q); err == nil {
					won.Add(1)
				} else if code(err) != "2627" {
					t.Error(err)
				}
			}
		})
	}
	wg.Wait()
	s.cmd.Process.Kill()
	s.cmd.Wait()
	p = start(t, s.folder).pool(t, 1)
	var n, lowest, highest int
	if err := p.QueryRowContext(ctx, "SELECT COUNT(*), MIN(id), MAX(id) FROM t").Scan(&n, &lowest, &highest); err != nil {
		t.Fatal(err)
	}
	if won.Load() != keys || n != keys || lowest != 0 || highest != keys-1 {
		t.Errorf("%d won, %d rows from %d to %d", won.Load(), n, lowest, highest)
	}
	if _, err := p.ExecContext(ctx, "INSERT INTO t VALUES (5, 1)"); code(err) != "2627" {
		t.Error("after reopening: ", err)
	}
}

func TestKeyCost(t *testing.T) {
	s := fresh(t)
	p := s.pool(t, 1)
	tdsDo(t, p, "CREATE TABLE t (id INT PRIMARY KEY, x TEXT)")
	const total, batch = 500_000, 10_000
	for i := 0; i < total; i += batch {
		var b strings.Builder
		b.WriteString("INSERT INTO t VALUES ")
		for j := range batch {
			if j > 0 {
				b.WriteByte(',')
			}
			fmt.Fprintf(&b, "(%d,'%s')", i+j, strings.Repeat("x", 100))
		}
		tdsDo(t, p, b.String())
	}
	began := time.Now()
	for i := range 200 {
		tdsDo(t, p, "INSERT INTO t VALUES (@p1, 'fresh')", total+i)
	}
	added := time.Since(began) / 200
	began = time.Now()
	for i := range 10 {
		if _, err := p.ExecContext(ctx, "INSERT INTO t VALUES (@p1, 'x')", total-1-i); code(err) != "2627" {
			t.Fatal(err)
		}
	}
	t.Logf("%d rows: new key %s, repeated key %s", total, added, time.Since(began)/10)
	p.Close()
	s.cmd.Process.Kill()
	s.cmd.Wait()
	p = start(t, s.folder).pool(t, 1)
	began = time.Now()
	tdsDo(t, p, "INSERT INTO t VALUES (-1, 'x')")
	t.Logf("first insert after opening, which builds the filter: %s", time.Since(began))
}
