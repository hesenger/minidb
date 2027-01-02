package server

import (
	"encoding/hex"
	"fmt"
	"math/rand/v2"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func verifying(k keys, folder, place string, args ...string) (string, error) {
	c := exec.Command("../firecrest", append([]string{folder, "--verify", place}, args...)...)
	c.Env = append(os.Environ(), "FIRECREST_BACKUP_KEY="+k.text)
	out, err := c.CombinedOutput()
	return string(out), err
}

// verify must find a backup good, and leave nothing in its folder.
func verify(t *testing.T, k keys, place string, args ...string) string {
	t.Helper()
	folder := t.TempDir()
	out, err := verifying(k, folder, place, args...)
	if err != nil {
		t.Fatalf("not good: %v %s", err, out)
	}
	if left := names(t, folder); len(left) > 0 {
		t.Errorf("it left %v", left)
	}
	return out
}

// fullsOf are the full backups of a history in a folder.
func fullsOf(t *testing.T, place, history string) []string {
	t.Helper()
	return names(t, filepath.Join(place, history, "full"))
}

// anotherFull waits for a full backup more than there are now.
func anotherFull(t *testing.T, s *server) {
	t.Helper()
	made := func() int { return strings.Count(events(t, s.folder), "\tfull backup\t") }
	had := made()
	setting(t, s.folder, "full", "1")
	for end := time.Now().Add(30 * time.Second); made() == had; time.Sleep(50 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatalf("no full backup\n%s", events(t, s.folder))
		}
	}
	setting(t, s.folder, "full", "1000000")
	time.Sleep(300 * time.Millisecond)
	backedUp(t, s)
}

// changes does some of everything in the databases of worn.
func changes(t *testing.T, s *server, round int) {
	t.Helper()
	for i := range 40 {
		exec1(t, s, "x", fmt.Sprintf("UPDATE t SET v = %d WHERE id = %d", round*100+i, i%10))
	}
	fill(t, s, 1000+round*10, 4)
	exec1(t, s, "main", fmt.Sprintf("CREATE DATABASE more%d", round))
	exec1(t, s, fmt.Sprintf("more%d", round), "CREATE TABLE m (id INT PRIMARY KEY)", fmt.Sprintf("INSERT INTO m VALUES (%d)", round))
}

