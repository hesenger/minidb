package server

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// Texts are in an index in the order of ORDER BY since version 3 of the index file. These begin with
// folders, clusters and backups of a program that had them by the code of each character.

var halves = []string{"Ana", "ana", "ANA", "Águeda", "agueda", "Érica", "erica", "José", "jose", "Jose", "zélia", "Zelia", "ß", "ж", ""}

func someName(i int) string {
	n := halves[i*7%len(halves)] + " " + halves[i*i%len(halves)]
	switch i % 50 {
	case 1:
		// Longer than a key, and different only after what is kept of it.
		return strings.Repeat("Ã", 700) + fmt.Sprint(i*7919%1000) + n
	case 2:
		return n + "  "
	}
	return n + fmt.Sprint(i%90)
}

// textRows adds rows with texts, all in one statement.
func textRows(t *testing.T, s *server, from, to int) {
	t.Helper()
	rows := make([]string, 0, to-from)
	for i := from; i < to; i++ {
		rows = append(rows, fmt.Sprintf("(%d, '%s', 'C%d', %d)", i, someName(i), i, i%10))
	}
	exec1(t, s, "main", "INSERT INTO item (id, name, code, qty) VALUES "+strings.Join(rows, ", "))
}

func textTable(t *testing.T, s *server) {
	t.Helper()
	exec1(t, s, "main", "CREATE TABLE item (id INT PRIMARY KEY, name TEXT, code VARCHAR(20), qty INT)", "CREATE INDEX by_name ON item (name, id)",
		"CREATE UNIQUE INDEX by_code ON item (code DESC)", "CREATE INDEX few ON item (qty, name DESC)")
}

// inOrder compares what the indexes answer with what there is without them.
func inOrder(t *testing.T, s *server) {
	t.Helper()
	sound(t, s, "main")
	c := s.on(t, "main")
	for _, of := range []string{
		"id FROM %s ORDER BY name, id OFFSET 0 ROWS FETCH NEXT 200 ROWS ONLY", "id FROM %s ORDER BY name DESC, id DESC OFFSET 100 ROWS FETCH NEXT 50 ROWS ONLY", "id FROM %s WHERE qty = 8 ORDER BY name DESC, id OFFSET 0 ROWS FETCH NEXT 90 ROWS ONLY",
		"id FROM %s WHERE name LIKE 'agueda e%%' ORDER BY id", "id FROM %s WHERE name > 'zelia' AND name <= 'Zélia José' ORDER BY id", "MIN(name), MAX(name), COUNT(*) FROM %s", "RTRIM(MIN(code)), RTRIM(MAX(code)) FROM %s WHERE code > 'c5'",
		"id FROM %s WHERE name = '" + someName(77) + "' ORDER BY id", "COUNT(*) FROM %s WHERE code IN ('C17', 'c18', 'C19')",
	} {
		// No index serves a table worked out.
		with, without := values(t, c, "SELECT "+fmt.Sprintf(of, "item")), values(t, c, "SELECT "+fmt.Sprintf(of, "(SELECT DISTINCT * FROM item) q"))
		if with != without || with == "" {
			t.Errorf("%s: %q and without indexes %q", of, with, without)
		}
	}
	if plan := values(t, c, "EXPLAIN SELECT TOP 20 id FROM item ORDER BY name, id"); !strings.Contains(plan, "by_name, about 20 rows, in order") {
		t.Error(plan)
	}
}

// Killed again and again while it makes the indexes again, which is when it opens the folder.
func TestTextIndexesMadeAgain(t *testing.T) {
	old := before(t)
	folder := t.TempDir()
	s := startWith(t, old, folder)
	textTable(t, s)
	for i := range 20 {
		textRows(t, s, i*1000, i*1000+1000)
	}
	s.kill()
	file := filepath.Join(folder, "main.idx")
	past, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	moments := map[string]int{}
	for i := range 16 {
		os.WriteFile(file, past, 0o600)
		cmd := exec.Command("../firecrest", folder, "0")
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		time.Sleep(time.Duration(i*8) * time.Millisecond)
		cmd.Process.Kill()
		cmd.Wait()
		now, _ := os.ReadFile(file)
		if bytes.Equal(now, past) {
			moments["before"]++
		} else if len(now) < 12 || now[8] != 3 {
			moments["in the middle"]++
		} else {
			moments["after"]++
		}
		s = start(t, folder)
		inOrder(t, s)
		s.kill()
	}
	t.Logf("killed %v", moments)
	if !strings.Contains(events(t, folder), "it is of another version") {
		t.Error(events(t, folder))
	}
	made := strings.Count(events(t, folder), "indexes made again")
	s = start(t, folder)
	textRows(t, s, 20000, 20500)
	exec1(t, s, "main", "UPDATE item SET name = 'Zoé' WHERE id < 30", "DELETE FROM item WHERE id BETWEEN 400 AND 900")
	s.kill()
	s = start(t, folder)
	inOrder(t, s)
	if got := strings.Count(events(t, folder), "indexes made again"); got != made {
		t.Errorf("made again %d times without a reason", got-made)
	}
}

// Each node has its own index file, so one with the new order follows one with the old one, and the other way around.
func TestTextIndexesAcrossVersions(t *testing.T) {
	old := before(t)
	a, b := oldPair(t, old)
	textTable(t, a)
	textRows(t, a, 0, 3000)
	inSync(t, a)
	b.kill()
	textRows(t, a, 3000, 4000)
	b = restart(t, b)
	inSync(t, a)
	textRows(t, a, 4000, 5000)
	exec1(t, a, "main", "UPDATE item SET name = 'Zoé' WHERE id < 30", "DELETE FROM item WHERE id BETWEEN 400 AND 900")
	a.kill()
	a = restart(t, a)
	inSync(t, a)
	textRows(t, a, 5000, 6000)
	inOrder(t, a)
	a.kill()
	b.kill()
	for _, s := range []*server{a, b} {
		one := alone(t, s.folder)
		inOrder(t, one)
		if got := values(t, one.on(t, "main"), "SELECT COUNT(*) FROM item"); got != "5499" {
			t.Errorf("%s rows in %s", got, s.folder)
		}
	}
}

func TestTextIndexesOfABackup(t *testing.T) {
	old := before(t)
	a := startWith(t, old, t.TempDir())
	textTable(t, a)
	textRows(t, a, 0, 2000)
	place := filepath.Join(t.TempDir(), "backups")
	out, err := exec.Command(old, a.folder, "--backup", place).CombinedOutput()
	m := keyLine.FindStringSubmatch(string(out))
	if err != nil || m == nil {
		t.Skipf("the program in FIRECREST_BEFORE makes no backups: %s", out)
	}
	setting(t, a.folder, "every", "1")
	backedUp(t, a)
	textRows(t, a, 2000, 3000)
	backedUp(t, a)
	a.kill()
	s := start(t, restore(t, keysOf(t, m[1]), place))
	inOrder(t, s)
	if got := values(t, s.on(t, "main"), "SELECT COUNT(*) FROM item"); got != "3000" {
		t.Error(got)
	}
}
