# Firecrest

A small SQL database written in [Blood](https://github.com/anomalyco/blood), to learn how databases work inside: pages, a redo log, joins, sorting on disk and the Postgres protocol. It is an experiment. Do not keep data in it that you cannot lose.

- One program and a folder: several databases, any Postgres client, and the drivers of SQL Server
- Transactions with locks on rows, and reads that wait for no one
- B+ tree indexes, and a planner that chooses between them and the scan
- Two nodes with the same data, where one takes over when the other fails
- A [lab](#lab) to watch the nodes, and to kill them while clients move money

![The lab: two nodes, the arbiter, the load and what happened when the leader was killed](lab/lab.png)

## Try it

Needs Blood 0.0.30 and a C compiler.

```sh
blood build -o firecrest

# Serves the databases of the folder `data`, on port 5433 of this machine.
./firecrest data

# From another terminal, with any Postgres client.
psql "host=127.0.0.1 port=5433 dbname=main"
```

There are no users and no passwords: any program on the same machine can connect. The clients of SQL Server can come [inside TLS](#encryption). The server only listens on `127.0.0.1`.

To stop it, `kill PID`, which sends SIGTERM. It ends at once, and starts again with all that it confirmed. Ctrl-C also works in a terminal, but a script that starts it with `&` makes it ignore SIGINT, as the shell does with any program.

## Where it differs from SQL Server

**Read this before moving a program here.** Firecrest speaks the protocol and the SQL of SQL Server, but it is not SQL Server.

### Without an error

Nothing warns about these: the same statement gives another answer.

| | SQL Server | Firecrest | What to do |
| --- | --- | --- | --- |
| **Who can connect** | users, passwords and permissions | **any name and password is accepted, and can do everything** | let only programs that you trust reach the port |
| **`COLLATE`** | chooses how texts compare | is accepted everywhere, with any name, and **changes nothing** | do not count on it: the next rows say how texts compare |
| **`=`, `<>`, `IN`, `JOIN`, `GROUP BY`, `DISTINCT`, unique keys** | by the collation, and with the usual one `'sao' = 'SAO'` | **exact**: `'sao'`, `'SAO'` and `'São'` are three texts, and three rows of a unique index | keep the texts written in one way, or look for them with `LIKE 'sao'` |
| `NULLIF`, `CASE a WHEN b`, `CHARINDEX`, `REPLACE`, `STRING_SPLIT` | by the collation | exact: `CHARINDEX('A', 'cat')` is 0 | `PATINDEX('%A%', 'cat')` is 2, or `UPPER` on both |
| Spaces at the end of a text | do not count in `=`, and count in the text of `LIKE` | do not count in either: `'a ' = 'a'` and `'a ' LIKE 'a'`. Spaces at the end of a pattern do | |
| **`LIKE` and `PATINDEX`** | by the collation | **ignore capitals and accents, always**: `'São' LIKE '%SAO%'` | for an exact one, `CHARINDEX('SAO', name) > 0` |
| `ORDER BY`, `<`, `>`, `BETWEEN`, `MIN`, `MAX` of texts | by the collation | by the letters without accents and capitals, in the order of Unicode, and then by the exact text: `1`, `_x`, `Ação`, `co-op`, `coop`, `Zebra`. A hyphen counts as any other character | |
| A moment: `DATETIME`, `DATETIME2` | has parts of a second | has **whole seconds**, and what comes with more is cut. `GETDATE()` too, and `fff` in `FORMAT` is `000` | order by an `IDENTITY` what can happen in the same second |
| `GETDATE()`, `SYSDATETIME()` | the time of the machine | is always in **UTC**, as `GETUTCDATE()` | `GETDATE() AT TIME ZONE 'UTC' AT TIME ZONE 'America/Sao_Paulo'` |
| A moment that becomes a text without a style | `Jan  5 2026 10:20AM` | `2026-01-05 10:20:30` | give the style: `CONVERT(VARCHAR(19), made, 120)` |
| `SET DATEFIRST`, `SET DATEFORMAT`, `SET LANGUAGE` | change the days, the dates and the names | are accepted and change nothing: a week begins on Sunday, `'05/01/2026'` is the 1st of May, and the names are in English | write dates as `'20260105'`, and read others with `CONVERT(DATE, '05/01/2026', 103)` |
| `/` with decimals | up to 38 digits: `DECIMAL(18,2)` by an `INT` has 13 after the point | fewer, and 6 in most: `2.00 / 3` is `0.666666` | multiply before dividing |
| A row that another transaction is changing | who reads waits for it, unless the database has `READ_COMMITTED_SNAPSHOT` | who reads **never waits**, and sees the row as it was before | `WITH (UPDLOCK)` in a transaction, to read and then write |
| `NOLOCK` and `READ UNCOMMITTED` | read what is not committed | are accepted, and read only what is committed | |
| `CREATE SEQUENCE` and `ROLLBACK` | the sequence goes away | it stays, with the numbers it gave | |
| `CHECKSUM`, `BINARY_CHECKSUM` | | other numbers, and capitals change them | calculate again the ones that were stored |
| `HASHBYTES` of a `VARCHAR` with accents | the bytes of the code page | the bytes of UTF-8. Of an `NVARCHAR` it is the same as there | calculate again the ones that were stored |
| `UNIQUEIDENTIFIER` | as a text it has capitals, and sorts by its last bytes | as a text it has small letters, and sorts as that text | |
| `VARBINARY` | `0x01 = 0x0100` is true | is false | |
| `ISNUMERIC` | 1 also for `'-'`, `'$1'` and `'1e5'` | 1 only when the text can become a `DECIMAL` | |
| `TIMESTAMP` as a type | is `ROWVERSION` | is a date with time | use `DATETIME2`, and for versions of rows a number of your own |
| `CLUSTERED`, `INCLUDE`, `FILLFACTOR`, `INDEX(..)`, `MAXDOP` and other ways to go faster | change the speed | are accepted and change nothing | `EXPLAIN SELECT ..` says which index is used |

### An error ends more

- **An error ends the batch.** SQL Server goes on with the next statement after many of them, such as a repeated key or a division by zero. Here `INSERT ..; INSERT ..` stops at the first one that fails. In a transaction only that statement is undone and the transaction stays open, so a `COMMIT` or `ROLLBACK` later in the same batch does not run: use `SET XACT_ABORT ON`, which undoes all of it, or `TRY` and `CATCH`
- All of a batch is read before any of it runs, so a mistake in its last statement runs none of it. A table that does not exist is only an error when its statement runs, as in SQL Server
- A view cannot be created in a batch with other statements, as in SQL Server

### With an error

These are refused, and the message says why. Nothing was done.

| | What to do |
| --- | --- |
| **`Encrypt=True`** and `Mandatory`, which SqlClient uses **when the connection says nothing** | `Encrypt=Strict`, the only encryption there is, with the server started with `--tls-cert` and `--tls-key`, and `--tls-only` to refuse the others. Without encryption, `Encrypt=false`. See [Encryption](#encryption) |
| `FLOAT` and `REAL`, `1e3`, and `SQRT`, `EXP`, `LOG` and `RAND` | use `DECIMAL(p,s)`. A parameter that a driver sends as `FLOAT` becomes a decimal, and is refused if it needs more than 18 digits |
| A number with more than 18 digits, also as a result. `DECIMAL(38,0)` can be declared | `CAST` to fewer decimals before multiplying |
| `TIME`, `DATETIMEOFFSET`, `ROWVERSION`, `SQL_VARIANT`, `IMAGE`, and columns of `XML` | a time as a text or as seconds, a moment in UTC, `VARBINARY(MAX)`, and a text |
| `SERIALIZABLE`, `REPEATABLE READ` and `SNAPSHOT` | there is only `READ COMMITTED`. `WITH (UPDLOCK, HOLDLOCK)` keeps one key, and `sp_getapplock` anything |
| The hints `TABLOCK`, `TABLOCKX`, `READPAST` and `SERIALIZABLE` | the same |
| `CREATE`, `ALTER` and `DROP` of a table, an index, a view or a procedure inside a transaction, and `SELECT .. INTO` | do it outside. Temporary tables can be created in one, and so can a sequence, and `TRUNCATE TABLE` and `ALTER TABLE .. SWITCH` also work there |
| Triggers | `CHECK`, `ON DELETE CASCADE`, or a procedure that does both things |
| Functions that fill a table, and tables `##a` | `RETURNS TABLE AS RETURN (SELECT ..)`, and a table |
| `USE` and names of another database, such as `other.dbo.item` | one connection for each database |
| `CREATE LOGIN`, `CREATE USER`, `GRANT` | there are no users |
| `SELECT @a = @a + name` over several rows | `STRING_AGG(name, '') WITHIN GROUP (ORDER BY ..)` |
| `CUBE`, `GROUPING SETS`, `PIVOT`, `NTILE`, `PERCENT_RANK`, windows such as `1 PRECEDING`, `TOP .. PERCENT` and `WITH TIES` | `ROLLUP`, `SUM(CASE ..)`, `ROW_NUMBER`, `RANK` |
| `SET ROWCOUNT 10`, `SET ANSI_NULLS OFF`, `SET IMPLICIT_TRANSACTIONS ON`, `SET FMTONLY ON` | `TOP`, `IS NULL`, `BEGIN TRANSACTION` |
| A `CONVERT` with a style that is not in [the list](#sql), and a `FORMAT` with other patterns or cultures | |
| Cursors that are `DYNAMIC` or `KEYSET`, and `WHERE CURRENT OF` | a `STATIC` one, and a condition on the key |
| `BULK INSERT`, bulk load, `BACKUP`, `DBCC`, `KILL`, synonyms, partitions, full text, linked servers, distributed transactions, and `sp_help`, `sp_who` and the like | [backups](#backups) are of the whole server |
| MARS and Windows authentication | see [the drivers](#clients-of-sql-server) |

## Databases

`main` always exists, and its table `sys_databases` lists the others. The connection chooses the database by name.

```sql
CREATE DATABASE shop;                   -- while connected to main
CREATE DATABASE copy FROM '/path/a.db'; -- a copy of a file no one has open
DROP DATABASE copy;                     -- for good, when no client is connected to it
```

### Types

Inside there are six, and the other names are one of them with a limit. The name stays with the column, and each protocol tells the client what was declared: a column `INT` is read with `GetInt32`, and one `BIGINT` with `GetInt64`.

| Inside | Names |
| --- | --- |
| an integer of 64 bits | `BIGINT`, `INT` or `INTEGER`, `SMALLINT`, `TINYINT` (0 to 255), `BIT` or `BOOLEAN` |
| a decimal, exact, up to 18 digits | `DECIMAL(p,s)` or `NUMERIC(p,s)`, and `MONEY`, with 4 digits after the point. `p` can be up to 38, and a value that needs more than 18 is an error when it comes |
| a text | `TEXT`, `VARCHAR(n)`, `NVARCHAR(n)`, `CHAR(n)`, `NCHAR(n)`, and `UNIQUEIDENTIFIER` or `UUID` |
| a date with time | `DATETIME`, `DATETIME2`, `TIMESTAMP`, and `SMALLDATETIME`, to the nearest minute |
| a date | `DATE`, which leaves out the time of what it is given |
| bytes | `VARBINARY(n)`, `BINARY(n)` and `BYTEA` |

- **The limits hold when a row is written**: an `INT` refuses what needs more than 32 bits, and a `VARCHAR(50)` a text with 51 characters, also when the last ones are spaces. Nothing is cut. `CAST` to a shorter text cuts it, as in SQL Server
- A text counts as in UTF-16, so that what fits here fits there: an emoji is two. `VARCHAR` holds any character. Without a size it is an error in a column and 30 in `CAST`. `CHAR(n)` is filled with spaces
- A `UNIQUEIDENTIFIER` is kept in small letters with dashes, however it was written. It sorts as a text, which is not the order of SQL Server
- A `BIT` is 0 or 1, and also takes the texts `'true'` and `'false'`. Another number is an error, except in `CAST`, where it is 1
- `TIMESTAMP` is a date with time, as in Postgres. In SQL Server it is the version of a row, and here `ROWVERSION` is an error
- `FLOAT`, `REAL`, and the types with a time zone are refused, because they lose something without a word
- **Bytes** are written `0x0102`, or `'\x0102'` as in Postgres, and come back as bytes by both protocols. They compare byte by byte, so `0x01` is not `0x0100`, which in SQL Server it is. Nothing becomes bytes by itself: `CAST('abc' AS VARBINARY(10))` gives the ones of the text in UTF-8, `CAST(hash AS VARCHAR(10))` the text, and `CONVERT` with the style 1 or 2 the hexadecimal digits, with and without `0x`, both ways
- **`HASHBYTES`** has `MD5`, `SHA1`, `SHA2_256` and `SHA2_512`. What is declared `NVARCHAR` or `NCHAR`, or written `N'..'` in a batch, is hashed as UTF-16, as in SQL Server, and any other text as UTF-8
- **Long values**: a text or a binary can have up to 64 MB. One of more than 1,000 bytes is not with its row but in pages of its own, which are only read when it is asked for, and not written again when other columns change. A row takes at most 4,076 bytes without them: if it would be longer, its largest values go apart too. `VARCHAR(n)` and `VARCHAR(MAX)` are kept in the same way
- **`NEWID()`** and `gen_random_uuid()` give a new identifier for each row
- An `INT` of a table from before the names keeps its 64 bits and is told to clients as a `BIGINT`. In `sys_tables` that one is `INT`, and one of now is `INTEGER`

**What an expression is**: a column, a `CAST`, and the `MIN`, `MAX` or subquery of one have its type. An integer worked out from others, with `+`, `SUM` or `ABS`, is an `INT`, or a `BIGINT` when one of them is; `COUNT`, `LEN`, `YEAR` and the like are an `INT`, and so is a number in the text that fits. A parameter is what the client declares, and a `BIGINT` when it does not, as in Postgres. In `CASE`, `COALESCE` and `UNION`, equal types stay, and different integers follow the same rule. Any other text is `NVARCHAR(MAX)`, any other decimal `DECIMAL(p,s)`, and any other date with time `DATETIME`. An `INT` that comes out with more than 32 bits is an error: `SUM(CAST(n AS BIGINT))`.

### What a table asks of its rows

```sql
CREATE TABLE sale (
    id    BIGINT IDENTITY(1,1) PRIMARY KEY,           -- or BIGSERIAL, or GENERATED ALWAYS AS IDENTITY
    item  VARCHAR(50) NOT NULL,
    qty   INT NOT NULL DEFAULT 1,
    price DECIMAL(9,2),
    made  DATETIME2 CONSTRAINT df_made DEFAULT SYSUTCDATETIME(),
    total AS (qty * price),                           -- or GENERATED ALWAYS AS (..) STORED
    CONSTRAINT ck_qty CHECK (qty > 0),
    CONSTRAINT one_a_day UNIQUE (item, made)
);
INSERT INTO sale (item, price) VALUES ('pen', 1.5);
SELECT SCOPE_IDENTITY();                              -- 1
```

- **`DEFAULT`** is for a column that the `INSERT` does not name. A `NULL` that it gives stays. It can have functions, such as `NEWID()`
- **`IDENTITY`** gives each number once, also when the transaction that took it is undone, so there can be gaps. `SCOPE_IDENTITY()` and `@@IDENTITY` have the last one that this connection got. To give a number oneself, `SET IDENTITY_INSERT sale ON` or `GENERATED BY DEFAULT`; the next ones go after the highest. After a crash the numbers go on from the last commit
- **A column worked out from others** is always kept in the row, so it can have an index, and cannot come from what changes by itself, such as the time
- **`CHECK`** refuses a row when its condition is false, and not when it is unknown because of a `NULL`
- A constraint without a name gets one, such as `ck_sale` or `uq_sale_item`. The errors have the numbers of SQL Server: 515 for a `NULL`, 547 for a `CHECK`, 2601 and 2627 for a repeated key, 544 for the number of an `IDENTITY` and 8115 for a number that does not fit
- **`FOREIGN KEY (a) REFERENCES b (c)`** needs a primary key or a unique index of exactly these columns in the other table, and the same types. Removing a row that others refer to is the error 547, and looks for them by an index of those columns; without one it reads all of their table, once for each statement
- **`ON DELETE` and `ON UPDATE`** have `NO ACTION`, `CASCADE` and `SET NULL`. What follows is one statement with what began it, over as many tables as there are: it is undone with it, `@@ROWCOUNT` does not count it, and it obeys the other rules of each table. When a change could come to a table by two ways, or in a cycle, the foreign key is refused with the error 1785. There is no `SET DEFAULT`

A table that is there gets more columns and constraints with `ALTER TABLE`:

```sql
ALTER TABLE sale ADD note NVARCHAR(200) NULL, paid BIT NOT NULL DEFAULT 0;
ALTER TABLE sale ADD CONSTRAINT fk_sale_shop FOREIGN KEY (shop_id) REFERENCES shop (id);
ALTER TABLE sale ADD CONSTRAINT df_price DEFAULT 0 FOR price;
ALTER TABLE sale ALTER COLUMN note NVARCHAR(400) NULL;
ALTER TABLE sale DROP CONSTRAINT ck_qty, COLUMN note;
```

- A new column that can be `NULL` changes no row, however many there are: the old ones have `NULL`, also when it has a default, unless it says `WITH VALUES`. One that is `NOT NULL` with a default, an `IDENTITY` or worked out from others writes all the rows, in one transaction; `NOT NULL` without any of these is an error when there are rows
- The rows that are there have to pass the new constraints, or nothing changes. `WITH NOCHECK ADD` does not look at them
- `ALTER TABLE sale NOCHECK CONSTRAINT fk_sale_shop`, or `ALL`, turns a `CHECK` or a foreign key off, and then it refuses nothing and nothing follows it. `CHECK CONSTRAINT` turns it on for what is written from then on, and `WITH CHECK CHECK CONSTRAINT` only if every row passes it. Until that one it is not trusted, as `is_disabled` and `is_not_trusted` of `sys.foreign_keys` and `sys.check_constraints` say. No query takes a constraint as true of the rows, so none answers differently
- `DROP COLUMN` also changes only the definition, and the room of the old values comes back when their rows change. What uses the column has to go first, also its default: the error 5074 says its name
- `ALTER COLUMN` writes only the rows whose value changes, and none to give a text more room. A value that the new type cannot have whole is an error, and nothing changes. A column in an index keeps its type, but can get a larger size
- `EXEC sp_rename 'sale', 'sold'`, `'sale.qty', 'units', 'COLUMN'` and `'sale.by_day', 'by_date', 'INDEX'`. The foreign keys of other tables follow the new name. A view or a procedure does not, and a column that a `CHECK`, another column or the condition of an index uses keeps its name
- `ALTER TABLE sale_new SWITCH TO sale` gives all the rows of one table to another that has none, however many they are: the two change pages, and no row moves. Each keeps its own constraints, defaults and names of indexes, so the columns, the primary key and the indexes have to be the same, and the rows must have passed the same constraints. An `IDENTITY` goes on after the numbers of both. No other table can refer to them, and there are no partitions. It is the one change of a table that can go inside a transaction, also after `TRUNCATE` and `INSERT` in the same tables, and then it can be undone as the rest, also as far as a savepoint. Who reads has all the rows of before until the `COMMIT` and then all the new ones, and does not wait; who writes in one of the two waits. `OBJECT_ID` goes with the rows
- `DROP TABLE [IF EXISTS] sale` gives its pages back for other tables. One that a foreign key of another table refers to is the error 3726
- All of these wait for the transactions that wrote in the table, and the ones that want to write wait for it. Who reads goes on
- A batch that creates or changes many tables through the protocol of SQL Server waits for the disk once, before it answers, and not at each statement. No client gets an answer that a crash could undo; a batch cut by a crash leaves its first statements done and the others not

### What is as in SQL Server

Where databases differ from each other, these follow SQL Server:

- A `NULL` is the least in `ORDER BY`: first, and last with `DESC`. A unique index takes one row with `NULL`
- `7 / 2` is 3. `+` between texts with a `NULL` gives `NULL`. A text with a number or a date becomes one when it is compared with one, or is an error
- A `DECIMAL` with more digits after the point than the column is rounded, halves away from zero

Each database has a data file in the folder and its own locks. They share one log, in `log/`. All of them share 60 clients and the memory.

## Memory

`--memory MEGABYTES` is the limit for the whole server: 1024 unless it says otherwise, and at least 64. What can grow is counted before it does, because a process without memory ends every client at once. It is divided in four:

| | With 1024 | |
|---|---|---|
| The program itself | 32 | Threads, connections, and what the allocator keeps |
| Requests | 256 | 16 places of 16 MB: `--requests N` times `--request-memory MEGABYTES` |
| What stays after a request | 256 | What open transactions changed, temporary tables, cursors, prepared statements. One connection may have 192 |
| Pages of the databases | 480 | The rest |

**Without options** a request may have 16 MB, and there are as many places as fit in a fourth of `--memory`, up to 16. With less than 256 there are 4 places, which share an eighth of it: with 64 they have 2 MB each. With only one of the two options the other follows from the same part of the memory.

The server does not start when that does not fit, and says the numbers. When it starts it writes the ones in use, and `sys_memory` has them too.

A request is what a client sends at once, with everything it runs: a batch, or a call with the procedures inside it.

- It begins at once, with up to 256 KB. Most never need more, so a search by a key never waits for the reports of others. **So `--requests` limits the requests that use much memory, and not all the ones that run.** What the small ones take is counted too and leaves that much less for the pages. When together they have half of that part, the next ones also wait for a place
- One that needs more asks for one of the `--requests` places, and waits in order of arrival while all are taken. From then on it has its `--request-memory`, for all that it runs together, and what does not fit goes to temporary files. What cannot go to a file, like a document of some megabytes, may take more, up to 3/16 of `--memory`, which leaves less for the pages. The place is free again when the request ends, not when the connection or its transaction does
- **One that has locks does not wait for a place**, because who has one may be waiting for it. It goes on with memory of the pages, at most half of them. One that waits for a lock gives its place to others
- **It may take 300 seconds**, also counting what it waited: `--request-seconds SECONDS`, or 0 for no limit. Then it ends with error 8649, or 8645 if it was still waiting for a place, and its transaction is undone. A `CATCH` does not catch it. `SET QUERY_GOVERNOR_COST_LIMIT SECONDS` changes it for one connection, from the start of the request that runs, and 0 takes it away, as for long work at night. In SQL Server that is an estimate made before the query begins; **here it is the time that passes**
- A cancel, or a client that leaves, ends a request at once, also while it waits
- `SELECT * FROM sys_requests` has the ones that run now: the client, whether it is `running` or `waiting`, and for `memory` or a `lock`, its time in milliseconds, its memory, and its temporary files in bytes

**When a request uses the disk because its memory was not enough, the server says so when it ends**, in its error output and in `sys_events`, as `memory was not enough`. The client gets nothing. The line has how much was written and for what (`JOIN`, `GROUP BY`, `DISTINCT`, `ORDER BY`, `OVER`, `#temp`, ..), the memory it had, its time and how long it was in line, the database, the client, the procedure, and the statement that wrote the most, **with a `?` in the place of each value**. The same statement many times in a minute is one line, with how many times and the largest of each. So it is written a minute after the first one, and `sys_events` shows it at once. What to do depends on what the line says:

- *Its own budget was not enough*: give more with `--request-memory`, or make the query need less, with an index or a `WHERE` that leaves fewer rows before the sort or the join. When it is rare and its time is fine, nothing is wrong: the disk is there for that
- *The whole server was short*: requests with locks had already taken what there is for them, or all the transactions together what there is for those. Give more with `--memory`, or make the transactions shorter
- Much time in line, and not much written: more `--requests`

`spilled_requests` and `spilled_bytes` of `sys_memory` count them since the server started. What always goes to a file is not in any of this: the rows of a cursor and of an `OUTPUT`, after the first 256 KB.

What goes to temporary files, and what has to fit:

- Sorting goes to temporary files when it needs more, and so do the rows that `INSERT .. SELECT`, `UPDATE`, `DELETE`, `SELECT .. INTO`, cursors and subqueries in `FROM` have to hold
- Joins keep all tables but the first in memory. One that does not fit goes to temporary files with what was joined before it, both in parts by the values that have to be equal, and one part at a time is joined. `EXPLAIN` says `in parts`. A value that repeats too much, or an `ON` without `=`, takes longer and still works
- Groups, the different rows of `DISTINCT` and `COUNT(DISTINCT ..)`, and the rows of a part of `OVER` go to temporary files too, and so does what is remembered of a subquery. `INTERSECT` and `EXCEPT` read the first rows again for each lot of the second ones. The text that `STRING_AGG` gives for one group has to fit
- Temporary tables and variables that are tables go to a file when they take more than three fourths of `--request-memory`, with where their unique keys are, and so does how to undo what the transaction did. Some 64 bytes stay in memory for each 16 KB of them. `TRUNCATE TABLE` and `DROP TABLE` give the memory and the file back at once, also in a transaction, unless going back to its start or to a savepoint needs the rows. As a measure: 1.5 million keys through five such tables, joined with each other and with a table of the database in one transaction, take 9 seconds, less than 100 MB of memory and 344 MB in files
- What a transaction adds or changes in tables that stay is all in memory until it ends. A short row that it adds takes some 110 bytes, and 200 with a primary key, and the commit takes twice what the rows do for a moment, which is counted before it writes anything. So with `--memory 1024` a transaction can add some 800,000 rows without a key, or 600,000 with one: change more than that in parts. A transaction that fills a table and gives it to another with `SWITCH` needs it too: the `SWITCH` moves nothing, but the rows before it are of the transaction
- These also have to fit, in the same 96 MB: the rows that `UPDATE`, `DELETE` and `MERGE` found and remember to change once, the keys that a foreign key or a cascade looks for, where the rows of a cursor are, the rows of `INSERT .. EXEC`, the text of a statement, the values of its parameters and variables, and prepared statements
- And these in the memory of the request: the different rows of a recursive `WITH` that uses `UNION`, and the text of one group of `STRING_AGG`
- What does not fit ends with error 701, or `53200` in Postgres. The transaction that needed it is undone, and the others go on
- The temporary files may have 16 times the memory. Past that, or without room in the disk, the statement ends with error 1105. They have no names, so nothing of them stays, whatever ends the process
- The pages in memory are for all databases together. Pages that were read only once use at most a tenth of them, so one scan of a large table does not put out the ones that everyone uses. A table that fits is all there after it was read three or four times
- `SELECT * FROM sys_memory` has the bytes in use, the most there were, the limits, and how many requests were refused

## Clients of SQL Server

With `--tds PORT` the server also speaks TDS, the protocol of SQL Server, on a second port. A program written for SQL Server connects with its own driver, and only its connection string changes.

```sh
./firecrest data --tds 1433
```

| Driver | Connection string |
| --- | --- |
| Microsoft.Data.SqlClient, also under NHibernate | `Server=127.0.0.1,1433;Database=shop;User Id=any;Password=any;Encrypt=false` |
| go-mssqldb | `sqlserver://any:any@127.0.0.1:1433?database=shop&encrypt=disable` |

Without a certificate there is no encryption, and the driver has to say so: `Encrypt=false` or `Encrypt=Optional` in SqlClient, which asks for encryption when nothing is said, and `encrypt=disable`, `encrypt=false` or nothing in go-mssqldb. **There are no users yet**: any name and password are accepted, and they are neither looked at nor written anywhere. Windows authentication is refused. Without `Database` it is `main`.

These have 100 clients of their own, as many as a pool of SqlClient, apart from the 60 of Postgres. A node that follows passes them to the one that leads, which also needs `--tds`, and takes 64 of them that way.

### Encryption

With a certificate the same port also takes clients inside TLS, with `Encrypt=Strict`: version 8.0 of TDS, where TLS 1.3 begins with the first byte and nothing goes in clear.

```sh
# A certificate for a test on this machine. The key stays readable only by you.
openssl req -x509 -newkey rsa:2048 -nodes -days 30 -keyout test.key -out test.pem \
  -subj "/CN=localhost" -addext "subjectAltName=DNS:localhost,IP:127.0.0.1" -addext "basicConstraints=critical,CA:FALSE"
chmod 600 test.key

./firecrest data --tds 1433 --tls-cert test.pem --tls-key test.key --tls-only
```

| Driver | Connection string |
| --- | --- |
| Microsoft.Data.SqlClient, also under NHibernate | `Server=localhost,1433;Database=shop;User Id=any;Password=any;Encrypt=Strict;ServerCertificate=/path/test.pem` |
| go-mssqldb | `sqlserver://any:any@localhost:1433?database=shop&encrypt=strict&certificate=/path/test.pem` |

**TLS does not say who the client is.** It keeps others from reading or changing what goes by, and lets the client know the server. Who reaches the port can still do everything, with any password, so the server only listens on `127.0.0.1` also with TLS.

- `--tls-cert` has the certificate, and after it the ones that signed it, if any. `--tls-key` has its key, RSA or EC with P-256 or P-384, without a password. Both are PEM files. The server does not start when one is missing, when they do not go together, or when others can read the key. The first certificate has to be one of a server, and not one that signs others (`CA:TRUE`), which `openssl req -x509` makes when nothing is said
- `--tls-only` refuses who comes in clear, before the client sends its login. Without it both can come
- A certificate that is renewed is read again within a second, without starting again. The connections that are open go on. When the new files do not serve, the one of before stays, and `sys_events` says why
- A node that follows passes the bytes on as they come, so the client sees the certificate of the node that **leads**, and that node says whether TLS is needed. Give both nodes a certificate, with the names that the clients use for either
- A client has 10 seconds until the end of its login. A handshake that fails is in `sys_events` with the reason, and the same reason only once a minute
- `ServerCertificate` in SqlClient, and `serverCertificate` in go-mssqldb, compare the certificate with the file, and then **do not look at its name or whether it expired**. `certificate` in go-mssqldb checks the name, the dates and who signed it
- **.NET on macOS** only has TLS 1.3 with `DOTNET_SYSTEM_NET_SECURITY_USENETWORKFRAMEWORK=1` in its environment. That part of .NET has no time limit in calls that are not async: `CommandTimeout` only works in `ExecuteReaderAsync` and the others like it. Many connections opened at once from calls that are not async also need `ThreadPool.SetMinThreads`
- With `encrypt=strict` go-mssqldb takes the server for an old one, and sends a `time.Time` as a `DATETIME`, **without its zone**. Give it in UTC, or as `mssql.DateTimeOffset`

- As a measure, in clear and then inside TLS: to connect takes 0.6 ms and 1.1 ms, or 1.6 ms with an RSA key; a small query 71 and 76 microseconds; and an answer of 490 MB comes at 770 and 570 MB per second

**Not supported**: `Encrypt=True` and `Mandatory`, where the TLS goes inside of TDS, and which fail with a message, also with `TrustServerCertificate=true`; TLS 1.2; and certificates of clients.

### What a program can use

**What works**: batches with several statements, parameters with names and declared types, prepared statements, cancel and `CommandTimeout`, transactions from the driver or in the text, `@@TRANCOUNT`, `@@ROWCOUNT`, `@@SPID` and a few more, the reset of the connections of a pool, and what programs ask when they start: `SERVERPROPERTY`, `sys.types` and `sys.assemblies`. Each column arrives as it was declared, except that `VARCHAR` arrives as `nvarchar` and `CHAR` as `nchar`, which have room for every character, `TEXT` as `nvarchar(max)`, and `TIMESTAMP` as `datetime2`.

What is different is in [a part of its own](#where-it-differs-from-sql-server). `LOCK_TIMEOUT` is -1 until it is set: who waits for a lock waits until the command times out. `DATETIME` begins in 1753, and a moment before is error 242, as there. `SMALLDATETIME` goes from 1900 to June of 2079, and `DATE` and `DATETIME2` from the year 1 to 9999.

**Batches** have `DECLARE`, `SET @a = ..` and `+=`, `SELECT @a = ..`, `IF` and `ELSE`, `BEGIN` and `END`, `WHILE` with `BREAK` and `CONTINUE`, `GOTO`, `RETURN`, `PRINT`, `EXEC ('text')`, `sp_executesql` with `OUTPUT`, `@@ROWCOUNT`, `@@ERROR`, `TRY` and `CATCH` with `ERROR_NUMBER()` and the others, `THROW`, `RAISERROR`, `XACT_STATE()`, `SAVE TRAN` and `ROLLBACK TRAN name`, and the locks with a name, `sp_getapplock` and `sp_releaseapplock`, only in the mode `Exclusive`. `INSERT .. EXEC` puts in a table the rows that a procedure or a text answers, and `WAITFOR DELAY` waits.

- A variable exists from its `DECLARE` on, also when a `WHILE` passes there again, and then keeps its value unless the `DECLARE` gives one
- `SELECT @a = ..` leaves the value of the last row, and changes nothing when there are no rows. One that builds on itself, as in `@a = @a + name`, is an error when there is more than one row: `STRING_AGG` and `SUM` say that with an order
- With `XACT_ABORT ON`, or after a deadlock, an error inside a `TRY` leaves a transaction that can only read and end with `ROLLBACK`, and one that is still open at the end of the batch is undone, with error 3998
- `SELECT .. INTO a` makes a table with the columns of the answer, outside a transaction, and then fills it: if that fails, the table is there and empty. No key, rule or `IDENTITY` is copied
- `CREATE TABLE #a (..)`, `SELECT .. INTO #a`, and `DECLARE @a TABLE (..)`. Their rows count as [memory](#memory) of the connection, and are read whole: an index of one only keeps its keys from being repeated. `ROLLBACK` undoes what a transaction did to `#a`, and also its `CREATE` and `DROP`, and nothing in `@a`. One made in a batch stays until the connection closes or goes back to its pool, and one made in a command with parameters, or in `EXEC ('text')`, goes at the end of that
- After `RAISERROR` outside a `TRY` the batch goes on, as in SQL Server

**Procedures**: `CREATE PROCEDURE`, `CREATE OR ALTER`, `ALTER` and `DROP`, with parameters that have values of their own or are `OUTPUT`, and everything that a batch has. `EXEC` can be left out when the call is the first statement of a batch. They call each other, up to 32 deep, and themselves. The text is kept in the database as it came, and each connection reads it once until it changes; `sys.procedures` and `sys.sql_modules` show them. A mistake in the text is an error of `CREATE`, and a table that is not there is one of the call.

- A driver calls them by name, a batch with `EXEC`, and a client of Postgres with `CALL name(1, 'a', NULL)`, which has a value in the place of each `OUTPUT` parameter and answers them as one row. There, a procedure that answers rows is an error, because `CALL` has no place for them, and one that ends the transaction of its client too
- `CREATE TYPE name AS TABLE (..)` gives a name to columns, for `DECLARE @a name` and for a parameter `@a name READONLY`, which a driver or a batch fills. One that is not given is empty
- What a procedure sets with `SET`, and its temporary tables and cursors, go when it ends. One that leaves more or less transactions open than it found is error 266
- Cursors have a copy of their rows from `OPEN` on, and go both ways. They go with the program that declared them, also with `GLOBAL`, and `WHERE CURRENT OF` is refused

**Functions**: `CREATE FUNCTION name(@a INT, @b INT = 0) RETURNS type AS BEGIN .. RETURN value END`, with variables, `IF` and `WHILE`, or `RETURNS TABLE AS RETURN (SELECT ..)` to go in `FROM`, where after `APPLY` it can have columns of the row before it, as `STRING_SPLIT` and `OPENJSON` can. Both protocols can make and use them, with the name of a schema before or without it. The same call twice in a statement is one value, so `SELECT dbo.size_of(name), COUNT(*) FROM item GROUP BY dbo.size_of(name)` works.

- One that gives a value is for a statement as a subquery is: it sees the same rows, and for the same arguments it runs once. It changes nothing, and can call itself up to 32 deep
- One that gives rows goes in the place of its query, as a view, so its conditions use indexes. Its arguments are values and not columns

**`SET`**: `NOCOUNT`, `XACT_ABORT`, `LOCK_TIMEOUT` and `TRANSACTION ISOLATION LEVEL` do what they say, and `QUERY_GOVERNOR_COST_LIMIT` is [how long a request may take](#memory). These are accepted and change nothing: `ARITHABORT`, `ARITHIGNORE`, `QUOTED_IDENTIFIER`, `CURSOR_CLOSE_ON_COMMIT`, `ANSI_NULL_DFLT_ON` and `_OFF`, `FORCEPLAN`, `DATEFIRST`, `DATEFORMAT`, `LANGUAGE` and `DEADLOCK_PRIORITY`. Others are only accepted with the value that is how Firecrest always works, such as `ANSI_NULLS ON`, `IMPLICIT_TRANSACTIONS OFF`, `ROWCOUNT 0` and `TEXTSIZE -1`, and the rest are refused.

**Errors** have the numbers of SQL Server when a program looks for them: 102 for what cannot be read or is not supported, 207, 208 and 2760 for a column, a table and a schema that do not exist, 515 for a `NULL` in a key, 8134 for a division by zero, 1205 for a deadlock, 2714 and 1913 for a table and an index that already exist, 1222 for a lock that took too long, 2627 and 2601 for a repeated key, 2812 for a procedure, 137 for a variable that was not declared, 3902, 3903, 3930 and 3998 for transactions, 217 for more than 32 calls one inside another, 4060 for a database, 8178 for a parameter that lacks, 17809 for too many clients and 40613 when no node leads. Any other is 50000.

## What the server says

Every database has two more tables to read:

- `sys_events`: what the server decided or noticed, when, and why. It is the file `events.txt` in the folder
- `sys_requests` and `sys_memory`: what [runs and waits](#memory) now, and the memory in use
- `sys_cache`: for each database, its pages in memory, their bytes, the ones that are not in its file yet, how many times a page was read since it opened, and how many of these came from the disk. When `disk_reads` goes on growing with the usual work, more `--memory` helps
- `sys_alerts`: what is wrong or missing now. The server also writes each alert to its error output, when it begins and when it ends

Without a backup, there is always one alert that says so.

## Backups

```sh
./firecrest data --backup /mnt/disk/firecrest   # also while the server runs; an empty folder in another disk
```

To S3, or to R2 and others that speak like it, with credentials that reach only that bucket:

```sh
export AWS_ACCESS_KEY_ID=... AWS_SECRET_ACCESS_KEY=... AWS_REGION=eu-west-1
export AWS_ENDPOINT_URL=https://ACCOUNT.r2.cloudflarestorage.com    # only when it is not AWS
./firecrest data --backup s3://bucket/firecrest
```

**This was never tried with a real bucket**, only with a small server of the tests. [BACKUP.md](BACKUP.md) says what to try first. Give `--backup` twice, in the same command, for two places.

It shows the key of the backups, once. **Without the key they cannot be restored**, so store it outside this machine, and then end the alert with `./firecrest data --key-stored`. From then on the server sends its log every minute, encrypted, and a full copy of everything each week, by itself. `sys_backups` says until when the backup goes, and `sys_alerts` when it fails or when there is none. In a cluster, give it to the node that leads: the others get the place and the key from there, a node that follows does the work, and another goes on with it when that one cannot.

```sh
export FIRECREST_BACKUP_KEY=...                                    # or --key-file FILE
./firecrest new-data --restore /mnt/disk/firecrest                    # everything there is
./firecrest new-data --restore /mnt/disk/firecrest --until '2027-01-31 14:30:00'   # as it was then, in UTC
./firecrest new-data
```

The new folder has to be empty. If the restore stops, give the same command again and it goes on; no server opens the folder before it ends. When part of a backup is damaged or missing it says so, and until when it can go. What comes back is a server alone, without backups until you turn them on.

**A backup that was never restored is only a hope.** This restores it in an empty folder, compares one full copy with the next one byte by byte, and leaves the folder empty. It ends with an error if anything is wrong, so a scheduler can run it each week, on another machine if possible:

```sh
./firecrest empty-folder --verify /mnt/disk/firecrest
```

What is older than 35 days is removed by the server, and never the last backup that was verified, nor the log after it. So **without `--verify` nothing is ever removed**, and after 35 days an alert says so.

What the files are, the choices made, and how far it is, are in [BACKUP.md](BACKUP.md).

## Two machines

A second server can keep a copy of everything. A commit then answers when it is on both disks.

```sh
./firecrest data --token                    # on the first, also while it runs: shows a token
FIRECREST_JOIN=TOKEN ./firecrest data          # on the second, in an empty folder
```

The token is a secret: it has the key that the nodes use to know each other and to encrypt what they send. From then on `./firecrest data` is enough on both. Clients connect to either, each application to the one on its own machine: the one that does not lead passes them on. When the second fails, the first goes on alone after some seconds and says so, and the second catches up when it is back.

An arbiter, a small service outside both machines, is what lets the second take the place of the first. It is a Cloudflare Worker with a Durable Object that is only written to when something changes, and holds no data of the databases. It is in [arbiter/](arbiter/README.md), and is given to the first: `./firecrest data --arbiter https://ADDRESS#KEY`. With one, the first only goes on alone after the arbiter wrote that down, and when it fails the second takes its place some 4 to 5 seconds later.

`./firecrest data --hand-over` gives the lead to the other node, for an update, and takes a fraction of a second. Without an arbiter, or when it is lost, `./firecrest data2 --promote` makes a node lead; it first says what may be lost.

Before stopping the second on purpose, `./firecrest data --drain 2` on the first makes no commit wait for it; it counts again when it is back. `./firecrest data --remove 2` takes it out for good. A node that joins late, or that was away for longer than the log is kept, gets a copy of everything over the network while the first goes on. If it had commits that the other never had, its old files stay aside in its folder, and an alert says where.

What to expect:

| | |
|---|---|
| The leader dies or freezes | With an arbiter, the other leads after 4 to 5 seconds. The old one follows when it is back |
| The other node dies | The leader goes on alone after some seconds |
| The arbiter is away | Nothing stops, while both nodes work |
| The arbiter is away and a node is dead | The one left answers nothing until one of them is back, not even reads, so that there are never two leaders |
| The lead changes | Clients are cut off and have to connect again |
| A node joins, or was away for too long | It gets a copy of everything, and commits do not wait for it |
| An update | The node that follows goes first, after `--drain`. Then the program of the leader is replaced, and after `--hand-over` it starts again with it. Commits stop for a fraction of a second. The steps are in [CLUSTER.md](CLUSTER.md#updating-without-stopping) |

`sys_nodes` has the nodes as the leader sees them.

This is not finished: two real machines, Linux and an arbiter published at Cloudflare were not tried yet, only processes on a Mac and `wrangler dev`. The plan, and how far it is, are in [CLUSTER.md](CLUSTER.md).

## Versions and updating

Stop the server, put the new program in its place, and start it. **Update one version at a time**: a program is made to open the folders, and to restore the backups, of its own version and of the one right before it.

- **Folders**: when a version changes the files, it changes them in place the first time it opens the folder, and makes no copy. To be able to go back, copy the folder first, with the server stopped. `version.txt` says which version the folder is of, and a program refuses one that a later version used, and does not touch it. The programs of before 0.4.0 do not look at it, so do not open a folder with them after this one used it.
- **Indexes** in a format that is not the one of the program are made again from the data, when the database opens. `sys_events` says so, and how long it took: about 1 second for 1.2 million rows with a primary key and an index on a name, on a Mac. Meanwhile the database does not answer. It can be stopped or lose power at any moment: what was not finished is begun again at the next start, and the data is only read. In a cluster each node makes its own again, and backups have no indexes, so neither depends on their format.
- **Nodes** of a cluster talk with the version before too, so they can be [updated one at a time](CLUSTER.md#updating-without-stopping).
- **Backups**: a restore refuses one of another format before it writes anything, and says which version made it. Restore with that version, and then update one at a time. After an update that changes the format, the server makes a new full backup at once. The older ones still need an older program, so keep it with them.
- **Clusters**: change the nodes one at a time, and create or alter no tables until all of them have the new program. The one before cannot read the names of types that it does not know: it keeps them, and reads them once it is updated.

There are no releases yet, so a version is a commit, and what counts is whether it changed a format.

## SQL

- `CREATE TABLE`, `INSERT`, `UPDATE`, `DELETE`
- `INSERT [INTO] item (..)` with `VALUES`, which can have expressions, or with a query, also of the same table: everything is read before the first row is written
- `UPDATE item SET qty = qty + 1, ..` with expressions and subqueries, which all see the row as it was. `UPDATE i SET .. FROM item i JOIN sale s ON ..`, `UPDATE item SET .. FROM sale s WHERE ..`, `DELETE s FROM sale s JOIN ..` and `DELETE FROM sale USING item WHERE ..`. The table that changes is the one in `FROM` with that name, as in SQL Server, and when it is not there `FROM` joins it, as in Postgres. A row that joins with several changes once. `TOP (n)` changes no more than that, and when someone else took the rows that it chose meanwhile, it chooses again
- `UPDATE q SET qty = 9 FROM (SELECT TOP 1 id, qty FROM sale WHERE .. ORDER BY sold) q`, `WITH q AS (..) UPDATE q SET ..` and the same with `DELETE` change the rows of the table inside, as the next one of a queue, which several sessions can take at once. The query reads one table, without `DISTINCT`, `GROUP BY`, `OVER` or `OFFSET`, and one with `TOP` has all the conditions inside
- `OUTPUT inserted.id, deleted.id` and `RETURNING id`, in the three, answer a row for each one that changed. A statement that waited for a row works with what it finds after the wait, so two clients that count with `UPDATE counter SET n = n + 1 OUTPUT inserted.n` never get the same number. `OUTPUT .. INTO item`, also of a `#table` or a `@table`, puts those rows there instead. In a batch, `UPDATE .. SET @v = n = n + 1` gives the variable what the last row took
- `TRUNCATE TABLE item` is a `DELETE` of every row that also begins the `IDENTITY` again, and `ROLLBACK` undoes both. It is refused when a foreign key of another table refers to it. It has the table alone until its transaction ends, also when the table is empty: who writes in it waits, and who reads does not, and finds the rows of before until the `COMMIT`. So two programs that make the same tables again, each in one transaction that begins with `TRUNCATE`, go one after the other. The transaction takes no lock for each row or key of a table that it has alone, which takes less memory
- **The pages of the rows that leave a table stay in it, empty.** New rows go after them, so a table that is emptied and filled again and again, or that gets and loses rows every day, makes the file grow each time, and who reads the whole table reads the empty pages too. `DROP TABLE` does give the pages back to the file, for other tables
- `MERGE`, with `WHEN MATCHED`, `NOT MATCHED` and `NOT MATCHED BY SOURCE`, conditions in each, and `OUTPUT $action`. All of it is decided over what there was at the beginning. With `HOLDLOCK` two clients that want to add the same key do not fail: the second finds the row of the first. That needs the condition to say a whole unique key
- A decimal that goes to a column is rounded to the decimals of it, and is an error when an `INT` would lose them
- `CREATE [UNIQUE] INDEX name ON table (a, b DESC)`, where `CLUSTERED` changes nothing, `DROP INDEX name ON table`, `REINDEX table`, and the table `sys_indexes`. A unique index takes one row with `NULL`, as in SQL Server. `INCLUDE (c)` is accepted and has no use yet. With `WHERE` it only has the rows of that condition, so a unique one only looks at them; the condition compares columns with values, and a statement uses the index when it has the same conditions, or `state = 'NEW'` for an index `WHERE state IN ('NEW', 'SENT')`. While an index is made, the commits to its database wait and the reads go on. `CHECK INDEXES` compares each one with its table
- A statement reads by an index when its conditions set the first columns, with `=`, `IN` or `IS NULL`, and maybe a range on the next one, with `<`, `>`, `BETWEEN`, `IS NOT NULL` or a `LIKE` that begins with letters, and that gives a small part of the table. Joins do when few rows look for a match. `ORDER BY` with `TOP`, `LIMIT` or `OFFSET .. FETCH` reads an index that has that order, also after an `=` on its first columns, and stops when it has the rows. `MIN` and `MAX` of a table without `GROUP BY` read one end of an index, when each of them has one. **Texts are in an index in the order of `ORDER BY`**, so one index on a name serves all of these, and `=` is still exact. A key keeps about 940 bytes, and past that only the rows say which goes first, so they are read and sorted where that matters: the answer is always as without the index. `EXPLAIN SELECT ..` answers a line for each table: a scan, or which index
- `CREATE VIEW name AS SELECT ..`, `ALTER VIEW`, `CREATE OR ALTER VIEW` and `DROP VIEW name`. The text of the view is kept in `sys_views` and read again by each statement, as a subquery in `FROM`. Nothing changes through a view
- `CREATE SEQUENCE`, `ALTER SEQUENCE` and `DROP SEQUENCE`, with `START WITH`, `INCREMENT BY`, `MINVALUE`, `MAXVALUE` and, to begin again, `RESTART WITH`. A batch of a client of SQL Server asks for a number with `NEXT VALUE FOR name`, in a `SELECT` without `FROM` or wherever one value goes. In `INSERT INTO .. SELECT` each row takes one, in the order of `OVER (ORDER BY ..)`; the rows are read first, and then the sequence gives as many numbers as there are. `DEFAULT (NEXT VALUE FOR name)` in a column does the same for the rows that an `INSERT` does not give it to, and `MERGE` has to name that column. Many are asked for with `sp_sequence_get_range`. Each number is saved before it is given, apart from the transaction, so none is given twice and none is skipped when the server stops: `CACHE` is accepted and has no use. Without `START WITH` it begins at 1. `CREATE` takes effect at once, also inside a transaction, and `ROLLBACK` does not undo it, so a number that another session took from it stays good; `ALTER` and `DROP` are only for outside a transaction. Of two sessions that create the same one, the second waits for it to be on disk, gets 2714 and can use it in its next statement; the same goes for tables, views, procedures, functions, types and schemas. `sys.sequences` lists them
- `BEGIN`, `COMMIT`, `ROLLBACK`, always `READ COMMITTED`. Without `BEGIN`, each statement is a transaction. An error inside one undoes all of it, and for the clients of SQL Server only the statement
- `SELECT`, also without `FROM`, with `JOIN`, `LEFT JOIN`, `RIGHT JOIN`, `FULL JOIN`, `CROSS JOIN` or a comma, `WHERE`, `GROUP BY`, `HAVING`, `DISTINCT`, `COUNT`, `SUM`, `AVG`, `MIN`, `MAX`, `COUNT(DISTINCT a)`, `COUNT_BIG`, `ORDER BY`, `LIMIT` or `TOP`, `OFFSET`, `UNION [ALL]`, `INTERSECT`, `EXCEPT`, and `WITH a AS (..)`
- `GROUP BY ROLLUP (a, b)`, or `GROUP BY a, b WITH ROLLUP`, adds the totals of each `a` and of everything, and `GROUPING(a)` says which row is one
- `WITH a AS (.. UNION ALL .. a ..)`, also with `RECURSIVE`, reads the rows that it gave until there are no more. After 100 rounds it is an error, or after those of `OPTION (MAXRECURSION n)`, where 0 is no limit
- `CROSS APPLY (..)` and `OUTER APPLY (..)`, or `JOIN LATERAL (..) ON ..` and `LEFT JOIN LATERAL`: a subquery in `FROM` that reads the row before it, as the last sale of each shop. `(VALUES (1, a), (2, b)) v (id, x)` goes in `FROM` too, and there it can read that row. It runs as the subqueries below, so for a few rows it goes by an index, and for many it may read its table once
- Pages of a list: `ORDER BY a OFFSET 40 ROWS FETCH NEXT 20 ROWS ONLY`, `LIMIT 20 OFFSET 40`, or a subquery with `ROW_NUMBER()` and a condition on the number. Only the rows of the page are built, and the sort keeps no more than the last one of them needs. Rows of a table that are equal in the order come in the order of an index that has it, or as they are stored, so that no page repeats or skips one while nobody writes. Ordering by a constant, as `(SELECT NULL)`, is the order of the table
- `ROW_NUMBER`, `RANK`, `DENSE_RANK`, `COUNT`, `SUM`, `AVG`, `MIN` and `MAX` with `OVER ([PARTITION BY ..] [ORDER BY ..])`. With an order, a total goes from the first row of the part to the last equal of this one, to this one with `ROWS UNBOUNDED PRECEDING`, or to the last of the part with `ROWS BETWEEN UNBOUNDED PRECEDING AND UNBOUNDED FOLLOWING`; there is no other frame
- `LAG` and `LEAD`, with how many rows and what there is without one, and `FIRST_VALUE` and `LAST_VALUE`, which go as far as a total does. `IGNORE NULLS` is refused.
- `DATEADD(MILLISECOND, ..)` takes whole seconds, as 2000, and refuses -3: a date has no parts of a second, so the last moment of a day would be another one. `sold < @day_after` says all of a day
- Subqueries: as a value, in `IN`, `EXISTS` and `FROM`, and also reading the row outside, which in `FROM` needs `APPLY` or `LATERAL`. One runs only when a row needs it, and what it gave is remembered for the next rows with the same values. When it only compares for equality with the row outside, it uses an index for the first different values, and after some of them, or without an index, it runs once for all the rows and is kept in a hash. Any other runs for each different value outside. `EXPLAIN` says which. The rows of one in `FROM` are held, only with the columns in use, after the conditions from outside that mean the same inside
- Expressions wherever there is a value or a condition: `+ - * / %`, comparisons, `AND`, `OR`, `NOT`, `IN`, `BETWEEN`, `LIKE`, `IS NULL`. Spaces at the end of a text count for nothing when it is compared, as in SQL Server, and capitals and accents always do. Of texts that are equal because only those spaces differ, `MIN`, `MAX`, `GROUP BY` and `DISTINCT` answer the one with the fewest, with and without an index; it is not said which one comes with `UNION`, with `DISTINCT TOP` without `ORDER BY`, or first in an `ORDER BY`. In `LIKE` and `PATINDEX` capitals and accents do not count: `'São' LIKE '%sao%'`; `ß` and `æ` are letters of their own. `LIKE .. ESCAPE '!'` is there too.
- **`COLLATE` is ignored**, with any name, wherever it goes: after any expression, for a column, and in `CREATE DATABASE`. Texts have one rule here, whatever it says. So `name COLLATE Latin1_General_CI_AI = 'sao'` is exact and does not find `São`, and neither do `IN`, `JOIN` and `GROUP BY` with it: write `LIKE 'sao'` for that, or keep the text as it is to be compared. And `name COLLATE Latin1_General_BIN2 LIKE '%sao%'` still ignores capitals and accents and finds `São`. An index serves a comparison with `COLLATE` as one without it
- Lists that come as texts, in `FROM`: `STRING_SPLIT(text, separator[, 1])`, whose separator is one character, and `OPENJSON(text[, path]) [WITH (id INT '$.id', rest NVARCHAR(MAX) AS JSON)]`. A number keeps the digits it was written with, names are exact, and what is not there is `NULL`. Paths with `strict` are refused
- A list of values in XML: `DECLARE @x XML` or a parameter `XML`, which is a text, then `FROM @x.nodes('/ids/id') t(c)`, or of a column `CROSS APPLY s.about.nodes('/ids/id') t(c)`, and `t.c.value('@v', 'INT')`, `'.'`, `'(name)[1]'` or `'text()'`, or `@x.value('(/ids/@of)[1]', 'INT')`. Bytes to base 64 and back are `CAST('' AS XML).value('xs:base64Binary(sql:variable("@b"))', 'VARCHAR(MAX)')`, also with `xs:hexBinary` inside or in its place, and with `sql:column("t.photo")`; with `'VARBINARY(MAX)'` a text becomes bytes, or `NULL` when it is not one. A path only has names of elements, and the text is not looked at until it is read. There are no columns of `XML`, name spaces or `DOCTYPE`
- Rows as JSON: `SELECT .. FOR JSON PATH`, with `ROOT('a')`, `INCLUDE_NULL_VALUES` and `WITHOUT_ARRAY_WRAPPER`, also as a value, where it goes inside the JSON of another as it is. `FOR JSON AUTO` needs one table, because with more it would put them one inside the other. Each column needs a name, and without rows there is no text. `JSON_VALUE(text, path)`, `JSON_QUERY(text[, path])` and `ISJSON(text)`
- `CASE`, `IIF`, `COALESCE`, `ISNULL`, `NULLIF`, `CAST`, `TRY_CAST` and `TRY_CONVERT`, which are `NULL` when the value cannot change (also `'-'` alone, which SQL Server takes for a 0: here `CAST` refuses it), `ISNUMERIC`, which says whether a text can be a `DECIMAL`, `CONVERT` with the styles 20, 21, 23, 103, 108, 112, 120, 121 and 126
- Texts: `+`, `CONCAT`, `CONCAT_WS`, `SUBSTRING`, `LEFT`, `RIGHT`, `LEN`, `REPLACE`, `TRIM`, `LTRIM`, `RTRIM`, `UPPER`, `LOWER`, `CHARINDEX`, `PATINDEX`, `STUFF`, `REVERSE`, `QUOTENAME`, `CHAR`, `UNICODE`, `REPLICATE`, `TRANSLATE`, and `DATALENGTH`, which counts two bytes for each character of a type with an N or of `N'..'`, and is an error when nothing says the type
- Texts of several rows in one: `STRING_AGG(a, ', ') WITHIN GROUP (ORDER BY b)`, or with the `ORDER BY` inside, as Postgres. `(SELECT ', ' + a FROM t ORDER BY b FOR XML PATH(''))`, also with `, TYPE).value('.', 'NVARCHAR(MAX)')`, or with `'.[1]'` or `'(./text())[1]'`, is the same, and there the column can have a name, whose tag `.value` leaves out
- Numbers: `ABS`, `SIGN`, `ROUND`, `CEILING`, `FLOOR`, and `POWER` with a whole exponent, which is exact or an error. `SQRT`, `EXP` and `LOG` are refused, because what they give cannot be exact
- Dates: `DATEADD`, `DATEDIFF`, `DATEPART` and `DATENAME`, in English, of years, months, weeks, days, hours, minutes and seconds, `YEAR`, `MONTH`, `DAY`, `DATEFROMPARTS`, and the time of the statement, always in UTC: `GETDATE`, `GETUTCDATE`, `SYSDATETIME`, `SYSUTCDATETIME`, `NOW()` and `CURRENT_TIMESTAMP`. `DATEDIFF_BIG` is `DATEDIFF`, the `MILLISECOND` of a date is 0, `DATEPART(WEEKDAY, ..)` is 1 on a Sunday, `DATEPART(WEEK, ..)` is 1 in the week of January 1, which can have a few days, and the next ones begin on a Sunday whatever `SET DATEFIRST` says, `DAYOFYEAR` goes to 366, and a date plus or minus a whole number is that many days
- Time zones: `sold AT TIME ZONE 'UTC' AT TIME ZONE 'America/Sao_Paulo'`, where the first one says in which zone the date is and the second one moves it. The names are the ones of IANA or the ones of Windows, as `'E. South America Standard Time'`, and the changes of the clock, also of past years, come from the files of the system, `/usr/share/zoneinfo`; without the file of a zone it is an error that says so. No type keeps a zone, so what comes out goes to a `DATETIME` or a `DATE` with `CAST`, a variable or a column, or to `DATEPART` or `FORMAT`, or is compared, which compares the moments. `SYSDATETIMEOFFSET()` is the time of the statement in the zone `UTC`, and a parameter that came with a zone is a moment too
- `CHECKSUM(a, b)`, `CHECKSUM(*)` and `BINARY_CHECKSUM`, which are the same: 32 bits of the types and the values, where `NULL` counts, to keep and to see later whether something changed. What they give never changes between versions, and **is not the number that SQL Server gives**. Two values that are equal give the same, and capitals and accents change it
- `FORMAT` with the cultures `en-US` and `pt-BR`, and only these patterns: `dd`, `MM`, `MMMM`, `yyyy`, `HH`, `mm`, `ss` and `fff` in a date, **where `fff` is always `000`**, because a date with time has whole seconds, and `000`, `N0`, `N2` and, in `pt-BR`, `C` for a number. A culture that is written as one but whose language does not exist, as `pd-BR`, writes as in English, because that is how .NET does it: it takes the name and gives it the rules of no place. One of a real language, as `de-DE`, is an error and not English in silence
- The types below, and `PRIMARY KEY` on one or several columns
- Parameters `?`, `$1` and `@P0`, which is the first. One that the client sends without a type is of the type it is used with, so with a text it is a text: to compare a date there, the client says that it is one, or the statement does, with `CAST(@P0 AS DATE)`
- A number that goes to a column of text is written with all its digits and its decimals: 203, or 1.50. One that does not fit is an error
- Values of different types are compared as in SQL Server: a text with a date or a number becomes one, and it is an error when it cannot. An index serves when its column is the one that stays as it is. Dates with numbers are always an error
- Names can be in `[brackets]` or `"quotes"`, and capitals do not count in them; the ones of columns are answered as they were written. `CREATE SCHEMA a` and `DROP SCHEMA a`: `a.item` and `b.item` are two tables, and a table without a schema is in the default one, which is called `dbo` and also `public`
- What programs ask about the database: `OBJECT_ID`, `OBJECT_NAME`, `OBJECT_SCHEMA_NAME`, `SCHEMA_ID`, `SCHEMA_NAME`, `COL_LENGTH`, `DB_NAME`, `TYPE_ID`, `TYPE_NAME`, `OBJECT_DEFINITION`, `FILEGROUP_NAME`, which is always `PRIMARY`, `COLUMNPROPERTY` with `AllowsNull`, `IsIdentity`, `IsComputed` and `ColumnId`, `INDEXPROPERTY` with `IsUnique`, `IndexID`, `IsClustered`, `IsStatistics`, `IsAutoStatistics`, `IsDisabled` and `IsHypothetical`, where another property is an error, and with their main columns `sys.schemas`, `sys.objects`, `sys.tables`, `sys.views`, `sys.columns`, `sys.types`, `sys.indexes`, `sys.index_columns`, `sys.foreign_keys`, `sys.foreign_key_columns`, `sys.check_constraints`, `sys.default_constraints`, `sys.stats` and `sys.stats_columns`, which have the ones of each index, and `schemata`, `tables` and `columns` of `information_schema`. Constraints are in `sys.objects` and `OBJECT_ID('ck_price', 'C')` finds them, also with `D`, `F`, `PK` and `UQ`, where every unique index counts as `UQ`; `default_object_id` of `sys.columns` is 0 without a default. The text of a module begins with `CREATE`, also when it came as `ALTER` or `CREATE OR ALTER`. **`rows` of `sys.partitions` is exact up to some 10,000 rows, and over that it is more or less**, guessed from a few pages of an index, so it is for choosing a way and not for a total; a table without any index is counted whole Their names compare without capitals, as `name = 'ITEM'`. There the default schema is `dbo`
- What only says how pages are kept, such as `WITH (DATA_COMPRESSION = PAGE)` and `ON [PRIMARY]`, is ignored. The hints that only say how to go faster, such as `WITH (NOLOCK)`, `INNER LOOP JOIN` and `OPTION (RECOMPILE)`, are ignored too
- `SELECT .. FOR UPDATE`, or `WITH (UPDLOCK)`, of one table in a transaction keeps the rows that it read locked until the end: nobody else changes them, and who reads another way does not wait. `WITH (HOLDLOCK)`, alone or with `UPDLOCK`, and also in `UPDATE` and `DELETE`, keeps others from adding the key too, so its conditions have to give every column of a unique key; without that it is an error. `READPAST` and `TABLOCKX` are refused

What is not supported is an error that says its name, and is never ignored. Where the meaning follows SQL Server, these differ:

- `DECIMAL` has 18 digits instead of 38. So `/` and `*` can give fewer decimals, never less than 6, and a result with more than 18 digits is an error
- Every date with time is in whole seconds, and as a text it is `2026-12-31 10:20:30`

Not there yet: `CUBE`, `GROUPING SETS`, users.

## Speed

On a Mac, on 2027-01-01, while other programs ran, so take them as a rough idea. A commit is on the disk when it answers, in both. SQLite runs inside the process that measures, without a network, which helps its reads most.

A table of 500 thousand rows, with `bench indexes`:

| | Firecrest | SQLite |
|---|---:|---:|
| `SELECT` by key, 1 client | 5,450 to 6,130/s | 117,500/s |
| `SELECT` by key, 16 clients | 20,750 to 23,300/s | 375,800/s |
| `UPDATE` by key, 1 client | 356 to 508/s | 332/s |
| `UPDATE` by key, 16 clients | 2,740 to 2,850/s | 470/s |
| `INSERT`, 1,000 rows at a time, no index | 239,000 to 259,000 rows/s | 343,000 rows/s |
| The same with 3 indexes | 109,000 to 142,000 rows/s | 71,000 rows/s |
| Making an index | 0.15 s | 0.18 s |

The indexes took 43 to 49 MB, for 107 to 114 MB of data.

`LIKE` reads all of the table, as `=` does on a column without an index, but both are tried on the bytes of each row, 16 at a time, before anything is taken out of it. In `bench like`, counting takes, with 125 thousand rows and with 1 million, 1.6 and 13 ms with `name = '..'`, 2 and 15 ms with `LIKE 'zebra%'`, and 3 and 24 ms with `LIKE '%zebra%'`, also as `UPPER(name) LIKE UPPER('%zebra%')`. A text made from columns, as in `name + code LIKE ..`, is slower: 14 and 119 ms.

## How it works

- `page.blood`, `row.blood`: 4 KB pages with a checksum, and how a row is laid out in them
- `long_values.blood`, `free_pages.blood`: the values that have pages of their own, and the pages to use again
- `store.blood`: the data file. A commit is durable once the rows it changed are in the log, and reaches the data file later, at a checkpoint, so a crash leaves each transaction whole or absent. Who waits to commit is served in order of arrival, and a checkpoint stops no one: it only chooses its pages between two commits
- `wal.blood`: the log of the server, in `FOLDER/log/`, for all its databases. Clients that commit at the same time share one sync, also in different databases
- `decide.blood`, `sim.blood`: who leads and whose disk counts, as code without network, disk or clock, and the simulator that tries it against everything that fails. `cluster.blood` does what they say
- `cluster.blood`, `link.blood`, `arbiter.blood`: the nodes that keep the same databases, the encrypted connection between them, and the questions to the arbiter
- `pass.blood`, `copy.blood`, `shelf.blood`: the clients of a node that follows, the copy of everything for one that joins, and how a data file is read as it was while the database goes on
- `status.blood`: what the server decided and what is wrong now, as the tables `sys_events` and `sys_alerts`
- `backup.blood`, `seal.blood`, `vault.blood`: what goes to the backups and when, how it is encrypted, and the places that keep it
- `bucket.blood`: the requests to S3 and R2, and their signature
- `restore.blood`, `verify.blood`: brings a backup back into an empty folder, and tries whether it could
- `remove.blood`: which backups are not needed any more
- `line.blood`: waiting for a number that grows, such as the last confirmed entry
- `folder.blood`: which version the folder is of, and refusing one that this program does not read
- `pool.blood`, `snaps.blood`: the pages in memory. A commit puts new versions of the pages and running statements go on reading the old ones, so reads and writes do not wait for each other
- `through.blood`: the `UPDATE` of a query with a name, as one of its table
- `sequence.blood`, `sequences.blood`: what `CREATE SEQUENCE` says, and how its numbers are kept
- `temp.blood`: the temporary tables and the variables that are tables, which are only rows of a transaction that stay after it
- `heap.blood`, `keys.blood`, `journal.blood`: the rows that a transaction added, where the unique keys of the temporary tables are, and how to undo what it did, each in memory or in a file
- `tx.blood`, `locks.blood`: transactions. Until the commit, the changes stay out of the pages, with the client that made them. It locks the rows and primary keys it changes, never pages or tables, and reads lock nothing. Of the transactions that wait for each other, one fails with `40P01`. Who waits for a lock for more than 10 seconds fails with `55P03`; `SET lock_timeout = 500` changes that for the connection, in milliseconds, and 0 waits forever
- `tds.blood`, `session.blood`: the protocol of SQL Server and its connections
- `socket.blood`: what comes and goes in a connection, in clear or inside TLS, and the certificate
- `batch.blood`, `program.blood`, `run.blood`: what a batch says, as steps that jump to each other, and what runs them
- `procedure.blood`, `modules.blood`, `functions.blood`, `cursor.blood`, `outside.blood`: what `CREATE PROCEDURE` and `CREATE FUNCTION` say, where they are kept, running a function, cursors, and `CALL`
- `stops.blood`: ending a statement that runs, when its client asks for it, as drivers do for a timeout: from another connection with Postgres, and in the same one with SQL Server. Who reads or waits for a lock ends at once; a commit that began, or the making of an index, does not
- `dml.blood`, `write.blood`, `merge.blood`, `merging.blood`: reading and running the statements that write
- `cells.blood`, `table.blood`: scans that read only the columns in use, straight from the page, and hash joins, also when `ON` is an `OR` of equalities
- `joining.blood`: joins of tables that do not fit in memory
- `parts.blood`, `different.blood`, `filed.blood`: rows in files by the hash of a value, for joins and groups, the different rows, and what a subquery gives in the order of a key
- `sort.blood`: `ORDER BY`, going to a temporary file when the rows do not fit
- `memory.blood`, `files.blood`, `spills.blood`, `requests.blood`: how much each connection has, the temporary files, and which requests may have much memory
- `index_file.blood`, `index_upkeep.blood`: `NAME.idx`, the indexes of each database in a file that is made again when it is missing or in doubt, and how they follow the rows. The plan is in [INDEXES.md](INDEXES.md)
- `tree.blood`, `node.blood`, `entries.blood`: the B+ tree, its pages, and the keys as bytes whose order is the order of the values
- `paths.blood`: which index finds the rows of a statement, if one is better than reading the table
- `databases.blood`, `server.blood`, `queue.blood`, `wire.blood`: the server
- `phrase.blood`, `expr.blood`: expressions, as they are read and as they are worked out. What is known before the first row is worked out once
- `calls.blood`, `texts.blood`, `like.blood`: the functions
- `listed.blood`, `json.blood`, `xml.blood`, `for_json.blood`: the functions that answer rows, JSON and XML as they are written, and rows as JSON
- `rules.blood`, `constraints.blood`, `references.blood`, `cascade.blood`, `identity.blood`, `alter.blood`, `switch.blood`: defaults, checks, foreign keys and numbers of a table, and how it changes
- `numbers.blood`, `dates.blood`, `convert.blood`: exact arithmetic, dates, and from one type to another
- `zones.blood`, `zone_names.blood`: the time zones, from the files of the system, and the names that Windows has for them
- `gates.blood`: conditions on numbers, dates and nulls, tested on the page before a row is read
- `types.blood`: the names of the types and their limits
- `sql.blood`, `plan.blood`, `filter.blood`, `report.blood`, `window.blood`: the parser, what a `SELECT` has to do, `WHERE`, totals, and values over several rows
- `subquery.blood`, `apply.blood`: subqueries that read the row outside, and what they gave before

## Tests

```sh
blood test                                      # includes a crash at every disk operation
(cd bench && go run . compare_sqlite)           # random queries, compared with SQLite, also with limits that few rows cross
(cd bench && go run . shop)                     # reports on a small shop with made-up data
(cd bench && go run . compare_pages /tmp/pages) # speed, next to SQLite
(cd bench && go run . indexes)                  # speed with indexes, next to SQLite
cd server_test && go test -race -count=1 ./...  # the server through the driver of SQL Server, including kill -9
                                               # FIRECREST_BEFORE=PROGRAM also updates files and restores backups of an earlier version
(cd lab && go test -race -count=1 ./...)         # servers that are killed and paused while clients move money
blood build firecrest.sim.main -o sim --release && ./sim 1 3000   # the decisions of a cluster, with failures of every kind
(cd bench && go run .)                          # clients changing the same rows and pages, and SQLite doing the same
```

All data in the tests is made up when they run.

## Lab

```sh
blood build firecrest.sim.main -o sim --release   # for the simulator in the page
cd lab && go run .                              # http://127.0.0.1:7070
cd lab && go run . -random 1h                   # no page: anything happens, for an hour
```

A page to watch real servers on this machine and make them fail: kill, pause, start, add a node, more or fewer clients, an arbiter that goes away or whose answers get lost, handing over, promoting, updating from an earlier commit, and losing every machine at once to start again from the backup. It checks all the time that no confirmed transfer is lost and that the money adds up. What you do can be recorded as a scenario, a text file in `lab/scenarios/`, which the page and `go test` run again.

It also opens what a node has on its disk as if the others were gone, and looks for every confirmed transfer in it. Below, a run of the simulator for any seed.

## License

[MIT](LICENSE)
