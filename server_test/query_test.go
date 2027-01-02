package server

import (
	"database/sql"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/golang-sql/civil"
	mssql "github.com/microsoft/go-mssqldb"
	"github.com/shopspring/decimal"
)

// answer is the rows of a query as `a|b;c|d`.
func answer(t *testing.T, c querier, q string, args ...any) string {
	t.Helper()
	return strings.ReplaceAll(ask(t, c, q, args...), "\n", ";")
}

// expect runs a query and compares its rows.
func expect(t *testing.T, c querier, want, q string, args ...any) {
	t.Helper()
	if got := answer(t, c, q, args...); got != want {
		t.Errorf("%s %v\ngot  %s\nwant %s", q, args, got, want)
	}
}

func TestDatesWithTime(t *testing.T) {
	c := fresh(t).on(t, "x")
	answer(t, c, "CREATE TABLE sale (id INT, at DATETIME)")
	for i, at := range []time.Time{
		time.Date(2026, 1, 31, 23, 59, 59, 999_000_000, time.UTC),
		time.Date(1969, 12, 31, 23, 59, 58, 1_000_000, time.UTC),
	} {
		answer(t, c, "INSERT INTO sale VALUES (@p1, @p2)", i+1, at)
		// A fraction is cut from what is stored and from what it is compared with.
		expect(t, c, fmt.Sprintf("%d|%s", i+1, at.Format("2006-01-02 15:04:05")), "SELECT * FROM sale WHERE at = @p1", at)
	}
	expect(t, c, "2;1", "SELECT id FROM sale ORDER BY at")
	expect(t, c, "1", "SELECT id FROM sale WHERE at BETWEEN @p1 AND @p2", "2026-01-31", "2026-02-01")
}

// shop is a database with some customers and their sales.
func shop(t *testing.T) *sql.Conn {
	t.Helper()
	c := fresh(t).on(t, "x")
	for _, q := range []string{
		"CREATE TABLE customer (id INT, name TEXT, since DATE)",
		"INSERT INTO customer VALUES (1, 'Ann', '2020-02-29'), (2, 'Bob', '2021-12-31'), (3, 'Cid', NULL)",
		"CREATE TABLE sale (id INT, customer INT, at DATETIME, amount DECIMAL(10,2), units INT)",
		`INSERT INTO sale VALUES (1, 1, '2026-01-31 23:59:59', 10.00, 3), (2, 1, '2026-02-01', 20.55, NULL),
			(3, 2, '2026-02-28 12:30:00', -5.00, 2), (4, 3, NULL, 0.01, 0)`,
	} {
		if _, err := c.ExecContext(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	return c
}

func TestExpressions(t *testing.T) {
	c := shop(t)
	expect(t, c, "1|20.00|7;2|41.10|<nil>", "SELECT id, amount * 2, units + @p1 FROM sale WHERE (@p2 = 0 OR customer = @p2) ORDER BY id", 4, 1)
	expect(t, c, "1;2;3;4", "SELECT id FROM sale WHERE (@p1 = 0 OR customer = @p1)", 0)
	expect(t, c, "1;3", "SELECT [s].id AS [The sale] FROM dbo.sale s WITH (NOLOCK) WHERE (@p2 IS NULL OR units >= @p2) AND amount < @p1 OPTION (RECOMPILE)", 20, 2)
	day := time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC)
	expect(t, c, "1;2", "SELECT id FROM sale WHERE at BETWEEN @p1 AND @p2", day.AddDate(0, 0, -1), day)
	expect(t, c, "1;2", "SELECT id FROM sale WHERE at < DATEADD(day, @p1, @p2)", 1, day)
	expect(t, c, "4", "SELECT COUNT(*) FROM sale WHERE ABS(DATEDIFF(minute, @p1, GETDATE())) <= 1", time.Now().UTC())
	// The server goes on after a failure while it answers.
	if _, err := c.ExecContext(ctx, "SELECT 1 / units FROM sale"); code(err) != "8134" {
		t.Errorf("division by zero: %v", err)
	}
	expect(t, c, "3", "SELECT COUNT(*) FROM customer")
}

// What is not supported is refused by its name, before anything is read.
func TestQueryNotSupported(t *testing.T) {
	c := shop(t)
	for q, want := range map[string]string{
		"SELECT SQRT(units) FROM sale":       "SQRT is not supported",
		"SELECT FORMAT(at, 'ddd') FROM sale": "FORMAT does not support the pattern ddd",
	} {
		if _, err := c.ExecContext(ctx, q); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %v, and not %q", q, err, want)
		}
	}
	expect(t, c, "3|<nil>", "SELECT @p1 + 1 AS n, CAST(NULL AS DATETIME) AS at", 2)
	expect(t, c, "1|Ann|30.55|2026-02;2|Bob|-5.00|2026-02", `
		SELECT TOP (@p3) c.id, c.name Customer, SUM(ISNULL(s.amount, 0)) AS [Sold],
			CONCAT(YEAR(MAX(s.at)), '-', RIGHT('0' + CAST(MONTH(MAX(s.at)) AS VARCHAR(2)), 2))
		FROM dbo.customer c LEFT JOIN dbo.sale s ON s.customer = c.id AND s.at >= @p1 AND s.at < DATEADD(dd, 1, @p2)
		GROUP BY c.id, c.name HAVING COUNT(s.id) > 0 ORDER BY SUM(s.amount) DESC`, "2026-01-01", "2026-02-28", 5)
}

