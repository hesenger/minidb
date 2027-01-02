package server

import "testing"

type asked struct{ q, want string }

func askAll(t *testing.T, db querier, all []asked) {
	t.Helper()
	for _, c := range all {
		if got, err := tryAsk(db, c.q); err != nil || got != c.want {
			t.Errorf("%s\n  got  %q %v\n  want %q", c.q, got, err, c.want)
		}
	}
}

func TestWeeks(t *testing.T) {
	_, db := freshTDS(t)
	askAll(t, db, []asked{
		{"SELECT DATEPART(WEEK, CAST('2026-01-03' AS DATE)), DATEPART(WK, CAST('2026-01-04' AS DATE)), DATEPART(WW, CAST('2026-12-31' AS DATE)), DATEPART(WEEK, CAST('2027-01-01' AS DATE)), DATEPART(WEEK, CAST('2027-01-03' AS DATE))", "1|2|53|1|2"},
		// A year that begins on a Saturday, and one that begins on a Sunday.
		{"SELECT DATEPART(WEEK, CAST('2022-01-01' AS DATE)), DATEPART(WEEK, CAST('2022-01-02' AS DATE)), DATEPART(WEEK, CAST('2022-12-31 23:59:59' AS DATETIME)), DATEPART(WEEK, CAST('2023-01-01' AS DATE)), DATEPART(WEEK, CAST('2023-01-07' AS DATE)), DATEPART(WEEK, CAST('2023-01-08' AS DATE))", "1|2|53|1|1|2"},
		// The only years with 54 have 366 days and begin on a Saturday.
		{"SELECT DATEPART(WEEK, CAST('2000-12-30' AS DATE)), DATEPART(WEEK, CAST('2000-12-31' AS DATE)), DATENAME(WEEK, CAST('1900-01-01' AS DATE)), DATEPART(WEEK, CAST('0001-01-01' AS DATE)), DATEPART(WEEK, CAST('9999-12-31' AS DATE))", "53|54|1|1|53"},
		{"SELECT DATEPART(DAYOFYEAR, CAST('2026-02-01' AS DATE)), DATEPART(DY, CAST('2024-12-31' AS DATE)), DATEPART(Y, CAST('2026-12-31 10:00:00' AS DATETIME)), DATEPART(DAYOFYEAR, CAST('1960-03-01' AS DATE))", "32|366|365|61"},
		// A Saturday and the Sunday after it, also over the year.
		{"SELECT DATEDIFF(WEEK, '2026-01-03', '2026-01-04'), DATEDIFF(WEEK, '2026-01-04', '2026-01-10'), DATEDIFF(WEEK, '2026-12-27', '2027-01-02'), DATEDIFF(WEEK, '2026-12-26', '2027-01-03'), DATEDIFF(DAYOFYEAR, '2026-12-31', '2027-01-02')", "1|0|0|2|2"},
		{"SELECT CONVERT(VARCHAR(10), DATEADD(WEEK, 1, CAST('2026-12-28' AS DATE)), 120), CONVERT(VARCHAR(10), DATEADD(WEEK, -2, CAST('2026-01-04' AS DATE)), 120), CONVERT(VARCHAR(10), DATEADD(DAYOFYEAR, 1, CAST('2026-12-31' AS DATE)), 120)", "2027-01-04|2025-12-21|2027-01-01"},
		{"SELECT FORMAT(CAST('2026-05-06 07:08:09.123' AS DATETIME2(3)), 'HH:mm:ss.fff'), FORMAT(CAST('2026-05-06 07:08:09' AS DATETIME), 'dd/MM/yyyy HH:mm:ss.f')", "07:08:09.000|06/05/2026 07:08:09.0"},
	})
	for _, q := range []string{"SELECT FORMAT(GETDATE(), 'f')", "SELECT FORMAT(GETDATE(), 'ss.FFF')", "SELECT FORMAT(GETDATE(), 'ss.ffffffff')"} {
		tdsRefused(t, db, 50000, q)
	}
	tdsRefused(t, db, 102, "SELECT DATEPART(ISO_WEEK, GETDATE())")
}

