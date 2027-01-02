// Package server tests the real Firecrest binary through a driver of SQL Server, the way an application uses it.
//
//	blood build -o firecrest && cd server_test && go test -race -count=1 ./...
package server

import (
	"bufio"
	"context"
	"database/sql"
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

	mssql "github.com/microsoft/go-mssqldb"
	"github.com/shopspring/decimal"
)

var ctx = context.Background()

type server struct {
	addr, folder string
	// tds is the address for clients of SQL Server, when it was started with --tds.
	tds  string
	cmd  *exec.Cmd
	said *said
}

// start answers clients of SQL Server at any port that is free, or where args say.
func start(t *testing.T, folder string, args ...string) *server {
	t.Helper()
	return startWith(t, "../firecrest", folder, args...)
}

func startWith(t *testing.T, program, folder string, args ...string) *server {
	t.Helper()
	if !slices.Contains(args, "--tds") {
		args = append(args, "--tds", "0")
	}
	return startCommand(t, folder, exec.Command(program, append([]string{folder, "0"}, args...)...))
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
	if _, err := c.ExecContext(ctx, "CREATE DATABASE x"); err != nil {
		t.Fatal(err)
	}
	c.Close()
	return s
}

func (s *server) dsn(database string) string {
	if slices.Contains(s.cmd.Args, "--tls-only") {
		cert := s.cmd.Args[slices.Index(s.cmd.Args, "--tls-cert")+1]
		return "sqlserver://any:one@" + strings.Replace(s.tds, "127.0.0.1", "localhost", 1) + "?database=" + database + "&encrypt=strict&certificate=" + cert
	}
	return "sqlserver://any:one@" + s.tds + "?database=" + database + "&encrypt=disable"
}

// connect opens one connection, which ends when it is closed.
func (s *server) connect(c context.Context, database string) (*sql.Conn, error) {
	from, err := mssql.NewConnector(s.dsn(database))
	if err != nil {
		return nil, err
	}
	// The driver does not look at the context while it waits for the answer to its login.
	var door dialed
	from.Dialer = &door
	db := sql.OpenDB(from)
	// The connection goes on without its pool, so it does not go back there.
	defer db.Close()
	defer context.AfterFunc(c, door.close)()
	return db.Conn(c)
}

// dialed keeps the connection that the driver made, to close it.
type dialed struct {
	lock sync.Mutex
	conn net.Conn
}

func (d *dialed) DialContext(ctx context.Context, network, address string) (net.Conn, error) {
	c, err := (&net.Dialer{}).DialContext(ctx, network, address)
	d.lock.Lock()
	defer d.lock.Unlock()
	d.conn = c
	return c, err
}

func (d *dialed) close() {
	d.lock.Lock()
	defer d.lock.Unlock()
	if d.conn != nil {
		d.conn.Close()
	}
}

// on is a connection to one database.
func (s *server) on(t *testing.T, database string) *sql.Conn {
	t.Helper()
	c, err := s.connect(ctx, database)
	if err != nil {
		t.Fatal(err)
	}
	// It may be waiting for a lock that another one of the test holds, and ends with the server.
	t.Cleanup(func() { go c.Close() })
	return c
}

// pool has up to n connections to the database x.
func (s *server) pool(t *testing.T, n int) *sql.DB {
	t.Helper()
	db := s.tdsDB(t, "")
	db.SetMaxOpenConns(n)
	db.SetMaxIdleConns(n)
	return db
}

// code is the number of an error of SQL Server, or the text of any other.
func code(err error) string {
	var e mssql.Error
	if errors.As(err, &e) {
		return fmt.Sprint(e.Number)
	}
	return fmt.Sprint(err)
}

// Every value must come back the same, with parameters and without.
func TestTypes(t *testing.T) {
	s := fresh(t)
	p := s.pool(t, 2)
	tdsDo(t, p, "CREATE TABLE t (id BIGINT, name TEXT, day DATE, amount DECIMAL(18,3))")
	values := []string{"0.000", "12.500", "-0.001", "10000.000", "99999999.999", "-123456789012345.678", "0.100", "20000.050", "1.000"}
	days := []string{"1970-01-01", "2000-01-01", "1999-12-31", "2026-12-31", "2000-02-29", "1950-06-15", "2100-03-01", "2026-01-01", "2024-02-29"}
	for i, v := range values {
		day, _ := time.Parse(time.DateOnly, days[i])
		// The decimal goes as a number or as a text.
		var n any = v
		if i%2 == 0 {
			d, err := decimal.NewFromString(v)
			if err != nil {
				t.Fatal(err)
			}
			n = d
		}
		if n := tdsDo(t, p, "INSERT INTO t VALUES (@p1, @p2, @p3, @p4)", -i, "çãé '"+v, day, n); n != 1 {
			t.Fatal(n)
		}
	}
	tdsDo(t, p, "INSERT INTO t (id) VALUES (@p1)", int64(-1<<63))
	const row = "SELECT id, name, day, amount FROM t WHERE id = "
	for _, parameter := range []bool{true, false} {
		ask := func(id int64) *sql.Row {
			if parameter {
				return p.QueryRowContext(ctx, row+"@p1", id)
			}
			return p.QueryRowContext(ctx, fmt.Sprint(row, id))
		}
		for i, v := range values {
			var id int64
			var name, text string
			var day time.Time
			if err := ask(int64(-i)).Scan(&id, &name, &day, &text); err != nil {
				t.Fatalf("%v %s: %v", parameter, v, err)
			}
			if id != int64(-i) || name != "çãé '"+v || day.Format(time.DateOnly) != days[i] || text != v {
				t.Errorf("%v: got %d %q %s %s, want %s %s", parameter, id, name, day, text, days[i], v)
			}
		}
		var id int64
		var name, amount *string
		var day *time.Time
		if err := ask(-1<<63).Scan(&id, &name, &day, &amount); err != nil || name != nil || day != nil || amount != nil {
			t.Errorf("%v: NULLs came as %v %v %v, %v", parameter, name, day, amount, err)
		}
	}
	var n int64
	day, _ := time.Parse(time.DateOnly, "2000-01-01")
	if err := p.QueryRowContext(ctx, "SELECT COUNT(*) FROM t WHERE day >= @p2 AND id IN (@p1, -3, @p3) AND day >= @p2", -1, day, -4).Scan(&n); err != nil || n != 3 {
		t.Errorf("repeated parameter: %d %v", n, err)
	}
}

