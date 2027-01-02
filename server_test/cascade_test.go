package server

import (
	"errors"
	"fmt"
	"math/rand/v2"
	"sync"
	"testing"
	"time"

	mssql "github.com/microsoft/go-mssqldb"
)

const chain = `CREATE TABLE shop (id INT PRIMARY KEY, name VARCHAR(20));
CREATE TABLE sale (id INT PRIMARY KEY, shop INT CONSTRAINT fk_shop REFERENCES shop (id) ON DELETE CASCADE ON UPDATE CASCADE, note VARCHAR(20));
CREATE TABLE line (id INT IDENTITY PRIMARY KEY, sale INT NOT NULL, CONSTRAINT fk_sale FOREIGN KEY (sale) REFERENCES sale (id) ON DELETE CASCADE);
CREATE TABLE visit (id INT IDENTITY PRIMARY KEY, shop INT CONSTRAINT fk_visit REFERENCES shop (id) ON DELETE SET NULL ON UPDATE SET NULL);`

// A row takes with it the ones that refer to it, which are not counted, and waits for who is changing them.
func TestCascade(t *testing.T) {
	_, db := freshTDS(t)
	tdsDo(t, db, chain)
	tdsDo(t, db, "INSERT INTO shop VALUES (1, 'a'), (2, 'b'), (3, 'c'); INSERT INTO sale VALUES (10, 1, ''), (11, 1, ''), (20, 2, ''); INSERT INTO line (sale) VALUES (10), (10), (11), (20); INSERT INTO visit (shop) VALUES (1), (2)")
	tdsIs(t, ask(t, db, "DELETE FROM shop WHERE id = 1; SELECT @@ROWCOUNT; SELECT id FROM sale; SELECT sale FROM line; SELECT shop FROM visit ORDER BY id"), "1\n--\n20\n--\n20\n--\n<nil>\n2")
	tdsIs(t, ask(t, db, "BEGIN TRAN; DELETE FROM shop; SELECT COUNT(*) FROM line; ROLLBACK; SELECT COUNT(*) FROM line"), "0\n--\n1")

	c, _ := db.Conn(ctx)
	defer c.Close()
	// The sale goes to another shop, so it stays.
	tdsDo(t, c, "BEGIN TRAN; UPDATE sale SET shop = 3, note = 'moved' WHERE id = 20")
	done := make(chan error, 1)
	go func() { _, err := db.Exec("DELETE FROM shop WHERE id = 2"); done <- err }()
	select {
	case <-done:
		t.Error("it did not wait")
	case <-time.After(300 * time.Millisecond):
	}
	tdsDo(t, c, "COMMIT")
	if err := <-done; err != nil {
		t.Error(err)
	}
	tdsIs(t, ask(t, db, "SELECT id, shop, note FROM sale; SELECT COUNT(*) FROM line"), "20|3|moved\n--\n1")
	// A table that is made while a row leaves waits, and does not refer to it.
	tdsDo(t, c, "BEGIN TRAN; DELETE FROM shop WHERE id = 3")
	go func() {
		_, err := db.Exec("CREATE TABLE part (shop INT REFERENCES shop (id) ON DELETE CASCADE); INSERT INTO part VALUES (3)")
		done <- err
	}()
	time.Sleep(200 * time.Millisecond)
	tdsDo(t, c, "COMMIT")
	var e mssql.Error
	if err := <-done; !errors.As(err, &e) || e.Number != 547 {
		t.Errorf("the row that refers to one that left: %v", err)
	}
	tdsRefused(t, db, 1785, "ALTER TABLE shop ADD sale INT REFERENCES sale (id) ON DELETE CASCADE")
}

