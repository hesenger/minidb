package server

import (
	"context"
	"database/sql"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math/rand"
	"net"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/golang-sql/civil"
	"github.com/jackc/pgx/v5"
	mssql "github.com/microsoft/go-mssqldb"
)

// tdsDB is a pool of a driver of SQL Server, on the database x.
func (s *server) tdsDB(t *testing.T, more string) *sql.DB {
	t.Helper()
	if overTLS != nil {
		return s.strictDB(t, overTLS.cert, more)
	}
	db, err := sql.Open("sqlserver", "sqlserver://any:one@"+s.tds+"?database=x&encrypt=disable"+more)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	return db
}

func freshTDS(t *testing.T, args ...string) (*server, *sql.DB) {
	t.Helper()
	if overTLS != nil {
		args = append(args, overTLS.args("--tls-only")...)
	}
	s := start(t, t.TempDir(), append([]string{"--tds", "0"}, args...)...)
	c := s.on(t, "main")
	if _, err := c.Exec(ctx, "CREATE DATABASE x"); err != nil {
		t.Fatal(err)
	}
	c.Close(ctx)
	return s, s.tdsDB(t, "")
}

type execer interface {
	ExecContext(context.Context, string, ...any) (sql.Result, error)
}

func tdsDo(t *testing.T, db execer, q string, args ...any) int64 {
	t.Helper()
	r, err := db.ExecContext(ctx, q, args...)
	if err != nil {
		t.Fatalf("%.100s: %v", q, err)
	}
	n, _ := r.RowsAffected()
	return n
}

type querier interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}

// ask answers all the rows of all the results as text.
func ask(t *testing.T, db querier, q string, args ...any) string {
	t.Helper()
	text, err := tryAsk(db, q, args...)
	if err != nil {
		t.Fatalf("%.100s: %v", q, err)
	}
	return text
}

func tryAsk(db querier, q string, args ...any) (string, error) {
	rows, err := db.QueryContext(ctx, q, args...)
	if err != nil {
		return "", err
	}
	defer rows.Close()
	results := []string{}
	for {
		lines := []string{}
		cols, err := rows.Columns()
		if err != nil {
			return "", err
		}
		for rows.Next() {
			values, to := make([]any, len(cols)), make([]any, len(cols))
			for i := range values {
				to[i] = &values[i]
			}
			if err := rows.Scan(to...); err != nil {
				return "", err
			}
			cells := []string{}
			for _, v := range values {
				switch v := v.(type) {
				case []byte:
					cells = append(cells, string(v))
				case time.Time:
					cells = append(cells, v.Format("2006-01-02 15:04:05"))
				default:
					cells = append(cells, fmt.Sprint(v))
				}
			}
			lines = append(lines, strings.Join(cells, "|"))
		}
		results = append(results, strings.Join(lines, "\n"))
		if !rows.NextResultSet() {
			break
		}
	}
	return strings.Join(results, "\n--\n"), rows.Err()
}

func tdsIs(t *testing.T, got, want string) {
	t.Helper()
	if got != want {
		t.Errorf("got  %q\nwant %q", got, want)
	}
}

// number is the one of an error of SQL Server.
func number(err error) int32 {
	var e mssql.Error
	if errors.As(err, &e) {
		return e.Number
	}
	return -1
}

func tdsRefused(t *testing.T, db execer, want int32, q string, args ...any) {
	t.Helper()
	if _, err := db.ExecContext(ctx, q, args...); number(err) != want {
		t.Errorf("%.80s: %v, and not %d", q, err, want)
	}
}

