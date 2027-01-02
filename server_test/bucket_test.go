package server

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/md5"
	"crypto/sha256"
	"crypto/tls"
	"encoding/base64"
	"encoding/hex"
	"encoding/pem"
	"fmt"
	"io"
	"log"
	"maps"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// bucket is a small S3 that checks every signature and can do badly. Its lists are short, so that
// they need more than one request.
type bucket struct {
	mu    sync.Mutex
	files map[string][]byte
	// How often a request goes wrong, from 0 to 1, in each of the ways below.
	harm float64
	ways []string
	down bool
	// It can be read and not written.
	full bool
	// Who asks may remove files. After this many it goes away, if it is not 0.
	removes bool
	breaks  int
	// The names that there were after each one that was removed, and everything that ever was.
	left [][]string
	ever map[string][]byte
	// What was asked that no one should ask.
	wrong []string
	did   map[string]int
	url   string
}

const access, secret = "AKTEST", "secret/of+tests"

func newBucket(t *testing.T) *bucket {
	b := &bucket{files: map[string][]byte{}, did: map[string]int{}, ever: map[string][]byte{}}
	s := httptest.NewUnstartedServer(b)
	s.Config.ErrorLog = log.New(io.Discard, "", 0)
	s.Start()
	t.Cleanup(s.Close)
	t.Cleanup(func() {
		b.mu.Lock()
		defer b.mu.Unlock()
		for _, w := range b.wrong {
			t.Error(w)
		}
	})
	b.url = s.URL
	return b
}

func (b *bucket) set(f func()) { b.mu.Lock(); defer b.mu.Unlock(); f() }

func mac(key []byte, what string) []byte {
	m := hmac.New(sha256.New, key)
	m.Write([]byte(what))
	return m.Sum(nil)
}

// why is the code of what is wrong with who asks, or nothing.
func why(r *http.Request, body []byte) string {
	h := r.Header
	sum := sha256.Sum256(body)
	if h.Get("x-amz-content-sha256") != hex.EncodeToString(sum[:]) {
		return "XAmzContentSHA256Mismatch"
	}
	at, err := time.Parse("20060102T150405Z", h.Get("x-amz-date"))
	if err != nil || time.Since(at).Abs() > 15*time.Minute {
		return "RequestTimeTooSkewed"
	}
	auth := strings.Split(strings.TrimPrefix(h.Get("authorization"), "AWS4-HMAC-SHA256 "), ", ")
	if len(auth) != 3 {
		return "AccessDenied"
	}
	who := strings.Split(strings.TrimPrefix(auth[0], "Credential="), "/")
	if len(who) != 5 || who[0] != access {
		return "InvalidAccessKeyId"
	}
	signed := strings.TrimPrefix(auth[1], "SignedHeaders=")
	names := strings.Split(signed, ";")
	all := ""
	for _, n := range names {
		v := h.Get(n)
		if n == "host" {
			v = r.Host
		}
		all += n + ":" + strings.TrimSpace(v) + "\n"
	}
	for n := range h {
		if n = strings.ToLower(n); strings.HasPrefix(n, "x-amz-") && !slices.Contains(names, n) {
			return "AccessDenied"
		}
	}
	if !slices.IsSorted(names) || !slices.Contains(names, "host") {
		return "AccessDenied"
	}
	var query []string
	for k, vs := range r.URL.Query() {
		for _, v := range vs {
			query = append(query, strings.ReplaceAll(url.QueryEscape(k)+"="+url.QueryEscape(v), "+", "%20"))
		}
	}
	slices.Sort(query)
	request := sha256.Sum256([]byte(strings.Join([]string{r.Method, r.URL.EscapedPath(), strings.Join(query, "&"), all, signed, hex.EncodeToString(sum[:])}, "\n")))
	what := strings.Join([]string{"AWS4-HMAC-SHA256", h.Get("x-amz-date"), strings.Join(who[1:], "/"), hex.EncodeToString(request[:])}, "\n")
	key := []byte("AWS4" + secret)
	for _, w := range who[1:] {
		key = mac(key, w)
	}
	if who[1] != h.Get("x-amz-date")[:8] || who[3] != "s3" || who[4] != "aws4_request" || "Signature="+hex.EncodeToString(mac(key, what)) != auth[2] {
		return "SignatureDoesNotMatch"
	}
	return ""
}

func refuse(w http.ResponseWriter, status int, code string) {
	w.Header().Set("content-type", "application/xml")
	w.WriteHeader(status)
	fmt.Fprintf(w, "<?xml version=\"1.0\" encoding=\"UTF-8\"?>\n<Error><Code>%s</Code><Message>no</Message></Error>", code)
}

