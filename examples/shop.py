"""Creates a small shop with made-up data and runs reports on it, checking each against SQLite.

usage: python3 examples/shop.py NEW_FILE [SCALE]

SCALE multiplies the rows; without it there are 10 cities, 40 customers, 300 sales and 30 refunds.
"""
import os, random, sqlite3, subprocess, sys, time
from datetime import date, timedelta
from decimal import Decimal

BIN = os.path.join(os.path.dirname(os.path.abspath(__file__)), "..", "minidb")

TABLES = {
    "city": "city_id INT, name TEXT",
    "customer": "customer_id INT, name TEXT, city_id INT, since DATE",
    "sale": "sale_id INT, customer_id INT, sold_on DATE, total DECIMAL(10,2), note TEXT",
    "refund": "refund_id INT, sale_id INT, amount DECIMAL(10,2), made_on DATE",
}

# The largest table comes first: it is read as a stream, and the joined ones are held in memory.
REPORTS = {
    "Refunds by city": """
        SELECT t.name AS city, COUNT(*) AS refunds, SUM(r.amount) AS refunded
        FROM sale s
        JOIN refund r ON r.sale_id = s.sale_id
        JOIN customer c ON c.customer_id = s.customer_id
        JOIN city t ON t.city_id = c.city_id
        WHERE r.made_on BETWEEN '2025-01-01' AND '2025-12-31'
        GROUP BY t.name ORDER BY refunded DESC, city LIMIT 5""",
    "Sales without a note by city": """
        SELECT t.name AS city, COUNT(*) AS sales, SUM(s.total) AS sold, MIN(s.sold_on) AS first_sale
        FROM sale s
        JOIN customer c ON c.customer_id = s.customer_id
        JOIN city t ON t.city_id = c.city_id
        WHERE s.note IS NULL AND s.sold_on >= '2025-01-01'
        GROUP BY t.name ORDER BY sold DESC, city LIMIT 5""",
    "Largest sales and their refund, if any": """
        SELECT s.sale_id AS sale, c.name AS customer, s.total AS total, r.made_on
        FROM sale s
        JOIN customer c ON c.customer_id = s.customer_id
        LEFT JOIN refund r ON r.sale_id = s.sale_id
        WHERE s.total > 150
        ORDER BY total DESC, sale LIMIT 5""",
}
SCAN = "SELECT COUNT(*) FROM sale WHERE total > 199.5"


def money(cents): return f"{cents // 100}.{cents % 100:02d}"


def data(scale=1):
    """The name and the rows of each table, the same on every run."""
    rnd = random.Random(1)
    first = date(2025, 1, 1)
    cities, customers, sales = 10 * (1 + scale // 100), 40 * scale, 300 * scale
    yield "city", [(i, f"City {i}") for i in range(1, cities + 1)]
    yield "customer", [(i, f"Customer {i}", rnd.randint(1, cities), str(first - timedelta(rnd.randint(0, 999)))) for i in range(1, customers + 1)]
    sold, refunds = [], []
    for i in range(1, sales + 1):
        day, total = first + timedelta(rnd.randint(0, 600)), rnd.randint(500, 20000)
        sold.append((i, rnd.randint(1, customers), str(day), money(total), None if rnd.random() < 0.3 else f"note {rnd.randrange(10**30):030d}"))
        if i % 10 == 0: refunds.append((len(refunds) + 1, i, money(rnd.randint(1, total)), str(day + timedelta(rnd.randint(1, 30)))))
    yield "sale", sold
    yield "refund", refunds


def literal(v): return "NULL" if v is None else str(v) if isinstance(v, int) else f"'{v}'"


def inserts(name, rows):
    return [f"INSERT INTO {name} VALUES " + ",".join("(" + ",".join(map(literal, r)) + ")" for r in rows[i:i + 5000])
            for i in range(0, len(rows), 5000)]


def same(a, b):
    if b is None: return a == "NULL"
    # SQLite answers a decimal as a float, or as an integer when it has no cents.
    if isinstance(b, (int, float)): return Decimal(a) == Decimal(str(round(b, 2)))
    return a == str(b)


def main(db, scale):
    if os.path.exists(db): sys.exit(f"{db} already exists")

    def mini(sql):
        r = subprocess.run([BIN, db, "-"], input=sql, capture_output=True, text=True)
        if r.returncode: sys.exit(r.stderr)
        return [l.split("\t") for l in r.stdout.split("\n")[:-1]]

    lite = sqlite3.connect(":memory:")
    for name, rows in data(scale):
        mini(f"CREATE TABLE {name} ({TABLES[name]})")
        lite.execute(f"CREATE TABLE {name} ({TABLES[name]})")
        lite.executemany(f"INSERT INTO {name} VALUES ({','.join('?' * len(rows[0]))})", rows)
        for s in inserts(name, rows): mini(s)
        print(f"{name}: {len(rows)} rows")
    for title, sql in REPORTS.items():
        t = time.perf_counter(); names, *got = mini(sql); mini_ms = (time.perf_counter() - t) * 1000
        t = time.perf_counter(); want = lite.execute(sql).fetchall(); lite_ms = (time.perf_counter() - t) * 1000
        ok = len(got) == len(want) and all(same(a, b) for g, w in zip(got, want) for a, b in zip(g, w))
        print(f"\n{title}\n  minidb {mini_ms:.0f} ms, sqlite in memory {lite_ms:.0f} ms, " + ("equal" if ok else "DIFFERENT"))
        widths = [max(len(l[i]) for l in [names] + got) for i in range(len(names))]
        for l in [names] + got: print("  " + "  ".join(c.ljust(n) for c, n in zip(l, widths)))
        if not ok: sys.exit(1)


if __name__ == "__main__":
    if len(sys.argv) not in (2, 3): sys.exit(__doc__)
    main(sys.argv[1], int(sys.argv[2]) if len(sys.argv) > 2 else 1)
