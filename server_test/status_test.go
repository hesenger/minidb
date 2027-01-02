package server

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestEventsAndAlerts(t *testing.T) {
	s := start(t, t.TempDir())
	m := s.on(t, "main")
	s.says(t, "alert: backup: there is no copy outside this machine")
	if got := values(t, m, "SELECT what FROM sys_alerts"); got != "backup" {
		t.Error(got)
	}
	run(t, m, "CREATE DATABASE shop", "")
	run(t, s.on(t, "shop"), "CREATE TABLE t (n INT)", "")
	run(t, s.on(t, "shop"), "INSERT INTO t VALUES (5)", "")
	run(t, m, "CREATE DATABASE other", "")
	run(t, m, "DROP DATABASE other", "")
	want := "started;alert;database created;database created;database dropped"
	if got := values(t, m, "SELECT what FROM sys_events"); got != want {
		t.Error(got)
	}
	// They are tables for every reader, in every database, but not for who writes.
	shop := s.on(t, "shop")
	for q, want := range map[string]string{
		"SELECT COUNT(*) FROM sys_events":                                                     "5",
		"SELECT COUNT(*) FROM sys_events WHERE what = 'database created'":                     "2",
		"SELECT TOP 1 why FROM sys_events WHERE what = 'database created' ORDER BY why DESC":  "shop",
		"SELECT TOP 1 what, COUNT(*) FROM sys_events GROUP BY what ORDER BY what":             "alert 1",
		"SELECT a.what FROM sys_alerts a JOIN sys_events e ON e.what = a.what":                "",
		"SELECT TOP 1 e.node FROM sys_events e WHERE node = 1":                                "1",
		"SELECT COUNT(*) FROM sys_events WHERE at > '2020-01-01T00:00:00.000Z' AND epoch = 0": "5",
	} {
		if got := values(t, shop, q); got != want {
			t.Errorf("%s: %q, want %q", q, got, want)
		}
	}
	var n int
	if err := shop.QueryRowContext(ctx, "SELECT COUNT(*) FROM sys_events WHERE what = @p1", "started").Scan(&n); err != nil || n != 1 {
		t.Error(n, err)
	}
	for _, q := range []string{"DELETE FROM sys_events", "INSERT INTO sys_alerts VALUES ('a', 'b', 'c')", "UPDATE sys_events SET why = ''", "CREATE TABLE sys_events (a INT)"} {
		run(t, m, q, "read-only")
	}
	at, err := time.Parse(time.RFC3339, values(t, m, "SELECT TOP 1 at FROM sys_events"))
	if err != nil || time.Since(at).Abs() > time.Minute {
		t.Error(at, err)
	}
	s.kill()

	// A database that does not open is an alert until it does.
	file := filepath.Join(s.folder, "shop.db")
	b, _ := os.ReadFile(file)
	b[30] ^= 1
	os.WriteFile(file, b, 0o644)
	s = start(t, s.folder)
	s.says(t, "alert: database shop: bad checksum in page 0")
	m = s.on(t, "main")
	if got := values(t, m, "SELECT why FROM sys_alerts WHERE what = 'database shop'"); got != "bad checksum in page 0" {
		t.Error(got)
	}
	b[30] ^= 1
	os.WriteFile(file, b, 0o644)
	if n := value(t, s, "shop"); n != 5 {
		t.Error(n)
	}
	s.says(t, "alert ended: database shop")
	if got := values(t, m, "SELECT what FROM sys_alerts"); got != "backup" {
		t.Error(got)
	}
}

func TestEventsAreLimitedInSize(t *testing.T) {
	folder := t.TempDir()
	events := filepath.Join(folder, "events.txt")
	line := "2026-01-01T00:00:00.000Z\t1\t0\tfiller\t" + strings.Repeat("x", 100) + "\n"
	many := (1<<20)/len(line) - 1
	// The last line was cut by a crash.
	os.WriteFile(events, []byte(strings.Repeat(line, many)+"2026-01-01T00:00"), 0o644)
	s := start(t, folder)
	m := s.on(t, "main")
	for range 3 {
		run(t, m, "CREATE DATABASE a", "")
		run(t, m, "DROP DATABASE a", "")
	}
	if got := one(t, m, "SELECT COUNT(*) FROM sys_events WHERE what = 'filler'"); got != many {
		t.Errorf("%d of %d", got, many)
	}
	if got := one(t, m, "SELECT COUNT(*) FROM sys_events WHERE what = 'database created'"); got != 3 {
		t.Error(got)
	}
	// The first new line did not go after the cut one.
	if got := one(t, m, "SELECT COUNT(*) FROM sys_events WHERE what = 'started' AND at > '2026-06'"); got != 1 {
		t.Error(got)
	}
	if info, err := os.Stat(events); err != nil || info.Size() > 10_000 {
		t.Error("the file did not change for a new one", err)
	}
}

func TestEventsThatCannotBeWritten(t *testing.T) {
	folder := t.TempDir()
	os.Mkdir(filepath.Join(folder, "events.txt"), 0o755)
	s := start(t, folder)
	m := s.on(t, "main")
	run(t, m, "CREATE DATABASE a", "")
	s.says(t, "cannot write "+filepath.Join(folder, "events.txt"))
	s.says(t, "database created a")
}