func TestVerify(t *testing.T) {
	t.Parallel()
	a := worn(t)
	place, k := backUp(t, a.folder)
	backedUp(t, a)
	h := histories(t, place)[0]
	if out := verify(t, k, place); !strings.Contains(out, h+" is good") || !strings.Contains(out, "no full backup before it") {
		t.Error(out)
	}
	changes(t, a, 1)
	anotherFull(t, a)
	changes(t, a, 2)
	backedUp(t, a)
	// The server looks for it from time to time.
	m := a.on(t, "main")
	wants(t, m, "SELECT COUNT(*) FROM sys_backups WHERE verified_at IS NULL", 1)
	if out := verify(t, k, place); !strings.Contains(out, "gave 4 of its 4 databases, byte by byte") {
		t.Error(out)
	}
	setting(t, a.folder, "old", "3600")
	a.kill()
	a = start(t, a.folder)
	backedUp(t, a)
	m = a.on(t, "main")
	wants(t, m, "SELECT COUNT(*) FROM sys_backups WHERE verified_at IS NULL", 0)
	a.kill()
	if n := len(names(t, filepath.Join(place, h, "checked"))); n != 2 {
		t.Errorf("%d marks", n)
	}

	folder := t.TempDir()
	os.WriteFile(filepath.Join(folder, "mine.txt"), []byte("mine"), 0o644)
	if out, err := verifying(k, folder, place); err == nil || !strings.Contains(out, "is not empty") {
		t.Errorf("%v %s", err, out)
	}
	bad := func(why string, harm func(place string)) {
		t.Helper()
		other := copyFolder(t, place)
		harm(other)
		was := names(t, filepath.Join(other, h, "checked"))
		if out, err := verifying(k, t.TempDir(), other); err == nil || !strings.Contains(out, why) {
			t.Errorf("not %q: %v %s", why, err, out)
		}
		if now := names(t, filepath.Join(other, h, "checked")); len(now) > len(was) {
			t.Errorf("marked as good, and %s", why)
		}
	}
	seed := rand.Uint64()
	t.Logf("seed %d", seed)
	r := rand.New(rand.NewPCG(seed, 0))
	flip := func(file string, at func(size int) int) {
		b, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		b[at(len(b))] ^= 1
		os.WriteFile(file, b, 0o644)
	}
	// The digits of the format are not among these: with another one the file says that another version made it.
	digits := len("firecrest backup ")
	change := func(file string) {
		flip(file, func(size int) int {
			at := r.IntN(size - 2)
			if at >= digits {
				at += 2
			}
			t.Logf("byte %d of %s", at, filepath.Base(file))
			return at
		})
	}
	fulls := fullsOf(t, place, h)
	data := func(place string, full int) string {
		folder := filepath.Join(place, h, "data", strings.Split(fulls[full], "-")[0]+"-"+format)
		if n := names(t, folder); len(n) > 0 {
			return filepath.Join(folder, n[r.IntN(len(n))])
		}
		t.Fatal("no data in ", folder)
		return ""
	}
	last := len(fulls) - 1
	log := names(t, filepath.Join(place, h, "log"))
	// Which the restore of now would not use.
	bad("is damaged", func(p string) { change(data(p, last)) })
	bad("is missing", func(p string) { os.Remove(data(p, last)) })
	bad("is damaged", func(p string) { change(data(p, last-1)) })
	bad("is damaged", func(p string) { change(filepath.Join(p, h, "full", fulls[last])) })
	bad("is damaged", func(p string) { change(filepath.Join(p, h, "full", fulls[last-1])) })
	for _, file := range []string{"full/" + fulls[last], "log/" + log[len(log)-1], strings.TrimPrefix(data(place, last), filepath.Join(place, h)+"/")} {
		bad("was made with format 11 of the backups", func(p string) { flip(filepath.Join(p, h, file), func(int) int { return digits + 1 }) })
	}
	bad("are missing", func(p string) { os.Remove(filepath.Join(p, h, "log", log[len(log)/2])) })
	bad("and was there before it", func(p string) {
		text := string(k.open(t, p, h+"/full/"+fulls[last]))
		at := strings.LastIndex(text, "database ")
		text = text[:at] + "end\n"
		w := strings.Split(fulls[last], "-")
		w[2] = hex.EncodeToString([]byte(k.sum([]byte(text))))
		os.Remove(filepath.Join(p, h, "full", fulls[last]))
		k.write(t, p, h+"/full/"+strings.Join(w, "-"), []byte(text))
	})
	// The end of the log is gone, and nothing but the mark says that there was more.
	end := copyFolder(t, place)
	var to uint64
	fmt.Sscan(strings.TrimLeft(strings.Split(fulls[last], "-")[1], "0"), &to)
	cut := 0
	for _, n := range log {
		var first uint64
		fmt.Sscan(strings.TrimLeft(strings.Split(n, "-")[0], "0"), &first)
		if first > to {
			cut++
			os.Remove(filepath.Join(end, h, "log", n))
		}
	}
	if cut == 0 {
		t.Fatal("nothing after the last full backup")
	}
	if out := refused(t, "and it had the ones until", k, end); !strings.Contains(out, "--until") {
		t.Error(out)
	} else {
		at := out[strings.Index(out, "--until '")+9:]
		restore(t, k, end, "--until", at[:strings.Index(at, "'")])
	}
	if out, err := verifying(k, t.TempDir(), end); err == nil || !strings.Contains(out, "and it had the ones until") {
		t.Errorf("%v %s", err, out)
	}
	restore(t, k, place)
}

// lacks is a data file of a full backup that is not there, or nothing.
func (k keys) lacks(t *testing.T, place, history, full string) string {
	t.Helper()
	file, part := "", 0
	for _, line := range strings.Split(string(k.open(t, place, history+"/full/"+full)), "\n") {
		x := strings.Split(line, " ")
		switch x[0] {
		case "database":
			file, part = x[1], 0
		case "part":
			name := fmt.Sprintf("%s-%s/%s-%08d-%s", full[:20], format, file, part, x[1])
			if _, err := os.Stat(filepath.Join(place, history, "data", name)); err != nil {
				return name
			}
			part++
		}
	}
	return ""
}

