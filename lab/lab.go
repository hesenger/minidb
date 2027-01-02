package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
)

// Event is something that happened, for the timeline.
type Event struct {
	At   float64 `json:"at"`
	Kind string  `json:"kind"`
	Text string  `json:"text"`
}

// Point is one moment of the chart.
type Point struct {
	At   float64 `json:"at"`
	Rate float64 `json:"rate"`
}

// Lab runs servers and does to them what the commands say. Buttons, scenarios and tests all use the
// same commands.
type Lab struct {
	folder, program, scenarios string
	// sim is the simulator of the decisions, a program of its own.
	sim   string
	began time.Time
	bank  *Bank
	// olderCommit is the one that `version older` runs. What starts is the program of new nodes.
	olderCommit, starts string
	// newest is the version of the program of the lab.
	newest string
	// arbiter is the one of the cluster, when it has one.
	arbiter Arbiter

	// place and key are of the backups, when there are any.
	place, key string

	// one makes the commands wait for each other.
	one sync.Mutex

	mu    sync.Mutex
	nodes []*Node
	// runs is how many times everything began again.
	runs   int
	events []Event
	points []Point
	load   LoadView
	views  []NodeView
	backup BackupView
	// broken is the first check that failed. It stays: a wrong moment is a bug even if it passes.
	broken  string
	checked float64
	// A recording, as the lines of a scenario.
	recording bool
	lines     []string
	lastLine  time.Time
	playing   string

	stop context.CancelFunc
	done sync.WaitGroup
}

func newLab(folder, program, scenarios string) (*Lab, error) {
	l := &Lab{folder: folder, program: program, sim: filepath.Join(filepath.Dir(program), "sim"), scenarios: scenarios, olderCommit: olderCommit, starts: program, began: time.Now()}
	said, err := exec.Command(program, "--version").Output()
	if err != nil {
		return nil, err
	}
	l.newest = strings.TrimSpace(string(said))
	if _, err := l.addNode("A"); err != nil {
		return nil, err
	}
	l.bank = newBank(l.dsn)
	ctx, stop := context.WithCancel(context.Background())
	l.stop = stop
	l.done.Go(func() { l.watch(ctx) })
	l.done.Go(func() { l.inspect(ctx) })
	return l, nil
}

// Close ends the load and every server.
func (l *Lab) Close() {
	l.stop()
	l.done.Wait()
	for _, n := range l.all() {
		n.Kill()
	}
	l.bank.Set(0)
	l.arbiter.close()
}

func (l *Lab) addNode(name string) (*Node, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	n, err := newNode(name, filepath.Join(l.folder, strconv.Itoa(l.runs)), l.starts)
	if err != nil {
		return nil, err
	}
	l.nodes = append(l.nodes, n)
	return n, nil
}

func (l *Lab) all() []*Node {
	l.mu.Lock()
	defer l.mu.Unlock()
	return slices.Clone(l.nodes)
}

func (l *Lab) node(name string) (*Node, error) {
	for _, n := range l.all() {
		if strings.EqualFold(n.Name, name) {
			return n, nil
		}
	}
	return nil, fmt.Errorf("no node %q", name)
}

// leader is the node that leads, as the newest epoch that any of them wrote down says, or the
// first one. It may be down.
func (l *Lab) leader() *Node {
	all := l.all()
	number, newest := 0, 0
	for _, n := range all {
		if epoch := n.knows("epoch"); epoch > newest {
			newest, number = epoch, n.knows("leader")
		}
	}
	for _, n := range all {
		if number > 0 && n.number() == number {
			return n
		}
	}
	return all[0]
}

// dsn is where client n connects: to any node that runs, each to another one. The ones that do not
// lead pass their clients on.
func (l *Lab) dsn(n int) string {
	var there []*Node
	for _, node := range l.all() {
		if node.state() == "running" && (node.number() > 0 || node == l.leader()) {
			there = append(there, node)
		}
	}
	if len(there) == 0 {
		return l.leader().dsn()
	}
	return there[n%len(there)].dsn()
}

