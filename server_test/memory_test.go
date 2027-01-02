package server

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// small is a server where each request may have 1 MB, and each transaction 6 MB.
func small(t *testing.T) (*server, *sql.DB) {
	t.Helper()
	s, db := freshTDS(t, "--memory", "64", "--request-memory", "1")
	tdsDo(t, db, "CREATE TABLE item (id INT, name VARCHAR(100))")
	for i := range 30 {
		lines := []string{}
		for j := range 1000 {
			lines = append(lines, fmt.Sprintf("(%d, 'the item number %d')", i*1000+j, i*1000+j))
		}
		tdsDo(t, db, "INSERT INTO item VALUES "+strings.Join(lines, ", "))
	}
	return s, db
}

// used is what sys_memory says.
func used(t *testing.T, db querier, what string) int {
	t.Helper()
	n, err := strconv.Atoi(ask(t, db, "SELECT value FROM sys_memory WHERE what = '"+what+"'"))
	if err != nil {
		t.Fatal(err)
	}
	return n
}

// givenBack waits until the statements have only what the one that asks does.
func givenBack(t *testing.T, db *sql.DB, after string) {
	t.Helper()
	n, files := 0, 0
	for range 100 {
		if n, files = used(t, db, "requests")+used(t, db, "transactions"), used(t, db, "files"); n <= 128<<10 && files == 0 {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Errorf("after %s the statements still have %d bytes, and %d in files", after, n, files)
}

// The text of one group has to fit in memory.
const tooMany = "SELECT LEN(STRING_AGG(name + name + name + name + name, ',')) FROM item"

func TestMemoryOfAStatement(t *testing.T) {
	_, db := small(t)
	tdsRefused(t, db, 701, tooMany)
	givenBack(t, db, "an error")
	tdsIs(t, ask(t, db, "SELECT COUNT(*) FROM item"), "30000")
	// The ones that wait for each other with what they have do not take more than there is.
	var wait sync.WaitGroup
	for range 16 {
		wait.Go(func() {
			for range 5 {
				if got, err := tryAsk(db, "SELECT COUNT(*) FROM item WHERE id < 100"); err != nil || got != "100" {
					t.Errorf("beside others: %q %v", got, err)
				}
				if _, err := tryAsk(db, tooMany); number(err) != 701 {
					t.Errorf("beside others: %v", err)
				}
			}
		})
	}
	wait.Wait()
	givenBack(t, db, "many errors")
	// The little that each of them always has can pass the limit, but not by much.
	if most, limit := used(t, db, "requests_most"), used(t, db, "requests_limit"); most > limit*3/2 {
		t.Errorf("the statements had %d bytes of %d", most, limit)
	}
}

func TestMemoryIsGivenBack(t *testing.T) {
	_, db := small(t)
	slow := "SELECT COUNT(*) FROM (SELECT TOP 20000 a.name, b.id FROM item a CROSS JOIN (SELECT TOP 2000 id FROM item) b ORDER BY b.id DESC, a.name) q"
	// A cancelled statement, and a client that left in the middle of one.
	stopped, cancel := context.WithTimeout(ctx, 500*time.Millisecond)
	defer cancel()
	if _, err := db.ExecContext(stopped, slow); err == nil {
		t.Error("it was not cancelled")
	}
	givenBack(t, db, "a cancel")
	c, err := db.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	tdsDo(t, c, "BEGIN TRANSACTION; SELECT * INTO #some FROM item WHERE id < 2000; INSERT INTO item SELECT * FROM #some; DECLARE c CURSOR FOR SELECT * FROM item; OPEN c")
	if n := used(t, db, "requests") + used(t, db, "transactions"); n < 256<<10 {
		t.Errorf("an open transaction has only %d bytes", n)
	}
	c.Raw(func(any) error { return driver.ErrBadConn })
	givenBack(t, db, "a client that left")
}

func TestMemoryOfATransaction(t *testing.T) {
	_, db := small(t)
	for range 3 {
		tdsDo(t, db, "INSERT INTO item SELECT TOP 30000 * FROM item")
	}
	for _, q := range []string{"INSERT INTO item SELECT a.id, a.name FROM item a JOIN (VALUES (1), (2), (3), (4)) b (n) ON a.id >= 0", "UPDATE item SET name = name + '!'", "DELETE FROM item"} {
		c, err := db.Conn(ctx)
		if err != nil {
			t.Fatal(err)
		}
		tdsDo(t, c, "BEGIN TRANSACTION; UPDATE item SET name = 'none' WHERE id = 1")
		tdsRefused(t, c, 701, q)
		tdsIs(t, ask(t, c, "SELECT @@TRANCOUNT"), "0")
		c.Close()
		tdsIs(t, ask(t, db, "SELECT COUNT(*), MIN(name) FROM item"), "120000|the item number 0")
		givenBack(t, db, q)
	}
	_, err := db.ExecContext(ctx, "DELETE FROM item")
	if err == nil || !regexp.MustCompile(`the connection has (9|10|11) MB, and needs more than the 12 MB that one may have.* more --memory for the server`).MatchString(err.Error()) {
		t.Error(err)
	}
	// Inside TRY only the program ends it, and until then it cannot write.
	tdsIs(t, ask(t, db, `BEGIN TRANSACTION
		BEGIN TRY DELETE FROM item; SELECT 'done' END TRY
		BEGIN CATCH SELECT ERROR_NUMBER(), XACT_STATE(); ROLLBACK END CATCH
		SELECT COUNT(*), @@TRANCOUNT FROM item`), "701|-1\n--\n120000|0")
	tdsRefused(t, db, 701, "DELETE FROM item")
	givenBack(t, db, "a statement without a transaction")
	// In parts there is no limit.
	tdsDo(t, db, "DECLARE @n INT = 0; WHILE @n < 30000 BEGIN DELETE FROM item WHERE id >= @n AND id < @n + 2000; SET @n = @n + 2000 END")
	tdsIs(t, ask(t, db, "SELECT COUNT(*) FROM item"), "0")
}

func TestMemoryOfAText(t *testing.T) {
	s, db := small(t)
	long := "SELECT LEN('" + strings.Repeat("x", 4<<20) + "')"
	tdsRefused(t, db, 701, long)
	tdsIs(t, ask(t, db, "SELECT LEN('"+strings.Repeat("x", 50_000)+"')"), "50000")
	tdsRefused(t, db, 701, "SELECT LEN(@p1)", strings.Repeat("x", 4<<20))
	tdsRefused(t, db, 701, "DECLARE @a VARCHAR(MAX) = 'x'; WHILE LEN(@a) < 100000000 SET @a = @a + @a")
	p := s.on(t, "x")
	tdsRefused(t, p, 701, long)
	if _, err := p.ExecContext(ctx, "SELECT 1"); err != nil {
		t.Errorf("after a long text: %v", err)
	}
	givenBack(t, db, "long texts")
	// Many short statements are not read into much more than their text.
	tdsDo(t, db, strings.Repeat("SELECT 1;", 3000))
}

func TestTemporaryFilesAreRemoved(t *testing.T) {
	folder := t.TempDir()
	s := start(t, folder)
	s.cmd.Process.Kill()
	s.cmd.Wait()
	left := filepath.Join(folder, "main.db.temporary-7")
	if err := os.WriteFile(left, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	start(t, folder)
	if _, err := os.Stat(left); !os.IsNotExist(err) {
		t.Errorf("the file of another run is still there: %v", err)
	}
}

// The columns of what is gathered are the ones that the query answers, also when it works them out last.
func TestMemoryOfSortedRows(t *testing.T) {
	_, db := freshTDS(t)
	tdsDo(t, db, "CREATE TABLE sale (id INT, amount DECIMAL(9,2), name VARCHAR(20)); INSERT INTO sale VALUES (1, 2.50, 'a'), (2, 1.25, 'b'), (3, 9, 'c')")
	query := "SELECT TOP 2 amount * 2 AS twice, UPPER(name) AS name FROM sale ORDER BY id DESC"
	tdsDo(t, db, "CREATE TABLE best (twice DECIMAL(12,2), name VARCHAR(20)); INSERT INTO best "+query)
	tdsIs(t, ask(t, db, query+"; SELECT * FROM best; SELECT * INTO #top FROM ("+query+") q; SELECT * FROM #top"), strings.Repeat("18.00|C\n2.50|B\n--\n", 1)+"18.00|C\n2.50|B\n--\n18.00|C\n2.50|B")
}

// A cursor whose rows are in a file goes back to the ones before.
func TestMemoryOfACursor(t *testing.T) {
	_, db := freshTDS(t, "--memory", "64", "--request-memory", "1")
	tdsDo(t, db, "CREATE TABLE sale (id INT, name VARCHAR(40))")
	for i := range 20 {
		var rows []string
		for k := range 500 {
			rows = append(rows, fmt.Sprintf("(%d, 'sale number %d')", i*500+k, i*500+k))
		}
		tdsDo(t, db, "INSERT INTO sale VALUES "+strings.Join(rows, ", "))
	}
	tdsIs(t, ask(t, db, `SET NOCOUNT ON
		DECLARE c CURSOR STATIC SCROLL FOR SELECT id FROM sale ORDER BY id; OPEN c
		DECLARE @a INT, @b INT, @c INT, @d INT, @e INT
		FETCH LAST FROM c INTO @a; FETCH ABSOLUTE 9000 FROM c INTO @b; FETCH FIRST FROM c INTO @c; FETCH ABSOLUTE 5000 FROM c INTO @d; FETCH PRIOR FROM c INTO @e
		CLOSE c; DEALLOCATE c; SELECT @a, @b, @c, @d, @e`), "9999|8999|0|4999|4998")
}