func TestQueryPages(t *testing.T) {
	s, tds := freshTDS(t)
	c := s.on(t, "x")
	for _, q := range []string{"CREATE TABLE item (id INT PRIMARY KEY, name VARCHAR(20), price DECIMAL(9, 2))", "INSERT INTO item VALUES (1, 'cup', 2.50), (2, 'pen', 0.75), (3, 'bag', 9.00), (4, 'hat', 9.00)"} {
		answer(t, c, q)
	}
	expect(t, c, "1|cup|4;2|pen|4", "SELECT id, name, COUNT(*) OVER () AS total FROM item ORDER BY price DESC, id OFFSET @p1 ROWS FETCH NEXT @p2 ROWS ONLY", 2, 2)
	expect(t, c, "4|2|2;1|3|3", "SELECT * FROM (SELECT id, ROW_NUMBER() OVER (ORDER BY price DESC, id) AS n, RANK() OVER (ORDER BY price DESC, id) AS r FROM item) q WHERE n > @p1 AND n <= @p2 ORDER BY n", 1, 3)
	tdsIs(t, ask(t, tds, "SELECT id, name, COUNT(*) OVER () AS total FROM item ORDER BY price DESC, id OFFSET @skip ROWS FETCH NEXT @take ROWS ONLY", sql.Named("skip", 2), sql.Named("take", 2)), "1|cup|4\n2|pen|4")
	tdsIs(t, ask(t, tds, "SELECT TOP (@p1) [t].[id], [t].[n] FROM (SELECT [i].[id], ROW_NUMBER() OVER(ORDER BY (SELECT 1)) AS [n] FROM [item] AS [i]) AS [t] WHERE [t].[n] > @p2 ORDER BY [t].[n]", 2, 1), "2|2\n3|3")
	if _, err := c.ExecContext(ctx, "SELECT id FROM item ORDER BY id OFFSET @p1 ROWS", -1); err == nil || !strings.Contains(err.Error(), "not negative") {
		t.Errorf("a negative OFFSET: %v", err)
	}
}

