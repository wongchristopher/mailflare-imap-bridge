package imapgw

import (
	"errors"
	"net"
	"sync"
	"time"
)

// Before login, a client may not make the server hold much for it. gluon reads an IMAP
// literal ({N} followed by N bytes) into a buffer of N bytes allocated up front, up to
// 70 MiB, so a handful of anonymous connections each announcing a huge literal could
// exhaust the container's memory. A genuine pre-login exchange (CAPABILITY, ID, LOGIN with
// a password in a literal at the most) is a few hundred bytes. The gate sits between the
// listener and gluon and, until gluon reports the session logged in, closes a connection
// that announces a literal over preAuthMaxLiteral, sends more than preAuthMaxBytes, or
// stays unauthenticated for preAuthTimeout.
const (
	preAuthMaxBytes   = 64 << 10
	preAuthMaxLiteral = 8 << 10
)

// Variables so tests can shorten them.
var (
	preAuthTimeout = 60 * time.Second
	preAuthGrace   = 500 * time.Millisecond // a login's event may trail its reply a little
)

var errPreAuthLimit = errors.New("imapgw: unauthenticated connection over its limits")

type gate struct {
	mu       sync.Mutex
	conns    map[string]*gateConn // by remote address, while not yet logged in
	sessions map[int]string       // gluon session id -> remote address
}

func newGate() *gate {
	return &gate{conns: map[string]*gateConn{}, sessions: map[int]string{}}
}

func (g *gate) wrap(l net.Listener) net.Listener { return &gateListener{Listener: l, g: g} }

// sessionAdded and loggedIn follow gluon's events.
func (g *gate) sessionAdded(id int, remote string) {
	g.mu.Lock()
	g.sessions[id] = remote
	g.mu.Unlock()
}

func (g *gate) loggedIn(id int) {
	g.mu.Lock()
	c := g.conns[g.sessions[id]]
	g.mu.Unlock()
	if c != nil {
		c.open()
	}
}

func (g *gate) sessionRemoved(id int) {
	g.mu.Lock()
	delete(g.sessions, id)
	g.mu.Unlock()
}

type gateListener struct {
	net.Listener
	g *gate
}

func (l *gateListener) Accept() (net.Conn, error) {
	c, err := l.Listener.Accept()
	if err != nil {
		return nil, err
	}
	gc := &gateConn{Conn: c, g: l.g, key: c.RemoteAddr().String(), opened: make(chan struct{})}
	l.g.mu.Lock()
	l.g.conns[gc.key] = gc
	l.g.mu.Unlock()
	gc.timer = time.AfterFunc(preAuthTimeout, func() {
		select {
		case <-gc.opened:
		default:
			gc.Conn.Close()
		}
	})
	return gc, nil
}

type gateConn struct {
	net.Conn
	g      *gate
	key    string
	timer  *time.Timer
	opened chan struct{}
	once   sync.Once

	// read only by Read, which gluon calls from one goroutine
	read    int
	inBrace bool
	lit     int64
	digits  int
}

// open lifts the limits: the session is logged in.
func (c *gateConn) open() {
	c.once.Do(func() {
		close(c.opened)
		c.timer.Stop()
		c.g.mu.Lock()
		if c.g.conns[c.key] == c {
			delete(c.g.conns, c.key)
		}
		c.g.mu.Unlock()
	})
}

func (c *gateConn) isOpen() bool {
	select {
	case <-c.opened:
		return true
	default:
		return false
	}
}

func (c *gateConn) Read(p []byte) (int, error) {
	n, err := c.Conn.Read(p)
	if n > 0 && !c.isOpen() && c.violates(p[:n]) {
		// The login's event can trail its reply by a moment; a client that sent its next
		// command at once isn't an attacker. Wait briefly before deciding.
		select {
		case <-c.opened:
		case <-time.After(preAuthGrace):
			c.Conn.Close()
			return 0, errPreAuthLimit
		}
	}
	return n, err
}

// violates counts the bytes and scans them for a literal announcement over the limit.
func (c *gateConn) violates(b []byte) bool {
	c.read += len(b)
	if c.read > preAuthMaxBytes {
		return true
	}
	for _, ch := range b {
		switch {
		case ch == '{':
			c.inBrace, c.lit, c.digits = true, 0, 0
		case !c.inBrace:
		case ch >= '0' && ch <= '9':
			c.lit = c.lit*10 + int64(ch-'0')
			if c.digits++; c.digits > 9 || c.lit > preAuthMaxLiteral {
				return true
			}
		default: // "}", "+}" or anything else ends the number
			c.inBrace = false
		}
	}
	return false
}

func (c *gateConn) Close() error {
	c.timer.Stop()
	c.g.mu.Lock()
	if c.g.conns[c.key] == c {
		delete(c.g.conns, c.key)
	}
	c.g.mu.Unlock()
	return c.Conn.Close()
}