func TestXMLPathsOfText(t *testing.T) {
	_, db := freshTDS(t)
	tdsDo(t, db, "CREATE TABLE item (id BIGINT PRIMARY KEY, name NVARCHAR(50), photo VARBINARY(MAX)); INSERT INTO item VALUES (1, N'Cup', 0x414243), (2, N'Pl<te', 0x00FF), (3, N'Fork', NULL)")
	for _, path := range []string{".", ".[1]", "(.)[1]", "(./text())[1]", "./text()[1]", "text()[1]", "(text())[1]"} {
		tdsIs(t, ask(t, db, "SELECT STUFF((SELECT ',' + name FROM item ORDER BY id FOR XML PATH(N''), TYPE).value(N'"+path+"', N'nvarchar(max)'), 1, 1, N'')"), "Cup,Pl<te,Fork")
	}
	askAll(t, db, []asked{
		{"SELECT (SELECT '' + name FROM item WHERE id = 9 FOR XML PATH(''), TYPE).value('(./text())[1]', 'varchar(9)'), (SELECT '' FROM item FOR XML PATH(''), TYPE).value('text()[1]', 'varchar(9)'), (SELECT '' FROM item FOR XML PATH(''), TYPE).value('.[1]', 'varchar(9)')", "<nil>|<nil>|"},
		// The tag of a column with a name is an element, whose text is not the one of the root.
		{"SELECT (SELECT name AS n FROM item ORDER BY id FOR XML PATH(''), TYPE).value('.[1]', 'varchar(20)')", "CupPl<teFork"},

		{"DECLARE @b VARBINARY(MAX) = 0x414243; SELECT CAST(N'' AS XML).value('xs:base64Binary(xs:hexBinary(sql:variable(\"@b\")))', 'VARCHAR(MAX)')", "QUJD"},
		{"DECLARE @b VARBINARY(MAX) = 0x00FF; SELECT CAST('' AS XML).value('xs:hexBinary(sql:variable(\"@B\"))', 'VARCHAR(MAX)'), CAST('' AS XML).value('xs:base64Binary(sql:variable(\"@b\"))', 'VARCHAR(MAX)')", "00FF|AP8="},
		{"DECLARE @s VARCHAR(MAX) = 'QUJD'; SELECT CONVERT(VARCHAR(20), CAST('' AS XML).value('xs:base64Binary(sql:variable(\"@s\"))', 'VARBINARY(MAX)'), 1)", "0x414243"},
		{"DECLARE @s VARCHAR(MAX) = '00ff', @x XML = ''; SELECT CONVERT(VARCHAR(20), @x.value('xs:hexBinary( sql:variable(\"@s\") )', 'VARBINARY(MAX)'), 1)", "0x00FF"},
		{"DECLARE @b VARBINARY(9), @s VARCHAR(9) = 'QU', @e VARBINARY(9) = 0x; SELECT CAST('' AS XML).value('xs:base64Binary(sql:variable(\"@b\"))', 'VARCHAR(9)'), CAST('' AS XML).value('xs:base64Binary(sql:variable(\"@s\"))', 'VARBINARY(9)'), CAST('' AS XML).value('xs:base64Binary(sql:variable(\"@e\"))', 'VARCHAR(9)')", "<nil>|<nil>|"},
		{"SELECT i.id, CAST('' AS XML).value('xs:base64Binary(sql:column(\"i.photo\"))', 'VARCHAR(MAX)') FROM item i ORDER BY id", "1|QUJD\n2|AP8=\n3|<nil>"},
	})
	tdsRefused(t, db, 137, "SELECT CAST('' AS XML).value('xs:base64Binary(sql:variable(\"@nope\"))', 'VARCHAR(MAX)')")
	for _, q := range []string{
		"SELECT (SELECT name AS n FROM item FOR XML PATH(''), TYPE).value('text()[1]', 'varchar(20)')",
		"SELECT (SELECT name FROM item FOR XML PATH(''), TYPE).value('(a/b)[1]', 'varchar(20)')",
		"SELECT CAST('<a>1</a>' AS XML).value('(/a)[1]', 'INT')",
		"DECLARE @b INT = 1; SELECT CAST('' AS XML).value('sql:variable(\"@b\")', 'INT')",
		"DECLARE @b VARBINARY(9) = 0x01; SELECT CAST('' AS XML).value('xs:base64Binary(sql:variable(\"@b\"))', 'INT')",
	} {
		if got, err := tryAsk(db, q); err == nil {
			t.Errorf("%s: %q", q, got)
		}
	}
}

