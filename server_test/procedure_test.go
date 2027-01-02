package server

import (
	"bytes"
	"context"
	"database/sql"
	"net"
	"slices"
	"testing"
	"time"

	mssql "github.com/microsoft/go-mssqldb"
)

func TestProcedures(t *testing.T) {
	_, db := freshTDS(t)
	tdsDo(t, db, "CREATE TABLE sale (id INT PRIMARY KEY, qty INT)")
	tdsDo(t, db, "INSERT INTO sale VALUES (1, 5), (2, 7), (3, 9)")
	tdsDo(t, db, `CREATE OR ALTER PROCEDURE dbo.close_sale @id BIGINT, @done INT OUTPUT AS
BEGIN
  SET NOCOUNT ON; SET XACT_ABORT ON;
  BEGIN TRY BEGIN TRAN; UPDATE sale SET qty = 0 WHERE id = @id; SET @done = @@ROWCOUNT; COMMIT; END TRY
  BEGIN CATCH IF @@TRANCOUNT > 0 ROLLBACK; THROW; END CATCH
END`)
	tdsIs(t, ask(t, db, "DECLARE @n INT; EXEC close_sale 2, @n OUTPUT; SELECT @n; EXEC dbo.close_sale @id = 99, @done = @n OUTPUT; SELECT @n; SELECT qty FROM sale WHERE id = 2"), "1\n--\n0\n--\n0")
	// By RPC, as a driver calls it.
	var done int
	var status mssql.ReturnStatus
	if _, err := db.Exec("close_sale", sql.Named("id", 3), sql.Named("done", sql.Out{Dest: &done}), &status); err != nil || done != 1 || status != 0 {
		t.Errorf("%d %d %v", done, status, err)
	}

	tdsDo(t, db, "CREATE PROC find_sale (@least INT = 1, @name VARCHAR(5) = 'all') WITH RECOMPILE AS SELECT id, @name FROM sale WHERE id >= @least ORDER BY id; RETURN @least * 10")
	tdsIs(t, ask(t, db, "DECLARE @r INT; EXEC @r = find_sale 3; SELECT @r; EXEC find_sale @name = 'some text', @least = 2; EXECUTE find_sale DEFAULT, 'x'"), "3|all\n--\n30\n--\n2|some \n3|some \n--\n1|x\n2|x\n3|x")
	rows, err := db.Query("find_sale", sql.Named("least", 2), &status)
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for rows.Next() {
		n++
	}
	if rows.Close(); n != 2 || status != 20 {
		t.Errorf("%d rows, and it returned %d", n, status)
	}
	tdsRefused(t, db, 201, "EXEC close_sale 1")
	tdsRefused(t, db, 8145, "EXEC find_sale @other = 1")
	tdsRefused(t, db, 8144, "EXEC find_sale 1, 'a', 3")
	tdsRefused(t, db, 8162, "DECLARE @a INT; EXEC find_sale @a OUTPUT")
	tdsRefused(t, db, 2714, "CREATE PROC find_sale AS SELECT 1")
	tdsRefused(t, db, 2812, "ALTER PROC nothing AS SELECT 1")
	tdsRefused(t, db, 102, "CREATE PROC wrong AS SELEC 1")
	tdsDo(t, db, "CREATE PROC few_of @a INT NOT NULL = +5, @b VARCHAR(9) NULL = word, @c DECIMAL(9,2) = -.5, @d VARCHAR(9) = [a b], @e DATE = '20260102', @f INT = NULL OUTPUT AS SELECT @a, @b, @c, @d, @e, @f")
	// The first statement of a batch needs no EXEC.
	tdsIs(t, ask(t, db, "few_of"), "5|word|-0.50|a b|2026-01-02 00:00:00|<nil>")
	tdsIs(t, ask(t, db, "-- a\n[dbo].few_of 1, @f = 2 SELECT 7"), "1|word|-0.50|a b|2026-01-02 00:00:00|2\n--\n7")
	tdsIs(t, ask(t, db, "EXEC ('dbo.few_of 1, DEFAULT, 3')"), "1|word|3.00|a b|2026-01-02 00:00:00|<nil>")
	tdsRefused(t, db, 2812, "SELEC 1")
	tdsRefused(t, db, 102, "SELECT 1; few_of 1")
	tdsRefused(t, db, 102, "CREATE PROC wrong AS")
	tdsRefused(t, db, 137, "CREATE PROC wrong AS SELECT @a")

	// A change is seen by who ran it before, and one that calls itself keeps its variables.
	tdsDo(t, db, "ALTER PROCEDURE find_sale AS SELECT 'new'")
	tdsIs(t, ask(t, db, "EXEC find_sale"), "new")
	tdsDo(t, db, "CREATE PROC down @n INT, @sum INT OUTPUT AS BEGIN DECLARE @rest INT = 0, @left INT = @n - 1; IF @n > 0 EXEC down @left, @rest OUTPUT; SET @sum = @rest + @n END")
	tdsIs(t, ask(t, db, "DECLARE @s INT; EXEC down 20, @s OUTPUT; SELECT @s; EXEC down 3, @s OUTPUT; SELECT @s"), "210\n--\n6")
	tdsRefused(t, db, 217, "DECLARE @s INT; EXEC down 40, @s OUTPUT")
	tdsIs(t, ask(t, db, "DECLARE @a UNIQUEIDENTIFIER, @b UNIQUEIDENTIFIER, @i INT = 0; WHILE @i < 2 BEGIN SET @b = @a; SET @a = NEWID(); SET @i += 1 END; SELECT CASE WHEN @a = @b THEN 'same' ELSE 'two' END, LEN(CAST(@b AS VARCHAR(40)))"), "two|36")
	tdsDo(t, db, "CREATE PROC twice @a INT AS DECLARE @n INT; SELECT @n; SET @n = @a")
	tdsIs(t, ask(t, db, "EXEC twice 1; EXEC twice 2"), "<nil>\n--\n<nil>")

	// Errors know where they come from, and a TRY outside catches the ones inside.
	tdsDo(t, db, "CREATE PROC fails @n INT AS\nBEGIN\n  CREATE TABLE #a (id INT PRIMARY KEY)\n  INSERT INTO #a VALUES (@n)\n  INSERT INTO #a VALUES (@n)\nEND")
	tdsIs(t, ask(t, db, "BEGIN TRY EXEC fails 1 END TRY BEGIN CATCH SELECT ERROR_NUMBER(), ERROR_PROCEDURE(), ERROR_LINE(), OBJECT_ID('tempdb..#a') END CATCH; SELECT ERROR_NUMBER()"), "2627|fails|5|<nil>\n--\n<nil>")
	tdsDo(t, db, "CREATE PROC opens AS BEGIN TRAN")
	c, _ := db.Conn(ctx)
	defer c.Close()
	tdsRefused(t, c, 266, "EXEC opens")
	tdsIs(t, ask(t, c, "SELECT @@TRANCOUNT"), "1")
	tdsDo(t, c, "ROLLBACK")
	tdsIs(t, ask(t, c, "SET NOCOUNT OFF; EXEC close_sale 1, 0; UPDATE sale SET qty = 1; SELECT XACT_STATE()"), "0")

	tdsIs(t, ask(t, db, "SELECT name, type_desc FROM sys.procedures WHERE name = 'down'; SELECT OBJECT_ID('down', 'P') - object_id FROM sys.procedures WHERE name = 'down'; SELECT definition FROM sys.sql_modules WHERE object_id = OBJECT_ID('opens')"), "down|SQL_STORED_PROCEDURE\n--\n0\n--\nCREATE PROC opens AS BEGIN TRAN")
	tdsDo(t, db, "DROP PROCEDURE opens, fails; DROP PROC IF EXISTS opens")
	tdsRefused(t, db, 2812, "EXEC opens")
	tdsRefused(t, db, 3701, "DROP PROCEDURE opens")
}

