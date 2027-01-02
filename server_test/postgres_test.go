package server

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"
)

// What only the protocol of Postgres has. All of this file goes away with it.

func (s *server) pgDSN() string { return "postgres://x@" + s.addr + "/x?sslmode=prefer" }

func pgOn(t *testing.T, s *server, database string) *pgx.Conn {
	t.Helper()
	c, err := pgx.Connect(ctx, strings.Replace(s.pgDSN(), "/x?", "/"+database+"?", 1))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close(ctx) })
	return c
}

func pgPool(t *testing.T, s *server, n int) *pgxpool.Pool {
	t.Helper()
	p, err := pgxpool.New(ctx, fmt.Sprintf("%s&pool_max_conns=%d", s.pgDSN(), n))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(p.Close)
	return p
}

func pgMust(t *testing.T, p *pgxpool.Pool, q string, args ...any) pgconn.CommandTag {
	t.Helper()
	tag, err := p.Exec(ctx, q, args...)
	if err != nil {
		t.Fatalf("%s: %v", q, err)
	}
	return tag
}

func pgRun(t *testing.T, c *pgx.Conn, q string) {
	t.Helper()
	if _, err := c.Exec(ctx, q); err != nil {
		t.Fatalf("%s: %v", q, err)
	}
}

func pgCode(err error) string {
	var e *pgconn.PgError
	if errors.As(err, &e) {
		return e.Code
	}
	return fmt.Sprint(err)
}

func sameNumber(a, b string) bool {
	x, ok := new(big.Rat).SetString(a)
	y, ok2 := new(big.Rat).SetString(b)
	return ok && ok2 && x.Cmp(y) == 0
}

// Every value must come back the same in both formats and both protocols.
func TestPostgresTypes(t *testing.T) {
	s := fresh(t)
	p := pgPool(t, s, 2)
	pgMust(t, p, "CREATE TABLE t (id BIGINT, name TEXT, day DATE, amount DECIMAL(18,3))")
	values := []string{"0.000", "12.500", "-0.001", "10000.000", "99999999.999", "-123456789012345.678", "0.100", "20000.050", "1.000"}
	days := []string{"1970-01-01", "2000-01-01", "1999-12-31", "2026-12-31", "2000-02-29", "1950-06-15", "2100-03-01", "2026-01-01", "2024-02-29"}
	for i, v := range values {
		day, _ := time.Parse(time.DateOnly, days[i])
		// The decimal goes in binary, as pgx prefers for a number, or in text.
		var n any = v
		if i%2 == 0 {
			var num = new(pgtype.Numeric)
			if err := num.Scan(v); err != nil {
				t.Fatal(err)
			}
			n = num
		}
		if tag := pgMust(t, p, "INSERT INTO t VALUES ($1, $2, $3, $4)", -i, "çãé '"+v, day, n); tag.RowsAffected() != 1 {
			t.Fatal(tag)
		}
	}
	pgMust(t, p, "INSERT INTO t (id) VALUES ($1)", int64(-1<<63))
	modes := []pgx.QueryExecMode{pgx.QueryExecModeCacheStatement, pgx.QueryExecModeDescribeExec, pgx.QueryExecModeExec, pgx.QueryExecModeSimpleProtocol}
	for _, m := range modes {
		for i, v := range values {
			var id int64
			var name, text string
			var day time.Time
			if err := p.QueryRow(ctx, fmt.Sprintf("SELECT id, name, day, amount FROM t WHERE id = %d", -i), m).Scan(&id, &name, &day, &text); err != nil {
				t.Fatalf("%v %s: %v", m, v, err)
			}
			if id != int64(-i) || name != "çãé '"+v || day.Format(time.DateOnly) != days[i] || !sameNumber(text, v) {
				t.Errorf("%v: got %d %q %s %s, want %s %s", m, id, name, day, text, days[i], v)
			}
		}
		var name, amount *string
		var day *time.Time
		if err := p.QueryRow(ctx, "SELECT name, day, amount FROM t WHERE id = -9223372036854775808", m).Scan(&name, &day, &amount); err != nil || name != nil || day != nil || amount != nil {
			t.Errorf("%v: NULLs came as %v %v %v, %v", m, name, day, amount, err)
		}
	}
	var n int64
	day, _ := time.Parse(time.DateOnly, "2000-01-01")
	if err := p.QueryRow(ctx, "SELECT COUNT(*) FROM t WHERE day >= $2 AND id IN ($1, -3, $3) AND day >= $2", -1, day, -4).Scan(&n); err != nil || n != 3 {
		t.Errorf("repeated parameter: %d %v", n, err)
	}
}

