package server

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"database/sql"
	"encoding/pem"
	"errors"
	"io"
	"math/big"
	mathrand "math/rand"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// A certificate with its key in files, made for one test.
type paper struct {
	cert, key string
	x509      *x509.Certificate
	private   any
}

// makePaper makes a certificate for localhost, signed by `by` or by itself.
func makePaper(t *testing.T, folder, name string, by *paper, change func(*x509.Certificate)) *paper {
	t.Helper()
	var private any
	var public any
	if strings.Contains(name, "rsa") {
		k, err := rsa.GenerateKey(rand.Reader, 2048)
		if err != nil {
			t.Fatal(err)
		}
		private, public = k, &k.PublicKey
	} else {
		curve := elliptic.P256()
		if strings.Contains(name, "p384") {
			curve = elliptic.P384()
		}
		k, err := ecdsa.GenerateKey(curve, rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		private, public = k, &k.PublicKey
	}
	number, _ := rand.Int(rand.Reader, big.NewInt(1<<62))
	c := &x509.Certificate{
		SerialNumber: number, Subject: pkix.Name{CommonName: name},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(24 * time.Hour),
		DNSNames: []string{"localhost"}, IPAddresses: []net.IP{net.IPv4(127, 0, 0, 1)},
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		BasicConstraintsValid: true,
	}
	if change != nil {
		change(c)
	}
	parent, signer := c, private
	if by != nil {
		parent, signer = by.x509, by.private
	}
	der, err := x509.CreateCertificate(rand.Reader, c, parent, public, signer)
	if err != nil {
		t.Fatal(err)
	}
	p := &paper{cert: filepath.Join(folder, name+".pem"), key: filepath.Join(folder, name+".key"), private: private}
	if p.x509, err = x509.ParseCertificate(der); err != nil {
		t.Fatal(err)
	}
	secret, err := x509.MarshalPKCS8PrivateKey(private)
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, p.cert, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o644)
	writeFile(t, p.key, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: secret}), 0o600)
	return p
}

func writeFile(t *testing.T, path string, b []byte, mode os.FileMode) {
	t.Helper()
	if err := os.WriteFile(path, b, mode); err != nil {
		t.Fatal(err)
	}
}

func authority(c *x509.Certificate) {
	c.IsCA, c.KeyUsage, c.ExtKeyUsage, c.DNSNames, c.IPAddresses = true, x509.KeyUsageCertSign, nil, nil, nil
}

func (p *paper) args(more ...string) []string {
	return append([]string{"--tls-cert", p.cert, "--tls-key", p.key}, more...)
}

// strictDB connects with Encrypt=Strict and a certificate that it checks.
func (s *server) strictDB(t *testing.T, trusted, more string) *sql.DB {
	t.Helper()
	db, err := sql.Open("sqlserver", "sqlserver://any:one@"+strings.Replace(s.tds, "127.0.0.1", "localhost", 1)+"?database=x&encrypt=strict&certificate="+trusted+more)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	return db
}

func (s *server) events(t *testing.T) string {
	t.Helper()
	b, _ := os.ReadFile(filepath.Join(s.folder, "events.txt"))
	return string(b)
}

