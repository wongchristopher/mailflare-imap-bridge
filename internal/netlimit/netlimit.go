// Package netlimit caps how fast one IP may open connections, in front of the IMAP
// server: gluon's Authorize doesn't see the client's address.
package netlimit

import (
	"log/slog"
	"net"
	"sync"
	"time"
)

// Listener closes connections from an IP that opened more than Max in Window.
// Loopback is not limited.
type Listener struct {
	net.Listener
	Max    int
	Window time.Duration
	Log    *slog.Logger
	now    func() time.Time

	mu   sync.Mutex
	seen map[string][]time.Time
}

func New(l net.Listener, max int, window time.Duration, log *slog.Logger) *Listener {
	if log == nil {
		log = slog.Default()
	}
	return &Listener{Listener: l, Max: max, Window: window, Log: log, now: time.Now, seen: map[string][]time.Time{}}
}

func (l *Listener) Accept() (net.Conn, error) {
	for {
		c, err := l.Listener.Accept()
		if err != nil {
			return nil, err
		}
		if l.allow(c.RemoteAddr()) {
			return c, nil
		}
		c.Close()
	}
}

func (l *Listener) allow(addr net.Addr) bool {
	host, _, err := net.SplitHostPort(addr.String())
	if err != nil {
		return true
	}
	if ip := net.ParseIP(host); ip != nil && ip.IsLoopback() {
		return true
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	now := l.now()
	recent := l.seen[host][:0]
	for _, t := range l.seen[host] {
		if now.Sub(t) < l.Window {
			recent = append(recent, t)
		}
	}
	if len(recent) >= l.Max {
		l.seen[host] = recent
		if len(recent) == l.Max {
			l.Log.Warn("connection rate limit hit", "ip", host, "max", l.Max, "window", l.Window)
		}
		return false
	}
	l.seen[host] = append(recent, now)
	if len(l.seen) > 10000 { // bound memory: forget idle IPs
		for h, ts := range l.seen {
			if len(ts) == 0 || now.Sub(ts[len(ts)-1]) >= l.Window {
				delete(l.seen, h)
			}
		}
	}
	return true
}