func TestTDSTypes(t *testing.T) {
	_, db := freshTDS(t)
	tdsDo(t, db, "CREATE TABLE t (id BIGINT PRIMARY KEY, Name TEXT, day DATE, at DATETIME, amount DECIMAL(18,2), small DECIMAL(5,3))")
	long := strings.Repeat("áé漢😀x", 3000)
	rows := [][]any{
		{int64(-9223372036854775807), "", civil.Date{Year: 1, Month: 1, Day: 1}, time.Date(1753, 1, 1, 0, 0, 0, 0, time.UTC), "-9999999999999999.99", "-99.999"},
		{int64(0), "ção 漢字 😀", civil.Date{Year: 1999, Month: 12, Day: 31}, time.Date(1899, 12, 31, 23, 59, 59, 0, time.UTC), "0", "0.001"},
		{int64(9223372036854775807), "it's", civil.Date{Year: 9999, Month: 12, Day: 31}, time.Date(9999, 12, 31, 23, 59, 59, 0, time.UTC), "9999999999999999.99", "42.9"},
		{int64(7), nil, nil, nil, nil, nil},
	}
	for _, r := range rows {
		if n := tdsDo(t, db, "INSERT INTO t VALUES (@p1, @p2, @p3, @p4, @p5, @p6)", r...); n != 1 {
			t.Errorf("%d rows", n)
		}
	}
	tdsIs(t, ask(t, db, "SELECT * FROM t ORDER BY id"), strings.Join([]string{
		"-9223372036854775807||0001-01-01 00:00:00|1753-01-01 00:00:00|-9999999999999999.99|-99.999",
		"0|ção 漢字 😀|1999-12-31 00:00:00|1899-12-31 23:59:59|0.00|0.001",
		"7|<nil>|<nil>|<nil>|<nil>|<nil>",
		"9223372036854775807|it's|9999-12-31 00:00:00|9999-12-31 23:59:59|9999999999999999.99|42.900",
	}, "\n"))
	// Each can be compared with what it is.
	for _, r := range rows[:3] {
		tdsIs(t, ask(t, db, "SELECT COUNT(*) FROM t WHERE id = @p1 AND name = @p2 AND day = @p3 AND at = @p4 AND amount = CAST(@p5 AS DECIMAL(18,2)) AND small = CAST(@p6 AS DECIMAL(5,3))", r...), "1")
	}

	r, err := db.Query("SELECT id, Name, day, at AS [At What], amount, small, id + 1 FROM t")
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	kinds, err := r.ColumnTypes()
	if err != nil {
		t.Fatal(err)
	}
	got := []string{}
	for _, k := range kinds {
		line := k.Name() + ":" + k.DatabaseTypeName()
		if p, s, ok := k.DecimalSize(); ok {
			line += fmt.Sprintf("(%d,%d)", p, s)
		}
		got = append(got, line)
	}
	tdsIs(t, strings.Join(got, " "), "id:BIGINT Name:NVARCHAR day:DATE At What:DATETIME amount:DECIMAL(18,2) small:DECIMAL(5,3) :BIGINT")
	r.Close()

	// Longer than a packet.
	tdsDo(t, db, "INSERT INTO t (id, name) VALUES (8, @p1)", long[:3600])
	tdsIs(t, ask(t, db, "SELECT name, @p2, 'end' FROM t WHERE name = @p1", long[:3600], mssql.NVarCharMax(long)), long[:3600]+"|"+long+"|end")
}

