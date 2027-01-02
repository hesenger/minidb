package server

import "testing"

// What a transaction knows of its keys goes back with its savepoints, also when a table was emptied between them
// and when the keys of two tables came by turns.
func TestKeysGoBack(t *testing.T) {
	_, db := freshTDS(t)
	tdsDo(t, db, "CREATE TABLE a (id INT PRIMARY KEY, code INT UNIQUE); CREATE TABLE b (id INT PRIMARY KEY); INSERT INTO a VALUES (1, 10), (2, 20); INSERT INTO b VALUES (1)")
	c, err := db.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	tdsDo(t, c, `BEGIN TRANSACTION; INSERT INTO b VALUES (2); INSERT INTO a VALUES (3, 30), (4, 40); DELETE FROM a WHERE id = 1
		SAVE TRANSACTION one; INSERT INTO a VALUES (5, 50); INSERT INTO b VALUES (3); TRUNCATE TABLE a; INSERT INTO a VALUES (3, 30), (6, 60); INSERT INTO b VALUES (4)
		SAVE TRANSACTION two; TRUNCATE TABLE a; INSERT INTO a VALUES (7, 70), (2, 60); INSERT INTO b VALUES (5)`)
	has := func(want string) {
		t.Helper()
		tdsIs(t, ask(t, c, "SELECT (SELECT STRING_AGG(id, ',') WITHIN GROUP (ORDER BY id) FROM a), (SELECT STRING_AGG(id, ',') WITHIN GROUP (ORDER BY id) FROM b)"), want)
	}
	// A key that is there is refused, and the error takes nothing else with it.
	twice := func(number, table string, some ...string) {
		t.Helper()
		for _, v := range some {
			tdsIs(t, ask(t, c, "BEGIN TRY INSERT INTO "+table+" VALUES ("+v+"); SELECT 0 END TRY BEGIN CATCH SELECT ERROR_NUMBER() END CATCH"), number)
		}
	}
	has("2,7|1,2,3,4,5")
	tdsDo(t, c, "ROLLBACK TRANSACTION two")
	has("3,6|1,2,3,4")
	tdsDo(t, c, "INSERT INTO a VALUES (7, 70), (1, 10); INSERT INTO b VALUES (5)")
	tdsDo(t, c, "ROLLBACK TRANSACTION one")
	has("2,3,4|1,2")
	tdsDo(t, c, "INSERT INTO a VALUES (1, 11), (5, 50), (6, 60); INSERT INTO b VALUES (3)")
	tdsDo(t, c, "COMMIT")
	twice("2627", "a", "1, 0", "2, 0", "3, 0", "4, 0", "5, 0", "6, 0")
	twice("2601", "a", "9, 11", "9, 20", "9, 30", "9, 40", "9, 50", "9, 60")
	twice("2627", "b", "1", "2", "3")
	tdsDo(t, c, "INSERT INTO a VALUES (7, 10)")
	has("1,2,3,4,5,6,7|1,2,3")
}