func TestProcedureCursors(t *testing.T) {
	_, db := freshTDS(t)
	tdsDo(t, db, "CREATE TABLE item (id INT PRIMARY KEY, name VARCHAR(20))")
	tdsDo(t, db, "INSERT INTO item VALUES (1, 'nail'), (2, 'saw'), (3, 'lamp')")
	tdsIs(t, ask(t, db, `DECLARE @id INT, @name VARCHAR(20), @all VARCHAR(99) = '', @from INT = 2
		DECLARE c CURSOR LOCAL FAST_FORWARD FOR SELECT id, name FROM item WHERE id >= @from ORDER BY id
		SET @from = 99
		OPEN c
		FETCH NEXT FROM c INTO @id, @name
		WHILE @@FETCH_STATUS = 0
		BEGIN
			SET @all += @name + ';'
			DELETE FROM item WHERE id = 3
			FETCH NEXT FROM c INTO @id, @name
		END
		CLOSE c
		DEALLOCATE c
		SELECT @all, @id, @@FETCH_STATUS`), "saw;lamp;|3|-1")
	tdsIs(t, ask(t, db, "DECLARE @n INT; DECLARE c CURSOR SCROLL FOR SELECT id FROM item ORDER BY id; OPEN c; FETCH LAST FROM c INTO @n; SELECT @n; FETCH PRIOR FROM c INTO @n; SELECT @n; FETCH ABSOLUTE -1 FROM c INTO @n; SELECT @n; FETCH RELATIVE 5 FROM c INTO @n; SELECT @@FETCH_STATUS"), "2\n--\n1\n--\n2\n--\n-1")
	tdsRefused(t, db, 16916, "OPEN c")
	tdsRefused(t, db, 16917, "DECLARE @n INT; DECLARE c CURSOR FOR SELECT 1; FETCH c INTO @n")
	tdsRefused(t, db, 16915, "DECLARE c CURSOR FOR SELECT 1; DECLARE c CURSOR FOR SELECT 1")
	tdsRefused(t, db, 16924, "DECLARE @n INT; DECLARE c CURSOR FOR SELECT 1, 2; OPEN c; FETCH c INTO @n")
}