// Each column is announced as it was declared, in both protocols, and what each sends is kept.
func TestDeclaredTypes(t *testing.T) {
	s, db := freshTDS(t)
	tdsDo(t, db, "CREATE TABLE t (i INT, b BIGINT, s SMALLINT, y TINYINT, f BIT, m MONEY, v VARCHAR(5), n NVARCHAR(4001), h CHAR(3), u UNIQUEIDENTIFIER, d DATETIME2, q SMALLDATETIME, z TIMESTAMP, p NUMERIC(6,1))")
	id := "3f2504e0-4f89-11d3-9a0c-0305e82c3301"
	var guid mssql.UniqueIdentifier
	if err := guid.Scan(id); err != nil {
		t.Fatal(err)
	}
	at := time.Date(2026, 12, 31, 10, 20, 0, 0, time.UTC)
	tdsDo(t, db, "INSERT INTO t VALUES (@p1, @p2, @p3, @p4, @p5, @p6, @p7, @p8, @p9, @p10, @p11, @p11, @p11, @p12)", -5, int64(1)<<40, -300, 200, true, "-1.25", "ação", "é", "a", guid, at, "0.5")
	c := s.on(t, "x")
	pg := "INSERT INTO t VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $11, $11, $12)"
	if _, err := c.Exec(ctx, pg, -5, int64(1)<<40, -300, 200, true, "-1.25", "ação", "é", "a", id, at, "0.5"); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Exec(ctx, "INSERT INTO t (i) VALUES (NULL)"); err != nil {
		t.Fatal(err)
	}
	row := "-5|1099511627776|-300|200|true|-1.2500|ação|é|a  |" + id + "|2026-12-31 10:20:00|2026-12-31 10:20:00|2026-12-31 10:20:00|0.5"
	null := strings.Repeat("|<nil>", 14)[1:]

	r, err := db.Query("SELECT * FROM t")
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	kinds, _ := r.ColumnTypes()
	got := []string{}
	for _, k := range kinds {
		line := k.DatabaseTypeName()
		if n, ok := k.Length(); ok {
			line += fmt.Sprint(n)
		}
		got = append(got, line)
	}
	tdsIs(t, strings.Join(got, " "), "INT BIGINT SMALLINT TINYINT BIT MONEY NVARCHAR5 NVARCHAR1073741822 NCHAR3 UNIQUEIDENTIFIER DATETIME2 SMALLDATETIME DATETIME2 DECIMAL")
	r.Close()
	// Its bytes come in the order of the protocol, so the identifier is read by its own type.
	tdsIs(t, strings.ToLower(ask(t, db, "SELECT i, b, s, y, f, m, v, n, h, CAST(u AS VARCHAR(36)), d, q, z, p FROM t")), strings.Join([]string{row, row, null}, "\n"))
	var back mssql.UniqueIdentifier
	if err := db.QueryRow("SELECT u FROM t WHERE u = @p1", guid).Scan(&back); err != nil || back != guid {
		t.Error(back, err)
	}
	tdsIs(t, ask(t, db, "SELECT COUNT(*) FROM t WHERE f = @p1 AND u = @p2", true, strings.ToUpper(id)), "2")

	for _, mode := range []pgx.QueryExecMode{pgx.QueryExecModeCacheStatement, pgx.QueryExecModeExec} {
		rows, err := c.Query(ctx, "SELECT i, b, s, y, f, m, v, n, h, u, d, q, z, p FROM t", mode)
		if err != nil {
			t.Fatal(err)
		}
		got = got[:0]
		for _, f := range rows.FieldDescriptions() {
			got = append(got, fmt.Sprintf("%d:%d:%d", f.DataTypeOID, f.DataTypeSize, f.TypeModifier))
		}
		tdsIs(t, strings.Join(got, " "), "23:4:-1 20:8:-1 21:2:-1 21:2:-1 16:1:-1 1700:-1:1179656 1043:-1:9 1043:-1:4005 1042:-1:7 2950:16:-1 1114:8:-1 1114:8:-1 1114:8:-1 1700:-1:393221")
		got = got[:0]
		for rows.Next() {
			var i *int32
			var b *int64
			var s, y *int16
			var f *bool
			var m, v, n, h, u, p *string
			var d, q, z *time.Time
			if err := rows.Scan(&i, &b, &s, &y, &f, &m, &v, &n, &h, &u, &d, &q, &z, &p); err != nil {
				t.Fatal(err)
			}
			if i == nil {
				if b != nil || s != nil || f != nil || u != nil || z != nil {
					t.Error("not all are null")
				}
				continue
			}
			got = append(got, fmt.Sprintln(*i, *b, *s, *y, *f, *m, *v, *n, *h, *u, d.Equal(at), q.Equal(at), z.Equal(at), *p))
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
		want := "-5 1099511627776 -300 200 true -1.2500 ação é a   " + id + " true true true 0.5"
		tdsIs(t, strings.Join(got, ""), want+"\n"+want+"\n")
		n := 0
		if err := c.QueryRow(ctx, "SELECT COUNT(*) FROM t WHERE f = $1 AND u = $2", mode, true, strings.ToUpper(id)).Scan(&n); err != nil || n != 2 {
			t.Error(n, err)
		}
	}
	tdsRefused(t, db, 50000, "INSERT INTO t (v) VALUES (@p1)", "abcdef")
	tdsRefused(t, db, 50000, "INSERT INTO t (i) VALUES (@p1)", int64(1)<<31)
	tdsRefused(t, db, 50000, "INSERT INTO t (y) VALUES (@p1)", -1)
}

// What the client declares settles how a parameter is compared and stored.
func TestTDSParameters(t *testing.T) {
	_, db := freshTDS(t)
	tdsDo(t, db, "CREATE TABLE t (id INT PRIMARY KEY, name TEXT, day DATE, at DATETIME)")
	tdsDo(t, db, "INSERT INTO t VALUES (1, 'a', '2026-02-01', '2026-02-01 10:00:00'), (2, 'b', '2026-11-30', '2026-11-30 00:00:00'), (3, '10', NULL, NULL)")
	one := func(want, q string, args ...any) {
		t.Helper()
		tdsIs(t, ask(t, db, q, args...), want)
	}
	one("2", "SELECT id FROM t WHERE name = @name AND id > @least", sql.Named("least", 1), sql.Named("name", "b"))
	one("2", "SELECT id FROM t WHERE name = @NAME", sql.Named("unused", 5), sql.Named("Name", "b"), sql.Named("other", nil))
	one("2", "SELECT id FROM t WHERE day > @p1", mssql.DateTime1(time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC)))
	one("2", "SELECT id FROM t WHERE day > @p1", civil.Date{Year: 2026, Month: 2, Day: 1})
	one("2", "SELECT id FROM t WHERE day > @p1", "2026-02-01")
	one("1", "SELECT id FROM t WHERE name = @p1", mssql.VarChar("a"))
	one("3", "SELECT id FROM t WHERE name = @p1", mssql.NChar("10"))
	// A moment with its zone is compared as the moment that it is.
	// In version 8.0 of TDS this driver takes the server for an old one, and leaves the zone out.
	if overTLS == nil {
		one("1", "SELECT id FROM t WHERE at = @p1", time.Date(2026, 2, 1, 7, 0, 0, 0, time.FixedZone("", -3*3600)))
	}
	one("1", "SELECT id FROM t WHERE at = @p1", time.Date(2026, 2, 1, 10, 0, 0, 0, time.UTC))
	one("2026-02-01 07:00:00", "SELECT CAST(@p1 AS DATETIME)", time.Date(2026, 2, 1, 7, 0, 0, 0, time.FixedZone("", -3*3600)))
	one("<nil>", "SELECT @p1 + 1", nil)
	one("2|1.50|true", "SELECT @p1, CAST(@p2 AS DECIMAL(9,2)), 'true'", 2, 1.5)
	one("true", "SELECT @p1", true)
	one("\x01\x02", "SELECT @p1", []byte{1, 2})
	one("3", "SELECT COUNT(*) FROM t WHERE id IN (@p1, @p2, @p3)", 1, 2, 3)
	one("0", "SELECT COUNT(*) FROM t WHERE name = @p1", "' OR 1 = 1 --")

	back := 1
	if _, err := db.Exec("SET @p1 = @p1 + 41", sql.Named("p1", sql.Out{Dest: &back, In: true})); err != nil || back != 42 {
		t.Error(back, err)
	}
	tdsRefused(t, db, 137, "SELECT @nothing")
	tdsRefused(t, db, 2812, "my_procedure", 1)

	// By the handle of a prepared statement. It is given back in a parameter of OUTPUT.
	c, err := db.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	var h int64
	tdsDo(t, c, "sp_prepare", sql.Named("handle", sql.Out{Dest: &h}), sql.Named("params", "@id int, @n nvarchar(10)"), sql.Named("stmt", "SELECT name FROM t WHERE id = @id OR name = @n ORDER BY id"))
	tdsIs(t, ask(t, c, "sp_execute", h, 1, "b"), "a\nb")
	tdsIs(t, ask(t, c, "sp_execute", h, sql.Named("n", "10"), sql.Named("id", 2)), "b\n10")
	tdsRefused(t, c, 8178, "sp_execute", h, 1)
	tdsRefused(t, c, 8145, "sp_execute", h, sql.Named("x", 1))
	tdsDo(t, c, "sp_unprepare", h)
	tdsRefused(t, c, 8179, "sp_execute", h, 1, "b")
	tdsRefused(t, c, 102, "sp_prepare", sql.Named("handle", sql.Out{Dest: &h}), sql.Named("params", ""), sql.Named("stmt", "SELECT FROM WHERE"))
	var h2 int64
	r, err := c.QueryContext(ctx, "sp_prepexec", sql.Named("handle", sql.Out{Dest: &h2}), sql.Named("params", "@id int"), sql.Named("stmt", "SELECT name FROM t WHERE id = @id"), sql.Named("id", 3))
	if err != nil {
		t.Fatal(err)
	}
	for r.Next() {
	}
	if r.Close(); h2 == 0 || h2 == h {
		t.Error("handle", h2)
	}
	tdsIs(t, ask(t, c, "sp_execute", h2, 2), "b")
	tdsIs(t, ask(t, c, "sp_executesql", "SELECT @a + @b", "@a INT, @b INT", sql.Named("b", 2), sql.Named("a", 1)), "3")
	tdsIs(t, ask(t, c, "sp_executesql", "SELECT COUNT(*) FROM t"), "3")
	// The declaration counts, and not how the value came.
	tdsIs(t, ask(t, c, "sp_executesql", "SELECT @a, @b, LEN(@a)", "@a NVARCHAR(3), @b DECIMAL(5,1)", "abcdef", "2.5"), "abc|2.5|3")
	tdsRefused(t, c, 50000, "sp_executesql", "SELECT @a", "@a TINYINT", 256)
}

