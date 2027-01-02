package server

import (
	"database/sql"
	"fmt"
	"math/rand/v2"
	"strings"
	"testing"
	"time"
)

// The examples of the documentation of SQL Server, and how the programs write it.
func TestTimeZones(t *testing.T) {
	s, db := freshTDS(t)
	one := func(want, q string, args ...any) {
		t.Helper()
		tdsIs(t, ask(t, db, q, args...), want)
	}
	// The clock skips an hour in March, and has one twice in October, which counts as the first of the two.
	const both = "SELECT CAST(d AT TIME ZONE 'Central European Standard Time' AS DATETIME), CAST(d AT TIME ZONE 'Central European Standard Time' AT TIME ZONE 'UTC' AS DATETIME) FROM (SELECT CAST(@p1 AS DATETIME) AS d) q"
	one("2022-03-27 01:01:00|2022-03-27 00:01:00", both, "2022-03-27T01:01:00")
	one("2022-03-27 03:01:00|2022-03-27 01:01:00", both, "2022-03-27T02:01:00")
	one("2022-03-27 03:01:00|2022-03-27 01:01:00", both, "2022-03-27T03:01:00")
	one("2022-10-30 01:01:00|2022-10-29 23:01:00", both, "2022-10-30T01:01:00")
	one("2022-10-30 02:00:00|2022-10-30 00:00:00", both, "2022-10-30T02:00:00")
	one("2022-10-30 03:01:00|2022-10-30 02:01:00", both, "2022-10-30T03:01:00")

	tdsDo(t, db, "CREATE TABLE sale (id INT PRIMARY KEY, sold DATETIME, day DATE)")
	tdsDo(t, db, "INSERT INTO sale VALUES (1, '2018-12-31 23:30:00', NULL), (2, '2020-01-01 01:30:00', NULL), (3, NULL, NULL)")
	// Summer time there ended for good in 2019.
	one("1|2018-12-31 21:30:00\n2|2019-12-31 22:30:00\n3|<nil>", "SELECT id, CAST(sold AT TIME ZONE 'UTC' AT TIME ZONE 'E. South America Standard Time' AS DATETIME) FROM sale")
	one("2018-12-31 21:30:00|2018|21|31/12/2018 21:30", "DECLARE @z NVARCHAR(128) = 'America/Sao_Paulo', @d DATETIME; SELECT @d = sold AT TIME ZONE 'UTC' AT TIME ZONE @z FROM sale WHERE id = 1; SELECT @d, YEAR(sold AT TIME ZONE 'UTC' AT TIME ZONE @z), DATEPART(HOUR, sold AT TIME ZONE 'UTC' AT TIME ZONE @z), FORMAT(sold AT TIME ZONE 'UTC' AT TIME ZONE @z, 'dd/MM/yyyy HH:mm') FROM sale WHERE id = 1")
	one("<nil>", "DECLARE @z NVARCHAR(128); SELECT CAST(sold AT TIME ZONE @z AS DATETIME) FROM sale WHERE id = 1")
	// A column takes what the clocks say, and a comparison is of the moments.
	tdsDo(t, db, "UPDATE sale SET day = sold AT TIME ZONE 'UTC' AT TIME ZONE 'America/Sao_Paulo' WHERE id = 2")
	one("2019-12-31 00:00:00", "SELECT day FROM sale WHERE id = 2")
	one("2", "SELECT id FROM sale WHERE sold AT TIME ZONE 'UTC' >= CAST('2019-12-31 22:00:00' AS DATETIME) AT TIME ZONE 'America/Sao_Paulo'")
	one("2", "SELECT COUNT(*) FROM sale WHERE sold < SYSDATETIMEOFFSET() AND sold > DATEADD(YEAR, -1000, SYSDATETIMEOFFSET())")
	one("1", "DECLARE @now DATETIME = SYSDATETIMEOFFSET() AT TIME ZONE 'E. South America Standard Time'; SELECT COUNT(*) WHERE ABS(DATEDIFF(MINUTE, @now, DATEADD(HOUR, -3, GETDATE()))) <= 1")
	// A parameter that came with its zone is already a moment.
	one("2022-07-01 14:00:00", "SELECT CAST(@p1 AT TIME ZONE 'Europe/Paris' AS DATETIME)", time.Date(2022, 7, 1, 7, 0, 0, 0, time.FixedZone("", -5*3600)))

	tdsDo(t, db, "CREATE VIEW sale_here AS SELECT id, CAST(sold AT TIME ZONE 'UTC' AT TIME ZONE 'Tokyo Standard Time' AS DATE) AS day FROM sale")
	tdsDo(t, db, "CREATE FUNCTION dbo.here (@d DATETIME) RETURNS DATETIME AS BEGIN RETURN CAST(@d AT TIME ZONE 'UTC' AT TIME ZONE 'Asia/Tokyo' AS DATETIME) END")
	one("2019-01-01 00:00:00|2019-01-01 08:30:00", "SELECT day, dbo.here('2018-12-31 23:30:00') FROM sale_here WHERE id = 1")
	c := s.on(t, "x")
	expect(t, c, "2018-12-31 21:30:00", "SELECT CAST(sold AT TIME ZONE 'UTC' AT TIME ZONE @p1 AS DATETIME) FROM sale WHERE id = 1", "America/Sao_Paulo")

	for _, zone := range []string{"Nowhere Standard Time", "America/Nowhere", "../../../etc/passwd", "/etc/passwd", "America", "a b"} {
		if _, err := tryAsk(db, "SELECT CAST(sold AT TIME ZONE @p1 AS DATETIME) FROM sale", zone); number(err) != 9820 || !strings.Contains(err.Error(), "'"+zone+"'") {
			t.Errorf("%s: %v", zone, err)
		}
	}
	// No type here keeps a zone, so it is never left out in silence.
	for _, q := range []string{"SELECT sold AT TIME ZONE 'UTC' AT TIME ZONE 'Asia/Tokyo' FROM sale", "SELECT CONVERT(VARCHAR(40), sold AT TIME ZONE 'Asia/Tokyo', 120) FROM sale", "SELECT MAX(sold AT TIME ZONE 'UTC') FROM sale", "SELECT SYSDATETIMEOFFSET()", "SELECT DATEADD(DAY, 1, sold AT TIME ZONE 'Asia/Tokyo') FROM sale"} {
		if _, err := tryAsk(db, q); err == nil || !strings.Contains(err.Error(), "CAST") {
			t.Errorf("%s: %v", q, err)
		}
	}
}

