package main

import (
	"context"
	"fmt"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
)

func testLab(t *testing.T) *Lab {
	t.Helper()
	program, err := filepath.Abs("../minidb")
	if err != nil {
		t.Fatal(err)
	}
	l, err := newLab(t.TempDir(), program, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(l.Close)
	return l
}

func TestScenarios(t *testing.T) {
	files, err := filepath.Glob("scenarios/*.txt")
	if err != nil || len(files) == 0 {
		t.Fatal("no scenarios", err)
	}
	for _, f := range files {
		t.Run(strings.TrimSuffix(filepath.Base(f), ".txt"), func(t *testing.T) {
			t.Parallel()
			text, err := os.ReadFile(f)
			if err != nil {
				t.Fatal(err)
			}
			l := testLab(t)
			if err := l.Run(string(text)); err != nil {
				for _, e := range l.view().Events {
					t.Logf("%6.2fs %-5s %s", e.At, e.Kind, e.Text)
				}
				t.Fatal(err)
			}
			if l.bank.count() == 0 {
				t.Error("no transfer was made")
			}
		})
	}
}

// The same update from other versions: the one that began to take over by itself, and the one before
// this.
func TestUpdates(t *testing.T) {
	text, err := os.ReadFile("scenarios/update.txt")
	if err != nil {
		t.Fatal(err)
	}
	for _, commit := range []string{"71d273c", "8758887"} {
		t.Run(commit, func(t *testing.T) {
			t.Parallel()
			l := testLab(t)
			l.olderCommit = commit
			defer func() {
				for _, e := range l.view().Events {
					if e.Kind == "good" {
						t.Log(e.Text)
					}
				}
			}()
			if err := l.Run(string(text)); err != nil {
				for _, e := range l.view().Events {
					t.Logf("%6.2fs %-5s %s", e.At, e.Kind, e.Text)
				}
				t.Fatal(err)
			}
		})
	}
}

// A little of what `go run . -random 1h` does.
func TestRandom(t *testing.T) {
	for _, seed := range []uint64{1, 2, 3} {
		t.Run(fmt.Sprint(seed), func(t *testing.T) {
			t.Parallel()
			l := testLab(t)
			if err := l.Random(context.Background(), seed, 15*time.Second); err != nil {
				for _, e := range l.view().Events {
					t.Logf("%6.2fs %-5s %s", e.At, e.Kind, e.Text)
				}
				t.Fatal(err)
			}
		})
	}
}

// The checks are worth what they catch.
func TestChecksCatch(t *testing.T) {
	for name, q := range map[string]string{
		"a lost transfer":           "DELETE FROM done WHERE id = 3",
		"money from nowhere":        "UPDATE accounts SET v = 5000 WHERE id = 1",
		"a transfer no one made":    "INSERT INTO done VALUES (900000, 1, 2)",
		"an account that went away": "DELETE FROM accounts WHERE id = 7",
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			l := testLab(t)
			if err := l.Run("start A\nload 4\nexpect commits within 5s\nwait 300ms\nload 0"); err != nil {
				t.Fatal(err)
			}
			c, err := pgx.Connect(context.Background(), l.dsn(0))
			if err != nil {
				t.Fatal(err)
			}
			defer c.Close(context.Background())
			if tag, err := c.Exec(context.Background(), q); err != nil || tag.RowsAffected() != 1 {
				t.Fatal(tag, err)
			}
			if err := l.Do("check"); err == nil {
				t.Error("the check passed")
			}
		})
	}
}