func TestQuerySubqueries(t *testing.T) {
	c := shop(t)
	day := time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC)
	expect(t, c, "1", "SELECT id FROM customer c WHERE EXISTS (SELECT 1 FROM sale s WHERE s.customer = c.id AND s.at < @p1) AND c.id IN (SELECT customer FROM sale WHERE amount > @p2)", day, 1)
	expect(t, c, "Ann|30.55;Cid|0.01", "WITH sold AS (SELECT customer, SUM(amount) AS total FROM sale GROUP BY customer) SELECT c.name, s.total FROM customer c JOIN sold s ON s.customer = c.id WHERE s.total > @p1", 0)
	// The transaction sees what it changed, and the others do not.
	tx, err := c.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.ExecContext(ctx, "DELETE FROM sale WHERE customer = 1"); err != nil {
		t.Fatal(err)
	}
	const q = "SELECT id FROM customer c WHERE NOT EXISTS (SELECT 1 FROM sale s WHERE s.customer = c.id) AND id < 3"
	expect(t, c, "1", q)
	if err := tx.Rollback(); err != nil {
		t.Fatal(err)
	}
	expect(t, c, "", q)
	// It fails in the middle and the connection goes on.
	if _, err := c.ExecContext(ctx, "SELECT (SELECT id FROM sale s WHERE s.customer = c.id) FROM customer c"); err == nil || !strings.Contains(err.Error(), "more than one row") {
		t.Errorf("two rows as a value: %v", err)
	}
	expect(t, c, "1", "SELECT 1")
}

func TestQueryViews(t *testing.T) {
	c := shop(t)
	if _, err := c.ExecContext(ctx, "CREATE VIEW dbo.sold AS SELECT customer, SUM(amount) AS total FROM sale GROUP BY customer"); err != nil {
		t.Fatal(err)
	}
	expect(t, c, "Ann|30.55", "SELECT c.name, s.total FROM customer c JOIN dbo.sold s ON s.customer = c.id WHERE s.customer = @p1", 1)
	for q, want := range map[string]string{
		"CREATE VIEW x AS SELECT id FROM sale WHERE id = @p1": "the variable @p1 was not declared",
		"UPDATE sold SET total = 1":                           "sold is a view",
	} {
		if _, err := c.ExecContext(ctx, q); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %v, and not %q", q, err, want)
		}
	}
	if _, err := c.ExecContext(ctx, "DROP VIEW sold"); err != nil {
		t.Fatal(err)
	}
	if _, err := c.ExecContext(ctx, "SELECT total FROM sold"); err == nil || !strings.Contains(err.Error(), "no table sold") {
		t.Errorf("a view that is gone: %v", err)
	}
}

// A parameter is compared as what the driver says that it is.
func TestQueryParameterTypes(t *testing.T) {
	c := shop(t)
	answer(t, c, "CREATE TABLE note (id INT, day DATE, code TEXT)")
	answer(t, c, "INSERT INTO note VALUES (1, '2026-03-10', '20260310'), (2, '2026-03-11', '5')")
	const day = "FORMAT(day, 'yyyyMMdd') = @p1"
	date := civil.Date{Year: 2026, Month: 3, Day: 10}
	five := decimal.RequireFromString("5.0")
	for _, x := range []struct {
		where string
		value any
		want  string
	}{
		{day, date, "1"}, {day, mssql.DateTime1(date.In(time.UTC)), "1"}, {day, date.In(time.UTC), "1"}, {day, "2026-03-10", ""},
		{"id = 2 AND code = @p1", five, "2"}, {"id = 2 AND code = @p1", 5, "2"}, {"id = 2 AND code = @p1", "5.0", ""},
		{"CASE WHEN id = 2 THEN @p1 ELSE FORMAT(day, 'yyyyMMdd') END = '20260310'", date, "1;2"},
	} {
		expect(t, c, x.want, "SELECT id FROM note WHERE "+x.where+" ORDER BY id", x.value)
	}
	expect(t, c, "2026-03-10 00:00:00", "SELECT COALESCE(code, @p1) FROM note WHERE id = 1", date)
	expect(t, c, "1;7", "SELECT 1 UNION ALL SELECT @p1", "7")
	expect(t, c, "3000000001", "SELECT 1 + @p1", int64(3000000000))
}

