package server

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"math/rand/v2"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

func restoring(k keys, folder, place string, args ...string) *exec.Cmd {
	c := exec.Command("../firecrest", append([]string{folder, "--restore", place}, args...)...)
	c.Env = append(os.Environ(), "FIRECREST_BACKUP_KEY="+k.text)
	return c
}

// restore brings a backup back into a new folder.
func restore(t *testing.T, k keys, place string, args ...string) string {
	t.Helper()
	folder := filepath.Join(t.TempDir(), "restored")
	if out, err := restoring(k, folder, place, args...).CombinedOutput(); err != nil {
		t.Fatalf("no restore: %v %s", err, out)
	}
	if got := names(t, folder); strings.Contains(strings.Join(got, " "), "restore") {
		t.Errorf("it left %v", got)
	}
	return folder
}

// refused is a restore that must fail for this reason, and leave nothing that a server opens.
func refused(t *testing.T, why string, k keys, place string, args ...string) string {
	t.Helper()
	folder := filepath.Join(t.TempDir(), "restored")
	out, err := restoring(k, folder, place, args...).CombinedOutput()
	if err == nil || !strings.Contains(string(out), why) {
		t.Errorf("not refused because of %q: %v %s", why, err, out)
	}
	if got := names(t, folder); len(got) > 1 || len(got) == 1 && got[0] != "restore" {
		t.Errorf("it left %v", got)
	}
	return string(out)
}

// wasDone is whether a restore that was killed had nothing more to do than to say so.
func wasDone(folder string) bool {
	_, err := os.Stat(filepath.Join(folder, "restore"))
	b, _ := os.ReadFile(filepath.Join(folder, "events.txt"))
	return os.IsNotExist(err) && strings.Contains(string(b), "\trestored\t")
}

// sameFiles fails unless the databases of two folders are the same byte by byte, except for the log that they
// go with.
func sameFiles(t *testing.T, a, b string) {
	t.Helper()
	dbs := func(folder string) (out []string) {
		for _, n := range names(t, folder) {
			if strings.HasSuffix(n, ".db") {
				out = append(out, n)
			}
		}
		return out
	}
	if !slices.Equal(dbs(a), dbs(b)) {
		t.Errorf("they do not have the same databases: %v and %v", names(t, a), names(t, b))
	}
	for _, n := range dbs(a) {
		x, _ := os.ReadFile(filepath.Join(a, n))
		y, _ := os.ReadFile(filepath.Join(b, n))
		if len(x) < 4096 || len(y) < 4096 {
			t.Errorf("%s has %d and %d bytes", n, len(x), len(y))
			continue
		}
		last := func(page []byte) uint64 { return binary.LittleEndian.Uint64(page[48:]) }
		pages, other := int(binary.LittleEndian.Uint32(x[44:])), int(binary.LittleEndian.Uint32(y[44:]))
		if pages != other || last(x) != last(y) {
			t.Errorf("%s has %d pages at commit %d, and %d at commit %d", n, pages, last(x), other, last(y))
			continue
		}
		wrong := 0
		for at := 4096; at < pages*4096; at += 4096 {
			if p, q := x[at:at+4096], y[at:at+4096]; !bytes.Equal(p, q) {
				if wrong++; wrong < 5 {
					t.Errorf("page %d of %s is not the same: kinds %d and %d, commits %d and %d", at/4096, n, p[24], q[24], binary.LittleEndian.Uint64(p[4:]), binary.LittleEndian.Uint64(q[4:]))
				}
			}
		}
		if wrong > 0 {
			t.Errorf("%s: %d of %d pages are not the same", n, wrong, pages)
		}
	}
}

