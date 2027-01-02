package server

import "testing"

func TestFunctions(t *testing.T) {
	s, db := freshTDS(t)
	tdsDo(t, db, "CREATE TABLE sale (id INT PRIMARY KEY, shop INT, qty INT, price DECIMAL(9,2))")
	tdsDo(t, db, "INSERT INTO sale VALUES (1, 1, 5, 2.50), (2, 1, 7, 1.00), (3, 2, 9, 3.00), (4, NULL, 1, 1.00)")
	tdsDo(t, db, `CREATE OR ALTER FUNCTION dbo.total_of(@shop INT, @extra DECIMAL(9,2) = 0) RETURNS DECIMAL(9,1) WITH SCHEMABINDING AS
BEGIN
	DECLARE @sum DECIMAL(12,2)
	SELECT @sum = SUM(qty * price) FROM dbo.sale WHERE shop = @shop
	IF @sum IS NULL RETURN -1
	RETURN @sum + @extra
END`)
	tdsIs(t, ask(t, db, "SELECT dbo.total_of(1, 0.25), dbo.total_of(9, DEFAULT)"), "19.8|-1.0")
	tdsIs(t, ask(t, db, "SELECT id, dbo.total_of(shop, id) FROM sale WHERE dbo.total_of(shop, 0) > 0 ORDER BY dbo.total_of(shop, id) DESC"), "3|30.0\n2|21.5\n1|20.5")
	tdsIs(t, ask(t, db, "SELECT shop, MAX([dbo].[total_of](shop, 0)) FROM sale GROUP BY shop HAVING COUNT(*) > 1; DECLARE @a DECIMAL(9,2) = dbo.total_of(2, 1); SELECT @a; IF dbo.total_of(2, 0) = 27 SELECT 'yes'"), "1|19.5\n--\n28.00\n--\nyes")

	// Loops, and functions that call others or themselves.
	tdsDo(t, db, "CREATE FUNCTION dbo.digits(@s VARCHAR(50)) RETURNS VARCHAR(50) AS BEGIN DECLARE @i INT = 1, @out VARCHAR(50) = ''; WHILE @i <= LEN(@s) BEGIN IF SUBSTRING(@s, @i, 1) IN ('0','1','2') SET @out += SUBSTRING(@s, @i, 1); SET @i += 1 END RETURN @out END")
	tdsDo(t, db, "CREATE FUNCTION dbo.twice(@s VARCHAR(50)) RETURNS VARCHAR(50) AS BEGIN RETURN dbo.digits(@s) + dbo.digits(@s) END")
	tdsDo(t, db, "CREATE FUNCTION dbo.up(@n INT) RETURNS INT AS BEGIN IF @n <= 0 RETURN 0; RETURN @n + dbo.up(@n - 1) END")
	tdsIs(t, ask(t, db, "SELECT dbo.digits('a1-2b0'), dbo.twice('x1'), dbo.up(10), dbo.digits(NULL)"), "120|11|55|")
	tdsRefused(t, db, 217, "SELECT dbo.up(40)")

	// One that gives rows goes where a table does.
	tdsDo(t, db, "CREATE FUNCTION dbo.sales_of(@shop INT, @least INT = 0) RETURNS TABLE AS RETURN (SELECT s.id, s.qty * 2 AS double FROM sale s WHERE s.shop = @shop AND s.qty > @least)")
	tdsIs(t, ask(t, db, "SELECT * FROM dbo.sales_of(1, DEFAULT) ORDER BY id; DECLARE @n INT = 2; SELECT f.double, s.price FROM dbo.sales_of(@n, 1) f JOIN sale s ON s.id = f.id; SELECT COUNT(*) FROM sale WHERE id IN (SELECT id FROM dbo.sales_of(1, 5))"), "1|10\n2|14\n--\n18|3.00\n--\n1")
	tdsDo(t, db, "CREATE VIEW first_shop AS SELECT id, dbo.total_of(1, 0) AS total FROM dbo.sales_of(1, 0)")
	tdsIs(t, ask(t, db, "SELECT SUM(total) FROM first_shop"), "39.0")

	for _, c := range []struct {
		number int32
		text   string
	}{
		{4121, "SELECT dbo.nothing(1)"}, {4121, "SELECT nothing(1)"}, {313, "SELECT dbo.total_of(1)"}, {8144, "SELECT dbo.up(1, 2)"}, {201, "SELECT dbo.up(DEFAULT)"},
		{50000, "SELECT dbo.sales_of(1, 1)"}, {50000, "SELECT * FROM dbo.up(1)"}, {2714, "CREATE FUNCTION up(@a INT) RETURNS INT AS BEGIN RETURN 1 END"}, {2714, "CREATE OR ALTER PROCEDURE up AS SELECT 1"},
		{455, "CREATE FUNCTION z(@a INT) RETURNS INT AS BEGIN SET @a = 1 END"}, {102, "CREATE FUNCTION z(@a INT) RETURNS INT AS BEGIN DELETE FROM sale; RETURN 1 END"}, {102, "CREATE FUNCTION z() RETURNS @t TABLE (a INT) AS BEGIN RETURN END"},
		{102, "CREATE FUNCTION z() RETURNS INT AS BEGIN SELECT 1; RETURN 1 END"}, {102, "CREATE FUNCTION z() RETURNS INT AS BEGIN RETURN @@ROWCOUNT END"}, {3701, "DROP PROCEDURE up"}, {3701, "DROP FUNCTION nothing"},
	} {
		tdsRefused(t, db, c.number, c.text)
	}
	tdsDo(t, db, "ALTER FUNCTION dbo.up(@n INT) RETURNS INT AS BEGIN RETURN @n END")
	tdsIs(t, ask(t, db, "SELECT dbo.up(3); SELECT type, type_desc FROM sys.objects WHERE name IN ('up', 'sales_of') ORDER BY type; SELECT CASE WHEN OBJECT_ID('dbo.up', 'FN') = OBJECT_ID('up') THEN 1 END"), "3\n--\nFN|SQL_SCALAR_FUNCTION\nIF|SQL_INLINE_TABLE_VALUED_FUNCTION\n--\n1")

	tdsDo(t, db, "INSERT INTO sale VALUES (5, 9, dbo.up(6), 1.00)")
	tdsDo(t, db, "INSERT INTO sale SELECT id + 10, 9, dbo.digits('1x'), price FROM dbo.sales_of(2, 0) f JOIN (SELECT id AS sale, price FROM sale) s ON s.sale = f.id")
	tdsIs(t, ask(t, db, "UPDATE sale SET qty = dbo.total_of(2, qty) WHERE shop = dbo.up(9); SELECT id, qty FROM sale WHERE shop = 9 ORDER BY id; DELETE FROM sale WHERE dbo.up(shop) = 9; SELECT COUNT(*) FROM sale"), "5|33\n13|28\n--\n4")
	// The other clients have them too.
	c := s.on(t, "x")
	var n int
	var total string
	if err := c.QueryRowContext(ctx, "SELECT up(@p1), CAST(dbo.total_of(@p2, 0) AS TEXT)", 5, 2).Scan(&n, &total); err != nil || n != 5 || total != "27.0" {
		t.Errorf("%d %s %v", n, total, err)
	}
	if _, err := c.ExecContext(ctx, "DROP FUNCTION dbo.up"); err != nil {
		t.Error(err)
	}
	tdsRefused(t, db, 4121, "SELECT dbo.up(3)")
}

