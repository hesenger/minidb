// Package server tests the real Firecrest binary through pgx, the way an application uses it.
//
//	blood build -o firecrest && cd server_test && go test -race -count=1 ./...
package server

import (
	"bufio"
	"context"
	"database/sql"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	_ "github.com/jackc/pgx/v5/stdlib"
)

var ctx = context.Background()

type server struct {
	addr, folder string
	// tds is the address for clients of SQL Server, when it was started with --tds.
	tds  string
	cmd  *exec.Cmd
	said *said
}

func start(t *testing.T, folder string, args ...string) *server {
	t.Helper()
	return startWith(t, "../firecrest", folder, args...)
}

func startWith(t *testing.T, program, folder string, args ...string) *server {
	t.Helper()
	return startCommand(t, folder, exec.Command(program, append([]string{folder, "0"}, args...)...))
}

func startAt(t *testing.T, folder, port string) *server {
	t.Helper()
	return startCommand(t, folder, exec.Command("../firecrest", folder, port))
}

func startCommand(t *testing.T, folder string, cmd *exec.Cmd) *server {
	t.Helper()
	errs, err := cmd.StderrPipe()
	if err != nil {
		t.Fatal(err)
	}
	if cmd.SysProcAttr, err = family(); err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cmd.Process.Kill(); cmd.Wait() })
	r := bufio.NewReader(errs)
	line, err := r.ReadString('\n')
	addr, ok := strings.CutPrefix(strings.TrimSpace(line), "listening on ")
	if err != nil || !ok {
		t.Fatalf("server did not start: %q %v", line, err)
	}
	s := &server{addr: addr, folder: folder, cmd: cmd, said: &said{}}
	if slices.Contains(cmd.Args, "--tds") {
		line, err := r.ReadString('\n')
		if s.tds, ok = strings.CutPrefix(strings.TrimSpace(line), "listening for clients of SQL Server on "); err != nil || !ok {
			t.Fatalf("no port for SQL Server: %q %v", line, err)
		}
	}
	go io.Copy(io.MultiWriter(os.Stderr, s.said), r)
	return s
}

// said is what a server wrote to the error output.
type said struct {
	sync.Mutex
	text strings.Builder
}

func (s *said) Write(b []byte) (int, error) {
	s.Lock()
	defer s.Unlock()
	return s.text.Write(b)
}

// waits for the server to say something.
func (s *server) says(t *testing.T, what string) {
	t.Helper()
	text := ""
	for range patience {
		s.said.Lock()
		text = s.said.text.String()
		s.said.Unlock()
		if strings.Contains(text, what) {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Errorf("the server did not say %q, but %q", what, text)
}

// throughFollower makes fresh answer a node that only passes its clients on.
var throughFollower bool

// fresh is a server with an empty database x.
func fresh(t *testing.T) *server {
	t.Helper()
	var s *server
	if throughFollower {
		_, s = pair(t)
	} else {
		s = start(t, t.TempDir())
	}
	c := s.on(t, "main")
	if _, err := c.Exec(ctx, "CREATE DATABASE x"); err != nil {
		t.Fatal(err)
	}
	c.Close(ctx)
	return s
}

func (s *server) dsn() string { return s.dsnOf("x") }

func (s *server) dsnOf(database string) string {
	return "postgres://x@" + s.addr + "/" + database + "?sslmode=prefer"
}

// on is a connection to one database.
func (s *server) on(t *testing.T, database string) *pgx.Conn {
	t.Helper()
	c, err := pgx.Connect(ctx, s.dsnOf(database))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close(ctx) })
	return c
}

func (s *server) pool(t *testing.T, n int) *pgxpool.Pool {
	t.Helper()
	p, err := pgxpool.New(ctx, fmt.Sprintf("%s&pool_max_conns=%d", s.dsn(), n))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(p.Close)
	return p
}

func must(t *testing.T, p *pgxpool.Pool, q string, args ...any) pgconn.CommandTag {
	t.Helper()
	tag, err := p.Exec(ctx, q, args...)
	if err != nil {
		t.Fatalf("%s: %v", q, err)
	}
	return tag
}

func code(err error) string {
	var e *pgconn.PgError
	if errors.As(err, &e) {
		return e.Code
	}
	return fmt.Sprint(err)
}

