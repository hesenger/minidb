package server

import (
	"fmt"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// What a program asks before its first statement.
func TestStartOfPrograms(t *testing.T) {
	_, db := freshTDS(t)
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
	tdsDo(t, db, "CREATE TABLE item (id INT PRIMARY KEY, name VARCHAR(20))")
	tdsRefused(t, db, 2714, "CREATE TABLE item (id INT)")
	tdsRefused(t, db, 515, "INSERT INTO item VALUES (NULL, 'a')")
	tdsDo(t, db, "CREATE INDEX by_name ON item (name)")
	tdsRefused(t, db, 1913, "CREATE INDEX by_name ON item (name)")
	tdsRefused(t, db, 515, "INSERT INTO item (name) VALUES ('a')")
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

// A statement that joins keeps the keys that the other tables say, also the ones that are not there.
func TestHoldlockInAJoin(t *testing.T) {
	_, db := freshTDS(t)
	tdsDo(t, db, "CREATE TABLE item (name NVARCHAR(10), shop INT, n INT, PRIMARY KEY (name, shop))")
	tdsDo(t, db, "INSERT INTO item VALUES ('cup', 1, 0), ('cup', 2, 0), ('jar', 1, 0)")
	tdsDo(t, db, "CREATE TABLE sale (name NVARCHAR(50), shop INT, n INT)")
	tdsDo(t, db, "INSERT INTO sale VALUES ('cup', 1, 5), ('pan', 1, 6), ('a name that no item can have', 1, 7), (NULL, 1, 8)")
	tdsDo(t, db, "CREATE TYPE list AS TABLE (name NVARCHAR(10), shop INT, n INT)")
	tdsDo(t, db, "CREATE PROCEDURE change @list list READONLY AS UPDATE t SET t.name = e.name, t.n = e.n FROM @list e JOIN item t WITH (ROWLOCK, HOLDLOCK, FORCESEEK) ON t.name = e.name AND t.shop = e.shop")
	tdsDo(t, db, "DECLARE @l list; INSERT INTO @l VALUES ('cup', 2, 3), ('pan', 2, 3); EXEC change @l")
	tdsIs(t, ask(t, db, "SELECT name, shop, n FROM item ORDER BY name, shop"), "cup|1|0\ncup|2|3\njar|1|0")

	for _, q := range []string{
		"UPDATE t SET t.name = e.name, t.n = e.n FROM sale e JOIN item t WITH (ROWLOCK, HOLDLOCK, FORCESEEK) ON t.name = e.name AND t.shop = e.shop",
		"UPDATE t SET n = e.n FROM item t WITH (HOLDLOCK) INNER JOIN sale e ON e.name = t.name WHERE t.shop = 1 AND e.n < 10 AND t.n >= 0",
		"UPDATE item WITH (HOLDLOCK) SET n = e.n FROM sale e WHERE item.name = e.name AND item.shop = e.shop",
		"DELETE t FROM item t WITH (UPDLOCK, HOLDLOCK) JOIN (SELECT name, MAX(shop) AS shop FROM sale GROUP BY name) e ON t.name = e.name AND t.shop = e.shop",
	} {
		tx, err := db.Begin()
		if err != nil {
			t.Fatal(err)
		}
		if n := tdsDo(t, tx, q); n != 1 {
			t.Errorf("%s changed %d rows", q, n)
		}
		// Nobody else adds what it looked for and did not find, and the other keys are free.
		tdsRefused(t, db, 1222, "SET LOCK_TIMEOUT 100; INSERT INTO item VALUES ('pan', 1, 0)")
		tdsDo(t, db, "SET LOCK_TIMEOUT 1000; INSERT INTO item VALUES ('pot', 1, 0); DELETE FROM item WHERE name = 'pot'")
		if err := tx.Rollback(); err != nil {
			t.Fatal(err)
		}
		tdsDo(t, db, "SET LOCK_TIMEOUT 1000; INSERT INTO item VALUES ('pan', 1, 0); DELETE FROM item WHERE name = 'pan'")
	}
	for _, q := range []string{
		"UPDATE t SET n = e.n FROM sale e JOIN item t WITH (HOLDLOCK) ON t.name = e.name",
		"UPDATE t SET n = e.n FROM sale e JOIN item t WITH (HOLDLOCK) ON t.name = e.name AND t.shop > e.shop",
		"UPDATE t SET n = e.n FROM sale e JOIN item t WITH (HOLDLOCK) ON t.name = e.name OR t.shop = e.shop",
		"UPDATE t SET n = e.n FROM item t WITH (HOLDLOCK) LEFT JOIN sale e ON t.name = e.name AND t.shop = e.shop",
		"UPDATE t SET n = e.n FROM item t WITH (HOLDLOCK) CROSS APPLY (SELECT TOP (1) s.* FROM sale s WHERE s.n > t.n) e WHERE t.name = e.name AND t.shop = e.shop",
		"UPDATE t SET n = e.n FROM sale e JOIN item t WITH (HOLDLOCK) ON t.name = e.n AND t.shop = e.shop",
	} {
		tdsRefused(t, db, 50000, q)
	}
	tdsIs(t, ask(t, db, "SELECT name, shop, n FROM item ORDER BY name, shop"), "cup|1|0\ncup|2|3\njar|1|0")
}

// A value read with UPDLOCK stays as it was read until the commit, so none of the additions is lost,
// and a key read with HOLDLOCK is not added by two.
func TestReadToWrite(t *testing.T) {
	_, db := freshTDS(t)
	tdsDo(t, db, "CREATE TABLE counter (name VARCHAR(20) PRIMARY KEY, n INT)")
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
				tx, err := db.Begin()
				if err != nil {
					t.Error(err)
					return
				}
				n := 0
				if tx.QueryRowContext(ctx, "SELECT n FROM counter WITH (UPDLOCK) WHERE name = 'a'").Scan(&n) == nil {
					if _, err := tx.ExecContext(ctx, "UPDATE counter SET n = @p1 WHERE name = 'a'", n+1); err != nil {
						t.Error(err)
					}
					added.Add(1)
				} else if _, err := db.Exec("UPDATE counter WITH (HOLDLOCK) SET n = 0 WHERE name = 'none'"); err != nil {
					t.Error(err)
				}
				tx.Commit()
			}
		}()
	}
	wait.Wait()
	n := 0
	if err := db.QueryRow("SELECT n FROM counter").Scan(&n); err != nil || int64(n) != added.Load() || n < 4*each {
		t.Errorf("%d and not %d, %v", n, added.Load(), err)
	}
}

