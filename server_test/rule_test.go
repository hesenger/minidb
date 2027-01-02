package server

import (
	"database/sql"
	"errors"
	"fmt"
	"math/rand/v2"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	mssql "github.com/microsoft/go-mssqldb"
)

// As the mappers of SQL Server do it: the row and its number in one command, each connection its own.
func TestIdentity(t *testing.T) {
	s, db := freshTDS(t)
	tdsDo(t, db, "CREATE TABLE sale (id BIGINT IDENTITY(1,1) NOT NULL PRIMARY KEY, who NVARCHAR(50), at DATETIME2 DEFAULT SYSUTCDATETIME())")
	const clients, each = 8, 50
	var mu sync.Mutex
	seen := map[string]string{}
	var wg sync.WaitGroup
	for c := range clients {
		wg.Go(func() {
			one, err := db.Conn(ctx)
			if err != nil {
				t.Error(err)
				return
			}
			defer one.Close()
			for n := range each {
				who := fmt.Sprint(c, "-", n)
				id := strings.TrimPrefix(ask(t, one, "INSERT INTO sale (who) VALUES (@p1); SELECT SCOPE_IDENTITY()", who), "\n--\n")
				mu.Lock()
				if seen[id] != "" {
					t.Errorf("%s is of %s and of %s", id, seen[id], who)
				}
				seen[id] = who
				mu.Unlock()
				if got := ask(t, one, "SELECT who FROM sale WHERE id = @@IDENTITY"); got != who {
					t.Errorf("%s has %s and not %s", id, got, who)
				}
			}
		})
	}
	wg.Wait()
	if len(seen) != clients*each {
		t.Errorf("%d numbers", len(seen))
	}
	// Another connection has none.
	tdsIs(t, ask(t, s.tdsDB(t, ""), "SELECT SCOPE_IDENTITY()"), "<nil>")

	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	tdsDo(t, tx, "INSERT INTO sale (who) VALUES ('undone')")
	tx.Rollback()
	s.kill()
	s = start(t, s.folder, "--tds", "0")
	db = s.tdsDB(t, "")
	one, err := db.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer one.Close()
	tdsRefused(t, one, 544, "INSERT INTO sale (id, who) VALUES (9000, 'given')")
	tdsDo(t, one, "SET IDENTITY_INSERT sale ON; INSERT INTO sale (id, who) VALUES (9000, 'given'); SET IDENTITY_INSERT sale OFF")
	rows, err := one.QueryContext(ctx, "INSERT INTO sale (who) VALUES ('next') SELECT SCOPE_IDENTITY() AS id")
	if err != nil {
		t.Fatal(err)
	}
	for !rows.Next() && rows.NextResultSet() {
	}
	kinds, _ := rows.ColumnTypes()
	precision, scale, _ := kinds[0].DecimalSize()
	if kinds[0].DatabaseTypeName() != "DECIMAL" || precision != 38 || scale != 0 {
		t.Errorf("%s(%d,%d)", kinds[0].DatabaseTypeName(), precision, scale)
	}
	rows.Close()
	tdsIs(t, ask(t, one, "SELECT who FROM sale WHERE id = 9001"), "next")
	tdsIs(t, ask(t, one, "SELECT COUNT(*) FROM sale WHERE at IS NULL"), "0")
}

