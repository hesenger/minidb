package server

import (
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// What a program asks before its first statement.
func TestStartOfPrograms(t *testing.T) {
	s, db := freshTDS(t)
	tdsIs(t, ask(t, db, "SELECT SERVERPROPERTY('EngineEdition')"), "3")
	tdsIs(t, ask(t, db, "SELECT serverproperty(N'nothing'), SERVERPROPERTY('ProductMajorVersion')"), "<nil>|16")
	rows, err := db.Query(`select assemblies.name, types.assembly_class, ASSEMBLYPROPERTY(assemblies.name, 'VersionMajor') as version_major,
		ASSEMBLYPROPERTY(assemblies.name, 'CultureInfo') as culture_info, is_nullable, is_fixed_length, max_length
		from sys.assemblies as assemblies join sys.assembly_types as types on assemblies.assembly_id = types.assembly_id
		select name, is_nullable, max_length from sys.types where is_table_type = 1`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	names, _ := rows.Columns()
	tdsIs(t, fmt.Sprint(names, rows.Next(), rows.NextResultSet()), "[name assembly_class version_major culture_info is_nullable is_fixed_length max_length] false true")
	names, _ = rows.Columns()
	tdsIs(t, fmt.Sprint(names, rows.Next()), "[name is_nullable max_length] false")
	tdsIs(t, ask(t, db, "SELECT max_length FROM [sys].types WHERE name = 'int'"), "4")

	var a, b time.Time
	if err := db.QueryRow("SELECT SYSUTCDATETIME() AS now, CURRENT_TIMESTAMP WHERE SYSDATETIME() = GETUTCDATE()").Scan(&a, &b); err != nil {
		t.Fatal(err)
	}
	if d := time.Since(a); d < -2*time.Second || d > time.Minute || !a.Equal(b) {
		t.Errorf("the clock says %v and %v", a, b)
	}
	c := s.on(t, "x")
	if err := c.QueryRow(ctx, "SELECT now(), current_timestamp").Scan(&a, &b); err != nil || !a.Equal(b) {
		t.Errorf("%v %v %v", a, b, err)
	}

	tdsDo(t, db, "CREATE TABLE item (id INT PRIMARY KEY, name VARCHAR(20))")
	tdsRefused(t, db, 2714, "CREATE TABLE item (id INT)")
	tdsRefused(t, db, 515, "INSERT INTO item VALUES (NULL, 'a')")
	tdsDo(t, db, "CREATE INDEX by_name ON item (name)")
	tdsRefused(t, db, 1913, "CREATE INDEX by_name ON item (name)")
	_, err = c.Exec(ctx, "CREATE TABLE item (id INT)")
	tdsIs(t, code(err), "42P07")
	_, err = c.Exec(ctx, "INSERT INTO item (name) VALUES ('a')")
	tdsIs(t, code(err), "23502")
}

func TestHints(t *testing.T) {
	_, db := freshTDS(t)
	tdsDo(t, db, "CREATE TABLE counter (name VARCHAR(20) PRIMARY KEY, n INT)")
	tdsDo(t, db, "INSERT INTO counter WITH (TABLOCK) (name, n) VALUES ('a', 1), ('b', 2)")
	tdsDo(t, db, "UPDATE counter WITH (ROWLOCK, HOLDLOCK) SET n = 2 WHERE name = 'a' OPTION (RECOMPILE)")
	tdsDo(t, db, "DELETE FROM counter WITH (ROWLOCK) WHERE name = 'c' OPTION (LOOP JOIN, FORCE ORDER, MAXDOP 1)")
	tdsIs(t, ask(t, db, "SELECT a.n FROM counter a WITH (INDEX(1), FORCESEEK) INNER LOOP JOIN counter b WITH (NOLOCK) ON a.name = b.name WHERE a.n = 2 AND a.name = 'a' OPTION (HASH JOIN)"), "2")
	tdsIs(t, ask(t, db, "SELECT n FROM counter WITH (UPDLOCK, HOLDLOCK) WHERE name = 'a'"), "2")
	for _, q := range []string{
		"SELECT n FROM counter WITH (READPAST)", "SELECT n FROM counter WITH (TABLOCKX)", "UPDATE counter WITH (READPAST) SET n = 1",
		"SELECT a.n FROM counter a WITH (UPDLOCK) JOIN counter b ON a.n = b.n", "SELECT 1 WHERE EXISTS (SELECT 1 FROM counter WITH (UPDLOCK))",
	} {
		tdsRefused(t, db, 102, q)
	}
	tdsRefused(t, db, 50000, "UPDATE counter WITH (HOLDLOCK) SET n = 1 WHERE n = 2")
	tx, _ := db.Begin()
	tdsRefused(t, tx, 50000, "SELECT n FROM counter WITH (UPDLOCK, HOLDLOCK) WHERE n > 1")
	tx.Rollback()
}

// A value read with UPDLOCK stays as it was read until the commit, so none of the additions is lost,
// and a key read with HOLDLOCK is not added by two.
func TestReadToWrite(t *testing.T) {
	s, db := freshTDS(t)
	tdsDo(t, db, "CREATE TABLE counter (name VARCHAR(20) PRIMARY KEY, n INT)")
	pg := s.pool(t, 4)
	var wait sync.WaitGroup
	var added atomic.Int64
	const each = 40
	for w := range 8 {
		wait.Add(1)
		go func() {
			defer wait.Done()
			for range each {
				if w%2 == 0 {
					tx, err := db.Begin()
					if err != nil {
						t.Error(err)
						return
					}
					n := 0
					if tx.QueryRow("SELECT n FROM counter WITH (UPDLOCK, HOLDLOCK) WHERE name = @p1", "a").Scan(&n) != nil {
						_, err = tx.Exec("INSERT INTO counter VALUES ('a', 1)")
					} else {
						_, err = tx.Exec("UPDATE counter SET n = @p1 WHERE name = 'a'", n+1)
					}
					if err != nil {
						t.Error(err)
					}
					added.Add(1)
					if err := tx.Commit(); err != nil {
						t.Error(err)
					}
					continue
				}
				tx, err := pg.Begin(ctx)
				if err != nil {
					t.Error(err)
					return
				}
				n := 0
				if tx.QueryRow(ctx, "SELECT n FROM counter WHERE name = 'a' FOR UPDATE").Scan(&n) == nil {
					if _, err := tx.Exec(ctx, "UPDATE counter SET n = $1 WHERE name = 'a'", n+1); err != nil {
						t.Error(err)
					}
					added.Add(1)
				} else if _, err := db.Exec("UPDATE counter WITH (HOLDLOCK) SET n = 0 WHERE name = 'none'"); err != nil {
					t.Error(err)
				}
				tx.Commit(ctx)
			}
		}()
	}
	wait.Wait()
	n := 0
	if err := db.QueryRow("SELECT n FROM counter").Scan(&n); err != nil || int64(n) != added.Load() || n < 4*each {
		t.Errorf("%d and not %d, %v", n, added.Load(), err)
	}
}