func (s *server) waitEvent(t *testing.T, want string) {
	t.Helper()
	for i := 0; i < 60; i++ {
		if strings.Contains(s.events(t), want) {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Errorf("no event says %q:\n%s", want, s.events(t))
}

// The server answers in clear and with TLS, with each kind of key, and with a chain.
func TestStrict(t *testing.T) {
	folder := t.TempDir()
	root := makePaper(t, folder, "root", nil, authority)
	middle := makePaper(t, folder, "middle", root, authority)
	for _, name := range []string{"item", "item-rsa", "item-p384"} {
		p := makePaper(t, folder, name, middle, nil)
		b, _ := os.ReadFile(middle.cert)
		own, _ := os.ReadFile(p.cert)
		writeFile(t, p.cert, append(own, b...), 0o644)
		s, clear := freshTDS(t, p.args()...)
		tdsDo(t, clear, "CREATE TABLE item (id INT PRIMARY KEY, name NVARCHAR(MAX))")
		db := s.strictDB(t, root.cert, "")
		tdsDo(t, db, "INSERT INTO item VALUES (1, 'Cup'), (@p1, @p2)", 2, strings.Repeat("ã", 200_000))
		tdsIs(t, ask(t, db, "SELECT id, LEN(name) FROM item ORDER BY id"), "1|3\n2|200000")
		tdsIs(t, ask(t, clear, "SELECT COUNT(*) FROM item"), "2")
		if got := ask(t, db, "SELECT name FROM item WHERE id = 2"); got != strings.Repeat("ã", 200_000) {
			t.Errorf("a long text came with %d bytes", len(got))
		}
	}
}

// When it is set the tests of TDS connect with Encrypt=Strict to a server that has this certificate.
var overTLS *paper

// What a client sees is the same inside TLS.
func TestEverythingOverTLS(t *testing.T) {
	overTLS = makePaper(t, t.TempDir(), "item", nil, nil)
	defer func() { overTLS = nil }()
	for name, test := range map[string]func(*testing.T){
		"types": TestTDSTypes, "parameters": TestTDSParameters, "batches": TestTDSBatches, "transactions": TestTDSTransactions, "reset": TestTDSReset,
		"many connections": TestTDSManyConnections, "many rows": TestTDSManyRows, "procedures": TestProcedures,
	} {
		t.Run(name, test)
	}
}

// hello begins a connection as one of TDS 8.0, for the tests that say each byte.
func (s *server) hello(p *paper, change func(*tls.Config)) (*tls.Conn, error) {
	roots := x509.NewCertPool()
	roots.AddCert(p.x509)
	c := &tls.Config{RootCAs: roots, ServerName: "localhost", NextProtos: []string{"tds/8.0"}}
	if change != nil {
		change(c)
	}
	sock, err := net.Dial("tcp", s.tds)
	if err != nil {
		return nil, err
	}
	sock.SetDeadline(time.Now().Add(15 * time.Second))
	out := tls.Client(sock, c)
	if err := out.Handshake(); err != nil {
		sock.Close()
		return nil, err
	}
	// In TLS 1.3 what the server refuses comes after.
	if _, err := out.Write(tdsPrelogin()); err == nil {
		_, err = tdsAnswer(out)
		if err != nil {
			sock.Close()
			return nil, err
		}
	}
	return out, nil
}

// Who cannot trust the server does not go on, and who does not speak TLS 1.3 for TDS is not let in.
func TestStrictRefuses(t *testing.T) {
	folder := t.TempDir()
	good := makePaper(t, folder, "item", nil, nil)
	other := makePaper(t, folder, "other", nil, nil)
	s, _ := freshTDS(t, good.args()...)
	refused := func(db *sql.DB, want string) {
		t.Helper()
		if err := db.Ping(); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%v, and not %s", err, want)
		}
	}
	refused(s.strictDB(t, other.cert, ""), "unknown authority")
	s.waitEvent(t, "does not accept the certificate")
	for name, change := range map[string]func(*tls.Config){
		"only 1.2":       func(c *tls.Config) { c.MaxVersion = tls.VersionTLS12 },
		"no protocol":    func(c *tls.Config) { c.NextProtos = nil },
		"other protocol": func(c *tls.Config) { c.NextProtos = []string{"h2", "http/1.1"} },
	} {
		c, err := s.hello(good, change)
		if err == nil {
			t.Errorf("%s: it was let in", name)
			c.Close()
		}
		t.Logf("%s: %v", name, err)
	}
	s.waitEvent(t, "no TLS 1.3")
	s.waitEvent(t, "did not ask for the protocol tds/8.0")
	if c, err := s.hello(good, nil); err != nil {
		t.Error(err)
	} else {
		c.Close()
	}

	name := makePaper(t, folder, "name", nil, func(c *x509.Certificate) { c.DNSNames, c.IPAddresses = []string{"shop.example"}, nil })
	s, _ = freshTDS(t, name.args()...)
	refused(s.strictDB(t, name.cert, ""), "shop.example")
	old := makePaper(t, folder, "old", nil, func(c *x509.Certificate) { c.NotAfter = time.Now().Add(-time.Minute) })
	s, _ = freshTDS(t, old.args()...)
	refused(s.strictDB(t, old.cert, ""), "expired")

	// Without a certificate there is nothing to speak of.
	s, _ = freshTDS(t)
	refused(s.strictDB(t, good.cert, ""), "handshake failure")
	s.waitEvent(t, "the server has no certificate")
}

// The one that came before its login in clear does not say its password.
func TestOnlyTLS(t *testing.T) {
	p := makePaper(t, t.TempDir(), "item", nil, nil)
	s := start(t, t.TempDir(), append([]string{"--tds", "0"}, p.args("--tls-only")...)...)
	exec1(t, s, "main", "CREATE DATABASE x")
	for _, how := range []string{"disable", "false", "true"} {
		db, _ := sql.Open("sqlserver", "sqlserver://any:one@"+s.tds+"?database=x&TrustServerCertificate=true&encrypt="+how)
		err := db.Ping()
		if err == nil {
			t.Errorf("encrypt=%s was let in", how)
		}
		t.Logf("encrypt=%s: %v", how, err)
		db.Close()
	}
	s.waitEvent(t, "--tls-only")
	s.waitEvent(t, "Encrypt=True")
	tdsIs(t, ask(t, s.strictDB(t, p.cert, ""), "SELECT 1"), "1")
}

func TestCertificateThatDoesNotServe(t *testing.T) {
	folder := t.TempDir()
	good, other := makePaper(t, folder, "item", nil, nil), makePaper(t, folder, "other", nil, nil)
	open := makePaper(t, folder, "open", nil, nil)
	os.Chmod(open.key, 0o640)
	signer, client := makePaper(t, folder, "signer", nil, authority), makePaper(t, folder, "client", nil, func(c *x509.Certificate) { c.ExtKeyUsage = []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth} })
	mixed := filepath.Join(folder, "mixed.pem")
	one, _ := os.ReadFile(good.cert)
	two, _ := os.ReadFile(signer.cert)
	writeFile(t, mixed, append(one, two...), 0o644)
	junk := filepath.Join(folder, "junk.pem")
	writeFile(t, junk, []byte("nothing"), 0o600)
	for _, c := range []struct {
		args []string
		want string
	}{
		{[]string{"--tls-cert", good.cert}, "go together"},
		{[]string{"--tls-key", good.key}, "go together"},
		{[]string{"--tls-only"}, "needs --tls-cert"},
		{[]string{"--tls-cert", good.cert + "x", "--tls-key", good.key}, "cannot read " + good.cert + "x"},
		{[]string{"--tls-cert", good.cert, "--tls-key", good.key + "x"}, "cannot read " + good.key + "x"},
		{[]string{"--tls-cert", good.cert, "--tls-key", other.key}, "is not the one of the certificate"},
		{[]string{"--tls-cert", open.cert, "--tls-key", open.key}, "others can read the key"},
		{[]string{"--tls-cert", junk, "--tls-key", good.key}, "has no certificate as PEM"},
		{[]string{"--tls-cert", good.cert, "--tls-key", junk}, "has no private key as PEM"},
		{[]string{"--tls-cert", signer.cert, "--tls-key", signer.key}, "CA:FALSE"},
		{[]string{"--tls-cert", client.cert, "--tls-key", client.key}, "is not for a server"},
		{[]string{"--tls-cert", mixed, "--tls-key", good.key}, "signed by the next one"},
	} {
		out, err := command(append([]string{t.TempDir(), "0", "--tds", "0"}, c.args...)...)
		if err == nil || !strings.Contains(out, c.want) {
			t.Errorf("%v: %v %s", c.args, err, out)
		}
	}
	if out, err := command(append([]string{t.TempDir(), "0"}, good.args()...)...); err == nil || !strings.Contains(out, "--tds") {
		t.Errorf("without --tds: %v %s", err, out)
	}
}

