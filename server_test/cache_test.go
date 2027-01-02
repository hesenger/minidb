package server

import (
	"fmt"
	"strconv"
	"strings"
	"testing"
)

// cacheOf is what sys_cache says of this database.
func cacheOf(t *testing.T, db querier, what string) int {
	t.Helper()
	n, err := strconv.Atoi(ask(t, db, "SELECT "+what+" FROM sys_cache WHERE [database] = DB_NAME()"))
	if err != nil {
		t.Fatal(err)
	}
	return n
}

// The pages that are used again and again stay when a table larger than the cache is read, and a table that
// fits is soon all in memory, also when the cache was full of other pages.
func TestAScanLeavesTheUsedPages(t *testing.T) {
	_, db := freshTDS(t, "--memory", "64")
	for name, rows := range map[string]int{"used": 16000, "large": 160000, "small": 16000} {
		tdsDo(t, db, "CREATE TABLE "+name+" (id INT PRIMARY KEY, note VARCHAR(300))")
		for i := 0; i < rows; i += 1000 {
			lines := []string{}
			for j := range 1000 {
				lines = append(lines, fmt.Sprintf("(%d, '%0200d')", i+j, i+j))
			}
			tdsDo(t, db, "INSERT INTO "+name+" VALUES "+strings.Join(lines, ", "))
		}
	}
	loads := func(what string) int {
		before := cacheOf(t, db, "disk_reads")
		tdsDo(t, db, what)
		return cacheOf(t, db, "disk_reads") - before
	}
	// Each page many times, in no order.
	search := "DECLARE @i INT = 0, @n VARCHAR(300); WHILE @i < 20000 BEGIN SELECT @n = note FROM used WHERE id = @i * 7919 % 16000; SET @i = @i + 1 END"
	scan := "SELECT COUNT(*) FROM large WHERE note > ''"
	loads(search)
	loads(search)
	if n := loads(search); n > 20 {
		t.Errorf("the searches read %d pages again", n)
	}
	pages := loads(scan)
	if n := loads(search); pages < 5000 || n > 100 {
		t.Errorf("after a scan of %d pages the searches read %d again", pages, n)
	}
	some := "SELECT COUNT(*) FROM small WHERE note > ''"
	times := []int{}
	for range 6 {
		times = append(times, loads(some))
	}
	if times[0] < 100 || times[5] > 10 {
		t.Errorf("the scans of the small table read %v pages", times)
	}
	if n := cacheOf(t, db, "bytes"); n != cacheOf(t, db, "pages")*4096 || n > 9<<20 {
		t.Errorf("the pages have %d bytes", n)
	}
	tdsDo(t, db, "INSERT INTO used VALUES (-1, 'new')")
	if n := cacheOf(t, db, "unsaved_pages"); n < 1 {
		t.Errorf("%d pages wait to be saved", n)
	}
}