// What a table gives and refuses is the same for both protocols, with the error of each.
func TestColumnRules(t *testing.T) {
	s, db := freshTDS(t)
	p := s.pool(t, 1)
	must(t, p, "CREATE TABLE part (id SERIAL PRIMARY KEY, name VARCHAR(20) NOT NULL, qty INT NOT NULL DEFAULT 1, price DECIMAL(9,2), total AS (qty * price), CONSTRAINT ck_qty CHECK (qty IN (1, 2, 3)))")
	must(t, p, "INSERT INTO part (name, price) VALUES ($1, $2)", "pen", 1.239)
	tdsDo(t, db, "INSERT INTO part (name, qty, price) VALUES (@p1, @p2, @p3)", "cup", 3, "2.005")
	tdsIs(t, ask(t, db, "SELECT id, name, qty, price, total FROM part ORDER BY id"), "1|pen|1|1.24|1.24\n2|cup|3|2.01|6.03")
	for _, c := range []struct {
		number int32
		code   string
		q      string
	}{
		{515, "23502", "INSERT INTO part (price) VALUES (1)"},
		{515, "23502", "UPDATE part SET qty = NULL"},
		{547, "23514", "INSERT INTO part (name, qty) VALUES ('x', 4)"},
		{547, "23514", "UPDATE part SET qty = 9 WHERE id = 1"},
		{8115, "22003", "UPDATE part SET price = 12345678"},
		{271, "428C9", "UPDATE part SET total = 1"},
	} {
		tdsRefused(t, db, c.number, c.q)
		if _, err := p.Exec(ctx, c.q); code(err) != c.code {
			t.Errorf("%s: %v", c.q, err)
		}
	}
	var n sql.NullString
	tdsDo(t, db, "INSERT INTO part (name) VALUES (N'São-João')")
	tdsIs(t, ask(t, db, "SELECT id FROM part WHERE name LIKE @p1 AND REPLACE(name COLLATE Latin1_General_BIN2, N'-', N'') LIKE @p2", "%sao%", "%oJo%"), ask(t, db, "SELECT MAX(id) FROM part"))
	tdsIs(t, ask(t, db, "SELECT COUNT(*) FROM part WHERE name COLLATE Latin1_General_CI_AI IN (@p1, @p2)", "SAO-JOAO", "pen"), "1")
	tdsIs(t, ask(t, db, "SELECT COUNT(*) FROM part WHERE name COLLATE Latin1_General_CS_AS = 'PEN'"), "0")
	tdsIs(t, ask(t, db, `CREATE TABLE #near (name NVARCHAR(20) COLLATE DATABASE_DEFAULT NOT NULL PRIMARY KEY);
		DECLARE @far TABLE (name VARCHAR(20) COLLATE SQL_Latin1_General_CP1_CI_AI NULL);
		INSERT INTO #near VALUES (N'Pen'), (N'pen'); INSERT INTO @far VALUES ('pen');
		SELECT COUNT(*) FROM #near n JOIN @far f ON f.name = n.name COLLATE DATABASE_DEFAULT`), "1")
	if err := db.QueryRowContext(ctx, "SELECT MAX(name) FROM part WHERE qty = 3").Scan(&n); err != nil || n.String != "cup" {
		t.Error(n, err)
	}
}

// Clients add rows that refer to others while more clients remove those. No row may be left without the
// one it refers to, and every refusal has its reason.
func TestForeignKeysBetweenClients(t *testing.T) {
	s, db := freshTDS(t)
	tdsDo(t, db, "CREATE TABLE item (id INT PRIMARY KEY)")
	tdsDo(t, db, "CREATE TABLE sale (id BIGINT IDENTITY PRIMARY KEY, item INT NOT NULL REFERENCES item (id))")
	tdsDo(t, db, "CREATE INDEX by_item ON sale (item)")
	const clients, each, items = 8, 150, 12
	var mu sync.Mutex
	done := map[string]int{}
	var wg sync.WaitGroup
	for c := range clients {
		wg.Go(func() {
			r := rand.New(rand.NewPCG(7, uint64(c)))
			for range each {
				n := r.IntN(items)
				q := []string{"INSERT INTO item VALUES (@p1)", "INSERT INTO sale (item) VALUES (@p1)", "DELETE FROM item WHERE id = @p1", "DELETE FROM sale WHERE item = @p1"}[r.IntN(4)]
				_, err := db.Exec(q, n)
				number := int32(0)
				var e mssql.Error
				if errors.As(err, &e) {
					number = e.Number
				} else if err != nil {
					t.Error(err)
					return
				}
				if number != 0 && number != 547 && number != 2627 && number != 1205 {
					t.Errorf("%s: %v", q, err)
				}
				mu.Lock()
				done[fmt.Sprint(strings.Fields(q)[0], " ", strings.Fields(q)[2], " ", number)]++
				mu.Unlock()
			}
		})
	}
	wg.Wait()
	t.Log(done)
	if done["INSERT sale 0"] == 0 || done["INSERT sale 547"] == 0 || done["DELETE item 547"] == 0 {
		t.Error("the clients did not meet", done)
	}
	tdsIs(t, ask(t, db, "SELECT COUNT(*) FROM sale WHERE item NOT IN (SELECT id FROM item)"), "0")
	tdsRefused(t, db, 547, "INSERT INTO sale (item) VALUES (99)")
	if _, err := s.pool(t, 1).Exec(ctx, "INSERT INTO sale (item) VALUES (99)"); code(err) != "23503" {
		t.Error(err)
	}
}