// What a procedure gives back to a program, and what it does inside a transaction.
func TestProceduresAndTransactions(t *testing.T) {
	s, db := freshTDS(t)
	c := s.on(t, "x")
	do := func(q string, args ...any) {
		t.Helper()
		if _, err := c.ExecContext(ctx, q, args...); err != nil {
			t.Fatal(q, err)
		}
	}
	refused := func(want, q string, args ...any) {
		t.Helper()
		if _, err := c.ExecContext(ctx, q, args...); code(err) != want {
			t.Errorf("%s: %v, and not %s", q, err, want)
		}
	}
	do("CREATE TABLE sale (id INT PRIMARY KEY, qty INT)")
	do("CREATE PROCEDURE add_sale @id INT, @qty INT = 1, @count INT OUTPUT, @name VARCHAR(20) OUTPUT AS BEGIN TRAN; INSERT INTO sale VALUES (@id, @qty); PRINT 'x'; COMMIT; SELECT @count = COUNT(*) FROM sale; SET @name = 'sale ' + CAST(@id AS VARCHAR(9))")
	var n int
	var name string
	if _, err := c.ExecContext(ctx, "add_sale", sql.Named("id", 7), sql.Named("qty", 3), sql.Named("count", sql.Out{Dest: &n}), sql.Named("name", sql.Out{Dest: &name})); err != nil || n != 1 || name != "sale 7" {
		t.Errorf("%d %q %v", n, name, err)
	}
	refused("2627", "EXEC add_sale 7, 1, NULL, NULL")
	refused("201", "EXEC add_sale 7")
	refused("2812", "EXEC nothing 7")
	tdsIs(t, ask(t, db, "DECLARE @n INT, @s VARCHAR(9); EXEC add_sale 8, DEFAULT, @n OUTPUT, @s OUTPUT; SELECT @n, @s"), "2|sale 8")
	// Inside a transaction it is part of it.
	do("BEGIN TRANSACTION")
	do("EXEC add_sale 9, 1, NULL, NULL")
	do("ROLLBACK")
	tdsIs(t, ask(t, db, "SELECT COUNT(*) FROM sale"), "2")
	do("CREATE OR ALTER PROCEDURE ends AS ROLLBACK")
	do("BEGIN TRANSACTION")
	do("INSERT INTO sale VALUES (10, 1)")
	refused("266", "EXEC ends")
	tdsIs(t, ask(t, c, "SELECT @@TRANCOUNT, COUNT(*) FROM sale"), "0|2")
	do("CREATE PROCEDURE raises AS THROW 50007, 'no more', 1")
	refused("50007", "EXEC raises")
	do("CREATE PROCEDURE answers AS SELECT 1")
	tdsIs(t, ask(t, db, "EXEC answers; SELECT COUNT(*) FROM sale"), "1\n--\n2")
	do("BEGIN TRANSACTION")
	refused("50000", "CREATE PROCEDURE z AS SELECT 1")
	do("ROLLBACK")
	do("DROP PROCEDURE ends")
	do("DROP PROCEDURE IF EXISTS ends")
	refused("3701", "DROP PROCEDURE ends")
}