// Every value must come back the same in both formats and both protocols.
func TestTypes(t *testing.T) {
	s := fresh(t)
	p := s.pool(t, 2)
	must(t, p, "CREATE TABLE t (id BIGINT, name TEXT, day DATE, amount DECIMAL(18,3))")
	values := []string{"0.000", "12.500", "-0.001", "10000.000", "99999999.999", "-123456789012345.678", "0.100", "20000.050", "1.000"}
	days := []string{"1970-01-01", "2000-01-01", "1999-12-31", "2026-12-31", "2000-02-29", "1950-06-15", "2100-03-01", "2026-01-01", "2024-02-29"}
	for i, v := range values {
		day, _ := time.Parse(time.DateOnly, days[i])
		// The decimal goes in binary, as pgx prefers for a number, or in text.
		var n any = v
		if i%2 == 0 {
			var num = new(pgNumeric)
			if err := num.Scan(v); err != nil {
				t.Fatal(err)
			}
			n = num
		}
		if tag := must(t, p, "INSERT INTO t VALUES ($1, $2, $3, $4)", -i, "çãé '"+v, day, n); tag.RowsAffected() != 1 {
			t.Fatal(tag)
		}
	}
	must(t, p, "INSERT INTO t (id) VALUES ($1)", int64(-1<<63))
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

func TestErrors(t *testing.T) {
	s := fresh(t)
	p := s.pool(t, 1)
	must(t, p, "CREATE TABLE t (id INT, amount DECIMAL(5,2))")
	for q, want := range map[string]string{
		"SELECT x FROM t": "42000", "SELECT * FROM nothing": "42000", "SELEC": "42000",
		"CREATE TABLE t (id INT)": "42P07", "INSERT INTO t VALUES (1, 100000000000000000)": "22003", "INSERT INTO t VALUES (1, 'a')": "42000",
	} {
		for _, m := range []pgx.QueryExecMode{pgx.QueryExecModeDescribeExec, pgx.QueryExecModeSimpleProtocol} {
			if _, err := p.Exec(ctx, q, m); code(err) != want {
				t.Errorf("%s: %v, want %s", q, err, want)
			}
		}
	}
	// The connection goes on after an error, and nothing was written.
	var n int
	if err := p.QueryRow(ctx, "SELECT COUNT(*) FROM t").Scan(&n); err != nil || n != 0 {
		t.Fatal(n, err)
	}
	if err := p.Ping(ctx); err != nil {
		t.Fatal(err)
	}
}

// Each UPDATE changes every row, so a reader that sees two values saw half a transaction.
func TestReadsNeverSeeHalf(t *testing.T) {
	s := fresh(t)
	p := s.pool(t, 24)
	must(t, p, "CREATE TABLE t (id INT, v INT, filler TEXT)")
	for i := range 20 {
		rows := make([]string, 100)
		for j := range rows {
			rows[j] = fmt.Sprintf("(%d, 0, '%s')", i*100+j, strings.Repeat("x", 100))
		}
		must(t, p, "INSERT INTO t VALUES "+strings.Join(rows, ","))
	}
	var done atomic.Bool
	var reads, writes atomic.Int64
	var wg sync.WaitGroup
	for range 16 {
		wg.Go(func() {
			last := 0
			for !done.Load() {
				var a, b, n int
				if err := p.QueryRow(ctx, "SELECT MIN(v), MAX(v), COUNT(*) FROM t").Scan(&a, &b, &n); err != nil {
					t.Error(err)
					return
				}
				if a != b || n != 2000 || a < last {
					t.Errorf("saw min %d, max %d, %d rows, after %d", a, b, n, last)
					return
				}
				last = a
				reads.Add(1)
			}
		})
	}
	wg.Go(func() {
		for v := 1; !done.Load(); v++ {
			if _, err := p.Exec(ctx, "UPDATE t SET v = $1", v); err != nil {
				t.Error(err)
				return
			}
			writes.Add(1)
		}
	})
	time.Sleep(5 * time.Second)
	done.Store(true)
	wg.Wait()
	t.Logf("%d reads, %d writes", reads.Load(), writes.Load())
	if writes.Load() < 5 || reads.Load() < 5 {
		t.Error("one side starved")
	}
}

// Rows confirmed to a client must survive kill -9.
func TestConcurrentWritesAndCrash(t *testing.T) {
	s := fresh(t)
	p := s.pool(t, 20)
	must(t, p, "CREATE TABLE t (who INT, n INT)")
	var confirmed [20]int
	var wg sync.WaitGroup
	for q := range confirmed {
		wg.Go(func() {
			for {
				if _, err := p.Exec(ctx, "INSERT INTO t VALUES ($1, $2)", q, confirmed[q]+1); err != nil {
					return
				}
				confirmed[q]++
			}
		})
	}
	time.Sleep(3 * time.Second)
	s.cmd.Process.Kill()
	s.cmd.Wait()
	wg.Wait()
	p2 := start(t, s.folder).pool(t, 1)
	total := 0
	for q, c := range confirmed {
		var n int
		var last *int
		if err := p2.QueryRow(ctx, "SELECT COUNT(*), MAX(n) FROM t WHERE who = $1", q).Scan(&n, &last); err != nil {
			t.Fatal(err)
		}
		highest := 0
		if last != nil {
			highest = *last
		}
		// One more may have been written without the answer arriving.
		if n != highest || (n != c && n != c+1) {
			t.Errorf("client %d: %d confirmed, %d rows up to %d", q, c, n, highest)
		}
		total += c
	}
	t.Logf("%d commits confirmed, by client: %v", total, confirmed)
	if slices.Min(confirmed[:]) == 0 {
		t.Error("a client never got its turn to write")
	}
}

func TestClientLimit(t *testing.T) {
	s := fresh(t)
	var open []*pgx.Conn
	for i := range 60 {
		c, err := pgx.Connect(ctx, s.dsn())
		if err != nil {
			t.Fatalf("client %d: %v", i, err)
		}
		open = append(open, c)
	}
	if _, err := pgx.Connect(ctx, s.dsn()); code(err) != "53300" {
		t.Fatalf("client 61: %v", err)
	}
	open[0].Close(ctx)
	for i := 0; ; i++ {
		if c, err := pgx.Connect(ctx, s.dsn()); err == nil {
			c.Close(ctx)
			break
		} else if i == 50 {
			t.Fatal("the place was not freed: ", err)
		}
		time.Sleep(20 * time.Millisecond)
	}
	for _, c := range open[1:] {
		c.Close(ctx)
	}
}

// database/sql is what most Go applications use.
func TestDatabaseSQL(t *testing.T) {
	s := fresh(t)
	db, err := sql.Open("pgx", s.dsn())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := db.Ping(); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("CREATE TABLE t (id INT, amount DECIMAL(10,2))"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("INSERT INTO t VALUES ($1, $2), (2, NULL)", 1, "10.50"); err != nil {
		t.Fatal(err)
	}
	rows, err := db.Query("SELECT * FROM t WHERE id > $1 ORDER BY id", 0)
	if err != nil {
		t.Fatal(err)
	}
	types, _ := rows.ColumnTypes()
	if types[0].DatabaseTypeName() != "INT4" || types[1].DatabaseTypeName() != "NUMERIC" {
		t.Error(types[0].DatabaseTypeName(), types[1].DatabaseTypeName())
	}
	n := 0
	for rows.Next() {
		n++
	}
	if rows.Err() != nil || n != 2 {
		t.Error(n, rows.Err())
	}
}

// The rows come as the client was told when it prepared the statement, whatever the parameters are
// and also when a view is another one, or it is an error.
func TestPreparedTypes(t *testing.T) {
	s := fresh(t)
	c := s.on(t, "main")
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
			got = []string{code(err)}
		}
		if strings.Join(got, " ") != x.want {
			t.Errorf("%s with %v: %v", x.q, x.v, got)
		}
	}
	run(t, c, "CREATE VIEW seen AS SELECT 1 AS v", "")
	if _, err := c.Prepare(ctx, "p", "SELECT v FROM seen"); err != nil {
		t.Fatal(err)
	}
	run(t, c, "DROP VIEW seen", "")
	run(t, c, "CREATE VIEW seen AS SELECT 'abcd' AS v", "")
	var v any
	if err := c.QueryRow(ctx, "p").Scan(&v); code(err) != "42000" {
		t.Errorf("%v %v", v, err)
	}
}

// Broken or hostile bytes end that connection, never the server.
func TestBrokenBytes(t *testing.T) {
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
		if err := s.pool(t, 1).Ping(ctx); err != nil {
			t.Fatalf("server gone after %q: %v", name, err)
		}
	}
}

// A client that stops reading in the middle of an answer does not hold back the writes.
func TestStalledClient(t *testing.T) {
	s := fresh(t)
	p := s.pool(t, 2)
	must(t, p, "CREATE TABLE t (n INT, x TEXT)")
	for range 20 {
		must(t, p, "INSERT INTO t VALUES "+strings.TrimSuffix(strings.Repeat("(1, '"+strings.Repeat("x", 1000)+"'),", 1000), ","))
	}
	c, err := pgx.Connect(ctx, s.dsn())
	if err != nil {
		t.Fatal(err)
	}
	rows, err := c.Query(ctx, "SELECT * FROM t")
	if err != nil {
		t.Fatal(err)
	}
	rows.Next()
	time.Sleep(300 * time.Millisecond)
	began := time.Now()
	must(t, p, "INSERT INTO t VALUES (2, 'a')")
	if d := time.Since(began); d > 5*time.Second {
		t.Errorf("the write waited %s", d)
	}
}
