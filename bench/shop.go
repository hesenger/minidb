package main

import (
	"fmt"
	"math/big"
	"math/rand/v2"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

type titled struct{ title, sql string }

// The largest table comes first: it is read as a stream, and the joined ones are held in memory.
var reports = []titled{
	{"Refunds by city", `
        SELECT t.name AS city, COUNT(*) AS refunds, SUM(r.amount) AS refunded
        FROM sale s
        JOIN refund r ON r.sale_id = s.sale_id
        JOIN customer c ON c.customer_id = s.customer_id
        JOIN city t ON t.city_id = c.city_id
        WHERE r.made_on BETWEEN '2025-01-01' AND '2025-12-31'
        GROUP BY t.name ORDER BY refunded DESC, city OFFSET 0 ROWS FETCH NEXT 5 ROWS ONLY`},
	{"Sales without a note by city", `
        SELECT t.name AS city, COUNT(*) AS sales, SUM(s.total) AS sold, MIN(s.sold_on) AS first_sale
        FROM sale s
        JOIN customer c ON c.customer_id = s.customer_id
        JOIN city t ON t.city_id = c.city_id
        WHERE s.note IS NULL AND s.sold_on >= '2025-01-01'
        GROUP BY t.name ORDER BY sold DESC, city OFFSET 0 ROWS FETCH NEXT 5 ROWS ONLY`},
	{"Largest sales and their refund, if any", `
        SELECT s.sale_id AS sale, c.name AS customer, s.total AS total, r.made_on
        FROM sale s
        JOIN customer c ON c.customer_id = s.customer_id
        LEFT JOIN refund r ON r.sale_id = s.sale_id
        WHERE s.total > 150
        ORDER BY total DESC, sale OFFSET 0 ROWS FETCH NEXT 5 ROWS ONLY`},
}

type table struct {
	name, columns string
	rows          []string
}

func (t table) create() string { return "CREATE TABLE " + t.name + " (" + t.columns + ")" }

func (t table) inserts() []string {
	var out []string
	for at := 0; at < len(t.rows); at += 5000 {
		out = append(out, "INSERT INTO "+t.name+" VALUES "+strings.Join(t.rows[at:min(at+5000, len(t.rows))], ","))
	}
	return out
}

// shopData is the tables of the shop, the same on every run.
func shopData(scale int) []table {
	rnd := rand.New(rand.NewPCG(1, 0))
	between := func(low, high int) int { return low + rnd.IntN(high-low+1) }
	first := time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC)
	day := func(n int) string { return first.AddDate(0, 0, n).Format(time.DateOnly) }
	money := func(cents int) string { return fmt.Sprintf("%d.%02d", cents/100, cents%100) }

	cities, customers, sales := 10*(1+scale/100), 40*scale, 300*scale
	city := table{name: "city", columns: "city_id INT, name TEXT"}
	for i := 1; i <= cities; i++ {
		city.rows = append(city.rows, fmt.Sprintf("(%d,'City %d')", i, i))
	}
	customer := table{name: "customer", columns: "customer_id INT, name TEXT, city_id INT, since DATE"}
	for i := 1; i <= customers; i++ {
		customer.rows = append(customer.rows, fmt.Sprintf("(%d,'Customer %d',%d,'%s')", i, i, between(1, cities), day(-between(0, 999))))
	}
	sale := table{name: "sale", columns: "sale_id INT, customer_id INT, sold_on DATE, total DECIMAL(10,2), note TEXT"}
	refund := table{name: "refund", columns: "refund_id INT, sale_id INT, amount DECIMAL(10,2), made_on DATE"}
	for i := 1; i <= sales; i++ {
		on, total, note := between(0, 600), between(500, 20000), "NULL"
		if rnd.Float64() >= 0.3 {
			note = fmt.Sprintf("'note %015d%015d'", rnd.Int64N(1e15), rnd.Int64N(1e15))
		}
		sale.rows = append(sale.rows, fmt.Sprintf("(%d,%d,'%s','%s',%s)", i, between(1, customers), day(on), money(total), note))
		if i%10 == 0 {
			refund.rows = append(refund.rows, fmt.Sprintf("(%d,%d,'%s','%s')", i/10, i, money(between(1, total)), day(on+between(1, 30))))
		}
	}
	return []table{city, customer, sale, refund}
}

// sameValue compares a value of Firecrest with the one of SQLite, which answers a decimal as a float, or as
// an integer when it has no cents. The one of Firecrest is never rounded.
func sameValue(mini, lite any) bool {
	var want string
	switch v := lite.(type) {
	case int64:
		want = strconv.FormatInt(v, 10)
	case float64:
		want = strconv.FormatFloat(v, 'f', 2, 64)
	default:
		return mini == lite
	}
	text, _ := mini.(string)
	if !number.MatchString(text) {
		return false
	}
	a, _ := new(big.Rat).SetString(text)
	b, _ := new(big.Rat).SetString(want)
	return a.Cmp(b) == 0
}

func sameRows(mini, lite [][]any) bool {
	if len(mini) != len(lite) {
		return false
	}
	for i, row := range mini {
		if len(row) != len(lite[i]) {
			return false
		}
		for j, v := range row {
			if !sameValue(v, lite[i][j]) {
				return false
			}
		}
	}
	return true
}

// printTable aligns the columns.
func printTable(names []string, rows [][]any) {
	lines := [][]string{names}
	for _, row := range rows {
		line := make([]string, len(row))
		for i, v := range row {
			line[i] = "NULL"
			if v != nil {
				line[i] = v.(string)
			}
		}
		lines = append(lines, line)
	}
	widths := make([]int, len(names))
	for _, line := range lines {
		for i, v := range line {
			widths[i] = max(widths[i], utf8.RuneCountInString(v))
		}
	}
	for _, line := range lines {
		for i, v := range line {
			fmt.Printf("  %-*s", widths[i], v)
		}
		fmt.Println()
	}
}

// shop creates a small shop with made-up data and runs reports on it, checking each against SQLite.
func shop(program string, scale int) {
	lite := openLite(":memory:")
	db := start(program, "").create("shop")
	for _, t := range shopData(scale) {
		must(db, t.create())
		must(lite, forLite(t.create()))
		for _, sql := range t.inserts() {
			must(db, sql)
			must(lite, sql)
		}
		fmt.Printf("%s: %d rows\n", t.name, len(t.rows))
	}
	for _, r := range reports {
		began := time.Now()
		names, got, err := db.query(r.sql)
		miniTook := time.Since(began)
		check(err)
		began = time.Now()
		want := must(lite, asLite(r.sql))
		liteTook := time.Since(began)
		ok, verdict := sameRows(got, want), "equal"
		if !ok {
			verdict = "DIFFERENT"
		}
		fmt.Printf("\n%s\n  firecrest %.1f ms, sqlite in memory %.1f ms, %s\n", r.title, millis(miniTook), millis(liteTook), verdict)
		printTable(names, got)
		if !ok {
			quit(1)
		}
	}
}

func millis(d time.Duration) float64 { return d.Seconds() * 1000 }