// What an update of a program sends: each column when it is not there, with the clients at work.
func TestAlterWhileClientsWrite(t *testing.T) {
	s, db := freshTDS(t)
	tdsDo(t, db, `IF OBJECT_ID(N'item', N'U') IS NULL
	BEGIN
		CREATE TABLE item (id INT NOT NULL IDENTITY(1,1), name NVARCHAR(50) NOT NULL, CONSTRAINT pk_item PRIMARY KEY CLUSTERED (id)) WITH (DATA_COMPRESSION = PAGE);
	END`)
	const clients = 6
	var mu sync.Mutex
	added := 0
	stop := make(chan struct{})
	var wg sync.WaitGroup
	for range clients {
		wg.Go(func() {
			st, err := db.Prepare("INSERT INTO item (name) VALUES (@p1)")
			if err != nil {
				t.Error(err)
				return
			}
			defer st.Close()
			for n := 0; ; n++ {
				select {
				case <-stop:
					return
				default:
				}
				if _, err := st.Exec("pen"); err != nil {
					t.Error(err)
					return
				}
				if _, err := db.Exec("UPDATE item SET name = name + 'x' WHERE id = @p1", n/2+1); err != nil {
					t.Error(err)
				}
				if _, err := db.Exec("MERGE item AS t USING (SELECT @p1 AS id) AS s ON t.id = s.id WHEN MATCHED THEN UPDATE SET name = 'cup' WHEN NOT MATCHED THEN INSERT (name) VALUES ('box');", 1); err != nil {
					t.Error(err)
				}
				mu.Lock()
				added++
				mu.Unlock()
			}
		})
	}
	for i := range 12 {
		tdsDo(t, db, fmt.Sprintf("IF COL_LENGTH(N'item', N'a%d') IS NULL ALTER TABLE item ADD a%[1]d DECIMAL(9,2) NULL", i))
		tdsDo(t, db, fmt.Sprintf("IF COL_LENGTH(N'item', N'a%d') IS NULL ALTER TABLE item ADD a%[1]d INT NOT NULL", i))
		tdsDo(t, db, fmt.Sprintf("ALTER TABLE item ADD b%d INT NOT NULL DEFAULT %[1]d", i))
	}
	close(stop)
	wg.Wait()
	tdsIs(t, ask(t, db, "SELECT COUNT(*), COUNT(a0), SUM(b0), SUM(b11), COUNT(b7) FROM item"), fmt.Sprintf("%d|0|0|%d|%[1]d", added, added*11))
	if added < clients {
		t.Errorf("only %d rows", added)
	}
	tdsDo(t, db, "ALTER TABLE item ADD CONSTRAINT ck_b CHECK (b1 = 1)")
	tdsRefused(t, db, 547, "INSERT INTO item (name, b1) VALUES ('cup', 2)")
	tdsRefused(t, db, 2705, "ALTER TABLE item ADD b1 INT")
	tdsRefused(t, db, 5074, "ALTER TABLE item DROP COLUMN b1")
	tdsDo(t, db, "ALTER TABLE item DROP CONSTRAINT ck_b, df_item_b1; ALTER TABLE item DROP COLUMN b1, a3; ALTER TABLE item ALTER COLUMN name NVARCHAR(80) NULL; ALTER TABLE item ALTER COLUMN b2 DECIMAL(9,2)")
	tdsIs(t, ask(t, db, "SELECT COUNT(*) FROM sys.columns WHERE object_id = OBJECT_ID('item')"), "24")
	tdsIs(t, ask(t, db, "SELECT COL_LENGTH('item', 'b1'), COL_LENGTH('item', 'name'), MAX(b2) FROM item"), "<nil>|160|2.00")
	tdsDo(t, db, "EXEC sp_rename 'dbo.item', 'part'; EXEC sp_rename @objname = N'part.b11', @newname = N'last', @objtype = 'COLUMN'")
	tdsRefused(t, db, 208, "SELECT id FROM item")
	tdsDo(t, db, "EXEC sys.sp_rename N'part', N'item', 'OBJECT'; EXEC sp_rename 'item.last', 'b11', 'COLUMN'")
	want := ask(t, db, "SELECT COUNT(*), SUM(id), SUM(b11), MAX(name) FROM item")
	s.kill()
	s = start(t, s.folder, "--tds", "0")
	db = s.tdsDB(t, "")
	tdsIs(t, ask(t, db, "SELECT COUNT(*), SUM(id), SUM(b11), MAX(name) FROM item"), want)
	sound(t, s, "x")
}