func TestErrors(t *testing.T) {
	s := fresh(t)
	p := s.pool(t, 1)
	tdsDo(t, p, "CREATE TABLE t (id INT, amount DECIMAL(5,2))")
	for q, want := range map[string]string{
		"SELECT x FROM t": "207", "SELECT * FROM nothing": "208", "SELECT FROM": "102", "SELEC": "2812",
		"CREATE TABLE t (id INT)": "2714", "INSERT INTO t VALUES (1, 100000000000000000)": "8115", "INSERT INTO t VALUES (1, 'a')": "50000",
	} {
		if _, err := p.ExecContext(ctx, q); code(err) != want {
			t.Errorf("%s: %v, want %s", q, err, want)
		}
		if _, err := p.ExecContext(ctx, q+" -- @p1", 1); code(err) != want {
			t.Errorf("%s with a parameter: %v, want %s", q, err, want)
		}
	}
	// The connection goes on after an error, and nothing was written.
	var n int
	if err := p.QueryRowContext(ctx, "SELECT COUNT(*) FROM t").Scan(&n); err != nil || n != 0 {
		t.Fatal(n, err)
	}
	if err := p.PingContext(ctx); err != nil {
		t.Fatal(err)
	}
}

// Each UPDATE changes every row, so a reader that sees two values saw half a transaction.
func TestReadsNeverSeeHalf(t *testing.T) {
	s := fresh(t)
	p := s.pool(t, 24)
	tdsDo(t, p, "CREATE TABLE t (id INT, v INT, filler TEXT)")
	for i := range 20 {
		rows := make([]string, 100)
		for j := range rows {
			rows[j] = fmt.Sprintf("(%d, 0, '%s')", i*100+j, strings.Repeat("x", 100))
		}
		tdsDo(t, p, "INSERT INTO t VALUES "+strings.Join(rows, ","))
	}
	var done atomic.Bool
	var reads, writes atomic.Int64
	var wg sync.WaitGroup
	for range 16 {
		wg.Go(func() {
			last := 0
			for !done.Load() {
				var a, b, n int
				if err := p.QueryRowContext(ctx, "SELECT MIN(v), MAX(v), COUNT(*) FROM t").Scan(&a, &b, &n); err != nil {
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
			if _, err := p.ExecContext(ctx, "UPDATE t SET v = @p1", v); err != nil {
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
	tdsDo(t, p, "CREATE TABLE t (who INT, n INT)")
	var confirmed [20]int
	var wg sync.WaitGroup
	for q := range confirmed {
		wg.Go(func() {
			for {
				if _, err := p.ExecContext(ctx, "INSERT INTO t VALUES (@p1, @p2)", q, confirmed[q]+1); err != nil {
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
		if err := p2.QueryRowContext(ctx, "SELECT COUNT(*), MAX(n) FROM t WHERE who = @p1", q).Scan(&n, &last); err != nil {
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
	limit, refused := 100, "17809"
	if throughFollower {
		// The node that leads takes fewer from another node.
		limit, refused = 64, "40613"
	}
	var open []*sql.Conn
	for i := range limit {
		c, err := s.connect(ctx, "x")
		if err != nil {
			t.Fatalf("client %d: %v", i, err)
		}
		open = append(open, c)
	}
	if _, err := s.connect(ctx, "x"); code(err) != refused {
		t.Fatalf("client %d: %v", limit+1, err)
	}
	open[0].Close()
	for i := 0; ; i++ {
		if c, err := s.connect(ctx, "x"); err == nil {
			c.Close()
			break
		} else if i == 50 {
			t.Fatal("the place was not freed: ", err)
		}
		time.Sleep(20 * time.Millisecond)
	}
	for _, c := range open[1:] {
		c.Close()
	}
}

// A client that stops reading in the middle of an answer does not hold back the writes.
func TestStalledClient(t *testing.T) {
	s := fresh(t)
	p := s.pool(t, 2)
	tdsDo(t, p, "CREATE TABLE t (n INT, x TEXT)")
	for range 20 {
		tdsDo(t, p, "INSERT INTO t VALUES "+strings.TrimSuffix(strings.Repeat("(1, '"+strings.Repeat("x", 1000)+"'),", 1000), ","))
	}
	c, err := s.connect(ctx, "x")
	if err != nil {
		t.Fatal(err)
	}
	rows, err := c.QueryContext(ctx, "SELECT * FROM t")
	if err != nil {
		t.Fatal(err)
	}
	rows.Next()
	time.Sleep(300 * time.Millisecond)
	began := time.Now()
	tdsDo(t, p, "INSERT INTO t VALUES (2, 'a')")
	if d := time.Since(began); d > 5*time.Second {
		t.Errorf("the write waited %s", d)
	}
}
