package main

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"math/rand/v2"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
)

const (
	accounts = 100
	opening  = 1000
	// patience is how long a client waits for one transfer.
	patience = 5 * time.Second
)

// Bank is the load, and what has to be true of it. Clients move money between accounts, and each
// transfer also leaves a row in `done`. Whatever fails, the total never changes, a transfer that
// was confirmed is there, and the accounts are what the transfers in `done` make of them.
type Bank struct {
	// dsn says where client n connects now.
	dsn func(n int) string

	mu sync.Mutex
	// turn changes when everything begins again.
	turn    int
	clients []context.CancelFunc
	// at is how many clients each address has.
	at      map[string]int
	running sync.WaitGroup
	made    bool
	next    int
	// confirmed are the transfers whose commit was answered, and when.
	confirmed map[int]time.Time
	// lost went with every machine, because the backup did not have them yet.
	lost      int
	failed    int
	lastError string
	took      []time.Duration
	// last is when the last one was confirmed, or the load began, and stopped the longest time
	// without any since then.
	last    time.Time
	stopped time.Duration
}

func newBank(dsn func(int) string) *Bank {
	return &Bank{dsn: dsn, confirmed: map[int]time.Time{}, at: map[string]int{}}
}

// make creates the accounts, once.
func (b *Bank) make(ctx context.Context) error {
	b.mu.Lock()
	made := b.made
	b.mu.Unlock()
	if made {
		return nil
	}
	c, err := pgx.Connect(ctx, b.dsn(0))
	if err != nil {
		return err
	}
	defer c.Close(ctx)
	rows := make([]string, accounts)
	for i := range rows {
		rows[i] = fmt.Sprintf("(%d, %d)", i, opening)
	}
	for _, q := range []string{
		"CREATE TABLE accounts (id INT PRIMARY KEY, v INT)",
		"CREATE TABLE done (id INT PRIMARY KEY, source INT, target INT)",
		"INSERT INTO accounts VALUES " + strings.Join(rows, ", "),
	} {
		if _, err := c.Exec(ctx, q); err != nil {
			return err
		}
	}
	b.mu.Lock()
	b.made = true
	b.mu.Unlock()
	return nil
}

// Forget begins again, for servers without anything.
func (b *Bank) Forget() error {
	err := b.Set(0)
	b.mu.Lock()
	defer b.mu.Unlock()
	b.turn++
	b.made, b.next, b.confirmed = false, 0, map[int]time.Time{}
	b.lost, b.failed, b.lastError, b.took = 0, 0, "", nil
	return err
}

// Lose is for when every server is gone: until Restored nothing is looked at.
func (b *Bank) Lose() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.turn++
	b.made = false
}

// Restored compares a server that came back from a backup with what was confirmed until the last
// moment that the backup had. What was confirmed later may be gone, and is forgotten: it answers how
// many, and how long before the end the first of them was.
func (b *Bank) Restored(dsn string, until time.Time) (int, time.Duration, error) {
	ctx, cancel := context.WithTimeout(context.Background(), patience)
	defer cancel()
	c, err := pgx.Connect(ctx, dsn)
	if err != nil {
		return 0, 0, err
	}
	defer c.Close(ctx)
	rows, err := c.Query(ctx, "SELECT id FROM done")
	if err != nil {
		return 0, 0, err
	}
	ids, err := pgx.CollectRows(rows, pgx.RowTo[int])
	if err != nil {
		return 0, 0, err
	}
	there := map[int]bool{}
	for _, id := range ids {
		there[id] = true
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	lost, wrong := 0, 0
	var first, last time.Time
	for id, at := range b.confirmed {
		if at.After(last) {
			last = at
		}
		if there[id] {
			continue
		}
		if at.Before(until) {
			wrong++
			continue
		}
		if lost++; first.IsZero() || at.Before(first) {
			first = at
		}
		delete(b.confirmed, id)
	}
	b.made = true
	b.lost += lost
	if wrong > 0 {
		return lost, 0, fmt.Errorf("%d transfers were confirmed before the last moment of the backup and are not there", wrong)
	}
	if lost == 0 {
		return 0, 0, nil
	}
	return lost, last.Sub(first), nil
}

// Set changes how many clients make transfers.
func (b *Bank) Set(clients int) error {
	if clients < 0 || clients > 50 {
		return errors.New("from 0 to 50 clients")
	}
	if clients > 0 {
		ctx, cancel := context.WithTimeout(context.Background(), patience)
		defer cancel()
		if err := b.make(ctx); err != nil {
			return err
		}
	}
	b.mu.Lock()
	b.last, b.stopped = time.Now(), 0
	for len(b.clients) < clients {
		ctx, cancel := context.WithCancel(context.Background())
		n := len(b.clients)
		b.clients = append(b.clients, cancel)
		b.running.Go(func() { b.work(ctx, n) })
	}
	gone := b.clients[clients:]
	b.clients = b.clients[:clients]
	b.mu.Unlock()
	for _, cancel := range gone {
		cancel()
	}
	if clients == 0 {
		b.running.Wait()
	}
	return nil
}

func (b *Bank) size() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return len(b.clients)
}