// Some clients make and drop a table while others use it. What they get is a row or that there is no table,
// and never one of the table before.
func TestDropWhileClientsWork(t *testing.T) {
	s, db := freshTDS(t)
	tdsDo(t, db, "CREATE TABLE kept (id INT IDENTITY PRIMARY KEY, name NVARCHAR(MAX))")
	var wg sync.WaitGroup
	stop := make(chan struct{})
	for c := range 6 {
		wg.Go(func() {
			for {
				select {
				case <-stop:
					return
				default:
				}
				var n sql.NullInt64
				var err error
				if c%2 == 0 {
					_, err = db.Exec("INSERT INTO item (name) VALUES (@p1); INSERT INTO kept (name) VALUES (@p1)", strings.Repeat("n", 2500))
				} else if err = db.QueryRow("SELECT COUNT(*) - COUNT(CASE WHEN LEN(name) = 2500 THEN 1 END) FROM item").Scan(&n); err == nil && n.Int64 != 0 {
					t.Errorf("%d rows of another table", n.Int64)
				}
				if err != nil && number(err) != 208 {
					t.Error(err)
				}
			}
		})
	}
	for i := range 60 {
		tdsDo(t, db, fmt.Sprintf("IF OBJECT_ID(N'item', N'U') IS NULL CREATE TABLE item (id INT IDENTITY PRIMARY KEY, a%d INT, name NVARCHAR(MAX)); CREATE INDEX by_a ON item (a%[1]d)", i%3))
		tdsDo(t, db, "INSERT INTO item (name) VALUES (@p1)", strings.Repeat("m", 2500))
		tdsDo(t, db, "DROP TABLE item")
	}
	tdsRefused(t, db, 3701, "DROP TABLE item")
	tdsDo(t, db, "DROP TABLE IF EXISTS item, #none")
	close(stop)
	wg.Wait()
	want := ask(t, db, "SELECT COUNT(*), SUM(LEN(name)) FROM kept")
	sound(t, s, "x")
	s.kill()
	s = start(t, s.folder, "--tds", "0")
	tdsIs(t, ask(t, s.tdsDB(t, ""), "SELECT COUNT(*), SUM(LEN(name)) FROM kept"), want)
	sound(t, s, "x")
}