// The rows that a procedure answers, put in a table.
func TestInsertExec(t *testing.T) {
	_, db := freshTDS(t)
	tdsDo(t, db, "CREATE TABLE item (id INT PRIMARY KEY, n INT); INSERT INTO item (item.id, n) VALUES (1, 7), (2, 8)")
	tdsDo(t, db, "CREATE PROCEDURE few @a INT, @how INT = 0 OUTPUT AS BEGIN SET @how = 5; PRINT 'x'; SELECT id, n FROM item WHERE id >= @a; RETURN 3 END")
	tdsRefused(t, db, 2812, "DECLARE @p NVARCHAR(50); EXEC @p")
	tdsRefused(t, db, 2812, "DECLARE @p NVARCHAR(50) = ''; EXEC @p 'SELECT 1'")
	tdsIs(t, ask(t, db, "CREATE TABLE #t (id INT, n INT); INSERT INTO #t EXEC few 2; SELECT @@ROWCOUNT; SELECT * FROM #t"), "1\n--\n2|8")
	tdsIs(t, ask(t, db, "DECLARE @t TABLE (n INT, id INT, k INT IDENTITY(1,1)), @h INT, @r INT; INSERT INTO @t (id, n) EXEC @r = few @a = 1, @how = @h OUTPUT; SELECT id, n, k, @h, @r FROM @t"), "1|7|1|5|3\n2|8|2|5|3")
	tdsIs(t, ask(t, db, "DECLARE @t TABLE (id INT); INSERT @t EXEC ('SELECT id FROM item; SELECT n FROM item'); SELECT SUM(id) FROM @t"), "18")
	tdsIs(t, ask(t, db, "DECLARE @t TABLE (id INT); INSERT @t EXEC sp_executesql N'SELECT id FROM item WHERE id = @a', N'@a INT', @a = 2; SELECT id FROM @t"), "2")
	tdsRefused(t, db, 213, "DECLARE @t TABLE (id INT); INSERT INTO @t EXEC few 1")
	tdsDo(t, db, "CREATE PROCEDURE all_of AS BEGIN DECLARE @t TABLE (id INT, n INT); INSERT INTO @t EXEC few 1; SELECT * FROM @t END")
	tdsIs(t, ask(t, db, "EXEC all_of"), "1|7\n2|8")
	tdsIs(t, ask(t, db, "DECLARE @t TABLE (id INT, n INT); BEGIN TRY INSERT INTO @t EXEC all_of END TRY BEGIN CATCH SELECT ERROR_NUMBER() END CATCH; SELECT COUNT(*) FROM @t"), "8164\n--\n0")

	before := time.Now()
	tdsIs(t, ask(t, db, "WAITFOR DELAY '00:00:00.300'; SELECT 1"), "1")
	if took := time.Since(before); took < 300*time.Millisecond {
		t.Error(took)
	}
	tdsRefused(t, db, 148, "WAITFOR DELAY 'soon'")
	gone, stop := context.WithTimeout(ctx, 200*time.Millisecond)
	defer stop()
	before = time.Now()
	if _, err := db.ExecContext(gone, "WAITFOR DELAY '00:00:30'"); err == nil || time.Since(before) > 5*time.Second {
		t.Error(err, time.Since(before))
	}
}

