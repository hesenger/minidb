package server

import (
	"database/sql"
	"sync"
	"testing"
)

// What a statement that writes answers, in both protocols, and as prepared statements.
func TestWriteAnswers(t *testing.T) {
	s, tds := freshTDS(t)
	c := s.on(t, "x")
	answer(t, c, "CREATE TABLE item (id INT PRIMARY KEY, name VARCHAR(20), price DECIMAL(9, 2))")
	expect(t, c, "1|cup;2|pen", "INSERT INTO item (id, name, price) VALUES ($1, $2, 1), ($3, 'pen', 2) RETURNING id, name", 1, "cup", 2)
	expect(t, c, "1|1.50", "UPDATE item SET price = price + $1 WHERE id = $2 RETURNING id, price", "0.50", 1)
	tag, err := c.Exec(ctx, "INSERT INTO item (id, name) SELECT id + $1, name FROM item RETURNING id", 10)
	if err != nil || tag.String() != "INSERT 0 2" {
		t.Errorf("%s %v", tag, err)
	}
	tdsIs(t, ask(t, tds, "UPDATE i SET i.name = UPPER(i.name), price = @p OUTPUT deleted.name, inserted.name AS Name, inserted.price FROM item i WHERE i.id = @id", sql.Named("p", "3.25"), sql.Named("id", 11)), "cup|CUP|3.25")
	tdsIs(t, ask(t, tds, "INSERT item (id, name) OUTPUT INSERTED.id VALUES (@p1, @p2)", 20, "hat"), "20")
	tdsIs(t, ask(t, tds, "DELETE FROM item OUTPUT deleted.id WHERE id IN (SELECT id FROM item WHERE id > 11 AND id < 20)"), "12")
	expect(t, c, "1;2;11;20", "SELECT id FROM item ORDER BY id")
}

// Each client gets numbers that no other gets, also when it waits for the row.
func TestCounter(t *testing.T) {
	const clients, each = 8, 50
	s := fresh(t)
	p := s.pool(t, clients)
	must(t, p, "CREATE TABLE counter (name VARCHAR(20) PRIMARY KEY, n INT)")
	must(t, p, "INSERT INTO counter VALUES ('a', 0), ('b', 0)")
	var lock sync.Mutex
	given := map[int]bool{}
	var all sync.WaitGroup
	for range clients {
		all.Go(func() {
			for range each {
				var n, was int
				if err := p.QueryRow(ctx, "UPDATE counter SET n = n + 1 OUTPUT inserted.n, deleted.n WHERE name = 'a'").Scan(&n, &was); err != nil || was != n-1 {
					t.Errorf("%d after %d: %v", n, was, err)
					return
				}
				lock.Lock()
				if given[n] {
					t.Errorf("%d was given twice", n)
				}
				given[n] = true
				lock.Unlock()
			}
		})
	}
	all.Wait()
	// The conditions and the joins see the new row too.
	a, b := s.on(t, "x"), s.on(t, "x")
	do(t, a, "BEGIN", "BEGIN")
	do(t, a, "UPDATE counter SET n = 5 WHERE name = 'a'", "UPDATE 1")
	joined := later(t, b, "UPDATE c SET n = c.n + o.n + 1 FROM counter o JOIN counter c ON c.name <> o.name WHERE c.n > 0")
	do(t, a, "COMMIT", "COMMIT")
	joined("UPDATE 1")
	expect(t, a, "a|6;b|0", "SELECT name, n FROM counter ORDER BY name")
	do(t, a, "BEGIN", "BEGIN")
	do(t, a, "UPDATE counter SET n = 0 WHERE name = 'a'", "UPDATE 1")
	none := later(t, b, "DELETE FROM counter WHERE n > 0")
	do(t, a, "COMMIT", "COMMIT")
	none("DELETE 0")
}