// A full backup and the log until the next one give the next one, byte by byte.
func TestRestoreGivesTheNextFull(t *testing.T) {
	t.Parallel()
	a := worn(t)
	place, k := backUp(t, a.folder)
	backedUp(t, a)
	other := start(t, t.TempDir())
	exec1(t, other, "main", "CREATE TABLE o (id INT PRIMARY KEY)", "INSERT INTO o VALUES (77)")
	other.kill()
	exec1(t, a, "main", "CREATE DATABASE gone", "DROP DATABASE gone", "CREATE DATABASE later", "CREATE DATABASE copied FROM '"+filepath.Join(other.folder, "main.db")+"'")
	exec1(t, a, "later", "CREATE TABLE l (id INT PRIMARY KEY, x TEXT)", "CREATE INDEX lx ON l (x)")
	for i := range 300 {
		exec1(t, a, "later", fmt.Sprintf("INSERT INTO l VALUES (%d, '%s')", i, strings.Repeat("z", rand.IntN(3000))))
		exec1(t, a, "x", fmt.Sprintf("UPDATE t SET v = %d WHERE id = %d", i, i%50))
		if i%3 == 0 {
			exec1(t, a, "later", fmt.Sprintf("DELETE FROM l WHERE id = %d", i/2))
		}
	}
	exec1(t, a, "copied", "INSERT INTO o VALUES (78)")
	backedUp(t, a)
	want := sums(t, a)

	// Another place begins with a full backup of now.
	second := place + "2"
	if out, err := command(a.folder, "--backup", place, "--backup", second); err != nil {
		t.Fatal(out)
	}
	for end := time.Now().Add(30 * time.Second); len(names(t, second)) < 2 || len(names(t, filepath.Join(second, histories(t, second)[0], "full"))) == 0; time.Sleep(100 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatal(events(t, a.folder))
		}
	}
	a.kill()
	from := restore(t, k, place)
	next := k.restored(t, second, histories(t, second)[0], -1)
	sameFiles(t, next, from)
	sameFiles(t, next, restore(t, k, second))

	// It is a server alone, which makes its own history.
	s := start(t, from)
	if got := sums(t, s); got != want {
		t.Errorf("%s and not %s", got, want)
	}
	if got := values(t, s.on(t, "copied"), "SELECT id FROM o ORDER BY id"); got != "77;78" {
		t.Error(got)
	}
	alerts(t, s.on(t, "main"), "backup")
	happened(t, from, "\trestored\t")
	if !regexp.MustCompile(`\tindexes made again\tx: .*, in \d+ ms\n`).MatchString(events(t, from)) {
		t.Errorf("nothing about the indexes:\n%s", events(t, from))
	}
	before := histories(t, place)
	if out, err := exec.Command("../firecrest", from, "--backup", place, "--key-file", keyFile(t, k)).CombinedOutput(); err != nil {
		t.Fatalf("%s", out)
	}
	setting(t, from, "every", "1")
	exec1(t, s, "copied", "INSERT INTO o VALUES (79)")
	backedUp(t, s)
	if got := histories(t, place); len(before) != 1 || len(got) != 2 {
		t.Errorf("histories: %v and %v", before, got)
	}
}

