// Command lab runs real Firecrest servers on this machine and serves a page to watch them and to make
// them fail:
//
//	blood build -o firecrest && cd lab && go run .
//
// The page also shows runs of the simulator of the decisions, which is another program:
//
//	blood build firecrest.sim.main -o sim
//
// Without the page it can also have anything happen to the nodes for as long as it is told, and stop
// at the first thing that is wrong:
//
//	go run . -random 1h
//
// Everything a button does is a command, and the same commands make a scenario: a text file in
// scenarios/, which the page runs and `go test` too.
package main

import (
	"context"
	_ "embed"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

//go:embed page.html
var page []byte

// local refuses what does not come from the page itself. Another site open in the same browser
// could otherwise send commands here.
func local(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		host, _, _ := net.SplitHostPort(r.Host)
		if host != "127.0.0.1" && host != "localhost" || (r.Method == http.MethodPost && r.Header.Get("X-Lab") == "") {
			http.Error(w, "only from this machine", http.StatusForbidden)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func handler(l *Lab) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /{$}", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Write(page)
	})
	mux.HandleFunc("GET /state", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(l.view())
	})
	mux.HandleFunc("GET /simulate", func(w http.ResponseWriter, r *http.Request) {
		text, err := l.Simulate(r.Context(), r.FormValue("kind"), r.FormValue("seed"))
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		io.WriteString(w, text)
	})
	post := func(path string, do func(text string) error) {
		mux.HandleFunc("POST "+path, func(w http.ResponseWriter, r *http.Request) {
			text, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 1000))
			if err == nil {
				err = do(strings.TrimSpace(string(text)))
			}
			if err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
			}
		})
	}
	post("/do", l.Do)
	post("/play", l.Play)
	post("/record", func(string) error { l.Record(); return nil })
	post("/save", l.Save)
	return local(mux)
}

func run() error {
	program := flag.String("firecrest", "../firecrest", "the server to run")
	sim := flag.String("sim", "../sim", "the simulator, made with: blood build firecrest.sim.main -o sim")
	older := flag.String("older", olderCommit, "the earlier commit that `version older` runs")
	port := flag.Int("port", 7070, "where the page is, on this machine only")
	folder := flag.String("folder", "", "where the nodes keep their files; a temporary one when empty")
	random := flag.Duration("random", 0, "instead of the page, have anything happen for this long, such as 1h")
	seed := flag.Uint64("seed", uint64(time.Now().Unix()), "what the first random run begins with")
	round := flag.Duration("round", 45*time.Second, "for how long things go wrong in each random run")
	flag.Parse()
	full, err := filepath.Abs(*program)
	if err != nil {
		return err
	}
	if _, err := os.Stat(full); err != nil {
		return err
	}
	if *folder == "" {
		if *folder, err = os.MkdirTemp("", "firecrest-lab"); err != nil {
			return err
		}
	}
	// After a random run that failed, the files are what there is to look at.
	keep := false
	if isTemporary := !flagGiven("folder"); isTemporary {
		defer func() {
			if !keep {
				os.RemoveAll(*folder)
			}
		}()
	}
	if *random > 0 {
		l, err := newLab(*folder, full, "scenarios")
		if err != nil {
			return err
		}
		defer l.Close()
		l.olderCommit = *older
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		defer stop()
		err = l.RandomRounds(ctx, *seed, *random, *round, func(line string) { fmt.Println(line) })
		keep = err != nil
		return err
	}
	listener, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", *port))
	if err != nil {
		return err
	}
	l, err := newLab(*folder, full, "scenarios")
	if err != nil {
		return err
	}
	defer l.Close()
	l.sim, l.olderCommit = *sim, *older
	if err := l.Do("start A"); err != nil {
		return err
	}
	fmt.Printf("http://%s\n", listener.Addr())
	server := &http.Server{Handler: handler(l), ReadHeaderTimeout: 5 * time.Second}
	go server.Serve(listener)
	ended := make(chan os.Signal, 1)
	signal.Notify(ended, os.Interrupt, syscall.SIGTERM)
	<-ended
	return server.Close()
}

func flagGiven(name string) bool {
	given := false
	flag.Visit(func(f *flag.Flag) { given = given || f.Name == name })
	return given
}

func main() {
	if err := run(); err != nil {
		log.Fatal(err)
	}
}