func TestRecording(t *testing.T) {
	l := testLab(t)
	if err := l.Do("start A"); err != nil {
		t.Fatal(err)
	}
	l.Record()
	for _, line := range []string{"load 2", "wait 200ms", "kill A", "start A"} {
		if err := l.Do(line); err != nil {
			t.Fatal(err)
		}
	}
	if err := l.Save("../out"); err == nil {
		t.Error("saved outside the folder")
	}
	if err := l.Save("again"); err != nil {
		t.Fatal(err)
	}
	text, err := os.ReadFile(filepath.Join(l.scenarios, "again.txt"))
	if err != nil {
		t.Fatal(err)
	}
	for _, line := range []string{"start A\n", "load 2\n", "wait 200ms\n", "kill A\n"} {
		if !strings.Contains(string(text), line) {
			t.Errorf("no %q in:\n%s", line, text)
		}
	}
	if err := testLab(t).Run(string(text)); err != nil {
		t.Error(err)
	}
}

func TestOnlyThePage(t *testing.T) {
	h := handler(testLab(t))
	for _, c := range []struct {
		method, path, host, mark string
		want                     int
	}{
		{"GET", "/", "127.0.0.1:7070", "", 200},
		{"GET", "/state", "localhost:7070", "", 200},
		{"GET", "/state", "example.com:7070", "", 403},
		{"POST", "/do", "127.0.0.1:7070", "", 403},
		{"POST", "/do", "example.com:7070", "1", 403},
		{"POST", "/do", "127.0.0.1:7070", "1", 200},
	} {
		r := httptest.NewRequest(c.method, c.path, strings.NewReader("wait 1ms"))
		r.Host = c.host
		if c.mark != "" {
			r.Header.Set("X-Lab", c.mark)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != c.want {
			t.Errorf("%v: %d", c, w.Code)
		}
	}
}

func TestShowsWhatTheServerSays(t *testing.T) {
	l := testLab(t)
	if err := l.Do("start A"); err != nil {
		t.Fatal(err)
	}
	for end := time.Now().Add(5 * time.Second); ; time.Sleep(50 * time.Millisecond) {
		v := l.view()
		said := slices.ContainsFunc(v.Events, func(e Event) bool { return strings.HasPrefix(e.Text, "A says started: version ") })
		if said && len(v.Nodes) == 1 && len(v.Nodes[0].Alerts) == 1 && strings.HasPrefix(v.Nodes[0].Alerts[0], "backup: ") {
			return
		}
		if time.Now().After(end) {
			t.Fatalf("%+v %+v", v.Events, v.Nodes)
		}
	}
}

func TestSimulator(t *testing.T) {
	l := testLab(t)
	for _, kind := range []string{"arbiter", "later", "without", "by-hand"} {
		text, err := l.Simulate(context.Background(), kind, "7")
		if err != nil || !strings.Contains(text, "\t1\tserves clients\n") || strings.Contains(text, "WRONG") {
			t.Errorf("%s: %v\n%s", kind, err, text)
		}
		if again, _ := l.Simulate(context.Background(), kind, "7"); again != text {
			t.Errorf("%s: the same seed gives another run", kind)
		}
	}
	for _, bad := range [][2]string{{"arbiter", "1; ls"}, {"--help", "1"}} {
		if text, err := l.Simulate(context.Background(), bad[0], bad[1]); err == nil {
			t.Errorf("%v: %s", bad, text)
		}
	}
}

// A scenario that the page runs begins with nothing, whatever there was before.
func TestPlay(t *testing.T) {
	l := testLab(t)
	l.scenarios = "scenarios"
	if err := l.Run("start A\njoin B\nexpect B in-sync within 10s\nload 2\nexpect commits within 5s\nhand-over B\nexpect B leads within 5s\nkill A"); err != nil {
		t.Fatal(err)
	}
	if err := l.Play("hand-over"); err != nil {
		t.Fatal(err)
	}
	for end := time.Now().Add(60 * time.Second); ; time.Sleep(50 * time.Millisecond) {
		v := l.view()
		if v.Playing == "" {
			if last := v.Events[len(v.Events)-1]; last.Text != "scenario hand-over passed" || v.Broken != "" {
				t.Errorf("%v %s", last, v.Broken)
			}
			return
		}
		if time.Now().After(end) {
			t.Fatal("it does not end")
		}
	}
}
