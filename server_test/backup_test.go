package server

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/hkdf"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"hash/crc32"
	"io/fs"
	"math/rand/v2"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

// This file reads the backups without minidb, as the comments in seal.blood and backup.blood say
// that they are, and puts them in a folder that a server opens.

type keys struct{ id, text, seal, marks string }

func keysOf(t *testing.T, text string) keys {
	t.Helper()
	root, err := hex.DecodeString(text)
	if err != nil || len(root) != 32 {
		t.Fatalf("not a key: %q", text)
	}
	all, err := hkdf.Key(sha256.New, root, []byte("minidb backup"), "keys", 68)
	if err != nil {
		t.Fatal(err)
	}
	return keys{hex.EncodeToString(all[64:]), text, string(all[:32]), string(all[32:64])}
}

func (k keys) sum(parts ...[]byte) string {
	m := hmac.New(sha256.New, []byte(k.marks))
	for _, p := range parts {
		m.Write(p)
	}
	return string(m.Sum(nil)[:16])
}

// open reads a file of a backup.
func (k keys) open(t *testing.T, place, name string) []byte {
	t.Helper()
	sealed, err := os.ReadFile(filepath.Join(place, name))
	if err != nil {
		t.Fatal(err)
	}
	const magic = "minidb backup 1\n"
	key, _ := hkdf.Expand(sha256.New, []byte(k.seal), "file "+name, 32)
	block, _ := aes.NewCipher(key)
	gcm, _ := cipher.NewGCM(block)
	plain, err := gcm.Open(nil, make([]byte, 12), sealed[len(magic):], []byte(magic))
	if err != nil || string(sealed[:len(magic)]) != magic {
		t.Fatalf("%s does not open: %v", name, err)
	}
	return plain
}

type record struct {
	lsn, time uint64
	bytes     []byte
}

func records(t *testing.T, b []byte) (out []record) {
	t.Helper()
	for len(b) > 0 {
		size := 40 + binary.LittleEndian.Uint64(b[32:])
		if crc32.Checksum(b[4:size], crc32.MakeTable(crc32.Castagnoli)) != binary.LittleEndian.Uint32(b) {
			t.Fatal("a bad entry in a backup")
		}
		out = append(out, record{binary.LittleEndian.Uint64(b[8:]), binary.LittleEndian.Uint64(b[24:]), b[:size]})
		b = b[size:]
	}
	return out
}

func names(t *testing.T, folder string) (out []string) {
	t.Helper()
	all, err := os.ReadDir(folder)
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	for _, e := range all {
		if !strings.HasSuffix(e.Name(), ".part") {
			out = append(out, e.Name())
		}
	}
	return out
}

func histories(t *testing.T, place string) []string {
	t.Helper()
	return slices.DeleteFunc(names(t, place), func(n string) bool { return n == "minidb-backups.txt" })
}

// logOf is the log of a history, from an entry on, and fails when it has a hole or two pasts.
func (k keys) logOf(t *testing.T, place, history string, from uint64) (out []record) {
	t.Helper()
	mark := k.sum([]byte("history " + history))
	for i, n := range names(t, filepath.Join(place, history, "log")) {
		w := strings.Split(n, "-")
		before, _ := hex.DecodeString(w[2])
		if string(before) != mark && i > 0 {
			t.Fatalf("%s does not go on from the one before", n)
		}
		mark = string(before)
		all := records(t, k.open(t, place, history+"/log/"+n))
		for _, r := range all {
			mark = k.sum([]byte(mark), r.bytes)
			if len(out) > 0 && r.lsn != out[len(out)-1].lsn+1 {
				t.Fatalf("%s has entry %d after %d", n, r.lsn, out[len(out)-1].lsn)
			}
			if r.lsn >= from {
				out = append(out, r)
			}
		}
		if w[0] != fmt.Sprintf("%020d", all[0].lsn) || w[1] != fmt.Sprintf("%020d", all[len(all)-1].lsn) || w[3] != hex.EncodeToString([]byte(mark)) {
			t.Fatalf("%s does not have what it says", n)
		}
	}
	return out
}

