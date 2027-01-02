package server

import "testing"

type asked struct{ q, want string }

func askAll(t *testing.T, db querier, all []asked) {
	t.Helper()
	for _, c := range all {
		if got, err := tryAsk(db, c.q); err != nil || got != c.want {
			t.Errorf("%s\n  got  %q %v\n  want %q", c.q, got, err, c.want)
		}
	}
}

func TestWeeks(t *testing.T) {
	_, db := freshTDS(t)
	askAll(t, db, []asked{
		{"SELECT DATEPART(WEEK, CAST('2026-01-03' AS DATE)), DATEPART(WK, CAST('2026-01-04' AS DATE)), DATEPART(WW, CAST('2026-12-31' AS DATE)), DATEPART(WEEK, CAST('2027-01-01' AS DATE)), DATEPART(WEEK, CAST('2027-01-03' AS DATE))", "1|2|53|1|2"},
		// A year that begins on a Saturday, and one that begins on a Sunday.
		{"SELECT DATEPART(WEEK, CAST('2022-01-01' AS DATE)), DATEPART(WEEK, CAST('2022-01-02' AS DATE)), DATEPART(WEEK, CAST('2022-12-31 23:59:59' AS DATETIME)), DATEPART(WEEK, CAST('2023-01-01' AS DATE)), DATEPART(WEEK, CAST('2023-01-07' AS DATE)), DATEPART(WEEK, CAST('2023-01-08' AS DATE))", "1|2|53|1|1|2"},
		// The only years with 54 have 366 days and begin on a Saturday.
		{"SELECT DATEPART(WEEK, CAST('2000-12-30' AS DATE)), DATEPART(WEEK, CAST('2000-12-31' AS DATE)), DATENAME(WEEK, CAST('1900-01-01' AS DATE)), DATEPART(WEEK, CAST('0001-01-01' AS DATE)), DATEPART(WEEK, CAST('9999-12-31' AS DATE))", "53|54|1|1|53"},
		{"SELECT DATEPART(DAYOFYEAR, CAST('2026-02-01' AS DATE)), DATEPART(DY, CAST('2024-12-31' AS DATE)), DATEPART(Y, CAST('2026-12-31 10:00:00' AS DATETIME)), DATEPART(DAYOFYEAR, CAST('1960-03-01' AS DATE))", "32|366|365|61"},
		// A Saturday and the Sunday after it, also over the year.
		{"SELECT DATEDIFF(WEEK, '2026-01-03', '2026-01-04'), DATEDIFF(WEEK, '2026-01-04', '2026-01-10'), DATEDIFF(WEEK, '2026-12-27', '2027-01-02'), DATEDIFF(WEEK, '2026-12-26', '2027-01-03'), DATEDIFF(DAYOFYEAR, '2026-12-31', '2027-01-02')", "1|0|0|2|2"},
		{"SELECT CONVERT(VARCHAR(10), DATEADD(WEEK, 1, CAST('2026-12-28' AS DATE)), 120), CONVERT(VARCHAR(10), DATEADD(WEEK, -2, CAST('2026-01-04' AS DATE)), 120), CONVERT(VARCHAR(10), DATEADD(DAYOFYEAR, 1, CAST('2026-12-31' AS DATE)), 120)", "2027-01-04|2025-12-21|2027-01-01"},
		{"SELECT FORMAT(CAST('2026-05-06 07:08:09.123' AS DATETIME2(3)), 'HH:mm:ss.fff'), FORMAT(CAST('2026-05-06 07:08:09' AS DATETIME), 'dd/MM/yyyy HH:mm:ss.f')", "07:08:09.000|06/05/2026 07:08:09.0"},
	})
	for _, q := range []string{"SELECT FORMAT(GETDATE(), 'f')", "SELECT FORMAT(GETDATE(), 'ss.FFF')", "SELECT FORMAT(GETDATE(), 'ss.ffffffff')"} {
		tdsRefused(t, db, 50000, q)
	}
	tdsRefused(t, db, 102, "SELECT DATEPART(ISO_WEEK, GETDATE())")
}
