package server

import (
	"database/sql"
	"sync"
	"testing"
	"time"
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

// What a statement answers can go to a table, and what it gives a row to a variable.
func TestWriteInto(t *testing.T) {
	_, db := freshTDS(t)
	tdsDo(t, db, "CREATE TABLE counter (name VARCHAR(20) PRIMARY KEY, n INT)")
	next := `DECLARE @r TABLE (n BIGINT);
		UPDATE counter WITH (ROWLOCK, HOLDLOCK) SET n = n + 1 OUTPUT inserted.n INTO @r WHERE name = @p1;
		IF @@ROWCOUNT = 0 INSERT INTO counter (name, n) OUTPUT inserted.n INTO @r VALUES (@p1, 1);
		SELECT n FROM @r`
	tdsIs(t, ask(t, db, next, "item"), "1")
	tdsIs(t, ask(t, db, next, "item"), "2")
	tdsIs(t, ask(t, db, "DECLARE @v BIGINT, @was INT; UPDATE counter SET @v = n = n + 1, @was = n WHERE name = 'item'; SELECT @v, @was, @@ROWCOUNT"), "3|2|1")
	tdsIs(t, ask(t, db, "DECLARE @v INT = 7; UPDATE counter SET @v = n + 1 WHERE name = 'none'; SELECT @v"), "7")
	// The columns in another order, and a table that stays, with the key of the row.
	tdsDo(t, db, "CREATE TABLE gone (n INT, name VARCHAR(20), id INT)")
	tdsIs(t, ask(t, db, "DELETE FROM counter OUTPUT deleted.name, deleted.n INTO gone (name, n) WHERE n = 3; SELECT @@ROWCOUNT; SELECT n, name, id FROM gone"), "1\n--\n3|item|<nil>")
	tdsIs(t, ask(t, db, "CREATE TABLE #made (n INT); INSERT INTO counter OUTPUT inserted.n INTO #made SELECT 'a', 1 UNION ALL SELECT 'b', 2; SELECT SUM(n) FROM #made"), "3")
	tdsRefused(t, db, 213, "DECLARE @r TABLE (n INT); DELETE FROM counter OUTPUT deleted.n, deleted.name INTO @r")
	tdsIs(t, ask(t, db, "SELECT COUNT(*) FROM counter"), "2")
}

// TRUNCATE empties a table and begins its numbers again, and a ROLLBACK brings both back.
func TestTruncate(t *testing.T) {
	_, db := freshTDS(t)
	c, _ := db.Conn(ctx)
	defer c.Close()
	tdsDo(t, c, "CREATE TABLE item (id INT IDENTITY(10, 5) PRIMARY KEY, name VARCHAR(20), above INT, CONSTRAINT fk_above FOREIGN KEY (above) REFERENCES item (id))")
	tdsDo(t, c, "INSERT INTO item (name) VALUES ('cup'), ('pen'), ('hat'); UPDATE item SET above = 10 WHERE id > 10")
	tdsIs(t, ask(t, c, "BEGIN TRAN; TRUNCATE TABLE item; SELECT COUNT(*) FROM item; INSERT INTO item (name) VALUES ('saw'), ('lamp'); SELECT MIN(id), MAX(id), SCOPE_IDENTITY() FROM item; ROLLBACK; INSERT INTO item (name) VALUES ('nail'); SELECT COUNT(*), MAX(id) FROM item"), "0\n--\n10|15|15\n--\n4|25")
	// Only back to the point that was saved.
	tdsIs(t, ask(t, c, "BEGIN TRAN; SAVE TRAN here; TRUNCATE TABLE item; ROLLBACK TRAN here; INSERT INTO item (name) VALUES ('box'); COMMIT; SELECT COUNT(*), MAX(id) FROM item"), "5|30")
	// Who adds a row before the commit waits for it, and has the first number.
	tdsDo(t, c, "BEGIN TRAN; TRUNCATE TABLE item")
	rope := make(chan error)
	go func() { _, err := db.Exec("INSERT INTO item (name) VALUES ('rope')"); rope <- err }()
	select {
	case err := <-rope:
		t.Fatal("it did not wait: ", err)
	case <-time.After(100 * time.Millisecond):
	}
	tdsDo(t, c, "COMMIT")
	if err := <-rope; err != nil {
		t.Fatal(err)
	}
	tdsIs(t, ask(t, db, "INSERT INTO item (name) VALUES ('oil'); SELECT id, name FROM item ORDER BY id"), "10|rope\n15|oil")
	tdsDo(t, db, "TRUNCATE TABLE dbo.item")
	tdsIs(t, ask(t, db, "INSERT INTO item (name) VALUES ('cup'); SELECT id FROM item; CREATE TABLE #a (id INT IDENTITY, n INT); INSERT INTO #a (n) VALUES (1), (2); TRUNCATE TABLE #a; INSERT INTO #a (n) VALUES (3); SELECT id, n FROM #a"), "10\n--\n1|3")

	// More than once, with changes in between and as far as each savepoint.
	tdsDo(t, db, "CREATE TABLE part (id INT IDENTITY PRIMARY KEY, name VARCHAR(20) UNIQUE, above INT REFERENCES part (id)); INSERT INTO part (name) VALUES ('a'), ('b'), ('c')")
	all := "; SELECT STRING_AGG(CONCAT(id, name), ' ') WITHIN GROUP (ORDER BY id) FROM part; "
	tdsDo(t, c, "BEGIN TRAN; SAVE TRAN one; INSERT INTO part (name) VALUES ('d'); UPDATE part SET name = 'z' WHERE id = 2; DELETE FROM part WHERE id = 1")
	tdsIs(t, ask(t, c, "TRUNCATE TABLE part; INSERT INTO part (name) VALUES ('b'), ('e')"+all+"SAVE TRAN two; UPDATE part SET name = 'f' WHERE id = 1; TRUNCATE TABLE part; TRUNCATE TABLE part; INSERT INTO part (name, above) VALUES ('b', NULL), ('a', 1)"+all), "1b 2e\n--\n1b 2a")
	// The rows that were there are of no use to a foreign key or to a unique one.
	tdsRefused(t, c, 2601, "INSERT INTO part (name) VALUES ('a')")
	tdsRefused(t, c, 547, "INSERT INTO part (name, above) VALUES ('g', 3)")
	tdsIs(t, ask(t, db, "SELECT COUNT(*) FROM part"), "3")
	tdsIs(t, ask(t, c, "ROLLBACK TRAN two"+all+"INSERT INTO part (name) VALUES ('h')"+all), "1b 2e\n--\n1b 2e 3h")
	tdsIs(t, ask(t, c, "ROLLBACK TRAN one"+all+"COMMIT; INSERT INTO part (name) VALUES ('i')"+all), "1a 2b 3c\n--\n1a 2b 3c 5i")

	tdsDo(t, db, "CREATE TABLE sale (id INT PRIMARY KEY, item INT CONSTRAINT fk_item REFERENCES item (id))")
	tdsRefused(t, db, 4712, "TRUNCATE TABLE item")
	tdsDo(t, db, "TRUNCATE TABLE sale")
	tdsDo(t, db, "CREATE VIEW some AS SELECT id FROM item")
	for _, name := range []string{"some", "sys_indexes"} {
		if _, err := db.Exec("TRUNCATE TABLE " + name); err == nil {
			t.Errorf("%s was truncated", name)
		}
	}
	tdsRefused(t, db, 208, "TRUNCATE TABLE nothing")
}

// The numbers that began again are in the files too.
func TestTruncateIsKept(t *testing.T) {
	folder := t.TempDir()
	s := start(t, folder)
	c := s.on(t, "main")
	answer(t, c, "CREATE TABLE item (id INT IDENTITY PRIMARY KEY, name VARCHAR(20))")
	answer(t, c, "INSERT INTO item (name) VALUES ('cup'), ('pen')")
	answer(t, c, "TRUNCATE TABLE item")
	s.kill()
	c = start(t, folder).on(t, "main")
	expect(t, c, "1", "INSERT INTO item (name) VALUES ('hat') RETURNING id")
}
