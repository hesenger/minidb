package server

import (
	"encoding/binary"
	"fmt"
	"hash/crc32"
	"math/rand/v2"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// space is what a data file says about its pages: how many there are, how many no one uses, and how many
// have lost all their rows and still are of their table.
type space struct{ pages, empty, gone int }

// pagesOf looks at a data file that no one has open, page by page: each one has to be whole, to be what the
// map of its group says, and to be in the list of the pages of its table, or in the one of a long value.
func pagesOf(t *testing.T, file string) space {
	t.Helper()
	b, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	const size, header, group = 4096, 32, 677
	word := func(page, at int) int { return int(binary.LittleEndian.Uint32(b[page*size+at:])) }
	next, previous := func(n int) int { return word(n, 16) }, func(n int) int { return word(n, 20) }
	s := space{pages: word(0, 44)}
	if len(b) < s.pages*size {
		t.Fatalf("%s has %d bytes for %d pages", file, len(b), s.pages)
	}
	reached := map[int]bool{}
	kinds := make([]byte, s.pages)
	for n := range s.pages {
		first := n / group * group
		entry := b[max(first, 1)*size+header+(n-first)*6:]
		table, kind, room := int(binary.LittleEndian.Uint32(entry)), entry[4], entry[5]
		kinds[n] = kind
		if kind == 0 {
			s.empty++
			continue
		}
		page := b[n*size : (n+1)*size]
		if crc32.Checksum(page[4:], crc32.MakeTable(crc32.Castagnoli))^uint32(n) != binary.LittleEndian.Uint32(page) {
			t.Errorf("%s: page %d is damaged", file, n)
		}
		if page[24] != kind || (kind > 2 && word(n, 12) != table) {
			t.Errorf("%s: page %d is of kind %d and table %d, and the map says %d and %d", file, n, page[24], word(n, 12), kind, table)
		}
		if room == 255 {
			s.gone++
		}
		if kind == 3 && n == table {
			last := 0
			for p := n; p != 0; last, p = p, next(p) {
				if reached[p] || (p != n && previous(p) != last) {
					t.Fatalf("%s: the list of table %d is wrong at page %d", file, table, p)
				}
				reached[p] = true
			}
			if previous(n) != last {
				t.Errorf("%s: the last page of table %d is %d and not %d", file, table, last, previous(n))
			}
		}
		if kind == 4 && previous(n) == 0 {
			for p, last := n, 0; p != 0; last, p = p, next(p) {
				if previous(p) != last || reached[p] {
					t.Fatalf("%s: the long value of page %d is wrong at page %d", file, n, p)
				}
				reached[p] = true
			}
		}
	}
	for n, kind := range kinds {
		if kind > 2 && !reached[n] {
			t.Errorf("%s: page %d is lost", file, n)
		}
	}
	return s
}

// settled stops a server and leaves in its data files all that the log has.
func settled(t *testing.T, s *server) *server {
	t.Helper()
	s.kill()
	s = restart(t, s)
	s.kill()
	return s
}

// wear does random work in a database, with many clients that each have their own tables, until `end`.
func wear(t *testing.T, s *server, database string, seed uint64, clients, turns int) {
	t.Helper()
	var all sync.WaitGroup
	for i := range clients {
		c := s.on(t, database)
		all.Go(func() {
			defer c.Close()
			r := rand.New(rand.NewPCG(seed, uint64(i)))
			table := fmt.Sprintf("worn_%d_%d", seed, i)
			create := "CREATE TABLE " + table + " (id INT PRIMARY KEY, v INT, x VARCHAR(MAX)); CREATE INDEX by_v ON " + table + " (v, x)"
			do := func(q string) bool {
				if _, err := c.ExecContext(ctx, q); err != nil {
					t.Errorf("%.90s: %v", q, err)
					return false
				}
				return true
			}
			text := func() string { return strings.Repeat("w", []int{5, 90, 700, 3000, 9000}[r.IntN(5)]+r.IntN(90)) }
			if !do(create) {
				return
			}
			id := 0
			for range turns {
				q := ""
				switch r.IntN(12) {
				case 0, 1, 2, 3, 4:
					var rows []string
					for range 1 + r.IntN(60) {
						id++
						rows = append(rows, fmt.Sprintf("(%d, %d, '%s')", id, r.IntN(50), text()))
					}
					q = "INSERT INTO " + table + " VALUES " + strings.Join(rows, ", ")
				case 5, 6:
					q = fmt.Sprintf("UPDATE %s SET x = '%s' WHERE v = %d", table, text(), r.IntN(50))
				case 7:
					q = fmt.Sprintf("DELETE FROM %s WHERE v < %d", table, r.IntN(50))
				case 8:
					q = fmt.Sprintf("DELETE FROM %s WHERE id < %d", table, id-r.IntN(100))
				case 9:
					q = fmt.Sprintf("BEGIN TRAN; DELETE FROM %s WHERE v = %d; INSERT INTO %s VALUES (%d, 1, '%s'); ROLLBACK", table, r.IntN(50), table, -id, text())
				case 10:
					q = fmt.Sprintf("BEGIN TRAN; UPDATE %s SET v = v + 1 WHERE id %% 3 = 0; DELETE FROM %s WHERE id %% 7 = %d; COMMIT", table, table, r.IntN(7))
				default:
					q = "TRUNCATE TABLE " + table
					if r.IntN(2) == 0 {
						q = "DROP TABLE " + table + "; " + create
					}
				}
				if !do(q) {
					return
				}
			}
		})
	}
	all.Wait()
}

// The log says where each row goes, so two nodes have the same pages in the same places, whoever led and
// whatever crashed. What is restored from a backup has them too.
func TestNodesHaveTheSamePages(t *testing.T) {
	t.Parallel()
	seed := rand.Uint64N(1 << 40)
	t.Logf("seed %d", seed)
	a, b := pair(t)
	exec1(t, a, "main", "CREATE DATABASE x")
	wear(t, a, "x", seed, 4, 60)
	if out, err := command(a.folder, "--hand-over"); err != nil {
		t.Fatal(out)
	}
	nodes(t, b, secondLeads)
	wear(t, b, "x", seed+1, 4, 60)
	a.kill()
	nodes(t, b, "1 follower away;2 leader in sync")
	wear(t, b, "x", seed+2, 2, 30)
	a = restart(t, a)
	nodes(t, b, secondLeads)
	place, k := backUp(t, b.folder)
	backedUp(t, b)
	wear(t, b, "x", seed+3, 4, 60)
	backedUp(t, b)
	nodes(t, b, secondLeads)
	// What is confirmed gets to the other node a moment later.
	time.Sleep(time.Second)
	a.kill()
	b.kill()
	restored := restore(t, k, place)
	one, two := settled(t, alone(t, a.folder)), settled(t, alone(t, b.folder))
	samePages(t, one.folder, two.folder)
	samePages(t, one.folder, restored)
	s := pagesOf(t, filepath.Join(one.folder, "x.db"))
	t.Logf("%+v", s)
}

// samePages compares the databases of two folders page by page, besides which log they go with.
func samePages(t *testing.T, a, b string) {
	t.Helper()
	for _, n := range names(t, a) {
		if !strings.HasSuffix(n, ".db") {
			continue
		}
		x, _ := os.ReadFile(filepath.Join(a, n))
		y, _ := os.ReadFile(filepath.Join(b, n))
		if len(x) < 4096 || len(y) < 4096 {
			t.Fatalf("%s is not in both", n)
		}
		pages := int(binary.LittleEndian.Uint32(x[44:]))
		if other := int(binary.LittleEndian.Uint32(y[44:])); other != pages {
			t.Errorf("%s has %d pages and %d", n, pages, other)
			continue
		}
		wrong := 0
		for p := 1; p < pages; p++ {
			if string(x[p*4096:(p+1)*4096]) != string(y[p*4096:(p+1)*4096]) {
				wrong++
				if wrong < 5 {
					t.Errorf("page %d of %s is not the same: kinds %d and %d, commits %d and %d", p, n, x[p*4096+24], y[p*4096+24], binary.LittleEndian.Uint64(x[p*4096+4:]), binary.LittleEndian.Uint64(y[p*4096+4:]))
				}
			}
		}
		if wrong > 0 {
			t.Errorf("%s: %d of %d pages are not the same", n, wrong, pages)
		}
	}
}

// Rows come in at one end of a table and go at the other, with many clients. The file stops growing.
func TestAQueueStopsGrowing(t *testing.T) {
	t.Parallel()
	s := start(t, t.TempDir())
	exec1(t, s, "main", "CREATE DATABASE x")
	exec1(t, s, "x", "CREATE TABLE job (id BIGINT IDENTITY PRIMARY KEY, body VARCHAR(400))")
	const clients = 8
	work := func(turns int) {
		var all sync.WaitGroup
		for range clients {
			c := s.on(t, "x")
			all.Go(func() {
				defer c.Close()
				for range turns {
					if _, err := c.ExecContext(ctx, "INSERT INTO job (body) VALUES ('"+strings.Repeat("j", 300)+"'), ('"+strings.Repeat("j", 200)+"')"); err != nil {
						t.Error(err)
						return
					}
					if _, err := c.ExecContext(ctx, "DELETE TOP (2) FROM job WITH (READPAST)"); err != nil {
						t.Error(err)
						return
					}
				}
			})
		}
		all.Wait()
	}
	sizes := []space{}
	for range 3 {
		work(400)
		s = settled(t, s)
		sizes = append(sizes, pagesOf(t, filepath.Join(s.folder, "x.db")))
		s = restart(t, s)
	}
	t.Logf("%+v", sizes)
	// All the rows that came would take 440 pages each time.
	if last := sizes[2].pages; last > 150 || last > sizes[0].pages+40 {
		t.Errorf("the file goes on growing: %+v", sizes)
	}
}

// A server that dies after the rows of pages are gone, and before the pages are given back, does not lose
// them: the next commits give them back.
func TestPagesWithoutRowsAfterACrash(t *testing.T) {
	t.Parallel()
	s := start(t, t.TempDir())
	exec1(t, s, "main", "CREATE DATABASE x")
	c := s.on(t, "x")
	exec1(t, s, "x", "CREATE TABLE item (id INT PRIMARY KEY, body VARCHAR(900))", "CREATE TABLE other (id INT PRIMARY KEY)")
	for i := range 20 {
		var rows []string
		for k := range 100 {
			rows = append(rows, fmt.Sprintf("(%d, '%s')", i*100+k, strings.Repeat("i", 800)))
		}
		tdsDo(t, c, "INSERT INTO item VALUES "+strings.Join(rows, ", "))
	}
	tdsDo(t, c, "DELETE FROM item WHERE id < 1900")
	file := filepath.Join(s.folder, "x.db")
	s = settled(t, s)
	was := pagesOf(t, file)
	if was.gone < 300 {
		t.Fatalf("the crash came too late: %+v", was)
	}
	s = restart(t, s)
	for i := range 4 {
		exec1(t, s, "x", fmt.Sprintf("INSERT INTO other VALUES (%d)", i))
	}
	s = settled(t, s)
	now := pagesOf(t, file)
	t.Logf("%+v and then %+v", was, now)
	if now.gone > 1 || now.pages > was.pages {
		t.Errorf("pages are lost: %+v and then %+v", was, now)
	}
}
