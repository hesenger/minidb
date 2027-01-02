package main

import (
	"fmt"
	"math/big"
	"math/rand/v2"
	"os"
	"path/filepath"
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
	// None with an accent, which Firecrest sorts beside its letter and SQLite after all of them.
	return "'" + r.choice("", "x", "y", "ж", "D''A") + "'"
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

// whole is an expression of whole numbers that means the same in SQLite. So there are no
// decimals, which are floats there, and it divides by what is not zero.
func (r random) whole(tables []string, depth int) string {
	if depth > 1 || r.chance(0.3) {
		return r.choice(tables...) + "." + r.choice("id", "k")
	}
	a, b := r.whole(tables, depth+1), r.whole(tables, depth+1)
	switch r.IntN(8) {
	case 0:
		return "(" + a + r.choice(" + ", " - ", " * ") + b + ")"
	case 1:
		return "(" + a + r.choice(" / ", " % ") + r.choice("2", "3", "-2") + ")"
	case 2:
		return "CASE WHEN " + r.condition(tables, 2) + " THEN " + a + r.choice("", " ELSE "+b) + " END"
	case 3:
		return "CASE " + a + " WHEN " + r.literal("k") + " THEN " + b + " WHEN 2 THEN 9 ELSE -1 END"
	case 4:
		return "COALESCE(" + a + ", " + b + ", 0)"
	case 5:
		return "NULLIF(" + a + ", " + b + ")"
	case 6:
		return "IIF(" + r.condition(tables, 2) + ", " + a + ", " + b + ")"
	}
	return "-ABS(" + a + ")"
}

// text is the same, of texts.
func (r random) text(tables []string) string {
	s := r.choice(tables...) + ".s"
	return r.choice(s, "SUBSTRING("+s+", 2, 2)", "REPLACE("+s+", 'x', 'yy')", "CONCAT("+s+", '-', "+r.whole(tables, 1)+")", "COALESCE("+s+", 'none')")
}

func (r random) expression(tables []string) string {
	if r.chance(0.3) {
		return r.text(tables)
	}
	return r.whole(tables, 0)
}

// far is a value that few rows have, and that no query names.
func (r random) far(column string) string {
	switch n := r.between(1000, 9999); column {
	case "id", "k":
		return strconv.Itoa(n*r.between(0, 1)*2 - n)
	case "v":
		return fmt.Sprintf("%d.%02d", n, r.IntN(100))
	case "d":
		return fmt.Sprintf("'%d-05-11'", r.between(1900, 2099))
	default:
		return fmt.Sprintf("'%s%d'", r.choice("", "x", "yy", "ж"), n)
	}
}

// index creates one in Firecrest, or drops it. They change what is read, and never what is answered.
func (r random) index(table string, has map[string]bool) string {
	name := fmt.Sprintf("%s%d", table, r.IntN(4))
	has[name] = !has[name]
	if !has[name] {
		return "DROP INDEX " + name + " ON " + table
	}
	key := r.sample(columns, r.between(1, 4))
	for i := range key {
		key[i] += r.choice("", "", " DESC")
	}
	return "CREATE INDEX " + name + " ON " + table + " (" + strings.Join(key, ", ") + ")"
}

// change writes in one table, without making it grow much.
func (r random) change(table string) string {
	where := " WHERE " + r.condition([]string{table}, 1) + " AND " + r.condition([]string{table}, 1)
	switch r.IntN(6) {
	case 0:
		return "DELETE FROM " + table + where + " AND " + table + ".id = " + r.literal("id")
	case 1, 2:
		return "INSERT INTO " + table + " (id, k, v, d, s) VALUES (" + r.values(5, func(i int) string { return columns[i] }) + ")"
	}
	c := r.choice(columns...)
	return "UPDATE " + table + " SET " + c + " = " + r.value(c) + where
}

// inner is a subquery over one or two tables that answers one column, maybe reading the row outside.
// Its tables have names of their own, as the ones outside go up to three. No total is asked for a
// value that only some rows would have.
func (r random) inner(outside []string, column func(tables []string) string) string {
	tables, sql := []string{"q"}, " FROM "+r.choice("a", "b", "c")+" q"
	if r.chance(0.2) {
		tables = append(tables, "p")
		sql += fmt.Sprintf(" JOIN %s p ON p.%s = q.%[2]s", r.choice("a", "b", "c"), r.choice(columns...))
	}
	var conds []string
	if len(outside) > 0 && r.chance(0.7) {
		c := r.choice(columns...)
		conds = append(conds, fmt.Sprintf("%s.%s = %s.%[2]s", r.choice(tables...), c, r.choice(outside...)))
	}
	if r.chance(0.3) {
		conds = append(conds, r.condition(append(tables, outside...), 2))
	}
	if r.chance(0.4) {
		conds = append(conds, r.condition(tables, 1))
	}
	r.Shuffle(len(conds), func(i, j int) { conds[i], conds[j] = conds[j], conds[i] })
	if len(conds) > 0 {
		sql += " WHERE " + strings.Join(conds, " AND ")
	}
	return "(SELECT " + column(tables) + sql
}

// asks is a condition with a subquery.
func (r random) asks(tables []string) string {
	c := r.choice(columns...)
	same := func(inside []string) string { return r.choice(inside...) + "." + c }
	not := r.choice("", "NOT ")
	switch r.IntN(4) {
	case 0:
		return not + "EXISTS " + r.inner(tables, func([]string) string { return "1" }) + ")"
	case 1, 2:
		return r.choice(tables...) + "." + c + " " + not + "IN " + r.inner(tables, same) + ")"
	}
	return r.choice(tables...) + "." + c + r.choice(" = ", " < ", " >= ") + r.single(tables, c)
}

// single is a subquery that gives one value: a total, or the first row by its value.
func (r random) single(tables []string, c string) string {
	if r.chance(0.6) || c == "v" {
		total := r.choice("MIN", "MAX")
		return r.inner(tables, func(inside []string) string { return total + "(" + r.choice(inside...) + "." + c + ")" }) + ")"
	}
	return r.inner(tables, func([]string) string { return "q." + c }) + " ORDER BY q." + c + r.choice("", " DESC") + " LIMIT 1)"
}

// source is a table, or a subquery or a view that has all of its columns.
func (r random) source(t string) string {
	switch kind := r.Float64(); {
	case kind < 0.7:
		return t
	case kind < 0.8:
		return r.choice(views...) + " " + t
	}
	return "(" + r.body(t) + ") " + t
}

var views = []string{"x", "y", "z"}

// body is a query that answers the columns of a table.
func (r random) body(t string) string {
	where, other := "", r.choice("a", "b", "c")
	if r.chance(0.5) {
		where = " WHERE " + r.condition([]string{"q"}, 1)
	}
	switch r.IntN(5) {
	case 0:
		return "SELECT k AS id, k, MAX(v) AS v, MIN(d) AS d, MAX(s) AS s FROM " + t + " q" + where + " GROUP BY k"
	case 1:
		return "SELECT id, k, v, d, s FROM " + t + " q" + where + r.choice(" UNION ", " UNION ALL ", " EXCEPT ", " INTERSECT ") + "SELECT id, k, v, d, s FROM " + other
	case 2:
		return "SELECT DISTINCT k + 1 AS id, k, v, d, s FROM " + t + " q" + where
	case 3:
		return fmt.Sprintf("SELECT q.id, p.k, q.v, p.d, q.s FROM %s q LEFT JOIN %s p ON p.%s = q.%[3]s%s", t, other, r.choice(columns...), where)
	}
	return "SELECT id, k, v, d, s FROM " + t + " q" + where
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
	case kind < 0.2:
		return r.whole(tables, 1) + " " + r.choice("=", "<>", "<", ">=") + " " + r.whole(tables, 1)
	case kind < 0.23:
		return r.choice(tables...) + ".s " + r.choice("", "NOT ") + "LIKE " + r.choice("'x%'", "'_'", "'%''%'", "'%'")
	case kind < 0.35:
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
	if r.chance(0.05) {
		return r.again(), false
	}
	used, sql := []string{"a"}, " FROM "+r.source("a")
	for _, t := range r.sample([]string{"b", "c"}, r.between(0, 2)) {
		c := r.choice(columns...)
		same := func(c string) string { return fmt.Sprintf("%s.%s = %s.%s", r.choice(used...), c, t, c) }
		on := same(c)
		if r.chance(0.2) {
			parts := []string{on, same(r.choice(columns...))}
			if r.chance(0.3) {
				parts[1] += " AND " + r.condition([]string{t}, 2)
			}
			if r.chance(0.3) {
				parts = append(parts, t+".id = "+r.choice(used...)+".k")
			}
			on = "(" + strings.Join(parts, " OR ") + ")"
		}
		sql += " " + r.choice("JOIN", "JOIN", "LEFT JOIN", "LEFT JOIN", "RIGHT JOIN", "FULL JOIN") + " " + r.source(t) + " ON " + on
		used = append(used, t)
		if r.chance(0.3) {
			sql += " AND " + r.condition(used, 1)
		}
	}
	if r.chance(0.8) {
		sql += " WHERE " + r.condition(used, 0)
		if r.chance(0.4) {
			sql += r.choice(" AND ", " AND ", " OR ") + r.asks(used)
		}
	}
	if r.chance(0.4) {
		group := ""
		if r.chance(0.8) {
			group = r.choice(used...) + "." + r.choice("k", "s", "d")
			if r.chance(0.4) {
				group = r.expression(used)
			}
		} else if r.chance(0.5) {
			return "SELECT COUNT(*)" + sql, false
		}
		t := r.choice(used...)
		totals := fmt.Sprintf("COUNT(*), SUM(%s.v), MIN(%s.d), MAX(%s.s), COUNT(%s.k), SUM(%s), COUNT(DISTINCT %s.%s)", t, t, t, t, r.whole(used, 0), t, r.choice(columns...))
		if group == "" {
			return "SELECT " + totals + sql, false
		}
		sql = "SELECT " + group + " AS o, " + totals + sql + " GROUP BY " + group
		if r.chance(0.3) {
			sql += fmt.Sprintf(" HAVING %s(%s) %s %d", r.choice("COUNT", "SUM", "MAX"), r.whole(used, 1), r.choice(">", "<="), r.between(0, 4))
		}
		// NULL is a group too, and comes first.
		if r.chance(0.5) {
			return sql + " ORDER BY " + r.choice("o", "1", group) + r.choice("", " DESC"), true
		}
		return sql, false
	}
	if r.chance(0.2) {
		return r.window(used, sql)
	}
	if r.chance(0.15) {
		return "SELECT DISTINCT " + r.expression(used) + " AS o" + sql + " ORDER BY o" + r.choice("", " DESC") + r.choice("", " LIMIT 3"), true
	}
	var refs []string
	for _, t := range used {
		for _, c := range r.sample(columns, 2) {
			refs = append(refs, t+"."+c)
		}
	}
	if r.chance(0.5) {
		refs[0] = r.expression(used)
	}
	if r.chance(0.2) {
		c := r.choice(columns...)
		refs[len(refs)-1] = r.single(used, c)
	}
	if r.chance(0.4) {
		refs[0] += " AS o"
		return "SELECT " + strings.Join(refs, ", ") + sql + " ORDER BY o" + r.choice("", " DESC"), true
	}
	if r.chance(0.3) {
		// Only what it is sorted by, because the rows that are equal can come in any order.
		by := r.sample(columns, r.between(1, 2))
		for i := range by {
			by[i] = r.choice(used...) + "." + by[i]
		}
		return "SELECT " + strings.Join(by, ", ") + sql + " ORDER BY " + by[0] + r.choice("", " DESC") + ", " + strings.Join(by, r.choice("", " DESC")+", ") + r.choice("", " DESC") + " LIMIT " + strconv.Itoa(r.between(0, 5)) + r.choice("", " OFFSET "+strconv.Itoa(r.between(0, 5))), true
	}
	return "SELECT " + strings.Join(refs, ", ") + sql, false
}

// again is a query that reads its own rows, for some steps.
func (r random) again() string {
	c, d := r.choice("id", "k"), r.choice("id", "k")
	first := "SELECT id, k, s, 1 AS n FROM a WHERE " + r.condition([]string{"a"}, 1)
	next := fmt.Sprintf("SELECT t.id, t.k, t.s, w.n + 1 FROM w %s %s t ON t.%s = w.%s WHERE w.n < %d", r.choice("JOIN", "LEFT JOIN"), r.choice("a", "b", "c"), c, d, r.between(1, 3))
	return "WITH RECURSIVE w (id, k, s, n) AS (" + first + " UNION ALL " + next + ") " + r.choice("SELECT id, k, s, n FROM w", "SELECT n, COUNT(*), COUNT(DISTINCT s) FROM w GROUP BY n", "SELECT w.n, b.v FROM w JOIN b ON b.id = w.k")
}

// window asks for values over several rows. The order of a number has every table's id, because equal
// rows could have any. Half of the time it is a page of the rows by their number.
func (r random) window(used []string, sql string) (string, bool) {
	col := func() string { return r.choice(used...) + "." + r.choice(columns...) }
	var ids, every []string
	for _, t := range used {
		ids = append(ids, t+".id", t+".k", t+".v", t+".d", t+".s")
		for _, c := range r.sample(columns, 2) {
			every = append(every, t+"."+c)
		}
	}
	over := func(order string) string {
		part := ""
		if r.chance(0.6) {
			part = "PARTITION BY " + col() + " "
		}
		return " OVER (" + part + order + ")"
	}
	by := "ORDER BY " + col() + r.choice("", " DESC")
	exact := by + ", " + strings.Join(ids, ", ")
	number := "ROW_NUMBER()" + over(exact)
	total := r.choice("COUNT(*)", "SUM("+r.choice(used...)+".v)", "MIN("+col()+")", "MAX("+col()+")", "COUNT("+col()+")")
	totals := []string{total + over(""), total + over(by), total + over(exact+" ROWS UNBOUNDED PRECEDING"), r.choice("RANK()", "DENSE_RANK()") + over(by), "COUNT(*) OVER ()"}
	values := strings.Join(append(r.sample(totals, r.between(1, 3)), every...), ", ")
	if r.chance(0.5) {
		return "SELECT " + number + " AS n, " + values + sql, false
	}
	// Each column needs its own name to be asked for from outside.
	inner := "SELECT ROW_NUMBER() OVER (" + exact + ") AS n, " + totals[r.IntN(len(totals))] + " AS w" + sql
	from := r.between(0, 6)
	return fmt.Sprintf("SELECT n, w FROM (%s) q WHERE n > %d AND n <= %d ORDER BY n", inner, from, from+r.between(0, 6)), true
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

// low is where a query changes the way it works, so near zero that tables of some rows are on
// both sides: rows looked for in an index, values before a hash, a sort that goes to disk.
var low = []limit{
	{"table.blood", "HELD", 12},
	{"subquery.blood", "TRIES", 3},
	{"subquery.blood", "WORTH", 100},
	{"paths.blood", "MANY", 8},
	{"memory.blood", "ROOM", 6000},
	{"memory.blood", "LITTLE", 2048},
	{"sort.blood", "CHUNK", 256},
	{"sort.blood", "FEW", 4},
	{"tree.blood", "LOT", 3},
}

// compareSQLite runs random queries in Firecrest, twice, and in SQLite and compares the answers.
// With `driver` tds, through the protocol of SQL Server.
func compareSQLite(program, driver string, seconds float64, seed int64) {
	r := random{rand.New(rand.NewPCG(uint64(seed), 0))}
	folder, err := os.MkdirTemp("", "low")
	check(err)
	atQuit = append(atQuit, func() { os.RemoveAll(folder) })
	buildWith(filepath.Join(folder, "src"), low...)
	// As it is, and with low limits.
	dbs := []database{}
	for _, program := range []string{program, filepath.Join(folder, "src", "firecrest")} {
		if driver == "tds" {
			dbs = append(dbs, startWith(program, "", "--tds", "0").createTDS("t"))
		} else {
			dbs = append(dbs, start(program, "").create("t"))
		}
	}
	lite := openLite(":memory:")
	ask := func(db database, sql string) [][]string {
		_, rows, err := db.query(sql)
		if err != nil {
			check(fmt.Errorf("seed %d\n%s\n%w", seed, sql, err))
		}
		return plainRows(rows)
	}
	both := func(sql string) {
		for _, db := range dbs {
			ask(db, sql)
		}
	}

	kinds := map[string]string{"id": "BIGINT", "k": "BIGINT", "v": "DECIMAL(10,2)", "d": "DATE", "s": "TEXT"}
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
		both(create)
		ask(lite, forLite(create))
		rows := make([]string, 25)
		for i := range rows {
			rows[i] = "(" + r.values(len(order), func(i int) string { return order[i].like }) + ")"
		}
		// An index is for finding few rows among many.
		for range r.between(0, 2) * 200 {
			row := make([]string, len(order))
			for i, c := range order {
				row[i] = r.far(c.like)
				if r.chance(0.02) {
					row[i] = r.value(c.like)
				}
			}
			rows = append(rows, "("+strings.Join(row, ", ")+")")
		}
		insert := "INSERT INTO " + t + " VALUES " + strings.Join(rows, ", ")
		both(insert)
		ask(lite, insert)
	}

	for _, v := range views {
		create := "CREATE VIEW " + v + " AS " + r.body(r.choice("a", "b", "c"))
		both(create)
		ask(lite, create)
	}

	n, filled := 0, 0
	has := map[string]bool{}
	for _, t := range []string{"a", "b", "c"} {
		for range r.between(0, 3) {
			both(r.index(t, has))
		}
	}
	for end := time.Now().Add(time.Duration(seconds * float64(time.Second))); time.Now().Before(end); n++ {
		if r.chance(0.01) {
			both(r.index(r.choice("a", "b", "c"), has))
		}
		if r.chance(0.02) {
			sql := r.change(r.choice("a", "b", "c"))
			both(sql)
			ask(lite, sql)
		}
		sql, ordered := r.query()
		expected := ask(lite, sql)
		want := slices.Clone(expected)
		slices.SortFunc(want, slices.Compare)
		for i, db := range dbs {
			which := []string{"usual", "low"}[i]
			got := ask(db, sql)
			first := func(a, b []string) bool { return a[0] == b[0] }
			inOrder := !ordered || slices.EqualFunc(got, expected, first)
			slices.SortFunc(got, slices.Compare)
			if !slices.EqualFunc(got, want, slices.Equal) {
				check(fmt.Errorf("seed %d, %s limits\n%s\nonly firecrest %q\nonly sqlite %q", seed, which, sql, only(got, want), only(want, got)))
			}
			if !inOrder {
				check(fmt.Errorf("order, seed %d, %s limits\n%s", seed, which, sql))
			}
		}
		if len(want) > 0 {
			filled++
		}
	}
	for _, db := range dbs {
		for _, row := range ask(db, "CHECK INDEXES") {
			if row[3] != plain(nil) {
				check(fmt.Errorf("seed %d, index %q", seed, row))
			}
		}
	}
	fmt.Printf("%d queries equal to SQLite, %d with rows, seed %d\n", n, filled, seed)
}