func TestSchemas(t *testing.T) {
	s, db := freshTDS(t)
	tdsRefused(t, db, 2760, "CREATE TABLE a.item (id INT)")
	tdsDo(t, db, "CREATE SCHEMA a")
	tdsDo(t, db, "CREATE SCHEMA [log.shop]")
	tdsRefused(t, db, 2714, "CREATE SCHEMA A")
	c := s.on(t, "x")
	for _, q := range []string{"CREATE SCHEMA IF NOT EXISTS a", "CREATE SCHEMA b AUTHORIZATION me", "DROP SCHEMA b", "DROP SCHEMA IF EXISTS b", "CREATE TABLE dbo.item (id INT PRIMARY KEY, name VARCHAR(20), price DECIMAL(9,2))"} {
		if _, err := c.ExecContext(ctx, q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	tdsDo(t, db, "CREATE TABLE a.item (id INT PRIMARY KEY, shop INT) WITH (DATA_COMPRESSION = PAGE) ON [PRIMARY]")
	// Its own table is not there, and the one of the default schema is not in its place.
	tdsIs(t, ask(t, db, "SELECT OBJECT_ID(N'[log.shop].[item]', N'U'), COL_LENGTH('[log.shop].item', 'id'), SCHEMA_ID('none')"), "<nil>|<nil>|<nil>")
	tdsDo(t, db, "CREATE TABLE [log.shop].[item] (revision INT, id INT, PRIMARY KEY (revision, id)) CREATE INDEX [ix_id] ON [log.shop].[item] (id) WITH (DATA_COMPRESSION = PAGE)")
	tdsDo(t, db, "INSERT INTO dbo.item VALUES (1, 'one', 1.5); INSERT INTO a.item VALUES (1, 7); INSERT INTO [Log.Shop].Item VALUES (9, 1)")
	tdsIs(t, ask(t, db, "SELECT * FROM item; SELECT * FROM a.item; SELECT * FROM [log.shop].item"), "1|one|1.50\n--\n1|7\n--\n9|1")
	tdsDo(t, db, "UPDATE a.item SET shop = 8 WHERE id = 1; DELETE FROM [log.shop].item WHERE id = 2")
	tdsIs(t, ask(t, db, "SELECT a.item.shop, dbo.item.name, l.revision FROM a.item JOIN item ON dbo.item.id = a.item.id JOIN [log.shop].item l ON l.id = a.item.id"), "8|one|9")
	if _, err := tryAsk(db, "SELECT 1 FROM a.item JOIN a.item ON 1 = 1"); err == nil {
		t.Error("the same table twice without an alias")
	}
	tdsRefused(t, db, 208, "SELECT * FROM b.item")
	tdsRefused(t, db, 208, "SELECT * FROM sys.nothing")
	tdsRefused(t, db, 3729, "DROP SCHEMA a")
	tdsRefused(t, db, 50000, "INSERT INTO sys.schemas VALUES ('a', 1)")

	// A view over two of them.
	tdsDo(t, db, "CREATE VIEW a.both AS SELECT i.id, i.shop, d.name FROM a.item i JOIN item d ON d.id = i.id")
	tdsIs(t, ask(t, db, "SELECT shop, name FROM a.both"), "8|one")

	tdsIs(t, ask(t, db, "SELECT COL_LENGTH('item', 'Name'), COL_LENGTH(N'dbo.item', 'price'), COL_LENGTH('item', 'nothing'), SCHEMA_NAME(SCHEMA_ID('LOG.SHOP')), SCHEMA_ID(), SCHEMA_ID('dbo'), DB_NAME()"), "20|5|<nil>|log.shop|1|1|x")
	tdsIs(t, ask(t, db, "SELECT SCHEMA_NAME(schema_id), name, type, OBJECT_NAME(object_id) FROM sys.objects WHERE parent_object_id = 0 ORDER BY type, 1"), "a|item|U|item\ndbo|item|U|item\nlog.shop|item|U|item\na|both|V|both")
	tdsIs(t, ask(t, db, "SELECT CASE WHEN OBJECT_ID('a.item') = OBJECT_ID(@p1, 'U') AND OBJECT_ID('item') <> OBJECT_ID('a.item') AND OBJECT_ID('a.both', 'V') > 0 AND OBJECT_ID('a.both', 'U') IS NULL THEN 1 END", "[A].[ITEM]"), "1")
	tdsIs(t, ask(t, db, "SELECT c.name, t.name, c.max_length, c.is_nullable FROM sys.columns c JOIN sys.types t ON t.user_type_id = c.user_type_id WHERE c.object_id = OBJECT_ID('item') ORDER BY c.column_id"), "id|int|4|false\nname|varchar|20|true\nprice|decimal|5|true")
	tdsIs(t, ask(t, db, "SELECT s.name, t.name, i.name, c.name FROM sys.indexes i JOIN sys.tables t ON t.object_id = i.object_id JOIN sys.schemas s ON s.schema_id = t.schema_id JOIN sys.index_columns k ON k.object_id = i.object_id AND k.index_id = i.index_id JOIN sys.columns c ON c.object_id = i.object_id AND c.column_id = k.column_id WHERE i.is_primary_key = 0"), "log.shop|item|ix_id|id")
	q := "SELECT table_schema, table_name, column_name, data_type, character_maximum_length, numeric_scale FROM information_schema.columns WHERE table_name = 'both' OR table_schema = 'dbo' ORDER BY 1, 2, ordinal_position"
	tdsIs(t, ask(t, db, q), "a|both|id|int|<nil>|0\na|both|shop|int|<nil>|0\na|both|name|varchar|20|<nil>\ndbo|item|id|int|<nil>|0\ndbo|item|name|varchar|20|<nil>\ndbo|item|price|decimal|<nil>|2")
	tdsIs(t, ask(t, db, "SELECT table_type FROM INFORMATION_SCHEMA.TABLES WHERE TABLE_SCHEMA = 'a' ORDER BY 1"), "BASE TABLE\nVIEW")

	tdsIs(t, ask(t, db, "SELECT shop FROM a.item WHERE id = @p1", 1), "8")
	tdsRefused(t, db, 2760, "CREATE TABLE c.item (id INT)")
}

// What CHECKSUM gives is in the tables of programs: these numbers can never change.
func TestChecksum(t *testing.T) {
	_, db := freshTDS(t)
	tdsDo(t, db, "CREATE TABLE item (id BIGINT PRIMARY KEY, name NVARCHAR(50), price DECIMAL(9,2), made DATETIME, day DATE, code VARBINARY(9), sum AS CHECKSUM(name, price))")
	tdsDo(t, db, "INSERT INTO item VALUES (1, N'Cup', 10.50, '2026-01-05 10:00:00', '2026-01-05', 0x01FF), (-2, NULL, NULL, NULL, NULL, NULL)")
	for q, want := range map[string]string{
		"SELECT CHECKSUM(id, name, price, made, day, code), BINARY_CHECKSUM(NULL), CHECKSUM(-5), CHECKSUM(N'São', 1.50) FROM item ORDER BY id DESC":                                                              "-203895231|842108706|-1774954304|963528450\n-153409386|842108706|-1774954304|963528450",
		"SELECT COUNT(*) FROM item WHERE CHECKSUM(id, name, NULL) = CHECKSUM(id, name, NULL)":                                                                                                                    "2",
		"SELECT COUNT(*) FROM item WHERE CHECKSUM(*) = CHECKSUM(id, name, price, made, day, code, sum) AND sum = CHECKSUM(name, price)":                                                                          "2",
		"SELECT IIF(CHECKSUM('a', NULL) = CHECKSUM(NULL, 'a'), 1, 0), IIF(CHECKSUM('a', 'bc') = CHECKSUM('ab', 'c'), 1, 0), IIF(CHECKSUM('a') = CHECKSUM('A'), 1, 0), IIF(CHECKSUM(1.50) = CHECKSUM(1.5), 1, 0)": "0|0|0|1",
		"DECLARE @n INT = CHECKSUM('a', 1); SELECT IIF(@n = CHECKSUM('a', 1), 1, 0)":                                                                                                                             "1",
	} {
		tdsIs(t, ask(t, db, q), want)
	}
}

// The names of what is in the catalog are not texts of whoever asks: capitals do not count in them.
func TestNamesInTheCatalog(t *testing.T) {
	_, db := freshTDS(t)
	tdsDo(t, db, "CREATE TABLE Item (Id BIGINT PRIMARY KEY, Name NVARCHAR(50))")
	tdsDo(t, db, "INSERT INTO item VALUES (1, 'ITEM'), (2, 'item'); CREATE SEQUENCE dbo.ItemSeq08 START WITH 40")
	for q, want := range map[string]string{
		"SELECT COUNT(*) FROM sys.sequences WHERE name = 'ITEMSEQ08'":                                                              "1",
		"DECLARE @e VARCHAR(50) = 'ITEM'; SELECT COUNT(*) FROM sys.tables WHERE schema_id = SCHEMA_ID(N'dbo') AND name = @e":       "1",
		"SELECT COUNT(*) FROM sys.tables WHERE 'ITEM' = name AND name IN ('a', 'iTem') AND name IN (SELECT 'ITEM') AND type = 'u'": "1",
		"SELECT COUNT(*) FROM sys.tables WHERE name <> 'ITEM' OR name = NULL":                                                      "0",
		"SELECT COUNT(*) FROM sys.tables WHERE name = 'ITEM' COLLATE Latin1_General_BIN2":                                          "1",
		"SELECT COLUMN_NAME FROM INFORMATION_SCHEMA.COLUMNS WHERE TABLE_NAME = 'ITEM' AND COLUMN_NAME = 'NAME'":                    "Name",
		"SELECT i.Id FROM item i JOIN sys.tables t ON t.name = i.Name ORDER BY i.Id":                                               "1\n2",
		"SELECT COUNT(*) FROM (SELECT name AS n FROM sys.tables) x WHERE n = 'ITEM' AND QUOTENAME(n) = '[ITEM]'":                   "1",
		"SELECT Id FROM item WHERE Name = 'ITEM'":                                                                                  "1",
		"SELECT OBJECT_ID('ITEM', 'u') - OBJECT_ID('item', 'U')":                                                                   "0",
		"SELECT name INTO #t FROM sys.tables; SELECT COUNT(*) FROM #t WHERE name = 'ITEM'":                                         "0",
	} {
		tdsIs(t, ask(t, db, q), want)
	}
	tdsIs(t, ask(t, db, "SELECT COUNT(*) FROM information_schema.tables WHERE table_name = 'ITEM'"), "1")
}

// A column whose default is the next number of a sequence.
func TestDefaultOfSequence(t *testing.T) {
	dir := t.TempDir()
	s := start(t, dir)
	c := s.on(t, "main")
	if _, err := c.ExecContext(ctx, "CREATE DATABASE x"); err != nil {
		t.Fatal(err)
	}
	db := s.tdsDB(t, "")
	tdsDo(t, db, "CREATE SEQUENCE dbo.code_seq START WITH 7")
	tdsRefused(t, db, 208, "CREATE TABLE doc (id INT, code BIGINT DEFAULT (NEXT VALUE FOR nothing))")
	tdsDo(t, db, "CREATE TABLE doc (id BIGINT IDENTITY PRIMARY KEY, name VARCHAR(20), code BIGINT NOT NULL CONSTRAINT df_code DEFAULT (NEXT VALUE FOR [dbo].[code_seq]))")
	tdsIs(t, ask(t, db, "INSERT INTO doc DEFAULT VALUES; INSERT INTO doc (name) OUTPUT inserted.code VALUES ('a'), (CONCAT('b', 1)); SELECT id, name, code FROM doc ORDER BY id"), "8\n9\n--\n1|<nil>|7\n2|a|8\n3|b1|9")
	tdsIs(t, ask(t, db, "INSERT INTO doc (name) SELECT name FROM doc WHERE name IS NOT NULL ORDER BY name DESC; INSERT INTO doc (code, name) VALUES (1, 'own'); SELECT name, code FROM doc WHERE id > 3 ORDER BY id"), "b1|10\na|11\nown|1")
	tdsIs(t, ask(t, db, "INSERT INTO doc (name) VALUES (@p1); BEGIN TRAN; INSERT INTO doc (name) VALUES ('gone'); ROLLBACK; INSERT INTO doc (name) VALUES ('last'); SELECT name, code FROM doc WHERE code > 11 ORDER BY code", "given"), "given|12\nlast|14")
	tdsRefused(t, db, 3729, "DROP SEQUENCE code_seq")
	tdsRefused(t, db, 207, "INSERT INTO doc (nothing) VALUES (1)")
	tdsRefused(t, db, 50000, "MERGE doc d USING (SELECT 'm' AS name) s ON d.name = s.name WHEN NOT MATCHED THEN INSERT (name) VALUES (s.name);")
	tdsDo(t, db, "ALTER TABLE doc ADD other BIGINT NULL DEFAULT (NEXT VALUE FOR code_seq)")
	tdsRefused(t, db, 50000, "ALTER TABLE doc ADD third BIGINT NOT NULL DEFAULT (NEXT VALUE FOR code_seq)")
	// Two columns of one row take the same number, also after a restart.
	s.kill()
	s = start(t, dir)
	db = s.tdsDB(t, "")
	tdsIs(t, ask(t, db, "INSERT INTO doc (name) VALUES ('same'); SELECT code, other FROM doc WHERE name = 'same'"), "15|15")
	tdsIs(t, ask(t, db, "INSERT INTO doc (name) OUTPUT inserted.code VALUES ('next')"), "16")
	tdsDo(t, db, "DROP TABLE doc; DROP SEQUENCE code_seq")
}

// A list of values that comes as XML.
func TestXMLList(t *testing.T) {
	_, db := freshTDS(t)
	tdsDo(t, db, "CREATE TABLE item (id BIGINT PRIMARY KEY, name NVARCHAR(50)); INSERT INTO item VALUES (1, 'Cup'), (2, 'Plate'), (3, 'Fork')")
	tdsDo(t, db, "CREATE PROCEDURE some_of @ids XML = NULL AS SELECT i.name FROM item i WHERE i.id IN (SELECT x.v.value('.', 'bigint') FROM @ids.nodes('/l/v') x(v)) ORDER BY i.id")
	for q, want := range map[string]string{
		"DECLARE @x XML = N'<i v=\"1\"/><i v=\"3\"/>'; SELECT i.name FROM @x.nodes('/i') AS t(c) JOIN item i ON i.id = t.c.value('@v', 'bigint') ORDER BY i.id": "Cup\nFork",
		"EXEC some_of N'<l><v>2</v><v>3</v></l>'": "Plate\nFork",
		"EXEC some_of": "",
		"DECLARE @x XML; SET @x = CONVERT(XML, N'<l><v k=\"5\" g=\"1\">a &amp; b</v><v k=\"6\"/></l>'); SELECT c.value('@k', 'INT') + 1, v.c.value('@g', 'INT'), v.c.value('.', 'NVARCHAR(3)'), @x.value('(/l/v/@k)[1]', 'INT') FROM @x.nodes('/l/v') AS v(c)": "6|1|a &|5\n7|<nil>||5",
		"DECLARE @x XML = '<v>1</v>'; INSERT INTO item (id, name) SELECT 10 + t.c.value('.', 'INT'), 'new' FROM @x.nodes('v') t(c); DELETE i FROM item i JOIN @x.nodes('v') t(c) ON i.id = 10 + t.c.value('.', 'INT'); SELECT @@ROWCOUNT":                      "1",
	} {
		tdsIs(t, ask(t, db, q), want)
	}
	tdsRefused(t, db, 9400, "DECLARE @x XML = '<a>'; SELECT t.c.value('.', 'INT') FROM @x.nodes('/a') t(c)")
	tdsRefused(t, db, 102, "DECLARE @x XML = '<a/>'; SELECT t.c.value('/a', 'INT') FROM @x.nodes('/a') t(c)")
	tdsRefused(t, db, 102, "CREATE TABLE kept (a XML)")
}

func TestDataLength(t *testing.T) {
	_, db := freshTDS(t)
	tdsDo(t, db, "CREATE TABLE item (a VARCHAR(20), b NVARCHAR(20), c VARCHAR(MAX), d UNIQUEIDENTIFIER); INSERT INTO item VALUES ('x', N'yy', 'zzz', NEWID())")
	for _, c := range []struct{ q, want string }{
		{"DECLARE @d NVARCHAR(MAX) = N'ab--ab'; SELECT (DATALENGTH(@d) - DATALENGTH(REPLACE(@d, N'ab', N''))) / DATALENGTH(N'ab')", "2"},
		{"DECLARE @d VARCHAR(MAX) = 'ab--ab'; SELECT DATALENGTH(@d), DATALENGTH(REPLACE(@d, 'ab', '')), DATALENGTH(REPLACE(@d, N'ab', N''))", "6|2|4"},
		{"SELECT DATALENGTH('ab'), DATALENGTH(N'ab'), DATALENGTH(N''), DATALENGTH(UPPER(N'ab') + 'c')", "2|4|0|6"},
		{"SELECT DATALENGTH(a), DATALENGTH(b), DATALENGTH(c), DATALENGTH(d), DATALENGTH(a + b), DATALENGTH(a + 'x'), DATALENGTH(LEFT(c, 2)) FROM item", "1|4|3|16|6|2|2"},
		{"SELECT DATALENGTH(CASE WHEN 1 = 1 THEN a ELSE b END), DATALENGTH(ISNULL(a, N'x')), DATALENGTH(COALESCE(a, N'x')), DATALENGTH(QUOTENAME(a)) FROM item", "2|1|2|6"},
		{"SELECT UNICODE(N'A'), UNICODE(N'é'), UNICODE(N'😀x'), UNICODE(''), UNICODE(NULL)", "65|233|128512|<nil>|<nil>"},
		// The bytes of a text with N are others.
		{"SELECT CASE WHEN HASHBYTES('MD5', N'ab') = HASHBYTES('MD5', CAST('ab' AS NVARCHAR(9))) THEN 1 END, CASE WHEN HASHBYTES('MD5', 'ab') = HASHBYTES('MD5', CAST('ab' AS VARCHAR(9))) THEN 1 END", "1|1"},
		{"SELECT FORMAT(CAST(1234.5 AS DECIMAL(9,2)), 'N2', 'pd-BR'), FORMAT(CAST('2026-03-05' AS DATE), 'dd MMMM yyyy', 'pd-BR')", "1,234.50|05 March 2026"},
	} {
		if got := ask(t, db, c.q); got != c.want {
			t.Errorf("%s: %q", c.q, got)
		}
	}
	for _, culture := range []string{"de-DE", "pt-PT", "pd", "what is it", ""} {
		tdsRefused(t, db, 50000, "SELECT FORMAT(CAST(1234.5 AS DECIMAL(9,2)), 'N2', '"+culture+"')")
	}
}

// What scripts ask before they make something.
func TestWhatIsThere(t *testing.T) {
	_, db := freshTDS(t)
	tdsDo(t, db, "CREATE TABLE item (id BIGINT PRIMARY KEY, name NVARCHAR(50) CONSTRAINT df_name DEFAULT 'x', price DECIMAL(9,2) CONSTRAINT ck_price CHECK (price > 0), code INT CONSTRAINT uq_code UNIQUE)")
	tdsDo(t, db, "CREATE SCHEMA shop")
	tdsDo(t, db, "CREATE TABLE shop.sale (id BIGINT, item_id BIGINT CONSTRAINT fk_item REFERENCES item (id), CONSTRAINT pk_s PRIMARY KEY (id))")
	tdsDo(t, db, "INSERT INTO item (id, price, code) VALUES (1, 1, 1), (2, 1, 2), (3, 1, 3)")
	tdsDo(t, db, "IF OBJECT_ID('dbo.ck_price', 'C') IS NULL ALTER TABLE item ADD CONSTRAINT ck_price CHECK (price > 0)")
	tdsIs(t, ask(t, db, "SELECT name, type, type_desc, OBJECT_NAME(parent_object_id), object_id - OBJECT_ID(CONCAT(SCHEMA_NAME(schema_id), '.', name), type) FROM sys.objects WHERE parent_object_id <> 0 ORDER BY name"),
		"ck_price|C|CHECK_CONSTRAINT|item|0\ndf_name|D|DEFAULT_CONSTRAINT|item|0\nfk_item|F|FOREIGN_KEY_CONSTRAINT|sale|0\npk_item|PK|PRIMARY_KEY_CONSTRAINT|item|0\npk_s|PK|PRIMARY_KEY_CONSTRAINT|sale|0\nuq_code|UQ|UNIQUE_CONSTRAINT|item|0")
	tdsIs(t, ask(t, db, "SELECT OBJECT_ID('ck_price', 'D'), OBJECT_ID('fk_item'), OBJECT_ID('nope', 'C'), OBJECT_NAME(OBJECT_ID('shop.fk_item'))"), "<nil>|<nil>|<nil>|fk_item")
	tdsIs(t, ask(t, db, "SELECT name, OBJECT_NAME(default_object_id) FROM sys.columns WHERE object_id = OBJECT_ID(N'item') ORDER BY column_id"), "id|<nil>\nname|df_name\nprice|<nil>\ncode|<nil>")
	tdsIs(t, ask(t, db, "SELECT COUNT(*) FROM sys.columns WHERE object_id = OBJECT_ID(N'item') AND default_object_id = 0"), "3")

	rows := "SELECT SUM(p.rows) FROM sys.partitions p WHERE p.object_id = OBJECT_ID(N'item') AND p.index_id IN (0, 1)"
	tdsIs(t, ask(t, db, rows), "3")
	tdsDo(t, db, "WITH n AS (SELECT 4 AS i UNION ALL SELECT i + 1 FROM n WHERE i < 40000) INSERT INTO item (id, price, code) SELECT i, 1, i FROM n OPTION (MAXRECURSION 0)")
	if got, _ := strconv.Atoi(ask(t, db, rows)); got < 20000 || got > 80000 {
		t.Errorf("sys.partitions says %d rows, and there are 40000", got)
	}

	// The text of a module begins with CREATE, so that a script can put OR ALTER there again.
	again := "DECLARE @d NVARCHAR(MAX) = OBJECT_DEFINITION(OBJECT_ID(N'one')); SET @d = REPLACE(STUFF(@d, CHARINDEX(N'CREATE', @d), 6, N'CREATE OR ALTER'), N'SELECT 1', N'SELECT 2'); EXEC sp_executesql @d; EXEC one"
	for _, q := range []string{"CREATE OR ALTER PROCEDURE dbo.one AS SELECT 1", "-- first\nalter PROCEDURE dbo.one AS SELECT 1"} {
		tdsDo(t, db, q)
		tdsIs(t, ask(t, db, again), "2")
	}
	tdsDo(t, db, "ALTER PROCEDURE one AS SELECT 3")
	tdsIs(t, ask(t, db, "SELECT OBJECT_DEFINITION(OBJECT_ID('one'))"), "CREATE PROCEDURE one AS SELECT 3")
}

func TestXMLListOfColumn(t *testing.T) {
	_, db := freshTDS(t)
	tdsDo(t, db, "CREATE TABLE item (id BIGINT PRIMARY KEY, name NVARCHAR(50), about NVARCHAR(MAX)); INSERT INTO item VALUES (1, N'Cup', N'<l><v i=\"1\"/><v i=\"3\"/></l>'), (2, N'Plate', NULL), (3, N'Fork', N'<l/>')")
	tdsIs(t, ask(t, db, `DECLARE @g NVARCHAR(MAX) = N'<l><v i="1" g="7"/><v i="3" g="8"/></l>'; SELECT i.name, c.g FROM item i JOIN (SELECT x.v.value('@i', 'bigint') AS id, x.v.value('@g', 'int') AS g FROM (SELECT CAST(@g AS XML) AS d) s CROSS APPLY s.d.nodes('/l/v') x(v)) c ON c.id = i.id ORDER BY i.id`), "Cup|7\nFork|8")
	tdsIs(t, ask(t, db, "SELECT i.id, x.v.value('@i', 'int') FROM item i CROSS APPLY i.about.nodes('/l/v') AS x(v) ORDER BY 1, 2"), "1|1\n1|3")
	tdsIs(t, ask(t, db, "SELECT i.id, x.v.value('@i', 'int') FROM item i OUTER APPLY about.nodes('/l/v') x(v) ORDER BY 1, 2"), "1|1\n1|3\n2|<nil>\n3|<nil>")
}