// The rows come as the client was told when it prepared the statement, whatever the parameters are
// and also when a view is another one, or it is an error.
func TestPostgresPreparedTypes(t *testing.T) {
	s := fresh(t)
	c := pgOn(t, s, "main")
	for _, x := range []struct {
		q    string
		v    any
		want string
	}{
		{"SELECT 1 UNION ALL SELECT $1", "7", "[1] [7]"}, {"SELECT $1 UNION ALL SELECT 1", "7", "[7] [1]"}, {"SELECT 1 UNION ALL SELECT $1", "3000000000", "42000"},
		{"SELECT 1 + $1", int64(3000000000), "[3000000001]"}, {"SELECT COALESCE($1, 1)", nil, "[1]"}, {"SELECT NULL UNION ALL SELECT $1", "x", "42000"},
	} {
		got := []string{}
		rows, err := c.Query(ctx, x.q, x.v)
		if err == nil {
			for rows.Next() {
				v, err := rows.Values()
				if err != nil {
					t.Errorf("%s: %v", x.q, err)
				}
				got = append(got, fmt.Sprint(v))
			}
			err = rows.Err()
		}
		if err != nil {
			got = []string{pgCode(err)}
		}
		if strings.Join(got, " ") != x.want {
			t.Errorf("%s with %v: %v", x.q, x.v, got)
		}
	}
	pgRun(t, c, "CREATE VIEW seen AS SELECT 1 AS v")
	if _, err := c.Prepare(ctx, "p", "SELECT v FROM seen"); err != nil {
		t.Fatal(err)
	}
	pgRun(t, c, "DROP VIEW seen")
	pgRun(t, c, "CREATE VIEW seen AS SELECT 'abcd' AS v")
	var v any
	if err := c.QueryRow(ctx, "p").Scan(&v); pgCode(err) != "42000" {
		t.Errorf("%v %v", v, err)
	}
}

// Broken or hostile bytes end that connection, never the server.
func TestPostgresBrokenBytes(t *testing.T) {
	s := fresh(t)
	hello := binary.BigEndian.AppendUint32(nil, 9)
	hello = append(binary.BigEndian.AppendUint32(hello, 196608), 0)
	msg := func(kind byte, body string) []byte {
		return append(binary.BigEndian.AppendUint32([]byte{kind}, uint32(len(body)+4)), body...)
	}
	with := func(parts ...[]byte) []byte {
		out := append([]byte(nil), hello...)
		for _, p := range parts {
			out = append(out, p...)
		}
		return out
	}
	cases := map[string][]byte{
		"http":           []byte("GET / HTTP/1.1\r\n\r\n"),
		"tiny size":      {0, 0, 0, 3},
		"huge message":   with([]byte{'Q', 0xff, 0xff, 0xff, 0xff}),
		"size zero":      with([]byte{'Q', 0, 0, 0, 0}),
		"no final zero":  with(msg('Q', "SELECT")),
		"bad utf-8":      with(msg('Q', "\xff\xfe\x00")),
		"unknown":        with(msg('z', "")),
		"short parse":    with(msg('P', "\x00SELECT * FROM sys_tables\x00\x00\x05")),
		"bad bind count": with(msg('P', "\x00SELECT * FROM sys_tables\x00\x00\x00"), msg('B', "\x00\x00\x00\x00\xff\xff")),
		"bad numeric":    with(msg('P', "\x00SELECT * FROM sys_tables WHERE first_page = $1\x00\x00\x01\x00\x00\x06\xa4"), msg('B', "\x00\x00\x00\x01\x00\x01\x00\x01\x00\x00\x00\x08\xff\xff\x7f\xff\x00\x00\xff\xff\x00\x00")),
		"bad formats":    with(msg('P', "\x00SELECT * FROM sys_tables\x00\x00\x00"), msg('B', "\x00\x00\x00\x00\x00\x00\x00\x07\x00\x01\x00\x01\x00\x01\x00\x01\x00\x01\x00\x01\x00\x01"), msg('E', "\x00\x00\x00\x00\x00")),
	}
	for name, bytes := range cases {
		c, err := net.Dial("tcp", s.addr)
		if err != nil {
			t.Fatal(name, err)
		}
		c.SetDeadline(time.Now().Add(5 * time.Second))
		c.Write(bytes)
		c.(*net.TCPConn).CloseWrite()
		if _, err := io.ReadAll(c); err != nil && !strings.Contains(err.Error(), "reset") {
			t.Errorf("%s: %v", name, err)
		}
		c.Close()
		if err := pgPool(t, s, 1).Ping(ctx); err != nil {
			t.Fatalf("server gone after %q: %v", name, err)
		}
	}
}

