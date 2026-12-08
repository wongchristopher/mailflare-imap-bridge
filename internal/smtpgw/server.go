package smtpgw

import (
	"context"
	"crypto/sha256"
	"crypto/tls"
	"encoding/hex"
	"errors"
	"io"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/emersion/go-sasl"
	"github.com/emersion/go-smtp"

	"mailflare-imap-bridge/internal/jmap"
	"mailflare-imap-bridge/internal/mailflare"
)

// MaxMessageBytes is Mailflare's upload limit (maxSizeUpload).
const MaxMessageBytes = 10 << 20

// Account is one served address, as the SMTP side needs it.
type Account interface {
	// Authorize checks an app password with Mailflare (same checks, failure limit and
	// in-memory password as an IMAP login).
	Authorize(ctx context.Context, username string, password []byte) bool
	Address() string
	// Submit sends a prepared message and returns the Sent email's id. retryKey
	// identifies the client's message and envelope, so a retry after an unknown outcome
	// is recognised and not sent twice.
	Submit(ctx context.Context, raw []byte, messageID, retryKey string) (string, error)
}

// Directory finds the account for an address (lower-cased).
type Directory func(address string) (Account, bool)

type Options struct {
	Domain    string // announced in EHLO
	TLS       *tls.Config
	Directory Directory
	Log       *slog.Logger
}

// Server is the go-smtp server plus what a graceful shutdown needs.
type Server struct {
	*smtp.Server
	mu       sync.Mutex
	draining bool
	inflight sync.WaitGroup // DATA commands being submitted to Mailflare
}

// begin registers a DATA command; false once draining.
func (s *Server) begin() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.draining {
		return false
	}
	s.inflight.Add(1)
	return true
}

