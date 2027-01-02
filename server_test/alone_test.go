package server

import (
	"database/sql"
	"fmt"
	"math/rand/v2"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// Who has a table alone takes no locks of its rows and keys. So all that looks for one there has to share the table.

const shops = `CREATE TABLE shop (id INT PRIMARY KEY, boss INT);
	CREATE TABLE shop_new (id INT PRIMARY KEY, boss INT);
	CREATE TABLE sale (id INT PRIMARY KEY, shop INT, CONSTRAINT of_shop FOREIGN KEY (shop) REFERENCES shop (id)%[1]s);
	CREATE TABLE sale_new (id INT PRIMARY KEY, shop INT, CONSTRAINT new_of_shop FOREIGN KEY (shop) REFERENCES shop (id)%[1]s);
	CREATE TABLE visit (id INT IDENTITY PRIMARY KEY, shop INT, CONSTRAINT visit_of_shop FOREIGN KEY (shop) REFERENCES shop (id)%[1]s)`

func shopsOf(t *testing.T, rule string) (*server, *sql.DB) {
	t.Helper()
	s, db := freshTDS(t)
	for _, q := range strings.Split(fmt.Sprintf(shops, rule), ";") {
		tdsDo(t, db, q)
	}
	return s, db
}

// The four ways to have `shop` alone: SWITCH of a table that refers to it holds it too, and what is refused keeps its locks.
var alones = []string{
	"ALTER TABLE sale_new SWITCH TO sale",
	"TRUNCATE TABLE shop",
	"ALTER TABLE shop_new SWITCH TO shop",
	"ALTER TABLE shop SWITCH TO shop_new",
}

func haveAlone(t *testing.T, c *sql.Conn, how string) {
	t.Helper()
	_, err := c.ExecContext(ctx, how)
	if err != nil && number(err) != 4712 && number(err) != 4967 {
		t.Fatal(how, err)
	}
}

func TestForeignKeyOfATableThatOneHasAlone(t *testing.T) {
	t.Parallel()
	_, db := shopsOf(t, "")
	one, two := connOf(t, db), connOf(t, db)
	tdsDo(t, two, "SET LOCK_TIMEOUT 50")
	reset := func() {
		t.Helper()
		tdsDo(t, db, "DELETE FROM visit; DELETE FROM sale; DELETE FROM sale_new; DELETE FROM shop_new; DELETE FROM shop; INSERT INTO shop VALUES (1, 1), (2, 1)")
	}
	for _, how := range alones {
		// First who has it alone and takes the key away.
		for _, end := range []string{"COMMIT", "ROLLBACK"} {
			reset()
			tdsDo(t, one, "BEGIN TRAN")
			haveAlone(t, one, how)
			tdsDo(t, one, "DELETE FROM shop WHERE id = 1")
			for _, q := range []string{"INSERT INTO visit (shop) VALUES (1)", "INSERT INTO visit (shop) VALUES (2)", "INSERT INTO shop VALUES (1, 1)", "UPDATE shop SET boss = 2",
				"BEGIN TRAN; SELECT id FROM shop WITH (UPDLOCK) WHERE id = 2; COMMIT", "BEGIN TRAN; SELECT id FROM shop WITH (UPDLOCK, HOLDLOCK) WHERE id = 7; COMMIT"} {
				tdsRefused(t, two, 1222, q)
				two.ExecContext(ctx, "IF @@TRANCOUNT > 0 ROLLBACK")
			}
			later := make(chan error)
			go func() { _, err := db.Exec("INSERT INTO visit (shop) VALUES (1)"); later <- err }()
			time.Sleep(30 * time.Millisecond)
			tdsDo(t, one, end)
			if err := <-later; (end == "COMMIT") != (err != nil) || err != nil && number(err) != 547 {
				t.Errorf("%s, %s: %v", how, end, err)
			}
		}
		// First who refers to the key.
		reset()
		tdsDo(t, one, "BEGIN TRAN; INSERT INTO visit (shop) VALUES (1)")
		tdsRefused(t, two, 1222, how)
		later := make(chan error)
		go func() {
			c := connOf(t, db)
			c.ExecContext(ctx, "BEGIN TRAN")
			c.ExecContext(ctx, how)
			_, err := c.ExecContext(ctx, "DELETE FROM shop WHERE id = 1")
			c.ExecContext(ctx, "COMMIT")
			later <- err
		}()
		time.Sleep(30 * time.Millisecond)
		tdsDo(t, one, "COMMIT")
		if err := <-later; number(err) != 547 {
			t.Errorf("%s: %v", how, err)
		}
	}
}

func connOf(t *testing.T, db *sql.DB) *sql.Conn {
	t.Helper()
	c, err := db.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	return c
}

// Many at the same time, with each rule for the keys that leave: no row is ever left that refers to none.
func TestNoForeignKeyGetsPast(t *testing.T) {
	for _, rule := range []string{"", " ON DELETE CASCADE ON UPDATE CASCADE", " ON DELETE SET NULL"} {
		t.Run(strings.TrimSpace("rule"+rule), func(t *testing.T) {
			t.Parallel()
			s, db := shopsOf(t, rule)
			tdsDo(t, db, "INSERT INTO shop SELECT n, n FROM (VALUES (0), (1), (2), (3), (4), (5), (6), (7)) v (n)")
			orphans := []string{
				"SELECT COUNT(*) FROM visit v LEFT JOIN shop s ON s.id = v.shop WHERE v.shop IS NOT NULL AND s.id IS NULL",
				"SELECT COUNT(*) FROM sale v LEFT JOIN shop s ON s.id = v.shop WHERE v.shop IS NOT NULL AND s.id IS NULL",
			}
			var next atomic.Int64
			var did, gaveWay [3]atomic.Int64
			until := time.Now().Add(4 * time.Second)
			seed := rand.Uint64()
			t.Logf("seed %d", seed)
			var all sync.WaitGroup
			for who := range 6 {
				c := connOf(t, db)
				all.Go(func() {
					r := rand.New(rand.NewPCG(seed, uint64(who)))
					kind := who % 3
					for time.Now().Before(until) {
						k := r.IntN(8)
						var qs []string
						switch kind {
						case 0: // Refers to a key.
							qs = []string{fmt.Sprintf("INSERT INTO visit (shop) VALUES (%d)", k), fmt.Sprintf("UPDATE visit SET shop = %d WHERE id %% 5 = %d", r.IntN(8), k%5)}
							if r.IntN(3) == 0 {
								qs = append(qs, fmt.Sprintf("SELECT id FROM shop WITH (UPDLOCK) WHERE id = %d", r.IntN(8)))
							}
						case 1: // Has the table alone, and takes keys away or brings them.
							qs = []string{"DELETE FROM sale", alones[r.IntN(len(alones))], fmt.Sprintf("DELETE FROM shop WHERE id = %d", k), fmt.Sprintf("INSERT INTO shop VALUES (%d, 0)", r.IntN(8))}
							if strings.Contains(rule, "UPDATE") {
								qs = append(qs, fmt.Sprintf("UPDATE shop SET id = %d WHERE id = %d", r.IntN(8), r.IntN(8)))
							}
						case 2: // Makes the rows that refer again.
							qs = []string{"TRUNCATE TABLE sale_new", fmt.Sprintf("INSERT INTO sale_new VALUES (%d, %d)", next.Add(1), k), "TRUNCATE TABLE sale", "ALTER TABLE sale_new SWITCH TO sale", fmt.Sprintf("DELETE FROM visit WHERE id %% 7 = %d", r.IntN(7)), fmt.Sprintf("DELETE FROM shop WHERE id = %d", r.IntN(8)), fmt.Sprintf("INSERT INTO shop VALUES (%d, 0)", r.IntN(8))}
						}
						c.ExecContext(ctx, "BEGIN TRAN")
						lost := false
						for _, q := range qs {
							_, err := c.ExecContext(ctx, q)
							if err == nil {
								continue
							}
							switch number(err) {
							case 547, 2627, 4712, 4967, 4905:
							case 1205:
								lost = true
							default:
								t.Errorf("%s: %v", q, err)
							}
							if lost {
								break
							}
						}
						if lost {
							gaveWay[kind].Add(1)
							c.ExecContext(ctx, "IF @@TRANCOUNT > 0 ROLLBACK")
							continue
						}
						if _, err := c.ExecContext(ctx, []string{"COMMIT", "COMMIT", "COMMIT", "ROLLBACK"}[r.IntN(4)]); err != nil {
							t.Error(err)
						}
						did[kind].Add(1)
					}
				})
			}
			looks := 0
			for time.Now().Before(until) {
				for _, q := range orphans {
					if got := ask(t, db, q); got != "0" {
						t.Fatalf("%s: %s", q, got)
					}
				}
				looks++
			}
			all.Wait()
			for _, q := range orphans {
				tdsIs(t, ask(t, db, q), "0")
			}
			sound(t, s, "x")
			for i := range did {
				if did[i].Load() < 2 {
					t.Errorf("kind %d ended only %d times", i, did[i].Load())
				}
				t.Logf("kind %d: %d ended, %d gave way", i, did[i].Load(), gaveWay[i].Load())
			}
			t.Logf("%d looks", looks)
		})
	}
}
