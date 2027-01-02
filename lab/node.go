package main

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

// Node is one real server, with its own folder and port. Both stay the same when it starts again.
type Node struct {
	Name   string
	folder string
	port   int
	// program is a file of this node, so that it can be replaced while the server runs.
	program string
	// version is what the server that started last said it is.
	version string

	mu     sync.Mutex
	cmd    *exec.Cmd
	paused bool
	// killed says that the lab ended it, and not the server itself.
	killed bool
	began  time.Time
	// said is the last thing the server wrote to its error output.
	said string
	// read is how much of its events the lab has seen, and alerts what they say is wrong now.
	read   int64
	alerts map[string]string
}

// freePort finds a port no one uses now.
func freePort() (int, error) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return 0, err
	}
	defer l.Close()
	return l.Addr().(*net.TCPAddr).Port, nil
}

func newNode(name, folder, program string) (*Node, error) {
	port, err := freePort()
	if err != nil {
		return nil, err
	}
	n := &Node{Name: name, folder: filepath.Join(folder, name), port: port, program: filepath.Join(folder, name+"-program"), alerts: map[string]string{}}
	if err := os.MkdirAll(folder, 0o700); err != nil {
		return nil, err
	}
	return n, n.install(program)
}

// install replaces the program of this node, which runs the one it had until it starts again. Each one
// is a file apart: macOS at times kills, as it starts, a program that has several names while
// one of them is removed.
func (n *Node) install(program string) error {
	fresh := n.program + ".new"
	bytes, err := os.ReadFile(program)
	if err != nil {
		return err
	}
	if err := os.WriteFile(fresh, bytes, 0o700); err != nil {
		return err
	}
	return os.Rename(fresh, n.program)
}

func (n *Node) addr() string { return "127.0.0.1:" + strconv.Itoa(n.port) }

func (n *Node) dsn() string {
	return "sqlserver://lab:lab@" + n.addr() + "?database=main&encrypt=disable"
}

// leadAlone makes the files of a node those of a cluster with no one else.
func (n *Node) leadAlone() error {
	file := filepath.Join(n.folder, "cluster.txt")
	text, err := os.ReadFile(file)
	if err != nil {
		// It was never in one.
		return nil
	}
	number := strconv.Itoa(n.number())
	var out strings.Builder
	for line := range strings.Lines(string(text)) {
		switch word, _, _ := strings.Cut(line, " "); word {
		case "member", "wary", "arbiter":
		case "leader":
			out.WriteString("leader " + number + "\n")
		case "address":
			out.WriteString("address 127.0.0.1:0\n")
		default:
			out.WriteString(line)
		}
	}
	out.WriteString("member " + number + " x 127.0.0.1:1 in-sync\n")
	return os.WriteFile(file, []byte(out.String()), 0o600)
}

func (n *Node) state() string {
	n.mu.Lock()
	defer n.mu.Unlock()
	switch {
	case n.cmd == nil:
		return "stopped"
	case n.paused:
		return "paused"
	}
	return "running"
}

// Token is what another node needs to join this one. The first time it makes the cluster.
func (n *Node) Token() (string, error) {
	args := []string{n.folder, "--token"}
	if n.number() == 0 {
		port, err := freePort()
		if err != nil {
			return "", err
		}
		args = append(args, "127.0.0.1:"+strconv.Itoa(port))
	}
	out, err := exec.Command(n.program, args...).CombinedOutput()
	if err != nil {
		return "", errors.New(strings.TrimSpace(string(out)))
	}
	return strings.TrimSpace(string(out)), nil
}

// knows is a number in what this node has written down about its cluster, or 0 when there is none.
func (n *Node) knows(what string) int {
	text, _ := os.ReadFile(filepath.Join(n.folder, "cluster.txt"))
	for line := range strings.Lines(string(text)) {
		if word, ok := strings.CutPrefix(line, what+" "); ok {
			i, _ := strconv.Atoi(strings.TrimSpace(word))
			return i
		}
	}
	return 0
}

// number is which node of the cluster this is, or 0 when it is not in one yet.
func (n *Node) number() int { return n.knows("node") }

// order runs the program to tell the server of this folder to do something.
func (n *Node) order(args ...string) error {
	out, err := exec.Command(n.program, append([]string{n.folder}, args...)...).CombinedOutput()
	if err != nil {
		return errors.New(strings.TrimSpace(string(out)))
	}
	return nil
}

