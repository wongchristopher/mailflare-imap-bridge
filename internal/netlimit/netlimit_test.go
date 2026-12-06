package netlimit

import (
	"net"
	"testing"
	"time"
)

type addr string

func (a addr) Network() string { return "tcp" }
func (a addr) String() string  { return string(a) }

func TestAllow(t *testing.T) {
	l := New(nil, 3, time.Minute, nil)
	now := time.Now()
	l.now = func() time.Time { return now }
	for i := range 3 {
		if !l.allow(addr("203.0.113.5:1000")) {
			t.Fatalf("connection %d refused", i)
		}
	}
	if l.allow(addr("203.0.113.5:1001")) {
		t.Fatal("4th connection allowed")
	}
	if !l.allow(addr("203.0.113.6:1000")) {
		t.Fatal("other IP refused")
	}
	if !l.allow(addr("127.0.0.1:5")) || !l.allow(addr("127.0.0.1:5")) || !l.allow(addr("127.0.0.1:5")) || !l.allow(addr("127.0.0.1:5")) {
		t.Fatal("loopback limited")
	}
	now = now.Add(time.Minute)
	if !l.allow(addr("203.0.113.5:1002")) {
		t.Fatal("still refused after the window")
	}
}

func TestAccept(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	l := New(ln, 1, time.Minute, nil)
	defer l.Close()
	go net.Dial("tcp", ln.Addr().String())
	c, err := l.Accept()
	if err != nil {
		t.Fatal(err)
	}
	c.Close()
}
