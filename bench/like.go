package main

import (
	"database/sql"
	"fmt"
	"math/rand/v2"
	"os"
	"slices"
	"strings"
	"time"
)

// like measures LIKE beside `=`, where both read all of a table of `count` rows, without an index, and then
// the first rows and the last one of all of them in the order of a text, beside the order of its bytes.
func like(program string, count int) {
	folder, err := os.MkdirTemp("", "bench")
	check(err)
	atQuit = append(atQuit, func() { os.RemoveAll(folder) })
	s := start(program, folder)
	defer s.stop()
	db, err := sql.Open("pgx", "postgres://x@"+s.address+"/main?sslmode=disable")
	check(err)
	defer db.Close()
	c := connect(db, "firecrest", 0)
	defer c.Close()
	_, err = c.ExecContext(ctx, "CREATE TABLE item (id INT PRIMARY KEY, name VARCHAR(80), qty INT)")
	check(err)
	words := strings.Fields("blue Café small maçã large tea São cup wooden chair paper bag Ação old lamp green glass João box")
	r := rand.New(rand.NewPCG(1, 1))
	var b strings.Builder
	for from := 0; from < count; from += 1000 {
		b.Reset()
		b.WriteString("INSERT INTO item VALUES ")
		for i := from; i < min(from+1000, count); i++ {
			if i > from {
				b.WriteString(",")
			}
			fmt.Fprintf(&b, "(%d, '%s %s %s %d', %d)", i, words[r.IntN(len(words))], words[r.IntN(len(words))], words[r.IntN(len(words))], i, i%100)
		}
		_, err = c.ExecContext(ctx, b.String())
		check(err)
	}
	fmt.Printf("\n%d rows, the middle one of 41 runs\n", count)
	var asks []string
	for _, where := range []string{
		"name = 'blue tea cup 7'", "name LIKE 'zebra%'", "name LIKE 'blue tea%'", "name LIKE '%zebra%'", "name LIKE '%lamp%'", "name LIKE '%acao%'", "name LIKE '%77'", "name LIKE '%tea%cup%'",
		"name LIKE '%[0-9]99'", "name LIKE '%_zebra%'", "name COLLATE Latin1_General_BIN2 LIKE '%zebra%'",
	} {
		asks = append(asks, "SELECT COUNT(*) FROM item WHERE "+where)
	}
	for _, by := range []string{"name", "name COLLATE Latin1_General_BIN2"} {
		asks = append(asks, "SELECT id FROM item ORDER BY "+by+" LIMIT 1", fmt.Sprintf("SELECT id FROM item ORDER BY %s LIMIT 1 OFFSET %d", by, count-1))
	}
	for _, ask := range asks {
		var took []time.Duration
		n := 0
		for range 41 {
			began := time.Now()
			check(c.QueryRowContext(ctx, ask).Scan(&n))
			took = append(took, time.Since(began))
		}
		slices.Sort(took)
		fmt.Printf("%-85s %7.1f ms %8d\n", strings.TrimPrefix(ask, "SELECT COUNT(*) FROM item WHERE "), float64(took[20].Microseconds())/1000, n)
	}
}