func TestTDSBatches(t *testing.T) {
	_, db := freshTDS(t)
	tdsDo(t, db, "SET NOCOUNT ON; SET XACT_ABORT ON SET ARITHABORT ON SET QUOTED_IDENTIFIER, ANSI_NULLS ON; SET LOCK_TIMEOUT 5000; SET TRANSACTION ISOLATION LEVEL READ UNCOMMITTED")
	tdsDo(t, db, "CREATE TABLE t (id INT PRIMARY KEY, n INT)")
	tdsIs(t, ask(t, db, "INSERT INTO t VALUES (1, 1), (2, 2); SELECT @@ROWCOUNT; UPDATE t SET n = 2; SELECT n FROM t ORDER BY id; SELECT @@ROWCOUNT, @@TRANCOUNT"), "2\n--\n2\n2\n--\n2|0")
	tdsIs(t, ask(t, db, "SELECT 1 SELECT 2 AS two"), "1\n--\n2")
	// All of it is read before any of it runs.
	tdsRefused(t, db, 102, "UPDATE t SET n = 100; SELECT FROM")
	tdsRefused(t, db, 102, "UPDATE t SET n = 100; DECLARE @a")
	// One that fails ends the batch, and the ones before it stay.
	tdsRefused(t, db, 2627, "UPDATE t SET n = 7 WHERE id = 1; INSERT INTO t VALUES (1, 1); UPDATE t SET n = 100")
	tdsIs(t, ask(t, db, "SELECT n FROM t ORDER BY id"), "7\n2")
	for _, q := range []string{"SET ROWCOUNT 5", "SET ANSI_NULLS OFF", "SET SOMETHING ON", "SET TRANSACTION ISOLATION LEVEL SERIALIZABLE", "SET TRANSACTION ISOLATION LEVEL SNAPSHOT", "SET IMPLICIT_TRANSACTIONS ON"} {
		tdsRefused(t, db, 102, q)
	}
	tdsRefused(t, db, 50000, "USE main")
	tdsDo(t, db, "USE x")
	tdsDo(t, db, "")
	tdsDo(t, db, "-- nothing")
	if n := tdsDo(t, db, "UPDATE t SET n = 0"); n != 2 {
		t.Errorf("%d rows", n)
	}
	if n := tdsDo(t, db, "DELETE FROM t WHERE id = 1"); n != 1 {
		t.Errorf("%d rows", n)
	}
}