// Drain refuses new messages (421) and waits until the ones being submitted have been
// answered, or ctx ends. Cutting a submission off would leave the client not knowing
// whether Mailflare sent it, and its retry after a restart would send it again. Close
// the listeners first; call Close after.
func (s *Server) Drain(ctx context.Context) error {
	s.mu.Lock()
	s.draining = true
	s.mu.Unlock()
	done := make(chan struct{})
	go func() { s.inflight.Wait(); close(done) }()
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// New returns a submission server. Serve it on a tls.Listener for implicit TLS
// (465) or a plain listener for STARTTLS (587); AUTH is only offered over TLS.
func New(o Options) *Server {
	if o.Log == nil {
		o.Log = slog.Default()
	}
	srv := &Server{}
	s := smtp.NewServer(&backend{o: o, srv: srv})
	srv.Server = s
	s.Domain = o.Domain
	s.TLSConfig = o.TLS
	s.MaxMessageBytes = MaxMessageBytes
	s.MaxRecipients = 100
	s.ReadTimeout = 2 * time.Minute
	s.WriteTimeout = 2 * time.Minute
	s.AllowInsecureAuth = false
	return srv
}

type backend struct {
	o   Options
	srv *Server
}

func (b *backend) NewSession(c *smtp.Conn) (smtp.Session, error) {
	return &session{o: b.o, srv: b.srv, remote: c.Conn().RemoteAddr().String()}, nil
}

type session struct {
	o      Options
	srv    *Server
	remote string
	acct   Account
	from   string
	rcpts  []string
}

func (s *session) AuthMechanisms() []string { return []string{sasl.Plain, sasl.Login} }

func (s *session) Auth(mech string) (sasl.Server, error) {
	check := func(username, password string) error {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		acct, ok := s.o.Directory(strings.ToLower(strings.TrimSpace(username)))
		if !ok || !acct.Authorize(ctx, username, []byte(password)) {
			s.o.Log.Info("smtp login rejected", "ip", s.remote)
			return smtp.ErrAuthFailed
		}
		s.acct = acct
		return nil
	}
	switch mech {
	case sasl.Plain:
		return sasl.NewPlainServer(func(_, username, password string) error { return check(username, password) }), nil
	case sasl.Login:
		return &loginServer{check: check}, nil
	}
	return nil, smtp.ErrAuthUnknownMechanism
}

// loginServer is SASL LOGIN (go-sasl only ships a client): username, then password.
type loginServer struct {
	check    func(username, password string) error
	step     int
	username string
}

func (l *loginServer) Next(response []byte) (challenge []byte, done bool, err error) {
	switch l.step {
	case 0:
		l.step = 1
		if len(response) > 0 { // initial response
			l.username = string(response)
			l.step = 2
			return []byte("Password:"), false, nil
		}
		return []byte("Username:"), false, nil
	case 1:
		l.username = string(response)
		l.step = 2
		return []byte("Password:"), false, nil
	default:
		return nil, true, l.check(l.username, string(response))
	}
}

func (s *session) Reset() { s.from, s.rcpts = "", nil }

func (s *session) Logout() error { return nil }

func (s *session) Mail(from string, _ *smtp.MailOptions) error {
	if s.acct == nil {
		return smtp.ErrAuthRequired
	}
	if !strings.EqualFold(strings.TrimSpace(from), s.acct.Address()) {
		return smtpErr(553, smtp.EnhancedCode{5, 7, 1}, "The sender must be "+s.acct.Address())
	}
	s.from = from
	return nil
}

func (s *session) Rcpt(to string, _ *smtp.RcptOptions) error {
	if s.acct == nil {
		return smtp.ErrAuthRequired
	}
	if !ValidRecipient(to) {
		return smtpErr(501, smtp.EnhancedCode{5, 1, 3}, "Bad recipient address syntax")
	}
	s.rcpts = append(s.rcpts, strings.TrimSpace(to))
	return nil
}

func (s *session) Data(r io.Reader) error {
	if s.acct == nil {
		return smtp.ErrAuthRequired
	}
	if !s.srv.begin() {
		io.Copy(io.Discard, r)
		return smtpErr(421, smtp.EnhancedCode{4, 3, 2}, "Shutting down; try again shortly")
	}
	defer s.srv.inflight.Done()
	raw, err := io.ReadAll(r)
	if err != nil {
		return err // go-smtp maps an oversize message to 552
	}
	out, messageID, err := Prepare(raw, s.acct.Address(), s.rcpts, time.Now())
	if err != nil {
		return err
	}
	if len(out) > MaxMessageBytes { // the headers Prepare added pushed it over Mailflare's limit
		return smtpErr(552, smtp.EnhancedCode{5, 3, 4}, "Message too large for Mailflare")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	if _, err := s.acct.Submit(ctx, out, messageID, RetryKey(s.acct.Address(), s.rcpts, raw)); err != nil {
		return s.mapSubmitErr(err)
	}
	s.o.Log.Info("message accepted by Mailflare", "account", s.acct.Address(), "rcpts", len(s.rcpts), "bytes", len(raw))
	return nil
}

// mapSubmitErr tells the client whether to give up (5xx) or try again (4xx).
func (s *session) mapSubmitErr(err error) error {
	var se *mailflare.SubmitError
	switch {
	case errors.As(err, &se):
		s.o.Log.Info("Mailflare refused to send", "account", s.acct.Address(), "kind", se.Kind, "err", se.Msg)
		switch se.Kind {
		case mailflare.SubmitBadSender:
			return smtpErr(553, smtp.EnhancedCode{5, 7, 1}, "Mailflare does not allow sending as this address")
		case mailflare.SubmitTooLarge:
			return smtpErr(552, smtp.EnhancedCode{5, 3, 4}, "Message too large for Mailflare")
		case mailflare.SubmitRefused:
			return smtpErr(550, smtp.EnhancedCode{5, 7, 1}, "Mailflare refused to send: "+oneLine(se.Msg))
		}
	case errors.Is(err, jmap.ErrUnauthorized):
		return smtpErr(454, smtp.EnhancedCode{4, 7, 0}, "Mailflare rejected the app password; log in again")
	case errors.As(err, new(*mailflare.SubmitUnknownError)):
		s.o.Log.Warn("Mailflare may or may not have sent the message; a retry will be checked first", "account", s.acct.Address(), "err", err)
		return smtpErr(451, smtp.EnhancedCode{4, 4, 0}, "Mailflare did not confirm whether this message was sent; retry later and the bridge will check before sending it again")
	}
	s.o.Log.Error("send failed; client may retry", "account", s.acct.Address(), "err", err)
	return smtpErr(451, smtp.EnhancedCode{4, 3, 0}, "Mailflare is not available right now; try again")
}

func oneLine(s string) string { return strings.Join(strings.Fields(s), " ") }

// RetryKey identifies one message as the client submits it (account, envelope
// recipients and the exact DATA bytes), so that its retry can be recognised.
func RetryKey(account string, rcpts []string, raw []byte) string {
	h := sha256.New()
	h.Write([]byte(strings.ToLower(account) + "\x00"))
	for _, r := range rcpts {
		h.Write([]byte(strings.ToLower(r) + "\x00"))
	}
	h.Write(raw)
	return hex.EncodeToString(h.Sum(nil))
}