// Against the library of Go, which reads the same files.
func TestTimeZonesAgainstGo(t *testing.T) {
	_, db := freshTDS(t)
	tdsDo(t, db, "CREATE TABLE moment (id INT PRIMARY KEY, at DATETIME)")
	r := rand.New(rand.NewPCG(1, 2))
	for _, name := range []string{"America/Sao_Paulo", "America/New_York", "Europe/Paris", "Europe/Dublin", "Australia/Lord_Howe", "Asia/Kolkata", "America/Nuuk", "Pacific/Apia", "Africa/Casablanca", "America/Santiago", "Etc/GMT+12", "Asia/Tehran"} {
		zone, err := time.LoadLocation(name)
		if err != nil {
			t.Fatal(err)
		}
		var at []time.Time
		for range 150 {
			at = append(at, time.Unix(r.Int64N(6e9)-2e9, 0).UTC())
		}
		// The seconds around each change of some years, of the past and to come.
		for _, year := range []int{1963, 1985, 2011, 2018, 2026, 2037, 2038, 2100, 2399} {
			from := time.Date(year, 1, 1, 0, 0, 0, 0, time.UTC)
			for h := range 366 * 24 {
				a, b := from.Add(time.Duration(h)*time.Hour), from.Add(time.Duration(h+1)*time.Hour)
				_, x := a.In(zone).Zone()
				if _, y := b.In(zone).Zone(); x != y {
					at = append(at, a, a.Add(time.Second), a.Add(30*time.Minute), b.Add(-time.Second), b, b.Add(time.Hour))
				}
			}
		}
		tdsDo(t, db, "TRUNCATE TABLE moment")
		var rows []string
		for i, a := range at {
			rows = append(rows, fmt.Sprintf("(%d, '%s')", i, a.Format("2006-01-02 15:04:05")))
		}
		tdsDo(t, db, "INSERT INTO moment VALUES "+strings.Join(rows, ", "))
		got, err := db.Query("SELECT id, CAST(at AT TIME ZONE 'UTC' AT TIME ZONE @z AS DATETIME), CAST(at AT TIME ZONE 'UTC' AT TIME ZONE @z AT TIME ZONE 'UTC' AS DATETIME), CAST(CAST(at AT TIME ZONE 'UTC' AT TIME ZONE @z AS DATETIME) AT TIME ZONE @z AT TIME ZONE 'UTC' AS DATETIME) FROM moment ORDER BY id", sql.Named("z", name))
		if err != nil {
			t.Fatal(name, err)
		}
		n := 0
		for got.Next() {
			var id int
			var local, same, back time.Time
			if err := got.Scan(&id, &local, &same, &back); err != nil {
				t.Fatal(err)
			}
			n++
			want := at[id].In(zone).Format(time.DateTime)
			if local.Format(time.DateTime) != want || !same.Equal(at[id]) {
				t.Errorf("%s at %s: %s, and not %s", name, at[id], local.Format(time.DateTime), want)
			}
			// A time that the clock has twice may be the other one, which is the first.
			if !back.Equal(at[id]) && (back.After(at[id]) || back.In(zone).Format(time.DateTime) != want) {
				t.Errorf("%s: %s is %s, and not %s", name, want, back, at[id])
			}
		}
		if got.Err() != nil || n != len(at) {
			t.Errorf("%s: %d of %d rows: %v", name, n, len(at), got.Err())
		}
		got.Close()
	}
}
