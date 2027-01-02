package server

import (
	"context"
	"database/sql"
	"fmt"
	"math/rand/v2"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// Two tables that are made again on the side and change places with the ones that are read, all in one
// transaction, which also writes down its number.
const sides = `CREATE TABLE sale (id INT NOT NULL PRIMARY KEY, item INT, qty INT, note VARCHAR(40)); CREATE INDEX by_item ON sale (item);
	CREATE TABLE sale_new (id INT NOT NULL PRIMARY KEY, item INT, qty INT, note VARCHAR(40)); CREATE INDEX by_item_new ON sale_new (item);
	CREATE TABLE item (id INT NOT NULL PRIMARY KEY, qty INT, CONSTRAINT item_once UNIQUE (qty, id));
	CREATE TABLE item_new (id INT NOT NULL PRIMARY KEY, qty INT, CONSTRAINT item_new_once UNIQUE (qty, id));
	CREATE TABLE done (id INT PRIMARY KEY, n INT); CREATE TABLE n (n INT PRIMARY KEY)`

var remade = []string{
	"TRUNCATE TABLE sale_new",
	"INSERT INTO sale_new SELECT a.n * 10 + b.n, b.n, $n, 'first' FROM n a CROSS JOIN n b WHERE a.n < 20 AND b.n < 10",
	"INSERT INTO sale_new SELECT 200 + a.n * 10 + b.n, b.n, $n, 'second' FROM n a CROSS JOIN n b WHERE a.n < 30 AND b.n < 10",
	"TRUNCATE TABLE sale",
	"ALTER TABLE sale_new SWITCH TO sale",
	"TRUNCATE TABLE item_new",
	"INSERT INTO item_new SELECT n, $n FROM n",
	"TRUNCATE TABLE item",
	"ALTER TABLE item_new SWITCH TO item",
	"UPDATE done SET n = $n WHERE id = 1",
}

func again(n int) []string {
	return strings.Split(strings.ReplaceAll(strings.Join(remade, "\n"), "$n", fmt.Sprint(n)), "\n")
}

func fillSides(t *testing.T, do func(q string)) {
	t.Helper()
	for _, q := range strings.Split(sides, ";") {
		do(q)
	}
	for i := range 30 {
		do(fmt.Sprintf("INSERT INTO n VALUES (%d)", i))
	}
	do("INSERT INTO done VALUES (1, 0)")
	for _, q := range again(0) {
		do(q)
	}
}

// Every one answers 1 when what it reads is all of one time.
var ofOneTime = []string{
	"SELECT COUNT(*) / 500 * (1 - MAX(qty) + MIN(qty)) FROM sale",
	"SELECT COUNT(*) / 50 * (1 - MAX(qty) + MIN(qty)) FROM sale WHERE item = 7",
	"SELECT COUNT(*) / 500 FROM sale s JOIN item i ON i.qty = s.qty AND i.id = s.item JOIN done d ON d.n = s.qty",
	"SELECT COUNT(*) / 30 FROM item WHERE qty = (SELECT n FROM done WHERE id = 1)",
	"SELECT 1 - (SELECT COUNT(*) FROM sale_new) - (SELECT COUNT(*) FROM item_new)",
	"SELECT COUNT(*) / 30 FROM item i CROSS APPLY (SELECT TOP 1 s.qty FROM sale s WHERE s.item = i.id % 10 ORDER BY s.id DESC) x WHERE x.qty = i.qty",
}

// Who reads finds the tables of one time and does not wait, whatever becomes of the transactions and of the server.
func TestSwitchInATransaction(t *testing.T) {
	s, db := freshTDS(t)
	fillSides(t, func(q string) { tdsDo(t, db, q) })

	// It sees what it did, and the others do not.
	tx, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	for _, q := range again(5) {
		tdsDo(t, tx, q)
	}
	tdsDo(t, tx, "UPDATE STATISTICS sale")
	tdsIs(t, ask(t, tx, "SELECT COUNT(*), MIN(qty) FROM sale; SELECT COUNT(*) FROM sale_new; SELECT COUNT(*) FROM sale WHERE item = 4"), "500|5\n--\n0\n--\n50")
	for _, q := range ofOneTime {
		tdsIs(t, ask(t, db, q), "1")
		tdsIs(t, ask(t, tx, q), "1")
	}
	tdsIs(t, ask(t, db, "SELECT MAX(qty) FROM sale"), "0")
	tdsRefused(t, db, 1222, "SET LOCK_TIMEOUT 50; INSERT INTO sale VALUES (900, 1, 1, 'x')")
	// Only SWITCH: nothing else changes what a table is there.
	if _, err := tryAsk(tx, "ALTER TABLE sale ADD more INT"); err == nil || !strings.Contains(err.Error(), "outside a transaction") {
		t.Errorf("%v", err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	tdsIs(t, ask(t, db, "SELECT MAX(qty), COUNT(*) FROM sale; SELECT COUNT(*) FROM sale_new"), "5|500\n--\n0")

	// As far as a savepoint, and in a batch that fails.
	tdsDo(t, db, "BEGIN TRAN; DELETE FROM done; SAVE TRAN here; TRUNCATE TABLE item_new; TRUNCATE TABLE item; ALTER TABLE item_new SWITCH TO item; INSERT INTO item VALUES (1, 1); ROLLBACK TRAN here; INSERT INTO done VALUES (1, 5); COMMIT")
	tdsIs(t, ask(t, db, "SELECT COUNT(*), MAX(qty) FROM item"), "30|5")
	tdsRefused(t, db, 2627, "SET XACT_ABORT ON; BEGIN TRAN; "+strings.Join(again(6), "; ")+"; INSERT INTO done VALUES (1, 1); COMMIT")
	tdsIs(t, ask(t, db, "SET XACT_ABORT OFF; SELECT COUNT(*), MAX(qty) FROM sale"), "500|5")
	for _, q := range ofOneTime {
		tdsIs(t, ask(t, db, q), "1")
	}

	var last atomic.Int64
	last.Store(10)
	for round := range 4 {
		var all sync.WaitGroup
		var reads, switched, refused atomic.Int64
		for i := range 4 {
			all.Go(func() {
				r := rand.New(rand.NewPCG(uint64(i), uint64(time.Now().UnixNano())))
				for {
					q := pickOf(r, ofOneTime...)
					got, err := tryAsk(db, q)
					if err != nil {
						if number(err) != -1 {
							t.Error(err)
						}
						return
					}
					if got != "1" {
						t.Errorf("%s: %s", q, got)
					}
					reads.Add(1)
				}
			})
		}
		for range 2 {
			all.Go(func() {
				for {
					n := int(last.Add(1))
					qs := again(n)
					switch n % 5 {
					case 0: // The client leaves in the middle.
						c, err := db.Conn(ctx)
						if err != nil {
							return
						}
						_, err = c.ExecContext(ctx, "BEGIN TRAN; "+strings.Join(qs[:3+n%7], "; "))
						c.Raw(func(any) error { return sql.ErrConnDone })
						c.Close()
						if err != nil && number(err) == -1 {
							return
						}
						continue
					case 1:
						qs = append(qs, "ROLLBACK")
					default:
						qs = append(qs, "COMMIT")
					}
					_, err := db.Exec("SET XACT_ABORT ON; BEGIN TRAN; " + strings.Join(qs, "; "))
					switch {
					case err == nil:
						switched.Add(1)
					case number(err) == 1205:
						refused.Add(1)
					case number(err) == -1:
						return
					default:
						t.Error(err)
					}
				}
			})
		}
		time.Sleep(time.Duration(900+rand.IntN(300)) * time.Millisecond)
		s.kill()
		all.Wait()
		t.Logf("round %d: %d transactions, %d that gave way, %d reads", round, switched.Load(), refused.Load(), reads.Load())
		s = start(t, s.folder, "--tds", "0")
		db = s.tdsDB(t, "")
		for _, q := range ofOneTime {
			if got := ask(t, db, q); got != "1" {
				t.Errorf("round %d: %s: %s", round, q, got)
			}
		}
		sound(t, s, "x")
	}
}

// Two that make the same tables again go one after the other: TRUNCATE has the table alone from the start, so none
// has to give way, and nothing that they did is lost.
func TestTwoMakeTheSameTablesAgain(t *testing.T) {
	t.Parallel()
	s, db := freshTDS(t)
	fillSides(t, func(q string) { tdsDo(t, db, q) })
	tdsDo(t, db, "CREATE TABLE made (n INT PRIMARY KEY)")
	const times = 60
	var all sync.WaitGroup
	for who := range 2 {
		all.Go(func() {
			for i := range times {
				n := 1 + who*times + i
				if _, err := db.Exec(fmt.Sprintf("SET XACT_ABORT ON; BEGIN TRAN; %s; INSERT INTO made VALUES (%d); COMMIT", strings.Join(again(n), "; "), n)); err != nil {
					t.Errorf("%d: %v", n, err)
				}
			}
		})
	}
	done := make(chan bool)
	go func() { all.Wait(); close(done) }()
	for reading := true; reading; {
		select {
		case <-done:
			reading = false
		default:
		}
		for _, q := range ofOneTime {
			if got := ask(t, db, q); got != "1" {
				t.Errorf("%s: %s", q, got)
			}
		}
	}
	tdsIs(t, ask(t, db, "SELECT COUNT(*) FROM made"), fmt.Sprint(2*times))
	wholeSides(t, "after both", s)
}

// Who writes in a table that a transaction truncated waits for its end, and who reads does not.
func TestTruncateHasTheTableAlone(t *testing.T) {
	t.Parallel()
	_, db := freshTDS(t)
	tdsDo(t, db, "CREATE TABLE item (id INT PRIMARY KEY, qty INT)")
	for _, rows := range []string{"", "1;2"} {
		for _, end := range []string{"COMMIT", "ROLLBACK"} {
			tdsDo(t, db, "DELETE FROM item")
			if rows != "" {
				tdsDo(t, db, "INSERT INTO item VALUES (1, 1), (2, 2)")
			}
			tx, err := db.Conn(ctx)
			if err != nil {
				t.Fatal(err)
			}
			tdsDo(t, tx, "BEGIN TRAN; TRUNCATE TABLE item")
			tdsIs(t, ask(t, db, "SET LOCK_TIMEOUT 50; SELECT COUNT(*) FROM item; SET LOCK_TIMEOUT -1"), fmt.Sprint(len(strings.Split(rows, ";"))/2*2))
			tdsRefused(t, db, 1222, "SET LOCK_TIMEOUT 50; INSERT INTO item VALUES (7, 7)")
			tdsRefused(t, db, 1222, "SET LOCK_TIMEOUT 50; TRUNCATE TABLE item")
			added := make(chan error)
			go func() { _, err := db.Exec("SET LOCK_TIMEOUT -1; INSERT INTO item VALUES (8, 8)"); added <- err }()
			select {
			case err := <-added:
				t.Errorf("did not wait: %v", err)
			case <-time.After(100 * time.Millisecond):
			}
			tdsDo(t, tx, end)
			if err := <-added; err != nil {
				t.Error(err)
			}
			want := "8"
			if end == "ROLLBACK" && rows != "" {
				want = rows + ";8"
			}
			tdsIs(t, ask(t, db, "SELECT STRING_AGG(CAST(id AS VARCHAR(9)), ';') WITHIN GROUP (ORDER BY id) FROM item"), want)
			tx.Close()
		}
	}
	// Alone as its own transaction it waits for who wrote before.
	tx, err := db.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Close()
	tdsDo(t, tx, "BEGIN TRAN; INSERT INTO item VALUES (9, 9)")
	tdsRefused(t, db, 1222, "SET LOCK_TIMEOUT 50; TRUNCATE TABLE item")
	tdsDo(t, tx, "COMMIT")
	tdsDo(t, db, "SET LOCK_TIMEOUT -1; TRUNCATE TABLE item")
	tdsIs(t, ask(t, db, "SELECT COUNT(*) FROM item"), "0")
}

// switchOn goes on making the tables again until the server goes away or `stop` is closed.
func switchOn(t *testing.T, db *sql.DB, stop chan bool) (wait func()) {
	t.Helper()
	var all sync.WaitGroup
	all.Go(func() {
		for n := 1; ; n++ {
			select {
			case <-stop:
				return
			default:
			}
			limit, cancel := context.WithTimeout(ctx, 10*time.Second)
			_, err := db.ExecContext(limit, "SET XACT_ABORT ON; BEGIN TRAN; "+strings.Join(again(n), "; ")+"; COMMIT")
			cancel()
			if err != nil {
				return
			}
		}
	})
	return all.Wait
}

func wholeSides(t *testing.T, who string, s *server) {
	t.Helper()
	db := s.tdsDB(t, "")
	for _, q := range ofOneTime {
		if got := ask(t, db, q); got != "1" {
			t.Errorf("%s: %s: %s", who, q, got)
		}
	}
	sound(t, s, "x")
}

// Each node has all of a transaction or nothing, whenever they stop.
func TestSwitchInATransactionIsFollowed(t *testing.T) {
	a, db := freshTDS(t)
	b := start(t, filepath.Join(t.TempDir(), "b"), "--join", tokenOf(t, a.folder), "--tds", "0")
	inSync(t, a)
	fillSides(t, func(q string) { tdsDo(t, db, q) })
	for round := range 4 {
		wait := switchOn(t, db, make(chan bool))
		time.Sleep(time.Duration(300+rand.IntN(700)) * time.Millisecond)
		if round%2 == 0 {
			b.kill()
			a.kill()
		} else {
			a.kill()
			b.kill()
		}
		wait()
		if strings.Count(planOf(t, a.folder), "in-sync") == 2 {
			wholeSides(t, "the follower", alone(t, b.folder, "--tds", "0"))
		}
		a, b = start(t, a.folder, "--tds", "0"), start(t, b.folder, "--tds", "0")
		inSync(t, a)
		wholeSides(t, "the leader", a)
		db = a.tdsDB(t, "")
		t.Logf("round %d: as far as %s", round, ask(t, db, "SELECT n FROM done"))
	}
}

// A full backup in the middle of them, with the log after it, gives back one time.
func TestSwitchInATransactionIsBackedUp(t *testing.T) {
	t.Parallel()
	a, db := freshTDS(t)
	fillSides(t, func(q string) { tdsDo(t, db, q) })
	stop := make(chan bool)
	wait := switchOn(t, db, stop)
	place, k := backUp(t, a.folder)
	time.Sleep(3 * time.Second)
	close(stop)
	wait()
	backedUp(t, a)
	want := ask(t, db, "SELECT n FROM done")
	a.kill()
	s := start(t, restore(t, k, place), "--tds", "0")
	wholeSides(t, "the restored one", s)
	if got := ask(t, s.tdsDB(t, ""), "SELECT n FROM done"); got != want || want == "0" {
		t.Errorf("%s and not %s", got, want)
	}
}
