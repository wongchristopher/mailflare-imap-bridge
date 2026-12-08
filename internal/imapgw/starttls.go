package imapgw

import (
	"bufio"
	"bytes"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"strings"
	"sync"
	"time"
)

// RequireSTARTTLS wraps the plain IMAP listener (port 143) so that no password can be
// sent in the clear. gluon would accept LOGIN before STARTTLS (it has no LOGINDISABLED
// option), so this listener speaks the pre-TLS part of IMAP itself: it advertises
// STARTTLS and LOGINDISABLED, answers CAPABILITY, NOOP, ID and LOGOUT, refuses LOGIN and
// AUTHENTICATE ([PRIVACYREQUIRED]) and everything else, and after STARTTLS hands gluon
// the TLS connection, as on port 993. gluon's own greeting on that connection is
// dropped: after STARTTLS the client expects none (RFC 3501 §6.2.1).
func RequireSTARTTLS(l net.Listener, cfg *tls.Config) net.Listener {
	s := &startTLSListener{Listener: l, cfg: cfg, conns: make(chan net.Conn), done: make(chan struct{})}
	go s.acceptLoop()
	return s
}

// preTLSTimeout bounds the whole pre-TLS dialogue and handshake (a variable for tests).
var preTLSTimeout = 60 * time.Second

const (
	preTLSCommands = 20
	preTLSLineMax  = 1024
	preTLSCaps     = "IMAP4rev1 STARTTLS LOGINDISABLED ID"
)

type startTLSListener struct {
	net.Listener
	cfg       *tls.Config
	conns     chan net.Conn
	done      chan struct{}
	closeOnce sync.Once
	err       error
	errOnce   sync.Once
}

func (s *startTLSListener) acceptLoop() {
	for {
		c, err := s.Listener.Accept()
		if err != nil {
			var ne net.Error
			if errors.As(err, &ne) && ne.Timeout() {
				continue
			}
			s.errOnce.Do(func() { s.err = err })
			s.Close()
			return
		}
		go func() {
			tc, err := s.negotiate(c)
			if err != nil {
				c.Close()
				return
			}
			select {
			case s.conns <- tc:
			case <-s.done:
				tc.Close()
			}
		}()
	}
}

func (s *startTLSListener) Accept() (net.Conn, error) {
	select {
	case c := <-s.conns:
		return c, nil
	case <-s.done:
		if s.err != nil {
			return nil, s.err
		}
		return nil, net.ErrClosed
	}
}

func (s *startTLSListener) Close() error {
	var err error
	s.closeOnce.Do(func() {
		close(s.done)
		err = s.Listener.Close()
	})
	return err
}

// negotiate runs the pre-TLS dialogue; it returns the TLS connection after STARTTLS.
func (s *startTLSListener) negotiate(c net.Conn) (net.Conn, error) {
	c.SetDeadline(time.Now().Add(preTLSTimeout))
	r := bufio.NewReaderSize(c, preTLSLineMax)
	say := func(format string, args ...any) error {
		_, err := fmt.Fprintf(c, format+"\r\n", args...)
		return err
	}
	if err := say("* OK [CAPABILITY %s] IMAP ready; STARTTLS required before login", preTLSCaps); err != nil {
		return nil, err
	}
	for range preTLSCommands {
		line, err := r.ReadSlice('\n')
		if err != nil {
			if errors.Is(err, bufio.ErrBufferFull) {
				say("* BYE line too long")
			}
			return nil, err
		}
		fields := strings.Fields(string(bytes.TrimRight(line, "\r\n")))
		if len(fields) < 2 {
			say("* BAD missing tag or command")
			continue
		}
		tag, cmd := fields[0], strings.ToUpper(fields[1])
		switch cmd {
		case "CAPABILITY":
			say("* CAPABILITY %s", preTLSCaps)
			say("%s OK CAPABILITY completed", tag)
		case "NOOP":
			say("%s OK NOOP completed", tag)
		case "ID":
			say("* ID NIL")
			say("%s OK ID completed", tag)
		case "LOGOUT":
			say("* BYE logging out")
			say("%s OK LOGOUT completed", tag)
			return nil, io.EOF
		case "LOGIN", "AUTHENTICATE":
			say("%s NO [PRIVACYREQUIRED] Use STARTTLS first: passwords are not accepted in the clear", tag)
		case "STARTTLS":
			if r.Buffered() > 0 { // plaintext sent after STARTTLS would end up inside TLS
				say("* BYE nothing may follow STARTTLS before the TLS handshake")
				return nil, errors.New("pipelined data after STARTTLS")
			}
			if err := say("%s OK Begin TLS negotiation now", tag); err != nil {
				return nil, err
			}
			tc := tls.Server(c, s.cfg)
			if err := tc.Handshake(); err != nil {
				return nil, err
			}
			tc.SetDeadline(time.Time{})
			return &skipGreeting{Conn: tc}, nil
		default:
			say("%s BAD STARTTLS required first", tag)
		}
	}
	say("* BYE too many commands before STARTTLS")
	return nil, errors.New("too many commands before STARTTLS")
}

// skipGreeting drops the first line gluon writes (its greeting).
type skipGreeting struct {
	net.Conn
	mu   sync.Mutex
	done bool
}

func (g *skipGreeting) Write(p []byte) (int, error) {
	g.mu.Lock()
	if g.done {
		g.mu.Unlock()
		return g.Conn.Write(p)
	}
	n := len(p)
	i := bytes.Index(p, []byte("\n"))
	if i < 0 {
		g.mu.Unlock()
		return n, nil // still in the greeting
	}
	g.done = true
	g.mu.Unlock()
	if rest := p[i+1:]; len(rest) > 0 {
		if _, err := g.Conn.Write(rest); err != nil {
			return 0, err
		}
	}
	return n, nil
}
