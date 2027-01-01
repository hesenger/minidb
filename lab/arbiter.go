package main

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os/exec"
	"strings"
	"sync"

	"minidb/arbiter/standin"
)

// Arbiter is the one of the lab: the stand-in of the tests, on this machine. It lasts as long as
// the lab.
type Arbiter struct {
	mu     sync.Mutex
	mode   string
	keeps  *standin.Arbiter
	server *http.Server
	given  string
}

var modes = map[string]standin.Mode{"works": standin.Works, "away": standin.Away, "deaf": standin.Deaf}

// set starts it the first time, and changes how it behaves.
func (a *Arbiter) set(mode string) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	m, ok := modes[mode]
	if !ok {
		return errors.New("an arbiter works, is away or is deaf")
	}
	if a.server == nil {
		secret := make([]byte, 32)
		rand.Read(secret)
		key := hex.EncodeToString(secret)
		l, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			return err
		}
		a.keeps = standin.New(key)
		a.server = &http.Server{Handler: a.keeps, ErrorLog: log.New(io.Discard, "", 0)}
		a.given = "http://" + l.Addr().String() + "#" + key
		go a.server.Serve(l)
	}
	a.keeps.Set(m)
	a.mode = mode
	return nil
}

func (a *Arbiter) close() {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.server != nil {
		a.server.Close()
	}
}

// ArbiterView is what the page shows of it.
type ArbiterView struct {
	// Mode is empty while there is none.
	Mode string `json:"mode"`
	// Has is the state it keeps, one line for each thing.
	Has string `json:"has"`
}

func (a *Arbiter) view() ArbiterView {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.server == nil {
		return ArbiterView{}
	}
	return ArbiterView{a.mode, a.keeps.State("")}
}

// arbitrate changes how the arbiter behaves. The first time it also gives it to the cluster, in the
// node that leads.
func (l *Lab) arbitrate(mode string) error {
	isNew := l.arbiter.view().Mode == ""
	if isNew && l.all()[0].number() == 0 {
		return errors.New("a server alone needs no arbiter; add a node first")
	}
	if err := l.arbiter.set(mode); err != nil {
		return err
	}
	if !isNew {
		return nil
	}
	first := l.all()[0]
	out, err := exec.Command(first.program, first.folder, "--arbiter", l.arbiter.given).CombinedOutput()
	if err != nil {
		return fmt.Errorf("%s", strings.TrimSpace(string(out)))
	}
	return nil
}