// safe fails unless one full backup that --verify found good is there, with the log until the end.
func (k keys) safe(t *testing.T, place string) {
	t.Helper()
	for _, h := range histories(t, place) {
		end := ""
		ends := map[string]string{}
		for _, n := range names(t, filepath.Join(place, h, "log")) {
			w := strings.Split(n, "-")
			if len(n) < 20 {
				continue
			}
			ends[w[1]+w[3]] = n
			end = max(end, w[1]+w[3])
		}
		fulls := fullsOf(t, place, h)
		for _, c := range names(t, filepath.Join(place, h, "checked")) {
			if len(c) < 20 {
				continue
			}
			full := strings.TrimPrefix(strings.Split(string(k.open(t, place, h+"/checked/"+c)), "\n")[2], "full ")
			if !slices.Contains(fulls, full) {
				continue
			}
			lacks := k.lacks(t, place, h, full)
			w := strings.Split(full, "-")
			// From the end back to the first entry that it needs.
			at := end
			for at[:20] >= w[0] && lacks == "" {
				n, ok := ends[at]
				if !ok {
					lacks = "the log that ends with " + at
					break
				}
				p := strings.Split(n, "-")
				var first uint64
				fmt.Sscan(strings.TrimLeft(p[0], "0"), &first)
				at = fmt.Sprintf("%020d%s", first-1, p[2])
			}
			if lacks == "" {
				return
			}
			t.Logf("%s lacks %s", full, lacks)
		}
	}
	t.Error("no full backup is surely good")
}