// Start runs the server and waits until it listens. A token makes it join a cluster.
func (n *Node) Start(token string) error {
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.cmd != nil {
		return fmt.Errorf("%s is already running", n.Name)
	}
	cmd := exec.Command(n.program, n.folder, "0", "--tds", strconv.Itoa(n.port))
	if token != "" {
		cmd.Env = append(os.Environ(), "FIRECREST_JOIN="+token)
	}
	errs, err := cmd.StderrPipe()
	if err != nil {
		return err
	}
	if cmd.SysProcAttr, err = family(); err != nil {
		return err
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	ready := make(chan error, 1)
	ended := make(chan struct{})
	go func() {
		lines := bufio.NewScanner(errs)
		up := false
		for lines.Scan() {
			if !up && strings.HasPrefix(lines.Text(), "listening on ") {
				continue
			}
			if !up && strings.HasPrefix(lines.Text(), "listening for clients of SQL Server on ") {
				up = true
				ready <- nil
				continue
			}
			n.hear(ended, lines.Text())
			if !up {
				ready <- errors.New(lines.Text())
				up = true
			}
		}
		io.Copy(io.Discard, errs)
		err := cmd.Wait()
		if !up {
			ready <- fmt.Errorf("it ended without a word: %v", err)
		}
		close(ended)
		n.mu.Lock()
		defer n.mu.Unlock()
		if n.cmd == cmd {
			n.cmd, n.paused = nil, false
		}
	}()
	select {
	case err = <-ready:
	case <-time.After(30 * time.Second):
		err = errors.New("no answer in 30 seconds")
	}
	if err != nil {
		cmd.Process.Kill()
		return fmt.Errorf("%s did not start: %w", n.Name, err)
	}
	n.cmd, n.paused, n.killed, n.began, n.said = cmd, false, false, time.Now(), ""
	return nil
}

// hear keeps what the server says. It does not wait for the lock, which Start holds meanwhile.
func (n *Node) hear(ended chan struct{}, line string) {
	go func() {
		n.mu.Lock()
		defer n.mu.Unlock()
		n.said = line
	}()
}

// signal sends a signal to the server, if it is running.
func (n *Node) signal(s syscall.Signal) error {
	if n.cmd == nil {
		return fmt.Errorf("%s is not running", n.Name)
	}
	return n.cmd.Process.Signal(s)
}

// Kill ends the server at once, as a power failure would for the process, and waits for its end.
func (n *Node) Kill() error {
	n.mu.Lock()
	err := n.signal(syscall.SIGKILL)
	n.killed = true
	n.mu.Unlock()
	if err != nil {
		return err
	}
	for range 500 {
		if n.state() == "stopped" {
			return nil
		}
		time.Sleep(10 * time.Millisecond)
	}
	return fmt.Errorf("%s does not end", n.Name)
}

// Pause freezes the server: its connections stay open and nothing answers.
func (n *Node) Pause() error {
	n.mu.Lock()
	defer n.mu.Unlock()
	if err := n.signal(syscall.SIGSTOP); err != nil {
		return err
	}
	n.paused = true
	return nil
}

func (n *Node) Resume() error {
	n.mu.Lock()
	defer n.mu.Unlock()
	if !n.paused {
		return fmt.Errorf("%s is not paused", n.Name)
	}
	if err := n.signal(syscall.SIGCONT); err != nil {
		return err
	}
	n.paused = false
	return nil
}

// news is what the server wrote in its events since the last time, also when it is paused or dead.
func (n *Node) news() []string {
	n.mu.Lock()
	defer n.mu.Unlock()
	text, err := os.ReadFile(filepath.Join(n.folder, "events.txt"))
	if err != nil {
		return nil
	}
	if int64(len(text)) < n.read {
		// The server began another file.
		n.read = 0
	}
	text = text[n.read:]
	text = text[:bytes.LastIndexByte(text, '\n')+1]
	n.read += int64(len(text))
	var out []string
	for line := range strings.Lines(string(text)) {
		f := strings.Split(strings.TrimSpace(line), "\t")
		if len(f) != 5 {
			continue
		}
		switch f[3] {
		case "started":
			n.version, _, _ = strings.Cut(strings.TrimPrefix(f[4], "version "), ",")
			n.alerts = map[string]string{}
		case "alert":
			what, why, _ := strings.Cut(f[4], ": ")
			n.alerts[what] = why
		case "alert ended":
			delete(n.alerts, f[4])
		}
		out = append(out, f[3]+": "+f[4])
	}
	return out
}

// NodeView is what the page shows of a node.
type NodeView struct {
	Name    string  `json:"name"`
	State   string  `json:"state"`
	Address string  `json:"address"`
	Program string  `json:"program"`
	Up      float64 `json:"up"`
	Memory  int64   `json:"memory"`
	Data    int64   `json:"data"`
	Log     int64   `json:"log"`
	Said    string  `json:"said"`
	// Alerts is what the server says is wrong or missing.
	Alerts []string `json:"alerts"`
	// Number, Role, Copy and Behind are its place in the cluster, as the leader sees it.
	Number int    `json:"number"`
	Role   string `json:"role"`
	Copy   string `json:"copy"`
	Behind int64  `json:"behind"`
	// Clients is how many of the load are connected to it.
	Clients int `json:"clients"`
	killed  bool
}

func (n *Node) view() NodeView {
	v := NodeView{Name: n.Name, State: n.state(), Address: n.addr(), Number: n.number()}
	n.mu.Lock()
	v.Said, v.killed, v.Program = n.said, n.killed, n.version
	for _, what := range slices.Sorted(maps.Keys(n.alerts)) {
		v.Alerts = append(v.Alerts, what+": "+n.alerts[what])
	}
	pid := 0
	if n.cmd != nil {
		pid = n.cmd.Process.Pid
		v.Up = time.Since(n.began).Seconds()
	}
	n.mu.Unlock()
	if pid > 0 {
		if out, err := exec.Command("ps", "-o", "rss=", "-p", strconv.Itoa(pid)).Output(); err == nil {
			kb, _ := strconv.ParseInt(strings.TrimSpace(string(out)), 10, 64)
			v.Memory = kb * 1024
		}
	}
	filepath.WalkDir(n.folder, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		info, err := os.Stat(path)
		if err != nil {
			return nil
		}
		if strings.HasSuffix(path, ".db") {
			v.Data += info.Size()
		} else if filepath.Base(filepath.Dir(path)) == "log" {
			v.Log += info.Size()
		}
		return nil
	})
	return v
}