// Tables as parameters, of a type that the program made.
func TestProcedureTables(t *testing.T) {
	_, db := freshTDS(t)
	tdsDo(t, db, "CREATE TABLE item (id BIGINT PRIMARY KEY, price DECIMAL(9,2))")
	tdsDo(t, db, "INSERT INTO item VALUES (1, 10.50), (2, 7.25), (3, 3.00)")
	tdsDo(t, db, "CREATE TYPE dbo.id_list AS TABLE (id BIGINT NOT NULL PRIMARY KEY, name NVARCHAR(20) NULL, made DATETIME NULL, UNIQUE (name))")
	tdsDo(t, db, "CREATE PROCEDURE sum_of @ids dbo.id_list READONLY, @more INT = 0 AS SELECT SUM(price) + @more, (SELECT COUNT(*) FROM @ids) FROM item WHERE id IN (SELECT id FROM @ids)")
	tdsIs(t, ask(t, db, "DECLARE @l dbo.id_list; INSERT INTO @l (id) VALUES (1); INSERT INTO @l VALUES (2, 'b', '2026-01-02'); EXEC dbo.sum_of @l; EXEC sum_of @more = 1, @ids = @l; SELECT COUNT(*) FROM @l; EXEC sum_of"), "17.75|2\n--\n18.75|2\n--\n2\n--\n<nil>|0")
	tdsIs(t, ask(t, db, "DECLARE @l id_list; INSERT INTO @l (id) VALUES (3); EXEC sp_executesql N'SELECT id FROM @x', N'@x dbo.id_list READONLY', @x = @l"), "3")

	type row struct {
		ID   int64
		Name *string
		Made *time.Time
	}
	name, made := "lamp", time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	list := mssql.TVP{TypeName: "dbo.id_list", Value: []row{{1, &name, &made}, {3, nil, nil}}}
	var total string
	var n int
	if err := db.QueryRow("sum_of", sql.Named("ids", list), sql.Named("more", 2)).Scan(&total, &n); err != nil || total != "15.50" || n != 2 {
		t.Errorf("%s %d %v", total, n, err)
	}
	var back time.Time
	if err := db.QueryRow("SELECT i.price, x.name, x.made FROM @ids x JOIN item i ON i.id = x.id WHERE x.name = @name", sql.Named("ids", list), sql.Named("name", "lamp")).Scan(&total, &name, &back); err != nil || total != "10.50" || !back.Equal(made) {
		t.Errorf("%s %s %v %v", total, name, back, err)
	}
	if err := db.QueryRow("SELECT COUNT(*) FROM @ids", sql.Named("ids", mssql.TVP{TypeName: "dbo.id_list", Value: []row{}})).Scan(&n); err != nil || n != 0 {
		t.Error(n, err)
	}
	tdsRefused(t, db, 2627, "DECLARE @l id_list; INSERT INTO @l (id) VALUES (3), (3)")
	tdsRefused(t, db, 206, "EXEC sum_of 1")
	tdsRefused(t, db, 2715, "DECLARE @l dbo.nothing")
	tdsRefused(t, db, 102, "DECLARE @l FLOAT")
	tdsRefused(t, db, 102, "CREATE PROCEDURE q @a dbo.id_list AS SELECT 1")
	tdsDo(t, db, "DROP PROCEDURE sum_of; DROP TYPE dbo.id_list")
	tdsRefused(t, db, 2715, "DECLARE @l dbo.id_list")
}

// The names of the parameters are found without looking at capitals, and go back as the client wrote them.
func TestProcedureNames(t *testing.T) {
	s, db := freshTDS(t)
	tdsDo(t, db, "CREATE PROCEDURE split_sale @saleId INT, @First INT OUTPUT, @SECOND NVARCHAR(50) OUTPUT AS SET @first = @saleId * 2; SET @second = 'two'; RETURN 7")
	for _, names := range [][3]string{{"saleId", "First", "SECOND"}, {"SALEID", "FIRST", "second"}, {"saleid", "first", "Second"}} {
		var first int64
		var second string
		var status mssql.ReturnStatus
		if _, err := db.Exec("split_sale", sql.Named(names[0], 21), sql.Named(names[2], sql.Out{Dest: &second}), sql.Named(names[1], sql.Out{Dest: &first}), &status); err != nil || first != 42 || second != "two" || status != 7 {
			t.Error(names, first, second, status, err)
		}
		if _, err := db.Exec("SET @FIRST = @saleID * 3; SET @second = 'six'", sql.Named(names[0], 5), sql.Named(names[2], sql.Out{Dest: &second}), sql.Named(names[1], sql.Out{Dest: &first})); err != nil || first != 15 || second != "six" {
			t.Error(names, first, second, err)
		}
	}
	// What goes by, because this driver does not look at capitals either.
	c, err := net.Dial("tcp", s.tds)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	tdsHello(t, c)
	call := append(slices.Clone(tdsHeaders), 10, 0)
	call = append(append(call, utf16le("split_sale")...), 0, 0)
	for name, flags := range map[string]byte{"@SaleID": 0, "@FIRST": 1, "@second": 1} {
		call = append(append(append(call, byte(len(name))), utf16le(name)...), flags, 0x26, 4, 4, 7, 0, 0, 0)
	}
	c.Write(packet(3, 1, call))
	b, err := tdsAnswer(c)
	if err != nil || !bytes.Contains(b, utf16le("@FIRST")) || !bytes.Contains(b, utf16le("@second")) {
		t.Errorf("%q %v", b, err)
	}
}
