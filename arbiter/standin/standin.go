// Package standin is the arbiter of `worker.js` for tests, in memory, and able to fail.
package standin

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"sync"
)

// Mode is how it behaves.
type Mode int

const (
	Works Mode = iota
	// Away does nothing, and closes the connection.
	Away
	// Deaf does what is asked, and the answer is lost.
	Deaf
	// Forged answers without knowing the key.
	Forged
)

// Arbiter keeps the state of each cluster.
type Arbiter struct {
	key string

	mu     sync.Mutex
	mode   Mode
	states map[string]string
	asked  int
}

func New(key string) *Arbiter { return &Arbiter{key: key, states: map[string]string{}} }

func (a *Arbiter) Set(m Mode) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.mode = m
}

// State is what it has of a cluster, or of the only one there is.
func (a *Arbiter) State(cluster string) string {
	a.mu.Lock()
	defer a.mu.Unlock()
	if cluster == "" {
		for _, s := range a.states {
			return s
		}
	}
	return a.states[cluster]
}

// Put changes what it has, as if it had been restored from a copy. Empty forgets the cluster.
func (a *Arbiter) Put(cluster, state string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if state == "" {
		delete(a.states, cluster)
		return
	}
	a.states[cluster] = state
}

// Asked is how many good questions came.
func (a *Arbiter) Asked() int {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.asked
}

var (
	aPath   = regexp.MustCompile(`^/v1/([0-9a-f]{16})$`)
	aNumber = regexp.MustCompile(`^[0-9a-f]{32}$`)
	aState  = regexp.MustCompile(`^epoch (\d{1,20})\nleader \d{1,20}\n(member \d{1,20} \S+ \S+ (in-sync|behind)\n)+$`)
)

// Sign is how both sides sign.
func Sign(key, what string) string {
	h := hmac.New(sha256.New, []byte(key))
	h.Write([]byte(what))
	return hex.EncodeToString(h.Sum(nil))
}

func (a *Arbiter) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.mode == Away {
		panic(http.ErrAbortHandler)
	}
	path := aPath.FindStringSubmatch(r.URL.Path)
	if path == nil || r.Method != "POST" {
		http.Error(w, "not found", 404)
		return
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, 32769))
	if err != nil || len(body) > 32768 {
		http.Error(w, "too large", 413)
		return
	}
	number, question := r.Header.Get("x-firecrest-number"), string(body)
	if !aNumber.MatchString(number) || !hmac.Equal([]byte(r.Header.Get("x-firecrest-sign")), []byte(Sign(a.key, "question\n"+number+"\n"+r.URL.Path+"\n"+question))) {
		http.Error(w, "not signed with the key", 401)
		return
	}
	a.asked++
	answer := a.answer(path[1], question)
	if answer == "" {
		http.Error(w, "that question makes no sense", 400)
		return
	}
	if a.mode == Deaf {
		panic(http.ErrAbortHandler)
	}
	key := a.key
	if a.mode == Forged {
		key = "another"
	}
	w.Header().Set("x-firecrest-sign", Sign(key, "answer\n"+number+"\n"+answer))
	fmt.Fprint(w, answer)
}

func epochOf(state string) uint64 {
	m := aState.FindStringSubmatch(state)
	if m == nil {
		return 0
	}
	n, _ := strconv.ParseUint(m[1], 10, 64)
	return n
}

func (a *Arbiter) answer(cluster, question string) string {
	there := a.states[cluster]
	now := "is\n" + there
	if there == "" {
		now = "empty\n"
	}
	first, state, _ := strings.Cut(question, "\n")
	if first == "read" {
		return now
	}
	word, ok := strings.CutPrefix(first, "swap ")
	expect, err := strconv.ParseUint(word, 10, 64)
	if !ok || err != nil || epochOf(state) <= expect {
		return ""
	}
	if there == state {
		return "done\n" + state
	}
	if epochOf(there) != expect {
		return now
	}
	a.states[cluster] = state
	return "done\n" + state
}
