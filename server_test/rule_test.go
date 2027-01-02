package server

import (
	"database/sql"
	"errors"
	"fmt"
	"math/rand/v2"
	"strings"
	"sync"
	"testing"

	mssql "github.com/microsoft/go-mssqldb"
)

// As the mappers of SQL Server do it: the row and its number in one command, each connection its own.
func TestIdentity(t *testing.T) {
	s, db := freshTDS(t)
	tdsDo(t, db, "CREATE TABLE sale (id BIGINT IDENTITY(1,1) NOT NULL PRIMARY KEY, who NVARCHAR(50), at DATETIME2 DEFAULT SYSUTCDATETIME())")
	const clients, each = 8, 50
	var mu sync.Mutex
	seen := map[string]string{}
	var wg sync.WaitGroup
	for c := range clients {
		wg.Go(func() {
			one, err := db.Conn(ctx)
			if err != nil {
				t.Error(err)
				return
			}
			defer one.Close()
			for n := range each {
				who := fmt.Sprint(c, "-", n)
				id := strings.TrimPrefix(ask(t, one, "INSERT INTO sale (who) VALUES (@p1); SELECT SCOPE_IDENTITY()", who), "\n--\n")
				mu.Lock()
				if seen[id] != "" {
					t.Errorf("%s is of %s and of %s", id, seen[id], who)
				}
				seen[id] = who
				mu.Unlock()
				if got := ask(t, one, "SELECT who FROM sale WHERE id = @@IDENTITY"); got != who {
					t.Errorf("%s has %s and not %s", id, got, who)
				}
			}
		})
	}
	wg.Wait()
	if len(seen) != clients*each {
		t.Errorf("%d numbers", len(seen))
	}
	// Another connection has none.
	tdsIs(t, ask(t, s.tdsDB(t, ""), "SELECT SCOPE_IDENTITY()"), "<nil>")

	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	tdsDo(t, tx, "INSERT INTO sale (who) VALUES ('undone')")
	tx.Rollback()
	s.kill()
	s = start(t, s.folder, "--tds", "0")
	db = s.tdsDB(t, "")
	one, err := db.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer one.Close()
	tdsRefused(t, one, 544, "INSERT INTO sale (id, who) VALUES (9000, 'given')")
	tdsDo(t, one, "SET IDENTITY_INSERT sale ON; INSERT INTO sale (id, who) VALUES (9000, 'given'); SET IDENTITY_INSERT sale OFF")
	rows, err := one.QueryContext(ctx, "INSERT INTO sale (who) VALUES ('next') SELECT SCOPE_IDENTITY() AS id")
	if err != nil {
		t.Fatal(err)
	}
	for !rows.Next() && rows.NextResultSet() {
	}
	kinds, _ := rows.ColumnTypes()
	precision, scale, _ := kinds[0].DecimalSize()
	if kinds[0].DatabaseTypeName() != "DECIMAL" || precision != 38 || scale != 0 {
		t.Errorf("%s(%d,%d)", kinds[0].DatabaseTypeName(), precision, scale)
	}
	rows.Close()
	tdsIs(t, ask(t, one, "SELECT who FROM sale WHERE id = 9001"), "next")
	tdsIs(t, ask(t, one, "SELECT COUNT(*) FROM sale WHERE at IS NULL"), "0")
}

// What a table gives and refuses is the same for both protocols, with the error of each.
func TestColumnRules(t *testing.T) {
	s, db := freshTDS(t)
	p := s.pool(t, 1)
	must(t, p, "CREATE TABLE part (id SERIAL PRIMARY KEY, name VARCHAR(20) NOT NULL, qty INT NOT NULL DEFAULT 1, price DECIMAL(9,2), total AS (qty * price), CONSTRAINT ck_qty CHECK (qty IN (1, 2, 3)))")
	must(t, p, "INSERT INTO part (name, price) VALUES ($1, $2)", "pen", 1.239)
	tdsDo(t, db, "INSERT INTO part (name, qty, price) VALUES (@p1, @p2, @p3)", "cup", 3, "2.005")
	tdsIs(t, ask(t, db, "SELECT id, name, qty, price, total FROM part ORDER BY id"), "1|pen|1|1.24|1.24\n2|cup|3|2.01|6.03")
	for _, c := range []struct {
		number int32
		code   string
		q      string
	}{
		{515, "23502", "INSERT INTO part (price) VALUES (1)"},
		{515, "23502", "UPDATE part SET qty = NULL"},
		{547, "23514", "INSERT INTO part (name, qty) VALUES ('x', 4)"},
		{547, "23514", "UPDATE part SET qty = 9 WHERE id = 1"},
		{8115, "22003", "UPDATE part SET price = 12345678"},
		{271, "428C9", "UPDATE part SET total = 1"},
	} {
		tdsRefused(t, db, c.number, c.q)
		if _, err := p.Exec(ctx, c.q); code(err) != c.code {
			t.Errorf("%s: %v", c.q, err)
		}
	}
	var n sql.NullString
	if err := db.QueryRowContext(ctx, "SELECT MAX(name) FROM part WHERE qty = 3").Scan(&n); err != nil || n.String != "cup" {
		t.Error(n, err)
	}
}

// Clients add rows that refer to others while more clients remove those. No row may be left without the
// one it refers to, and every refusal has its reason.
func TestForeignKeysBetweenClients(t *testing.T) {
	s, db := freshTDS(t)
	tdsDo(t, db, "CREATE TABLE item (id INT PRIMARY KEY)")
	tdsDo(t, db, "CREATE TABLE sale (id BIGINT IDENTITY PRIMARY KEY, item INT NOT NULL REFERENCES item (id))")
	tdsDo(t, db, "CREATE INDEX by_item ON sale (item)")
	const clients, each, items = 8, 150, 12
	var mu sync.Mutex
	done := map[string]int{}
	var wg sync.WaitGroup
	for c := range clients {
		wg.Go(func() {
			r := rand.New(rand.NewPCG(7, uint64(c)))
			for range each {
				n := r.IntN(items)
				q := []string{"INSERT INTO item VALUES (@p1)", "INSERT INTO sale (item) VALUES (@p1)", "DELETE FROM item WHERE id = @p1", "DELETE FROM sale WHERE item = @p1"}[r.IntN(4)]
				_, err := db.Exec(q, n)
				number := int32(0)
				var e mssql.Error
				if errors.As(err, &e) {
					number = e.Number
				} else if err != nil {
					t.Error(err)
					return
				}
				if number != 0 && number != 547 && number != 2627 && number != 1205 {
					t.Errorf("%s: %v", q, err)
				}
				mu.Lock()
				done[fmt.Sprint(strings.Fields(q)[0], " ", strings.Fields(q)[2], " ", number)]++
				mu.Unlock()
			}
		})
	}
	wg.Wait()
	t.Log(done)
	if done["INSERT sale 0"] == 0 || done["INSERT sale 547"] == 0 || done["DELETE item 547"] == 0 {
		t.Error("the clients did not meet", done)
	}
	tdsIs(t, ask(t, db, "SELECT COUNT(*) FROM sale WHERE item NOT IN (SELECT id FROM item)"), "0")
	tdsRefused(t, db, 547, "INSERT INTO sale (item) VALUES (99)")
	if _, err := s.pool(t, 1).Exec(ctx, "INSERT INTO sale (item) VALUES (99)"); code(err) != "23503" {
		t.Error(err)
	}
}
