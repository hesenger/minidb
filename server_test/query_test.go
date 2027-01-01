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