// forget stops everything and begins again with one node that never ran. The files of before stay
// until the lab ends.
func (l *Lab) forget() error {
	l.bank.Set(0)
	for _, n := range l.all() {
		if n.state() != "stopped" {
			if err := n.Kill(); err != nil {
				return err
			}
		}
	}
	l.arbiter.close()
	l.mu.Lock()
	l.nodes, l.starts, l.place, l.key = nil, l.program, "", ""
	l.runs++
	l.mu.Unlock()
	if _, err := l.addNode("A"); err != nil {
		return err
	}
	return l.bank.Forget()
}

var keyLine = regexp.MustCompile(`(?m)^    ([0-9a-f]{64})$`)

// backUp turns the backups of the cluster on, to a folder that is not of any node.
func (l *Lab) backUp() error {
	n := l.leader()
	place := filepath.Join(l.folder, strconv.Itoa(l.runs), "backups")
	out, err := exec.Command(n.program, n.folder, "--backup", place).CombinedOutput()
	if err != nil {
		return errors.New(strings.TrimSpace(string(out)))
	}
	if key := keyLine.FindStringSubmatch(string(out)); key != nil {
		l.mu.Lock()
		l.place, l.key = place, key[1]
		l.mu.Unlock()
	}
	// Once a minute is too slow to watch.
	file := filepath.Join(n.folder, "backup.txt")
	text, err := os.ReadFile(file)
	if err != nil {
		return err
	}
	text = regexp.MustCompile(`(?m)^every .*$`).ReplaceAll(text, []byte("every 1"))
	if err := os.WriteFile(file+".lab", text, 0o600); err != nil {
		return err
	}
	return os.Rename(file+".lab", file)
}

// BackupView is what the leader says of the backups. Until is the last moment in them.
type BackupView struct {
	On      bool      `json:"on"`
	Ready   bool      `json:"ready"`
	Until   time.Time `json:"until"`
	Behind  int64     `json:"behind"`
	Problem string    `json:"problem"`
}

func (l *Lab) backups(ctx context.Context) BackupView {
	l.mu.Lock()
	v := BackupView{On: l.key != ""}
	l.mu.Unlock()
	leader := l.leader()
	if !v.On || leader.state() != "running" {
		return v
	}
	ctx, cancel := context.WithTimeout(ctx, 400*time.Millisecond)
	defer cancel()
	c, err := pgx.Connect(ctx, leader.dsn())
	if err != nil {
		return v
	}
	defer c.Close(ctx)
	var full, until, problem *string
	if c.QueryRow(ctx, "SELECT full_at, entry_at, behind, problem FROM sys_backups").Scan(&full, &until, &v.Behind, &problem) != nil {
		return v
	}
	if until != nil {
		v.Until, _ = time.Parse(time.RFC3339, *until)
	}
	if problem != nil {
		v.Problem = *problem
	}
	v.Ready = full != nil && !v.Until.IsZero()
	return v
}