func TestTDSTransactions(t *testing.T) {
	_, db := freshTDS(t)
	tdsDo(t, db, "CREATE TABLE t (id INT PRIMARY KEY, n INT)")
	tdsDo(t, db, "INSERT INTO t VALUES (1, 0), (2, 0)")
	sum := func(want string) { t.Helper(); tdsIs(t, ask(t, db, "SELECT SUM(n) FROM t"), want) }
	for i, keep := range []bool{true, false} {
		tx, err := db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
		if err != nil {
			t.Fatal(err)
		}
		tdsDo(t, tx, "UPDATE t SET n = @p1 WHERE id = 1", i+1)
		tdsIs(t, ask(t, tx, "SELECT n, @@TRANCOUNT FROM t WHERE id = 1"), map[bool]string{true: "1|1", false: "2|1"}[keep])
		sum(map[bool]string{true: "0", false: "1"}[keep])
		if keep {
			err = tx.Commit()
		} else {
			err = tx.Rollback()
		}
		if err != nil {
			t.Fatal(err)
		}
		sum("1")
	}
	for _, level := range []sql.IsolationLevel{sql.LevelSerializable, sql.LevelRepeatableRead, sql.LevelSnapshot} {
		if tx, err := db.BeginTx(ctx, &sql.TxOptions{Isolation: level}); number(err) != 50000 {
			t.Error(level, err)
			if err == nil {
				tx.Rollback()
			}
		}
	}
	c, err := db.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	tdsIs(t, ask(t, c, "BEGIN TRAN; BEGIN TRANSACTION named; UPDATE t SET n = 5 WHERE id = 1; COMMIT; SELECT @@TRANCOUNT"), "1")
	sum("1")
	tdsDo(t, c, "COMMIT TRANSACTION")
	sum("5")
	tdsDo(t, c, "BEGIN TRAN; BEGIN TRAN; UPDATE t SET n = 6 WHERE id = 1; ROLLBACK")
	tdsIs(t, ask(t, c, "SELECT @@TRANCOUNT, SUM(n) FROM t"), "0|5")
	tdsRefused(t, c, 3902, "COMMIT")
	tdsRefused(t, c, 3903, "ROLLBACK")

	// What fails leaves the transaction as it was.
	tdsDo(t, c, "BEGIN TRAN; UPDATE t SET n = 9 WHERE id = 1")
	tdsRefused(t, c, 208, "SELECT * FROM nowhere")
	tdsIs(t, ask(t, c, "SELECT n, @@TRANCOUNT FROM t WHERE id = 1"), "9|1")
	tdsRefused(t, c, 2627, "INSERT INTO t VALUES (3, 1), (1, 1)")
	tdsIs(t, ask(t, c, "SELECT COUNT(*), SUM(n), @@TRANCOUNT FROM t"), "2|9|1")
	tdsDo(t, c, "ROLLBACK")
	sum("5")
	// With XACT_ABORT any error ends it.
	tdsDo(t, c, "SET XACT_ABORT ON")
	tdsDo(t, c, "BEGIN TRAN; UPDATE t SET n = 9 WHERE id = 1")
	tdsRefused(t, c, 2627, "INSERT INTO t VALUES (1, 1)")
	tdsIs(t, ask(t, c, "SELECT @@TRANCOUNT, n FROM t WHERE id = 1"), "0|5")

	// What waits for a lock, and two that wait for each other.
	d, err := db.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	tdsDo(t, c, "SET XACT_ABORT OFF; BEGIN TRAN; UPDATE t SET n = 1 WHERE id = 1")
	tdsDo(t, d, "SET LOCK_TIMEOUT 100")
	began := time.Now()
	tdsRefused(t, d, 1222, "UPDATE t SET n = 2 WHERE id = 1")
	if took := time.Since(began); took < 100*time.Millisecond || took > time.Second {
		t.Error("it waited", took)
	}
	tdsDo(t, d, "SET LOCK_TIMEOUT -1; BEGIN TRAN; UPDATE t SET n = 2 WHERE id = 2")
	errs := make(chan error, 2)
	go func() { _, err := c.ExecContext(ctx, "UPDATE t SET n = 1 WHERE id = 2"); errs <- err }()
	go func() { _, err := d.ExecContext(ctx, "UPDATE t SET n = 2 WHERE id = 1"); errs <- err }()
	a, b := <-errs, <-errs
	if a == nil {
		a, b = b, a
	}
	if number(a) != 1205 || b != nil {
		t.Error(a, b)
	}
	counts := ask(t, c, "SELECT @@TRANCOUNT") + ask(t, d, "SELECT @@TRANCOUNT")
	if counts != "01" && counts != "10" {
		t.Error("transactions:", counts)
	}
}

