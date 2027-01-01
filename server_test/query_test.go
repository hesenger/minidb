package server

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
)

// answer is the rows of a query as `a|b;c|d`.
func answer(t *testing.T, c *pgx.Conn, q string, args ...any) string {
	t.Helper()
	rows, err := c.Query(ctx, q, args...)
	if err != nil {
		t.Fatalf("%s: %v", q, err)
	}
	all, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (string, error) {
		values, err := r.Values()
		cells := make([]string, len(values))
		for i, v := range values {
			switch v := v.(type) {
			case time.Time:
				cells[i] = v.Format("2006-01-02 15:04:05.999")
			case pgNumeric:
				b, _ := v.MarshalJSON()
				cells[i] = string(b)
			default:
				cells[i] = fmt.Sprint(v)
			}
		}
		return strings.Join(cells, "|"), err
	})
	if err != nil {
		t.Fatalf("%s: %v", q, err)
	}
	return strings.Join(all, ";")
}

// expect runs a query and compares its rows.
func expect(t *testing.T, c *pgx.Conn, want, q string, args ...any) {
	t.Helper()
	if got := answer(t, c, q, args...); got != want {
		t.Errorf("%s %v\ngot  %s\nwant %s", q, args, got, want)
	}
}

func TestDatesWithTime(t *testing.T) {
	c := fresh(t).on(t, "x")
	answer(t, c, "CREATE TABLE sale (id INT, at DATETIME)")
	for i, at := range []time.Time{
		time.Date(2026, 1, 31, 23, 59, 59, 999_000_000, time.UTC),
		time.Date(1969, 12, 31, 23, 59, 58, 1_000_000, time.UTC),
	} {
		answer(t, c, "INSERT INTO sale VALUES ($1, $2)", i+1, at)
		// A fraction is cut from what is stored and from what it is compared with.
		expect(t, c, fmt.Sprintf("%d|%s", i+1, at.Format("2006-01-02 15:04:05")), "SELECT * FROM sale WHERE at = $1", at)
	}
	expect(t, c, "2;1", "SELECT id FROM sale ORDER BY at")
	expect(t, c, "1", "SELECT id FROM sale WHERE at BETWEEN $1 AND $2", "2026-01-31", "2026-02-01")
}

// shop is a database with some customers and their sales.
func shop(t *testing.T) *pgx.Conn {
	t.Helper()
	c := fresh(t).on(t, "x")
	for _, q := range []string{
		"CREATE TABLE customer (id INT, name TEXT, since DATE)",
		"INSERT INTO customer VALUES (1, 'Ann', '2020-02-29'), (2, 'Bob', '2021-12-31'), (3, 'Cid', NULL)",
		"CREATE TABLE sale (id INT, customer INT, at DATETIME, amount DECIMAL(10,2), units INT)",
		`INSERT INTO sale VALUES (1, 1, '2026-01-31 23:59:59', 10.00, 3), (2, 1, '2026-02-01', 20.55, NULL),
			(3, 2, '2026-02-28 12:30:00', -5.00, 2), (4, 3, NULL, 0.01, 0)`,
	} {
		if _, err := c.Exec(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	return c
}

func TestExpressions(t *testing.T) {
	c := shop(t)
	expect(t, c, "1|20.00|7;2|41.10|<nil>", "SELECT id, amount * 2, units + $1 FROM sale WHERE ($2 = 0 OR customer = $2) ORDER BY id", 4, 1)
	expect(t, c, "1;2;3;4", "SELECT id FROM sale WHERE ($1 = 0 OR customer = $1)", 0)
	expect(t, c, "1;3", "SELECT [s].id AS [The sale] FROM shop.sale s WITH (NOLOCK) WHERE (@P1 IS NULL OR units >= @P1) AND amount < @P0 OPTION (RECOMPILE)", 20, 2)
	day := time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC)
	expect(t, c, "1;2", "SELECT id FROM sale WHERE at BETWEEN $1 AND $2", day.AddDate(0, 0, -1), day)
	expect(t, c, "1;2", "SELECT id FROM sale WHERE at < DATEADD(day, $1, $2)", 1, day)
	expect(t, c, "4", "SELECT COUNT(*) FROM sale WHERE ABS(DATEDIFF(minute, $1, GETDATE())) <= 1", time.Now().UTC())
	// The server goes on after a failure while it answers.
	if _, err := c.Exec(ctx, "SELECT 1 / units FROM sale"); code(err) != "42000" {
		t.Errorf("division by zero: %v", err)
	}
	expect(t, c, "3", "SELECT COUNT(*) FROM customer")
}

// What is not supported is refused by its name when it is prepared, before anything is read.
func TestQueryNotSupported(t *testing.T) {
	c := shop(t)
	for q, want := range map[string]string{
		"SELECT id FROM sale EXCEPT SELECT id FROM customer":      "EXCEPT is not supported",
		"SELECT id FROM customer c OUTER APPLY (SELECT 1 AS a) t": "OUTER APPLY is not supported",
		"SELECT COUNT(DISTINCT customer) FROM sale":               "count with DISTINCT is not supported",
		"SELECT FORMAT(at, 'ddd') FROM sale":                      "FORMAT does not support the pattern ddd",
	} {
		if _, err := c.Prepare(ctx, "", q); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %v, and not %q", q, err, want)
		}
	}
	expect(t, c, "3|<nil>", "SELECT @P0 + 1 AS n, CAST(NULL AS DATETIME) AS at", 2)
	expect(t, c, "1|Ann|30.55|2026-02;2|Bob|-5.00|2026-02", `
		SELECT TOP (@P2) c.id, c.name Customer, SUM(ISNULL(s.amount, 0)) AS [Sold],
			CONCAT(YEAR(MAX(s.at)), '-', RIGHT('0' + CAST(MONTH(MAX(s.at)) AS VARCHAR(2)), 2))
		FROM shop.customer c LEFT JOIN shop.sale s ON s.customer = c.id AND s.at >= @P0 AND s.at < DATEADD(dd, 1, @P1)
		GROUP BY c.id, c.name HAVING COUNT(s.id) > 0 ORDER BY SUM(s.amount) DESC`, "2026-01-01", "2026-02-28", 5)
}

