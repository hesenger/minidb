package server

import (
	"fmt"
	"os"
	ossignal "os/signal"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

// end asks the server to end, and does not wait for ever. The usual signal is SIGTERM: a program that
// a script started with `&` ignores SIGINT, and so does what it starts, such as these tests and their
// servers.
func (s *server) end(t *testing.T, by syscall.Signal) {
	t.Helper()
	if err := s.cmd.Process.Signal(by); err != nil {
		t.Error(err)
	}
	done := make(chan struct{})
	go func() { s.cmd.Wait(); close(done) }()
	select {
	case <-done:
		if got := s.cmd.ProcessState.Sys().(syscall.WaitStatus); !got.Signaled() || got.Signal() != by {
			t.Errorf("it ended with %v, and not by %v", s.cmd.ProcessState, by)
		}
	case <-time.After(20 * time.Second):
		t.Errorf("it still runs 20 seconds after %v", by)
		s.cmd.Process.Kill()
		<-done
	}
}

// A server ends at once when it is told to, whatever its clients do, and has every row that it confirmed.
func TestEnding(t *testing.T) {
	// What this process handles is not ignored by the servers that it starts.
	interrupts := make(chan os.Signal, 1)
	ossignal.Notify(interrupts, os.Interrupt)
	defer ossignal.Stop(interrupts)
	rounds := 25
	if testing.Short() {
		rounds = 3
	}
	t.Run("all", func(t *testing.T) {
		for w := range 16 {
			by := []syscall.Signal{syscall.SIGINT, syscall.SIGTERM}[w%2]
			t.Run(fmt.Sprintf("%v %d", by, w/2), func(t *testing.T) {
				t.Parallel()
				s := start(t, t.TempDir())
				exec1(t, s, "main", "CREATE TABLE t (id INT PRIMARY KEY)")
				var next, confirmed atomic.Int64
				for round := range rounds {
					// Some with clients that still write, and some just after the last one left.
					stop := make(chan struct{})
					var all sync.WaitGroup
					for range 4 {
						c := s.on(t, "main")
						all.Go(func() {
							for i := 0; round%2 == 0 || i < 5; i++ {
								if _, err := c.ExecContext(ctx, fmt.Sprintf("INSERT INTO t VALUES (%d)", next.Add(1))); err != nil {
									select {
									case <-stop:
									default:
										t.Error(err)
									}
									return
								}
								confirmed.Add(1)
							}
							c.Close()
						})
					}
					if round%2 == 0 {
						time.Sleep(time.Duration(round) * time.Millisecond)
					} else {
						all.Wait()
					}
					close(stop)
					s.end(t, by)
					all.Wait()
					s = start(t, s.folder)
					var rows int64
					if err := s.on(t, "main").QueryRowContext(ctx, "SELECT COUNT(*) FROM t").Scan(&rows); err != nil {
						t.Fatal(err)
					}
					if rows < confirmed.Load() {
						t.Fatalf("%d rows, and %d were confirmed", rows, confirmed.Load())
					}
				}
			})
		}
	})
}