// drop ends the connection, after some bytes of the answer.
func drop(w http.ResponseWriter, some string) {
	c, buf, err := w.(http.Hijacker).Hijack()
	if err == nil {
		buf.WriteString(some)
		buf.Flush()
		c.Close()
	}
}

func (b *bucket) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	b.mu.Lock()
	harm := ""
	if len(b.ways) > 0 && rand.Float64() < b.harm {
		harm = b.ways[rand.IntN(len(b.ways))]
		b.did[harm]++
	}
	down := b.down
	b.mu.Unlock()
	if harm == "cut" && r.Method == "PUT" {
		io.CopyN(io.Discard, r.Body, r.ContentLength/2)
		drop(w, "")
		return
	}
	body, err := io.ReadAll(r.Body)
	if err != nil {
		return
	}
	if down || harm == "fail" {
		refuse(w, 503, "SlowDown")
		return
	}
	if harm == "late" {
		time.Sleep(time.Duration(rand.IntN(700)) * time.Millisecond)
	}
	if code := why(r, body); code != "" {
		refuse(w, 403, code)
		return
	}
	name, key, _ := strings.Cut(strings.TrimPrefix(r.URL.Path, "/"), "/")
	if name != "tests" {
		refuse(w, 404, "NoSuchBucket")
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	switch {
	case r.Method == "PUT" && b.full:
		refuse(w, 403, "AccessDenied")
	case r.Method == "PUT":
		sum := md5.Sum(body)
		if r.Header.Get("content-md5") != base64.StdEncoding.EncodeToString(sum[:]) {
			refuse(w, 400, "BadDigest")
			return
		}
		if old, ok := b.files[key]; ok && !bytes.Equal(old, body) {
			b.wrong = append(b.wrong, key+" was written again with something else")
		}
		b.files[key], b.ever[key] = body, body
		if harm == "lose" {
			drop(w, "")
		}
	case r.Method == "DELETE" && b.removes:
		delete(b.files, key)
		b.left = append(b.left, slices.Collect(maps.Keys(b.files)))
		if b.breaks > 0 {
			b.breaks--
			b.down = b.breaks == 0
		}
		if harm == "lose" {
			drop(w, "")
			return
		}
		w.WriteHeader(204)
	case r.Method == "GET" && key == "":
		b.list(w, r.URL.Query(), harm)
	case r.Method == "GET":
		file, ok := b.files[key]
		if !ok {
			refuse(w, 404, "NoSuchKey")
			return
		}
		if harm == "cut" || harm == "lose" {
			drop(w, fmt.Sprintf("HTTP/1.1 200 OK\r\nContent-Length: %d\r\n\r\n%s", len(file), file[:len(file)/2]))
			return
		}
		if harm == "damage" {
			file = bytes.Clone(file)
			file[rand.IntN(len(file))] ^= 4
		}
		w.Header().Set("content-length", strconv.Itoa(len(file)))
		w.Write(file)
	default:
		refuse(w, 403, "AccessDenied")
	}
}

func (b *bucket) list(w http.ResponseWriter, q url.Values, harm string) {
	prefix, from := q.Get("prefix"), q.Get("start-after")
	if token, err := base64.StdEncoding.DecodeString(q.Get("continuation-token")); err == nil && len(token) > 0 {
		from = string(token)
	}
	if q.Get("list-type") != "2" || q.Get("delimiter") != "/" {
		b.wrong = append(b.wrong, "a list that is not known: "+q.Encode())
	}
	seen := map[string]bool{}
	var all []string
	for k := range b.files {
		if rest, ok := strings.CutPrefix(k, prefix); ok {
			if folder, _, ok := strings.Cut(rest, "/"); ok {
				k = prefix + folder + "/"
			}
			if k > from && !seen[k] {
				seen[k] = true
				all = append(all, k)
			}
		}
	}
	slices.Sort(all)
	out := "<?xml version=\"1.0\" encoding=\"UTF-8\"?>\n<ListBucketResult xmlns=\"http://s3.amazonaws.com/doc/2006-03-01/\"><Name>tests</Name><Prefix>" + prefix + "</Prefix>"
	if len(all) > 5 {
		all = all[:5]
		out += "<IsTruncated>true</IsTruncated><NextContinuationToken>" + base64.StdEncoding.EncodeToString([]byte(all[4])) + "</NextContinuationToken>"
	} else {
		out += "<IsTruncated>false</IsTruncated>"
	}
	for _, k := range all {
		if strings.HasSuffix(k, "/") {
			out += "<CommonPrefixes><Prefix>" + k + "</Prefix></CommonPrefixes>"
		} else {
			out += fmt.Sprintf("<Contents><Key>%s</Key><LastModified>2027-01-01T00:00:00.000Z</LastModified><ETag>&quot;x&quot;</ETag><Size>%d</Size></Contents>", k, len(b.files[k]))
		}
	}
	out += "</ListBucketResult>"
	if harm == "cut" || harm == "lose" {
		drop(w, fmt.Sprintf("HTTP/1.1 200 OK\r\nContent-Length: %d\r\n\r\n%s", len(out), out[:len(out)/2]))
		return
	}
	io.WriteString(w, out)
}

