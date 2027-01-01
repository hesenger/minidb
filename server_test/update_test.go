package server

import (
	"fmt"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"minidb/arbiter/standin"
)

// before is the program of an earlier commit, given in MINIDB_BEFORE.
func before(t *testing.T) string {
	t.Helper()
	p := os.Getenv("MINIDB_BEFORE")
	if p == "" {
		t.Skip("MINIDB_BEFORE has no program of an earlier version")
	}
	return p
}

// oldPair is a cluster made by the version before.
func oldPair(t *testing.T, old string) (a, b *server) {
	t.Helper()
	a = startWith(t, old, t.TempDir())
	out, err := exec.Command(old, a.folder, "--token", freeAddress(t)).Output()
	if err != nil {
		t.Fatal(err)
	}
	b = startWith(t, old, filepath.Join(t.TempDir(), "b"), "--join", strings.TrimSpace(string(out)))
	inSync(t, a)
	exec1(t, a, "main", "CREATE DATABASE x", "CREATE TABLE t (id INT PRIMARY KEY, name TEXT)", "INSERT INTO t VALUES (0, 'old')")
	return a, b
}

// bothHave looks at the disk of each node alone.
func bothHave(t *testing.T, a, b *server, rows int) {
	t.Helper()
	a.kill()
	b.kill()
	for _, s := range []*server{a, b} {
		if got := values(t, alone(t, s.folder).on(t, "main"), "SELECT COUNT(*) FROM t"); got != fmt.Sprint(rows) {
			t.Errorf("%s has %s rows and not %d", s.folder, got, rows)
		}
	}
}

// Each node changes at its time, the follower first, and everything it does is copied.
func TestUpdateOneByOne(t *testing.T) {
	old := before(t)
	a, b := oldPair(t, old)
	b.kill()
	exec1(t, a, "main", "INSERT INTO t VALUES (1, 'alone')")
	b = restart(t, b)
	inSync(t, a)
	exec1(t, a, "main", "INSERT INTO t VALUES (2, 'old leader')")
	a.kill()
	a = restart(t, a)
	inSync(t, a)
	exec1(t, a, "main", "INSERT INTO t VALUES (3, 'both new')")
	bothHave(t, a, b, 4)
}

// The leader first, and a follower of the version before.
func TestUpdateLeaderFirst(t *testing.T) {
	old := before(t)
	a, b := oldPair(t, old)
	a.kill()
	a = restart(t, a)
	inSync(t, a)
	exec1(t, a, "main", "INSERT INTO t VALUES (1, 'new leader')")
	b.kill()
	nodes(t, a, "1 leader in sync;2 follower away")
	exec1(t, a, "main", "INSERT INTO t VALUES (2, 'alone')")
	b = startWith(t, old, b.folder)
	inSync(t, a)
	exec1(t, a, "main", "INSERT INTO t VALUES (3, 'again')")
	b.kill()
	b = restart(t, b)
	inSync(t, a)
	exec1(t, a, "main", "INSERT INTO t VALUES (4, 'both new')")
	bothHave(t, a, b, 5)
}

// What a new leader makes, with names of types that the version before does not know, is there for the
// follower once it has the new program. What the old files have stays as it was.
func TestUpdateNamesOfTypes(t *testing.T) {
	old := before(t)
	a, b := oldPair(t, old)
	exec1(t, a, "main", "CREATE TABLE wide (n INT)", "INSERT INTO wide VALUES (4000000000)", "CREATE VIEW v AS SELECT n FROM wide")
	a.kill()
	a = restart(t, a)
	inSync(t, a)
	exec1(t, a, "main", "CREATE TABLE named (i INT, s VARCHAR(3), u UUID)", "INSERT INTO named VALUES (1, 'abc', '3F2504E0-4F89-11D3-9A0C-0305E82C3301')", "INSERT INTO wide VALUES (5000000000)")
	inSync(t, a)
	b.kill()
	b = restart(t, b)
	inSync(t, a)
	a.kill()
	b.kill()
	for _, s := range []*server{a, b} {
		c := alone(t, s.folder).on(t, "main")
		if got := values(t, c, "SELECT SUM(n) FROM v"); got != "9000000000" {
			t.Errorf("%s: %s", s.folder, got)
		}
		if got := values(t, c, "SELECT s, CAST(u AS VARCHAR(36)) FROM named WHERE i = 1"); got != "abc 3f2504e0-4f89-11d3-9a0c-0305e82c3301" {
			t.Errorf("%s: %s", s.folder, got)
		}
		if _, err := c.Exec(ctx, "INSERT INTO named VALUES (4000000000, '', NULL)"); err == nil {
			t.Error("more than an INT was kept")
		}
	}
}

// Both killed while they write, and both new.
func TestUpdateAfterKill(t *testing.T) {
	old := before(t)
	a, b := oldPair(t, old)
	c := a.on(t, "main")
	done := make(chan int)
	go func() {
		n := 0
		for {
			if _, err := c.Exec(ctx, fmt.Sprintf("INSERT INTO t VALUES (%d, '%s')", n+1, strings.Repeat("x", 500))); err != nil {
				done <- n
				return
			}
			n++
		}
	}()
	time.Sleep(700 * time.Millisecond)
	signal(a, 9)
	signal(b, 9)
	sure := <-done
	a.cmd.Wait()
	b.cmd.Wait()
	a, b = restart(t, a), restart(t, b)
	inSync(t, a)
	rows := 0
	fmt.Sscan(values(t, a.on(t, "main"), "SELECT COUNT(*) FROM t"), &rows)
	if sure == 0 || rows < sure+1 || rows > sure+2 {
		t.Errorf("%d rows after %d confirmed", rows, sure+1)
	}
	bothHave(t, a, b, rows)
}

// A node of the version before the arbiter cannot be in a cluster that has one, and says so.
func TestOldProgramWithArbiter(t *testing.T) {
	old := before(t)
	a, b := oldPair(t, old)
	a.kill()
	a = restart(t, a)
	arbiter := standin.New(arbiterKey)
	s := httptest.NewServer(arbiter)
	defer s.Close()
	give(t, a, s.URL)
	knows(t, a, s.URL)
	for end := time.Now().Add(10 * time.Second); !strings.Contains(events(t, a.folder), "too old for a cluster with an arbiter"); time.Sleep(50 * time.Millisecond) {
		if time.Now().After(end) {
			t.Skip("the program in MINIDB_BEFORE is not that old")
		}
	}
	nodes(t, a, "1 leader in sync;2 follower away")
	exec1(t, a, "main", "INSERT INTO t VALUES (1, 'alone')")
	b.kill()
	b = restart(t, b)
	inSync(t, a)
	knows(t, b, s.URL)
	bothHave(t, a, b, 2)
}