func TestTDSErrors(t *testing.T) {
	_, db := freshTDS(t)
	db.SetMaxOpenConns(1)
	tdsDo(t, db, "CREATE TABLE t (id INT PRIMARY KEY, n INT, m TEXT)")
	tdsDo(t, db, "CREATE UNIQUE INDEX by_n ON t (n)")
	tdsDo(t, db, "INSERT INTO t VALUES (1, 1, 'a')")
	spid := ask(t, db, "SELECT @@SPID")
	for q, want := range map[string]int32{
		"SELEC 1":                                  2812,
		"SELECT * FROM":                            102,
		"SELECT * FROM nowhere":                    208,
		"SELECT nothing FROM t":                    207,
		"INSERT INTO t VALUES (1, 2, '')":          2627,
		"INSERT INTO t VALUES (2, 1, '')":          2601,
		"SELECT 1 / 0":                             8134,
		"BEGIN TRAN; CREATE TABLE z (id INT)":      50000,
		"SELECT CAST('x' AS INT) FROM t":           50000,
		"SELECT CAST('1700-01-01' AS DATETIME)":    242,
		"SELECT id FROM t WHERE m = 'a' AND m = 1": 50000,
	} {
		_, err := tryAsk(db, q)
		if number(err) != want {
			t.Errorf("%s: %v, and not %d", q, err, want)
		}
	}
	// None of them ended the connection.
	tdsIs(t, ask(t, db, "SELECT @@SPID"), spid)
}

func TestTDSLogin(t *testing.T) {
	s, _ := freshTDS(t)
	for more, want := range map[string]string{
		"database=x&encrypt=disable": "", "database=x": "", "database=x&encrypt=false": "", "database=X&encrypt=false&TrustServerCertificate=true": "",
		"encrypt=disable": "", "database=x&encrypt=disable&packet+size=512": "", "database=x&encrypt=disable&packet+size=32767": "",
		"database=nowhere&encrypt=disable": "nowhere", "database=x&encrypt=true": "encrypt", "database=x&encrypt=strict": "handshake failure",
	} {
		db, err := sql.Open("sqlserver", "sqlserver://any:one@"+s.tds+"?"+more+"&dial+timeout=3")
		if err != nil {
			t.Fatal(err)
		}
		err = db.Ping()
		if (err == nil) != (want == "") || err != nil && !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %v", more, err)
		}
		db.Close()
	}
	db, _ := sql.Open("sqlserver", "sqlserver://any:one@"+s.tds+"?database=nowhere&encrypt=disable")
	defer db.Close()
	if err := db.Ping(); number(err) != 4060 {
		t.Error(err)
	}
}

// A connection that goes back to the pool is as a new one.
func TestTDSReset(t *testing.T) {
	_, db := freshTDS(t)
	tdsDo(t, db, "CREATE TABLE t (id INT PRIMARY KEY, n INT)")
	tdsDo(t, db, "INSERT INTO t VALUES (1, 0)")
	db.SetMaxOpenConns(1)
	spid := ask(t, db, "SELECT @@SPID")
	tdsDo(t, db, "SET NOCOUNT ON; SET XACT_ABORT ON; SET LOCK_TIMEOUT 77; BEGIN TRAN; UPDATE t SET n = 1")
	tdsIs(t, ask(t, db, "SELECT @@SPID, @@TRANCOUNT, @@LOCK_TIMEOUT, n FROM t"), spid+"|0|-1|0")
	if n := tdsDo(t, db, "UPDATE t SET n = 2"); n != 1 {
		t.Error("it kept NOCOUNT:", n)
	}
	tdsRefused(t, db, 2627, "BEGIN TRAN; INSERT INTO t VALUES (1, 1)")
	tdsIs(t, ask(t, db, "SELECT @@SPID, @@TRANCOUNT, n FROM t"), spid+"|0|2")
}

func TestTDSCancel(t *testing.T) {
	s, db := freshTDS(t)
	fillBig(t, s.pool(t, 1))
	db.SetMaxOpenConns(2)
	c, err := db.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	spid := ask(t, c, "SELECT @@SPID")
	stop := func(q string, after time.Duration) {
		t.Helper()
		// At a deadline this driver drops the connection by itself, but not when it is cancelled.
		with, end := context.WithCancel(ctx)
		defer time.AfterFunc(after, end).Stop()
		began := time.Now()
		rows, err := c.QueryContext(with, q)
		if err == nil {
			for rows.Next() {
			}
			err = rows.Err()
			rows.Close()
		}
		if took := time.Since(began); !errors.Is(err, context.Canceled) || took > after+time.Second {
			t.Errorf("%.60s: %v after %v", q, err, took)
		}
		// The same connection goes on.
		tdsIs(t, ask(t, c, "SELECT @@SPID, @@TRANCOUNT"), spid+"|0")
	}
	for _, after := range []time.Duration{300 * time.Millisecond, 20 * time.Millisecond, 700 * time.Microsecond} {
		stop(slow, after)
		stop("SELECT a.id, a.n FROM big a JOIN big b ON a.id + b.id < 1000000", after)
	}
	// Who waits for a lock.
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	tdsDo(t, tx, "UPDATE big SET n = -1 WHERE id = 1")
	stop("UPDATE big SET n = -2 WHERE id = 1", 200*time.Millisecond)
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	tdsIs(t, ask(t, c, "SELECT n FROM big WHERE id = 1"), "-1")

	// Without the rest of the rows, and then the connection is good for another.
	for range 20 {
		rows, err := c.QueryContext(ctx, "SELECT id, n FROM big")
		if err != nil {
			t.Fatal(err)
		}
		rows.Next()
		rows.Close()
		tdsIs(t, ask(t, c, "SELECT @@SPID"), spid)
	}

	// Who leaves without a word stops too, which its lock shows.
	gone, _ := net.Dial("tcp", s.tds)
	tdsHello(t, gone)
	gone.Write(tdsBatch("BEGIN TRAN; UPDATE big SET n = 5 WHERE id = 2; " + slow))
	time.Sleep(200 * time.Millisecond)
	gone.Close()
	tdsDo(t, c, "SET LOCK_TIMEOUT 2000")
	tdsDo(t, c, "UPDATE big SET n = 6 WHERE id = 2")
}

