package server

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
)

func list(t *testing.T, c *pgx.Conn) string {
	t.Helper()
	rows, err := c.Query(ctx, "SELECT name FROM sys_databases ORDER BY name")
	if err != nil {
		t.Fatal(err)
	}
	names, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		t.Fatal(err)
	}
	return fmt.Sprint(names)
}

func run(t *testing.T, c *pgx.Conn, q string, want string) {
	t.Helper()
	_, err := c.Exec(ctx, q)
	if (err == nil && want != "") || (err != nil && code(err) != want) {
		t.Errorf("%s: %v, want %q", q, err, want)
	}
}

// eventually waits for the server to notice that a client left.
func eventually(t *testing.T, c *pgx.Conn, q string) {
	t.Helper()
	var err error
	for range 100 {
		if _, err = c.Exec(ctx, q); err == nil {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal(q, err)
}

func value(t *testing.T, s *server, database string) (n int) {
	t.Helper()
	c := s.on(t, database)
	defer c.Close(ctx)
	if err := c.QueryRow(ctx, "SELECT n FROM t").Scan(&n); err != nil {
		t.Fatal(database, err)
	}
	return n
}

func TestDatabasesAreSeparate(t *testing.T) {
	s := start(t, t.TempDir())
	m := s.on(t, "main")
	// More than the server keeps open at once, so some must close and open again.
	const many = 70
	for i := range many {
		run(t, m, fmt.Sprintf("CREATE DATABASE d%d", i), "")
		c := s.on(t, fmt.Sprintf("d%d", i))
		run(t, c, "CREATE TABLE t (n INT)", "")
		run(t, c, fmt.Sprintf("INSERT INTO t VALUES (%d)", i), "")
		c.Close(ctx)
	}
	check := func(s *server) {
		t.Helper()
		var wg sync.WaitGroup
		for w := range 8 {
			wg.Go(func() {
				for i := w; i < many; i += 8 {
					if n := value(t, s, fmt.Sprintf("d%d", i)); n != i {
						t.Errorf("d%d has %d", i, n)
					}
				}
			})
		}
		wg.Wait()
	}
	check(s)
	run(t, m, "SELECT * FROM t", "42000")
	s.cmd.Process.Kill()
	s.cmd.Wait()
	check(start(t, s.folder))
}

func TestCreateAndDrop(t *testing.T) {
	s := start(t, t.TempDir())
	m := s.on(t, "main")
	run(t, m, "CREATE DATABASE Shop", "")
	run(t, m, "CREATE DATABASE shop", "42P04")
	run(t, m, "CREATE DATABASE main", "42P04")
	run(t, m, "CREATE DATABASE "+strings.Repeat("a", 64), "42602")
	run(t, m, "DROP DATABASE main", "0A000")
	run(t, m, "DROP DATABASE nothing", "3D000")
	run(t, m, "INSERT INTO sys_databases VALUES ('fake', NULL)", "42000")
	run(t, m, "DELETE FROM sys_databases", "42000")
	run(t, m, "CREATE TABLE sys_mine (id INT)", "42000")
	if got := list(t, m); got != "[shop]" {
		t.Error(got)
	}
	for _, name := range []string{"nothing", "../x", "a/b", ""} {
		cfg, _ := pgx.ParseConfig(s.dsn())
		cfg.Database = name
		c, err := pgx.ConnectConfig(ctx, cfg)
		if name == "" && err == nil {
			c.Close(ctx)
		} else if code(err) != "3D000" {
			t.Errorf("%q: %v", name, err)
		}
	}
	c := s.on(t, "shop")
	run(t, c, "CREATE DATABASE other", "0A000")
	run(t, c, "CREATE TABLE t (n INT)", "")
	run(t, c, "INSERT INTO t VALUES (1)", "")
	run(t, m, "DROP DATABASE shop", "55006")
	c.Close(ctx)
	eventually(t, m, "DROP DATABASE shop")
	if left, _ := filepath.Glob(filepath.Join(s.folder, "shop*")); len(left) > 0 {
		t.Error("left behind: ", left)
	}
	// The new one must not show the old one's rows, from its log or from the cache.
	run(t, m, "CREATE DATABASE shop", "")
	c = s.on(t, "shop")
	run(t, c, "SELECT * FROM t", "42000")
	run(t, c, "CREATE TABLE t (n INT)", "")
	run(t, c, "INSERT INTO t VALUES (2)", "")
	if n := value(t, s, "shop"); n != 2 {
		t.Error(n)
	}
}

func TestCopyAFile(t *testing.T) {
	dir := t.TempDir()
	old := start(t, filepath.Join(dir, "old"))
	c := old.on(t, "main")
	run(t, c, "CREATE DATABASE shop", "")
	c = old.on(t, "shop")
	run(t, c, "CREATE TABLE t (n INT)", "")
	run(t, c, "INSERT INTO t VALUES (7)", "")
	// The rows are still in the log.
	old.cmd.Process.Kill()
	old.cmd.Wait()
	file := filepath.Join(old.folder, "shop.db")
	text := filepath.Join(dir, "text")
	os.WriteFile(text, []byte("not a database"), 0o644)
	s := start(t, filepath.Join(dir, "data"))
	m := s.on(t, "main")
	run(t, m, "CREATE DATABASE a FROM '"+text+"'", "58P01")
	run(t, m, "CREATE DATABASE a FROM '"+file+"x'", "58P01")
	run(t, m, "CREATE DATABASE a FROM '"+filepath.Join(s.folder, "main.db")+"'", "58030")
	if _, err := os.Stat(text + ".log"); err == nil {
		t.Error("a log was left beside a file that is not a database")
	}
	run(t, m, "CREATE DATABASE a FROM '"+file+"'", "")
	run(t, m, "CREATE DATABASE b FROM '"+file+"'", "")
	run(t, s.on(t, "a"), "UPDATE t SET n = 8", "")
	if a, b := value(t, s, "a"), value(t, s, "b"); a != 8 || b != 7 {
		t.Error(a, b)
	}
}

// Files as a crash would leave them at each step of CREATE and DROP.
func TestInterruptedCreateAndDrop(t *testing.T) {
	s := start(t, t.TempDir())
	m := s.on(t, "main")
	run(t, m, "CREATE DATABASE a", "")
	run(t, m, "CREATE DATABASE lost", "")
	s.cmd.Process.Kill()
	s.cmd.Wait()
	at := func(name string) string { return filepath.Join(s.folder, name) }
	// Committed in main, but the file did not get its name.
	os.Remove(at("a.db.log"))
	if err := os.Rename(at("a.db"), at("a.db.new")); err != nil {
		t.Fatal(err)
	}
	os.WriteFile(at("a.db.new.log"), nil, 0o644)
	// Never committed.
	os.WriteFile(at("b.db.new"), []byte("half"), 0o644)
	// Someone's file.
	os.WriteFile(at("c.db"), []byte("precious"), 0o644)
	os.Remove(at("lost.db"))
	s = start(t, s.folder)
	m = s.on(t, "main")
	run(t, s.on(t, "a"), "CREATE TABLE t (n INT)", "")
	run(t, m, "CREATE DATABASE b", "")
	run(t, s.on(t, "b"), "CREATE TABLE t (n INT)", "")
	run(t, m, "CREATE DATABASE c", "58P02")
	if b, _ := os.ReadFile(at("c.db")); string(b) != "precious" {
		t.Error("the file was changed")
	}
	// A missing file is said, not replaced by an empty database.
	if _, err := pgx.Connect(ctx, s.dsnOf("lost")); code(err) != "XX001" {
		t.Error(err)
	}
	run(t, m, "DROP DATABASE lost", "")
}

// A damaged database does not stop the others.
func TestDamagedDatabase(t *testing.T) {
	s := start(t, t.TempDir())
	m := s.on(t, "main")
	run(t, m, "CREATE DATABASE good", "")
	run(t, m, "CREATE DATABASE bad", "")
	run(t, s.on(t, "bad"), "CREATE TABLE t (n INT)", "")
	run(t, s.on(t, "bad"), "INSERT INTO t VALUES (5)", "")
	s.cmd.Process.Kill()
	s.cmd.Wait()
	file := filepath.Join(s.folder, "bad.db")
	b, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	b[4096+30] ^= 1 // in the catalog
	os.WriteFile(file, b, 0o644)
	s = start(t, s.folder)
	if _, err := pgx.Connect(ctx, s.dsnOf("bad")); code(err) != "XX001" {
		t.Error(err)
	}
	run(t, s.on(t, "good"), "CREATE TABLE t (n INT)", "")
	s.cmd.Process.Kill()
	s.cmd.Wait()
	// Once the file is good again, the log still has what it lacked.
	b[4096+30] ^= 1 // in the catalog
	os.WriteFile(file, b, 0o644)
	s = start(t, s.folder)
	if n := value(t, s, "bad"); n != 5 {
		t.Error(n)
	}
}

// Clients come and go while databases are created and dropped.
func TestCreateAndDropUnderLoad(t *testing.T) {
	s := start(t, t.TempDir())
	var wg sync.WaitGroup
	for w := range 8 {
		wg.Go(func() {
			m, err := pgx.Connect(ctx, s.dsnOf("main"))
			if err != nil {
				t.Error(err)
				return
			}
			defer m.Close(ctx)
			for i := range 6 {
				name := fmt.Sprintf("w%d", w)
				run(t, m, "CREATE DATABASE "+name, "")
				c, err := pgx.Connect(ctx, s.dsnOf(name))
				if err != nil {
					t.Error(err)
					return
				}
				run(t, c, "CREATE TABLE t (n INT)", "")
				run(t, c, fmt.Sprintf("INSERT INTO t VALUES (%d)", i), "")
				var n int
				if err := c.QueryRow(ctx, "SELECT SUM(n) FROM t").Scan(&n); err != nil || n != i {
					t.Errorf("%s: %d, want %d, %v", name, n, i, err)
				}
				c.Close(ctx)
				eventually(t, m, "DROP DATABASE "+name)
			}
		})
	}
	wg.Wait()
	if got := list(t, s.on(t, "main")); got != "[]" {
		t.Error(got)
	}
}