// Functions in FROM whose arguments come from the row before them.
func TestFunctionsApplied(t *testing.T) {
	_, db := freshTDS(t)
	tdsDo(t, db, "CREATE TABLE item (id INT PRIMARY KEY, n INT, tags NVARCHAR(99)); INSERT INTO item VALUES (1, 7, 'a,b'), (2, 8, NULL), (3, 9, 'c')")
	tdsDo(t, db, "CREATE FUNCTION over_of (@a INT, @most INT = 99) RETURNS TABLE AS RETURN (SELECT i.id, n, @a AS from_n FROM item i WHERE n > @a AND n < (SELECT MAX(n) + @most FROM item))")
	for q, want := range map[string]string{
		"SELECT i.id, s.value FROM item i CROSS APPLY STRING_SPLIT(i.tags, ',') s ORDER BY 1, 2":                                            "1|a\n1|b\n3|c",
		"SELECT i.id, s.part FROM item i OUTER APPLY STRING_SPLIT(i.tags, ',') AS s (part) ORDER BY 1, 2":                                   "1|a\n1|b\n2|<nil>\n3|c",
		"SELECT i.id, o.id, o.from_n FROM item i CROSS APPLY dbo.over_of(i.n, DEFAULT) o ORDER BY 1, 2":                                     "1|2|7\n1|3|7\n2|3|8",
		"SELECT i.id, o.id FROM item i OUTER APPLY dbo.over_of(i.n + 1, DEFAULT) o ORDER BY 1, 2":                                           "1|3\n2|<nil>\n3|<nil>",
		"SELECT id FROM dbo.over_of((SELECT MAX(n) - 1 FROM item), 5)":                                                                      "3",
		"SELECT i.id, j.x FROM item i CROSS APPLY OPENJSON('{\"x\":' + CAST(i.id AS VARCHAR(9)) + '}') WITH (x INT '$.x') j ORDER BY 1":     "1|1\n2|2\n3|3",
		"SELECT j.[key], k.a FROM OPENJSON('[{\"a\":1},{\"a\":2}]') j CROSS APPLY OPENJSON(j.value) WITH (a INT) k":                         "0|1\n1|2",
		"SELECT i.id, (SELECT COUNT(*) FROM dbo.over_of(i.n, 99)) FROM item i WHERE EXISTS (SELECT 1 FROM dbo.over_of(i.n, 99)) ORDER BY 1": "1|2\n2|1",
	} {
		tdsIs(t, ask(t, db, q), want)
	}
	tdsRefused(t, db, 207, "SELECT 1 FROM item i JOIN STRING_SPLIT(i.tags, ',') s ON 1 = 1")
}
