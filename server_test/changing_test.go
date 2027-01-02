package server

import (
	"strconv"
	"strings"
	"testing"
)

// UPDATE and DELETE of a query with a name change the rows of its table.
func TestChangeOfQuery(t *testing.T) {
	_, db := freshTDS(t)
	tdsDo(t, db, "CREATE TABLE sale (id BIGINT PRIMARY KEY, item_id BIGINT, qty INT, sold DATETIME)")
	fill := "DELETE FROM sale; INSERT INTO sale VALUES (1, 1, 2, '2026-03-01'), (2, 1, 5, '2026-03-02'), (3, 2, 1, '2026-03-03')"
	for _, c := range []struct{ q, want string }{
		{"UPDATE q SET qty = 9 FROM (SELECT TOP 1 id, qty FROM sale WHERE item_id = 1 ORDER BY sold DESC) q", "1 2;2 9;3 1"},
		{"WITH q AS (SELECT TOP 1 id, qty FROM sale WHERE item_id = 1 ORDER BY sold DESC) UPDATE q SET qty = 9", "1 2;2 9;3 1"},
		{"WITH q AS (SELECT id AS n, qty AS much, qty * 2 AS twice FROM sale s WHERE s.item_id = 1) UPDATE q SET much = twice + 1 WHERE n = 1 AND EXISTS (SELECT 1 FROM sale z WHERE z.id = q.n)", "1 5;2 5;3 1"},
		{"UPDATE q SET q.much = k FROM (SELECT id, qty FROM sale) q (n, much) JOIN (SELECT 3 AS k) x ON x.k = q.n", "1 2;2 5;3 3"},
		{"WITH q AS (SELECT * FROM sale WHERE item_id = 1 OR id = 3) DELETE FROM q WHERE item_id = 2 OR id = 1", "2 5"},
		{"WITH q AS (SELECT TOP (1) * FROM sale WITH (UPDLOCK, ROWLOCK) ORDER BY id DESC) DELETE FROM q", "1 2;2 5"},
		{"DECLARE @n INT; UPDATE q SET @n = qty = qty + 1 FROM (SELECT TOP 1 qty FROM sale ORDER BY qty) q; UPDATE sale SET qty = @n WHERE id = 1", "1 2;2 5;3 2"},
	} {
		tdsDo(t, db, fill)
		tdsDo(t, db, c.q)
		if got := ask(t, db, "SELECT id, qty FROM sale ORDER BY id"); strings.NewReplacer("|", " ", "\n", ";").Replace(got) != c.want {
			t.Errorf("%s: %q", c.q, got)
		}
	}
	tdsIs(t, ask(t, db, "UPDATE q SET qty = 7 OUTPUT inserted.id, deleted.qty FROM (SELECT TOP 1 id, qty FROM sale ORDER BY sold) q"), "1|2")
	tdsRefused(t, db, 207, "UPDATE q SET qty = 1 FROM (SELECT id FROM sale) q")
	tdsRefused(t, db, 207, "UPDATE q SET id = 1 FROM (SELECT id FROM sale) q WHERE q.qty = 1")
	for _, q := range []string{
		"UPDATE q SET n = 1 FROM (SELECT qty + 1 AS n FROM sale) q",
		"UPDATE q SET n = 1 FROM (SELECT COUNT(*) AS n FROM sale) q",
		"UPDATE q SET qty = 1 FROM (SELECT TOP 1 * FROM sale) q WHERE id = 2",
		"WITH q AS (SELECT id, ROW_NUMBER() OVER (ORDER BY id) AS n FROM sale) DELETE FROM q WHERE n > 1",
		"DELETE q FROM (SELECT DISTINCT qty FROM sale) q",
	} {
		tdsRefused(t, db, 102, q)
	}
}

// Many sessions take the next row of a queue at once: each row goes to one, and no one goes without
// while there are rows.
func TestQueueTogether(t *testing.T) {
	_, db := freshTDS(t)
	tdsDo(t, db, "CREATE TABLE job (id INT PRIMARY KEY, taken INT)")
	const many, each = 8, 20
	ids := []string{}
	for i := range many * each {
		ids = append(ids, strconv.Itoa(i))
	}
	for _, q := range []string{
		"UPDATE q SET taken = 1 OUTPUT inserted.id FROM (SELECT TOP 1 id, taken FROM job WHERE taken = 0 ORDER BY id) q",
		"UPDATE TOP (1) job SET taken = 1 OUTPUT inserted.id WHERE taken = 0",
		"WITH q AS (SELECT TOP 1 * FROM job ORDER BY id DESC) DELETE FROM q OUTPUT deleted.id",
	} {
		tdsDo(t, db, "DELETE FROM job")
		tdsDo(t, db, "INSERT INTO job SELECT value, 0 FROM STRING_SPLIT(@p1, ',')", strings.Join(ids, ","))
		took := make([][]string, many)
		together(many, func(i int) {
			for range each {
				got, err := tryAsk(db, q)
				if err != nil {
					t.Errorf("%s: %v", q, err)
				}
				took[i] = append(took[i], got)
			}
		})
		seen := map[string]bool{}
		for _, some := range took {
			for _, id := range some {
				if seen[id] || id == "" {
					t.Fatalf("%s: %q came twice, or there was none: %v", q, id, took)
				}
				seen[id] = true
			}
		}
	}
}
