# Indexes

How the B+ tree indexes work, and why. All the steps are done.

## Goal

A statement that wants few rows reads few pages, and a primary key or a unique index never repeats, also between clients that write at the same time. A scan stays the way to read much of a table.

## How it works

- **A file for each database**, `NAME.idx`, next to `NAME.db`. The log has page numbers of the data file, so the pages of an index never take numbers there, and two versions of the program may split pages differently. The file holds nothing of its own: it can be deleted with the server stopped, and is left out of backups and of the copy to a node.
- **An entry** is the key columns of a row, then its page and slot. So every entry is different, also when the values repeat. An update that changes a key column, or moves the row to another page, takes out an entry and puts in another.
- **The keys compare as bytes**: `entries.blood` writes the values so that the order of the bytes is the order of the values. It is the only place that knows how two keys compare, and a change there needs a new version of the file.
- **Texts have the order of `ORDER BY`**: first the text without capitals and accents, and then, in two bits for most characters, which ones it had. Two different texts never have the same key, so `=` and unique indexes are exact, and the texts that `LIKE 'sao%'` finds are together.
- **The same memory and versions** as the data pages. A commit puts new versions of the pages it changed, and a statement goes on with the tree as it was when it began. Commits change pages one at a time, so the tree has no locks of its own.
- **The log has no index pages**, only the rows, and the creation and the end of an index. Repeating the log, after a crash or in a node that follows, makes the same changes in the indexes.
- **What a transaction did not commit** is not in the tree. Its own statements read the tree and then its changes, as scans do. Who adds a key locks it first, and then looks for it in what is committed by then.
- **A checkpoint** writes the changed pages of both files with the same protection against a crash in the middle. The index file says up to which commit it goes and which data file it belongs to.
- **When in doubt, rebuild.** A file that is missing, damaged, of another version, or that does not belong to the data as it is, is made again when the database opens, with a line in `sys_events`. A wrong answer from an old index is the worst that could happen.

## Choices made

- **Building** reads the table once, sorts the entries in a fixed amount of memory and writes the pages in order, straight to the end of the file. The commits wait meanwhile; the reads do not.
- **Long keys.** An entry takes a quarter of a page at most. A longer key keeps its beginning and a hash of all of it: enough to tell equal from different, and the condition is always tested again on the row. It is not enough for the order, so a statement that reads the index in order goes on after its last row while the keys are cut alike, and sorts what it read.
- **`NULL`** counts as a value, as in SQL Server: a unique index takes one row with it. A primary key takes none.
- **`sys_indexes`** is a table like the others, made by the first `CREATE INDEX`. So an index begins and ends with a row in the log, and a version that knows nothing of indexes still reads that log. `REINDEX` is a commit without changes, which each node does on its own.
- **`INCLUDE`** is accepted, listed and not used: the rows are always read from the table. **Indexes of only some rows** are refused.
- **Choosing.** The tree tells more or less how many entries a range has, from the pages on the way to its two ends. An index is used when that, times 12, is less than the whole table, since each row it finds is a page to look up; otherwise the scan is faster. Nothing is stored about the values, so there is nothing to keep up to date.
- **Joins** still match in memory. What an index does is to read from the next table only the rows with the keys of the first, when those are 4096 rows or fewer.
- **Every condition is tested again** on the row, whatever the index said.
- **`CHECK INDEXES`** reads every index and every table, in one statement: the order, the keys of the unique ones, and that there is one entry for each row.
- **Foreign keys** are not part of this.

## Not yet

- The columns of `INCLUDE` in the entries, or answering only from the index when it has all the columns.
- Two indexes for one `OR`.
- An order after a join.

## Steps

- [x] 1. **The tree**, alone: insert, remove, seek, ranges in both directions, pages that split, empty and are used again. Random operations against a sorted list.
- [x] 2. **Primary keys** in the tree: one or several columns, never repeated, and used by `=` and `IN` in `SELECT`, `UPDATE` and `DELETE`. The file, its checkpoint and its rebuilding.
- [x] 3. **`CREATE [UNIQUE] INDEX`**, `DROP INDEX`, `REINDEX` and the table `sys_indexes`. Several columns, also descending.
- [x] 4. **Choosing** between the scan and each index, from what the tree says of its size. Joins that seek few rows, `ORDER BY` with `LIMIT`, and `EXPLAIN SELECT`.