// A number that goes to a column of text has the digits that it was written with.
func TestNumberInText(t *testing.T) {
	_, db := freshTDS(t)
	tdsDo(t, db, "CREATE TABLE item (id INT PRIMARY KEY, code VARCHAR(8), name NVARCHAR(MAX) DEFAULT 7)")
	tdsDo(t, db, "INSERT INTO item VALUES (1, 203, -5), (2, 007, 1.50), (3, .5, 10.), (4, -0.10, 9999999999)")
	tdsDo(t, db, "INSERT INTO item (id, code) SELECT 5 AS a, 203 AS book")
	tdsDo(t, db, "DECLARE @n INT = 12, @d DECIMAL(9,2) = 3; INSERT INTO item VALUES (6, @n, @d)")
	tdsDo(t, db, "INSERT INTO item VALUES (@p1, @p2, @p3)", 7, 44, "x")
	tdsDo(t, db, "INSERT INTO item (id, code) VALUES (8, '1'), (9, '1'); UPDATE item SET code = 8.00 WHERE id = 8; MERGE item t USING (SELECT 9 AS id) s ON s.id = t.id WHEN MATCHED THEN UPDATE SET code = 31;")
	tdsIs(t, ask(t, db, "SELECT * FROM item ORDER BY id"), "1|203|-5\n2|7|1.50\n3|0.5|10\n4|-0.10|9999999999\n5|203|7\n6|12|3.00\n7|44|x\n8|8.00|7\n9|31|7")
	tdsRefused(t, db, 50000, "INSERT INTO item (id, code) VALUES (10, 123456789)")
	tdsRefused(t, db, 50000, "UPDATE item SET code = 123456.789 WHERE id = 1")
}

func TestSignAndSpaces(t *testing.T) {
	_, db := freshTDS(t)
	tdsDo(t, db, "CREATE TABLE item (id BIGINT PRIMARY KEY, name NVARCHAR(50), price DECIMAL(9,2))")
	tdsDo(t, db, "INSERT INTO item (id, name, price) VALUES (1, N'Cup', -2.5), (2, N'Plate', 0), (3, N'Fork', 3)")
	askAll(t, db, []asked{
		{"DECLARE @i INT = 1; WHILE (@i < = 3) SET @i = @i + 1; SELECT @i", "4"},
		{"SELECT COUNT(*) FROM item WHERE id > = 2 AND id < > 3 AND id ! = 1 AND id <\n= 2", "1"},
		{"SELECT SIGN(CAST(-2.50 AS DECIMAL(9,2))), SIGN(0), SIGN(7), SIGN(CAST(0.25 AS DECIMAL(2,2))), SIGN(NULL + 1)", "-1.00|0|1|1.00|<nil>"},
		{"SELECT SIGN(price) FROM item ORDER BY id", "-1.00\n0.00\n1.00"},
	})
	tdsRefused(t, db, 50000, "SELECT SIGN(CAST(0.1 AS DECIMAL(18,18)))")
}