// Nothing refers to a row that is not there, whatever many do at the same time and wherever the server stops.
func TestCascadesAtOnce(t *testing.T) {
	s, db := freshTDS(t)
	tdsDo(t, db, chain)
	for round := range 4 {
		if round == 2 {
			tdsDo(t, db, "CREATE INDEX by_shop ON sale (shop); CREATE INDEX by_sale ON line (sale); CREATE INDEX by_visit ON visit (shop)")
		}
		var all sync.WaitGroup
		var changed sync.Map
		for i := range 8 {
			all.Go(func() {
				r := rand.New(rand.NewPCG(uint64(round), uint64(i)))
				c, err := db.Conn(ctx)
				if err != nil {
					return
				}
				defer c.Close()
				for {
					q := "BEGIN TRAN;"
					for range 1 + r.IntN(4) {
						shop, sale := r.IntN(12), r.IntN(60)
						q += pickOf(r,
							fmt.Sprintf("IF NOT EXISTS (SELECT 1 FROM shop WHERE id = %d) INSERT INTO shop VALUES (%[1]d, 'x');", shop),
							fmt.Sprintf("IF NOT EXISTS (SELECT 1 FROM shop WHERE id = %d) INSERT INTO shop VALUES (%[1]d, 'x');", shop),
							fmt.Sprintf("INSERT INTO sale VALUES (%d, %d, ''); INSERT INTO line (sale) VALUES (%[1]d), (%[1]d);", sale, shop),
							fmt.Sprintf("INSERT INTO visit (shop) VALUES (%d);", shop),
							fmt.Sprintf("UPDATE sale SET shop = %d, note = 'moved' WHERE id = %d;", shop, sale),
							fmt.Sprintf("UPDATE sale SET note = 'seen' WHERE id %% 5 = %d;", r.IntN(5)),
							fmt.Sprintf("DELETE FROM sale WHERE id = %d;", sale),
							fmt.Sprintf("UPDATE shop SET id = %d WHERE id = %d;", r.IntN(12), shop),
							fmt.Sprintf("DELETE FROM shop WHERE id = %d;", shop),
							fmt.Sprintf("DELETE FROM shop WHERE id %% 4 = %d;", r.IntN(4)),
						)
					}
					_, err := c.ExecContext(ctx, q+pickOf(r, "COMMIT", "COMMIT", "COMMIT", "ROLLBACK"))
					var e mssql.Error
					switch {
					case err == nil:
						changed.Store(r.Uint64(), true)
					case !errors.As(err, &e):
						return
					case e.Number != 547 && e.Number != 2627 && e.Number != 1205 && e.Number != 1222 && e.Number != 3902 && e.Number != 3903:
						t.Error(err)
						return
					}
					if _, err := c.ExecContext(ctx, "IF @@TRANCOUNT > 0 ROLLBACK"); err != nil {
						return
					}
				}
			})
		}
		time.Sleep(1500 * time.Millisecond)
		if _, err := db.Exec("SELECT 1"); err != nil {
			t.Fatal(err)
		}
		s.kill()
		all.Wait()
		s = start(t, s.folder, "--tds", "0")
		db = s.tdsDB(t, "")
		n := 0
		changed.Range(func(any, any) bool { n++; return true })
		t.Logf("%d transactions, %s rows", n, ask(t, db, "SELECT (SELECT COUNT(*) FROM shop), (SELECT COUNT(*) FROM sale), (SELECT COUNT(*) FROM line), (SELECT COUNT(*) FROM visit WHERE shop IS NOT NULL)"))
		tdsIs(t, ask(t, db, `SELECT COUNT(*) FROM sale LEFT JOIN shop ON shop.id = sale.shop WHERE shop.id IS NULL;
			SELECT COUNT(*) FROM line LEFT JOIN sale ON sale.id = line.sale WHERE sale.id IS NULL;
			SELECT COUNT(*) FROM visit LEFT JOIN shop ON shop.id = visit.shop WHERE shop.id IS NULL AND visit.shop IS NOT NULL`), "0\n--\n0\n--\n0")
		sound(t, s, "x")
	}
}

// A procedure that fills the rows before the ones that they refer to.
func TestConstraintOff(t *testing.T) {
	_, db := freshTDS(t)
	tdsDo(t, db, chain)
	tdsDo(t, db, `CREATE PROCEDURE load_sales AS BEGIN
			ALTER TABLE sale NOCHECK CONSTRAINT ALL;
			INSERT INTO sale VALUES (10, 1, 'first'), (20, 2, 'first');
			INSERT INTO shop VALUES (1, 'a');
			BEGIN TRY ALTER TABLE sale WITH CHECK CHECK CONSTRAINT ALL END TRY BEGIN CATCH SELECT ERROR_NUMBER() END CATCH;
			INSERT INTO shop VALUES (2, 'b');
			SELECT is_disabled, is_not_trusted FROM sys.foreign_keys WHERE name = 'fk_shop';
			ALTER TABLE sale WITH CHECK CHECK CONSTRAINT ALL;
			SELECT is_disabled, is_not_trusted FROM sys.foreign_keys WHERE name = 'fk_shop';
		END`)
	tdsIs(t, ask(t, db, "EXEC load_sales"), "547\n--\ntrue|true\n--\nfalse|false")
	// To be on again it waits for who is removing what the rows refer to.
	tdsDo(t, db, "ALTER TABLE sale NOCHECK CONSTRAINT fk_shop")
	c, _ := db.Conn(ctx)
	defer c.Close()
	tdsDo(t, c, "BEGIN TRAN; DELETE FROM shop WHERE id = 2")
	done := make(chan error, 1)
	go func() { _, err := db.Exec("ALTER TABLE sale WITH CHECK CHECK CONSTRAINT fk_shop"); done <- err }()
	select {
	case <-done:
		t.Error("it did not wait")
	case <-time.After(200 * time.Millisecond):
	}
	tdsDo(t, c, "COMMIT")
	if err := <-done; number(err) != 547 {
		t.Errorf("a row refers to one that left: %v", err)
	}
	tdsIs(t, ask(t, db, "SELECT COUNT(*) FROM sale"), "2")
	tdsRefused(t, db, 4917, "ALTER TABLE sale CHECK CONSTRAINT none")
}
