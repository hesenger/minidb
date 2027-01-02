package server

import (
	"strings"
	"testing"
)

// A transaction that fills temporary tables with much more than a connection can have in memory, and then rows
// that stay. What was emptied or dropped is of no use any more, in memory or in files.
func TestTemporaryTablesInATransaction(t *testing.T) {
	_, db := freshTDS(t, "--memory", "64")
	tdsDo(t, db, "CREATE TABLE sale (id BIGINT PRIMARY KEY, item INT, qty INT); CREATE TABLE total (item INT PRIMARY KEY, n INT, qty INT)")
	for i := range 40 {
		tdsDo(t, db, "WITH d AS (SELECT 0 AS n UNION ALL SELECT n + 1 FROM d WHERE n < 9) INSERT INTO sale SELECT a.n + 10 * b.n + 100 * c.n + 1000 * e.n + @p1, a.n * 10 + c.n, b.n FROM d a, d b, d c, d e WHERE e.n < 5", i*5000)
	}
	tx, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	tdsDo(t, tx, "CREATE TABLE #w (id BIGINT NOT NULL PRIMARY KEY); INSERT INTO #w SELECT id FROM sale")
	tdsDo(t, tx, "CREATE TABLE #l (id BIGINT NOT NULL PRIMARY KEY); INSERT INTO #l SELECT TOP (500000) id FROM #w ORDER BY id")
	tdsDo(t, tx, "SELECT s.id, s.item, s.qty, CONCAT('sale number ', s.id) AS name INTO #j FROM #l l JOIN sale s ON s.id = l.id")
	tdsIs(t, ask(t, tx, "SELECT CONCAT(COUNT(*), ' ', COUNT(DISTINCT name), ' ', SUM(qty)) FROM #j"), "200000 200000 900000")
	tdsDo(t, tx, "UPDATE #j SET qty = qty + 1 WHERE id % 2 = 0; DELETE FROM #j WHERE id % 4 = 1")
	tdsDo(t, tx, "INSERT INTO total SELECT item, COUNT(*), SUM(qty) FROM #j GROUP BY item")
	full := used(t, tx, "files")
	tdsDo(t, tx, "DROP TABLE #l; TRUNCATE TABLE #w; DROP TABLE #j")
	if left := used(t, tx, "files"); full < 8<<20 || left > 64<<10 {
		t.Errorf("%d bytes in files, and %d without the tables", full, left)
	}
	// The same table again and again.
	tdsDo(t, tx, "DECLARE @i INT = 0; WHILE @i < 60 BEGIN INSERT INTO #w SELECT TOP 10000 id FROM sale; TRUNCATE TABLE #w; SET @i = @i + 1 END")
	if left := used(t, tx, "transactions"); left > 2<<20 {
		t.Errorf("%d bytes after all was emptied", left)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	tdsIs(t, ask(t, db, "SELECT CONCAT(COUNT(*), ' ', SUM(n), ' ', SUM(qty)) FROM total"), "100 150000 780000")
}

// Going back needs the rows that were there before, which can be in a file too.
func TestGoingBackToTemporaryTables(t *testing.T) {
	_, db := freshTDS(t, "--memory", "64")
	const fill = "WITH d AS (SELECT 0 AS n UNION ALL SELECT n + 1 FROM d WHERE n < 9) INSERT INTO #w SELECT a.n + 10 * b.n + 100 * c.n + 1000 * e.n + 10000 * f.n + 100000 * g.n, REPLICATE('x', 50) FROM d a, d b, d c, d e, d f, d g WHERE g.n < 2"
	check := "SELECT CONCAT(COUNT(*), ' ', COUNT(DISTINCT id), ' ', SUM(CAST(id AS BIGINT)), ' ', MAX(name)) FROM #w"
	tdsDo(t, db, strings.Join([]string{
		"CREATE TABLE #w (id INT PRIMARY KEY, name VARCHAR(60)); CREATE TABLE #said (n INT, what VARCHAR(200))", fill,
		"BEGIN TRAN; TRUNCATE TABLE #w; INSERT INTO #w VALUES (1, 'one'); SAVE TRAN a; UPDATE #w SET name = 'two'; TRUNCATE TABLE #w; ROLLBACK TRAN a",
		"INSERT INTO #w SELECT 1, 'again' WHERE NOT EXISTS (SELECT 1 FROM #w WHERE name = 'one')",
		"DROP TABLE #w; ROLLBACK",
		"INSERT INTO #said " + strings.Replace(check, "SELECT ", "SELECT 1, ", 1),
		"BEGIN TRAN; UPDATE #w SET id = -id, name = 'changed'; DELETE FROM #w; ROLLBACK",
		"INSERT INTO #said " + strings.Replace(check, "SELECT ", "SELECT 2, ", 1),
		"IF (SELECT COUNT(DISTINCT what) FROM #said) <> 1 OR (SELECT what FROM #said WHERE n = 1) <> '200000 200000 19999900000 " + strings.Repeat("x", 50) + "' THROW 50000, 'not the same', 1",
	}, "; ")+"; DROP TABLE #w, #said")
}
