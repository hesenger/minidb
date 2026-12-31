# minidb

A small SQL database written in [Blood](https://github.com/anomalyco/blood), to learn how databases work inside: pages, a redo log, joins, sorting on disk and the Postgres protocol. It is an experiment. Do not keep data in it that you cannot lose.

## Try it

Needs Blood 0.0.28.

```sh
blood build -o minidb

# One file, from the command line. A terminal only shows errors, so send the answer to a file or program.
./minidb shop.db "CREATE TABLE city (id INT PRIMARY KEY, name TEXT)"
./minidb shop.db "INSERT INTO city VALUES (1, 'Lisbon'), (2, 'Recife')"
./minidb shop.db "SELECT * FROM city WHERE id > ?" 1 | cat

# A server for a folder of databases, on port 5433 of this machine.
./minidb data serve
psql "host=127.0.0.1 port=5433 dbname=main"
```

There is no password and no encryption: any program on the same machine can connect. The server only listens on `127.0.0.1`.

## Databases

`main` always exists, and its table `sys_databases` lists the others. The connection chooses the database by name.

```sql
CREATE DATABASE shop;                   -- while connected to main
CREATE DATABASE copy FROM '/path/a.db'; -- a copy of a file no one has open
DROP DATABASE copy;                     -- for good, when no client is connected to it
```

Each database has a data file and a log in the folder, and its own queue of writes. All of them share 60 clients and 64 MB of page cache.

## SQL

- `CREATE TABLE`, `INSERT`, `UPDATE`, `DELETE`, one statement per transaction
- `SELECT` with `JOIN`, `LEFT JOIN`, `WHERE`, `GROUP BY`, `COUNT`, `SUM`, `MIN`, `MAX`, `ORDER BY`, `LIMIT`
- Types `INT`, `DECIMAL(p,s)` (exact, up to 18 digits), `DATE`, `TEXT`, and `PRIMARY KEY` on one column
- Parameters `?` and `$1`

Not there yet: transactions of several statements, indexes, `ALTER TABLE`, users.

## How it works

- `page.blood`, `row.blood`: 4 KB pages with a checksum, and how a row is laid out in them
- `store.blood`: the data file and the log. A commit is durable once its pages are in the log; only then is the data file changed, so a crash leaves each transaction whole or absent
- `cells.blood`, `table.blood`: scans that read only the columns in use, straight from the page, and hash joins
- `sort.blood`: `ORDER BY` in 4 MB, going to a temporary file when the rows do not fit
- `keys.blood`: a cuckoo filter that tells most new primary keys without reading the table
- `databases.blood`, `server.blood`, `wire.blood`, `cache.blood`: the server
- `sql.blood`, `filter.blood`, `report.blood`: the parser, `WHERE` and totals

Joined tables, except the first, and groups are held in memory without a limit.

## Tests

```sh
blood test                                   # includes a crash at every disk operation
python3 compare_sqlite.py                    # random queries, compared with SQLite
cd server_test && go test -race -count=1 ./...  # the server through pgx, including kill -9
python3 examples/shop.py /tmp/shop.db        # a small shop with made-up data
python3 compare_pages.py /tmp/pages          # speed, next to SQLite
```

All data in the tests is made up when they run.

## License

[MIT](LICENSE)
