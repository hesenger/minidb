package server

import (
	"bytes"
	"crypto/cipher"
	"crypto/hkdf"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"net"
	"strings"
	"testing"
	"time"

	"golang.org/x/crypto/chacha20poly1305"
)

// peer speaks the protocol between nodes, written again from what link.blood and cluster.blood
// say, so that both ends cannot be wrong in the same way.
type peer struct {
	net.Conn
	out, in  cipher.AEAD
	sent, of uint64
}

const (
	kindHello, kindRefused                           = 1, 2
	kindJoin, kindPlan, kindFollow, kindBack, kindGo = 16, 17, 19, 20, 21
	kindAppend, kindHave, kindState                  = 22, 23, 24
)

func call(t *testing.T, token string, node uint64) *peer {
	t.Helper()
	p := strings.Split(token, "/")
	conn, err := net.Dial("tcp", p[0])
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	conn.SetDeadline(time.Now().Add(20 * time.Second))
	start := []byte("firecrest link 1\n\x00\x00")
	mine := make([]byte, 32)
	rand.Read(mine)
	conn.Write(append(bytes.Clone(start), mine...))
	theirs := make([]byte, len(start)+32)
	if _, err := io.ReadFull(conn, theirs); err != nil || !bytes.Equal(theirs[:len(start)], start) {
		t.Fatalf("start %q %v", theirs, err)
	}
	key, _ := hex.DecodeString(p[2])
	keys, err := hkdf.Key(sha256.New, key, append(mine, theirs[len(start):]...), "firecrest link 1", 64)
	if err != nil {
		t.Fatal(err)
	}
	l := &peer{Conn: conn}
	l.out, _ = chacha20poly1305.New(keys[:32])
	l.in, _ = chacha20poly1305.New(keys[32:])
	hello := binary.LittleEndian.AppendUint32(nil, 5)
	hello = binary.LittleEndian.AppendUint32(hello, 5)
	hello = binary.LittleEndian.AppendUint64(hello, node)
	l.send(kindHello, text(text(hello, p[1]), "9.9.9"))
	if kind, body := l.receive(t); kind != kindHello || !strings.Contains(string(body), p[1]) {
		t.Fatalf("hello %d %q", kind, body)
	}
	return l
}

func text(b []byte, s string) []byte {
	return append(binary.LittleEndian.AppendUint32(b, uint32(len(s))), s...)
}

func nonce(n uint64) []byte {
	return binary.LittleEndian.AppendUint64(make([]byte, 4, 12), n)
}

func (p *peer) send(kind byte, body []byte) {
	size := binary.LittleEndian.AppendUint32(nil, uint32(1+len(body)+16))
	p.Write(p.out.Seal(size, nonce(p.sent), append([]byte{kind}, body...), size))
	p.sent++
}

func (p *peer) numbers(kind byte, of ...uint64) {
	var b []byte
	for _, n := range of {
		b = binary.LittleEndian.AppendUint64(b, n)
	}
	p.send(kind, b)
}

var errLeft = errors.New("it closed the connection")

func (p *peer) next() (byte, []byte, error) {
	size := make([]byte, 4)
	if _, err := io.ReadFull(p, size); err != nil {
		return 0, nil, errLeft
	}
	b := make([]byte, binary.LittleEndian.Uint32(size))
	if _, err := io.ReadFull(p, b); err != nil {
		return 0, nil, errLeft
	}
	b, err := p.in.Open(nil, nonce(p.of), b, size)
	if err != nil {
		return 0, nil, err
	}
	p.of++
	return b[0], b[1:], nil
}

func (p *peer) receive(t *testing.T) (byte, []byte) {
	t.Helper()
	kind, body, err := p.next()
	if err != nil {
		t.Fatal(err)
	}
	return kind, body
}

// until skips to the first message of a kind.
func (p *peer) until(t *testing.T, kind byte) []byte {
	t.Helper()
	for {
		k, body := p.receive(t)
		if k == kind {
			return body
		}
		if k == kindRefused {
			t.Fatalf("refused: %s", body)
		}
	}
}

// refused wants to be turned away for a reason.
func (p *peer) refused(t *testing.T, why string) {
	t.Helper()
	for {
		k, body, err := p.next()
		if err != nil {
			t.Fatalf("no refusal: %v", err)
		}
		if k == kindRefused {
			if !strings.Contains(string(body), why) {
				t.Errorf("refused because %q, and not %q", body, why)
			}
			return
		}
	}
}

func word(b []byte, i int) uint64 { return binary.LittleEndian.Uint64(b[8*i:]) }

// join gives the number of the node, and what the leader told it about the cluster.
func join(t *testing.T, token, id string) (*peer, uint64, []byte) {
	t.Helper()
	p := call(t, token, 0)
	p.send(kindJoin, text(text(nil, id), "127.0.0.1:1"))
	plan := p.until(t, kindPlan)
	return p, word(plan, 0), plan[8:]
}

