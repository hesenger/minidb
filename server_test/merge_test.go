package server

import (
	"sync"
	"testing"
)

func TestMerge(t *testing.T) {
	s, db := freshTDS(t)
	tdsDo(t, db, "CREATE TABLE counter (name VARCHAR(40) PRIMARY KEY, n BIGINT, note TEXT)")
	tdsDo(t, db, "INSERT INTO counter VALUES ('a', 1, 'x'), ('b', 2, NULL), ('c', 3, NULL)")
	tdsIs(t, ask(t, db, `DECLARE @r TABLE (name VARCHAR(40), n BIGINT);
MERGE counter WITH (HOLDLOCK) AS t USING (SELECT 'login' AS name) AS s ON t.name = s.name
WHEN MATCHED THEN UPDATE SET n = t.n + 1
WHEN NOT MATCHED THEN INSERT (name, n) VALUES (s.name, 1)
OUTPUT inserted.name, inserted.n INTO @r;
SELECT @@ROWCOUNT; SELECT name, n FROM @r`), "1\n--\nlogin|1")
	tdsIs(t, ask(t, db, `MERGE INTO dbo.counter t USING (SELECT 'a' AS name, 10 AS n UNION ALL SELECT 'b', 0 UNION ALL SELECT 'z', 26 UNION ALL SELECT 'y', NULL) s ON s.name = t.name
WHEN MATCHED AND s.n = 0 THEN DELETE
WHEN MATCHED THEN UPDATE SET t.n += s.n, name = 'aa'
WHEN NOT MATCHED BY TARGET AND s.n > 0 THEN INSERT VALUES (s.name, s.n, 'new')
WHEN NOT MATCHED BY SOURCE AND t.name = 'c' THEN UPDATE SET n = 0
OUTPUT $action, inserted.name, deleted.name, inserted.n;`), "UPDATE|aa|a|11\nDELETE|<nil>|b|<nil>\nUPDATE|c|c|0\nINSERT|z|<nil>|26")
	tdsIs(t, ask(t, db, "SELECT name, n, note FROM counter ORDER BY name"), "aa|11|x\nc|0|<nil>\nlogin|1|<nil>\nz|26|new")
	tdsRefused(t, db, 8672, "MERGE counter t USING (SELECT 'c' AS a UNION ALL SELECT 'c') s ON s.a = t.name WHEN MATCHED THEN DELETE;")
	tdsRefused(t, db, 2627, "MERGE counter t USING (SELECT 'q' AS a) s ON s.a = t.name WHEN NOT MATCHED THEN INSERT (name) VALUES ('c');")
	tdsRefused(t, db, 50000, "MERGE counter WITH (HOLDLOCK) t USING (SELECT 1 AS a) s ON s.a = t.n WHEN MATCHED THEN DELETE;")
	tdsIs(t, ask(t, db, "SELECT COUNT(*) FROM counter"), "4")

	// The rules of the table hold for it too.
	tdsDo(t, db, "CREATE TABLE kind (id INT PRIMARY KEY); INSERT INTO kind VALUES (1)")
	tdsDo(t, db, "CREATE TABLE part (id INT IDENTITY(5,1) PRIMARY KEY, name VARCHAR(9) NOT NULL UNIQUE, n INT NOT NULL DEFAULT 3 CHECK (n > 0), kind INT REFERENCES kind (id), twice AS (n * 2))")
	for _, want := range []string{"INSERT|5|6", "UPDATE|5|8"} {
		tdsIs(t, ask(t, db, "MERGE part p USING (SELECT 'a' AS name) s ON s.name = p.name WHEN MATCHED THEN UPDATE SET n += 1 WHEN NOT MATCHED THEN INSERT (name) VALUES (s.name) OUTPUT $action, inserted.id, inserted.twice;"), want)
	}
	tdsRefused(t, db, 547, "MERGE part p USING (SELECT 'a' AS name) s ON s.name = p.name WHEN MATCHED THEN UPDATE SET n = 0;")
	tdsRefused(t, db, 547, "MERGE part p USING (SELECT 'b' AS name) s ON s.name = p.name WHEN NOT MATCHED THEN INSERT (name, kind) VALUES (s.name, 7);")
	tdsDo(t, db, "UPDATE part SET kind = 1")
	tdsRefused(t, db, 547, "MERGE kind USING (SELECT 9 AS id) s ON s.id = kind.id WHEN NOT MATCHED BY SOURCE THEN DELETE;")

	// The other ones that write can also put their answer in a table.
	tdsIs(t, ask(t, db, "DECLARE @r TABLE (n BIGINT, was BIGINT); UPDATE counter SET n = n + 1 OUTPUT inserted.n, deleted.n INTO @r WHERE name = 'c'; SELECT * FROM @r; DELETE @r; DELETE FROM counter OUTPUT deleted.n INTO @r (was) WHERE name = 'c'; INSERT INTO counter (name, n) OUTPUT inserted.n INTO @r (n) VALUES ('d', 7); SELECT * FROM @r ORDER BY n"), "1|0\n--\n<nil>|1\n7|<nil>")

	// Of many that want to add the same one, the first adds it and the others find it.
	var wait sync.WaitGroup
	for range 8 {
		wait.Add(1)
		go func() {
			defer wait.Done()
			c, err := db.Conn(ctx)
			if err != nil {
				t.Error(err)
				return
			}
			defer c.Close()
			for range 20 {
				if _, err := c.ExecContext(ctx, "MERGE counter WITH (HOLDLOCK) AS t USING (SELECT @p1 AS name) AS s ON t.name = s.name WHEN MATCHED THEN UPDATE SET n = t.n + 1 WHEN NOT MATCHED THEN INSERT (name, n) VALUES (s.name, 1);", "many"); err != nil {
					t.Error(err)
				}
			}
		}()
	}
	wait.Wait()
	tdsIs(t, ask(t, db, "SELECT n FROM counter WHERE name = 'many'"), "160")

	c := s.on(t, "x")
	tag, err := c.Exec(ctx, "MERGE INTO counter t USING (SELECT name FROM counter WHERE n > $1) s ON s.name = t.name WHEN MATCHED THEN DO NOTHING WHEN NOT MATCHED BY SOURCE THEN DELETE", 100)
	if err != nil || tag.String() != "MERGE 4" {
		t.Error(tag, err)
	}
}

func TestBatchGoto(t *testing.T) {
	_, db := freshTDS(t)
	tdsIs(t, ask(t, db, "DECLARE @i INT = 0; again: SET @i += 1; IF @i < 3 GOTO again; IF @i = 3 GOTO done; SELECT 'no'; done: SELECT @i"), "3")
	tdsIs(t, ask(t, db, "BEGIN TRY GOTO out_of_it; SELECT 1 END TRY BEGIN CATCH SELECT 2 END CATCH; out_of_it:"), "")
	tdsRefused(t, db, 133, "GOTO nothing")
	tdsRefused(t, db, 1026, "GOTO inside; BEGIN TRY inside: SELECT 1 END TRY BEGIN CATCH SELECT 2 END CATCH")
	tdsDo(t, db, "CREATE VIEW one AS SELECT 1 AS n;")
	tdsIs(t, ask(t, db, "SELECT n FROM one"), "1")
	_, err := db.Exec("CREATE PROCEDURE p AS\nBEGIN\n  SELECT 1;\n  SELECT 1 FROM one PIVOT (a)\nEND")
	if err == nil || err.Error() != "mssql: expected the end of the statement, found (, in line 4, near: PIVOT ( a ) END (102)" {
		t.Error(err)
	}
}
