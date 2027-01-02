package server

import (
	"context"
	"database/sql"
	"strings"
	"testing"
	"time"
)

// spills are the warnings of the requests that did not fit in memory, and have this in them.
func spills(t *testing.T, db querier, with string) []string {
	t.Helper()
	rows, err := db.QueryContext(ctx, "SELECT why FROM sys_events WHERE what = 'memory was not enough' AND CHARINDEX(@p1, why) > 0", with)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			t.Fatal(err)
		}
		out = append(out, s)
	}
	return out
}

func oneSpill(t *testing.T, db querier, with string, parts ...string) string {
	t.Helper()
	all := spills(t, db, with)
	if len(all) != 1 {
		t.Fatalf("%d warnings with %q: %q", len(all), with, spills(t, db, ""))
	}
	for _, p := range parts {
		if !strings.Contains(all[0], p) {
			t.Errorf("%q is not in %q", p, all[0])
		}
	}
	return all[0]
}

// A request that had to use the disk gives one warning, however it ends and whatever is in it, and no
// value of it is there. One that did not gives none.
func TestSpilledRequestsAreTold(t *testing.T) {
	_, db := oneAtATime(t)
	before := len(spills(t, db, ""))
	counted := used(t, db, "spilled_requests")
	ask(t, db, "SELECT COUNT(*) FROM sale WHERE note <> 'nothing' AND qty < 50")
	ask(t, db, "SELECT COUNT(*) FROM (SELECT TOP 50 note FROM sale ORDER BY note) q")
	if n := len(spills(t, db, "")); n != before || used(t, db, "spilled_requests") != counted {
		t.Fatalf("%d warnings for requests that fit", n-before)
	}

	// Two operations of one statement, next to another one that fits.
	ask(t, db, "DECLARE @a INT = (SELECT COUNT(*) FROM sale WHERE id < 3); SELECT COUNT(*) FROM (SELECT TOP 20000 note, COUNT(*) AS n FROM sale WHERE note <> 'zebra' AND note <> @p1 AND id <> 987654 GROUP BY note ORDER BY note DESC) q", "walrus")
	w := oneSpill(t, db, "AS n FROM sale", "GROUP BY", "ORDER BY", "of 1.0 MB", "database x", "see --request-memory", "WHERE note <> ? AND note <> ? AND id <> ?")
	for _, value := range []string{"zebra", "walrus", "987654", "times", "--memory"} {
		if strings.Contains(w, value) {
			t.Errorf("%q is in %q", value, w)
		}
	}
	if n := used(t, db, "spilled_requests") - counted; n != 1 || used(t, db, "spilled_bytes") == 0 {
		t.Errorf("%d requests were counted", n)
	}

	for range 4 {
		ask(t, db, "SELECT COUNT(*) FROM (SELECT TOP 20000 note AS again FROM sale ORDER BY note) q")
	}
	oneSpill(t, db, "AS again", "4 times in a minute")

	// It fails after the sort, or its client stops it, or it takes too long.
	tdsRefused(t, db, 8134, "SELECT note AS fails, 1 / (id - id) AS x FROM (SELECT TOP 20000 note, id FROM sale ORDER BY note DESC) q")
	oneSpill(t, db, "AS fails", "ORDER BY")
	done, cancel := background(t, db, strings.Replace(endless, "q", "stopped", 1))
	holding(t, db)
	cancel()
	<-done
	for i := 0; i < 100 && len(spills(t, db, ") stopped")) == 0; i++ {
		time.Sleep(20 * time.Millisecond)
	}
	oneSpill(t, db, ") stopped", "ORDER BY")
	tdsRefused(t, db, 8649, "SET QUERY_GOVERNOR_COST_LIMIT 1; "+strings.Replace(endless, "q", "slow", 1))
	oneSpill(t, db, ") slow", "ORDER BY")

	tdsDo(t, db, "CREATE PROCEDURE many AS BEGIN SELECT id, note INTO #kept FROM sale; SELECT COUNT(*) FROM #kept END")
	tdsDo(t, db, "EXEC many")
	oneSpill(t, db, "INTO #kept", "#temp", "procedure many", "see --request-memory")
	tdsDo(t, db, "SELECT a.id INTO joined FROM sale a JOIN sale b ON b.note = a.note AND b.qty = a.qty")
	oneSpill(t, db, "INTO joined", "JOIN")
}

// When others have all the memory there is for who cannot wait, the remedy is another one.
func TestSpillsWhenTheServerIsShort(t *testing.T) {
	_, db := oneAtATime(t)
	var all []<-chan error
	stop := []context.CancelFunc{}
	for i := range 14 {
		tx, err := db.BeginTx(ctx, &sql.TxOptions{})
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		tdsDo(t, tx, "UPDATE sale SET qty = 1 WHERE id = @p1", i)
		done, cancel := background(t, tx, endless)
		all, stop = append(all, done), append(stop, cancel)
	}
	time.Sleep(2 * time.Second)
	for _, f := range stop {
		f()
	}
	for _, done := range all {
		<-done
	}
	time.Sleep(200 * time.Millisecond)
	if len(spills(t, db, "the whole server was short")) == 0 {
		t.Errorf("no one was short: %q", spills(t, db, ""))
	}
}