// The client says the type of a parameter, in text or in binary, and that is what it is compared as.
func TestPostgresQueryParameterTypes(t *testing.T) {
	s := fresh(t)
	c := pgOn(t, s, "x")
	pgRun(t, c, "CREATE TABLE note (id INT, day DATE, code TEXT)")
	pgRun(t, c, "INSERT INTO note VALUES (1, '2026-03-10', '20260310'), (2, '2026-03-11', '5')")
	const day = "FORMAT(day, 'yyyyMMdd') = $1"
	binary := string(binary.BigEndian.AppendUint32(nil, 9565)) // days since 2000
	for _, x := range []struct {
		where, value string
		oid          uint32
		format       int16
		want         string
	}{
		{day, "2026-03-10", 1082, 0, "1"},
		{day, binary, 1082, 1, "1"},
		{day, "2026-03-10 00:00:00", 1114, 0, "1"},
		{day, "2026-03-10 00:00:00Z", 1184, 0, "1"},
		{day, "2026-03-10 00:00:00-03", 1184, 0, "the time zone of 2026-03-10 00:00:00-03"},
		{day, "2026-03-10", 25, 0, ""},
		{day, "tomorrow", 1082, 0, "the parameter tomorrow"},
		{"id = 2 AND code = $1", "5.0", 1700, 0, "2"},
		{"code = $1", "5", 1700, 0, "2"},
		{"id = 2 AND code = $1", "5", 20, 0, "2"},
		{"id = 2 AND code = $1", "5.0", 25, 0, ""},
		{"CASE WHEN id = 2 THEN $1 ELSE FORMAT(day, 'yyyyMMdd') END = '20260310'", "2026-03-10", 1082, 0, "1;2"},
	} {
		r := c.PgConn().ExecParams(ctx, "SELECT id FROM note WHERE "+x.where+" ORDER BY id", [][]byte{[]byte(x.value)}, []uint32{x.oid}, []int16{x.format}, nil).Read()
		var ids []string
		for _, row := range r.Rows {
			ids = append(ids, string(row[0]))
		}
		got := strings.Join(ids, ";")
		if r.Err != nil {
			got = r.Err.Error()
		}
		if got != x.want && (r.Err == nil || !strings.Contains(got, x.want) || x.want == "") {
			t.Errorf("%s with %q of type %d: %s, and not %q", x.where, x.value, x.oid, got, x.want)
		}
	}
	r := c.PgConn().ExecParams(ctx, "SELECT COALESCE(code, $1) FROM note WHERE id = 1", [][]byte{[]byte("2026-03-10")}, []uint32{1082}, nil, nil).Read()
	if r.Err != nil || r.FieldDescriptions[0].DataTypeOID != 1082 || string(r.Rows[0][0]) != "2026-03-10" {
		t.Errorf("%v %v", r, r.Err)
	}
}

// A client stops what it runs from another connection, which needs the secret of its own.
func TestPostgresCancel(t *testing.T) {
	s := fresh(t)
	fillBig(t, s.pool(t, 1))
	c := pgOn(t, s, "x")
	for _, q := range []string{slow, "SELECT a.id FROM big a JOIN big b ON a.id + b.id < a.n ORDER BY a.id"} {
		done := make(chan error, 1)
		go func() { _, err := c.Exec(ctx, q); done <- err }()
		time.Sleep(200 * time.Millisecond)
		// With another secret nothing happens.
		other := pgOn(t, s, "x")
		if err := other.PgConn().CancelRequest(ctx); err != nil {
			t.Fatal(err)
		}
		select {
		case err := <-done:
			t.Fatal("it ended by itself:", err)
		case <-time.After(300 * time.Millisecond):
		}
		began := time.Now()
		if err := c.PgConn().CancelRequest(ctx); err != nil {
			t.Fatal(err)
		}
		if err := <-done; pgCode(err) != "57014" || time.Since(began) > time.Second {
			t.Fatal(err, time.Since(began))
		}
	}
	// A late one does nothing, and the connection goes on.
	if err := c.PgConn().CancelRequest(ctx); err != nil {
		t.Fatal(err)
	}
	var n int
	if err := c.QueryRow(ctx, "SELECT COUNT(*) FROM big").Scan(&n); err != nil || n != 40000 {
		t.Fatal(n, err)
	}
}