func TestTDSManyConnections(t *testing.T) {
	s, db := freshTDS(t)
	tdsDo(t, db, "CREATE TABLE t (id INT PRIMARY KEY, n INT)")
	for i := range 100 {
		tdsDo(t, db, "INSERT INTO t VALUES (@p1, 0)", i)
	}
	db.SetMaxOpenConns(100)
	db.SetMaxIdleConns(100)
	conns := []*sql.Conn{}
	for range 100 {
		c, err := db.Conn(ctx)
		if err != nil {
			t.Fatal(err)
		}
		conns = append(conns, c)
	}
	var all sync.WaitGroup
	for i, c := range conns {
		all.Add(1)
		go func() {
			defer all.Done()
			for n := range 20 {
				if _, err := c.ExecContext(ctx, "UPDATE t SET n = @p1 WHERE id = @p2", n+1, i); err != nil {
					t.Error(err)
				}
				if got, err := tryAsk(c, "SELECT @p1 + @p1", i); err != nil || got != fmt.Sprint(2*i) {
					t.Error(got, err)
				}
			}
		}()
	}
	all.Wait()
	tdsIs(t, ask(t, conns[0], "SELECT SUM(n) FROM t"), "2000")
	// The others are as many as there are, and the ones over are told.
	other := s.tdsDB(t, "")
	var err error
	for range 5 {
		var c *sql.Conn
		if c, err = other.Conn(ctx); err != nil {
			break
		}
		defer c.Close()
	}
	if number(err) != 17809 {
		t.Error(err)
	}
	// The clients of Postgres are apart.
	s.on(t, "x")
	for _, c := range conns {
		c.Close()
	}
}

func TestTDSManyRows(t *testing.T) {
	s, db := freshTDS(t)
	tdsDo(t, db, "CREATE TABLE t (id INT PRIMARY KEY, name TEXT, n DECIMAL(9,2))")
	for i := range 50 {
		rows := []string{}
		for j := range 1000 {
			k := i*1000 + j
			rows = append(rows, fmt.Sprintf("(%d, %s, %d.5)", k, map[bool]string{true: "NULL", false: fmt.Sprintf("'%s%d'", strings.Repeat("é", k%70), k)}[k%7 == 0], k))
		}
		tdsDo(t, db, "INSERT INTO t VALUES "+strings.Join(rows, ", "))
	}
	for _, size := range []string{"512", "4096", "32767"} {
		for range 2 {
			rows, err := s.tdsDB(t, "&packet+size="+size).Query("SELECT id, name, n FROM t ORDER BY id")
			if err != nil {
				t.Fatal(err)
			}
			n := 0
			for ; rows.Next(); n++ {
				var id int
				var name *string
				var x string
				if err := rows.Scan(&id, &name, &x); err != nil {
					t.Fatal(err)
				}
				if id != n || (name == nil) != (n%7 == 0) || name != nil && *name != fmt.Sprintf("%s%d", strings.Repeat("é", n%70), n) || x != fmt.Sprintf("%d.50", n) {
					t.Fatal(n, id, name, x)
				}
			}
			if rows.Err() != nil || n != 50000 {
				t.Fatal(n, rows.Err())
			}
		}
	}
}

// A node that follows passes its clients to the one that leads.
func TestTDSThroughFollower(t *testing.T) {
	a := start(t, t.TempDir(), "--tds", "0")
	exec1(t, a, "main", "CREATE DATABASE x")
	b := start(t, filepath.Join(t.TempDir(), "b"), "--join", tokenOf(t, a.folder), "--tds", "0")
	inSync(t, a)
	db := b.tdsDB(t, "")
	tdsDo(t, db, "CREATE TABLE t (id INT PRIMARY KEY, name TEXT)")
	long := strings.Repeat("x", 4000)
	tdsDo(t, db, "INSERT INTO t VALUES (1, @p1)", long)
	tdsIs(t, ask(t, db, "SELECT name FROM t"), long)
	// One whose leader has no such port says so.
	a.cmd.Process.Kill()
	a.cmd.Wait()
	start(t, a.folder)
	c := b.tdsDB(t, "")
	if err := c.Ping(); number(err) != 40613 || !strings.Contains(err.Error(), "--tds") {
		t.Error(err)
	}
}

func packet(kind, status byte, body []byte) []byte {
	out := []byte{kind, status, 0, 0, 0, 0, 1, 0}
	binary.BigEndian.PutUint16(out[2:], uint16(len(body)+8))
	return append(out, body...)
}

