package main

import (
	"fmt"
	"math/big"
	"math/rand/v2"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

var columns = []string{"id", "k", "v", "d", "s"}

// random makes the tables and the queries. The same seed gives the same ones.
type random struct{ *rand.Rand }

func (r random) between(low, high int) int { return low + r.IntN(high-low+1) }

func (r random) chance(p float64) bool { return r.Float64() < p }

func (r random) choice(of ...string) string { return of[r.IntN(len(of))] }

// sample is n different ones of them, in any order.
func (r random) sample(of []string, n int) []string {
	of = slices.Clone(of)
	r.Shuffle(len(of), func(i, j int) { of[i], of[j] = of[j], of[i] })
	return of[:n]
}

func (r random) literal(column string) string {
	switch column {
	case "id", "k":
		return strconv.Itoa(r.between(-1, 6))
	case "v":
		cents := r.between(-300, 300)
		sign := ""
		if cents < 0 {
			sign, cents = "-", -cents
		}
		return fmt.Sprintf("%s%d.%02d", sign, cents/100, cents%100)
	case "d":
		return fmt.Sprintf("'2026-0%d-1%d'", r.between(1, 3), r.between(0, 9))
	}
	return "'" + r.choice("", "x", "y", "é", "D''A") + "'"
}

func (r random) value(column string) string {
	if r.chance(0.15) {
		return "NULL"
	}
	return r.literal(column)
}

// values is n of them, separated by commas.
func (r random) values(n int, column func(i int) string) string {
	out := make([]string, n)
	for i := range out {
		out[i] = r.value(column(i))
	}
	return strings.Join(out, ", ")
}

func (r random) condition(tables []string, depth int) string {
	if depth < 2 && r.chance(0.45) {
		parts := make([]string, r.between(2, 3))
		for i := range parts {
			parts[i] = r.condition(tables, depth+1)
		}
		text := "(" + strings.Join(parts, r.choice(" AND ", " OR ")) + ")"
		if r.chance(0.25) {
			return "NOT " + text
		}
		return text
	}
	c := r.choice(columns...)
	ref, kind := r.choice(tables...)+"."+c, r.Float64()
	switch {
	case kind < 0.15:
		return ref + " IS " + r.choice("", "NOT ") + "NULL"
	case kind < 0.3:
		return ref + " " + r.choice("", "NOT ") + "IN (" + r.values(r.between(1, 6), func(int) string { return c }) + ")"
	case kind < 0.45:
		return ref + " " + r.choice("", "NOT ") + "BETWEEN " + r.literal(c) + " AND " + r.literal(c)
	}
	ref += " " + r.choice("=", "<>", "<", "<=", ">", ">=") + " "
	if kind < 0.6 {
		return ref + r.choice(tables...) + "." + c
	}
	return ref + r.literal(c)
}

// query also says whether the first column defines the order of the rows.
func (r random) query() (sql string, ordered bool) {
	used, sql := []string{"a"}, " FROM a"
	for _, t := range r.sample([]string{"b", "c"}, r.between(0, 2)) {
		c := r.choice(columns...)
		sql += fmt.Sprintf(" %s %s ON %s.%s = %s.%s", r.choice("JOIN", "LEFT JOIN"), t, r.choice(used...), c, t, c)
		used = append(used, t)
	}
	if r.chance(0.8) {
		sql += " WHERE " + r.condition(used, 0)
	}
	if r.chance(0.4) {
		group := ""
		if r.chance(0.8) {
			group = r.choice(used...) + "." + r.choice("k", "s", "d")
		} else if r.chance(0.5) {
			return "SELECT COUNT(*)" + sql, false
		}
		t := r.choice(used...)
		totals := fmt.Sprintf("COUNT(*), SUM(%s.v), MIN(%s.d), MAX(%s.s), COUNT(%s.k)", t, t, t, t)
		if group == "" {
			return "SELECT " + totals + sql, false
		}
		return "SELECT " + group + ", " + totals + sql + " GROUP BY " + group, false
	}
	var refs []string
	for _, t := range used {
		for _, c := range r.sample(columns, 2) {
			refs = append(refs, t+"."+c)
		}
	}
	if r.chance(0.4) {
		refs[0] += " AS o"
		return "SELECT " + strings.Join(refs, ", ") + sql + " ORDER BY o" + r.choice("", " DESC"), true
	}
	return "SELECT " + strings.Join(refs, ", ") + sql, false
}

var number = regexp.MustCompile(`^-?[0-9]+(\.[0-9]+)?$`)

// plain has one spelling for each value: SQLite answers decimals as floats.
func plain(v any) string {
	var text string
	switch v := v.(type) {
	case nil:
		return "NULL"
	case float64:
		text = strconv.FormatFloat(v, 'f', -1, 64)
	default:
		text = fmt.Sprint(v)
	}
	if !number.MatchString(text) {
		return text
	}
	n, _ := new(big.Rat).SetString(text)
	text = n.FloatString(2)
	if text == "-0.00" { // a sum of floats
		return "0.00"
	}
	return text
}

func plainRows(rows [][]any) [][]string {
	out := make([][]string, len(rows))
	for i, row := range rows {
		for _, v := range row {
			out[i] = append(out[i], plain(v))
		}
	}
	return out
}

// only is the first rows of a that are not in b. Both are sorted.
func only(a, b [][]string) [][]string {
	var out [][]string
	for _, row := range slices.CompactFunc(slices.Clone(a), slices.Equal) {
		if _, found := slices.BinarySearchFunc(b, row, slices.Compare); !found && len(out) < 5 {
			out = append(out, row)
		}
	}
	return out
}

// compareSQLite runs random queries in minidb and in SQLite and compares the answers.
func compareSQLite(program string, seconds float64, seed int64) {
	r := random{rand.New(rand.NewPCG(uint64(seed), 0))}
	db, lite := start(program, "").create("t"), openLite(":memory:")
	ask := func(db database, sql string) [][]string {
		_, rows, err := db.query(sql)
		if err != nil {
			check(fmt.Errorf("seed %d\n%s\n%w", seed, sql, err))
		}
		return plainRows(rows)
	}

	kinds := map[string]string{"id": "INT", "k": "INT", "v": "DECIMAL(10,2)", "d": "DATE", "s": "TEXT"}
	for _, t := range []string{"a", "b", "c"} {
		// Any order, among others that no query reads: where a column is changes how it is found.
		type column struct{ name, like string }
		var order []column
		for _, c := range columns {
			order = append(order, column{c, c})
		}
		for i := range r.between(0, 9) {
			order = append(order, column{fmt.Sprintf("x%d", i), r.choice("k", "d", "s")})
		}
		r.Shuffle(len(order), func(i, j int) { order[i], order[j] = order[j], order[i] })
		defs := make([]string, len(order))
		for i, c := range order {
			defs[i] = c.name + " " + kinds[c.like]
		}
		create := "CREATE TABLE " + t + " (" + strings.Join(defs, ", ") + ")"
		ask(db, create)
		ask(lite, forLite(create))
		rows := make([]string, 25)
		for i := range rows {
			rows[i] = "(" + r.values(len(order), func(i int) string { return order[i].like }) + ")"
		}
		insert := "INSERT INTO " + t + " VALUES " + strings.Join(rows, ", ")
		ask(db, insert)
		ask(lite, insert)
	}

	n, filled := 0, 0
	for end := time.Now().Add(time.Duration(seconds * float64(time.Second))); time.Now().Before(end); n++ {
		sql, ordered := r.query()
		got, want := ask(db, sql), ask(lite, sql)
		first := func(a, b []string) bool { return a[0] == b[0] }
		inOrder := !ordered || slices.EqualFunc(got, want, first)
		slices.SortFunc(got, slices.Compare)
		slices.SortFunc(want, slices.Compare)
		if !slices.EqualFunc(got, want, slices.Equal) {
			check(fmt.Errorf("seed %d\n%s\nonly minidb %q\nonly sqlite %q", seed, sql, only(got, want), only(want, got)))
		}
		if !inOrder {
			check(fmt.Errorf("order, seed %d\n%s", seed, sql))
		}
		if len(want) > 0 {
			filled++
		}
	}
	fmt.Printf("%d queries equal to SQLite, %d with rows, seed %d\n", n, filled, seed)
}