// A new certificate is used without starting again, and a wrong one is not.
func TestCertificateRenewed(t *testing.T) {
	folder := t.TempDir()
	p := makePaper(t, folder, "item", nil, nil)
	first := filepath.Join(folder, "first.pem")
	b, _ := os.ReadFile(p.cert)
	writeFile(t, first, b, 0o644)
	s, _ := freshTDS(t, p.args()...)
	before := s.strictDB(t, first, "")
	before.SetMaxOpenConns(1)
	spid := ask(t, before, "SELECT @@SPID")

	makePaper(t, folder, "item", nil, nil)
	s.waitEvent(t, "TLS certificate renewed")
	tdsIs(t, ask(t, s.strictDB(t, p.cert, ""), "SELECT 1"), "1")
	tdsIs(t, ask(t, before, "SELECT @@SPID"), spid)
	if err := s.strictDB(t, first, "").Ping(); err == nil {
		t.Error("the certificate of before is still used")
	}
	writeFile(t, p.cert, []byte("nothing"), 0o644)
	s.waitEvent(t, "TLS certificate not renewed")
	if _, err := s.hello(makeNothing(t), nil); err == nil {
		t.Error("any certificate is good")
	}
	tdsIs(t, ask(t, before, "SELECT @@SPID"), spid)
}

