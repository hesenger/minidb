package main

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"
)

// The sizes of a page, and the last column is SQLite.
var sizes = []int{4096, 8192, 16384}

// limit is a constant of the source with another value.
type limit struct {
	file, name string
	value      int
}

// each does the same for the three sizes at once.
func each(f func(i int)) {
	var done sync.WaitGroup
	for i := range sizes {
		done.Go(func() { f(i) })
	}
	done.Wait()
}

// buildWith compiles a copy of the source with other limits.
func buildWith(folder string, limits ...limit) {
	check(os.Mkdir(folder, 0o777))
	files, err := filepath.Glob("../*.blood")
	check(err)
	files = append(files, "../package.lock")
	for _, f := range files {
		text, err := os.ReadFile(f)
		check(err)
		for _, l := range limits {
			if filepath.Base(f) != l.file {
				continue
			}
			is := regexp.MustCompile(`(?m)^((?:pub )?const ` + l.name + `: u64 = )[\d_]+$`)
			if n := len(is.FindAll(text, -1)); n != 1 {
				check(fmt.Errorf("%s has %d of %s", l.file, n, l.name))
			}
			text = is.ReplaceAll(text, fmt.Appendf(nil, "${1}%d", l.value))
		}
		check(os.WriteFile(filepath.Join(folder, filepath.Base(f)), text, 0o666))
	}
	cmd := exec.Command("blood", "build", "-o", "firecrest")
	cmd.Dir = folder
	if out, err := cmd.CombinedOutput(); err != nil {
		check(fmt.Errorf("blood build: %w\n%s", err, out))
	}
}

// testIn is the last line of the tests.
func testIn(folder string) string {
	cmd := exec.Command("blood", "test")
	cmd.Dir = folder
	out, _ := cmd.Output()
	lines := strings.Split(strings.TrimSpace(string(out)), "\n")
	if last := lines[len(lines)-1]; last != "" {
		return last
	}
	return "failed"
}

func median(v []float64) float64 {
	slices.Sort(v)
	return v[len(v)/2]
}

// typical is the milliseconds of a query, after one that does not count.
func typical(db database, sql string) float64 {
	must(db, sql)
	times := make([]float64, 7)
	for i := range times {
		began := time.Now()
		must(db, sql)
		times[i] = millis(time.Since(began))
	}
	return median(times)
}

// writes measures thousands of rows in a second, and the milliseconds of one INSERT.
func writes(db database, key string, batch, n int) (rate, one float64) {
	must(db, "CREATE TABLE a (id INT"+key+", t TEXT)")
	row := func(id int) string { return fmt.Sprintf("(%d,'%s')", id, strings.Repeat("x", 100)) }
	var statements []string
	for at := 0; at < n; at += batch {
		values := make([]string, batch)
		for i := range values {
			values[i] = row(at + i)
		}
		statements = append(statements, "INSERT INTO a VALUES "+strings.Join(values, ","))
	}
	began := time.Now()
	for _, sql := range statements {
		must(db, sql)
	}
	rate = float64(n) / time.Since(began).Seconds() / 1000
	began = time.Now()
	for i := range 100 {
		must(db, "INSERT INTO a VALUES "+row(n+i))
	}
	return rate, millis(time.Since(began)) / 100
}