// loseAll is the day when every machine is lost at once, with the load on. What is left is the place
// of the backups and the key, and one new machine starts from them.
func (l *Lab) loseAll() error {
	had := l.backups(context.Background())
	if !had.Ready {
		return errors.New("there is no backup yet, and everything would be lost")
	}
	l.tell("down", "every machine lost")
	for _, n := range l.all() {
		if n.state() != "stopped" {
			if err := n.Kill(); err != nil {
				return err
			}
		}
	}
	l.bank.Lose()
	clients := l.bank.size()
	if err := l.bank.Set(0); err != nil {
		return err
	}
	l.arbiter.close()
	for _, n := range l.all() {
		if err := os.RemoveAll(n.folder); err != nil {
			return err
		}
	}
	began := time.Now()
	l.mu.Lock()
	place, key := l.place, l.key
	l.nodes, l.place, l.key = nil, "", ""
	l.runs++
	l.mu.Unlock()
	n, err := l.addNode("A")
	if err != nil {
		return err
	}
	cmd := exec.Command(n.program, n.folder, "--restore", place)
	cmd.Env = append(os.Environ(), "FIRECREST_BACKUP_KEY="+key)
	if out, err := cmd.CombinedOutput(); err != nil {
		return errors.New(strings.TrimSpace(string(out)))
	}
	if err := n.Start(""); err != nil {
		return err
	}
	took := time.Since(began)
	lost, span, err := l.bank.Restored(n.dsn(), had.Until)
	if err != nil {
		return err
	}
	l.tell("up", "A restored from the backup in %s; without the last %s before the end, which had %d transfers", took.Round(10*time.Millisecond), span.Round(10*time.Millisecond), lost)
	return l.bank.Set(clients)
}

// sweep removes the files of every time before this one.
func (l *Lab) sweep() error {
	l.mu.Lock()
	defer l.mu.Unlock()
	for i := range l.runs {
		if err := os.RemoveAll(filepath.Join(l.folder, strconv.Itoa(i))); err != nil {
			return err
		}
	}
	return nil
}

// member is a row of sys_nodes.
type member struct {
	Node   int
	Role   string
	State  string
	Behind int64
}

// members asks the leader who is in the cluster. No answer is no members.
func (l *Lab) members(ctx context.Context) map[int]member {
	out := map[int]member{}
	leader := l.leader()
	if leader.state() != "running" || leader.number() == 0 {
		return out
	}
	ctx, cancel := context.WithTimeout(ctx, 400*time.Millisecond)
	defer cancel()
	c, err := pgx.Connect(ctx, leader.dsn())
	if err != nil {
		return out
	}
	defer c.Close(ctx)
	rows, err := c.Query(ctx, "SELECT node, role, state, behind FROM sys_nodes")
	if err != nil {
		return out
	}
	all, err := pgx.CollectRows(rows, pgx.RowToStructByPos[member])
	if err != nil {
		return map[int]member{}
	}
	for _, m := range all {
		out[m.Node] = m
	}
	return out
}

// join starts a new node in the cluster, making it the first time.
func (l *Lab) join(name string) error {
	if strings.EqualFold(name, "A") {
		return errors.New("the first node cannot join itself")
	}
	n, err := l.node(name)
	if err != nil {
		if !nodeName.MatchString(name) {
			return errors.New("a node is B, C or D")
		}
		if n, err = l.addNode(name); err != nil {
			return err
		}
	}
	token, err := l.leader().Token()
	if err != nil {
		return err
	}
	return n.Start(token)
}

// version says which program the nodes run that were not started yet: the older or this one.
func (l *Lab) version(which string) error {
	program := l.program
	switch which {
	case "older":
		var err error
		if program, err = buildOlder("..", l.olderCommit); err != nil {
			return err
		}
	case "this":
	default:
		return errors.New("a version is older or this")
	}
	l.mu.Lock()
	l.starts = program
	l.mu.Unlock()
	for _, n := range l.all() {
		if n.state() == "stopped" {
			if err := n.install(program); err != nil {
				return err
			}
		}
	}
	l.tell("up", "new nodes run the %s version", which)
	return nil
}

// update is what a person does to give a node that follows a new program.
func (l *Lab) update(n *Node) error {
	leader := l.leader()
	if n.number() > 0 && n == leader && len(l.all()) > 1 {
		return errors.New("it leads; hand over first")
	}
	if n != leader {
		if err := leader.order("--drain", strconv.Itoa(n.number())); err != nil {
			return err
		}
	}
	if n.state() != "stopped" {
		if err := n.Kill(); err != nil {
			return err
		}
	}
	if err := n.install(l.program); err != nil {
		return err
	}
	if err := n.Start(""); err != nil {
		return err
	}
	l.tell("up", "%s updated", n.Name)
	return nil
}

