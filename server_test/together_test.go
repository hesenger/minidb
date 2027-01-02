package server

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"fmt"
	"strings"
	"sync"
	"testing"
)

// together runs the same in many sessions, which begin at the same moment.
func together(many int, do func(i int)) {
	var wg sync.WaitGroup
	ready := make(chan struct{})
	for i := range many {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-ready
			do(i)
		}()
	}
	close(ready)
	wg.Wait()
}

// Many sessions need a sequence that is not there yet, inside transactions that commit, roll back or
// are cut. All get a number, and no number comes twice.
func TestSequenceMadeTogether(t *testing.T) {
	dir := t.TempDir()
	s := start(t, dir, "--tds", "0")
	c := s.on(t, "main")
	if _, err := c.ExecContext(ctx, "CREATE DATABASE x"); err != nil {
		t.Fatal(err)
	}
	c.Close()
	db := s.tdsDB(t, "")
	tdsDo(t, db, "CREATE TABLE sale (id BIGINT PRIMARY KEY, code BIGINT UNIQUE)")
	made := 0
	for round := range 40 {
		name := fmt.Sprintf("code_seq_%d", round)
		tdsDo(t, db, `CREATE OR ALTER PROCEDURE next_code AS
  DECLARE @v SQL_VARIANT
  IF NOT EXISTS (SELECT 1 FROM sys.sequences WHERE name = '`+name+`')
  BEGIN TRY SAVE TRAN p; EXEC sp_executesql N'CREATE SEQUENCE dbo.`+name+` AS BIGINT START WITH 1' END TRY
  BEGIN CATCH IF XACT_STATE() = 1 ROLLBACK TRAN p; IF ERROR_NUMBER() <> 2714 THROW; END CATCH
  EXEC sp_sequence_get_range @sequence_name = N'dbo.`+name+`', @range_size = 1, @range_first_value = @v OUTPUT
  RETURN CAST(@v AS BIGINT)`)
		const many = 9
		given := make([]string, many)
		together(many, func(i int) {
			one, err := db.Conn(ctx)
			if err != nil {
				t.Error(err)
				return
			}
			defer one.Close()
			got, err := tryAsk(one, "BEGIN TRAN; DECLARE @r BIGINT; EXEC @r = next_code; SELECT @r")
			if err != nil {
				t.Errorf("session %d: %v", i, err)
				return
			}
			given[i] = got
			switch i % 3 {
			case 0:
				_, err = one.ExecContext(ctx, "COMMIT")
			case 1:
				_, err = one.ExecContext(ctx, "ROLLBACK")
			default:
				// The connection goes away with its transaction open.
				_ = one.Raw(func(any) error { return driver.ErrBadConn })
			}
			if err != nil {
				t.Error(err)
			}
		})
		seen := map[string]bool{}
		for _, g := range given {
			if seen[g] {
				t.Fatalf("round %d gave %s twice: %v", round, g, given)
			}
			seen[g] = true
		}
		made++
	}
	s.kill()
	s = start(t, dir, "--tds", "0")
	db = s.tdsDB(t, "")
	tdsIs(t, ask(t, db, "SELECT COUNT(*) FROM sys.sequences WHERE CAST(current_value AS BIGINT) = 9"), fmt.Sprint(made))

	// What gave numbers does not come back to what it was.
	for _, q := range []string{"DROP SEQUENCE code_seq_0", "ALTER SEQUENCE code_seq_0 RESTART WITH 1"} {
		if _, err := tryAsk(db, "BEGIN TRAN; "+q); err == nil || !strings.Contains(err.Error(), "outside a transaction") {
			t.Errorf("%s: %v", q, err)
		}
	}
	tdsIs(t, ask(t, db, "SELECT NEXT VALUE FOR code_seq_0"), "10")
}