// comparePages measures Firecrest with pages of 4, 8 and 16 KB, and SQLite on disk: reports and writes.
//
// Firecrest runs as a server, with one client, and SQLite inside this process. Both get the same text.
//
// SQLite uses WAL, synchronous=FULL and fullfsync, which is what Firecrest guarantees on a Mac. Every
// read comes from the cache of the system; a cold disk is not measured.
func comparePages(folder string) {
	check(os.MkdirAll(filepath.Dir(folder), 0o777))
	check(os.Mkdir(folder, 0o777))
	source := func(i int) string { return filepath.Join(folder, fmt.Sprintf("src%d", sizes[i])) }
	tests := make([]string, len(sizes))
	each(func(i int) { buildWith(source(i), limit{"page.blood", "SIZE", sizes[i]}) })
	each(func(i int) { tests[i] = testIn(source(i)) })
	passed := true
	for i, t := range tests {
		fmt.Printf("tests with %d: %s\n", sizes[i], t)
		passed = passed && strings.Contains(t, " failed=0 ") && strings.Contains(t, " refused=0")
	}
	if !passed {
		quit(1)
	}
	servers := make([]server, len(sizes))
	for i, size := range sizes {
		servers[i] = start(filepath.Join(source(i), "firecrest"), filepath.Join(folder, fmt.Sprintf("data%d", size)))
	}

	var table strings.Builder
	line := func(title string, values []float64) {
		fmt.Fprintf(&table, "%-56s", title)
		for _, v := range values {
			fmt.Fprintf(&table, "%9.1f", v)
		}
		table.WriteString("\n")
	}

	// Reports.
	dbs := make([]database, len(sizes)+1)
	for i, s := range servers {
		dbs[i] = s.create("reports")
	}
	lite := openLite(filepath.Join(folder, "reports.sqlite"))
	dbs[len(sizes)] = lite
	for _, t := range shopData(2000) {
		must(lite, forLite(t.create()))
		for _, sql := range t.inserts() {
			must(lite, sql)
		}
		each(func(i int) {
			must(dbs[i], t.create())
			for _, sql := range t.inserts() {
				must(dbs[i], sql)
			}
		})
	}
	must(lite, "PRAGMA wal_checkpoint(TRUNCATE)")
	files := []string{filepath.Join(folder, "reports.sqlite")}
	for i, s := range servers {
		files = slices.Insert(files, i, filepath.Join(s.folder, "reports.db"))
	}
	megabytes := make([]float64, len(files))
	for i, f := range files {
		info, err := os.Stat(f)
		check(err)
		megabytes[i] = float64(info.Size()) / 1e6
	}
	line("file of the reports, MB", megabytes)
	for _, r := range append(slices.Clone(reports), titled{"Scan of the sales", "SELECT COUNT(*) FROM sale WHERE total > 199.5"}) {
		first, times := must(dbs[0], r.sql), make([]float64, len(dbs))
		for i := range sizes {
			if !reflect.DeepEqual(must(dbs[i], r.sql), first) {
				check(fmt.Errorf("%s: another answer with pages of %d", r.title, sizes[i]))
			}
		}
		if n := len(must(lite, asLite(r.sql))); n != len(first) {
			check(fmt.Errorf("%s: %d rows, and %d in SQLite", r.title, len(first), n))
		}
		for i, db := range dbs {
			sql := r.sql
			if db == database(lite) {
				sql = asLite(sql)
			}
			times[i] = typical(db, sql)
		}
		line(r.title+", ms", times)
	}

	// Writes: one at a time, because they compete for the disk.
	for k, key := range []string{"", " PRIMARY KEY"} {
		with := []string{"", " with key"}[k]
		for _, batch := range []int{5000, 100} {
			n := 200_000
			if batch == 100 {
				n = 20_000
			}
			rates, ones := make([]float64, len(dbs)), make([]float64, len(dbs))
			for i := range dbs {
				var rate, one [3]float64
				for turn := range rate {
					name := fmt.Sprintf("w_%d_%d_%d", batch, k, turn)
					var db database
					if i < len(sizes) {
						db = servers[i].create(name)
					} else {
						db = openLite(filepath.Join(folder, name+".sqlite"))
					}
					rate[turn], one[turn] = writes(db, key, batch, n)
					db.close()
				}
				rates[i], ones[i] = median(rate[:]), median(one[:])
			}
			line(fmt.Sprintf("batches of %d%s, thousand rows/s", batch, with), rates)
			if batch == 5000 {
				line("one INSERT"+with+", ms", ones)
			}
		}
	}
	fmt.Printf("\n%56s%9s%9s%9s%9s\n%s", "", "4 KB", "8 KB", "16 KB", "SQLite", table.String())
}
