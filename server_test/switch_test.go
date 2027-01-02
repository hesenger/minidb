package server

import (
	"fmt"
	"math/rand/v2"
	"sync"
	"testing"
	"time"
)

// A table that is made again on the side, and then takes the place of the rows of another: who reads has the
// rows of one time or none, wherever the server stops.
func TestSwitch(t *testing.T) {
	s, db := freshTDS(t)
	tdsDo(t, db, `CREATE TABLE sale (id BIGINT PRIMARY KEY, item_id BIGINT, qty INT, sold DATETIME, CONSTRAINT ck_sale CHECK (qty >= 0)); CREATE INDEX by_item ON sale (item_id);
		CREATE TABLE n (n INT PRIMARY KEY); INSERT INTO n VALUES (0), (1), (2), (3), (4), (5), (6), (7), (8), (9)`)
	again := `DROP TABLE IF EXISTS sale_new;
		CREATE TABLE sale_new (id BIGINT NOT NULL PRIMARY KEY, item_id BIGINT, gone INT, qty INT, sold DATETIME, CONSTRAINT ck_new CHECK (qty >= 0));
		ALTER TABLE sale_new DROP COLUMN gone;
		CREATE INDEX by_it ON sale_new (item_id);
		INSERT INTO sale_new (id, item_id, qty) SELECT a.n * 100 + b.n * 10 + c.n, c.n, %d FROM n a CROSS JOIN n b CROSS JOIN n c;
		TRUNCATE TABLE sale;
		ALTER TABLE sale_new SWITCH TO sale`
	tdsDo(t, db, fmt.Sprintf(again, 0))
	tdsIs(t, ask(t, db, "SELECT COUNT(*), MAX(qty) FROM sale; SELECT COUNT(*) FROM sale_new; SELECT COUNT(*) FROM sale WHERE item_id = 4"), "1000|0\n--\n0\n--\n100")
	tdsRefused(t, db, 4905, "ALTER TABLE sale_new SWITCH TO sale")
	for round := range 3 {
		var all sync.WaitGroup
		for i := range 4 {
			all.Go(func() {
				for {
					got, err := tryAsk(db, pickOf(rand.New(rand.NewPCG(uint64(i), uint64(time.Now().UnixNano()))), "SELECT COUNT(*) / 1000.0, MAX(qty) - MIN(qty) FROM sale", "SELECT COUNT(*) / 100.0, MAX(qty) - MIN(qty) FROM sale WHERE item_id = 7"))
					if number(err) != -1 {
						t.Error(err)
					}
					if err != nil {
						return
					}
					if got != "1.000000|0" && got != "0.000000|<nil>" {
						t.Errorf("read %s", got)
					}
				}
			})
		}
		done := make(chan int, 1)
		go func() {
			n := 0
			for {
				if _, err := db.Exec(fmt.Sprintf(again, n)); err != nil {
					if number(err) != -1 {
						t.Error(err)
					}
					break
				}
				n++
			}
			done <- n
		}()
		time.Sleep(time.Duration(800+rand.IntN(200)) * time.Millisecond)
		if _, err := db.Exec("SELECT 1"); err != nil {
			t.Fatal(err)
		}
		s.kill()
		all.Wait()
		t.Logf("round %d: %d times", round, <-done)
		s = start(t, s.folder, "--tds", "0")
		db = s.tdsDB(t, "")
		if got := ask(t, db, "SELECT COUNT(*) FROM sale"); got != "1000" && got != "0" {
			t.Errorf("%s rows", got)
		}
		sound(t, s, "x")
	}
}

// A follower has the same tables after it.
func TestSwitchIsFollowed(t *testing.T) {
	a, b := pair(t)
	exec1(t, a, "main", "CREATE DATABASE x")
	exec1(t, a, "x", "CREATE TABLE item (id INT IDENTITY PRIMARY KEY, name TEXT)", "CREATE TABLE side (id INT IDENTITY PRIMARY KEY, name TEXT)", "CREATE INDEX one ON item (name)", "CREATE INDEX two ON side (name)",
		"INSERT INTO side (name) VALUES ('cup'), ('pen')", "ALTER TABLE side SWITCH TO item", "INSERT INTO item (name) VALUES ('hat')", "INSERT INTO side (name) VALUES ('box')")
	c := b.on(t, "x")
	eventually(t, c, "SELECT COUNT(*) FROM side")
	expect(t, c, "1|cup;2|pen;3|hat", "SELECT id, name FROM item ORDER BY id")
	expect(t, c, "3|box", "SELECT id, name FROM side WHERE name = 'box'")
	sound(t, b, "x")
}