// putAway stops a node that is not in the cluster any more. Another can take its name.
func (l *Lab) putAway(n *Node) error {
	if n.state() != "stopped" {
		if err := n.Kill(); err != nil {
			return err
		}
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	l.nodes = slices.DeleteFunc(l.nodes, func(m *Node) bool { return m == n })
	return os.Rename(n.folder, fmt.Sprintf("%s-removed-%d", n.folder, time.Now().UnixNano()))
}

// fill writes to a database that the load does not use. After some 100 MB the log does not go back
// to the beginning any more, and a node that joins gets a copy of the files.
func (l *Lab) fill(megabytes int) error {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	c, err := pgx.Connect(ctx, l.leader().dsn())
	if err != nil {
		return err
	}
	defer c.Close(ctx)
	name := fmt.Sprintf("filler%d", time.Now().UnixNano())
	if _, err := c.Exec(ctx, "CREATE DATABASE "+name); err != nil {
		return err
	}
	d, err := pgx.Connect(ctx, strings.Replace(l.leader().dsn(), "/main?", "/"+name+"?", 1))
	if err != nil {
		return err
	}
	defer d.Close(ctx)
	if _, err := d.Exec(ctx, "CREATE TABLE filler (id INT PRIMARY KEY, x TEXT)"); err != nil {
		return err
	}
	for m := range megabytes {
		rows := make([]string, 340)
		for i := range rows {
			rows[i] = fmt.Sprintf("(%d, '%s')", m*len(rows)+i, strings.Repeat("x", 3000))
		}
		if _, err := d.Exec(ctx, "INSERT INTO filler VALUES "+strings.Join(rows, ", ")); err != nil {
			return err
		}
	}
	return nil
}

var nodeName = regexp.MustCompile(`^[B-D]$`)

// compare opens what a node has on its disk, as it would be if the machine stopped now, as a
// server of its own, and looks for every confirmed transfer in it.
func (l *Lab) compare(name string) error {
	n, err := l.node(name)
	if err != nil {
		return err
	}
	clients := l.bank.size()
	if err := l.bank.Set(0); err != nil {
		return err
	}
	defer l.bank.Set(clients)
	frozen := n.state() == "running"
	if frozen {
		if err := n.Pause(); err != nil {
			return err
		}
	}
	folder, err := os.MkdirTemp(l.folder, "copy")
	if err != nil {
		return err
	}
	defer os.RemoveAll(folder)
	err = os.CopyFS(filepath.Join(folder, name), os.DirFS(n.folder))
	if frozen {
		err = errors.Join(err, n.Resume())
	}
	if err != nil {
		return err
	}
	twin, err := newNode(name, folder, n.program)
	if err != nil {
		return err
	}
	if err := twin.leadAlone(); err != nil {
		return err
	}
	if err := twin.Start(""); err != nil {
		return err
	}
	defer twin.Kill()
	return l.bank.auditAt(twin.dsn())
}

func (l *Lab) now() float64 { return time.Since(l.began).Seconds() }

func (l *Lab) tell(kind, format string, args ...any) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.events = append(l.events, Event{l.now(), kind, fmt.Sprintf(format, args...)})
	if len(l.events) > 500 {
		l.events = l.events[len(l.events)-500:]
	}
}