// Many sessions make what is not there yet, and use it. The first ones of a database also make the
// tables where these things are kept.
func TestMadeTogether(t *testing.T) {
	s, _ := freshTDS(t)
	main := s.on(t, "main")
	fresh := func(name string) *sql.DB {
		if _, err := main.ExecContext(ctx, "CREATE DATABASE "+name); err != nil {
			t.Fatal(err)
		}
		db, err := sql.Open("sqlserver", "sqlserver://any:one@"+s.tds+"?encrypt=disable&database="+name)
		if err != nil {
			t.Fatal(err)
		}
		return db
	}
	kinds := []struct{ name, make, use, want string }{
		{"table", "CREATE TABLE thing (id INT)", "SELECT COUNT(*) FROM thing", "0"},
		{"view", "CREATE VIEW thing AS SELECT 7 AS n", "SELECT n FROM thing", "7"},
		{"procedure", "CREATE PROCEDURE thing AS SELECT 7", "EXEC thing", "7"},
		{"function", "CREATE FUNCTION thing() RETURNS INT AS BEGIN RETURN 7 END", "SELECT dbo.thing()", "7"},
		{"type", "CREATE TYPE thing AS TABLE (id INT)", "DECLARE @t thing; SELECT COUNT(*) FROM @t", "0"},
		{"schema", "CREATE SCHEMA thing", "SELECT COUNT(*) FROM sys.schemas WHERE name = 'thing'", "1"},
		{"sequence", "CREATE SEQUENCE thing", "SELECT COUNT(*) FROM sys.sequences WHERE name = 'thing'", "1"},
	}
	const many = 8
	for round := range 6 {
		for _, k := range kinds {
			here := fresh(fmt.Sprintf("d%d%s", round, k.name))
			var mu sync.Mutex
			made := 0
			together(many, func(int) {
				_, err := here.ExecContext(ctx, k.make)
				if n := number(err); err != nil && n != 2714 {
					t.Errorf("%s: %v", k.name, err)
				}
				if err == nil {
					mu.Lock()
					made++
					mu.Unlock()
				}
				got, err := tryAsk(here, k.use)
				if err != nil || got != k.want {
					t.Errorf("%s was made, and then: %q %v", k.name, got, err)
				}
			})
			if made != 1 {
				t.Errorf("%s was made %d times", k.name, made)
			}
			here.Close()
		}
		// One name is for one thing.
		here := fresh(fmt.Sprintf("d%dall", round))
		var mu sync.Mutex
		made := 0
		together(len(kinds), func(i int) {
			if kinds[i].name == "schema" {
				return
			}
			_, err := here.ExecContext(ctx, kinds[i].make)
			if err == nil {
				mu.Lock()
				made++
				mu.Unlock()
			} else if number(err) != 2714 {
				t.Errorf("%s: %v", kinds[i].name, err)
			}
		})
		if made != 1 {
			t.Errorf("%d things have the same name", made)
		}
		here.Close()
	}
}

// Who reads while others change what it reads finds the old one or the new one, never nothing.
func TestChangedTogether(t *testing.T) {
	_, db := freshTDS(t)
	tdsDo(t, db, "CREATE VIEW seven AS SELECT 7 AS n")
	tdsDo(t, db, "CREATE PROCEDURE say AS SELECT n FROM seven")
	until, stop := context.WithCancel(ctx)
	var readers sync.WaitGroup
	for range 3 {
		readers.Add(1)
		go func() {
			defer readers.Done()
			for until.Err() == nil {
				if got, err := tryAsk(db, "EXEC say"); err != nil || got != "7" {
					t.Errorf("%q %v", got, err)
					return
				}
			}
		}()
	}
	together(4, func(i int) {
		for n := range 40 {
			for _, q := range []string{
				fmt.Sprintf("CREATE OR ALTER VIEW seven AS SELECT %d - %d AS n", 7+n, n),
				fmt.Sprintf("CREATE OR ALTER PROCEDURE say AS SELECT n FROM seven -- %d of %d", n, i),
			} {
				if _, err := db.ExecContext(ctx, q); err != nil {
					t.Errorf("%s: %v", q, err)
				}
			}
		}
	})
	stop()
	readers.Wait()
}