func (b *Bank) count() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return len(b.confirmed)
}

// longestStop is the longest time without a confirmed transfer since the load changed.
func (b *Bank) longestStop() time.Duration {
	b.mu.Lock()
	defer b.mu.Unlock()
	return max(b.stopped, time.Since(b.last))
}

func (b *Bank) connectedTo(address string) int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.at[address]
}

// work is one client: it goes on until it is told to stop, and connects again after an error.
func (b *Bank) work(stop context.Context, n int) {
	var c *pgx.Conn
	address := ""
	count := func(by int) {
		b.mu.Lock()
		b.at[address] += by
		b.mu.Unlock()
	}
	defer func() {
		if c != nil {
			c.Close(context.Background())
			count(-1)
		}
	}()
	for stop.Err() == nil {
		// The transfer in course ends by itself, so that no answer is lost only because the load stopped.
		ctx, cancel := context.WithTimeout(context.Background(), patience)
		err := func() error {
			if c == nil {
				var err error
				if c, err = pgx.Connect(ctx, b.dsn(n)); err != nil {
					c = nil
					return err
				}
				address = fmt.Sprintf("%s:%d", c.Config().Host, c.Config().Port)
				count(1)
			}
			return b.transfer(ctx, c)
		}()
		cancel()
		if err != nil {
			b.mu.Lock()
			b.failed++
			b.lastError = err.Error()
			b.mu.Unlock()
			if c != nil && c.IsClosed() {
				c = nil
				count(-1)
			}
			select {
			case <-stop.Done():
			case <-time.After(50 * time.Millisecond):
			}
		}
	}
}

var errMoved = errors.New("the account changed meanwhile")

