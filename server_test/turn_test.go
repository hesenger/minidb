package server

import (
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

// Clients that change rows of their own are served in order of arrival, also while there are checkpoints,
// and the commits that wait together reach the disk together.
func TestWritersTakeTurns(t *testing.T) {
	t.Parallel()
	s := start(t, t.TempDir())
	const clients = 16
	exec1(t, s, "main", "CREATE TABLE t (id INT PRIMARY KEY, x TEXT)")
	for i := range clients {
		exec1(t, s, "main", fmt.Sprintf("INSERT INTO t VALUES (%d, '')", i))
	}
	work := func(n int, long time.Duration) []int {
		done := make([]int, n)
		var all sync.WaitGroup
		end := time.Now().Add(long)
		for i := range n {
			c := s.on(t, "main")
			all.Go(func() {
				defer c.Close()
				for time.Now().Before(end) {
					if _, err := c.ExecContext(ctx, "UPDATE t SET x = @p1 WHERE id = @p2", strings.Repeat("x", 3000), i); err != nil {
						t.Error(err)
						return
					}
					done[i]++
				}
			})
		}
		all.Wait()
		return done
	}
	one := work(1, 2*time.Second)[0]
	many := work(clients, 8*time.Second)
	total := 0
	for _, n := range many {
		total += n
	}
	t.Logf("%d a second by one client, %d by %d: %v", one/2, total/8, clients, many)
	if slices.Min(many)*2 < slices.Max(many) {
		t.Error("some waited much more than others")
	}
	if total/8 < 3*one/2 {
		t.Error("the commits of many clients do not share the disk")
	}
}