func makeNothing(t *testing.T) *paper { return makePaper(t, t.TempDir(), "nothing", nil, nil) }

// More than the bytes that the same key is for. The client answers the change with one of its own, which
// comes while the statement runs and does not end it.
func TestKeysThatChange(t *testing.T) {
	p := makePaper(t, t.TempDir(), "item", nil, nil)
	s, _ := freshTDS(t, p.args()...)
	db := s.strictDB(t, p.cert, "")
	db.SetMaxOpenConns(1)
	tdsDo(t, db, "CREATE TABLE item (id INT PRIMARY KEY)")
	for i := range 80 {
		tdsDo(t, db, "INSERT INTO item VALUES (@p1)", i)
	}
	tdsDo(t, db, "CREATE TABLE text (name NVARCHAR(MAX)); INSERT INTO text VALUES (@p1)", strings.Repeat("x", 60000))
	spid := ask(t, db, "SELECT @@SPID")
	for range 2 {
		rows, err := db.Query("SELECT name FROM item a CROSS JOIN item b CROSS JOIN text")
		if err != nil {
			t.Fatal(err)
		}
		size := 0
		var x sql.RawBytes
		for rows.Next() {
			if err := rows.Scan(&x); err != nil {
				t.Fatal(err)
			}
			size += len(x)
		}
		if rows.Err() != nil || size != 6400*60000 {
			t.Fatal(size, rows.Err())
		}
		tdsIs(t, ask(t, db, "SELECT @@SPID"), spid)
	}
}

// A statement is cancelled, by its client or because it left, and its locks go with it.
func TestStrictCancel(t *testing.T) {
	overTLS = makePaper(t, t.TempDir(), "item", nil, nil)
	defer func() { overTLS = nil }()
	s, db := freshTDS(t)
	tdsDo(t, db, "CREATE TABLE item (id INT PRIMARY KEY, n INT)")
	tdsDo(t, db, "INSERT INTO item VALUES (1, 0)")
	for range 11 {
		tdsDo(t, db, "INSERT INTO item SELECT id + (SELECT MAX(id) FROM item), 0 FROM item")
	}
	db.SetMaxOpenConns(1)
	spid := ask(t, db, "SELECT @@SPID")
	for _, q := range []string{"SELECT COUNT(*) FROM item a JOIN item b ON a.id < b.id JOIN item c ON c.id < b.id", "SELECT a.id, b.id FROM item a CROSS JOIN item b CROSS JOIN item c"} {
		with, end := context.WithCancel(ctx)
		time.AfterFunc(300*time.Millisecond, end)
		began := time.Now()
		rows, err := db.QueryContext(with, q)
		if err == nil {
			for rows.Next() {
			}
			err = rows.Err()
			rows.Close()
		}
		if !errors.Is(err, context.Canceled) || time.Since(began) > 2*time.Second {
			t.Errorf("%v after %v", err, time.Since(began))
		}
		tdsIs(t, ask(t, db, "SELECT @@SPID"), spid)
	}
	for _, polite := range []bool{true, false} {
		c, err := s.hello(overTLS, nil)
		if err != nil {
			t.Fatal(err)
		}
		c.Write(tdsLogin("x"))
		if _, err := tdsAnswer(c); err != nil {
			t.Fatal(err)
		}
		c.Write(tdsBatch("BEGIN TRAN; UPDATE item SET n = 5 WHERE id = 2; SELECT COUNT(*) FROM item a JOIN item b ON a.id < b.id JOIN item c ON c.id < b.id"))
		time.Sleep(300 * time.Millisecond)
		if polite {
			c.Close()
		} else {
			c.NetConn().(*net.TCPConn).SetLinger(0)
			c.NetConn().Close()
		}
		tdsDo(t, db, "SET LOCK_TIMEOUT 2000; UPDATE item SET n = 6 WHERE id = 2")
	}
}

