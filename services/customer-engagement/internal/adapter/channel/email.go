package channel

import (
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"log/slog"
	"mime"
	"mime/quotedprintable"
	"net"
	"net/mail"
	"net/smtp"
	"net/textproto"
	"strings"
	"time"

	"tmf/services/customer-engagement/internal/core/domain"
	"tmf/services/customer-engagement/internal/core/ports"
)

// TLS modes of the SMTP connection.
const (
	// TLSStartTLS (the default) upgrades the connection with STARTTLS before anything else is sent
	// and refuses a server that does not offer it: neither the credentials nor the message go out in
	// clear text.
	TLSStartTLS = "starttls"
	// TLSNone sends in clear text. It is for a mail catcher in development and is refused together
	// with credentials.
	TLSNone = "none"
)

// EmailConfig configures the e-mail channel; every value comes from the environment
// (EmailConfigFromEnv), the password from a Secret.
type EmailConfig struct {
	// Addr is the SMTP submission server, host:port (any provider's SMTP relay).
	Addr string
	// From is the sender identity, an address verified at the provider.
	From string
	// Username and Password authenticate to the server (PLAIN over TLS); both empty means none.
	Username, Password string
	// TLS is TLSStartTLS or TLSNone.
	TLS string
}

// EmailConfigFromEnv reads the SMTP_ADDR, SMTP_FROM, SMTP_USERNAME, SMTP_PASSWORD and SMTP_TLS
// settings and validates them; the errors name the variable and never its value.
func EmailConfigFromEnv(getEnv func(string) string) (EmailConfig, error) {
	c := EmailConfig{
		Addr: getEnv("SMTP_ADDR"), From: getEnv("SMTP_FROM"),
		Username: getEnv("SMTP_USERNAME"), Password: getEnv("SMTP_PASSWORD"), TLS: getEnv("SMTP_TLS"),
	}
	if c.TLS == "" {
		c.TLS = TLSStartTLS
	}
	if _, _, err := net.SplitHostPort(c.Addr); err != nil {
		return c, errors.New("SMTP_ADDR must be host:port when NOTIFICATION_CHANNEL=smtp")
	}
	if a, err := mail.ParseAddress(c.From); err != nil || a.Name != "" || a.Address != c.From {
		return c, errors.New("SMTP_FROM must be a plain e-mail address when NOTIFICATION_CHANNEL=smtp")
	}
	if c.TLS != TLSStartTLS && c.TLS != TLSNone {
		return c, fmt.Errorf("SMTP_TLS must be %q or %q", TLSStartTLS, TLSNone)
	}
	if (c.Username == "") != (c.Password == "") {
		return c, errors.New("SMTP_USERNAME and SMTP_PASSWORD must be set together")
	}
	if c.TLS == TLSNone && c.Username != "" {
		return c, errors.New("SMTP_TLS=none is refused together with SMTP_USERNAME: credentials are never sent in clear text")
	}
	return c, nil
}

// Email is the e-mail channel. It resolves the customer's address from Customer Management at send
// time (ports.Contacts), sends one plain-text message over SMTP with Message.ID as the RFC 5322
// Message-ID (the idempotency key a provider can deduplicate on) and keeps nothing: the address
// lives in memory for one Send. Its errors and log lines carry the message id, the type, the
// stage and the SMTP reply code, never an address, the subject or the content (an SMTP server's
// reply text often echoes the recipient, so it is dropped).
type Email struct {
	cfg      EmailConfig
	contacts ports.Contacts
	logger   *slog.Logger
	now      func() time.Time
	dialer   *net.Dialer
	tlsCfg   *tls.Config
}

// EmailOption tunes NewEmail (tests).
type EmailOption func(*Email)

// WithTLSConfig replaces the TLS settings of the STARTTLS upgrade (tests trust a private CA).
func WithTLSConfig(c *tls.Config) EmailOption { return func(e *Email) { e.tlsCfg = c } }

// WithEmailClock replaces the clock of the Date header.
func WithEmailClock(now func() time.Time) EmailOption { return func(e *Email) { e.now = now } }

var _ ports.Channel = (*Email)(nil)

// NewEmail returns the e-mail channel for a validated cfg.
func NewEmail(cfg EmailConfig, contacts ports.Contacts, logger *slog.Logger, opts ...EmailOption) *Email {
	host, _, _ := net.SplitHostPort(cfg.Addr)
	e := &Email{
		cfg: cfg, contacts: contacts, logger: logger, now: time.Now, dialer: &net.Dialer{},
		tlsCfg: &tls.Config{ServerName: host, MinVersion: tls.VersionTLS12},
	}
	for _, o := range opts {
		o(e)
	}
	return e
}

// sendError is a failed SMTP step: its text is the stage and the reply code only.
type sendError struct {
	stage string
	code  int
}

func (e *sendError) Error() string {
	if e.code != 0 {
		return fmt.Sprintf("smtp %s failed (reply %d)", e.stage, e.code)
	}
	return fmt.Sprintf("smtp %s failed", e.stage)
}

