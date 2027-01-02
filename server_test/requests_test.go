package server

import (
	"context"
	"database/sql"
	"net"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// oneAtATime is a server where one request at a time may have more than a little memory: 1 MB.
func oneAtATime(t *testing.T, args ...string) (*server, *sql.DB) {
	t.Helper()
	s, db := freshTDS(t, append([]string{"--memory", "64", "--requests", "1", "--request-memory", "1"}, args...)...)
	fillSales(t, db, 20000)
	return s, db
}

// fillSales makes a table with this many rows, a multiple of 1000.
func fillSales(t *testing.T, db execer, n int) {
	t.Helper()
	tdsDo(t, db, "CREATE TABLE sale (id INT PRIMARY KEY, item INT, qty INT, note VARCHAR(40))")
	for i := 0; i < n; i += 5000 {
		tdsDo(t, db, "WITH d AS (SELECT 0 AS n UNION ALL SELECT n + 1 FROM d WHERE n < 9), l AS (SELECT a.n + 10 * b.n + 100 * c.n + 1000 * e.n + @p1 AS n FROM d a, d b, d c, d e WHERE e.n < 5) INSERT INTO sale SELECT n, n * 7 % 50021, n % 100, CONCAT('the note of sale ', n * 13 % 99991) FROM l WHERE n < @p2", i, n)
	}
}

// Needs its budget from the beginning, and never ends by itself in the time of a test.
const endless = "SELECT COUNT(*) FROM (SELECT TOP 900000000 a.note, b.id FROM sale a CROSS JOIN sale b CROSS JOIN sale c ORDER BY b.id DESC, a.note) q"

// Needs its budget too, and ends soon.
const sorted = "SELECT COUNT(*) FROM (SELECT TOP 20000 note FROM sale ORDER BY note DESC) q"

// background runs something and gives its error when it ends, or stops it at the end of the test.
func background(t *testing.T, db execer, q string) (<-chan error, context.CancelFunc) {
	stopped, cancel := context.WithCancel(ctx)
	t.Cleanup(cancel)
	done := make(chan error, 1)
	go func() { _, err := db.ExecContext(stopped, q); done <- err }()
	return done, cancel
}

// waits until sys_requests has this many that wait for that.
func waiting(t *testing.T, db querier, what string, n int) {
	t.Helper()
	got := ""
	for range 200 {
		if got = ask(t, db, "SELECT COUNT(*) FROM sys_requests WHERE state = 'waiting' AND waits_for = @p1", what); got == strconv.Itoa(n) {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("%s wait for %s, and not %d", got, what, n)
}

// holding waits until a request has its budget, as its files say.
func holding(t *testing.T, db querier) {
	t.Helper()
	for range 200 {
		if ask(t, db, "SELECT COUNT(*) FROM sys_requests WHERE state = 'running' AND files > 0") != "0" {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("no request has files")
}

func soon(t *testing.T, done <-chan error, what string) error {
	t.Helper()
	select {
	case err := <-done:
		return err
	case <-time.After(10 * time.Second):
		t.Fatalf("%s did not end", what)
		return nil
	}
}

func TestRequestsWaitInLine(t *testing.T) {
	_, db := oneAtATime(t)
	first, stop := background(t, db, endless)
	holding(t, db)
	second, leave := background(t, db, sorted)
	waiting(t, db, "memory", 1)
	third, _ := background(t, db, sorted)
	waiting(t, db, "memory", 2)
	// The short ones do not wait for it.
	for i := range 200 {
		tdsIs(t, ask(t, db, "SELECT item FROM sale WHERE id = @p1", i), strconv.Itoa(i*7))
	}
	tdsDo(t, db, "UPDATE sale SET qty = qty WHERE id = 7")
	// A cancel takes it out at once.
	leave()
	if err := soon(t, second, "the one that was cancelled"); err == nil {
		t.Error("it was not cancelled")
	}
	waiting(t, db, "memory", 1)
	stop()
	if err := soon(t, first, "the first one"); err == nil {
		t.Error("the first one was not cancelled")
	}
	if err := soon(t, third, "the last one"); err != nil {
		t.Errorf("the last one: %v", err)
	}
	waiting(t, db, "memory", 0)
}

// A client that vanishes while it waits leaves the line.
func TestRequestOfAClientThatLeft(t *testing.T) {
	s, db := oneAtATime(t)
	_, stop := background(t, db, endless)
	holding(t, db)
	c, err := net.Dial("tcp", s.addr)
	if err != nil {
		t.Fatal(err)
	}
	tdsHello(t, c)
	if _, err := c.Write(tdsBatch(sorted)); err != nil {
		t.Fatal(err)
	}
	waiting(t, db, "memory", 1)
	c.Close()
	waiting(t, db, "memory", 0)
	stop()
}

// Who has the slot waits for a row of a transaction that needs memory too. Neither stops the other.
func TestRequestsAndLocks(t *testing.T) {
	_, db := oneAtATime(t)
	tx, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	tdsDo(t, tx, "UPDATE sale SET qty = 1000 WHERE id = 19999")
	// It needs memory for what it is going to change before it gets to that row.
	change, _ := background(t, db, "UPDATE s SET qty = qty + 1 FROM sale s JOIN (SELECT TOP 20000 id, note FROM sale ORDER BY note DESC) q ON q.id = s.id WHERE s.id >= 19000")
	waiting(t, db, "lock", 1)
	// While it waits others use the slot, and the transaction that it waits for needs none.
	tdsIs(t, ask(t, db, sorted), "20000")
	_, stop := background(t, db, endless)
	holding(t, db)
	tdsIs(t, ask(t, tx, sorted), "20000")
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if err := soon(t, change, "the change"); err != nil {
		t.Error(err)
	}
	stop()
	tdsIs(t, ask(t, db, "SELECT qty FROM sale WHERE id = 19999"), "1001")
}

func TestTimeOfARequest(t *testing.T) {
	_, db := oneAtATime(t, "--request-seconds", "1")
	c, err := db.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	// It ends with its transaction, and a CATCH does not go on.
	tdsDo(t, c, "BEGIN TRANSACTION; UPDATE sale SET qty = 1000 WHERE id = 1")
	tdsRefused(t, c, 8649, "BEGIN TRY "+endless+" END TRY BEGIN CATCH UPDATE sale SET qty = 2000 WHERE id = 2; COMMIT END CATCH")
	tdsIs(t, ask(t, c, "SELECT @@TRANCOUNT"), "0")
	tdsIs(t, ask(t, db, "SELECT COUNT(*) FROM sale WHERE qty >= 1000"), "0")
	tdsRefused(t, c, 8649, "WHILE 1 = 1 SELECT @@TRANCOUNT")
	// One connection can have another limit, also from the middle of a request.
	first, stop := background(t, db, "SET QUERY_GOVERNOR_COST_LIMIT 0; "+endless)
	holding(t, db)
	start := time.Now()
	tdsRefused(t, c, 8645, sorted)
	if took := time.Since(start); took < 900*time.Millisecond || took > 5*time.Second {
		t.Errorf("it waited %v", took)
	}
	select {
	case err := <-first:
		t.Errorf("without a limit it ended: %v", err)
	default:
	}
	stop()
	soon(t, first, "the one without a limit")
	tdsIs(t, ask(t, c, sorted), "20000")
}

func TestRequestsThatDoNotFit(t *testing.T) {
	for _, args := range [][]string{{"--memory", "64", "--requests", "40"}, {"--memory", "63"}, {"--request-memory", "0"}, {"--memory", "1024", "--request-memory", "900"}, {"--requests", "x"}} {
		out, err := exec.Command("../firecrest", append([]string{t.TempDir()}, args...)...).CombinedOutput()
		if err == nil || !strings.Contains(string(out), "--") {
			t.Errorf("%v: %v %s", args, err, out)
		}
	}
}

// inMemory is what the process has in memory now, and the most that it had, in bytes.
func inMemory(t *testing.T, s *server) (now, most int) {
	t.Helper()
	pid := strconv.Itoa(s.cmd.Process.Pid)
	if out, err := exec.Command("vmmap", "-summary", pid).Output(); err == nil {
		// What the system shares between programs is not of this one.
		got := regexp.MustCompile(`Physical footprint[^:]*:\s*([\d.]+)([KMG])`).FindAllStringSubmatch(string(out), -1)
		if len(got) == 2 {
			size := func(m []string) int {
				n, _ := strconv.ParseFloat(m[1], 64)
				return int(n * float64(map[string]int{"K": 1 << 10, "M": 1 << 20, "G": 1 << 30}[m[2]]))
			}
			return size(got[0]), size(got[1])
		}
	}
	out, err := exec.Command("sh", "-c", "grep -E 'VmRSS|VmHWM' /proc/"+pid+"/status").Output()
	got := regexp.MustCompile(`(\w+):\s*(\d+) kB`).FindAllStringSubmatch(string(out), -1)
	if err != nil || len(got) != 2 {
		t.Skip("this machine does not say how much memory a process has")
	}
	most, _ = strconv.Atoi(got[0][2])
	now, _ = strconv.Atoi(got[1][2])
	return now << 10, most << 10
}

// As many clients as there can be that need more than a little, at once, and few slots: all of them get what one alone
// gets with enough memory, or are told that the time ended, and the process stays in its limit. Then it dies in
// the middle, and leaves no files.
func TestHeavyRequestsOfManyClients(t *testing.T) {
	const limit, clients = 256, 95
	s, db := freshTDS(t, "--memory", strconv.Itoa(limit), "--requests", "4")
	_, other := freshTDS(t, "--memory", "4096", "--request-memory", "256", "--requests", "4")
	fillSales(t, db, 50000)
	fillSales(t, other, 50000)
	db.SetMaxOpenConns(clients + 5)
	db.SetMaxIdleConns(clients + 5)
	heavy := []string{
		"SELECT CONCAT(COUNT(*), ' ', SUM(a.qty), ' ', MAX(b.note)) FROM sale a JOIN sale b ON b.item = a.item",
		"SELECT CONCAT(COUNT(*), ' ', SUM(n), ' ', MAX(m)) FROM (SELECT note, COUNT(*) AS n, MAX(item) AS m FROM sale GROUP BY note) q",
		"SELECT COUNT(*) FROM (SELECT DISTINCT note, item FROM sale) q",
		"SELECT CONCAT(COUNT(*), ' ', SUM(n), ' ', SUM(q)) FROM (SELECT LEAD(qty, 5, 0) OVER (ORDER BY note) AS n, SUM(qty) OVER (PARTITION BY item) AS q FROM sale) q",
		"SELECT COUNT(*) FROM sale WHERE note NOT IN (SELECT CONCAT(note, 'x') FROM sale WHERE id % 3 > 0)",
		"CREATE TABLE #s (id INT PRIMARY KEY, note VARCHAR(40)); INSERT INTO #s SELECT id, note FROM sale; UPDATE #s SET note = CONCAT(note, '!') WHERE id % 2 = 0; SELECT CONCAT(COUNT(DISTINCT note), ' ', MIN(note)) FROM #s; DROP TABLE #s",
	}
	want := []string{}
	for _, q := range heavy {
		want = append(want, ask(t, other, q))
	}
	before, _ := inMemory(t, s)
	var wait sync.WaitGroup
	began := time.Now()
	for c := range clients {
		wait.Go(func() {
			k := c % len(heavy)
			if got, err := tryAsk(db, heavy[k]); (err != nil || got != want[k]) && number(err) != 8645 {
				t.Errorf("%s: %q and not %q, %v", heavy[k], got, want[k], err)
			}
		})
	}
	wait.Wait()
	_, most := inMemory(t, s)
	t.Logf("in %v; the process had %d MB and %d at most, of %d; the requests %d MB of %d, and %d in files", time.Since(began), before>>20, most>>20, limit, used(t, db, "requests_most")>>20, used(t, db, "requests_limit")>>20, used(t, db, "files_most")>>20)
	if most > limit<<20 {
		t.Errorf("the process had %d MB in memory, with a limit of %d", most>>20, limit)
	}
	givenBack(t, db, "all of them")
	for c := range 8 {
		go tryAsk(db, heavy[c%len(heavy)])
	}
	for used(t, db, "files") == 0 {
	}
	s.kill()
	again := start(t, s.folder)
	if left, _ := filepath.Glob(filepath.Join(s.folder, "*.temporary-*")); len(left) > 0 {
		t.Errorf("it left %v", left)
	}
	again.kill()
}