// Two nodes may send the same entries in pieces that do not end at the same ones, and a full backup
// ends where only one of them cut. The piece of the other goes on from there, when it has the same
// past.
func TestRestoreWithPiecesThatOverlap(t *testing.T) {
	t.Parallel()
	a := start(t, t.TempDir())
	exec1(t, a, "main", "CREATE TABLE t (id INT PRIMARY KEY)")
	place, k := backUp(t, a.folder)
	backedUp(t, a)
	a.kill()
	h := histories(t, place)[0]
	old, had := copyFolder(t, a.folder), copyFolder(t, place)
	insert := func(s *server, from int) {
		for i := range 5 {
			exec1(t, s, "main", fmt.Sprintf("INSERT INTO t VALUES (%d)", from+i))
		}
	}
	a = start(t, a.folder)
	insert(a, 10)
	anotherFull(t, a)
	a.kill()
	mine := copyFolder(t, a.folder)
	os.Remove(filepath.Join(mine, "backup-state-0.txt"))
	b, err := os.ReadFile(filepath.Join(old, "backup-state-0.txt"))
	if err != nil {
		t.Fatal(err)
	}
	os.WriteFile(filepath.Join(mine, "backup-state-0.txt"), b, 0o600)
	// Each goes on from the first piece, with the place as it was then, and sends one larger piece.
	another := func(folder string) string {
		t.Helper()
		to := filepath.Join(filepath.Dir(copyFolder(t, had)), "copy")
		if out, err := command(folder, "--backup", "off"); err != nil {
			t.Fatal(out)
		}
		s := start(t, folder)
		insert(s, 20)
		insert(s, 30)
		s.kill()
		// The place has the same name for the server, or it would begin again.
		os.Rename(place, place+".away")
		if err := os.Rename(to, place); err != nil {
			t.Fatal(err)
		}
		if out, err := command(folder, "--backup", place); err != nil {
			t.Fatal(out)
		}
		s = start(t, folder)
		backedUp(t, s)
		s.kill()
		os.Rename(place, to)
		os.Rename(place+".away", place)
		if got := histories(t, to); len(got) != 1 || got[0] != h {
			t.Fatalf("histories: %v\n%s", got, events(t, folder))
		}
		// With what the first one wrote.
		both := copyFolder(t, place)
		exec.Command("cp", "-Rn", to+"/", both+"/").Run()
		return both
	}
	check := func(both, want string) {
		t.Helper()
		s := start(t, restore(t, k, both))
		if got := values(t, s.on(t, "main"), "SELECT COUNT(*), MAX(id) FROM t"); got != want {
			t.Errorf("it has %q and not %q: %v", got, want, names(t, filepath.Join(both, h, "log")))
		}
		s.kill()
	}
	same := another(mine)
	check(same, "15 34")
	check(another(old), "5 14")
	check(place, "5 14")
	// The one that goes on is the last, and when it is damaged the end is not taken for the end.
	all := names(t, filepath.Join(same, h, "log"))
	for _, n := range all {
		if _, err := os.Stat(filepath.Join(place, h, "log", n)); err != nil {
			os.WriteFile(filepath.Join(same, h, "log", n), []byte("damaged"), 0o644)
		}
	}
	refused(t, "are missing in "+h, k, same)
}