// A statement that is prepared once and runs again with other values.
func TestQueryJoinsAndRows(t *testing.T) {
	s, tds := freshTDS(t)
	c := s.on(t, "x")
	answer(t, c, "CREATE TABLE shop (id INT PRIMARY KEY, name VARCHAR(20), above INT)")
	answer(t, c, "INSERT INTO shop VALUES (1, 'all', NULL), (2, 'north', 1), (3, 'south', 1), (4, 'pier', 2)")
	answer(t, c, "CREATE TABLE sale (id INT PRIMARY KEY, shop INT, amount DECIMAL(9, 2))")
	answer(t, c, "INSERT INTO sale VALUES (1, 2, 5), (2, 2, 7), (3, 4, 1.5), (4, 9, 2)")
	for _, last := range []string{
		"SELECT s.name, l.id, l.amount FROM shop s OUTER APPLY (SELECT TOP 1 id, amount FROM sale WHERE shop = s.id ORDER BY id DESC) l WHERE s.id > @p1 ORDER BY s.id",
		"SELECT s.name, l.id, l.amount FROM shop s LEFT JOIN sale l ON l.shop = s.id AND NOT EXISTS (SELECT 1 FROM sale n WHERE n.shop = s.id AND n.id > l.id) WHERE s.id > @p1 ORDER BY s.id",
	} {
		tdsIs(t, ask(t, tds, last, 1), "north|2|7.00\nsouth|<nil>|<nil>\npier|3|1.50")
		tdsIs(t, ask(t, tds, last, 3), "pier|3|1.50")
	}
	const below = "WITH w (id, path) AS (SELECT id, CAST(name AS VARCHAR(200)) FROM shop WHERE id = @p1 UNION ALL SELECT s.id, CAST(w.path + '/' + s.name AS VARCHAR(200)) FROM shop s JOIN w ON s.above = w.id) SELECT path FROM w ORDER BY path"
	expect(t, c, "all;all/north;all/north/pier;all/south", below, 1)
	expect(t, c, "north;north/pier", below, 2)
	expect(t, c, "<nil>|4;south|<nil>;all|<nil>", "SELECT s.name, l.id FROM shop s FULL JOIN sale l ON l.shop = s.id WHERE s.id IS NULL OR l.id IS NULL ORDER BY l.id DESC, s.id DESC")
	tdsIs(t, ask(t, tds, "SELECT shop, SUM(amount), GROUPING(shop) FROM sale GROUP BY ROLLUP (shop) ORDER BY GROUPING(shop), shop"), "2|12.00|0\n4|1.50|0\n9|2.00|0\n<nil>|15.50|1")
	tdsIs(t, ask(t, tds, "SELECT shop FROM sale EXCEPT SELECT id FROM shop; SELECT COUNT(DISTINCT shop), STRING_AGG(CAST(id AS VARCHAR(10)), ',') WITHIN GROUP (ORDER BY id DESC) FROM sale"), "9\n--\n3|4,3,2,1")
	tdsIs(t, ask(t, tds, "SELECT STUFF((SELECT ', ' + name FROM shop WHERE above = 1 ORDER BY name FOR XML PATH('')), 1, 2, '')"), "north, south")
}