func stageErr(stage string, err error) error {
	se := &sendError{stage: stage}
	var tpe *textproto.Error
	if errors.As(err, &tpe) {
		se.code = tpe.Code
	}
	return se
}

// Send resolves the receiver and sends the message; see Email.
func (c *Email) Send(ctx context.Context, m domain.Message) error {
	to, err := c.receiver(ctx, m)
	if err != nil {
		c.refuse(ctx, m, err)
		return err
	}
	if err := c.transmit(ctx, to, c.build(m, to)); err != nil {
		c.refuse(ctx, m, err)
		return err
	}
	refKey, refID := m.Ref()
	c.logger.InfoContext(ctx, "notification sent", "channel", domain.ChannelEmail, "messageId", m.ID,
		"type", m.Type, "customerId", m.CustomerID, refKey, refID)
	return nil
}

// refuse logs the redacted cause of a failed send (the use case does not log it).
func (c *Email) refuse(ctx context.Context, m domain.Message, err error) {
	refKey, refID := m.Ref()
	c.logger.WarnContext(ctx, "notification not sent", "channel", domain.ChannelEmail, "messageId", m.ID,
		"type", m.Type, "customerId", m.CustomerID, refKey, refID, "cause", err.Error())
}

// receiver looks the address up and checks it is a bare address.
func (c *Email) receiver(ctx context.Context, m domain.Message) (string, error) {
	to, err := c.contacts.Email(ctx, m.CustomerID)
	if err != nil {
		if errors.Is(err, domain.ErrNoContact) {
			return "", domain.ErrNoContact
		}
		// The lookup's own error is kept out: it is this service's, but the rule is that nothing
		// that touched a contact is returned.
		return "", fmt.Errorf("%w: the contact could not be resolved", domain.ErrCustomerLookup)
	}
	a, err := mail.ParseAddress(to)
	if err != nil || a.Name != "" || a.Address != to {
		return "", domain.ErrNoContact
	}
	return to, nil
}

// build renders the RFC 5322 message: plain text, UTF-8, quoted-printable.
func (c *Email) build(m domain.Message, to string) []byte {
	_, domainPart, _ := strings.Cut(c.cfg.From, "@")
	var b bytes.Buffer
	header := func(k, v string) { b.WriteString(k + ": " + v + "\r\n") }
	header("From", c.cfg.From)
	header("To", to)
	header("Subject", mime.QEncoding.Encode("utf-8", oneLine(m.Subject)))
	header("Date", c.now().UTC().Format(time.RFC1123Z))
	header("Message-ID", "<"+m.ID+"@"+domainPart+">")
	header("MIME-Version", "1.0")
	header("Content-Type", `text/plain; charset="utf-8"`)
	header("Content-Transfer-Encoding", "quoted-printable")
	b.WriteString("\r\n")
	w := quotedprintable.NewWriter(&b)
	_, _ = w.Write([]byte(m.Content))
	_ = w.Close()
	return b.Bytes()
}

// oneLine keeps a header value to one line (a CR or LF would end the header).
func oneLine(s string) string {
	return strings.Join(strings.FieldsFunc(s, func(r rune) bool { return r == '\r' || r == '\n' }), " ")
}

// transmit runs the SMTP dialogue under ctx: its deadline bounds every step and its cancellation
// closes the connection, so a hung server or a shutdown ends the send promptly.
func (c *Email) transmit(ctx context.Context, to string, body []byte) error {
	conn, err := c.dialer.DialContext(ctx, "tcp", c.cfg.Addr)
	if err != nil {
		return stageErr("connect", err)
	}
	defer func() { _ = conn.Close() }()
	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer stop()
	if dl, ok := ctx.Deadline(); ok {
		_ = conn.SetDeadline(dl)
	}
	host, _, _ := net.SplitHostPort(c.cfg.Addr)
	cl, err := smtp.NewClient(conn, host)
	if err != nil {
		return stageErr("greeting", err)
	}
	if c.cfg.TLS == TLSStartTLS {
		if ok, _ := cl.Extension("STARTTLS"); !ok {
			return stageErr("starttls-unsupported", nil)
		}
		if err := cl.StartTLS(c.tlsCfg); err != nil {
			return stageErr("starttls", err)
		}
	}
	if c.cfg.Username != "" {
		if err := cl.Auth(smtp.PlainAuth("", c.cfg.Username, c.cfg.Password, host)); err != nil {
			return stageErr("auth", err)
		}
	}
	if err := cl.Mail(c.cfg.From); err != nil {
		return stageErr("sender", err)
	}
	if err := cl.Rcpt(to); err != nil {
		return stageErr("recipient", err)
	}
	w, err := cl.Data()
	if err != nil {
		return stageErr("data", err)
	}
	if _, err := w.Write(body); err != nil {
		return stageErr("data", err)
	}
	if err := w.Close(); err != nil {
		return stageErr("data", err)
	}
	// The server accepted the message with the reply to the end of DATA; a failed QUIT changes nothing.
	_ = cl.Quit()
	return nil
}