// watch measures, twice a second, and tells when a server ends by itself.
func (l *Lab) watch(ctx context.Context) {
	last := time.Now()
	was := map[string]string{}
	for {
		select {
		case <-ctx.Done():
			return
		case <-time.After(500 * time.Millisecond):
		}
		var views []NodeView
		members := l.members(ctx)
		for _, n := range l.all() {
			for _, text := range n.news() {
				l.tell("node", "%s says %s", n.Name, text)
			}
			v := n.view()
			if m, ok := members[v.Number]; ok {
				v.Role, v.Copy, v.Behind = m.Role, m.State, m.Behind
			}
			if was[v.Name] == "running" && v.State == "stopped" && !v.killed {
				l.tell("wrong", "%s ended by itself: %s", v.Name, v.Said)
			}
			was[v.Name] = v.State
			views = append(views, v)
		}
		backup := l.backups(ctx)
		load := l.bank.view()
		for i := range views {
			views[i].Clients = load.at[views[i].Address]
		}
		now := time.Now()
		rate := float64(load.Fresh) / now.Sub(last).Seconds()
		last = now
		l.mu.Lock()
		l.views, l.load, l.backup = views, load, backup
		l.points = append(l.points, Point{l.now(), rate})
		if len(l.points) > 240 {
			l.points = l.points[len(l.points)-240:]
		}
		l.mu.Unlock()
	}
}

// inspect looks at the data once a second.
func (l *Lab) inspect(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case <-time.After(time.Second):
		}
		look, cancel := context.WithTimeout(ctx, patience)
		err := l.bank.Glance(look)
		cancel()
		l.judge(err)
	}
}

func (l *Lab) judge(err error) {
	var u unknown
	if errors.As(err, &u) {
		return
	}
	if err != nil {
		l.tell("wrong", "%v", err)
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	l.checked = l.now()
	if err != nil && l.broken == "" {
		l.broken = err.Error()
	}
}

func (l *Lab) brokenBy() error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.broken != "" {
		return errors.New(l.broken)
	}
	return nil
}