func utf16le(s string) (out []byte) {
	for _, c := range s {
		out = binary.LittleEndian.AppendUint16(out, uint16(c))
	}
	return
}

var tdsHeaders = []byte{22, 0, 0, 0, 18, 0, 0, 0, 2, 0, 0, 0, 0, 0, 0, 0, 0, 0, 1, 0, 0, 0}

func tdsBatch(text string) []byte {
	return packet(1, 1, append(slices.Clone(tdsHeaders), utf16le(text)...))
}

func tdsPrelogin() []byte {
	return packet(18, 1, []byte{0, 0, 11, 0, 6, 1, 0, 17, 0, 1, 0xFF, 15, 0, 0, 0, 0, 0, 2})
}

func tdsLogin(database string) []byte {
	b := make([]byte, 94)
	binary.LittleEndian.PutUint32(b[4:], 0x74000004)
	binary.LittleEndian.PutUint32(b[8:], 4096)
	for at := 36; at < 94; at += 4 {
		if at == 72 {
			at += 6
		}
		if at < 92 {
			binary.LittleEndian.PutUint16(b[at:], 94)
		}
	}
	binary.LittleEndian.PutUint16(b[68:], 94)
	binary.LittleEndian.PutUint16(b[70:], uint16(len(database)))
	b = append(b, utf16le(database)...)
	binary.LittleEndian.PutUint32(b, uint32(len(b)))
	return packet(16, 1, b)
}

// answer reads the packets of one message.
func tdsAnswer(c net.Conn) ([]byte, error) {
	out := []byte{}
	for {
		head := make([]byte, 8)
		if _, err := io.ReadFull(c, head); err != nil {
			return out, err
		}
		body := make([]byte, int(binary.BigEndian.Uint16(head[2:]))-8)
		if _, err := io.ReadFull(c, body); err != nil {
			return out, err
		}
		out = append(out, body...)
		if head[1]&1 != 0 {
			return out, nil
		}
	}
}

func tdsHello(t *testing.T, c net.Conn) {
	t.Helper()
	for _, m := range [][]byte{tdsPrelogin(), tdsLogin("x")} {
		c.Write(m)
		if _, err := tdsAnswer(c); err != nil {
			t.Fatal(err)
		}
	}
}

// What makes no sense ends its connection and nothing else.
func TestTDSBrokenPackets(t *testing.T) {
	s, db := freshTDS(t)
	tdsDo(t, db, "CREATE TABLE t (id INT PRIMARY KEY, n INT)")
	call := slices.Clone(tdsHeaders)
	call = append(call, 0xFF, 0xFF, 10, 0, 0, 0)
	text := func(s string) {
		call = append(call, 0, 0, 0xE7, 200, 0, 9, 4, 0xD0, 0, 0x34)
		call = binary.LittleEndian.AppendUint16(call, uint16(2*len(s)))
		call = append(call, utf16le(s)...)
	}
	text("SELECT @a, @b")
	text("@a INT, @b DECIMAL(9,2)")
	call = append(append(append(call, 2), utf16le("@a")...), 0, 0x26, 4, 4, 7, 0, 0, 0)
	call = append(append(append(call, 2), utf16le("@b")...), 0, 0x6A, 5, 9, 2, 5, 1, 150, 0, 0, 0)
	good := [][]byte{tdsPrelogin(), tdsLogin("x"), tdsBatch("SELECT 1; SELECT id FROM t"), packet(3, 1, call), packet(14, 1, append(slices.Clone(tdsHeaders), 5, 0, 2, 0)), packet(6, 1, nil)}
	c, err := net.Dial("tcp", s.tds)
	if err != nil {
		t.Fatal(err)
	}
	for i, m := range good {
		c.Write(m)
		if b, err := tdsAnswer(c); err != nil || slices.Contains(b, 0xAA) {
			t.Fatalf("message %d: %x %v", i, b, err)
		}
	}
	c.Close()
	seed := time.Now().UnixNano()
	var all sync.WaitGroup
	for g := range 8 {
		all.Add(1)
		go func() {
			defer all.Done()
			r := rand.New(rand.NewSource(seed + int64(g)))
			for range 400 {
				c, err := net.Dial("tcp", s.tds)
				if err != nil {
					t.Error(err, "seed", seed)
					return
				}
				bad := r.Intn(len(good))
				for i, m := range good[:bad+1] {
					m = slices.Clone(m)
					if i == bad {
						for range 1 + r.Intn(3) {
							m[r.Intn(len(m))] = byte([]int{0, 1, 0x7F, 0x80, 0xFF, r.Intn(256)}[r.Intn(6)])
						}
						if r.Intn(4) == 0 {
							m = m[:r.Intn(len(m))]
						}
					}
					c.Write(m)
					c.SetReadDeadline(time.Now().Add(map[bool]time.Duration{true: 30 * time.Millisecond, false: 5 * time.Second}[i == bad]))
					tdsAnswer(c)
				}
				c.Close()
			}
		}()
	}
	all.Wait()
	if got, err := tryAsk(db, "SELECT COUNT(*) FROM t"); err != nil || got != "0" {
		t.Error(got, err, "seed", seed)
	}
}
