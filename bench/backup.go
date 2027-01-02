package main

import (
	"fmt"
	"math/rand/v2"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

// some is a text as people write them, which packs as such texts do.
func some(words int) string {
	all := strings.Fields("order paid late street house blue green invoice customer north south open closed waiting for the next delivery of a small box with two parts and no label")
	var out []string
	for range words {
		out = append(out, all[rand.IntN(len(all))])
	}
	return strings.Join(out, " ")
}

func sizeOf(folder, suffix string) (size int64) {
	filepath.Walk(folder, func(path string, info os.FileInfo, err error) error {
		if err == nil && !info.IsDir() && strings.HasSuffix(path, suffix) {
			size += info.Size()
		}
		return nil
	})
	return size
}

// backup measures what the backups cost to commits, how large they are, and how long they take. The
// backup is on the same disk, which is worse for the commits than another one.
func backup(program string, megabytes int) {
	folder, err := os.MkdirTemp("", "firecrest")
	check(err)
	a := &node{number: "1", program: program, folder: filepath.Join(folder, "a"), address: freeAddress()}
	atQuit = append(atQuit, func() { a.kill(); os.RemoveAll(folder) })
	a.start()
	a.run("CREATE TABLE t (id INT PRIMARY KEY, x TEXT)", "CREATE TABLE big (id BIGINT PRIMARY KEY, who INT, at TEXT, paid DECIMAL(10,2), x TEXT)", "CREATE INDEX by_who ON big (who)", "CREATE INDEX by_at ON big (at)")
	db := filepath.Join(a.folder, "main.db")
	for n := 0; sizeOf(db, "")+sizeOf(filepath.Join(a.folder, "log"), "") < int64(megabytes)<<20; {
		rows := make([]string, 500)
		for i := range rows {
			rows[i] = fmt.Sprintf("(%d, %d, '2026-%02d-%02d', %d.%02d, '%s')", n, rand.IntN(50_000), 1+rand.IntN(12), 1+rand.IntN(28), rand.IntN(5000), rand.IntN(100), some(4+rand.IntN(16)))
			n++
		}
		a.run("INSERT INTO big VALUES " + strings.Join(rows, ", "))
	}
	events := func() string { b, _ := os.ReadFile(filepath.Join(a.folder, "events.txt")); return string(b) }
	fmt.Printf("%-44s %10s %10s\n", "INSERT of one row", "1 client", "16 clients")
	rates := func(what string) { fmt.Printf("%-44s %8.0f/s %8.0f/s\n", what, measure(1, a), measure(16, a)) }
	rates("no backup")

	place := filepath.Join(folder, "backup")
	w := write(16, a)
	time.Sleep(time.Second)
	from := time.Now()
	time.Sleep(3 * time.Second)
	began := time.Now()
	before, _ := w.between(from, began)
	out, err := exec.Command(program, a.folder, "--backup", place).Output()
	check(err)
	for !strings.Contains(events(), "\tfull backup\t") {
		time.Sleep(10 * time.Millisecond)
	}
	done := time.Now()
	w.end()
	during, longest := w.between(began, done)
	rates("the log every minute")
	file := filepath.Join(a.folder, "backup.txt")
	text, err := os.ReadFile(file)
	check(err)
	check(os.WriteFile(file, []byte(strings.Replace(string(text), "every 60", "every 1", 1)), 0o600))
	rates("the log every second")
	time.Sleep(2 * time.Second)
	a.kill()
	mb := func(n int64) float64 { return float64(n) / (1 << 20) }
	fmt.Printf("\nA full backup, with 16 clients\n  the data has %.0f MB and its indexes %.0f MB; the backup %.0f MB, and %.0f MB of log\n", mb(sizeOf(db, "")), mb(sizeOf(filepath.Join(a.folder, "main.idx"), "")), mb(sizeOf(glob(place+"/2*/data"), "")), mb(sizeOf(glob(place+"/2*/log"), "")))
	fmt.Printf("  it took %.1f s; commits: %.0f/s before, %.0f/s during it, never stopped for more than %.2f s\n", done.Sub(began).Seconds(), before, during, longest.Seconds())

	c := exec.Command(program, filepath.Join(folder, "new"), "--restore", place)
	c.Env = append(os.Environ(), "FIRECREST_BACKUP_KEY="+regexp.MustCompile(`[0-9a-f]{64}`).FindString(string(out)))
	began = time.Now()
	said, err := c.CombinedOutput()
	if err != nil {
		check(fmt.Errorf("%w %s", err, said))
	}
	fmt.Printf("  restored in %.1f s\n", time.Since(began).Seconds())
	b, _ := os.ReadFile(filepath.Join(folder, "new", "events.txt"))
	for _, l := range strings.Split(string(b), "\n") {
		if strings.Contains(l, "indexes made") {
			fmt.Println("  " + l)
		}
	}
}

func glob(pattern string) string {
	all, err := filepath.Glob(pattern)
	check(err)
	if len(all) == 0 {
		return pattern
	}
	return all[0]
}
