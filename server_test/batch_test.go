package server

import (
	"database/sql"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestBatchVariables(t *testing.T) {
	_, db := freshTDS(t)
	tdsDo(t, db, "CREATE TABLE item (id INT PRIMARY KEY, name VARCHAR(20), price DECIMAL(9, 2))")
	tdsDo(t, db, "INSERT INTO item VALUES (1, 'nail', 0.10), (2, 'saw', 25), (3, 'lamp', 9.90)")
	for q, want := range map[string]string{
		"DECLARE @a INT = 2, @b VARCHAR(3) = 'hello'; SELECT @a, @b":                                                 "2|hel",
		"DECLARE @a INT; SELECT @a; SET @a = 3; SET @a += 4; SET @a *= 2 SELECT @a":                                  "<nil>\n--\n14",
		"DECLARE @Name VARCHAR(20) SELECT @name = name FROM item WHERE id = 2 SELECT @NAME":                          "saw",
		"DECLARE @n INT = 5; SELECT @n = id FROM item WHERE id = 9; SELECT @n, @@ROWCOUNT":                           "5|0",
		"DECLARE @n INT; SELECT @n = id FROM item ORDER BY id; SELECT @@ROWCOUNT, @n":                                "3|3",
		"DECLARE @n INT, @s VARCHAR(9); SELECT @n = COUNT(*), @s = MAX(name) FROM item SELECT @n, @s":                "3|saw",
		"DECLARE @n INT = (SELECT MAX(id) FROM item); SELECT name FROM item WHERE id = @n":                           "lamp",
		"DECLARE @i INT = 0; WHILE @i < 5 BEGIN SET @i = @i + 1; IF @i = 2 CONTINUE; IF @i = 4 BREAK; END SELECT @i": "4",
		"DECLARE @i INT = 0, @s INT = 0; WHILE @i < 1000 BEGIN SET @i += 1; SET @s += @i END; SELECT @s":             "500500",
		"IF 1 = 2 SELECT 1 ELSE IF 1 = 1 SELECT 2 ELSE SELECT 3":                                                     "2",
		"IF 1 = 1 SELECT 1; ELSE SELECT 2; SELECT 3":                                                                 "1\n--\n3",
		"IF NULL = 1 SELECT 1 ELSE BEGIN SELECT 2; SELECT 3 END":                                                     "2\n--\n3",
		"IF EXISTS (SELECT 1 FROM item WHERE id = 1) SELECT 'yes'; IF NOT EXISTS (SELECT 1 FROM item) SELECT 'no'":   "yes",
		"IF (SELECT COUNT(*) FROM item) > 2 AND 1 = 1 SELECT 'many'":                                                 "many",
		"SELECT 1; RETURN; SELECT 2": "1",
		"DECLARE @d DATE = '2026-02-03', @m DECIMAL(9, 2) = 1.005; SELECT CAST(@d AS VARCHAR(10)), @m":                                                          "2026-02-03|1.01",
		"EXEC ('SELECT name FROM item WHERE id = ' + '1')":                                                                                                      "nail",
		"DECLARE @q NVARCHAR(MAX) = N'SELECT 7' EXEC (@q)":                                                                                                      "7",
		"DECLARE @n INT; EXEC sp_executesql N'SELECT @x = COUNT(*) FROM item WHERE id > @min', N'@min INT, @x INT OUTPUT', @min = 1, @x = @n OUTPUT; SELECT @n": "2",
		"BEGIN TRAN; SELECT @@TRANCOUNT; BEGIN TRAN; SELECT @@TRANCOUNT, XACT_STATE(); ROLLBACK; SELECT @@TRANCOUNT, XACT_STATE()":                              "1\n--\n2|1\n--\n0|0",
	} {
		if got, err := tryAsk(db, q); err != nil || got != want {
			t.Errorf("%s\n%q %v, and not %q", q, got, err, want)
		}
	}
	tdsRefused(t, db, 137, "SELECT @a")
	tdsRefused(t, db, 137, "SELECT @a; DECLARE @a INT")
	tdsRefused(t, db, 134, "DECLARE @a INT; DECLARE @A INT")
	tdsRefused(t, db, 102, "SET @@ROWCOUNT = 1")
	tdsRefused(t, db, 102, "IF 1 = 1")
	tdsRefused(t, db, 102, "BEGIN SELECT 1")
	tdsRefused(t, db, 102, "; BREAK")
	tdsRefused(t, db, 2812, "EXEC ('SELEC 1')")
	tdsRefused(t, db, 2812, "EXEC nothing 1, @a = 2")
	tdsRefused(t, db, 137, "DECLARE @a INT = 1; EXEC ('SELECT @a')")
	// The first rows are not lost: it is refused.
	tdsRefused(t, db, 50000, "DECLARE @s VARCHAR(99) = ''; SELECT @s = @s + name FROM item")

	n := 0
	if _, err := db.Exec("SELECT @n = COUNT(*) FROM item WHERE price > @p", sql.Named("n", sql.Out{Dest: &n}), sql.Named("p", "1.00")); err != nil || n != 2 {
		t.Errorf("%d %v", n, err)
	}
	when, name := time.Time{}, ""
	if _, err := db.Exec("SET @w = '2026-05-06 07:08:09'; SET @s = @s + N'é'", sql.Named("w", sql.Out{Dest: &when}), sql.Named("s", sql.Out{Dest: &name, In: true})); err != nil || name != "é" || when.Format("2006-01-02 15:04:05") != "2026-05-06 07:08:09" {
		t.Errorf("%v %q %v", when, name, err)
	}
}

func TestBatchErrors(t *testing.T) {
	_, db := freshTDS(t)
	tdsDo(t, db, "CREATE TABLE item (id INT PRIMARY KEY, n INT)")
	for q, want := range map[string]string{
		"BEGIN TRY SELECT 1 / 0 END TRY BEGIN CATCH SELECT ERROR_SEVERITY(), ERROR_LINE(), ERROR_PROCEDURE() END CATCH; SELECT ERROR_NUMBER()":                                                          "\n--\n16|1|<nil>\n--\n<nil>",
		"INSERT INTO item VALUES (1, 1)\nBEGIN TRY\n  INSERT INTO item VALUES (2, 1)\n  INSERT INTO item VALUES (1, 1)\nEND TRY\nBEGIN CATCH\n SELECT ERROR_NUMBER(), ERROR_LINE(), @@ERROR\nEND CATCH": "2627|4|2627",
		"BEGIN TRY BEGIN TRY THROW 50001, 'in', 7 END TRY BEGIN CATCH SELECT ERROR_MESSAGE(), ERROR_STATE(); THROW END CATCH END TRY BEGIN CATCH SELECT ERROR_NUMBER() END CATCH":                       "in|7\n--\n50001",
		"BEGIN TRY RAISERROR('%s has %d of %5d', 16, 2, 'x', 3, 9) END TRY BEGIN CATCH SELECT ERROR_MESSAGE(), ERROR_NUMBER() END CATCH":                                                                "x has 3 of     9|50000",
		"DECLARE @i INT = 0; WHILE @i < 3 BEGIN SET @i += 1; BEGIN TRY IF @i = 2 THROW 50002, 'a', 1; SELECT @i END TRY BEGIN CATCH SELECT 'bad'; CONTINUE END CATCH END":                               "1\n--\nbad\n--\n3",
		"BEGIN TRY EXEC ('SELECT 1 FROM nowhere') END TRY BEGIN CATCH SELECT ERROR_NUMBER() END CATCH":                                                                                                  "208",
		"RAISERROR('only said', 10, 1); SELECT 1": "1",
	} {
		if got, err := tryAsk(db, q); err != nil || got != want {
			t.Errorf("%s\n%q %v, and not %q", q, got, err, want)
		}
	}
	tdsRefused(t, db, 50009, "THROW 50009, 'x', 1")
	tdsRefused(t, db, 10704, "; THROW")
	tdsRefused(t, db, 50000, "RAISERROR('x', 16, 1)")
	tdsRefused(t, db, 217, "DECLARE @q NVARCHAR(MAX) = N'EXEC sp_executesql @q, N''@q NVARCHAR(MAX)'', @q'; EXEC sp_executesql @q, N'@q NVARCHAR(MAX)', @q")
	tdsIs(t, ask(t, db, "SELECT COUNT(*), @@TRANCOUNT FROM item"), "2|0")

	// Out of TRY what follows RAISERROR runs, and after the others it does not.
	tdsRefused(t, db, 50000, "RAISERROR('x', 16, 1); INSERT INTO item VALUES (3, 3)")
	tdsRefused(t, db, 50001, "THROW 50001, 'x', 1; INSERT INTO item VALUES (4, 4)")
	tdsIs(t, ask(t, db, "SELECT COUNT(*) FROM item"), "3")
}

func TestBatchSavepoints(t *testing.T) {
	_, db := freshTDS(t)
	tdsDo(t, db, "CREATE TABLE item (id INT PRIMARY KEY, n INT)")
	tdsDo(t, db, "CREATE UNIQUE INDEX by_n ON item (n)")
	tdsDo(t, db, "INSERT INTO item VALUES (1, 1), (2, 2)")
	tdsIs(t, ask(t, db, `SET NOCOUNT ON; BEGIN TRAN; UPDATE item SET n = 10 WHERE id = 1; INSERT INTO item VALUES (3, 3)
		SAVE TRAN a
		UPDATE item SET n = 11 WHERE id = 1; UPDATE item SET n = 30 WHERE id = 3; INSERT INTO item VALUES (4, 1), (5, 5); DELETE FROM item WHERE id = 2; DELETE FROM item WHERE id = 5
		SELECT id, n FROM item ORDER BY id
		ROLLBACK TRAN a
		SELECT id, n FROM item ORDER BY id
		INSERT INTO item VALUES (4, 1), (5, 5)
		BEGIN TRY INSERT INTO item VALUES (6, 6), (7, 10) END TRY BEGIN CATCH SELECT ERROR_NUMBER(), XACT_STATE() END CATCH
		COMMIT SELECT id, n FROM item ORDER BY id`),
		"1|11\n3|30\n4|1\n--\n1|10\n2|2\n3|3\n--\n2601|1\n--\n1|10\n2|2\n3|3\n4|1\n5|5")
	tdsIs(t, ask(t, db, "SET XACT_ABORT ON; BEGIN TRY BEGIN TRAN; DELETE FROM item; INSERT INTO item VALUES (1, 1), (1, 1) END TRY BEGIN CATCH SELECT XACT_STATE(), @@TRANCOUNT; ROLLBACK END CATCH SELECT COUNT(*) FROM item"), "-1|1\n--\n5")
	// One that is left open after its error is undone.
	tdsRefused(t, db, 3998, "SET XACT_ABORT ON; BEGIN TRY BEGIN TRAN; DELETE FROM item; INSERT INTO item VALUES (1, 1), (1, 1) END TRY BEGIN CATCH SELECT COUNT(*) FROM item END CATCH")
	tdsRefused(t, db, 3930, "SET XACT_ABORT ON; BEGIN TRY BEGIN TRAN; INSERT INTO item VALUES (1, 1) END TRY BEGIN CATCH DELETE FROM item END CATCH")
	tdsIs(t, ask(t, db, "SELECT @@TRANCOUNT, COUNT(*) FROM item"), "0|5")
	tdsRefused(t, db, 628, "SAVE TRAN a")
	tx, _ := db.Begin()
	tdsRefused(t, tx, 6401, "ROLLBACK TRAN b")
	tx.Rollback()
	tdsIs(t, ask(t, db, "CHECK INDEXES"), "item||5|<nil>\nitem|by_n|5|<nil>")
}

func TestBatchLong(t *testing.T) {
	_, db := freshTDS(t)
	tdsDo(t, db, "CREATE TABLE item (id INT PRIMARY KEY, name NVARCHAR(200))")
	var q strings.Builder
	args := []any{}
	for i := range 2000 {
		fmt.Fprintf(&q, "INSERT INTO item (id, name) VALUES (@p%d, N'%s');\n", i+1, strings.Repeat("x", 100))
		args = append(args, i)
	}
	began := time.Now()
	tdsDo(t, db, q.String(), args...)
	t.Logf("2000 statements with a parameter each took %v", time.Since(began))
	tdsIs(t, ask(t, db, "SELECT COUNT(*), MAX(id) FROM item"), "2000|1999")
	in := make([]string, 2000)
	for i := range in {
		in[i] = fmt.Sprintf("@p%d", i+1)
	}
	tdsIs(t, ask(t, db, "SELECT COUNT(*) FROM item WHERE id IN ("+strings.Join(in, ", ")+")", args...), "2000")
}

func TestAppLocks(t *testing.T) {
	_, db := freshTDS(t)
	a, _ := db.Conn(ctx)
	b, _ := db.Conn(ctx)
	defer a.Close()
	defer b.Close()
	lock := "DECLARE @r INT; EXEC @r = sp_getapplock @Resource = 'stock', @LockMode = 'Exclusive', @LockOwner = '%s', @LockTimeout = %d; SELECT @r"
	tdsDo(t, a, "BEGIN TRAN")
	tdsIs(t, ask(t, a, fmt.Sprintf(lock, "Transaction", 0)), "0")
	tdsIs(t, ask(t, a, "SELECT APPLOCK_MODE('public', 'stock', 'Transaction')"), "Exclusive")
	tdsIs(t, ask(t, b, fmt.Sprintf(lock, "Session", 0)), "-1")
	done := make(chan string)
	go func() { s, _ := tryAsk(b, fmt.Sprintf(lock, "Session", 20000)); done <- s }()
	time.Sleep(200 * time.Millisecond)
	tdsDo(t, a, "COMMIT")
	tdsIs(t, <-done, "1")
	tdsIs(t, ask(t, a, fmt.Sprintf(lock, "Session", 0)), "-1")
	tdsDo(t, b, "BEGIN TRAN; ROLLBACK")
	tdsIs(t, ask(t, a, fmt.Sprintf(lock, "Session", 0)), "-1")
	tdsDo(t, b, "EXEC sp_releaseapplock @Resource = 'stock', @LockOwner = 'Session'")
	tdsIs(t, ask(t, a, fmt.Sprintf(lock, "Session", 0)), "0")
	tdsRefused(t, b, 1223, "EXEC sp_releaseapplock 'stock', 'Session'")
	tdsRefused(t, b, 50000, "EXEC sp_getapplock 'stock', 'Exclusive'")
	// It goes when the connection goes back to the pool.
	a.Close()
	c, _ := db.Conn(ctx)
	defer c.Close()
	tdsDo(t, c, "SELECT 1")
	tdsIs(t, ask(t, b, fmt.Sprintf(lock, "Session", 0)), "0")
}

func TestBatchTempTables(t *testing.T) {
	_, db := freshTDS(t)
	tdsDo(t, db, "CREATE TABLE item (id INT PRIMARY KEY, name VARCHAR(20))")
	tdsDo(t, db, "INSERT INTO item VALUES (1, 'nail'), (2, 'saw'), (3, 'lamp')")
	c, _ := db.Conn(ctx)
	defer c.Close()
	tdsDo(t, c, "IF OBJECT_ID(N'tempdb..#pick') IS NOT NULL DROP TABLE #pick; CREATE TABLE #pick (id BIGINT PRIMARY KEY, n INT)")
	tdsDo(t, c, "INSERT INTO #pick VALUES (1, 10), (3, 30), (4, 40)")
	tdsRefused(t, c, 2627, "INSERT INTO #pick VALUES (5, 1), (1, 1)")
	tdsRefused(t, c, 2714, "CREATE TABLE #pick (id INT)")
	tdsIs(t, ask(t, c, "SELECT i.name, p.n FROM #pick p JOIN item i ON i.id = p.id WHERE p.id > 1; SELECT COUNT(*) FROM #pick WHERE id = 5; SELECT #pick.n FROM tempdb..#pick WHERE #pick.id = 1"), "lamp|30\n--\n0\n--\n10")
	tdsIs(t, ask(t, c, "UPDATE #pick SET n = 11 WHERE id = 1; DELETE FROM #pick WHERE id = 4; INSERT INTO #pick VALUES (4, 41); SELECT id, n FROM #pick ORDER BY n DESC"), "4|41\n3|30\n1|11")
	tdsDo(t, c, "CREATE UNIQUE INDEX by_n ON #pick (n)")
	tdsRefused(t, c, 2601, "INSERT INTO #pick VALUES (9, 41)")
	tdsRefused(t, c, 1913, "CREATE INDEX by_n ON #pick (id)")
	// It is part of the transaction, and another connection has its own.
	tdsIs(t, ask(t, c, "BEGIN TRAN; DELETE FROM #pick; UPDATE item SET name = 'x'; CREATE TABLE #b (id INT); INSERT INTO #b VALUES (1); ROLLBACK; SELECT COUNT(*) FROM #pick; SELECT COUNT(*) FROM item WHERE name = 'x'; SELECT OBJECT_ID('tempdb..#b')"), "3\n--\n0\n--\n<nil>")
	tdsIs(t, ask(t, c, "BEGIN TRAN; DROP TABLE #pick; ROLLBACK; BEGIN TRAN; INSERT INTO #pick VALUES (7, 7); COMMIT; SELECT COUNT(*), MAX(n) FROM #pick"), "4|41")
	d, _ := db.Conn(ctx)
	tdsRefused(t, d, 208, "SELECT * FROM #pick")
	tdsDo(t, d, "CREATE TABLE #pick (z INT)")
	d.Close()
	tdsIs(t, ask(t, c, "SELECT id, name INTO #copy FROM item WHERE id < 3; SELECT @@ROWCOUNT; SELECT name FROM #copy ORDER BY id; DROP TABLE #copy; SELECT OBJECT_ID('tempdb..#copy')"), "2\n--\nnail\nsaw\n--\n<nil>")
	tdsRefused(t, c, 1038, "SELECT id + 1 INTO #copy FROM item")
	tdsRefused(t, c, 2705, "SELECT id, id INTO #copy FROM item")
	tdsRefused(t, c, 3701, "DROP TABLE #copy")
	tdsDo(t, c, "DROP TABLE IF EXISTS #copy, #pick")
	tdsRefused(t, c, 208, "SELECT * FROM #pick")
	// One made in a command with parameters goes with it, and its texts see the ones outside.
	tdsIs(t, ask(t, c, "CREATE TABLE #in (a INT); INSERT INTO #in VALUES (@p1); EXEC ('INSERT INTO #in VALUES (2); CREATE TABLE #deep (a INT)'); SELECT SUM(a) FROM #in", 5), "7")
	tdsRefused(t, c, 208, "SELECT * FROM #in")
	tdsDo(t, c, "CREATE TABLE #out (a INT)")
	tdsIs(t, ask(t, c, "INSERT INTO #out VALUES (@p1); SELECT a FROM #out", 5), "5")
	c.Close()
	c, _ = db.Conn(ctx)
	// The pool gave back the same connection, and it was reset.
	tdsRefused(t, c, 208, "SELECT * FROM #out")

	tdsIs(t, ask(t, c, "DECLARE @t TABLE (id INT PRIMARY KEY, n INT); BEGIN TRAN; INSERT INTO @t VALUES (1, 1), (2, 2); INSERT INTO item VALUES (9, 'z'); ROLLBACK; SELECT x.id, i.name FROM @t x JOIN item i ON i.id = x.id; SELECT COUNT(*) FROM item"), "1|nail\n2|saw\n--\n3")
	tdsIs(t, ask(t, c, "DECLARE @t TABLE (id INT PRIMARY KEY); INSERT INTO @t VALUES (1); BEGIN TRY INSERT INTO @t VALUES (2), (1) END TRY BEGIN CATCH SELECT ERROR_NUMBER() END CATCH; DELETE FROM @t WHERE id = 1; SELECT COUNT(*) FROM @t"), "2627\n--\n0")
	tdsRefused(t, c, 1087, "SELECT * FROM @t")
	tdsRefused(t, c, 1087, "DECLARE @t INT; SELECT * FROM @t")
	tdsRefused(t, c, 137, "DECLARE @t TABLE (id INT); SELECT @t")
	tdsRefused(t, c, 1087, "DECLARE @t TABLE (id INT); EXEC ('SELECT * FROM @t')")
	tdsIs(t, ask(t, db, "SELECT COUNT(*) FROM sys.tables"), "1")
}

func TestSequences(t *testing.T) {
	s, db := freshTDS(t)
	tdsDo(t, db, "CREATE SEQUENCE dbo.item_seq AS BIGINT START WITH 1 INCREMENT BY 1 MINVALUE 1 NO MAXVALUE NO CYCLE CACHE 50")
	tdsIs(t, ask(t, db, "SELECT NEXT VALUE FOR dbo.item_seq; SELECT NEXT VALUE FOR item_seq AS n, NEXT VALUE FOR item_seq; DECLARE @n BIGINT = NEXT VALUE FOR item_seq; SELECT @n"), "1\n--\n2|2\n--\n3")
	tdsIs(t, ask(t, db, "DECLARE @i INT = 0, @s INT = 0; WHILE @i < 5 BEGIN SET @s += NEXT VALUE FOR item_seq; SET @i += 1 END; SELECT @s"), "30")
	tdsIs(t, ask(t, db, "BEGIN TRAN; SELECT NEXT VALUE FOR item_seq; ROLLBACK; SELECT NEXT VALUE FOR item_seq"), "9\n--\n10")
	tdsIs(t, ask(t, db, `DECLARE @f SQL_VARIANT, @l SQL_VARIANT
		EXEC sys.sp_sequence_get_range @sequence_name = N'dbo.item_seq', @range_size = 50, @range_first_value = @f OUTPUT, @range_last_value = @l OUTPUT
		SELECT CAST(@f AS BIGINT), @l; SELECT NEXT VALUE FOR item_seq`), "11|60\n--\n61")
	tdsIs(t, ask(t, db, "SELECT name, start_value, increment, current_value, SCHEMA_NAME(schema_id) FROM sys.sequences; SELECT COUNT(*) FROM sys.objects WHERE type = 'SO' AND object_id = OBJECT_ID('item_seq', 'SO')"), "item_seq|1|1|61|dbo\n--\n1")
	tdsDo(t, db, "ALTER SEQUENCE item_seq RESTART WITH 5 INCREMENT BY -2 MINVALUE 1")
	tdsIs(t, ask(t, db, "SELECT NEXT VALUE FOR item_seq; SELECT NEXT VALUE FOR item_seq; SELECT NEXT VALUE FOR item_seq"), "5\n--\n3\n--\n1")
	tdsRefused(t, db, 11728, "SELECT NEXT VALUE FOR item_seq")
	tdsRefused(t, db, 2714, "CREATE SEQUENCE item_seq")
	tdsRefused(t, db, 2714, "CREATE TABLE item_seq (id INT)")
	tdsRefused(t, db, 208, "SELECT NEXT VALUE FOR nothing")
	tdsRefused(t, db, 102, "SELECT NEXT VALUE FOR item_seq FROM sys.tables")
	// It is made at once, and the transaction goes on.
	tdsDo(t, db, "CREATE TABLE item (id INT PRIMARY KEY)")
	tdsIs(t, ask(t, db, `BEGIN TRAN; INSERT INTO item VALUES (1)
		BEGIN TRY CREATE SEQUENCE item_seq END TRY BEGIN CATCH SELECT ERROR_NUMBER(), XACT_STATE() END CATCH
		CREATE SEQUENCE other AS INT; SELECT NEXT VALUE FOR other; COMMIT; SELECT COUNT(*) FROM item`), "2714|1\n--\n1\n--\n1")
	tdsDo(t, db, "DROP SEQUENCE other; DROP SEQUENCE IF EXISTS other")
	tdsRefused(t, db, 208, "DROP SEQUENCE other")

	// Asked by many at once, inside transactions that end either way, each one is given once.
	tdsDo(t, db, "CREATE SEQUENCE code")
	var wait sync.WaitGroup
	seen := make(chan int64, 2000)
	for w := range 8 {
		wait.Add(1)
		go func() {
			defer wait.Done()
			for i := range 20 {
				tx, err := db.Begin()
				if err != nil {
					t.Error(err)
					return
				}
				var n int64
				if err := tx.QueryRow("SELECT NEXT VALUE FOR code").Scan(&n); err != nil {
					t.Error(err)
				}
				seen <- n
				if (w+i)%2 == 0 {
					tx.Commit()
				} else {
					tx.Rollback()
				}
			}
		}()
	}
	wait.Wait()
	close(seen)
	all := map[int64]bool{}
	for n := range seen {
		if all[n] || n < 1 || n > 160 {
			t.Errorf("%d again", n)
		}
		all[n] = true
	}
	db.Close()
	s.kill()
	s = start(t, s.folder, "--tds", "0")
	tdsIs(t, ask(t, s.tdsDB(t, ""), "SELECT NEXT VALUE FOR code"), "161")
}

func TestForJSON(t *testing.T) {
	_, db := freshTDS(t)
	tdsDo(t, db, "CREATE TABLE item (id INT PRIMARY KEY, name NVARCHAR(20), ok BIT); INSERT INTO item VALUES (1, N'a "+`"b"`+"', 1), (2, NULL, 0)")
	tdsIs(t, ask(t, db, "SELECT id, name, ok FROM item ORDER BY id FOR JSON PATH"), `[{"id":1,"name":"a \"b\"","ok":true},{"id":2,"ok":false}]`)
	// The names keep their capitals, which count in JSON.
	tdsDo(t, db, "CREATE TABLE sale (Id INT PRIMARY KEY, [Item Name] NVARCHAR(20), ok BIT); INSERT INTO sale VALUES (1, N'saw', 0)")
	tdsIs(t, ask(t, db, "SELECT (SELECT s.* FOR JSON PATH, WITHOUT_ARRAY_WRAPPER) FROM sale s; SELECT COLUMN_NAME FROM INFORMATION_SCHEMA.COLUMNS WHERE TABLE_NAME = 'sale' ORDER BY ORDINAL_POSITION"), `{"Id":1,"Item Name":"saw","ok":false}`+"\n--\nId\nItem Name\nok")
	tdsIs(t, ask(t, db, "DECLARE @j NVARCHAR(MAX) = (SELECT id AS [item.id] FROM item WHERE id = @p1 FOR JSON PATH); SELECT @j, JSON_VALUE(@j, '$[0].item.id'); SELECT i.id FROM OPENJSON(@j) WITH (id INT '$.item.id') i", 2), `[{"item":{"id":2}}]|2`+"\n--\n2")
}

// Numbers for the rows of a query, in the order that OVER says.
func TestSequenceOver(t *testing.T) {
	_, db := freshTDS(t)
	tdsDo(t, db, "CREATE TABLE item (id INT PRIMARY KEY, name VARCHAR(20)); INSERT INTO item VALUES (1, 'saw'), (2, 'nail'), (3, 'lamp')")
	tdsDo(t, db, "CREATE TABLE sale (id BIGINT PRIMARY KEY, item VARCHAR(20), qty INT, again DECIMAL(9, 2)); CREATE SEQUENCE dbo.sale_id START WITH 500 INCREMENT BY 10")
	tdsIs(t, ask(t, db, "INSERT INTO sale (id, item, qty, again) SELECT NEXT VALUE FOR dbo.sale_id OVER (ORDER BY i.name), i.name, @p1, NEXT VALUE FOR sale_id OVER (ORDER BY i.name) FROM item i; SELECT @@ROWCOUNT; SELECT id, item, qty, again FROM sale ORDER BY id", 7), "3\n--\n500|lamp|7|500.00\n510|nail|7|510.00\n520|saw|7|520.00")
	tdsIs(t, ask(t, db, "INSERT INTO sale (id, item) OUTPUT inserted.id SELECT NEXT VALUE FOR sale_id, name FROM item WHERE id = 1"), "530")
	tdsIs(t, ask(t, db, "INSERT INTO sale (id, item) SELECT NEXT VALUE FOR sale_id, name FROM item WHERE id > 9; INSERT INTO sale (id) SELECT NEXT VALUE FOR sale_id; SELECT MAX(id), COUNT(*) FROM sale"), "540|5")
	for _, q := range []string{"SELECT DISTINCT NEXT VALUE FOR sale_id, name FROM item", "SELECT 1 + NEXT VALUE FOR sale_id OVER (ORDER BY id), name FROM item", "SELECT NEXT VALUE FOR sale_id OVER (ORDER BY id), NEXT VALUE FOR sale_id FROM item", "SELECT n, 'a' FROM (SELECT NEXT VALUE FOR sale_id AS n FROM item) q"} {
		tdsRefused(t, db, 102, "INSERT INTO sale (id, item) "+q)
	}
	tdsRefused(t, db, 102, "SELECT NEXT VALUE FOR sale_id OVER (ORDER BY id) FROM item")
}

// Views change, and their text can be read, as the one of the others.
func TestAlterView(t *testing.T) {
	_, db := freshTDS(t)
	tdsDo(t, db, "CREATE TABLE item (id INT PRIMARY KEY, n INT); INSERT INTO item VALUES (1, 7), (2, 8)")
	tdsRefused(t, db, 208, "ALTER VIEW few AS SELECT id FROM item")
	tdsDo(t, db, "\uFEFFCREATE OR ALTER VIEW few AS\u200B SELECT id FROM item")
	tdsDo(t, db, "CREATE OR ALTER VIEW dbo.few AS SELECT id, n FROM item WHERE id = 1;")
	tdsIs(t, ask(t, db, "SELECT * FROM few"), "1|7")
	tdsDo(t, db, "ALTER VIEW few AS SELECT n FROM item WHERE id = 2")
	tdsIs(t, ask(t, db, "SELECT * FROM few; SELECT OBJECT_DEFINITION(OBJECT_ID('dbo.few')); SELECT COUNT(*) FROM sys.sql_modules WHERE definition LIKE '%CREATE VIEW few%'"), "8\n--\nCREATE VIEW few AS SELECT n FROM item WHERE id = 2\n--\n1")
	tdsRefused(t, db, 2714, "CREATE VIEW few AS SELECT 1 AS a")
	tdsRefused(t, db, 2714, "CREATE OR ALTER VIEW item AS SELECT 1 AS a")
	tdsRefused(t, db, 4429, "ALTER VIEW few AS SELECT n FROM few")
	tdsDo(t, db, "CREATE VIEW more AS SELECT n FROM few")
	tdsRefused(t, db, 4429, "ALTER VIEW few AS SELECT n FROM more")
	tdsIs(t, ask(t, db, "SELECT n FROM more"), "8")
	tdsIs(t, ask(t, db, "SELECT id, n AS amount, id * 2 AS twice INTO kept FROM item WHERE id < 3; SELECT @@ROWCOUNT; INSERT INTO kept VALUES (9, 9, 9); SELECT COUNT(*) FROM kept"), "2\n--\n3")
	tdsIs(t, ask(t, db, "SELECT TOP 0 * INTO shape FROM kept; SELECT name FROM sys.columns WHERE object_id = OBJECT_ID('shape') ORDER BY column_id; DROP TABLE shape, kept"), "id\namount\ntwice")
	tdsRefused(t, db, 2714, "SELECT id INTO item FROM item")
	tdsRefused(t, db, 50000, "BEGIN TRAN; SELECT id INTO kept FROM item")
	tdsIs(t, ask(t, db, "SELECT QUOTENAME('a]b'), QUOTENAME('it''s', ''''), QUOTENAME('a', '('), QUOTENAME('a', 'x'), QUOTENAME(NULL), LEN(QUOTENAME(REPLICATE('a', 128))), QUOTENAME(REPLICATE('a', 129)), COUNT_BIG(*) FROM item WHERE id < 0"), "[a]]b]|'it''s'|(a)|<nil>|<nil>|130|<nil>|0")
	tdsRefused(t, db, 102, "DECLARE @v INT; UPDATE item SET @v =")
	tdsRefused(t, db, 102, "SELECT $aaaaãa")
	tdsIs(t, ask(t, db, "-- ãã\nSELECT 1"), "1")
	tdsRefused(t, db, 3701, "DROP VIEW nothing")
	tdsRefused(t, db, 3701, "DROP INDEX nothing ON item")
	tdsDo(t, db, "DROP VIEW IF EXISTS nothing; DROP INDEX IF EXISTS nothing ON item; CREATE CLUSTERED INDEX by_n ON item (n); DROP INDEX by_n ON item")
	tdsDo(t, db, "CREATE TYPE dbo.id_list AS TABLE (id INT)")
	tdsIs(t, ask(t, db, "SELECT IIF(TYPE_ID('dbo.id_list') IS NULL, 0, 1), TYPE_ID('dbo.nothing'), TYPE_ID('int'); SELECT name, is_table_type FROM sys.types WHERE is_user_defined = 1; SELECT NCHAR(233), 7 / 2., CAST(7 AS INT) / 100."), "1|<nil>|56\n--\nid_list|true\n--\né|3.500000|0.070000")
}