func TestQuerySubqueries(t *testing.T) {
	c := shop(t)
	day := time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC)
	expect(t, c, "1", "SELECT id FROM customer c WHERE EXISTS (SELECT 1 FROM sale s WHERE s.customer = c.id AND s.at < @P0) AND c.id IN (SELECT customer FROM sale WHERE amount > @P1)", day, 1)
	expect(t, c, "Ann|30.55;Cid|0.01", "WITH sold AS (SELECT customer, SUM(amount) AS total FROM sale GROUP BY customer) SELECT c.name, s.total FROM customer c JOIN sold s ON s.customer = c.id WHERE s.total > @P0", 0)
	// The transaction sees what it changed, and the others do not.
	tx, err := c.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, "DELETE FROM sale WHERE customer = 1"); err != nil {
		t.Fatal(err)
	}
	const q = "SELECT id FROM customer c WHERE NOT EXISTS (SELECT 1 FROM sale s WHERE s.customer = c.id) AND id < 3"
	expect(t, c, "1", q)
	if err := tx.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	expect(t, c, "", q)
	// It fails in the middle and the connection goes on.
	if _, err := c.Exec(ctx, "SELECT (SELECT id FROM sale s WHERE s.customer = c.id) FROM customer c"); err == nil || !strings.Contains(err.Error(), "more than one row") {
		t.Errorf("two rows as a value: %v", err)
	}
	expect(t, c, "1", "SELECT 1")
}

func TestQueryViews(t *testing.T) {
	c := shop(t)
	if _, err := c.Exec(ctx, "CREATE VIEW shop.sold AS SELECT customer, SUM(amount) AS total FROM sale GROUP BY customer"); err != nil {
		t.Fatal(err)
	}
	expect(t, c, "Ann|30.55", "SELECT c.name, s.total FROM customer c JOIN shop.sold s ON s.customer = c.id WHERE s.customer = @P0", 1)
	for q, want := range map[string]string{
		"CREATE VIEW x AS SELECT id FROM sale WHERE id = $1": "missing parameter 1",
		"UPDATE sold SET total = 1":                          "sold is a view",
	} {
		if _, err := c.Exec(ctx, q); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %v, and not %q", q, err, want)
		}
	}
	if _, err := c.Exec(ctx, "DROP VIEW sold"); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Exec(ctx, "SELECT total FROM sold"); err == nil || !strings.Contains(err.Error(), "no table sold") {
		t.Errorf("a view that is gone: %v", err)
	}
}