// callAs is a node that joined before, and says first what it knows.
func callAs(t *testing.T, token string, node uint64, plan []byte) *peer {
	t.Helper()
	p := call(t, token, node)
	p.send(kindState, append(make([]byte, 8), plan...))
	return p
}

func TestProtocolBetweenNodes(t *testing.T) {
	a := start(t, t.TempDir())
	token := tokenOf(t, a.folder)
	a.says(t, "alert: arbiter")
	time.Sleep(300 * time.Millisecond)
	p, node, plan := join(t, token, "0123456789abcdef")
	if node != 2 {
		t.Fatalf("node %d", node)
	}
	if again, n, _ := join(t, token, "0123456789abcdef"); n != 2 {
		t.Errorf("the same node is now %d", n)
	} else {
		again.Close()
	}
	p.numbers(kindFollow, 0, 0, 0, 1, 0)
	if from := word(p.until(t, kindGo), 0); from != 0 {
		t.Fatalf("goes on from %d", from)
	}

	// Takes what comes, and checks that records are whole and in order.
	last, mark := uint64(0), uint64(0)
	take := func() uint64 {
		t.Helper()
		body := p.until(t, kindAppend)
		confirmed, rest := word(body, 0), body[8:]
		for len(rest) > 0 {
			size := 40 + binary.LittleEndian.Uint64(rest[32:])
			if crc32.Checksum(rest[4:size], crc32.MakeTable(crc32.Castagnoli)) != binary.LittleEndian.Uint32(rest) {
				t.Fatal("damaged record")
			}
			if n := word(rest, 1); n != last+1 {
				t.Fatalf("entry %d after %d", n, last)
			}
			last, mark = last+1, uint64(binary.LittleEndian.Uint32(rest))
			rest = rest[size:]
		}
		return confirmed
	}
	for range 5 {
		take()
		p.numbers(kindHave, last)
	}
	nodes(t, a, "1 leader in sync;2 follower in sync")
	c := a.on(t, "main")
	before := last
	done := later(t, c, "CREATE TABLE t (id INT PRIMARY KEY)")
	for last == before {
		if take() > before {
			t.Error("confirmed without this node")
		}
		if last == before {
			p.numbers(kindHave, last)
		}
	}
	// Saying the old number keeps the commit waiting.
	p.numbers(kindHave, before)
	if take() > before {
		t.Error("confirmed without this node")
	}
	p.numbers(kindHave, last)
	done("CREATE TABLE")
	if take() != last {
		t.Error("not confirmed")
	}
	p.numbers(kindHave, last+1)
	p.refused(t, "not sent")

	// It counts for a little longer, and until then it has to have what it had.
	early := callAs(t, token, 2, plan)
	early.until(t, kindPlan)
	early.numbers(kindFollow, 0, 0, 0, 1, 0)
	early.refused(t, "only has up to entry 0")
	happened(t, a.folder, "out of sync")

	// Where two logs part. The first entry was made before the cluster, in epoch 0, and the others
	// in the first start of the first epoch.
	const term = 1 << 20
	at := func(last, epoch, first, mark uint64) string {
		t.Helper()
		p := callAs(t, token, 2, plan)
		defer p.Close()
		p.until(t, kindPlan)
		out := ""
		for range 20 {
			p.numbers(kindFollow, last, epoch, first, 1, mark)
			kind, body := p.receive(t)
			out += fmt.Sprintf("%d:%d ", kind, word(body, 0))
			if kind == kindGo {
				return out
			}
			last, epoch, first, mark = word(body, 0), 0, 0, 0
		}
		return out
	}
	if got := at(last, term, 2, mark); got != fmt.Sprintf("%d:%d ", kindGo, last) {
		t.Errorf("with the same: %s", got)
	}
	// The numbers are the same, and the entry is another.
	if got := at(last, term, 1, mark+1); got != fmt.Sprintf("%d:0 %d:0 ", kindBack, kindGo) {
		t.Errorf("with another entry: %s", got)
	}
	if got := at(last+5, term, 1, 0); got != fmt.Sprintf("%d:%d %d:1 %d:0 %d:0 ", kindBack, last, kindBack, kindBack, kindGo) {
		t.Errorf("with more than the leader: %s", got)
	}
	if got := at(0, 0, 0, 0); got != fmt.Sprintf("%d:0 ", kindGo) {
		t.Errorf("with nothing: %s", got)
	}

	// Who knows a later leader does not follow this one.
	late := callAs(t, token, 2, plan)
	late.until(t, kindPlan)
	late.numbers(kindFollow, 0, 0, 0, 9, 0)
	late.refused(t, "epoch 9")
	stranger := call(t, token, 7)
	stranger.refused(t, "not in the cluster")
	odd := call(t, token, 0)
	odd.send(kindJoin, text(text(nil, "0123456789abcdef"), "127.0.0.1:1\nleader 2"))
	odd.refused(t, "makes no sense")
	odd = call(t, token, 0)
	odd.send(kindJoin, []byte{1})
	odd.refused(t, "makes no sense")
	// The server is still there.
	wants(t, c, "SELECT COUNT(*) FROM t", 0)
}