// folder puts what the bucket has in a folder, to be read as one.
func (b *bucket) folder(t *testing.T, in string) string {
	t.Helper()
	b.mu.Lock()
	defer b.mu.Unlock()
	root := t.TempDir()
	for k, v := range b.files {
		if rest, ok := strings.CutPrefix(k, in); ok {
			file := filepath.Join(root, rest)
			os.MkdirAll(filepath.Dir(file), 0o755)
			if err := os.WriteFile(file, v, 0o644); err != nil {
				t.Fatal(err)
			}
		}
	}
	return root
}

// env is what a command needs to reach the bucket.
func (b *bucket) env(more ...string) []string {
	return append(append(os.Environ(), "AWS_ACCESS_KEY_ID="+access, "AWS_SECRET_ACCESS_KEY="+secret, "AWS_ENDPOINT_URL="+b.url), more...)
}

func (b *bucket) command(env []string, args ...string) (string, error) {
	c, stop := context.WithTimeout(ctx, time.Minute)
	defer stop()
	cmd := exec.CommandContext(c, "../firecrest", args...)
	cmd.Env = env
	out, err := cmd.CombinedOutput()
	return strings.TrimSpace(string(out)), err
}

func (b *bucket) backUp(t *testing.T, folder string) keys {
	t.Helper()
	out, err := b.command(b.env(), folder, "--backup", "s3://tests/some/where")
	m := keyLine.FindStringSubmatch(out)
	if err != nil || m == nil {
		t.Fatalf("no backups: %v %s", err, out)
	}
	setting(t, folder, "every", "1")
	return keysOf(t, m[1])
}

var allWays = []string{"fail", "late", "cut", "lose", "damage"}

// With a bucket that fails in every way, and a server and a restore that are killed, everything that
// was confirmed comes back.
func TestBackupToABucket(t *testing.T) {
	t.Parallel()
	b := newBucket(t)
	s := start(t, t.TempDir())
	exec1(t, s, "main", "CREATE DATABASE x")
	exec1(t, s, "x", "CREATE TABLE big (id BIGINT PRIMARY KEY, x TEXT)")
	fill(t, s, 0, 20)
	for w := range 4 {
		exec1(t, s, "x", fmt.Sprintf("CREATE TABLE w%d (n INT PRIMARY KEY, x TEXT)", w))
	}
	k := b.backUp(t, s.folder)
	setting(t, s.folder, "full", "2")
	b.set(func() { b.harm, b.ways = 0.2, allWays })
	sure := make([][]sent, 4)
	for range 6 {
		done := transfers(t, s, 4)
		time.Sleep(time.Duration(1000+rand.IntN(2000)) * time.Millisecond)
		s.kill()
		for w, more := range done() {
			sure[w] = append(sure[w], more...)
		}
		s = start(t, s.folder)
	}
	setting(t, s.folder, "full", "1000000")
	backedUp(t, s)
	said := events(t, s.folder)
	s.said.Lock()
	said += s.said.text.String()
	s.said.Unlock()
	if strings.Contains(said, secret) || strings.Contains(said, k.text) {
		t.Error("a secret was written")
	}
	s.kill()
	t.Logf("%v", b.did)

	place := b.folder(t, "some/where/")
	all := histories(t, place)
	if len(all) != 1 {
		t.Fatalf("histories: %v\n%s", all, events(t, s.folder))
	}
	want := restore(t, k, place)
	folder := filepath.Join(t.TempDir(), "restored")
	kills := 0
	for tries := 0; ; tries++ {
		if tries == 60 {
			t.Fatal("it never ends")
		}
		c, stop := context.WithTimeout(ctx, time.Duration(200+rand.IntN(200)*(1+tries))*time.Millisecond)
		cmd := exec.CommandContext(c, "../firecrest", folder, "--restore", "s3://tests/some/where")
		cmd.Env = b.env("FIRECREST_BACKUP_KEY=" + k.text)
		out, err := cmd.CombinedOutput()
		was := c.Err()
		stop()
		if err == nil || was != nil && wasDone(folder) {
			break
		}
		if was == nil && !strings.Contains(string(out), "answered 503") && !strings.Contains(string(out), "no connection") && !strings.Contains(string(out), "is damaged") {
			t.Fatalf("%v %s", err, out)
		}
		kills++
	}
	t.Logf("the restore stopped %d times", kills)
	sameFiles(t, want, folder)
	m := start(t, folder).on(t, "x")
	for w := range sure {
		last := sure[w][len(sure[w])-1].n
		if got := one(t, m, fmt.Sprintf("SELECT COUNT(*) FROM w%d", w)); got < last || got > last+1 {
			t.Errorf("%d rows of client %d, and not %d", got, w, last)
		}
	}
}