// restored is a folder with full backup i of a history, or the last with -1, and the log after it.
func (k keys) restored(t *testing.T, place, history string, i int) string {
	t.Helper()
	folder := t.TempDir()
	fulls := names(t, filepath.Join(place, history, "full"))
	if i < 0 {
		i += len(fulls)
	}
	if i < 0 || i >= len(fulls) {
		t.Fatalf("%s has %d full backups", history, len(fulls))
	}
	w := strings.Split(fulls[i], "-")
	var from uint64
	fmt.Sscan(strings.TrimLeft(w[0], "0"), &from)
	file, part := "", 0
	for _, line := range strings.Split(string(k.open(t, place, history+"/full/"+fulls[i])), "\n") {
		w := strings.Split(line, " ")
		switch w[0] {
		case "database":
			file, part = w[1], 0
		case "part":
			b := k.open(t, place, fmt.Sprintf("%s/data/%020d/%s-%08d-%s", history, from, file, part, w[1]))
			f, err := os.OpenFile(filepath.Join(folder, file+".db"), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
			if err != nil {
				t.Fatal(err)
			}
			f.Write(b)
			f.Close()
			part++
		}
	}
	log := binary.LittleEndian.AppendUint32(nil, 0x6c64626d)
	log = binary.LittleEndian.AppendUint64(binary.LittleEndian.AppendUint32(log, 1), from)
	for _, r := range k.logOf(t, place, history, from) {
		log = append(log, r.bytes...)
	}
	os.Mkdir(filepath.Join(folder, "log"), 0o755)
	if err := os.WriteFile(filepath.Join(folder, fmt.Sprintf("log/%020d.log", from)), log, 0o644); err != nil {
		t.Fatal(err)
	}
	return folder
}

var keyLine = regexp.MustCompile(`(?m)^    ([0-9a-f]{64})$`)

// backUp turns the backups of a folder on, to a new place, with the log every second.
func backUp(t *testing.T, folder string) (place string, k keys) {
	t.Helper()
	// As the server sees it: on macOS the folder of the tests is behind a link.
	real, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	place = filepath.Join(real, "backups")
	return place, backUpTo(t, folder, place)
}

func backUpTo(t *testing.T, folder, place string) keys {
	t.Helper()
	out, err := command(folder, "--backup", place)
	m := keyLine.FindStringSubmatch(out)
	if err != nil || m == nil {
		t.Fatalf("no backups: %v %s", err, out)
	}
	setting(t, folder, "every", "1")
	return keysOf(t, m[1])
}

// setting changes a line of backup.txt.
func setting(t *testing.T, folder, name, value string) {
	t.Helper()
	file := filepath.Join(folder, "backup.txt")
	b, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	b = regexp.MustCompile(`(?m)^`+name+` .*$`).ReplaceAll(b, []byte(name+" "+value))
	if err := os.WriteFile(file+".x", b, 0o600); err != nil {
		t.Fatal(err)
	}
	os.Rename(file+".x", file)
}

// backedUp waits until the backup has everything that is confirmed by now.
func backedUp(t *testing.T, s *server) {
	t.Helper()
	m := s.on(t, "main")
	defer m.Close(ctx)
	// The server works it out a few times a second.
	time.Sleep(500 * time.Millisecond)
	got := ""
	for range 300 {
		got = values(t, m, "SELECT COUNT(*) FROM sys_backups WHERE behind = 0 AND full_at IS NOT NULL AND problem IS NULL")
		if got == "1" {
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Fatalf("no backup after 30 s: %s\n%s", values(t, m, "SELECT * FROM sys_backups"), events(t, s.folder))
}

func TestBackupToAFolder(t *testing.T) {
	t.Parallel()
	a := worn(t)
	m := a.on(t, "main")
	alerts(t, m, "backup")
	place, k := backUp(t, a.folder)
	backedUp(t, a)
	alerts(t, m, "backup key;backup to "+place+" disk")
	// From here on it is only in the log of the backup, also what begins as a copy of a file.
	other := start(t, t.TempDir())
	exec1(t, other, "main", "CREATE TABLE o (id INT PRIMARY KEY)", "INSERT INTO o VALUES (77)")
	other.kill()
	exec1(t, a, "x", "UPDATE t SET v = 5 WHERE id = 3")
	exec1(t, a, "main", "CREATE DATABASE gone", "DROP DATABASE gone", "CREATE DATABASE later", "CREATE DATABASE copied FROM '"+filepath.Join(other.folder, "main.db")+"'")
	exec1(t, a, "later", "CREATE TABLE l (id INT PRIMARY KEY)", "INSERT INTO l VALUES (8)")
	exec1(t, a, "copied", "INSERT INTO o VALUES (78)")
	backedUp(t, a)
	if got := histories(t, place); len(got) != 1 {
		t.Errorf("histories: %v", got)
	}
	if out, err := command(a.folder, "--key-stored"); err != nil {
		t.Error(out)
	}
	alerts(t, m, "backup to "+place+" disk")

	// The key is nowhere but in its file, and no data is in the clear.
	a.said.Lock()
	said := a.said.text.String()
	a.said.Unlock()
	if strings.Contains(events(t, a.folder)+said, k.text) {
		t.Error("the key was written")
	}
	filepath.WalkDir(place, func(path string, d fs.DirEntry, err error) error {
		if b, _ := os.ReadFile(path); bytes.Contains(b, []byte("aaaaaaaa")) || bytes.Contains(b, []byte(k.text)) || bytes.Contains(b, []byte("PRIMARY KEY")) {
			t.Errorf("%s has data in the clear", path)
		}
		return nil
	})
	if info, err := os.Stat(filepath.Join(a.folder, "backup.txt")); err != nil || info.Mode().Perm() != 0o600 {
		t.Error("others can read the key", err)
	}

	// A server that starts with the log only knows the databases of the full one.
	a.kill()
	folder := k.restored(t, place, histories(t, place)[0], -1)
	b := start(t, folder)
	if got := values(t, b.on(t, "x"), "SELECT v FROM t WHERE id = 3"); got != "5" {
		t.Error(got)
	}
	a = start(t, a.folder)
	for _, q := range []string{"SELECT COUNT(*), SUM(v) FROM t", "SELECT COUNT(*), SUM(id) FROM big"} {
		if x, y := values(t, a.on(t, "x"), q), values(t, b.on(t, "x"), q); x != y {
			t.Errorf("%s: %s and not %s", q, y, x)
		}
	}
	if got := values(t, a.on(t, "copied"), "SELECT id FROM o ORDER BY id"); got != "77;78" {
		t.Error(got)
	}
}

func TestBackupIsRefused(t *testing.T) {
	t.Parallel()
	folder := t.TempDir()
	full := t.TempDir()
	os.WriteFile(filepath.Join(full, "mine"), nil, 0o644)
	for place, why := range map[string]string{
		"":                          "usage",
		"/no/such/place":            "is the disk there",
		filepath.Join(folder, "in"): "inside",
		full:                        "not empty",
	} {
		if out, err := command(folder, "--backup", place); err == nil || !strings.Contains(out, why) {
			t.Errorf("%q: %q %v", place, out, err)
		}
	}
	if len(names(t, folder)) > 0 {
		t.Errorf("it left %v", names(t, folder))
	}
	// A key that exists is taken, from a file, and not shown.
	key := strings.Repeat("0123456789abcdef", 4)
	file := filepath.Join(t.TempDir(), "key")
	os.WriteFile(file, []byte(key+"\n"), 0o600)
	out, err := command(folder, "--backup", filepath.Join(full, "..", "b"), "--key-file", file)
	if err != nil || strings.Contains(out, key) {
		t.Error(out, err)
	}
	s := start(t, folder)
	backedUp(t, s)
	alerts(t, s.on(t, "main"), "backup to "+backupPlace(t, folder)+" disk")
	if out, err := command(folder, "--backup", "off"); err != nil {
		t.Error(out)
	}
	alerts(t, s.on(t, "main"), "backup")
}

// transfers inserts numbers until the server stops, and answers how many were confirmed.
func transfers(t *testing.T, s *server, clients int) func() []int {
	t.Helper()
	confirmed := make([]int, clients)
	var all sync.WaitGroup
	for w := range clients {
		c := s.on(t, "x")
		for _, q := range []string{fmt.Sprintf("SELECT MAX(n) FROM w%d", w)} {
			c.QueryRow(ctx, q).Scan(&confirmed[w])
		}
		all.Go(func() {
			for {
				if _, err := c.Exec(ctx, fmt.Sprintf("INSERT INTO w%d VALUES (%d, '%s')", w, confirmed[w]+1, strings.Repeat("y", 200+confirmed[w]%2000))); err != nil {
					return
				}
				confirmed[w]++
			}
		})
	}
	return func() []int { all.Wait(); return confirmed }
}

// Killed again and again, it goes on in the same history, which has all that was confirmed.
func TestBackupAfterKills(t *testing.T) {
	t.Parallel()
	s := start(t, t.TempDir())
	exec1(t, s, "main", "CREATE DATABASE x")
	for w := range 4 {
		exec1(t, s, "x", fmt.Sprintf("CREATE TABLE w%d (n INT PRIMARY KEY, x TEXT)", w))
	}
	place, k := backUp(t, s.folder)
	var sure []int
	for range 12 {
		done := transfers(t, s, 4)
		time.Sleep(time.Duration(rand.IntN(1500)) * time.Millisecond)
		s.cmd.Process.Kill()
		s.cmd.Wait()
		sure = done()
		s = start(t, s.folder)
	}
	backedUp(t, s)
	all := histories(t, place)
	if len(all) != 1 {
		t.Errorf("histories: %v\n%s", all, events(t, s.folder))
	}
	b := start(t, k.restored(t, place, all[0], -1))
	for w, n := range sure {
		if got := one(t, b.on(t, "x"), fmt.Sprintf("SELECT COUNT(*) FROM w%d", w)); got < n || got > n+1 {
			t.Errorf("%d rows of client %d, and %d were confirmed", got, w, n)
		}
	}
}

func copyFolder(t *testing.T, from string) string {
	t.Helper()
	to := filepath.Join(t.TempDir(), "copy")
	if err := os.CopyFS(to, os.DirFS(from)); err != nil {
		t.Fatal(err)
	}
	return to
}

// A folder that was put back from an old copy, and a copy of it that runs at the same time, write to
// the same place. Each past stays whole.
func TestBackupNeverMixesTwoPasts(t *testing.T) {
	t.Parallel()
	a := start(t, t.TempDir())
	place, k := backUp(t, a.folder)
	exec1(t, a, "main", "CREATE TABLE t (id INT PRIMARY KEY)", "INSERT INTO t VALUES (1)")
	backedUp(t, a)
	a.kill()
	old := copyFolder(t, a.folder)
	a = start(t, a.folder)
	for i := range 20 {
		exec1(t, a, "main", fmt.Sprintf("INSERT INTO t VALUES (%d)", 100+i))
	}
	backedUp(t, a)
	first := histories(t, place)

	// The old one has fewer entries than the backup, and then other ones with the same numbers.
	b := start(t, old)
	for i := range 5 {
		exec1(t, b, "main", fmt.Sprintf("INSERT INTO t VALUES (%d)", 200+i))
	}
	backedUp(t, b)
	happened(t, old, "begins at entry")
	if got := histories(t, place); len(first) != 1 || len(got) != 2 {
		t.Fatalf("histories: %v and then %v\n%s", first, got, events(t, old))
	}
	// Both go on, each in its own.
	exec1(t, a, "main", "INSERT INTO t VALUES (150)")
	exec1(t, b, "main", "INSERT INTO t VALUES (250)")
	backedUp(t, a)
	backedUp(t, b)
	all := histories(t, place)
	if len(all) != 2 {
		t.Errorf("histories: %v", all)
	}
	got := map[string]bool{}
	for _, h := range all {
		got[values(t, start(t, k.restored(t, place, h, -1)).on(t, "main"), "SELECT COUNT(*), MIN(id), MAX(id) FROM t")] = true
	}
	if !got["22 1 150"] || !got["7 1 250"] {
		t.Errorf("they have %v", got)
	}

	// Without what it remembers, a server finds its own history.
	a.kill()
	os.Remove(filepath.Join(a.folder, "backup-state-0.txt"))
	a = start(t, a.folder)
	exec1(t, a, "main", "INSERT INTO t VALUES (151)")
	backedUp(t, a)
	happened(t, a.folder, "goes on with "+first[0])
	if got := histories(t, place); len(got) != 2 {
		t.Errorf("histories: %v", got)
	}
	// And begins another when its last piece is gone.
	last := names(t, filepath.Join(place, first[0], "log"))
	os.Remove(filepath.Join(place, first[0], "log", last[len(last)-1]))
	exec1(t, a, "main", "INSERT INTO t VALUES (152)")
	happened(t, a.folder, "is gone")
	backedUp(t, a)
	if got := histories(t, place); len(got) != 3 {
		t.Errorf("histories: %v", got)
	}
}

// Without the place the server goes on and keeps the log, until it is too much.
func TestBackupPlaceIsAway(t *testing.T) {
	t.Parallel()
	a := worn(t)
	place, k := backUp(t, a.folder)
	backedUp(t, a)
	before := first(t, a.folder)
	os.Rename(place, place+"-away")
	fill(t, a, 1000, 64)
	a.says(t, "alert: backup to "+place+": "+place+" has no backups of minidb; is the disk there?")
	if got := first(t, a.folder); got > before+1000 && len(names(t, filepath.Join(a.folder, "log"))) < 5 {
		t.Errorf("the log begins at %d, and not %d", got, before)
	}
	if len(names(t, filepath.Dir(place))) != 1 {
		t.Error("it made the folder again")
	}
	os.Rename(place+"-away", place)
	backedUp(t, a)
	if got := histories(t, place); len(got) != 1 {
		t.Errorf("histories: %v", got)
	}

	os.Rename(place, place+"-away")
	setting(t, a.folder, "keep", "32")
	fill(t, a, 2000, 96)
	if n := len(names(t, filepath.Join(a.folder, "log"))); n > 6 {
		t.Errorf("the log has %d segments", n)
	}
	os.Rename(place+"-away", place)
	backedUp(t, a)
	happened(t, a.folder, "which the backup lacks")
	all := histories(t, place)
	if len(all) != 2 {
		t.Fatalf("histories: %v", all)
	}
	want := sums(t, a)
	a.kill()
	if got := sums(t, start(t, k.restored(t, place, all[1], -1))); got != want {
		t.Errorf("%s and not %s", got, want)
	}
}

func backupPlace(t *testing.T, folder string) string {
	t.Helper()
	b, _ := os.ReadFile(filepath.Join(folder, "backup.txt"))
	m := regexp.MustCompile(`(?m)^to (.*)$`).FindSubmatch(b)
	if m == nil {
		t.Fatal("no backups")
	}
	return string(m[1])
}
