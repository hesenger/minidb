package server

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"fmt"
	"io"
	"log"
	"math/big"
	"net"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"firecrest/arbiter/standin"
)

const arbiterKey = "a-key-of-tests-which-is-long-enough"

// withArbiter is a pair that got an arbiter.
func withArbiter(t *testing.T) (a, b *server, arbiter *standin.Arbiter) {
	t.Helper()
	arbiter = standin.New(arbiterKey)
	url := serveArbiter(t, arbiter)
	a, b = pair(t)
	give(t, a, url)
	knows(t, a, url)
	knows(t, b, url)
	return a, b, arbiter
}

func serveArbiter(t *testing.T, arbiter *standin.Arbiter) string {
	s := httptest.NewServer(arbiter)
	t.Cleanup(s.Close)
	return s.URL
}

func give(t *testing.T, a *server, url string) {
	t.Helper()
	if out, err := command(a.folder, "--arbiter", url+"#"+arbiterKey); err != nil {
		t.Fatalf("the arbiter was not taken: %s", out)
	}
}

func knows(t *testing.T, s *server, url string) {
	t.Helper()
	for range 200 {
		if strings.Contains(planOf(t, s.folder), "\narbiter "+url+"#") {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("%s does not know the arbiter:\n%s", s.folder, events(t, s.folder))
}

// has waits until the arbiter has this about node 2.
func has(t *testing.T, arbiter *standin.Arbiter, what string) {
	t.Helper()
	for range 200 {
		if regexp.MustCompile(`(?m)^member 2 .* ` + what + `$`).MatchString(arbiter.State("")) {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("the arbiter has:\n%s", arbiter.State(""))
}

func TestArbiterIsGivenToOne(t *testing.T) {
	arbiter := standin.New(arbiterKey)
	s := httptest.NewServer(arbiter)
	defer s.Close()
	lone := start(t, t.TempDir())
	refused := func(folder, arbiter, why string) {
		t.Helper()
		if out, err := command(folder, "--arbiter", arbiter); err == nil || !strings.Contains(out, why) {
			t.Errorf("%s: %q %v", arbiter, out, err)
		}
	}
	refused(lone.folder, s.URL+"#"+arbiterKey, "not in a cluster")
	a, b := pair(t)
	refused(a.folder, s.URL, "given as")
	refused(a.folder, s.URL+"#short", "given as")
	refused(a.folder, "http://10.0.0.1#"+arbiterKey, "given as")
	refused(a.folder, "http://127.0.0.1:1@10.0.0.1#"+arbiterKey, "given as")
	refused(b.folder, s.URL+"#"+arbiterKey, "node that leads")
	c := a.on(t, "main")
	alerts(t, c, "arbiter;backup")

	// From a file, as the key is a secret.
	file := filepath.Join(t.TempDir(), "arbiter")
	if err := os.WriteFile(file, []byte(s.URL+"#"+arbiterKey+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if out, err := command(a.folder, "--arbiter-file", file); err != nil {
		t.Fatal(out)
	}
	knows(t, a, s.URL)
	knows(t, b, s.URL)
	alerts(t, c, "backup")
	happened(t, a.folder, "keeps the state of the cluster")
	refused(a.folder, "https://example.com#"+arbiterKey, "already has")
	give(t, a, s.URL)
	if files, _ := filepath.Glob(filepath.Join(a.folder, "arbiter.txt*")); len(files) > 0 {
		t.Errorf("the request is still there: %v", files)
	}
	if got := arbiter.State(""); !strings.Contains(got, "leader 1\n") || strings.Count(got, "in-sync") != 2 || strings.Contains(got, arbiterKey) {
		t.Errorf("the arbiter has:\n%s", got)
	}
	for _, s := range []*server{a, b} {
		s.said.Lock()
		if strings.Contains(events(t, s.folder)+s.said.text.String(), arbiterKey) {
			t.Error("the key was written")
		}
		s.said.Unlock()
	}

	// It is asked once in a while, and not with every commit.
	exec1(t, a, "main", "CREATE TABLE t (id INT PRIMARY KEY)")
	before := arbiter.Asked()
	for i := range 50 {
		exec1(t, a, "main", fmt.Sprintf("INSERT INTO t VALUES (%d)", i))
	}
	if n := arbiter.Asked() - before; n > 2 {
		t.Errorf("%d questions for 50 commits", n)
	}
	// A third node is also known to the arbiter.
	out, err := command(a.folder, "--token")
	if err != nil {
		t.Fatal(out)
	}
	third := start(t, filepath.Join(t.TempDir(), "c"), "--join", out)
	nodes(t, a, "1 leader in sync;2 follower in sync;3 follower in sync")
	knows(t, third, s.URL)
	if got := arbiter.State(""); strings.Count(got, "in-sync") != 3 {
		t.Errorf("the arbiter has:\n%s", got)
	}
}

// The commits go on without a follower only when the arbiter has it that way.
func TestFollowerFailsWithArbiter(t *testing.T) {
	a, b, arbiter := withArbiter(t)
	exec1(t, a, "main", "CREATE TABLE t (id INT PRIMARY KEY)")
	c := a.on(t, "main")

	b.kill()
	done := later(t, c, "INSERT INTO t VALUES (1)")
	done("INSERT 0 1")
	if got := arbiter.State(""); strings.Count(got, "in-sync") != 1 {
		t.Errorf("confirmed while the arbiter has:\n%s", got)
	}
	b = restart(t, b)
	inSync(t, a)
	has(t, arbiter, "in-sync")

	// Nobody changes: nobody needs the arbiter.
	arbiter.Set(standin.Away)
	exec1(t, a, "main", "INSERT INTO t VALUES (2)")
	b.kill()
	done = later(t, c, "INSERT INTO t VALUES (3)")
	time.Sleep(4 * time.Second)
	// For all it knows, another node may lead.
	answersNot := func() {
		t.Helper()
		if _, err := a.on(t, "main").Exec(ctx, "SELECT COUNT(*) FROM t"); code(err) != "57P03" {
			t.Errorf("it answered: %v", err)
		}
	}
	answersNot()
	// It does what it is asked, and no one knows: still not enough.
	arbiter.Set(standin.Deaf)
	has(t, arbiter, "behind")
	time.Sleep(time.Second)
	answersNot()
	alerts(t, a.on(t, "main"), "arbiter;backup")
	arbiter.Set(standin.Forged)
	time.Sleep(2500 * time.Millisecond)
	answersNot()
	arbiter.Set(standin.Works)
	done("INSERT 0 1")
	alerts(t, c, "backup;copies;node 2")

	// With it away a node can come back, and it only counts when the arbiter knows.
	arbiter.Set(standin.Away)
	time.Sleep(3 * time.Second)
	b = restart(t, b)
	nodes(t, a, "1 leader in sync;2 follower catching up")
	time.Sleep(1500 * time.Millisecond)
	nodes(t, a, "1 leader in sync;2 follower catching up")
	exec1(t, a, "main", "INSERT INTO t VALUES (4)")
	arbiter.Set(standin.Works)
	inSync(t, a)
	has(t, arbiter, "in-sync")
	a.kill()
	b.kill()
	for _, s := range []*server{a, b} {
		wants(t, alone(t, s.folder).on(t, "main"), "SELECT COUNT(*) FROM t", 4)
	}
}

// The leader dies without the answer, and after it starts it still does not go on alone.
func TestLeaderForgetsNoQuestion(t *testing.T) {
	a, b, arbiter := withArbiter(t)
	exec1(t, a, "main", "CREATE TABLE t (id INT PRIMARY KEY)")
	arbiter.Set(standin.Deaf)
	b.kill()
	has(t, arbiter, "behind")
	a.kill()
	arbiter.Set(standin.Away)
	a = restart(t, a)
	time.Sleep(3 * time.Second)
	if got := planOf(t, a.folder); strings.Contains(got, "behind") {
		t.Errorf("without the arbiter it decided:\n%s", got)
	}
	arbiter.Set(standin.Works)
	nodes(t, a, "1 leader in sync;2 follower away")
	exec1(t, a, "main", "INSERT INTO t VALUES (1)")
	restart(t, b)
	inSync(t, a)
}

// A node that the arbiter may have as in sync is waited for, also after the leader starts again.
func TestLeaderRemembersWhoMayBeInSync(t *testing.T) {
	a, b, arbiter := withArbiter(t)
	exec1(t, a, "main", "CREATE TABLE t (id INT PRIMARY KEY)")
	b.kill()
	has(t, arbiter, "behind")
	happened(t, a.folder, "out of sync")
	arbiter.Set(standin.Deaf)
	b = restart(t, b)
	has(t, arbiter, "in-sync")
	a.kill()
	b.kill()
	if got := planOf(t, a.folder); !strings.Contains(got, "wary 2\n") {
		t.Fatalf("the answer came:\n%s", got)
	}
	arbiter.Set(standin.Away)
	a = restart(t, a)
	time.Sleep(3 * time.Second)
	c, err := pgx.Connect(ctx, a.dsnOf("main"))
	if err == nil {
		t.Error("it serves without knowing what is confirmed")
		c.Close(ctx)
	}
	arbiter.Set(standin.Works)
	nodes(t, a, "1 leader in sync;2 follower away")
	exec1(t, a, "main", "INSERT INTO t VALUES (1)")
}

// Put back from an old copy, the arbiter accepts nothing, and it is said.
func TestArbiterThatForgot(t *testing.T) {
	a, b, arbiter := withArbiter(t)
	exec1(t, a, "main", "CREATE TABLE t (id INT PRIMARY KEY)")
	cluster := regexp.MustCompile(`(?m)^cluster (.*)$`).FindStringSubmatch(planOf(t, a.folder))[1]
	arbiter.Put(cluster, "")
	b.kill()
	c := a.on(t, "main")
	done := later(t, c, "INSERT INTO t VALUES (1)")
	a.says(t, "it has nothing and this node knows epoch")
	restart(t, b)
	done("INSERT 0 1")
}

// certificates makes an authority, and a certificate of it for this machine.
func certificates(t *testing.T) (ca []byte, leaf tls.Certificate) {
	t.Helper()
	make := func(template, parent *x509.Certificate, signer *ecdsa.PrivateKey) ([]byte, *ecdsa.PrivateKey) {
		key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		if signer == nil {
			signer = key
		}
		der, err := x509.CreateCertificate(rand.Reader, template, parent, &key.PublicKey, signer)
		if err != nil {
			t.Fatal(err)
		}
		return der, key
	}
	from, to := time.Now().Add(-time.Hour), time.Now().Add(time.Hour)
	authority := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "tests"}, NotBefore: from, NotAfter: to, IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign}
	ca, caKey := make(authority, authority, nil)
	der, key := make(&x509.Certificate{
		SerialNumber: big.NewInt(2), NotBefore: from, NotAfter: to, IPAddresses: []net.IP{net.IPv4(127, 0, 0, 1)}, DNSNames: []string{"localhost"},
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}, authority, caKey)
	return ca, tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}
}

func TestArbiterOverTLS(t *testing.T) {
	arbiter := standin.New(arbiterKey)
	ca, leaf := certificates(t)
	s := httptest.NewUnstartedServer(arbiter)
	s.TLS = &tls.Config{Certificates: []tls.Certificate{leaf}}
	s.Config.ErrorLog = log.New(io.Discard, "", 0)
	s.StartTLS()
	defer s.Close()
	file := filepath.Join(t.TempDir(), "ca.pem")
	if err := os.WriteFile(file, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: ca}), 0o600); err != nil {
		t.Fatal(err)
	}
	a := start(t, t.TempDir())
	tokenOf(t, a.folder)
	// No one trusts this certificate.
	give(t, a, s.URL)
	a.says(t, "alert: arbiter: the one that was given does not answer: no secure connection")
	if arbiter.Asked() > 0 {
		t.Error("it was asked without trust")
	}
	a.kill()
	t.Setenv("SSL_CERT_FILE", file)
	a = restart(t, a)
	knows(t, a, s.URL)
	if !strings.Contains(arbiter.State(""), "leader 1") {
		t.Errorf("the arbiter has:\n%s", arbiter.State(""))
	}
}

// The same with the real one, as `wrangler dev` runs it. Its address comes in ARBITER_URL, and it
// has the key of these tests.
func TestWorker(t *testing.T) {
	url := os.Getenv("ARBITER_URL")
	if url == "" {
		t.Skip("ARBITER_URL has no arbiter")
	}
	a, b := pair(t)
	give(t, a, url)
	knows(t, a, url)
	knows(t, b, url)
	exec1(t, a, "main", "CREATE TABLE t (id INT PRIMARY KEY)")
	b.kill()
	exec1(t, a, "main", "INSERT INTO t VALUES (1)")
	nodes(t, a, "1 leader in sync;2 follower away")
	restart(t, b)
	inSync(t, a)
	happened(t, a.folder, "accepted epoch")
}