// What breaks a handshake, or the connection after it, ends that connection and no other.
func TestBrokenHandshakes(t *testing.T) {
	p := makePaper(t, t.TempDir(), "item", nil, nil)
	s, _ := freshTDS(t, p.args()...)
	db := s.strictDB(t, p.cert, "")
	tdsIs(t, ask(t, db, "SELECT 1"), "1")
	// What a client says first.
	a, b := net.Pipe()
	go tls.Client(a, &tls.Config{ServerName: "localhost", NextProtos: []string{"tds/8.0"}}).Handshake()
	hello := make([]byte, 8192)
	n, _ := b.Read(hello)
	b.Close()
	hello = hello[:n]
	seed := time.Now().UnixNano()
	var all sync.WaitGroup
	for g := range 8 {
		all.Add(1)
		go func() {
			defer all.Done()
			r := mathrand.New(mathrand.NewSource(seed + int64(g)))
			for i := range 300 {
				if i%10 == 0 {
					// After the handshake, something that no key wrote.
					c, err := s.hello(p, nil)
					if err != nil {
						t.Error(err, "seed", seed)
						return
					}
					c.Write(tdsLogin("x"))
					tdsAnswer(c)
					junk := make([]byte, 5+r.Intn(300))
					r.Read(junk)
					copy(junk, []byte{23, 3, 3, 0, byte(len(junk) - 5)})
					c.NetConn().Write(junk)
					c.NetConn().SetReadDeadline(time.Now().Add(5 * time.Second))
					io.Copy(io.Discard, c.NetConn())
					c.NetConn().Close()
					continue
				}
				c, err := net.Dial("tcp", s.tds)
				if err != nil {
					t.Error(err, "seed", seed)
					return
				}
				m := bytes.Clone(hello)
				switch r.Intn(3) {
				case 0:
					m = m[:1+r.Intn(len(m))]
				case 1:
					for range 1 + r.Intn(4) {
						m[r.Intn(len(m))] = byte(r.Intn(256))
					}
				default:
					m = m[:6+r.Intn(len(m)-6)]
					r.Read(m[1:])
				}
				m[0] = 22
				c.Write(m)
				c.SetReadDeadline(time.Now().Add(20 * time.Millisecond))
				io.Copy(io.Discard, c)
				c.Close()
			}
		}()
	}
	all.Wait()
	if got, err := tryAsk(db, "SELECT 1"); err != nil || got != "1" {
		t.Error(got, err, "seed", seed)
	}
	// Many for the same reason are few events.
	if n := strings.Count(s.events(t), "connection refused"); n == 0 || n > 60 {
		t.Errorf("%d events", n)
	}
}

// Who says nothing, or stops in the middle, is let go, and the others do not wait for it.
func TestSilentHandshakes(t *testing.T) {
	p := makePaper(t, t.TempDir(), "item", nil, nil)
	s, _ := freshTDS(t, p.args()...)
	began := time.Now()
	silent := []net.Conn{}
	for i := range 60 {
		c, err := net.Dial("tcp", s.tds)
		if err != nil {
			t.Fatal(err)
		}
		switch i % 3 {
		case 1:
			c.Write([]byte{22, 3, 1, 2, 0, 1})
		case 2:
			c.Write(tdsPrelogin())
			tdsAnswer(c)
		}
		silent = append(silent, c)
	}
	db := s.strictDB(t, p.cert, "")
	for range 20 {
		tdsIs(t, ask(t, db, "SELECT 1"), "1")
	}
	if took := time.Since(began); took > 5*time.Second {
		t.Errorf("the others waited for %v", took)
	}
	for i, c := range silent {
		c.SetReadDeadline(began.Add(14 * time.Second))
		if _, err := io.Copy(io.Discard, c); err != nil {
			t.Errorf("silent client %d: %v after %v", i, err, time.Since(began))
			break
		}
		c.Close()
	}
	if took := time.Since(began); took < 9*time.Second {
		t.Errorf("let go after %v", took)
	}
	s.waitEvent(t, "took too long")
	// The time is for the login, and not for what comes after it.
	tdsIs(t, ask(t, db, "SELECT 1"), "1")
}