// Dates as the programs of SQL Server work with them, lists of values, and views as scripts write them.
func TestQueryDatesAndValues(t *testing.T) {
	_, db := freshTDS(t)
	tdsDo(t, db, "CREATE TABLE item (id BIGINT PRIMARY KEY, shop BIGINT, made DATETIME)")
	tdsDo(t, db, "INSERT INTO item VALUES (1, 1, '2026-01-31 10:00:00'), (2, 1, '2026-02-01'), (3, 2, NULL)")
	tdsDo(t, db, "CREATE VIEW item_now AS SELECT id, made FROM item WHERE made < CAST(SYSDATETIMEOFFSET() AT TIME ZONE 'UTC' AS DATETIME); ")
	tdsIs(t, ask(t, db, "SELECT COUNT(*) FROM item_now"), "2")
	tdsIs(t, ask(t, db, "SELECT CONVERT(VARCHAR(10), made + 1, 120), CONVERT(CHAR(10), made - @p1, 23), CONVERT(VARCHAR(19), made + id, 120) FROM item ORDER BY id", 2), "2026-02-01|2026-01-29|2026-02-01 10:00:00\n2026-02-02|2026-01-30|2026-02-03 00:00:00\n<nil>|<nil>|<nil>")
	tdsIs(t, ask(t, db, "SELECT COUNT(*) FROM item WHERE made >= CAST(GETDATE() AS DATE) - 1 AND made < GETDATE() + 1"), "0")
	tdsIs(t, ask(t, db, "SELECT DATEDIFF_BIG(SECOND, '2026-01-01T00:00:00', '2026-01-02T00:00:00'), DATEPART(WEEKDAY, '2026-01-04'), DATEPART(dw, '1900-01-06')"), "86400|1|7")
	tdsIs(t, ask(t, db, "SELECT ISNUMERIC('12'), ISNUMERIC(' -1.5 '), ISNUMERIC('1a'), ISNUMERIC(''), ISNUMERIC(NULL)"), "1|1|0|0|0")
	tdsIs(t, ask(t, db, "SELECT v.k, v.x FROM item i CROSS APPLY (VALUES ('a', i.id), ('b', i.shop)) v(k, x) WHERE i.id <> 2 ORDER BY i.id, v.k"), "a|1\nb|1\na|3\nb|2")
	tdsIs(t, ask(t, db, "SELECT v.name, COUNT(i.id) FROM (VALUES (1, 'north'), (@p1, 'south')) AS v (id, name) LEFT JOIN item i ON i.shop = v.id GROUP BY v.name ORDER BY v.name", 5), "north|2\nsouth|0")
	// A decimal keeps its decimals among whole numbers, also when it has none.
	tdsIs(t, ask(t, db, "DECLARE @v DECIMAL(9, 2) = 1.5, @w DECIMAL(9, 2) = 2; SELECT @v * 2, 2 * @v, @w / 4, COALESCE(@v, 1); SELECT COUNT(*) FROM item WHERE id > @v; SELECT id FROM item WHERE id = @w"), "3.00|3.00|0.500000|1.50\n--\n2\n--\n2")
	tdsRefused(t, db, 102, "SELECT * FROM (VALUES (1), (2, 3)) v(a)")
}

// Values of the rows before and after, with their types and with parameters.
func TestOtherRows(t *testing.T) {
	_, db := freshTDS(t)
	tdsDo(t, db, "CREATE TABLE sale (id INT PRIMARY KEY, shop VARCHAR(20), sold DATETIME, total DECIMAL(10,2))")
	tdsDo(t, db, "INSERT INTO sale VALUES (1, 'north', '2026-01-01', 10.50), (2, 'north', '2026-01-03', 12), (3, 'south', '2026-01-04', 7), (4, 'north', '2026-01-08', 3)")
	tdsIs(t, ask(t, db, "SELECT id, total - LAG(total, 1, 0) OVER (PARTITION BY shop ORDER BY sold), DATEDIFF(DAY, LAG(sold) OVER (PARTITION BY shop ORDER BY sold), sold) FROM sale ORDER BY id"), "1|10.50|<nil>\n2|1.50|2\n3|7.00|<nil>\n4|-9.00|5")
	tdsIs(t, ask(t, db, "SELECT id, LEAD(shop, @p1, @p2) OVER (ORDER BY id), LAST_VALUE(sold) OVER (PARTITION BY shop ORDER BY id ROWS BETWEEN UNBOUNDED PRECEDING AND UNBOUNDED FOLLOWING) FROM sale ORDER BY id", 2, "none"), "1|south|2026-01-08 00:00:00\n2|north|2026-01-08 00:00:00\n3|none|2026-01-04 00:00:00\n4|none|2026-01-08 00:00:00")
	rows, err := db.Query("SELECT LAG(id) OVER (ORDER BY id), FIRST_VALUE(shop) OVER (ORDER BY id), LEAD(total) OVER (ORDER BY id), shop FROM sale")
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	types, _ := rows.ColumnTypes()
	for i, want := range []string{"INT", types[3].DatabaseTypeName(), "DECIMAL"} {
		if got := types[i].DatabaseTypeName(); got != want {
			t.Errorf("column %d is %s and not %s", i, got, want)
		}
	}
	tdsIs(t, ask(t, db, "DECLARE @n INT = 5000; SELECT DATEADD(MILLISECOND, @n, sold) FROM sale WHERE id = 1"), "2026-01-01 00:00:05")
	if _, err := tryAsk(db, "SELECT DATEADD(MILLISECOND, -3, sold) FROM sale"); err == nil || !strings.Contains(err.Error(), "whole seconds") {
		t.Error(err)
	}
}
