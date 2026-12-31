"""Runs random queries in minidb and in SQLite and compares the answers.

usage: python3 tools/compare_sqlite.py [SECONDS] [SEED]
"""
import random, sqlite3, sys, time
from decimal import Decimal

import client

seconds = float(sys.argv[1]) if len(sys.argv) > 1 else 20
seed = int(sys.argv[2]) if len(sys.argv) > 2 else random.randrange(10**6)
rnd = random.Random(seed)
TABLES = {"a": ["id", "k", "v", "d", "s"], "b": ["id", "k", "v", "d", "s"], "c": ["id", "k", "v", "d", "s"]}


def literal(col):
    if col in ("id", "k"): return str(rnd.randint(-1, 6))
    if col == "v": return f"{rnd.randint(-300, 300) / 100:.2f}"
    if col == "d": return f"'2026-0{rnd.randint(1, 3)}-1{rnd.randint(0, 9)}'"
    return "'" + rnd.choice(["", "x", "y", "é", "D''A"]) + "'"


def value(col): return "NULL" if rnd.random() < 0.15 else literal(col)


def condition(tables, depth=0):
    if depth < 2 and rnd.random() < 0.45:
        parts = [condition(tables, depth + 1) for _ in range(rnd.randint(2, 3))]
        text = "(" + rnd.choice([" AND ", " OR "]).join(parts) + ")"
        return "NOT " + text if rnd.random() < 0.25 else text
    t, c = rnd.choice(tables), rnd.choice(TABLES["a"])
    ref, kind = f"{t}.{c}", rnd.random()
    if kind < 0.15: return f"{ref} IS {rnd.choice(['', 'NOT '])}NULL"
    if kind < 0.3: return f"{ref} {rnd.choice(['', 'NOT '])}IN ({', '.join(value(c) for _ in range(rnd.randint(1, 6)))})"
    if kind < 0.45: return f"{ref} {rnd.choice(['', 'NOT '])}BETWEEN {literal(c)} AND {literal(c)}"
    op = rnd.choice(["=", "<>", "<", "<=", ">", ">="])
    if kind < 0.6: return f"{ref} {op} {rnd.choice(tables)}.{c}"
    return f"{ref} {op} {literal(c)}"


def query():
    used, sql = ["a"], " FROM a"
    for t in rnd.sample(["b", "c"], rnd.randint(0, 2)):
        c = rnd.choice(["id", "k", "v", "s", "d"])
        sql += f" {rnd.choice(['JOIN', 'LEFT JOIN'])} {t} ON {rnd.choice(used)}.{c} = {t}.{c}"
        used.append(t)
    if rnd.random() < 0.8: sql += " WHERE " + condition(used)
    if rnd.random() < 0.4:
        g = [f"{rnd.choice(used)}.{rnd.choice(['k', 's', 'd'])}"] if rnd.random() < 0.8 else []
        if not g and rnd.random() < 0.5: return "SELECT COUNT(*)" + sql, None
        t = rnd.choice(used)
        sql = "SELECT " + ", ".join(g + ["COUNT(*)", f"SUM({t}.v)", f"MIN({t}.d)", f"MAX({t}.s)", f"COUNT({t}.k)"]) + sql
        return sql + (f" GROUP BY {g[0]}" if g else ""), None
    cols = [f"{t}.{c}" for t in used for c in rnd.sample(TABLES[t], 2)]
    if rnd.random() < 0.4:
        desc = rnd.random() < 0.5
        return f"SELECT {cols[0]} AS o, {', '.join(cols[1:])}{sql} ORDER BY o{' DESC' if desc else ''}", True
    return "SELECT " + ", ".join(cols) + sql, None


def plain(x):
    """One spelling for each value: SQLite answers decimals as floats."""
    if x is None: return "NULL"
    # Adding zero turns the -0.00 of a sum of floats into 0.00.
    try: return str(Decimal(str(x)).quantize(Decimal("0.01")) + 0)
    except Exception: return str(x)


with client.Server() as server:
    db = server.create("t")

    def mini(sql):
        try: return [tuple(map(plain, r)) for r in db.query(sql)[1]]
        except client.Error as e: sys.exit(f"seed {seed}\n{sql}\n{e}")

    lite = sqlite3.connect(":memory:")
    for t in TABLES:
        # Any order, among others that no query reads: where a column is changes how it is found.
        extra = {f"x{i}": rnd.choice(["k", "d", "s"]) for i in range(rnd.randint(0, 9))}
        order = TABLES[t] + list(extra)
        rnd.shuffle(order)
        kinds = {"id": "INT", "k": "INT", "v": "DECIMAL(10,2)", "d": "DATE", "s": "TEXT"}
        create = f"CREATE TABLE {t} ({', '.join(f'{c} {kinds[extra.get(c, c)]}' for c in order)})"
        mini(create)
        lite.execute(create.replace("DECIMAL(10,2)", "NUMERIC").replace("DATE", "TEXT"))
        rows = ", ".join("(" + ", ".join(value(extra.get(c, c)) for c in order) + ")" for _ in range(25))
        mini(f"INSERT INTO {t} VALUES {rows}")
        lite.execute(f"INSERT INTO {t} VALUES {rows}")
    end, n, filled = time.time() + seconds, 0, 0
    while time.time() < end:
        sql, ordered = query()
        got, want = mini(sql), [tuple(map(plain, r)) for r in lite.execute(sql)]
        assert sorted(got) == sorted(want), f"seed {seed}\n{sql}\nonly minidb {sorted(set(got) - set(want))[:5]}\nonly sqlite {sorted(set(want) - set(got))[:5]}"
        if ordered: assert [r[0] for r in got] == [r[0] for r in want], f"order, seed {seed}\n{sql}"
        n, filled = n + 1, filled + bool(want)
    print(f"{n} queries equal to SQLite, {filled} with rows, seed {seed}")
