package standin

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
)

const key = "a-key-of-tests-which-is-long-enough"

func hexOf(bytes int) string {
	b := make([]byte, bytes)
	rand.Read(b)
	return hex.EncodeToString(b)
}

// ask sends one question and checks the signature of the answer.
func ask(t *testing.T, url, key, cluster, question string) (int, string) {
	t.Helper()
	number, path := hexOf(16), "/v1/"+cluster
	r, _ := http.NewRequest("POST", url+path, strings.NewReader(question))
	r.Header.Set("x-firecrest-number", number)
	r.Header.Set("x-firecrest-sign", Sign(key, "question\n"+number+"\n"+path+"\n"+question))
	a, err := http.DefaultClient.Do(r)
	if err != nil {
		t.Fatal(err)
	}
	defer a.Body.Close()
	body, err := io.ReadAll(a.Body)
	if err != nil {
		t.Fatal(err)
	}
	if a.StatusCode == 200 && a.Header.Get("x-firecrest-sign") != Sign(key, "answer\n"+number+"\n"+string(body)) {
		t.Error("the answer is not signed")
	}
	return a.StatusCode, string(body)
}

func state(epoch, leader int) string {
	return fmt.Sprintf("epoch %d\nleader %d\nmember 1 a 10.0.0.1:7433 in-sync\nmember 2 b 10.0.0.2:7433 behind\n", epoch, leader)
}

// The stand-in and the real one answer the same. The real one runs with `wrangler dev`, has the key
// of these tests and its address comes in ARBITER_URL.
func TestArbiter(t *testing.T) {
	s := httptest.NewServer(New(key))
	defer s.Close()
	urls := map[string]string{"stand-in": s.URL}
	if real := os.Getenv("ARBITER_URL"); real != "" {
		urls["worker"] = real
	}
	for name, url := range urls {
		t.Run(name, func(t *testing.T) { conforms(t, url) })
	}
}

func conforms(t *testing.T, url string) {
	cluster := hexOf(8)
	says := func(question string, status int, answer string) {
		t.Helper()
		got, body := ask(t, url, key, cluster, question)
		if got != status || status == 200 && body != answer {
			t.Errorf("%q: %d %q and not %d %q", question, got, body, status, answer)
		}
	}
	says("read\n", 200, "empty\n")
	says("swap 3\n"+state(4, 1), 200, "empty\n")
	says("swap 0\n"+state(5, 1), 200, "done\n"+state(5, 1))
	says("swap 0\n"+state(6, 1), 200, "is\n"+state(5, 1))
	says("read\n", 200, "is\n"+state(5, 1))
	says("swap 5\n"+state(6, 2), 200, "done\n"+state(6, 2))
	// The same one again, because its answer was lost.
	says("swap 5\n"+state(6, 2), 200, "done\n"+state(6, 2))
	says("swap 5\n"+state(6, 1), 200, "is\n"+state(6, 2))
	// Large epochs, as after a promotion by hand.
	says("swap 6\n"+state(1<<44+1, 2), 200, "done\n"+state(1<<44+1, 2))
	for _, wrong := range []string{"", "swap\n", "swap x\n" + state(9, 1), "swap 9\n" + state(9, 1), "swap 9\n" + state(8, 1), fmt.Sprintf("swap %d\nepoch %d\n", 1<<44+1, 1<<44+2), "swap 5\n" + state(7, 1) + "more\n"} {
		says(wrong, 400, "")
	}
	if got, _ := ask(t, url, "another key, also long enough for it", cluster, "read\n"); got != 401 {
		t.Errorf("another key: %d", got)
	}
	if got, _ := ask(t, url, key, "x", "read\n"); got != 404 {
		t.Errorf("no cluster: %d", got)
	}
	// Another cluster is another state.
	if _, body := ask(t, url, key, hexOf(8), "read\n"); body != "empty\n" {
		t.Errorf("another cluster: %q", body)
	}

	// Of many at once, one wins.
	cluster = hexOf(8)
	says("swap 0\n"+state(1, 1), 200, "done\n"+state(1, 1))
	for epoch := 1; epoch <= 5; epoch++ {
		var wg sync.WaitGroup
		var mu sync.Mutex
		won := 0
		for i := range 8 {
			wg.Go(func() {
				_, body := ask(t, url, key, cluster, fmt.Sprintf("swap %d\n%s", epoch, state(epoch+1, i+10)))
				mu.Lock()
				defer mu.Unlock()
				if strings.HasPrefix(body, "done\n") {
					won++
				}
			})
		}
		wg.Wait()
		if won != 1 {
			t.Errorf("%d won epoch %d", won, epoch+1)
		}
	}
}