func (b *Bank) transfer(ctx context.Context, c *pgx.Conn) error {
	b.mu.Lock()
	id := b.next
	b.next++
	b.mu.Unlock()
	from := rand.IntN(accounts)
	to := (from + 1 + rand.IntN(accounts-1)) % accounts
	began := time.Now()
	tx, err := c.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	if _, err := tx.Exec(ctx, "INSERT INTO done VALUES ($1, $2, $3)", id, from, to); err != nil {
		return err
	}
	// Always in the same order, so that transfers wait for each other but never in a circle.
	first, second, by := from, to, -1
	if to < from {
		first, second, by = to, from, 1
	}
	if err := add(ctx, tx, first, by); err != nil {
		return err
	}
	if err := add(ctx, tx, second, -by); err != nil {
		return err
	}
	if err := tx.Commit(ctx); err != nil {
		return err
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	b.confirmed[id] = time.Now()
	b.took = append(b.took, time.Since(began))
	b.stopped = max(b.stopped, time.Since(b.last))
	b.last = time.Now()
	return nil
}

// add changes an account. SET has no arithmetic, so it reads first, and tries again when someone
// changed the account in between.
func add(ctx context.Context, tx pgx.Tx, id, by int) error {
	for range 100 {
		var v int
		if err := tx.QueryRow(ctx, "SELECT v FROM accounts WHERE id = $1", id).Scan(&v); err != nil {
			return err
		}
		tag, err := tx.Exec(ctx, "UPDATE accounts SET v = $1 WHERE id = $2 AND v = $3", v+by, id, v)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 1 {
			return nil
		}
	}
	return errMoved
}

// Glance is the cheap check made all the time, while transfers go on.
func (b *Bank) Glance(ctx context.Context) error {
	b.mu.Lock()
	turn := b.turn
	b.mu.Unlock()
	err := b.glance(ctx)
	b.mu.Lock()
	defer b.mu.Unlock()
	if turn != b.turn {
		return nil
	}
	return err
}

func (b *Bank) glance(ctx context.Context) error {
	b.mu.Lock()
	made, before := b.made, len(b.confirmed)
	b.mu.Unlock()
	if !made {
		return nil
	}
	c, err := pgx.Connect(ctx, b.dsn(0))
	if err != nil {
		return unknown{err}
	}
	defer c.Close(ctx)
	var n, total, done int
	if err := c.QueryRow(ctx, "SELECT COUNT(*), SUM(v) FROM accounts").Scan(&n, &total); err != nil {
		return unknown{err}
	}
	if n != accounts || total != accounts*opening {
		return fmt.Errorf("%d accounts with %d in all, instead of %d with %d", n, total, accounts, accounts*opening)
	}
	if err := c.QueryRow(ctx, "SELECT COUNT(*) FROM done").Scan(&done); err != nil {
		return unknown{err}
	}
	if done < before {
		return fmt.Errorf("%d transfers were confirmed and only %d are there", before, done)
	}
	return nil
}

// unknown is a check that could not be made, which says nothing about the data.
type unknown struct{ error }

// Audit stops the transfers, compares everything and lets them go on.
func (b *Bank) Audit() error {
	clients := b.size()
	if err := b.Set(0); err != nil {
		return err
	}
	err := b.auditAt(b.dsn(0))
	if clients > 0 {
		if again := b.Set(clients); err == nil {
			err = again
		}
	}
	return err
}

// auditAt compares everything in one server. It may have just started.
func (b *Bank) auditAt(dsn string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	if err := b.make(ctx); err != nil {
		return err
	}
	c, err := pgx.Connect(ctx, dsn)
	for err != nil && ctx.Err() == nil && strings.Contains(err.Error(), "57P03") {
		time.Sleep(50 * time.Millisecond)
		c, err = pgx.Connect(ctx, dsn)
	}
	if err != nil {
		return err
	}
	defer c.Close(ctx)
	want := make([]int, accounts)
	for i := range want {
		want[i] = opening
	}
	there := map[int]bool{}
	rows, err := c.Query(ctx, "SELECT id, source, target FROM done")
	if err != nil {
		return err
	}
	var id, from, to int
	if _, err := pgx.ForEachRow(rows, []any{&id, &from, &to}, func() error {
		there[id] = true
		want[from]--
		want[to]++
		return nil
	}); err != nil {
		return err
	}
	b.mu.Lock()
	lost := 0
	for id := range b.confirmed {
		if !there[id] {
			lost++
		}
	}
	started := b.next
	b.mu.Unlock()
	if lost > 0 {
		return fmt.Errorf("%d confirmed transfers are not there", lost)
	}
	if len(there) > started {
		return fmt.Errorf("%d transfers are there and only %d began", len(there), started)
	}
	rows, err = c.Query(ctx, "SELECT id, v FROM accounts")
	if err != nil {
		return err
	}
	var v int
	seen := 0
	if _, err := pgx.ForEachRow(rows, []any{&id, &v}, func() error {
		seen++
		if want[id] != v {
			return fmt.Errorf("account %d has %d, and its transfers make %d", id, v, want[id])
		}
		return nil
	}); err != nil {
		return err
	}
	if seen != accounts {
		return fmt.Errorf("%d accounts instead of %d", seen, accounts)
	}
	return nil
}

// LoadView is what the page shows of the load. Half and Most are the median and the 95% of what
// transfers took since the last view, in milliseconds.
type LoadView struct {
	Clients   int     `json:"clients"`
	Confirmed int     `json:"confirmed"`
	Lost      int     `json:"lost"`
	Failed    int     `json:"failed"`
	LastError string  `json:"lastError"`
	Half      float64 `json:"half"`
	Most      float64 `json:"most"`
	Fresh     int     `json:"fresh"`
	at        map[string]int
}

func (b *Bank) view() LoadView {
	b.mu.Lock()
	defer b.mu.Unlock()
	v := LoadView{Clients: len(b.clients), Confirmed: len(b.confirmed), Lost: b.lost, Failed: b.failed, LastError: b.lastError, Fresh: len(b.took), at: maps.Clone(b.at)}
	if len(b.took) > 0 {
		slices.Sort(b.took)
		v.Half = float64(b.took[len(b.took)/2].Microseconds()) / 1000
		v.Most = float64(b.took[len(b.took)*95/100].Microseconds()) / 1000
	}
	b.took = nil
	return v
}