// The same procedures, for the clients of Postgres.
func TestPostgresProceduresCall(t *testing.T) {
	s, db := freshTDS(t)
	c := pgOn(t, s, "x")
	do := func(q string, args ...any) {
		t.Helper()
		if _, err := c.Exec(ctx, q, args...); err != nil {
			t.Fatal(q, err)
		}
	}
	refused := func(want, q string, args ...any) {
		t.Helper()
		if _, err := c.Exec(ctx, q, args...); pgCode(err) != want {
			t.Errorf("%s: %v, and not %s", q, err, want)
		}
	}
	do("CREATE TABLE sale (id INT PRIMARY KEY, qty INT)")
	do("CREATE PROCEDURE add_sale @id INT, @qty INT = 1, @count INT OUTPUT, @name VARCHAR(20) OUTPUT AS BEGIN TRAN; INSERT INTO sale VALUES (@id, @qty); PRINT 'x'; COMMIT; SELECT @count = COUNT(*) FROM sale; SET @name = 'sale ' + CAST(@id AS VARCHAR(9))")
	var n int
	var name string
	if err := c.QueryRow(ctx, "CALL add_sale($1, $2, NULL, NULL)", 7, 3).Scan(&n, &name); err != nil || n != 1 || name != "sale 7" {
		t.Errorf("%d %q %v", n, name, err)
	}
	refused("23505", "CALL add_sale(7, 1, NULL, NULL)")
	refused("42883", "CALL add_sale(7)")
	refused("42883", "CALL nothing(7)")
	tdsIs(t, ask(t, db, "DECLARE @n INT, @s VARCHAR(9); EXEC add_sale 8, DEFAULT, @n OUTPUT, @s OUTPUT; SELECT @n, @s"), "2|sale 8")
	// Inside a transaction it is part of it.
	do("BEGIN")
	do("CALL add_sale(9, 1, NULL, NULL)")
	do("ROLLBACK")
	tdsIs(t, ask(t, db, "SELECT COUNT(*) FROM sale"), "2")
	do("CREATE OR REPLACE PROCEDURE ends AS ROLLBACK")
	do("BEGIN")
	do("INSERT INTO sale VALUES (10, 1)")
	refused("42000", "CALL ends()")
	refused("25P02", "SELECT 1")
	do("ROLLBACK")
	do("CREATE PROCEDURE raises AS THROW 50007, 'no more', 1")
	refused("P0001", "CALL raises()")
	do("CREATE PROCEDURE answers AS SELECT 1")
	refused("P0001", "CALL answers()")
	tdsIs(t, ask(t, db, "EXEC answers; SELECT COUNT(*) FROM sale"), "1\n--\n2")
	do("BEGIN")
	refused("25001", "CREATE PROCEDURE z AS SELECT 1")
	do("ROLLBACK")
	do("DROP PROCEDURE ends")
	do("DROP PROCEDURE IF EXISTS ends")
	refused("42883", "DROP PROCEDURE ends")
}

// Each column is announced as it was declared.
func TestPostgresDeclaredTypes(t *testing.T) {
	c := pgOn(t, fresh(t), "x")
	pgRun(t, c, "CREATE TABLE t (i INT, b BIGINT, s SMALLINT, y TINYINT, f BIT, m MONEY, v VARCHAR(5), n NVARCHAR(4001), h CHAR(3), u UNIQUEIDENTIFIER, d DATETIME2, q SMALLDATETIME, z TIMESTAMP, p NUMERIC(6,1))")
	id, at, got := "3f2504e0-4f89-11d3-9a0c-0305e82c3301", time.Date(2026, 12, 31, 10, 20, 0, 0, time.UTC), []string{}
	if _, err := c.Exec(ctx, "INSERT INTO t VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $11, $11, $12)", -5, int64(1)<<40, -300, 200, true, "-1.25", "ação", "é", "a", id, at, "0.5"); err != nil {
		t.Fatal(err)
	}
	pgRun(t, c, "INSERT INTO t (i) VALUES (NULL)")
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
		tdsIs(t, strings.Join(got, ""), want+"\n")
		n := 0
		if err := c.QueryRow(ctx, "SELECT COUNT(*) FROM t WHERE f = $1 AND u = $2", mode, true, strings.ToUpper(id)).Scan(&n); err != nil || n != 1 {
			t.Error(n, err)
		}
	}
}
