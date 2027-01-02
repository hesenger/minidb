package server

import (
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

// What is not counted shows here. Each kind of work runs in a server of its own with little memory, over data, or with
// a number, that is some times larger than that. What it takes may be refused, and may go to files, but the process,
// as the system sees it, may not grow. Who adds something that can grow adds a line here.
func TestNothingGrowsUncounted(t *testing.T) {
	const limit, beyond = 64, 40
	filled, db := freshTDS(t, "--memory", "64")
	tdsDo(t, db, "CREATE TABLE sale (id INT PRIMARY KEY, item INT, qty INT, note VARCHAR(600)); CREATE INDEX by_item ON sale (item); CREATE TABLE other (id INT PRIMARY KEY, item INT, qty INT, note VARCHAR(600)); CREATE TABLE doc (id INT, body VARCHAR(MAX)); CREATE TABLE thin (id INT PRIMARY KEY, qty INT, note VARCHAR(40))")
	for i := range 200 {
		tdsDo(t, db, `WITH d AS (SELECT 0 AS n UNION ALL SELECT n + 1 FROM d WHERE n < 9),
			l AS (SELECT a.n + 10 * b.n + 100 * c.n + @p1 AS n FROM d a, d b, d c)
			INSERT INTO sale SELECT n, n % 5000, n % 10, CONCAT(REPLICATE('note ', 100), n) FROM l`, i*1000)
	}
	for i := range 80 {
		tdsDo(t, db, "INSERT INTO thin SELECT id + @p1, qty, 'a short text of some words' FROM sale WHERE id < 5000", i*5000)
	}
	// Twice the text in each turn.
	long := func(what string, turns int) string {
		return fmt.Sprintf("DECLARE @s VARCHAR(MAX) = '%s', @i INT = 0; WHILE @i < %d BEGIN SET @s = @s + @s; SET @i = @i + 1 END; ", what, turns)
	}
	tdsDo(t, db, long("a text of 16 c. ", 14)+"SET @i = 0; WHILE @i < 600 BEGIN INSERT INTO doc VALUES (@i, CONCAT(@i, @s)); SET @i = @i + 1 END")
	filled.kill()

	many := func(n int, each func(i int) string) string {
		b := strings.Builder{}
		for i := range n {
			b.WriteString(each(i))
		}
		return b.String()
	}
	one := func(q string) func(*testing.T, *server, *sql.DB) {
		return func(t *testing.T, s *server, db *sql.DB) {
			if got, err := tryAsk(db, q); err != nil {
				t.Logf("refused: %.200v", err)
			} else {
				t.Logf("answered %d bytes", len(got))
			}
		}
	}
	// In one connection, with a transaction that stays open.
	steps := func(n int, q func(i int) string) func(*testing.T, *server, *sql.DB) {
		return func(t *testing.T, s *server, db *sql.DB) {
			c, err := db.Conn(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer c.Close()
			for i := range n {
				if _, err := c.ExecContext(ctx, q(i)); err != nil {
					t.Logf("refused at %d: %.200v", i, err)
					return
				}
			}
		}
	}
	// What is known to grow and is not counted yet. Take each one out when it is closed.
	known := "replace, split, documents, all in one, long parts, checkpoint, in query"
	for name, work := range map[string]func(*testing.T, *server, *sql.DB){
		"scan":       one("SELECT COUNT(*) FROM sale WHERE note LIKE '%x%'"),
		"rows":       one("SELECT id, note FROM sale"),
		"sort":       one("SELECT COUNT(*) FROM (SELECT TOP 199999 note FROM sale ORDER BY note DESC) q"),
		"group":      one("SELECT COUNT(*) FROM (SELECT note, SUM(qty) AS n FROM sale GROUP BY note) q"),
		"distinct":   one("SELECT COUNT(DISTINCT note) FROM sale"),
		"join":       one("SELECT COUNT(*) FROM sale a JOIN sale b ON b.note = a.note"),
		"window":     one("SELECT SUM(n) FROM (SELECT ROW_NUMBER() OVER (PARTITION BY qty ORDER BY note) AS n FROM sale) q"),
		"union":      one("SELECT COUNT(*) FROM (SELECT note FROM sale UNION SELECT note + 'x' FROM sale) q"),
		"in query":   one("SELECT COUNT(*) FROM sale WHERE note NOT IN (SELECT note + 'x' FROM sale)"),
		"correlated": one("SELECT COUNT(*) FROM sale a WHERE EXISTS (SELECT 1 FROM sale b WHERE b.item = a.item AND b.note > a.note)"),
		"string_agg": one("SELECT LEN(STRING_AGG(note, ',')) FROM sale"),
		"for json":   one("SELECT LEN((SELECT id, note FROM sale FOR JSON PATH))"),
		"openjson":   one(long("{\"a\":12345},", 16) + "SELECT COUNT(*) FROM OPENJSON('[' + @s + '{}]')"),
		"split":      one(long("a,b,c,d,", 17) + "SELECT COUNT(*) FROM STRING_SPLIT(@s, ',')"),
		"long value": one(long("a text of 16 c. ", 24) + "SELECT LEN(@s)"),
		"long parts": one(long("a text of 16 c. ", 15) + "SELECT LEN(CONCAT(@s, '1', @s, '2', @s, '3', @s, '4', @s, @s, @s, @s, @s, @s, @s, @s, @s, @s, @s, @s, @s, @s, @s, @s))"),
		"replace":    one(long("a text of 16 c. ", 15) + "SELECT LEN(REPLACE(@s, ' ', REPLICATE('x', 1000)))"),
		"checkpoint": one("UPDATE thin SET qty = qty + 1 WHERE id % 40 = 0"),
		"documents":  one("SELECT COUNT(DISTINCT body) FROM doc"),
		"all in one": one("SELECT LEN(STRING_AGG(body, '')) FROM doc"),
		"temporary":  one("SELECT * INTO #t FROM sale; UPDATE #t SET note = note + 'x'; SELECT COUNT(*) FROM #t"),
		"insert":     one("INSERT INTO other SELECT * FROM sale"),
		"update":     one("UPDATE sale SET note = note + 'x'"),
		"delete":     one("DELETE FROM sale"),
		"merge":      one("MERGE sale AS a USING (SELECT id, note FROM sale) AS b ON b.id = a.id WHEN MATCHED THEN UPDATE SET note = b.note + 'x';"),
		"index":      one("CREATE INDEX by_note ON sale (qty, note)"),
		"alter":      one("ALTER TABLE sale ADD more VARCHAR(100) NOT NULL DEFAULT 'more'"),
		"recursive":  one("WITH d AS (SELECT 1 AS n UNION ALL SELECT n + 1 FROM d WHERE n < 3000000) SELECT MAX(n) FROM d OPTION (MAXRECURSION 0)"),
		"variables":  one("DECLARE @a VARCHAR(MAX) = '', @i INT = 0; WHILE @i < 20000 BEGIN SET @a = @a + REPLICATE('x', 8000); SET @i = @i + 1 END; SELECT LEN(@a)"),
		"raises":     one("DECLARE @i INT = 0; WHILE @i < 200000 BEGIN RAISERROR('%s', 10, 1, 'a text of some length that is the same each time, and each time it is sent'); SET @i = @i + 1 END"),
		"table var":  one("DECLARE @t TABLE (id INT, note VARCHAR(600)); INSERT INTO @t SELECT id, note FROM sale; SELECT COUNT(*) FROM @t"),
		"cursor":     one("DECLARE c CURSOR FOR SELECT note FROM sale ORDER BY note; OPEN c; FETCH NEXT FROM c; CLOSE c; DEALLOCATE c"),
		"prints":     one("DECLARE @i INT = 0; WHILE @i < 200000 BEGIN PRINT REPLICATE('x', 1000); SET @i = @i + 1 END"),
		"list":       one("SELECT COUNT(*) FROM sale WHERE id IN (" + many(1000000, func(i int) string { return fmt.Sprint(i, ",") }) + "0)"),
		"values":     one("CREATE TABLE #v (n INT); INSERT INTO #v VALUES " + many(1000000, func(i int) string { return fmt.Sprintf("(%d),", i) }) + "(0)"),
		"statements": one(many(300000, func(i int) string { return fmt.Sprintf("SELECT %d WHERE 1 = 0;", i) })),
		"declares":   one(many(100000, func(i int) string { return fmt.Sprintf("DECLARE @v%d INT = %d;", i, i) })),
		"long text":  one("SELECT LEN('" + strings.Repeat("x", 100<<20) + "')"),
		"tables": steps(4000, func(i int) string {
			return fmt.Sprintf("CREATE TABLE t%d (id INT PRIMARY KEY, a INT, b INT, c INT)", i)
		}),
		"temporaries": steps(20000, func(i int) string {
			return fmt.Sprintf("CREATE TABLE #t%d (id INT PRIMARY KEY, a INT, b INT, c INT)", i)
		}),
		"different": steps(30000, func(i int) string {
			return fmt.Sprintf("SELECT COUNT(*) FROM other WHERE item = %d AND qty = %d", i, i)
		}),
		"procedures": steps(2000, func(i int) string { return fmt.Sprintf("CREATE PROCEDURE p%d AS SELECT '%01000d' FROM other", i, i) }),
		"cursors": steps(20000, func(i int) string {
			return fmt.Sprintf("DECLARE c%d CURSOR GLOBAL FOR SELECT id FROM other; OPEN c%d", i, i)
		}),
		"locks": steps(20000, func(i int) string {
			return fmt.Sprintf("IF @@TRANCOUNT = 0 BEGIN TRANSACTION; EXEC sp_getapplock @Resource = 'r%d', @LockMode = 'Exclusive'", i)
		}),
		"savepoints": steps(50000, func(i int) string {
			return fmt.Sprintf("IF @@TRANCOUNT = 0 BEGIN TRANSACTION; SAVE TRANSACTION s%d", i)
		}),
		"prepared": func(t *testing.T, s *server, db *sql.DB) {
			for i := range 20000 {
				if _, err := db.Prepare(fmt.Sprintf("SELECT COUNT(*) FROM other WHERE item = @p1 AND qty = %d", i)); err != nil {
					t.Logf("refused at %d: %.200v", i, err)
					return
				}
			}
		},
		"connections": func(t *testing.T, s *server, db *sql.DB) {
			wait := sync.WaitGroup{}
			for range 55 {
				wait.Go(func() {
					if c, err := db.Conn(ctx); err == nil {
						defer c.Close()
						tryAsk(c, "SELECT COUNT(*) FROM sale WHERE item = 7")
					}
				})
			}
			wait.Wait()
		},
		"databases": func(t *testing.T, s *server, db *sql.DB) {
			m := s.main(t)
			for i := range 60 {
				if _, err := m.Exec(fmt.Sprintf("CREATE DATABASE d%d", i)); err != nil {
					t.Logf("refused at %d: %.200v", i, err)
					return
				}
			}
		},
		"copy": func(t *testing.T, s *server, db *sql.DB) {
			tdsDo(t, s.main(t), "CREATE DATABASE copy FROM '"+filepath.Join(filled.folder, "x.db")+"'")
		},
		"backup": func(t *testing.T, s *server, db *sql.DB) {
			backUp(t, s.folder)
			backedUp(t, s)
		},
		"start": func(t *testing.T, s *server, db *sql.DB) {},
	} {
		t.Run(name, func(t *testing.T) {
			folder := filepath.Join(t.TempDir(), "f")
			if err := os.CopyFS(folder, os.DirFS(filled.folder)); err != nil {
				t.Fatal(err)
			}
			s := start(t, folder, "--memory", "64")
			work(t, s, s.tdsDB(t, ""))
			if _, most := inMemory(t, s); most > (limit+beyond)<<20 && strings.Contains(known, name) {
				t.Logf("KNOWN: the process had %d MB, with --memory %d", most>>20, limit)
			} else if most > (limit+beyond)<<20 {
				t.Errorf("the process had %d MB, with --memory %d", most>>20, limit)
			} else {
				t.Logf("%d MB at most", most>>20)
			}
			s.kill()
		})
	}
}

func (s *server) main(t *testing.T) *sql.DB {
	t.Helper()
	db, err := sql.Open("sqlserver", s.dsn("main"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	return db
}
