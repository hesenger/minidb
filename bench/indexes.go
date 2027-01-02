package main

import (
	"database/sql"
	"fmt"
	"math/rand/v2"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// indexes measures what an index gives and what it costs, in a table of `count` rows. A version of
// Firecrest without CREATE INDEX only has the primary key.
func indexes(program, only string, count int) {
	for _, driver := range []string{"firecrest", "sqlite"} {
		if only != "" && only != driver {
			continue
		}
		folder, err := os.MkdirTemp("", "bench")
		check(err)
		atQuit = append(atQuit, func() { os.RemoveAll(folder) })
		var db *sql.DB
		stop := func() {}
		if driver == "firecrest" {
			s := start(program, folder)
			stop = s.stop
			db, err = sql.Open("pgx", "postgres://x@"+s.address+"/main?sslmode=disable")
		} else {
			db, _, err = openSQLite(folder)
		}
		check(err)
		db.SetMaxIdleConns(64)
		measureIndexes(driver, db, folder, count)
		db.Close()
		stop()
	}
}

func measureIndexes(driver string, db *sql.DB, folder string, count int) {
	fmt.Printf("\n%s, %d rows\n", driver, count)
	c := connect(db, driver, 0)
	defer c.Close()
	timed := func(name string, work func() error) bool {
		began := time.Now()
		err := work()
		if err != nil {
			fmt.Printf("%-46s %v\n", name, err)
			return false
		}
		fmt.Printf("%-46s %8.2f s\n", name, time.Since(began).Seconds())
		return true
	}
	exec := func(q string) error { _, err := c.ExecContext(ctx, q); return err }
	check(exec("CREATE TABLE t (id INT PRIMARY KEY, a INT, v INT, filler TEXT)"))
	order := rand.New(rand.NewPCG(1, 1)).Perm(count)
	timed("load, in order of the primary key", func() error {
		var b strings.Builder
		for from := 0; from < count; from += 1000 {
			b.Reset()
			b.WriteString("INSERT INTO t VALUES ")
			for i := from; i < min(from+1000, count); i++ {
				if i > from {
					b.WriteString(",")
				}
				fmt.Fprintf(&b, "(%d,%d,0,'%s')", i, order[i], strings.Repeat("x", 60))
			}
			if err := exec(b.String()); err != nil {
				return err
			}
		}
		return nil
	})
	has := timed("CREATE INDEX on a column in no order", func() error { return exec("CREATE INDEX by_a ON t (a)") })

	show := func(name string, r result) { fmt.Printf("%-46s %v\n", name, r) }
	find := func(where string, want int) func(client, int) error {
		return func(c client, _ int) error {
			var n int
			from := rand.IntN(count - 200)
			if err := c.QueryRowContext(ctx, fmt.Sprintf("SELECT COUNT(v) FROM t WHERE "+where, from)).Scan(&n); err != nil {
				return err
			}
			if n != want {
				return fmt.Errorf("%d rows", n)
			}
			return nil
		}
	}
	show("SELECT by primary key, 1 client", run(db, driver, group{1, find("id = %d", 1)})[0])
	show("SELECT by primary key, 16 clients", run(db, driver, group{16, find("id = %d", 1)})[0])
	show("SELECT 100 rows by a range of the key", run(db, driver, group{1, find("id >= %[1]d AND id < %[1]d + 100", 100)})[0])
	if has {
		show("SELECT 100 rows by a range of the index", run(db, driver, group{1, find("a BETWEEN %[1]d AND %[1]d + 99", 100)})[0])
	}
	// Each client has its own rows.
	anywhere := func(c client, turn int) error { return set(c, c.n+16*rand.IntN(count/16), turn) }
	show("UPDATE by primary key, 1 client", run(db, driver, group{1, anywhere})[0])
	show("UPDATE by primary key, 16 clients", run(db, driver, group{16, anywhere})[0])
	// So much that there are checkpoints meanwhile.
	check(exec("CREATE TABLE wide (id INT PRIMARY KEY, filler TEXT)"))
	for i := range 4000 {
		if i%100 == 0 {
			rows := make([]string, 100)
			for j := range rows {
				rows[j] = fmt.Sprintf("(%d, '%s')", i+j, strings.Repeat("x", 3000))
			}
			check(exec("INSERT INTO wide VALUES " + strings.Join(rows, ",")))
		}
	}
	wide := func(c client, turn int) error {
		_, err := c.ExecContext(ctx, "UPDATE wide SET filler = ? WHERE id = ?", strings.Repeat(string(rune('a'+turn%26)), 3000), c.n+16*rand.IntN(4000/16))
		return err
	}
	show("UPDATE of rows of 3 KB, 1 client", run(db, driver, group{1, wide})[0])
	show("UPDATE of rows of 3 KB, 16 clients", run(db, driver, group{16, wide})[0])

	for _, extra := range []int{0, 1, 3} {
		if extra > 0 && !has {
			break
		}
		table := fmt.Sprintf("i%d", extra)
		check(exec("CREATE TABLE " + table + " (id INT, a INT, b INT, filler TEXT)"))
		for i, column := range []string{"id", "a", "b"}[:extra] {
			check(exec(fmt.Sprintf("CREATE INDEX %s_%d ON %s (%s)", table, i, table, column)))
		}
		insert := func(c client, turn int) error {
			_, err := c.ExecContext(ctx, "INSERT INTO "+table+" VALUES (?, ?, ?, 'xxxxxxxxxxxxxxxxxxxx')", turn, rand.IntN(1e9), rand.IntN(1e9))
			return err
		}
		show(fmt.Sprintf("INSERT, %d indexes, 1 client", extra), run(db, driver, group{1, insert})[0])
		show(fmt.Sprintf("INSERT, %d indexes, 16 clients", extra), run(db, driver, group{16, insert})[0])
		many := make([]string, 1000)
		began, n := time.Now(), 0
		for ; time.Since(began).Seconds() < *seconds; n++ {
			for i := range many {
				many[i] = fmt.Sprintf("(%d, %d, %d, 'xxxxxxxxxxxxxxxxxxxx')", n*1000+i, rand.IntN(1e9), rand.IntN(1e9))
			}
			check(exec("INSERT INTO " + table + " VALUES " + strings.Join(many, ",")))
		}
		fmt.Printf("%-46s %8.0f rows/s\n", fmt.Sprintf("INSERT of 1000 rows, %d indexes", extra), float64(n*1000)/time.Since(began).Seconds())
	}
	files, err := filepath.Glob(filepath.Join(folder, "*.*"))
	check(err)
	for _, f := range files {
		if info, err := os.Stat(f); err == nil && info.Size() > 1<<20 {
			fmt.Printf("%-46s %8d MB\n", filepath.Base(f), info.Size()>>20)
		}
	}
}