func TestPropertiesInCatalog(t *testing.T) {
	_, db := freshTDS(t)
	tdsDo(t, db, "CREATE TABLE item (id BIGINT PRIMARY KEY, name NVARCHAR(50), price DECIMAL(9,2), ok BIT CONSTRAINT df_ok DEFAULT 1, n INT IDENTITY(1,1), twice AS price * 2)")
	tdsDo(t, db, "INSERT INTO item (id, name, price) VALUES (1, N'Cup', -2.5), (2, N'Plate', 0), (3, N'Fork', 3)")
	tdsDo(t, db, "CREATE INDEX by_name ON item (name, id); CREATE UNIQUE INDEX by_price ON item (price) WHERE price > 1")
	tdsDo(t, db, "CREATE PROCEDURE one AS SELECT 1")
	tdsDo(t, db, "CREATE PROCEDURE two AS SELECT 2")
	tdsDo(t, db, "CREATE SCHEMA shop")
	tdsDo(t, db, "CREATE TYPE shop.ids AS TABLE (id INT)")
	askAll(t, db, []asked{
		{"SELECT COLUMNPROPERTY(OBJECT_ID(N'dbo.item'), N'id', 'AllowsNull'), COLUMNPROPERTY(OBJECT_ID(N'dbo.item'), N'NAME', 'allowsnull'), COLUMNPROPERTY(OBJECT_ID('item'), 'n', 'IsIdentity'), COLUMNPROPERTY(OBJECT_ID('item'), 'twice', 'IsComputed'), COLUMNPROPERTY(OBJECT_ID('item'), 'price', 'ColumnId'), COLUMNPROPERTY(OBJECT_ID('item'), 'nothing', 'AllowsNull')", "0|1|1|1|3|<nil>"},
		{"SELECT name FROM sys.columns WHERE COLUMNPROPERTY(object_id, name, 'IsIdentity') = 1", "n"},
		{"SELECT name, INDEXPROPERTY(object_id, name, 'IsUnique'), INDEXPROPERTY(object_id, name, 'IsStatistics'), INDEXPROPERTY(object_id, name, 'IndexID') - index_id FROM sys.indexes WHERE object_id = OBJECT_ID('item') AND INDEXPROPERTY(object_id, name, 'IsClustered') = 0 ORDER BY name", "by_name|0|0|0\nby_price|1|0|0\npk_item|1|0|0"},
		{"SELECT FILEGROUP_NAME(1), FILEGROUP_NAME(2)", "PRIMARY|<nil>"},
		{"SELECT TYPE_NAME(user_type_id) FROM sys.columns WHERE object_id = OBJECT_ID('item') ORDER BY column_id", "bigint\nnvarchar\ndecimal\nbit\nint\ndecimal"},
		{"SELECT TYPE_NAME(TYPE_ID('shop.ids')), TYPE_NAME(TYPE_ID('int')), TYPE_NAME(-3)", "ids|int|<nil>"},
		// The name of a column outside is not taken for one of the catalog.
		{"SELECT name, OBJECT_DEFINITION(object_id) FROM sys.procedures ORDER BY name", "one|CREATE PROCEDURE one AS SELECT 1\ntwo|CREATE PROCEDURE two AS SELECT 2"},

		{"SELECT d.name, d.definition, OBJECT_NAME(d.parent_object_id), d.object_id - OBJECT_ID('df_ok', 'D') FROM sys.default_constraints d JOIN sys.columns c ON c.object_id = d.parent_object_id AND c.column_id = d.parent_column_id WHERE c.name = 'ok'", "df_ok|( 1 )|item|0"},
		{"SELECT COUNT(*) FROM sys.stats s WHERE s.user_created = 1 AND EXISTS (SELECT 1 FROM sys.stats_columns c WHERE c.object_id = s.object_id AND c.stats_id = s.stats_id)", "0"},
		{"SELECT s.name, c.stats_column_id, k.name FROM sys.stats s JOIN sys.stats_columns c ON c.object_id = s.object_id AND c.stats_id = s.stats_id JOIN sys.columns k ON k.object_id = c.object_id AND k.column_id = c.column_id WHERE s.name = 'by_name' ORDER BY 2", "by_name|1|name\nby_name|2|id"},
	})
	for _, q := range []string{"SELECT COLUMNPROPERTY(OBJECT_ID('item'), 'id', 'Precision')", "SELECT INDEXPROPERTY(OBJECT_ID('item'), 'by_name', 'IndexDepth')"} {
		if got, err := tryAsk(db, q); err == nil {
			t.Errorf("%s: %q", q, got)
		}
	}
	tdsDo(t, db, "DECLARE @s NVARCHAR(MAX) = (SELECT 'ALTER TABLE item DROP CONSTRAINT ' + QUOTENAME(name) FROM sys.default_constraints WHERE parent_object_id = OBJECT_ID('item')); EXEC (@s); ALTER TABLE item DROP COLUMN ok")
	tdsIs(t, ask(t, db, "SELECT COUNT(*) FROM sys.default_constraints"), "0")
}

// The same call is one value, so it can be the one of the group.
func TestGroupByFunction(t *testing.T) {
	_, db := freshTDS(t)
	tdsDo(t, db, "CREATE TABLE item (id BIGINT PRIMARY KEY, name NVARCHAR(50), price DECIMAL(9,2))")
	tdsDo(t, db, "INSERT INTO item (id, name, price) VALUES (1, N'Cup', -2.5), (2, N'Plate', 0), (3, N'Fork', 3)")
	tdsDo(t, db, "CREATE FUNCTION dbo.size_of (@n NVARCHAR(50)) RETURNS INT AS BEGIN RETURN LEN(@n) END")
	askAll(t, db, []asked{
		{"SELECT dbo.size_of(name), COUNT(*) FROM item GROUP BY dbo.size_of(name) ORDER BY 1", "3|1\n4|1\n5|1"},
		{"SELECT dbo.size_of(name) + 1, SUM(dbo.size_of(name)) FROM item GROUP BY dbo.size_of(name) HAVING dbo.size_of(name) > 3 ORDER BY dbo.size_of(name) DESC", "6|5\n5|4"},
		{"SELECT (SELECT MAX(dbo.size_of(name)) FROM item WHERE id < 3), (SELECT MIN(dbo.size_of(name)) FROM item WHERE id > 1), (SELECT COUNT(*) FROM item WHERE dbo.size_of(name) = 4)", "5|4|1"},
		{"SELECT dbo.size_of(name), dbo.size_of(N'ab'), (SELECT MAX(dbo.size_of(x.name)) FROM item x WHERE x.id <= i.id), dbo.size_of(name) FROM item i ORDER BY id", "3|2|3|3\n5|2|5|5\n4|2|5|4"},
	})
	tdsRefused(t, db, 50000, "SELECT dbo.size_of(name + N'x') FROM item GROUP BY dbo.size_of(name)")
}