// What is wrong with a bucket is said, and it can be away for some time.
func TestBucketIsRefused(t *testing.T) {
	t.Parallel()
	b := newBucket(t)
	folder := t.TempDir()
	try := func(want, place string, env ...string) {
		t.Helper()
		if out, err := b.command(b.env(env...), folder, "--backup", place); err == nil || !strings.Contains(out, want) {
			t.Errorf("not refused because of %q: %v %s", want, err, out)
		}
	}
	try("SignatureDoesNotMatch; are AWS_ACCESS_KEY_ID", "s3://tests/a", "AWS_SECRET_ACCESS_KEY=other")
	try("InvalidAccessKeyId", "s3://tests/a", "AWS_ACCESS_KEY_ID=other")
	try("NoSuchBucket", "s3://others/a")
	try("is not an address with https", "s3://tests/a", "AWS_ENDPOINT_URL=http://example.com")
	try("give AWS_REGION", "s3://tests/a", "AWS_ENDPOINT_URL=", "AWS_REGION=", "AWS_DEFAULT_REGION=")
	try("give who asks", "s3://tests/a", "AWS_ACCESS_KEY_ID=")
	try("end after some hours", "s3://tests/a", "AWS_SESSION_TOKEN=x")
	b.set(func() { b.files["mine/a/b"] = []byte("x") })
	try("is not empty", "s3://tests/mine")
	if got := names(t, folder); len(got) > 0 {
		t.Errorf("it left %v", got)
	}

	s := start(t, folder)
	k := b.backUp(t, folder)
	backedUp(t, s)
	alerts(t, s.on(t, "main"), "backup key")
	b.set(func() { b.down = true })
	exec1(t, s, "main", "CREATE TABLE t (id INT PRIMARY KEY)", "INSERT INTO t VALUES (1)")
	// Each time it asks again for some seconds.
	time.Sleep(4 * time.Second)
	s.says(t, "alert: backup to s3://tests/some/where: s3://tests/some/where answered 503 SlowDown")
	b.set(func() { b.down = false })
	backedUp(t, s)
	b.set(func() { b.full = true })
	exec1(t, s, "main", "INSERT INTO t VALUES (2)")
	s.says(t, "where answered 403 AccessDenied; who asks may not do this")
	b.set(func() { b.full = false })
	backedUp(t, s)
	got := b.folder(t, "some/where/")
	if n := one(t, start(t, restore(t, k, got)).on(t, "main"), "SELECT COUNT(*) FROM t"); n != 2 {
		t.Errorf("%d rows", n)
	}
}

// With a certificate of its own, over HTTPS.
func TestBucketOverHTTPS(t *testing.T) {
	t.Parallel()
	b := newBucket(t)
	ca, leaf := certificates(t)
	file := filepath.Join(t.TempDir(), "ca.pem")
	if err := os.WriteFile(file, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: ca}), 0o600); err != nil {
		t.Fatal(err)
	}
	s := httptest.NewUnstartedServer(b)
	s.TLS = &tls.Config{Certificates: []tls.Certificate{leaf}}
	s.Config.ErrorLog = log.New(io.Discard, "", 0)
	s.StartTLS()
	t.Cleanup(s.Close)
	env := b.env("AWS_ENDPOINT_URL="+s.URL, "SSL_CERT_FILE="+file)
	folder := t.TempDir()
	if out, err := b.command(b.env("AWS_ENDPOINT_URL="+s.URL), folder, "--backup", "s3://tests/a"); err == nil || !strings.Contains(out, "no secure connection") {
		t.Errorf("%v %s", err, out)
	}
	if out, err := b.command(env, folder, "--backup", "s3://tests/a"); err != nil {
		t.Errorf("%v %s", err, out)
	}
}