func keyFile(t *testing.T, k keys) string {
	t.Helper()
	file := filepath.Join(t.TempDir(), "key")
	if err := os.WriteFile(file, []byte(k.text+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return file
}

// At a moment there is every commit until then, and none after it.
func TestRestoreUntil(t *testing.T) {
	t.Parallel()
	a := start(t, t.TempDir())
	exec1(t, a, "main", "CREATE TABLE t (id INT PRIMARY KEY)")
	place, k := backUp(t, a.folder)
	backedUp(t, a)
	first := 0
	fmt.Sscan(values(t, a.on(t, "main"), "SELECT entry FROM sys_backups"), &first)
	for i := range 40 {
		exec1(t, a, "main", fmt.Sprintf("INSERT INTO t VALUES (%d)", i+1))
		if i%4 == 0 {
			time.Sleep(3 * time.Millisecond)
		}
	}
	backedUp(t, a)
	a.kill()
	h := histories(t, place)[0]
	log := k.logOf(t, place, h, uint64(first+1))
	if len(log) != 40 {
		t.Fatalf("%d entries", len(log))
	}
	at := func(ms uint64) string { return time.UnixMilli(int64(ms)).UTC().Format("2006-01-02 15:04:05.000") }
	for _, i := range []int{0, 7, 8, 20, 21, 39} {
		for _, less := range []uint64{0, 1} {
			until := log[i].time - less
			want := 0
			for _, r := range log {
				if r.time <= until {
					want++
				}
			}
			s := start(t, restore(t, k, place, "--until", at(until)))
			if got := one(t, s.on(t, "main"), "SELECT COUNT(*) FROM t"); got != want {
				t.Errorf("until %s there are %d rows, and not %d", at(until), got, want)
			}
			s.kill()
		}
	}
	refused(t, "no full backup before", k, place, "--until", "2001-01-01 00:00:00")
	refused(t, "is not a moment", k, place, "--until", "yesterday")
}

// What is damaged or missing stops a restore, which says until when it can go.
func TestRestoreOfADamagedBackup(t *testing.T) {
	t.Parallel()
	a := start(t, t.TempDir())
	exec1(t, a, "main", "CREATE TABLE t (id INT PRIMARY KEY, x TEXT)")
	place, k := backUp(t, a.folder)
	backedUp(t, a)
	for i := range 4 {
		exec1(t, a, "main", fmt.Sprintf("INSERT INTO t VALUES (%d, '')", i))
		backedUp(t, a)
	}
	a.kill()
	h := histories(t, place)[0]
	log := names(t, filepath.Join(place, h, "log"))
	if len(log) < 5 {
		t.Fatal(log)
	}
	n := len(log)
	harm := func(what, file, why string, do func(path string)) string {
		t.Helper()
		bad := copyFolder(t, place)
		do(filepath.Join(bad, h, file))
		t.Run(what, func(t *testing.T) { why = refused(t, why, k, bad) })
		return why
	}
	change := func(path string) {
		b, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		b[len(b)/2] ^= 1
		os.WriteFile(path, b, 0o644)
	}
	cut := func(path string) {
		b, _ := os.ReadFile(path)
		os.WriteFile(path, b[:len(b)-1], 0o644)
	}
	gone := func(path string) {
		if err := os.Remove(path); err != nil {
			t.Fatal(err)
		}
	}
	piece := "log/" + log[n-2]
	harm("changed log", piece, "is damaged", change)
	harm("cut log", piece, "is damaged", cut)
	said := harm("missing log", piece, "are missing", gone)
	harm("swapped log", piece, "is damaged", func(path string) {
		other := filepath.Join(filepath.Dir(path), log[n-1])
		os.Rename(path, path+"x")
		os.Rename(other, path)
		os.Rename(path+"x", other)
	})
	part := func() string {
		from := names(t, filepath.Join(place, h, "data"))[0]
		return "data/" + from + "/" + names(t, filepath.Join(place, h, "data", from))[0]
	}()
	harm("changed data", part, "is damaged", change)
	harm("cut data", part, "is damaged", cut)
	harm("missing data", part, "is missing", gone)
	harm("changed full", "full/"+names(t, filepath.Join(place, h, "full"))[0], "no full backup", change)

	// As far as it says that it can go, it goes.
	_, until, ok := strings.Cut(said, "--until '")
	if !ok {
		t.Fatal(said)
	}
	bad := copyFolder(t, place)
	gone(filepath.Join(bad, h, piece))
	s := start(t, restore(t, k, bad, "--until", until[:strings.Index(until, "'")]))
	if got := one(t, s.on(t, "main"), "SELECT COUNT(*) FROM t"); got != 2 {
		t.Errorf("%d rows", got)
	}

	wrong := keysOf(t, strings.Repeat("ab", 32))
	refused(t, "this is not the key", wrong, place)
	refused(t, "is the disk there", k, place+"x")
	full := t.TempDir()
	os.WriteFile(filepath.Join(full, "mine"), nil, 0o644)
	if out, err := restoring(k, full, place).CombinedOutput(); err == nil || !strings.Contains(string(out), "not empty") {
		t.Errorf("%v %s", err, out)
	}
	c := exec.Command("../firecrest", filepath.Join(full, "new"), "--restore", place)
	if out, err := c.CombinedOutput(); err == nil || !strings.Contains(string(out), "give the key") {
		t.Errorf("%v %s", err, out)
	}
}

// Killed at any moment, a restore goes on when it is given again, and no server takes it for done.
func TestRestoreAfterKills(t *testing.T) {
	t.Parallel()
	a := worn(t)
	place, k := backUp(t, a.folder)
	backedUp(t, a)
	fill(t, a, 1000, 48)
	backedUp(t, a)
	want := sums(t, a)
	a.kill()
	began := time.Now()
	whole := restore(t, k, place)
	takes := time.Since(began)
	kills := 0
	for range 8 {
		folder := filepath.Join(t.TempDir(), "restored")
		for done := false; !done; {
			c := restoring(k, folder, place)
			var said bytes.Buffer
			c.Stdout, c.Stderr = &said, &said
			if err := c.Start(); err != nil {
				t.Fatal(err)
			}
			ended := make(chan error, 1)
			go func() { ended <- c.Wait() }()
			select {
			case err := <-ended:
				if err != nil {
					t.Fatalf("%v %s", err, said.String())
				}
				done = true
			case <-time.After(time.Duration(rand.Int64N(int64(takes)))):
				c.Process.Kill()
				if <-ended == nil || wasDone(folder) {
					done = true
					break
				}
				kills++
				if _, err := os.Stat(filepath.Join(folder, "restore", "plan.txt")); err == nil {
					if out, err := command(folder, "0"); err == nil || !strings.Contains(out, "did not end") {
						t.Fatalf("a server opened it: %v %s", err, out)
					}
				}
			}
		}
		sameFiles(t, whole, folder)
	}
	t.Logf("%d kills, a whole one takes %v", kills, takes)
	if got := sums(t, start(t, whole)); got != want {
		t.Errorf("%s and not %s", got, want)
	}
}

// A backup of another format is refused, by who made it, and before
// anything is written. What another version left does not stop the server.
func TestBackupOfAnotherVersion(t *testing.T) {
	t.Parallel()
	a := start(t, t.TempDir())
	exec1(t, a, "main", "CREATE TABLE t (id INT PRIMARY KEY)", "INSERT INTO t VALUES (1)")
	place, k := backUp(t, a.folder)
	backedUp(t, a)
	a.kill()
	h := histories(t, place)[0]
	full := names(t, filepath.Join(place, h, "full"))[0]
	w := strings.Split(full, "-")
	own, err := strconv.Atoi(w[len(w)-2])
	if len(w) != 6 || err != nil {
		t.Fatal(full)
	}
	next := strconv.Itoa(own + 1)
	as := func(at, format, program string) string {
		bad := copyFolder(t, place)
		name := strings.Join([]string{w[0], w[1], w[2], at, format, program}, "-")
		if err := os.Rename(filepath.Join(bad, h, "full", full), filepath.Join(bad, h, "full", name)); err != nil {
			t.Fatal(err)
		}
		return bad
	}
	for format, program := range map[string]string{strconv.Itoa(own - 2): "0.1.0", next: "9.8.7"} {
		folder := filepath.Join(t.TempDir(), "restored")
		out, err := restoring(k, folder, as(w[3], format, program)).CombinedOutput()
		if err == nil || !strings.Contains(string(out), "was made by firecrest "+program+", with format "+format+" of the backups") {
			t.Errorf("format %s: %v %s", format, err, out)
		}
		if _, err := os.Stat(folder); !os.IsNotExist(err) {
			t.Errorf("format %s: it made the folder", format)
		}
	}
	// One that a later version made after the moment asked does not matter.
	later := as("99999999999999", next, "9.8.7")
	b, _ := os.ReadFile(filepath.Join(place, h, "full", full))
	os.WriteFile(filepath.Join(later, h, "full", full), b, 0o644)
	refused(t, "was made by firecrest 9.8.7", k, later)
	restore(t, k, later, "--until", "2200-01-01 00:00:00")

	// A piece of the log of a later version.
	log := names(t, filepath.Join(place, h, "log"))
	bad := copyFolder(t, place)
	file := filepath.Join(bad, h, "log", log[len(log)-1])
	b, _ = os.ReadFile(file)
	copy(b[len("firecrest backup "):], next)
	os.WriteFile(file, b, 0o644)
	refused(t, "with format "+next+" of the backups", k, bad)
}

// The program restores what the version before backed up. Updated, a server goes on in the same
// history and soon has a full backup that the next version reads too.
func TestBackupOfTheVersionBefore(t *testing.T) {
	old := before(t)
	t.Parallel()
	a := startWith(t, old, t.TempDir())
	exec1(t, a, "main", "CREATE DATABASE x")
	exec1(t, a, "x", "CREATE TABLE t (id INT PRIMARY KEY, v INT)", "CREATE INDEX by_v ON t (v)", "INSERT INTO t VALUES (1, 10), (2, 20)")
	place := filepath.Join(t.TempDir(), "backups")
	out, err := exec.Command(old, a.folder, "--backup", place).CombinedOutput()
	m := keyLine.FindStringSubmatch(string(out))
	if err != nil || m == nil {
		t.Skipf("the program in FIRECREST_BEFORE makes no backups: %s", out)
	}
	k := keysOf(t, m[1])
	setting(t, a.folder, "every", "1")
	backedUp(t, a)
	exec1(t, a, "x", "INSERT INTO t VALUES (3, 30)")
	backedUp(t, a)
	a.kill()
	s := start(t, restore(t, k, place))
	if got := values(t, s.on(t, "x"), "SELECT COUNT(*), SUM(v) FROM t WHERE v > 0"); got != "3 60" {
		t.Error(got)
	}
	h := histories(t, place)
	fulls := len(names(t, filepath.Join(place, h[0], "full")))
	a = start(t, a.folder)
	exec1(t, a, "x", "INSERT INTO t VALUES (4, 40)")
	backedUp(t, a)
	// Only one more, and not one each time.
	time.Sleep(3 * time.Second)
	backedUp(t, a)
	now := names(t, filepath.Join(place, h[0], "full"))
	made := 0
	for _, n := range now {
		if strings.HasSuffix(n, "-"+format+"-"+version(t)) {
			made++
		}
	}
	if len(histories(t, place)) != 1 || made < 1 || len(now) > fulls+1 {
		t.Errorf("histories %v, full ones %v", histories(t, place), now)
	}
	a.kill()
	s = start(t, restore(t, k, place))
	if got := values(t, s.on(t, "x"), "SELECT COUNT(*), SUM(v) FROM t WHERE v > 0"); got != "4 100" {
		t.Error(got)
	}
}

func version(t *testing.T) string {
	t.Helper()
	out, err := command("--version")
	if err != nil {
		t.Fatal(out)
	}
	return out
}

// A restore that stopped in the middle of the files brings the ones that it lacks, and does not trust
// the ones that it has.
func TestRestoreGoesOnWithTheFiles(t *testing.T) {
	t.Parallel()
	a := start(t, t.TempDir())
	exec1(t, a, "main", "CREATE DATABASE x")
	exec1(t, a, "x", "CREATE TABLE big (id INT PRIMARY KEY, x TEXT)")
	fill(t, a, 0, 20)
	place, k := backUp(t, a.folder)
	backedUp(t, a)
	a.kill()
	h := histories(t, place)[0]
	data := filepath.Join(place, h, "data")
	data = filepath.Join(data, names(t, data)[0])
	parts := slices.DeleteFunc(names(t, data), func(n string) bool { return !strings.HasPrefix(n, "x-") })
	if len(parts) < 3 {
		t.Fatal(parts)
	}
	gone := filepath.Join(data, parts[1])
	os.Rename(gone, place+"-part")
	folder := filepath.Join(t.TempDir(), "restored")
	if out, err := restoring(k, folder, place).CombinedOutput(); err == nil || !strings.Contains(string(out), "is missing") {
		t.Fatalf("%v %s", err, out)
	}
	// As when the power went before the disk had it.
	file, err := os.OpenFile(filepath.Join(folder, "restore", "data", "x.db"), os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	file.WriteAt(make([]byte, 100_000), 1_000_000)
	file.Close()
	os.Rename(place+"-part", gone)
	if out, err := restoring(k, folder, place).CombinedOutput(); err != nil {
		t.Fatalf("%v %s", err, out)
	}
	sameFiles(t, restore(t, k, place), folder)
}