// What goes into a column of dates can always be read, whatever way it came.
func TestFirstAndLastDates(t *testing.T) {
	_, db := freshTDS(t)
	first, last := time.Date(1, 1, 1, 0, 0, 0, 0, time.UTC), time.Date(9999, 12, 31, 23, 59, 59, 0, time.UTC)
	tdsDo(t, db, "CREATE TABLE day (id INT PRIMARY KEY, a DATE, b DATETIME2(7), c DATETIME, d SMALLDATETIME)")
	tdsDo(t, db, "INSERT INTO day (id, a, b) VALUES (1, '0001-01-01', '0001-01-01'), (2, '9999-12-31', '9999-12-31 23:59:59')")
	tdsDo(t, db, "INSERT INTO day VALUES (3, @p1, @p1, '1753-01-01', '1900-01-01'), (4, @p2, @p2, @p2, '2079-06-06 23:59')", first, last)
	tdsDo(t, db, "DECLARE @v DATETIME2(7) = '0001-01-01T00:00:00'; INSERT INTO day (id, a, b) SELECT 5, @v, @v; UPDATE day SET b = DATEADD(DAY, 1, b) WHERE id = 5")
	for _, c := range []struct{ q, want string }{
		{"SELECT MIN(a), MAX(a), MIN(b), MAX(b) FROM day", "0001-01-01 00:00:00|9999-12-31 00:00:00|0001-01-01 00:00:00|9999-12-31 23:59:59"},
		{"SELECT MIN(c), MAX(c), MIN(d), MAX(d) FROM day", "1753-01-01 00:00:00|9999-12-31 23:59:59|1900-01-01 00:00:00|2079-06-06 23:59:00"},
		{"SELECT b, DATEADD(HOUR, 1, b), COALESCE(b, a), CASE WHEN id = 5 THEN b END FROM day WHERE id = 5", "0001-01-02 00:00:00|0001-01-02 01:00:00|0001-01-02 00:00:00|0001-01-02 00:00:00"},
		{"SELECT COUNT(*) FROM day WHERE c > '0001-01-01'", "2"},
	} {
		tdsIs(t, ask(t, db, c.q), c.want)
	}
	tdsIs(t, ask(t, db, "SELECT COUNT(*) FROM day WHERE c > @p1", first), "2")
	tdsDo(t, db, "CREATE TABLE late (id INT PRIMARY KEY, at DATETIME DEFAULT '2026-01-01')")
	tdsDo(t, db, "INSERT INTO late (id) VALUES (1)")
	refused := []string{
		"INSERT INTO late VALUES (2, '0001-01-01')", "INSERT INTO late SELECT 2, b FROM day WHERE id = 1", "INSERT INTO late SELECT 2, a FROM day WHERE id = 1", "UPDATE late SET at = '1752-12-31 23:59:59'",
		"UPDATE late SET at = (SELECT b FROM day WHERE id = 1)", "UPDATE late SET at = DATEADD(YEAR, -400, at)", "DECLARE @v DATETIME2(7) = '0001-01-01T00:00:00'; INSERT INTO late VALUES (2, @v)",
		"MERGE late AS l USING (SELECT id, b FROM day) AS d ON l.id = d.id WHEN MATCHED THEN UPDATE SET at = d.b;", "CREATE TABLE #t (at DATETIME); INSERT INTO #t SELECT b FROM day", "DECLARE @t TABLE (at DATETIME); INSERT INTO @t SELECT b FROM day",
		"ALTER TABLE day ALTER COLUMN b DATETIME", "ALTER TABLE day ALTER COLUMN a DATETIME", "ALTER TABLE day ADD e DATETIME NOT NULL DEFAULT '0001-01-01'", "CREATE TABLE early (at DATETIME DEFAULT '0001-01-01')",
		"UPDATE day SET d = '2079-06-07'", "INSERT INTO day (id, d) VALUES (9, '0001-01-01')", "SELECT CAST(b AS DATETIME) FROM day WHERE id = 1",
	}
	for _, q := range refused {
		tdsRefused(t, db, 242, q)
	}
	tdsRefused(t, db, 242, "INSERT INTO late VALUES (2, @p1)", first)
	tdsRefused(t, db, 242, "UPDATE late SET at = @p1", first)
	tdsIs(t, ask(t, db, "SELECT * FROM late"), "1|2026-01-01 00:00:00")
	// Without a name of its own, a column takes the type of what it comes from.
	tdsIs(t, ask(t, db, "SELECT b, DATEADD(DAY, 1, b) AS c INTO #kept FROM day WHERE id = 1; SELECT * FROM #kept"), "0001-01-01 00:00:00|0001-01-02 00:00:00")
}