// Do runs one command and records it.
func (l *Lab) Do(line string) error {
	words := strings.Fields(line)
	if len(words) == 0 || strings.HasPrefix(words[0], "#") {
		return nil
	}
	l.one.Lock()
	defer l.one.Unlock()
	began := time.Now()
	err := l.do(words)
	if err != nil {
		l.tell("error", "%s: %v", strings.Join(words, " "), err)
		return fmt.Errorf("%s: %w", strings.Join(words, " "), err)
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.recording {
		if gap := began.Sub(l.lastLine).Round(100 * time.Millisecond); gap > 0 {
			l.lines = append(l.lines, "wait "+gap.String())
		}
		l.lines = append(l.lines, strings.Join(words, " "))
		l.lastLine = time.Now()
	}
	return nil
}

func (l *Lab) do(words []string) error {
	switch verb := words[0]; {
	case verb == "start" || verb == "kill" || verb == "pause" || verb == "resume":
		if len(words) != 2 {
			return errors.New("which node?")
		}
		n, err := l.node(words[1])
		if err != nil {
			return err
		}
		switch verb {
		case "start":
			if err := n.Start(""); err != nil {
				return err
			}
			l.tell("up", "%s started", n.Name)
		case "kill":
			if n.state() == "stopped" {
				return errors.New("it is not running")
			}
			l.tell("down", "%s killed", n.Name)
			return n.Kill()
		case "pause":
			l.tell("down", "%s paused", n.Name)
			return n.Pause()
		case "resume":
			l.tell("up", "%s resumed", n.Name)
			return n.Resume()
		}
		return nil
	case verb == "join" && len(words) == 2:
		if err := l.join(words[1]); err != nil {
			return err
		}
		l.tell("up", "%s started, to join", words[1])
		return nil
	case verb == "hand-over" && len(words) == 2:
		n, err := l.node(words[1])
		if err != nil {
			return err
		}
		from := l.leader()
		if err := from.order("--hand-over", strconv.Itoa(n.number())); err != nil {
			return err
		}
		l.tell("up", "%s leads, handed over by %s", n.Name, from.Name)
		return nil
	case verb == "version" && len(words) == 2:
		return l.version(words[1])
	case (verb == "update" || verb == "install") && len(words) == 2:
		n, err := l.node(words[1])
		if err != nil {
			return err
		}
		if verb == "install" {
			l.tell("up", "%s has the new program, for when it starts again", n.Name)
			return n.install(l.program)
		}
		return l.update(n)
	case (verb == "drain" || verb == "remove") && len(words) == 2:
		n, err := l.node(words[1])
		if err != nil {
			return err
		}
		if err := l.leader().order("--"+verb, strconv.Itoa(n.number())); err != nil {
			return err
		}
		if verb == "drain" {
			l.tell("up", "%s left out: commits do not wait for it until it starts again", n.Name)
			return nil
		}
		l.tell("down", "%s removed from the cluster", n.Name)
		return l.putAway(n)
	case verb == "backup" && len(words) == 1:
		if err := l.backUp(); err != nil {
			return err
		}
		l.tell("up", "backups on, every second")
		return nil
	case verb == "lose-everything" && len(words) == 1:
		return l.loseAll()
	case verb == "fill" && len(words) == 2:
		megabytes, err := strconv.Atoi(words[1])
		if err != nil || megabytes < 1 || megabytes > 1000 {
			return errors.New("how many megabytes, up to 1000?")
		}
		if err := l.fill(megabytes); err != nil {
			return err
		}
		l.tell("load", "%d MB written to another database", megabytes)
		return nil
	case verb == "promote" && len(words) == 2:
		n, err := l.node(words[1])
		if err != nil {
			return err
		}
		if err := n.order("--promote", "--sure"); err != nil {
			return err
		}
		l.arbiter.close()
		l.tell("up", "%s promoted by hand", n.Name)
		return nil
	case verb == "arbiter" && len(words) == 2:
		if err := l.arbitrate(words[1]); err != nil {
			return err
		}
		switch words[1] {
		case "works":
			l.tell("up", "arbiter works")
		case "away":
			l.tell("down", "arbiter away")
		case "deaf":
			l.tell("down", "arbiter deaf: it does what it is asked, and its answers get lost")
		}
		return nil
	case verb == "load" && len(words) == 2:
		clients, err := strconv.Atoi(words[1])
		if err != nil {
			return err
		}
		if err := l.bank.Set(clients); err != nil {
			return err
		}
		l.tell("load", "%d clients", clients)
		return nil
	case verb == "check" && len(words) == 2:
		if err := l.compare(words[1]); err != nil {
			return err
		}
		l.tell("good", "%s alone has everything confirmed: %d transfers", words[1], l.bank.count())
		return nil
	case verb == "check" && len(words) == 1:
		err := l.bank.Audit()
		if err == nil {
			err = l.brokenBy()
		}
		if err == nil {
			l.tell("good", "everything confirmed is there: %d transfers", l.bank.count())
		}
		return err
	case verb == "wait" && len(words) == 2:
		d, err := time.ParseDuration(words[1])
		if err != nil || d < 0 || d > time.Hour {
			return errors.New("a time such as 2s or 500ms")
		}
		time.Sleep(d)
		return nil
	case verb == "expect":
		return l.expect(words[1:])
	}
	return errors.New("unknown command")
}

// expect waits for something to become true: `commits within 5s`, `A running within 3s`, `B in-sync
// within 10s`, `B behind within 10s`, `B leads within 10s`, `B has-clients within
// 5s`, `B got-a-copy within 10s`, `B updated within 10s`, `backup ready within 10s` or `arbiter ready within 10s`. Or makes sure that it does not: `no commits for 2s`. And
// `stops under 2s` looks back: since the load changed, commits never stopped for that long.
func (l *Lab) expect(words []string) error {
	if len(words) == 4 && words[0] == "no" && words[1] == "commits" && words[2] == "for" {
		d, err := time.ParseDuration(words[3])
		if err != nil {
			return err
		}
		before := l.bank.count()
		time.Sleep(d)
		if n := l.bank.count() - before; n > 0 {
			return fmt.Errorf("%d commits", n)
		}
		return nil
	}
	if len(words) == 3 && words[0] == "stops" && words[1] == "under" {
		d, err := time.ParseDuration(words[2])
		if err != nil {
			return err
		}
		if longest := l.bank.longestStop(); longest >= d {
			return fmt.Errorf("no transfer was confirmed for %s", longest.Round(time.Millisecond))
		} else {
			l.tell("good", "never more than %s without a confirmed transfer", longest.Round(time.Millisecond))
		}
		return nil
	}
	at := slices.Index(words, "within")
	if at < 1 || at != len(words)-2 {
		return errors.New("expect SOMETHING within TIME")
	}
	limit, err := time.ParseDuration(words[at+1])
	if err != nil {
		return err
	}
	var is func() bool
	switch what := words[:at]; {
	case len(what) == 1 && what[0] == "commits":
		before := l.bank.count()
		is = func() bool { return l.bank.count() > before }
	case len(what) == 2 && what[0] == "backup" && what[1] == "ready":
		is = func() bool { return l.backups(context.Background()).Ready }
	case len(what) == 2 && what[0] == "arbiter" && what[1] == "ready":
		is = func() bool { return l.arbiter.view().Has != "" }
	case len(what) == 2:
		n, err := l.node(what[0])
		if err != nil {
			return err
		}
		switch what[1] {
		case "running", "paused", "stopped":
			is = func() bool { return n.state() == what[1] }
		case "in-sync", "behind":
			is = func() bool {
				m, ok := l.members(context.Background())[n.number()]
				return ok && (m.State == "in sync") == (what[1] == "in-sync")
			}
		case "got-a-copy":
			is = func() bool {
				text, _ := os.ReadFile(filepath.Join(n.folder, "events.txt"))
				return strings.Contains(string(text), "\tcopied\t")
			}
		case "updated":
			is = func() bool {
				v := n.view()
				return v.State == "running" && v.Program == l.newest
			}
		case "has-clients":
			is = func() bool { return l.bank.connectedTo(n.addr()) > 0 }
		case "leads":
			is = func() bool { return l.members(context.Background())[n.number()].Role == "leader" }
		default:
			return fmt.Errorf("unknown state %s", what[1])
		}
	default:
		return errors.New("unknown expectation")
	}
	for end := time.Now().Add(limit); ; time.Sleep(20 * time.Millisecond) {
		if is() {
			return nil
		}
		if time.Now().After(end) {
			return fmt.Errorf("not in %s", limit)
		}
	}
}

// Run does every line of a scenario, and ends with a check.
func (l *Lab) Run(text string) error {
	for i, line := range strings.Split(text, "\n") {
		if err := l.Do(line); err != nil {
			return fmt.Errorf("line %d: %w", i+1, err)
		}
	}
	return l.Do("check")
}

var scenarioName = regexp.MustCompile(`^[a-z0-9-]{1,40}$`)

func (l *Lab) scenarioNames() []string {
	files, _ := filepath.Glob(filepath.Join(l.scenarios, "*.txt"))
	names := []string{}
	for _, f := range files {
		names = append(names, strings.TrimSuffix(filepath.Base(f), ".txt"))
	}
	return names
}

// Play runs a saved scenario while the page watches.
func (l *Lab) Play(name string) error {
	if !scenarioName.MatchString(name) {
		return errors.New("bad name")
	}
	text, err := os.ReadFile(filepath.Join(l.scenarios, name+".txt"))
	if err != nil {
		return err
	}
	l.mu.Lock()
	if l.playing != "" {
		l.mu.Unlock()
		return fmt.Errorf("%s is running", l.playing)
	}
	l.playing = name
	l.mu.Unlock()
	go func() {
		l.tell("load", "scenario %s", name)
		// It begins with nothing, as in a test.
		l.one.Lock()
		err := l.forget()
		l.one.Unlock()
		if err == nil {
			err = l.Run(string(text))
		}
		if err == nil {
			l.tell("good", "scenario %s passed", name)
		} else {
			l.tell("wrong", "scenario %s failed: %v", name, err)
		}
		l.mu.Lock()
		l.playing = ""
		l.mu.Unlock()
	}()
	return nil
}

func (l *Lab) Record() {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.recording, l.lines, l.lastLine = true, nil, time.Now()
	// A scenario begins with nothing running, so it first repeats what there is.
	for i, n := range l.nodes {
		if s := n.state(); s != "stopped" {
			verb := "start "
			if i > 0 {
				verb = "join "
			}
			l.lines = append(l.lines, verb+n.Name)
			if s == "paused" {
				l.lines = append(l.lines, "pause "+n.Name)
			}
		}
	}
	if mode := l.arbiter.view().Mode; mode != "" {
		l.lines = append(l.lines, "expect B in-sync within 10s", "arbiter works", "expect arbiter ready within 10s")
		if mode != "works" {
			l.lines = append(l.lines, "arbiter "+mode)
		}
	}
	if clients := l.bank.size(); clients > 0 {
		l.lines = append(l.lines, "load "+strconv.Itoa(clients))
	}
}

// Save ends the recording. Without a name it is thrown away.
func (l *Lab) Save(name string) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if !l.recording {
		return errors.New("nothing is being recorded")
	}
	if name != "" {
		if !scenarioName.MatchString(name) {
			return errors.New("a name has small letters, digits and -")
		}
		f, err := os.OpenFile(filepath.Join(l.scenarios, name+".txt"), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
		if err != nil {
			return err
		}
		defer f.Close()
		if _, err := f.WriteString(strings.Join(l.lines, "\n") + "\n"); err != nil {
			return err
		}
	}
	l.recording, l.lines = false, nil
	return nil
}

// Simulate runs one seed of the simulator and answers what happened, a line for each thing: the
// time in milliseconds, the node, 0 being the arbiter or all of them, and what it was.
func (l *Lab) Simulate(ctx context.Context, kind, seed string) (string, error) {
	if !slices.Contains([]string{"arbiter", "later", "without", "by-hand"}, kind) {
		return "", errors.New("unknown kind")
	}
	if _, err := strconv.ParseUint(seed, 10, 32); err != nil {
		return "", errors.New("a seed is a number")
	}
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, l.sim, "--show", kind, seed).Output()
	var ended *exec.ExitError
	if errors.Is(err, os.ErrNotExist) {
		return "", errors.New("there is no simulator; make it with: blood build firecrest.sim.main -o sim")
	}
	// It ends with 1 when something went wrong, and then the last line says what.
	if err != nil && !(errors.As(err, &ended) && ended.ExitCode() == 1) {
		return "", err
	}
	return string(out), nil
}

// View is everything the page shows.
type View struct {
	Now       float64     `json:"now"`
	Nodes     []NodeView  `json:"nodes"`
	Arbiter   ArbiterView `json:"arbiter"`
	Backup    BackupView  `json:"backup"`
	Load      LoadView    `json:"load"`
	Points    []Point     `json:"points"`
	Events    []Event     `json:"events"`
	Broken    string      `json:"broken"`
	Checked   float64     `json:"checked"`
	Recording bool        `json:"recording"`
	Lines     []string    `json:"lines"`
	Playing   string      `json:"playing"`
	Scenarios []string    `json:"scenarios"`
	// Version is the one of the program of the lab, which an update gives.
	Version string `json:"version"`
}

func (l *Lab) view() View {
	names := l.scenarioNames()
	l.mu.Lock()
	defer l.mu.Unlock()
	return View{
		Now: l.now(), Nodes: slices.Clone(l.views), Arbiter: l.arbiter.view(), Backup: l.backup, Load: l.load, Points: slices.Clone(l.points), Events: slices.Clone(l.events),
		Broken: l.broken, Checked: l.checked, Recording: l.recording, Lines: slices.Clone(l.lines), Playing: l.playing, Scenarios: names, Version: l.newest,
	}
}