// What is old goes, and never the last one that was verified.
func TestRemovingOldBackups(t *testing.T) {
	t.Parallel()
	a := worn(t)
	m := a.on(t, "main")
	place, k := backUp(t, a.folder)
	if out, err := command(a.folder, "--key-stored"); err != nil {
		t.Fatal(out)
	}
	backedUp(t, a)
	h := histories(t, place)[0]
	setting(t, a.folder, "old", "1")
	changes(t, a, 1)
	anotherFull(t, a)
	changes(t, a, 2)
	anotherFull(t, a)
	// Nothing says that any of them is good.
	alerts(t, m, "backup to "+place+" disk;backup to "+place+" verified")
	first := fullsOf(t, place, h)
	if len(first) < 3 || !strings.HasPrefix(names(t, filepath.Join(place, h, "log"))[0], "00000000000000000") {
		t.Fatalf("%v", first)
	}
	// What is not of Firecrest stays, wherever it is.
	mine := []string{"notes.txt", "data/notes.txt", "data/" + strings.Split(first[0], "-")[0] + "-" + format + "/main-1-x", "full/0-0-0", "log/1-2-3-4", "checked/a-b-c"}
	for _, n := range mine {
		os.MkdirAll(filepath.Dir(filepath.Join(place, h, n)), 0o755)
		if err := os.WriteFile(filepath.Join(place, h, n), []byte("mine"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	// Another node may be making one.
	data := filepath.Join(place, h, "data")
	making := filepath.Join(data, "00000000000099999999-"+format, names(t, filepath.Join(data, first[len(first)-1][:20]+"-"+format))[0])
	os.Mkdir(filepath.Dir(making), 0o755)
	if err := os.WriteFile(making, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	want := sums(t, a)
	verify(t, k, place)
	good := first[len(first)-1]
	gone := func() {
		t.Helper()
		for range 100 {
			if f := fullsOf(t, place, h); slices.Contains(f, good) && f[0] == good || f[0] == "0-0-0" && f[1] == good {
				return
			}
			time.Sleep(100 * time.Millisecond)
		}
		t.Fatalf("they stay: %v, and %s is good\n%s", fullsOf(t, place, h), good, events(t, a.folder))
	}
	gone()
	alerts(t, m, "backup to "+place+" disk")
	happened(t, a.folder, "\told backups removed\t")
	if _, err := os.Stat(making); err != nil {
		t.Error("what another node is making is gone")
	}
	from := strings.Split(good, "-")[0]
	for _, n := range names(t, filepath.Join(place, h, "data")) {
		if n < from && n != strings.Split(first[0], "-")[0]+"-"+format {
			t.Error("it stays: ", n)
		}
	}
	for i, n := range names(t, filepath.Join(place, h, "log")) {
		if n != "1-2-3-4" && strings.Split(n, "-")[1] < from {
			t.Errorf("piece %d stays: %s", i, n)
		}
	}
	// With newer ones, and none of them verified.
	changes(t, a, 3)
	anotherFull(t, a)
	changes(t, a, 4)
	anotherFull(t, a)
	alerts(t, m, "backup to "+place+" disk;backup to "+place+" verified")
	time.Sleep(1500 * time.Millisecond)
	if f := fullsOf(t, place, h); !slices.Contains(f, good) || len(f) < 4 {
		t.Errorf("the good one is gone, or more: %v", f)
	}
	for _, n := range mine {
		if b, err := os.ReadFile(filepath.Join(place, h, n)); err != nil || string(b) != "mine" {
			t.Error("gone: ", n)
		}
	}
	want = sums(t, a)
	backedUp(t, a)
	a.kill()
	k.safe(t, place)
	s := start(t, restore(t, k, place))
	if got := sums(t, s); got != want {
		t.Errorf("%s and not %s", got, want)
	}

	// Another server takes over. The history of before goes only when the new one is good too.
	setting(t, a.folder, "old", "1")
	if out, err := exec.Command("../firecrest", s.folder, "--backup", place, "--key-file", keyFile(t, k)).CombinedOutput(); err != nil {
		t.Fatalf("%s", out)
	}
	setting(t, s.folder, "every", "1")
	backedUp(t, s)
	setting(t, s.folder, "old", "1")
	changes(t, s, 5)
	anotherFull(t, s)
	time.Sleep(1500 * time.Millisecond)
	if f := fullsOf(t, place, h); !slices.Contains(f, good) {
		t.Errorf("the good one of before is gone: %v", f)
	}
	verify(t, k, place)
	for i := 0; len(fullsOf(t, place, h)) > 1 || len(names(t, filepath.Join(place, h, "log"))) > 1; i++ {
		if i == 100 {
			t.Fatalf("the history of before stays: %v\n%s", fullsOf(t, place, h), events(t, s.folder))
		}
		time.Sleep(100 * time.Millisecond)
	}
	for _, n := range mine {
		if _, err := os.Stat(filepath.Join(place, h, n)); err != nil {
			t.Error("gone: ", n)
		}
	}
	want = sums(t, s)
	backedUp(t, s)
	s.kill()
	k.safe(t, place)
	if got := sums(t, start(t, restore(t, k, place))); got != want {
		t.Errorf("%s and not %s", got, want)
	}
}

// The mark of a full backup that lacks something now counts for nothing.
func TestRemovingKeepsWhatIsWhole(t *testing.T) {
	t.Parallel()
	a := worn(t)
	m := a.on(t, "main")
	place, k := backUp(t, a.folder)
	setting(t, a.folder, "old", "0")
	backedUp(t, a)
	h := histories(t, place)[0]
	verify(t, k, place)
	first := fullsOf(t, place, h)[0]
	changes(t, a, 1)
	anotherFull(t, a)
	verify(t, k, place)
	all := fullsOf(t, place, h)
	folder := filepath.Join(place, h, "data", strings.Split(all[len(all)-1], "-")[0]+"-"+format)
	for _, n := range names(t, folder) {
		if strings.HasPrefix(n, "x-") {
			os.Remove(filepath.Join(folder, n))
			break
		}
	}
	changes(t, a, 2)
	anotherFull(t, a)
	setting(t, a.folder, "old", "1")
	alerts(t, m, "backup key;backup to "+place+" disk;backup to "+place+" verified")
	time.Sleep(1500 * time.Millisecond)
	if f := fullsOf(t, place, h); f[0] != first {
		t.Errorf("the only good one is gone: %v", f)
	}
	a.kill()
	k.safe(t, place)
}

// Two servers in one place, with the same key. None touches what the other still uses.
func TestRemovingBesideAnotherServer(t *testing.T) {
	t.Parallel()
	a := start(t, t.TempDir())
	exec1(t, a, "main", "CREATE TABLE t (id INT PRIMARY KEY)")
	place, k := backUp(t, a.folder)
	backedUp(t, a)
	h := histories(t, place)
	b := start(t, t.TempDir())
	exec1(t, b, "main", "CREATE TABLE o (id INT PRIMARY KEY)")
	if out, err := exec.Command("../firecrest", b.folder, "--backup", place, "--key-file", keyFile(t, k)).CombinedOutput(); err != nil {
		t.Fatalf("%s", out)
	}
	setting(t, b.folder, "every", "1")
	backedUp(t, b)
	// Begun in the same second, they come in any order.
	both := histories(t, place)
	for _, one := range both {
		if one != h[0] {
			h = append(h, one)
		}
	}
	if len(h) != 2 {
		t.Fatal(h)
	}
	for _, s := range []*server{a, b} {
		setting(t, s.folder, "old", "8")
	}
	for i := range 48 {
		exec1(t, a, "main", fmt.Sprintf("INSERT INTO t VALUES (%d)", i))
		exec1(t, b, "main", fmt.Sprintf("INSERT INTO o VALUES (%d)", i))
		if i%12 == 3 {
			anotherFull(t, a)
			anotherFull(t, b)
			// On a slow machine what it reads can become too old while it does. Not twice.
			if _, err := verifying(k, t.TempDir(), place, "--history", h[i/12%2]); err != nil {
				verify(t, k, place, "--history", h[i/12%2])
			}
		}
		time.Sleep(250 * time.Millisecond)
	}
	backedUp(t, a)
	backedUp(t, b)
	if now := histories(t, place); !slices.Equal(both, now) {
		t.Errorf("%v and then %v", both, now)
	}
	if !strings.Contains(events(t, a.folder)+events(t, b.folder), "\told backups removed\t") {
		t.Error("nothing was removed")
	}
	a.kill()
	b.kill()
	k.safe(t, place)
	for i, table := range []string{"t", "o"} {
		wants(t, start(t, restore(t, k, place, "--history", h[i])).on(t, "main"), "SELECT COUNT(*) FROM "+table, 48)
	}
}

// The place goes away after any file that is removed, and what is left can always be restored.
func TestRemovingFromABucket(t *testing.T) {
	t.Parallel()
	b := newBucket(t)
	a := worn(t)
	m := a.on(t, "main")
	k := b.backUp(t, a.folder)
	setting(t, a.folder, "old", "0")
	backedUp(t, a)
	const place = "s3://tests/some/where"
	for i := range 3 {
		changes(t, a, i)
		anotherFull(t, a)
		if i == 1 {
			c := exec.Command("../firecrest", t.TempDir(), "--verify", place)
			c.Env = b.env("FIRECREST_BACKUP_KEY=" + k.text)
			if out, err := c.CombinedOutput(); err != nil {
				t.Fatalf("%v %s", err, out)
			}
		}
	}
	changes(t, a, 3)
	backedUp(t, a)
	had := len(b.files)
	setting(t, a.folder, "old", "1")
	alerts(t, m, "backup key;backup to "+place+" removal;backup to "+place+" verified")
	if len(b.files) != had {
		t.Error("removed without asking")
	}
	b.set(func() { b.removes, b.harm, b.ways = true, 0.1, allWays })
	still := 0
	for count := -1; still < 30; {
		b.set(func() {
			b.breaks, b.down = 1+rand.IntN(4), false
			if count == len(b.left) {
				still++
			} else {
				still = 0
			}
			count = len(b.left)
		})
		time.Sleep(100 * time.Millisecond)
	}
	b.set(func() { b.breaks, b.down, b.harm = 0, false, 0 })
	backedUp(t, a)
	alerts(t, m, "backup key;backup to "+place+" verified")
	a.kill()
	if len(b.left) < 10 {
		t.Fatalf("only %d were removed\n%s", len(b.left), events(t, a.folder))
	}
	t.Logf("%d files before, %d removed, %d left", had, len(b.left), len(b.files))
	for i, left := range b.left {
		b.set(func() {
			b.files = map[string][]byte{}
			for _, n := range left {
				b.files[n] = b.ever[n]
			}
		})
		folder := b.folder(t, "some/where/")
		k.safe(t, folder)
		// Nor is there one that only seems to be whole.
		h := histories(t, folder)[0]
		for _, full := range fullsOf(t, folder, h) {
			if lacks := k.lacks(t, folder, h, full); lacks != "" {
				t.Errorf("%s lacks %s", full, lacks)
			}
		}
		if i%(1+len(b.left)/6) == 0 {
			s := start(t, restore(t, k, folder))
			if got := values(t, s.on(t, "x"), "SELECT COUNT(*) FROM t"); got != "10" {
				t.Error(got)
			}
			s.kill()
		}
		if t.Failed() {
			t.Fatalf("after %d of them", i+1)
		}
	}
}