// A batch that makes many tables waits for the disk once, at its end. Who sees one of them before that, in any
// connection, can count on it: it is there after the server dies.
func TestTablesThatWereSeenStay(t *testing.T) {
	s, db := freshTDS(t)
	made := 0
	for round := range 8 {
		var b strings.Builder
		for i := range 300 {
			fmt.Fprintf(&b, "CREATE TABLE t%d_%d (id INT PRIMARY KEY); ALTER TABLE t%[1]d_%[2]d ADD a INT NULL;\n", round, i)
		}
		p := s.pool(t, 1)
		var readers, maker sync.WaitGroup
		done := make(chan error, 1)
		maker.Go(func() { _, err := db.Exec(b.String()); done <- err })
		seen := make([]int, 2)
		for i := range seen {
			readers.Go(func() {
				for {
					var n int
					var err error
					if i == 0 {
						err = db.QueryRow("SELECT COUNT(*) FROM sys.tables").Scan(&n)
					} else {
						err = p.QueryRow(ctx, "SELECT COUNT(*) FROM sys.tables").Scan(&n)
					}
					if err != nil {
						return
					}
					seen[i] = max(seen[i], n)
				}
			})
		}
		if round == 7 {
			if err := <-done; err != nil {
				t.Error(err)
			}
			made += 300
		} else {
			time.Sleep(time.Duration(5+rand.IntN(60)) * time.Millisecond)
		}
		s.kill()
		readers.Wait()
		maker.Wait()
		s = start(t, s.folder, "--tds", "0")
		db = s.tdsDB(t, "")
		var n int
		if err := db.QueryRow("SELECT COUNT(*) FROM sys.tables").Scan(&n); err != nil {
			t.Fatal(err)
		}
		t.Logf("seen %v, and %d after", seen, n)
		if n < max(seen[0], seen[1], made) {
			t.Errorf("there are %d tables, and %v were seen", n, seen)
		}
		made = n
	}
	sound(t, s, "x")
}

// The first numbers of several tables of a new database, where the table that keeps them does not exist yet.
func TestFirstNumbersAtOnce(t *testing.T) {
	s := start(t, t.TempDir())
	main := s.on(t, "main")
	for round := range 100 {
		name := fmt.Sprintf("d%d", round)
		answer(t, main, "CREATE DATABASE "+name)
		var clients []*pgx.Conn
		for i := range 8 {
			clients = append(clients, s.on(t, name))
			answer(t, clients[i], fmt.Sprintf("CREATE TABLE t%d (id INT IDENTITY PRIMARY KEY, n INT)", i))
		}
		var all sync.WaitGroup
		for i, c := range clients {
			all.Go(func() {
				defer c.Close(ctx)
				if _, err := c.Exec(ctx, fmt.Sprintf("INSERT INTO t%d (n) VALUES (1)", i)); err != nil {
					t.Error(err)
				}
			})
		}
		all.Wait()
		if t.Failed() {
			return
		}
	}
}
