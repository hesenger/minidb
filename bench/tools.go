package main

import (
	"bufio"
	"database/sql"
	"fmt"
	"os"
	"os/exec"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	_ "github.com/microsoft/go-mssqldb"
)

var (
	quitting sync.Mutex
	atQuit   []func()
)

// quit ends the program, and first the servers it started.
func quit(code int, why ...any) {
	quitting.Lock()
	if len(why) > 0 {
		fmt.Fprintln(os.Stderr, why...)
	}
	for _, f := range slices.Backward(atQuit) {
		f()
	}
	os.Exit(code)
}

func check(err error) {
	if err != nil {
		quit(1, err)
	}
}

type server struct {
	folder, address string
	// tds is the address for clients of SQL Server, when it was asked for.
	tds  string
	stop func()
}

// start runs a server on a free port. Without a folder, it gets one that goes away with it.
func start(program, folder string) server { return startWith(program, folder) }

func startWith(program, folder string, more ...string) server {
	own := folder == ""
	if own {
		var err error
		folder, err = os.MkdirTemp("", "firecrest")
		check(err)
	}
	cmd := exec.Command(program, append([]string{folder, "0"}, more...)...)
	errs, err := cmd.StderrPipe()
	check(err)
	check(cmd.Start())
	s := server{folder: folder, stop: func() {
		cmd.Process.Kill()
		cmd.Wait()
		if own {
			os.RemoveAll(folder)
		}
	}}
	atQuit = append(atQuit, s.stop)
	r := bufio.NewReader(errs)
	line, err := r.ReadString('\n')
	address, ok := strings.CutPrefix(strings.TrimSpace(line), "listening on ")
	if !ok {
		check(fmt.Errorf("the server did not start: %q %v", line, err))
	}
	s.address = address
	if len(more) > 0 {
		line, err := r.ReadString('\n')
		check(err)
		s.tds = strings.TrimSpace(line[strings.LastIndex(line, " ")+1:])
	}
	return s
}

// database is Firecrest or SQLite. A value is nil for NULL. Firecrest gives all others as the text it
// sent, and SQLite as int64, float64 or string, so nothing on the way changes them.
type database interface {
	query(sql string) (names []string, rows [][]any, err error)
	close()
}

type firecrest struct{ *pgconn.PgConn }

func (s server) connect(name string) firecrest {
	c, err := pgconn.Connect(ctx, "postgres://tools@"+s.address+"/"+name+"?sslmode=disable")
	check(err)
	return firecrest{c}
}

func (s server) create(name string) firecrest {
	c := s.connect("main")
	must(c, "CREATE DATABASE "+name)
	c.close()
	return s.connect(name)
}

func (db firecrest) query(sql string) (names []string, rows [][]any, err error) {
	results, err := db.Exec(ctx, sql).ReadAll()
	if err != nil {
		return nil, nil, err
	}
	for _, r := range results {
		for _, f := range r.FieldDescriptions {
			names = append(names, f.Name)
		}
		for _, values := range r.Rows {
			row := make([]any, len(values))
			for i, v := range values {
				if v != nil {
					row[i] = string(v)
				}
			}
			rows = append(rows, row)
		}
	}
	return names, rows, nil
}

func (db firecrest) close() { db.Close(ctx) }

// tds is Firecrest through a driver of SQL Server.
type tds struct{ *sql.DB }

func (s server) createTDS(name string) tds {
	s.create(name).close()
	db, err := sql.Open("sqlserver", "sqlserver://tools:x@"+s.tds+"?encrypt=disable&database="+name)
	check(err)
	return tds{db}
}

// query gives the values as the text that Firecrest sends to the others.
func (db tds) query(sql string) (names []string, rows [][]any, err error) {
	r, err := db.Query(sql)
	if err != nil {
		return nil, nil, err
	}
	defer r.Close()
	types, err := r.ColumnTypes()
	if err != nil {
		return nil, nil, err
	}
	for _, t := range types {
		names = append(names, t.Name())
	}
	for r.Next() {
		row, to := make([]any, len(names)), make([]any, len(names))
		for i := range row {
			to[i] = &row[i]
		}
		if err := r.Scan(to...); err != nil {
			return nil, nil, err
		}
		for i, v := range row {
			switch v := v.(type) {
			case nil, string:
			case []byte:
				row[i] = string(v)
			case time.Time:
				row[i] = v.Format(map[bool]string{true: "2006-01-02", false: "2006-01-02 15:04:05"}[types[i].DatabaseTypeName() == "DATE"])
			default:
				row[i] = fmt.Sprint(v)
			}
		}
		rows = append(rows, row)
	}
	return names, rows, r.Err()
}

func (db tds) close() { db.Close() }

type sqlite struct{ *sql.DB }

// openLite opens a file, or ":memory:", with the same guarantees as Firecrest on a Mac.
func openLite(path string) sqlite {
	db, err := sql.Open("sqlite3", path)
	check(err)
	// The settings belong to the connection, and so does a database in memory.
	db.SetMaxOpenConns(1)
	_, err = db.Exec("PRAGMA journal_mode = WAL; PRAGMA synchronous = FULL; PRAGMA fullfsync = 1; PRAGMA checkpoint_fullfsync = 1")
	check(err)
	return sqlite{db}
}

func (db sqlite) query(sql string) (names []string, rows [][]any, err error) {
	r, err := db.Query(sql)
	if err != nil {
		return nil, nil, err
	}
	defer r.Close()
	if names, err = r.Columns(); err != nil {
		return nil, nil, err
	}
	for r.Next() {
		row, to := make([]any, len(names)), make([]any, len(names))
		for i := range row {
			to[i] = &row[i]
		}
		if err := r.Scan(to...); err != nil {
			return nil, nil, err
		}
		rows = append(rows, row)
	}
	return names, rows, r.Err()
}

func (db sqlite) close() { db.Close() }

// must gives the rows of a statement that has to work.
func must(db database, sql string) [][]any {
	_, rows, err := db.query(sql)
	check(err)
	return rows
}

// forLite is a CREATE TABLE for SQLite. The driver turns what is in a DATE into a time.
func forLite(create string) string { return strings.ReplaceAll(create, " DATE", " TEXT") }
