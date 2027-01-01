package server

import (
	"context"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
)

func (s *server) kill() { s.cmd.Process.Kill(); s.cmd.Wait() }

// logged is the size of the log, and how many segments it has.
func logged(t *testing.T, folder string) (size int64, segments int) {
	t.Helper()
	files, err := filepath.Glob(filepath.Join(folder, "log", "*.log"))
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range files {
		// One may go while this looks.
		if info, err := os.Stat(f); err == nil {
			size += info.Size()
		}
	}
	return size, len(files)
}

// values answers a statement that gives one value, as text.
func values(t *testing.T, c *pgx.Conn, q string) string {
	t.Helper()
	rows, err := c.Query(ctx, q)
	if err != nil {
		t.Fatal(q, err)
	}
	defer rows.Close()
	out := []string{}
	for rows.Next() {
		v, err := rows.Values()
		if err != nil {
			t.Fatal(q, err)
		}
		out = append(out, strings.Trim(fmt.Sprintln(v...), "\n"))
	}
	if rows.Err() != nil {
		t.Fatal(q, rows.Err())
	}
	return strings.Join(out, ";")
}

// The files in testdata/own-logs were left by kill -9 of the last version that kept a log beside
// each database, commit d6abf8e, with every row only in the logs. To open them as if the logs were
// not there would lose those rows.
func TestFilesOfAnotherVersionAreRefused(t *testing.T) {
	refused := func(folder, why string) {
		t.Helper()
		was := map[string]string{}
		look := func(into map[string]string) {
			filepath.WalkDir(folder, func(path string, d fs.DirEntry, err error) error {
				if err != nil {
					t.Fatal(err)
				}
				if !d.IsDir() {
					b, _ := os.ReadFile(path)
					into[path] = string(b)
				}
				return nil
			})
		}
		look(was)
		c, stop := context.WithTimeout(ctx, 10*time.Second)
		defer stop()
		out, err := exec.CommandContext(c, "../minidb", folder, "0").CombinedOutput()
		if err == nil || !strings.Contains(string(out), why) {
			t.Errorf("%v: %s", err, out)
		}
		now := map[string]string{}
		look(now)
		for path, text := range was {
			if now[path] != text {
				t.Error("changed:", path)
			}
		}
	}
	old, _ := filepath.Abs("testdata/own-logs")
	dir := filepath.Join(t.TempDir(), "data")
	if err := os.CopyFS(dir, os.DirFS(old)); err != nil {
		t.Fatal(err)
	}
	refused(dir, "is of an older version")
	s := start(t, t.TempDir())
	if _, err := s.on(t, "main").Exec(ctx, "CREATE DATABASE copy FROM '"+filepath.Join(old, "shop.db")+"'"); err == nil || !strings.Contains(err.Error(), "of an older version") {
		t.Error("a file with its own log:", err)
	}
	run(t, s.on(t, "main"), "CREATE DATABASE copy", "")
	s.kill()

	// A later version only has to raise the number, whatever it changed.
	file := filepath.Join(s.folder, "version.txt")
	own, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(file, []byte("format 2\nprogram 9.0.0\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	refused(s.folder, "was used by a later version, program 9.0.0")
	if err := os.WriteFile(file, own, 0o600); err != nil {
		t.Fatal(err)
	}
	start(t, s.folder).on(t, "copy")
}

// Databases write to the same log at once. After a kill each has what is its own.
func TestDatabasesShareTheLog(t *testing.T) {
	s := start(t, t.TempDir())
	m := s.on(t, "main")
	names := []string{"a", "b", "c"}
	for _, n := range names {
		run(t, m, "CREATE DATABASE "+n, "")
		run(t, s.on(t, n), "CREATE TABLE t (id INT PRIMARY KEY, name TEXT)", "")
	}
	var wg sync.WaitGroup
	for _, n := range names {
		for w := range 4 {
			c := s.on(t, n)
			wg.Go(func() {
				for i := range 50 {
					run(t, c, fmt.Sprintf("INSERT INTO t VALUES (%d, '%s')", w*100+i, n), "")
				}
			})
		}
	}
	wg.Wait()
	s.kill()
	s = start(t, s.folder)
	for _, n := range names {
		if got := values(t, s.on(t, n), "SELECT COUNT(*) FROM t WHERE name = '"+n+"'") + " " + values(t, s.on(t, n), "SELECT COUNT(*) FROM t"); got != "200 200" {
			t.Errorf("%s has %s", n, got)
		}
	}
	s.kill()
	s = start(t, s.folder)
	// A database that leaves and comes back does not find its old rows.
	m = s.on(t, "main")
	b := s.on(t, "b")
	run(t, b, "INSERT INTO t VALUES (1000, 'b')", "")
	b.Close(ctx)
	eventually(t, m, "DROP DATABASE b")
	run(t, m, "CREATE DATABASE b", "")
	run(t, s.on(t, "b"), "CREATE TABLE other (id INT)", "")
	s.kill()
	s = start(t, s.folder)
	if got := values(t, s.on(t, "b"), "SELECT name FROM sys_tables"); got != "other" {
		t.Errorf("b has the tables %q", got)
	}
}

// A database that changed once must not keep the log from getting shorter while others write.
func TestTheLogGetsShorter(t *testing.T) {
	s := start(t, t.TempDir())
	m := s.on(t, "main")
	for _, n := range []string{"busy", "quiet"} {
		run(t, m, "CREATE DATABASE "+n, "")
		run(t, s.on(t, n), "CREATE TABLE t (id INT, name TEXT)", "")
	}
	quiet, busy := s.on(t, "quiet"), s.on(t, "busy")
	run(t, quiet, "INSERT INTO t VALUES (1, 'here')", "")
	row := "(1, '" + strings.Repeat("x", 3000) + "')"
	insert := "INSERT INTO t VALUES " + strings.Repeat(row+",", 999) + row
	var most int64
	for range 50 {
		run(t, busy, insert, "")
		run(t, busy, "DELETE FROM t", "")
		size, _ := logged(t, s.folder)
		most = max(most, size)
	}
	t.Logf("at most %d MB", most>>20)
	if most > 100<<20 {
		t.Errorf("the log got to %d MB", most>>20)
	}
	if most < 48<<20 {
		t.Errorf("only %d MB: this does not test what it says", most>>20)
	}
	s.kill()
	s = start(t, s.folder)
	if got := values(t, s.on(t, "quiet"), "SELECT name FROM t"); got != "here" {
		t.Errorf("quiet has %q", got)
	}
}

// The log of one server belongs to one process.
func TestOneProcessPerFolder(t *testing.T) {
	s := start(t, t.TempDir())
	out, err := secondServer(s.folder)
	if err == nil || strings.Contains(out, "listening") {
		t.Errorf("a second server started: %s", out)
	}
}

// Damage in a closed segment stops the server instead of losing what follows.
func TestDamagedSegment(t *testing.T) {
	s := start(t, t.TempDir())
	m := s.on(t, "main")
	run(t, m, "CREATE DATABASE a", "")
	a := s.on(t, "a")
	run(t, a, "CREATE TABLE t (id INT, name TEXT)", "")
	row := "(1, '" + strings.Repeat("x", 3000) + "')"
	insert := "INSERT INTO t VALUES " + strings.Repeat(row+",", 999) + row
	// Another database keeps the first segment.
	run(t, m, "CREATE DATABASE quiet", "")
	run(t, s.on(t, "quiet"), "CREATE TABLE t (id INT)", "")
	for range 8 {
		run(t, a, insert, "")
	}
	s.kill()
	files, _ := filepath.Glob(filepath.Join(s.folder, "log", "*.log"))
	if len(files) < 2 {
		t.Fatal("only", files)
	}
	bytes, _ := os.ReadFile(files[0])
	bytes[len(bytes)/2] ^= 1
	os.WriteFile(files[0], bytes, 0o644)
	out, err := secondServer(s.folder)
	if err == nil || !strings.Contains(out, "is damaged at byte") {
		t.Errorf("%v %s", err, out)
	}
	bytes[len(bytes)/2] ^= 1
	os.WriteFile(files[0], bytes, 0o644)
	s = start(t, s.folder)
	if got := values(t, s.on(t, "a"), "SELECT COUNT(*) FROM t"); got != "8000" {
		t.Errorf("a has %s rows", got)
	}
}

// secondServer starts a server that should end by itself.
func secondServer(folder string) (string, error) {
	cmd := exec.Command("../minidb", folder, "0")
	stop := time.AfterFunc(5*time.Second, func() { cmd.Process.Kill() })
	defer stop.Stop()
	out, err := cmd.CombinedOutput()
	return string(out), err
}
