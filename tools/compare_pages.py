"""Measures minidb with pages of 4, 8 and 16 KB, and SQLite on disk: reports and writes.

usage: python3 tools/compare_pages.py NEW_FOLDER

minidb runs as a server, with one client, and SQLite inside this process. Both get the same text.

SQLite uses WAL, synchronous=FULL and fullfsync, which is what minidb guarantees on a Mac. Every
read comes from the cache of the system; a cold disk is not measured.
"""
import atexit, os, re, shutil, sqlite3, statistics, subprocess, sys, time
from concurrent.futures import ThreadPoolExecutor

import client, shop

HERE = os.path.dirname(os.path.dirname(os.path.abspath(__file__)))

if len(sys.argv) != 2: sys.exit(__doc__)
FOLDER = os.path.abspath(sys.argv[1])
os.makedirs(FOLDER)
SIZES = [4096, 8192, 16384]
ROWS, TEXT = 200_000, 100
TIMES = 7


def build(size):
    d = os.path.join(FOLDER, f"src{size}")
    os.makedirs(d)
    for f in os.listdir(HERE):
        if f.endswith(".blood"): shutil.copy(os.path.join(HERE, f), d)
    p = os.path.join(d, "page.blood")
    s, n = re.subn(r"pub const SIZE: u64 = \d+", f"pub const SIZE: u64 = {size}", open(p).read())
    assert n == 1
    open(p, "w").write(s)
    subprocess.run(["blood", "build", "-o", "minidb"], cwd=d, check=True, capture_output=True)
    return d


def check(d): return (subprocess.run(["blood", "test"], cwd=d, capture_output=True, text=True).stdout.strip() or "failed").split("\n")[-1]


with ThreadPoolExecutor(3) as ex:
    folders = dict(zip(SIZES, ex.map(build, SIZES)))
    tests = dict(zip(SIZES, ex.map(check, folders.values())))
for size, r in tests.items(): print(f"tests with {size}: {r}")
if not all(" failed=0 " in r and " refused=0" in r for r in tests.values()): sys.exit(1)


def connect(name):
    c = sqlite3.connect(os.path.join(FOLDER, name), isolation_level=None)
    for p in ("journal_mode=WAL", "synchronous=FULL", "fullfsync=1", "checkpoint_fullfsync=1"): c.execute("PRAGMA " + p)
    return c


servers = {size: client.Server(os.path.join(FOLDER, f"data{size}"), os.path.join(d, "minidb")) for size, d in folders.items()}
for server in servers.values(): atexit.register(server.__exit__)


def ms(f):
    f()
    times = []
    for _ in range(TIMES):
        t = time.perf_counter(); f(); times.append((time.perf_counter() - t) * 1000)
    return statistics.median(times)


table = {}
def note(line, column, v): table.setdefault(line, {})[column] = v


# Reports.
lite = connect("reports.sqlite")
dbs = {size: server.create("reports") for size, server in servers.items()}
for name, rows in shop.data(2000):
    statements = [f"CREATE TABLE {name} ({shop.TABLES[name]})"] + shop.inserts(name, rows)
    for sql in statements: lite.execute(sql)
    with ThreadPoolExecutor(3) as ex: list(ex.map(lambda db: [db.query(sql) for sql in statements], dbs.values()))
lite.execute("PRAGMA wal_checkpoint(TRUNCATE)")
for size in SIZES: note("file of the reports, MB", size, os.path.getsize(os.path.join(servers[size].folder, "reports.db")) / 1e6)
note("file of the reports, MB", "sqlite", os.path.getsize(os.path.join(FOLDER, "reports.sqlite")) / 1e6)
for title, sql in {**shop.REPORTS, "Scan of the sales": shop.SCAN}.items():
    answers = [db.query(sql)[1] for db in dbs.values()]
    assert answers[0] == answers[1] == answers[2] and len(answers[0]) == len(lite.execute(sql).fetchall())
    for size, db in dbs.items(): note(title + ", ms", size, ms(lambda: db.query(sql)))
    note(title + ", ms", "sqlite", ms(lambda: lite.execute(sql).fetchall()))

# Writes: one at a time, because they compete for the disk.
text = "x" * TEXT


def writes(run, key, batch, n):
    """Thousands of rows in a second, and the milliseconds of one INSERT."""
    run(f"CREATE TABLE a (id INT{' PRIMARY KEY' if key else ''}, t TEXT)")
    statements = ["INSERT INTO a VALUES " + ",".join(f"({j},'{text}')" for j in range(at, at + batch)) for at in range(0, n, batch)]
    began = time.perf_counter()
    for sql in statements: run(sql)
    rate = n / (time.perf_counter() - began) / 1000
    began = time.perf_counter()
    for j in range(100): run(f"INSERT INTO a VALUES ({n + j},'{text}')")
    return rate, (time.perf_counter() - began) * 10


for key in (False, True):
    with_key = " with key" if key else ""
    for batch in (5000, 100):
        n = ROWS if batch == 5000 else ROWS // 10
        for column in [*SIZES, "sqlite"]:
            runs = []
            for i in range(3):
                name = f"w_{batch}_{int(key)}_{i}"
                db = connect(name + ".sqlite") if column == "sqlite" else servers[column].create(name)
                runs.append(writes(db.execute if column == "sqlite" else db.query, key, batch, n))
                db.close()
            note(f"batches of {batch}{with_key}, thousand rows/s", column, statistics.median(r[0] for r in runs))
            if batch == 5000: note(f"one INSERT{with_key}, ms", column, statistics.median(r[1] for r in runs))

print(f"\n{'':56}{'4 KB':>9}{'8 KB':>9}{'16 KB':>9}{'SQLite':>9}")
for line, v in table.items(): print(f"{line:56}" + "".join(f"{v[c]:9.1f}" for c in [*SIZES, "sqlite"]))
