"""Measures minidb with pages of 4, 8 and 16 KB, and SQLite on disk: reports and writes.

usage: python3 compare_pages.py NEW_FOLDER

SQLite uses WAL, synchronous=FULL and fullfsync, which is what minidb guarantees on a Mac. Every
read comes from the cache of the system; a cold disk is not measured.
"""
import os, re, shutil, sqlite3, statistics, subprocess, sys, time
from concurrent.futures import ThreadPoolExecutor

HERE = os.path.dirname(os.path.abspath(__file__))
sys.path.insert(0, os.path.join(HERE, "examples"))
import shop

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
    for target in (["-o", "minidb"], ["minidb.bench.main", "-o", "bench"]):
        subprocess.run(["blood", "build", *target], cwd=d, check=True, capture_output=True)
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


def mini(size, db, sql):
    r = subprocess.run([os.path.join(folders[size], "minidb"), os.path.join(FOLDER, db), "-"], input=sql, capture_output=True, text=True)
    if r.returncode: sys.exit(r.stderr)
    return r.stdout.split("\n")[1:-1]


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
for name, rows in shop.data(2000):
    create = f"CREATE TABLE {name} ({shop.TABLES[name]})"
    lite.execute(create)
    lite.execute("BEGIN"); lite.executemany(f"INSERT INTO {name} VALUES ({','.join('?' * len(rows[0]))})", rows); lite.execute("COMMIT")
    statements = [create] + shop.inserts(name, rows)
    def load(size):
        for s in statements: mini(size, f"r{size}.db", s)
    with ThreadPoolExecutor(3) as ex: list(ex.map(load, SIZES))
lite.execute("PRAGMA wal_checkpoint(TRUNCATE)")
for size in SIZES: note("file of the reports, MB", size, os.path.getsize(os.path.join(FOLDER, f"r{size}.db")) / 1e6)
note("file of the reports, MB", "sqlite", os.path.getsize(os.path.join(FOLDER, "reports.sqlite")) / 1e6)
for title, sql in {**shop.REPORTS, "Scan of the sales": shop.SCAN}.items():
    answers = {size: mini(size, f"r{size}.db", sql) for size in SIZES}
    assert answers[4096] == answers[8192] == answers[16384] and len(answers[4096]) == len(lite.execute(sql).fetchall())
    for size in SIZES: note(title + ", ms", size, ms(lambda: mini(size, f"r{size}.db", sql)))
    note(title + ", ms", "sqlite", ms(lambda: lite.execute(sql).fetchall()))

# Writes: one at a time, because they compete for the disk.
text = "x" * TEXT
for key in (False, True):
    with_key = " with key" if key else ""
    for batch in (5000, 100):
        n = ROWS if batch == 5000 else ROWS // 10
        rate = f"batches of {batch}{with_key}, thousand rows/s"
        for size in SIZES:
            runs = []
            for i in range(3):
                file = os.path.join(FOLDER, f"w{size}-{batch}-{key}-{i}.db")
                r = subprocess.run([os.path.join(folders[size], "bench"), file, str(n), str(TEXT), str(batch)] + (["key"] if key else []),
                                   capture_output=True, text=True)
                if r.returncode: sys.exit(r.stderr)
                runs.append(dict(l.split("\t") for l in r.stdout.splitlines()))
                os.remove(file); os.remove(file + ".log")
            m = {k: statistics.median(int(x[k]) for x in runs) for k in runs[0]}
            note(rate, size, m["insert_rows_s"] / 1000)
            if batch == 5000:
                note(f"one INSERT{with_key}, ms", size, m["one_insert_us"] / 1000)
                if not key: note("file of the writes, MB", size, m["file_bytes"] / 1e6)
        runs, single = [], []
        for i in range(3):
            c = connect(f"w-{batch}-{key}-{i}.sqlite")
            c.execute(f"CREATE TABLE a (id INTEGER{' PRIMARY KEY' if key else ''}, t TEXT)")
            began = time.perf_counter()
            for at in range(0, n, batch):
                c.execute("BEGIN"); c.executemany("INSERT INTO a VALUES (?, ?)", ((j, text) for j in range(at, at + batch))); c.execute("COMMIT")
            c.execute("PRAGMA wal_checkpoint(TRUNCATE)")
            runs.append(n / (time.perf_counter() - began) / 1000)
            began = time.perf_counter()
            for j in range(100): c.execute("INSERT INTO a VALUES (?, ?)", (n + j, text))
            single.append((time.perf_counter() - began) * 10)
            c.close()
        note(rate, "sqlite", statistics.median(runs))
        if batch == 5000:
            note(f"one INSERT{with_key}, ms", "sqlite", statistics.median(single))
            if not key: note("file of the writes, MB", "sqlite", os.path.getsize(os.path.join(FOLDER, f"w-{batch}-{key}-0.sqlite")) / 1e6)

print(f"\n{'':56}{'4 KB':>9}{'8 KB':>9}{'16 KB':>9}{'SQLite':>9}")
for line, v in table.items(): print(f"{line:56}" + "".join(f"{v[c]:9.1f}" for c in [*SIZES, "sqlite"]))
