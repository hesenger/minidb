package server

import (
	"bytes"
	"fmt"
	"math/rand/v2"
	"strings"
	"syscall"
	"testing"
	"time"
)

// A file of some megabytes goes and comes back whole, by both protocols.
func TestLongValues(t *testing.T) {
	s, db := freshTDS(t)
	p := s.pool(t, 2)
	must(t, p, "CREATE TABLE doc (id INT PRIMARY KEY, name VARCHAR(50), body VARBINARY(MAX), note VARCHAR(MAX), hash BINARY(4), code UUID)")
	file := make([]byte, 5_000_000)
	for i := range file {
		file[i] = byte(rand.Uint32())
	}
	note := strings.Repeat("añ€😀", 50_000)
	must(t, p, "INSERT INTO doc VALUES ($1, $2, $3, $4, $5, $6)", 1, "pg", file, note, []byte{1, 2, 3, 4}, "aabbccdd-0011-2233-4455-66778899aabb")
	tdsDo(t, db, "INSERT INTO doc VALUES (@p1, @p2, @p3, @p4, 0x0102, 'AABBCCDD-0011-2233-4455-66778899AABB')", 2, "tds", file, note)
	tdsDo(t, db, "INSERT INTO doc (id, body) VALUES (3, 0x), (4, NULL)")
	same := func(where string, body []byte, text string) {
		t.Helper()
		if !bytes.Equal(body, file) || text != note {
			t.Errorf("%s: %d bytes and %d of text came back other", where, len(body), len(text))
		}
	}
	for id := 1; id <= 2; id++ {
		var body []byte
		var text string
		if err := p.QueryRow(ctx, "SELECT body, note FROM doc WHERE id = $1", id).Scan(&body, &text); err != nil {
			t.Fatal(err)
		}
		same("postgres", body, text)
		if err := db.QueryRowContext(ctx, "SELECT body, note FROM doc WHERE id = @p1", id).Scan(&body, &text); err != nil {
			t.Fatal(err)
		}
		same("tds", body, text)
	}
	tdsIs(t, ask(t, db, "SELECT CONVERT(VARCHAR(20), hash, 1), CONVERT(VARCHAR(20), hash, 2) FROM doc WHERE id < 3 ORDER BY id"), "0x01020304|01020304\n0x01020000|01020000")
	tdsIs(t, ask(t, db, "SELECT id FROM doc WHERE hash = @p1", []byte{1, 2, 3, 4}), "1")
	tdsIs(t, ask(t, db, "SELECT COUNT(*) FROM doc WHERE body = @p1", file), "2")
	tdsIs(t, ask(t, db, "SELECT id, CASE WHEN body IS NULL THEN 'none' ELSE 'some' END FROM doc WHERE id > 2 ORDER BY id"), "3|some\n4|none")
	rows, err := db.QueryContext(ctx, "SELECT body, hash FROM doc")
	if err != nil {
		t.Fatal(err)
	}
	kinds, _ := rows.ColumnTypes()
	rows.Close()
	if kinds[0].DatabaseTypeName() != "VARBINARY" || kinds[1].DatabaseTypeName() != "BINARY" {
		t.Errorf("types %s and %s", kinds[0].DatabaseTypeName(), kinds[1].DatabaseTypeName())
	}
	if _, err := p.Exec(ctx, "INSERT INTO doc (id, hash) VALUES (9, $1)", []byte{1, 2, 3, 4, 5}); err == nil {
		t.Error("five bytes in BINARY(4)")
	}
	var a, b string
	if err := p.QueryRow(ctx, "SELECT NEWID(), gen_random_uuid()").Scan(&a, &b); err != nil || a == b || len(a) != 36 {
		t.Error(a, b, err)
	}
}

// Long values that change while nodes and servers die are in both nodes, whole.
func TestLongValuesAfterKills(t *testing.T) {
	a, b := pair(t)
	exec1(t, a, "main", "CREATE TABLE doc (id INT PRIMARY KEY, n INT, body VARCHAR(MAX))", "CREATE INDEX by_body ON doc (body)")
	for round := range 4 {
		c := a.on(t, "main")
		done := make(chan int)
		go func() {
			n := 0
			for ; ; n++ {
				id := round*1000 + n
				body := strings.Repeat(fmt.Sprintf("%d,", id), 1+rand.IntN(3000))
				if _, err := c.Exec(ctx, "INSERT INTO doc VALUES ($1, 0, $2)", id, body); err != nil {
					break
				}
				if _, err := c.Exec(ctx, "UPDATE doc SET n = 1 WHERE id = $1", id); err != nil {
					break
				}
				if n%3 == 0 {
					if _, err := c.Exec(ctx, "UPDATE doc SET body = $2 WHERE id = $1", id, fmt.Sprintf("%d,", id)); err != nil {
						break
					}
				}
				if n%5 == 4 {
					if _, err := c.Exec(ctx, "DELETE FROM doc WHERE id = $1", id-2); err != nil {
						break
					}
				}
			}
			done <- n
		}()
		watch := b.on(t, "main")
		for len(values(t, watch, "SELECT id FROM doc WHERE id > "+fmt.Sprint(round*1000+60))) == 0 {
			time.Sleep(20 * time.Millisecond)
		}
		dies := []*server{a, b}[round%2]
		signal(dies, syscall.SIGKILL)
		if dies == b {
			signal(a, syscall.SIGKILL)
			a.cmd.Wait()
		}
		<-done
		dies.cmd.Wait()
		if dies == a {
			a = restart(t, a)
		} else {
			a, b = restart(t, a), restart(t, b)
		}
		inSync(t, a)
	}
	a.kill()
	b.kill()
	got := []string{}
	for _, s := range []*server{a, b} {
		one := alone(t, s.folder)
		sound(t, one, "main")
		c := one.on(t, "main")
		rows, err := c.Query(ctx, "SELECT id, body FROM doc ORDER BY id")
		if err != nil {
			t.Fatal(err)
		}
		all := strings.Builder{}
		for rows.Next() {
			var id int
			var body string
			if err := rows.Scan(&id, &body); err != nil {
				t.Fatal(err)
			}
			if strings.Trim(strings.ReplaceAll(body, fmt.Sprintf("%d,", id), ""), " ") != "" {
				t.Errorf("%d has the text of another", id)
			}
			fmt.Fprintf(&all, "%d:%d;", id, len(body))
		}
		got = append(got, all.String())
	}
	if got[0] != got[1] || len(got[0]) < 1000 {
		t.Errorf("the nodes differ:\n%.300s\n%.300s", got[0], got[1])
	}
	// And in a backup of it.
	one := start(t, a.folder)
	place, k := backUp(t, one.folder)
	backedUp(t, one)
	one.kill()
	s := start(t, restore(t, k, place))
	if n := values(t, s.on(t, "main"), "SELECT COUNT(*) FROM doc"); n != fmt.Sprint(strings.Count(got[0], ";")) {
		t.Errorf("%s rows after the restore", n)
	}
}
