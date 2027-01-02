package server

import (
	"database/sql"
	"os"
	"path/filepath"
	"testing"
)

// The limit of memory holds for the whole process, as the system sees it and not as the server counts it, also in the
// work that no client asks for in rows: a copy of a database with its indexes, a backup, and a node that joins. The
// data is some times larger than the limit.
func TestTheProcessStaysInItsMemory(t *testing.T) {
	const limit, beyond = 64 << 20, 64 << 20
	small := []string{"--memory", "64"}
	old, db := freshTDS(t, small...)
	tdsDo(t, db, "CREATE TABLE sale (id INT PRIMARY KEY, item INT, note VARCHAR(1000)); CREATE INDEX by_item ON sale (item)")
	for i := range 160 {
		tdsDo(t, db, `WITH d AS (SELECT 0 AS n UNION ALL SELECT n + 1 FROM d WHERE n < 9),
			l AS (SELECT a.n + 10 * b.n + 100 * c.n + @p1 AS n FROM d a, d b, d c)
			INSERT INTO sale SELECT n, n % 5000, CONCAT(REPLICATE('note ', 180), n) FROM l`, i*1000)
	}
	within := func(what string, s *server) {
		t.Helper()
		now, most := inMemory(t, s)
		t.Logf("%s: %d MB and %d at most", what, now>>20, most>>20)
		if most > limit+beyond {
			t.Errorf("%s: the process had %d MB, with --memory %d", what, most>>20, limit>>20)
		}
	}
	within("filling", old)
	old.kill()
	from := filepath.Join(old.folder, "x.db")
	if info, err := os.Stat(from); err != nil || info.Size() < 2*limit {
		t.Fatal("the data is small", info, err)
	}

	s, _ := freshTDS(t, small...)
	tdsDo(t, s.main(t), "CREATE DATABASE copy FROM '"+from+"'")
	within("a copy", s)
	backUp(t, s.folder)
	backedUp(t, s)
	within("a backup", s)
	b := start(t, filepath.Join(t.TempDir(), "b"), append([]string{"--join", tokenOf(t, s.folder)}, small...)...)
	inSync(t, s)
	within("who joins", b)
	within("who is joined", s)
	copied, err := sql.Open("sqlserver", s.dsn("copy"))
	if err != nil {
		t.Fatal(err)
	}
	defer copied.Close()
	if got := ask(t, copied, "SELECT COUNT(*) FROM sale"); got != "160000" {
		t.Error(got)
	}
}