// A node that follows passes them on as they come, so the certificate that they see is the one of the
// node that leads.
func TestStrictThroughFollower(t *testing.T) {
	folder := t.TempDir()
	first, second := makePaper(t, folder, "first", nil, nil), makePaper(t, folder, "second", nil, nil)
	a := start(t, t.TempDir(), append([]string{"--tds", "0"}, first.args()...)...)
	exec1(t, a, "main", "CREATE DATABASE x")
	b := start(t, filepath.Join(t.TempDir(), "b"), append([]string{"--join", tokenOf(t, a.folder), "--tds", "0"}, second.args()...)...)
	inSync(t, a)
	db := b.strictDB(t, first.cert, "")
	db.SetMaxOpenConns(1)
	tdsDo(t, db, "CREATE TABLE item (id INT PRIMARY KEY, name NVARCHAR(MAX))")
	long := strings.Repeat("x", 300_000)
	tdsDo(t, db, "INSERT INTO item VALUES (1, @p1)", long)
	tdsIs(t, ask(t, db, "SELECT name FROM item"), long)
	with, end := context.WithCancel(ctx)
	time.AfterFunc(200*time.Millisecond, end)
	if _, err := db.ExecContext(with, "WAITFOR DELAY '00:00:20'"); err == nil {
		t.Error("nothing ended it")
	}
	// The one that leads goes, and the other takes its place with its own.
	exec1(t, a, "main", "SELECT 1")
	if out, err := command(a.folder, "--hand-over"); err != nil {
		t.Fatal(out)
	}
	after := b.strictDB(t, second.cert, "")
	var err error
	for range 100 {
		if err = after.Ping(); err == nil {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	if err != nil {
		t.Fatal(err)
	}
	tdsIs(t, ask(t, after, "SELECT LEN(name) FROM item"), "300000")
}

// What the TLS of a connection takes is counted while the connection is open.
func TestMemoryOfTLS(t *testing.T) {
	p := makePaper(t, t.TempDir(), "item", nil, nil)
	s, clear := freshTDS(t, p.args()...)
	before := used(t, clear, "transactions")
	db := s.strictDB(t, p.cert, "")
	conns := []*sql.Conn{}
	for range 20 {
		c, err := db.Conn(ctx)
		if err != nil {
			t.Fatal(err)
		}
		conns = append(conns, c)
	}
	if more := used(t, clear, "transactions") - before; more < 20*64<<10 {
		t.Errorf("20 connections count %d bytes", more)
	}
	for _, c := range conns {
		c.Close()
	}
	db.Close()
	givenBack(t, clear, "the connections with TLS")
}

// After a login that fails the client is the one that leaves, or it could lose what it was told. One
// that stays is not waited for long.
func TestLastWords(t *testing.T) {
	p := makePaper(t, t.TempDir(), "item", nil, nil)
	s, _ := freshTDS(t, p.args()...)
	strict, err := s.hello(p, nil)
	if err != nil {
		t.Fatal(err)
	}
	clear, err := net.Dial("tcp", s.tds)
	if err != nil {
		t.Fatal(err)
	}
	clear.Write(tdsPrelogin())
	tdsAnswer(clear)
	for _, c := range []net.Conn{clear, strict} {
		defer c.Close()
		c.Write(tdsLogin("nowhere"))
		if b, err := tdsAnswer(c); err != nil || !bytes.Contains(b, utf16le("nowhere")) {
			t.Fatalf("%q %v", b, err)
		}
		began := time.Now()
		c.SetReadDeadline(began.Add(5 * time.Second))
		_, err := c.Read(make([]byte, 1))
		if took := time.Since(began); !errors.Is(err, io.EOF) || took < 500*time.Millisecond || took > 3*time.Second {
			t.Errorf("%v after %v", err, took)
		}
	}
}
