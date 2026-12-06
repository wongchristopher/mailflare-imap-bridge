package smtpgw

import (
	"context"
	"crypto/tls"
	"errors"
	"io"
	"log/slog"
	"strings"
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
	// Submit sends a prepared message and returns the Sent email's id.
	Submit(ctx context.Context, raw []byte, messageID string) (string, error)
}

// Directory finds the account for an address (lower-cased).
type Directory func(address string) (Account, bool)

type Options struct {
	Domain    string // announced in EHLO
	TLS       *tls.Config
	Directory Directory
	Log       *slog.Logger
}

// New returns a submission server. Serve it on a tls.Listener for implicit TLS
// (465) or a plain listener for STARTTLS (587); AUTH is only offered over TLS.
func New(o Options) *smtp.Server {
	if o.Log == nil {
		o.Log = slog.Default()
	}
	s := smtp.NewServer(&backend{o})
	s.Domain = o.Domain
	s.TLSConfig = o.TLS
	s.MaxMessageBytes = MaxMessageBytes
	s.MaxRecipients = 100
	s.ReadTimeout = 2 * time.Minute
	s.WriteTimeout = 2 * time.Minute
	s.AllowInsecureAuth = false
	return s
}

type backend struct{ o Options }

func (b *backend) NewSession(c *smtp.Conn) (smtp.Session, error) {
	return &session{o: b.o, remote: c.Conn().RemoteAddr().String()}, nil
}

type session struct {
	o      Options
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
	s.rcpts = append(s.rcpts, strings.TrimSpace(to))
	return nil
}

func (s *session) Data(r io.Reader) error {
	if s.acct == nil {
		return smtp.ErrAuthRequired
	}
	raw, err := io.ReadAll(r)
	if err != nil {
		return err // go-smtp maps an oversize message to 552
	}
	out, messageID, err := Prepare(raw, s.acct.Address(), s.rcpts, time.Now())
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	if _, err := s.acct.Submit(ctx, out, messageID); err != nil {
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
	}
	s.o.Log.Error("send failed; client may retry", "account", s.acct.Address(), "err", err)
	return smtpErr(451, smtp.EnhancedCode{4, 3, 0}, "Mailflare is not available right now; try again")
}

func oneLine(s string) string { return strings.Join(strings.Fields(s), " ") }
