package channel_test

import (
	"bufio"
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"errors"
	"io"
	"log/slog"
	"math/big"
	"mime"
	"mime/quotedprintable"
	"net"
	"net/mail"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"tmf/services/customer-engagement/internal/adapter/channel"
	"tmf/services/customer-engagement/internal/core/domain"
)

const (
	recipient = "alice.private@example.test"
	subject   = "Order completed"
)

// testCert is a self-signed certificate for 127.0.0.1 and the pool that trusts it.
func testCert(t *testing.T) (tls.Certificate, *x509.CertPool) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	tpl := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "smtp.test"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		IPAddresses: []net.IP{net.ParseIP("127.0.0.1")}, IsCA: true, BasicConstraintsValid: true,
	}
	der, err := x509.CreateCertificate(rand.Reader, tpl, tpl, &key.PublicKey, key)
	require.NoError(t, err)
	leaf, err := x509.ParseCertificate(der)
	require.NoError(t, err)
	pool := x509.NewCertPool()
	pool.AddCert(leaf)
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}, pool
}

// received is one message the fake server accepted.
type received struct{ from, to, data, auth string }

// smtpServer is a minimal SMTP server. fail maps a command verb to the reply sent instead of the
// success one; greeting replaces the 220 banner; hang makes it read and never answer after the banner.
type smtpServer struct {
	addr     string
	mu       sync.Mutex
	got      []received
	starttls bool
	fail     map[string]string
	greeting string
	hang     bool
	cert     tls.Certificate
	dropData bool
	// failHandshake answers STARTTLS with 220 and then breaks the TLS handshake.
	failHandshake bool
	verbs         map[string]int
}

func startSMTP(t *testing.T, s *smtpServer) *smtpServer {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = ln.Close() })
	s.addr = ln.Addr().String()
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go s.serve(c)
		}
	}()
	return s
}

func (s *smtpServer) messages() []received {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]received(nil), s.got...)
}

// verbCount is how many times the client sent the command verb (over any connection).
func (s *smtpServer) verbCount(verb string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.verbs[verb]
}

func (s *smtpServer) serve(c net.Conn) {
	defer func() { _ = c.Close() }()
	r, w := bufio.NewReader(c), c
	reply := func(line string) { _, _ = io.WriteString(w, line+"\r\n") }
	if s.greeting != "" {
		reply(s.greeting)
		return
	}
	reply("220 smtp.test ready")
	if s.hang {
		_, _ = io.Copy(io.Discard, c)
		return
	}
	var cur received
	secure := false
	for {
		line, err := r.ReadString('\n')
		if err != nil {
			return
		}
		line = strings.TrimRight(line, "\r\n")
		verb := strings.ToUpper(strings.Fields(line + " x")[0])
		s.mu.Lock()
		if s.verbs == nil {
			s.verbs = map[string]int{}
		}
		s.verbs[verb]++
		s.mu.Unlock()
		if f, ok := s.fail[verb]; ok {
			reply(f)
			continue
		}
		switch verb {
		case "EHLO":
			reply("250-smtp.test")
			if s.starttls && !secure {
				reply("250-STARTTLS")
			}
			reply("250 AUTH PLAIN")
		case "STARTTLS":
			reply("220 go ahead")
			if s.failHandshake {
				reply("this is not a TLS handshake")
				return
			}
			tc := tls.Server(c, &tls.Config{Certificates: []tls.Certificate{s.cert}, MinVersion: tls.VersionTLS12})
			if tc.Handshake() != nil {
				return
			}
			c, w, r, secure = tc, tc, bufio.NewReader(tc), true
		case "AUTH":
			raw, _ := base64.StdEncoding.DecodeString(strings.Fields(line)[2])
			cur.auth = strings.ReplaceAll(string(raw), "\x00", "|")
			reply("235 ok")
		case "MAIL":
			cur.from = line
			reply("250 ok")
		case "RCPT":
			cur.to = line
			reply("250 ok")
		case "DATA":
			reply("354 go")
			if s.dropData {
				return
			}
			var b bytes.Buffer
			for {
				l, err := r.ReadString('\n')
				if err != nil {
					return
				}
				if l == ".\r\n" {
					break
				}
				b.WriteString(l)
			}
			cur.data = b.String()
			s.mu.Lock()
			s.got = append(s.got, cur)
			s.mu.Unlock()
			reply("250 queued")
		case "QUIT":
			reply("221 bye")
			return
		default:
			reply("250 ok")
		}
	}
}

type contacts struct {
	email string
	err   error
}

func (c contacts) Email(context.Context, string) (string, error) { return c.email, c.err }

func msg() domain.Message {
	m := domain.NewMessage(domain.TypeOrderCompleted, "11111111-1111-1111-1111-111111111111",
		"22222222-2222-2222-2222-222222222222", time.Now())
	m.Content += " Grüße, ünïcode"
	return m
}

type rig struct {
	ch   *channel.Email
	logs *bytes.Buffer
	srv  *smtpServer
}

func newRig(t *testing.T, s *smtpServer, cfg channel.EmailConfig, c contacts) rig {
	t.Helper()
	cert, pool := testCert(t)
	s.cert = cert
	startSMTP(t, s)
	cfg.Addr, cfg.From = s.addr, "noreply@shop.example"
	logs := &bytes.Buffer{}
	ch := channel.NewEmail(cfg, c, slog.New(slog.NewJSONHandler(logs, nil)),
		channel.WithTLSConfig(&tls.Config{RootCAs: pool, ServerName: "127.0.0.1", MinVersion: tls.VersionTLS12}),
		channel.WithEmailClock(func() time.Time { return time.Date(2027, 1, 2, 3, 4, 5, 0, time.UTC) }))
	return rig{ch: ch, logs: logs, srv: s}
}

// noPersonalData asserts the log holds none of what a redacted channel must not write.
func noPersonalData(t *testing.T, logs string, m domain.Message) {
	t.Helper()
	for _, secret := range []string{recipient, "alice", m.Subject, m.Content, "Grüße", "s3cret"} {
		assert.NotContains(t, logs, secret)
	}
}

func TestEmail_SendsOneMessageOverStartTLSWithAuth(t *testing.T) {
	r := newRig(t, &smtpServer{starttls: true}, channel.EmailConfig{TLS: channel.TLSStartTLS, Username: "user", Password: "s3cret"},
		contacts{email: recipient})
	m := msg()
	require.NoError(t, r.ch.Send(context.Background(), m))

	got := r.srv.messages()
	require.Len(t, got, 1)
	assert.Equal(t, "|user|s3cret", got[0].auth)
	assert.Contains(t, got[0].from, "<noreply@shop.example>")
	assert.Contains(t, got[0].to, "<"+recipient+">")
	parsed, err := mail.ReadMessage(strings.NewReader(got[0].data))
	require.NoError(t, err)
	assert.Equal(t, "<"+m.ID+"@shop.example>", parsed.Header.Get("Message-ID"), "Message.ID is the idempotency key")
	assert.Equal(t, "noreply@shop.example", parsed.Header.Get("From"))
	assert.Equal(t, recipient, parsed.Header.Get("To"))
	dec, err := new(mime.WordDecoder).DecodeHeader(parsed.Header.Get("Subject"))
	require.NoError(t, err)
	assert.Equal(t, subject, dec)
	assert.Equal(t, "Sat, 02 Jan 2027 03:04:05 +0000", parsed.Header.Get("Date"))
	body, err := io.ReadAll(quotedprintable.NewReader(parsed.Body))
	require.NoError(t, err)
	assert.Equal(t, m.Content, strings.TrimRight(string(body), "\r\n"))

	assert.Contains(t, r.logs.String(), "notification sent")
	assert.Contains(t, r.logs.String(), m.ID)
	noPersonalData(t, r.logs.String(), m)
}

func TestEmail_TLSNoneSendsWithoutStartTLS(t *testing.T) {
	r := newRig(t, &smtpServer{}, channel.EmailConfig{TLS: channel.TLSNone}, contacts{email: recipient})
	require.NoError(t, r.ch.Send(context.Background(), msg()))
	got := r.srv.messages()
	require.Len(t, got, 1)
	assert.Empty(t, got[0].auth)
}

func TestEmail_AHeaderCannotBeInjectedThroughTheSubject(t *testing.T) {
	r := newRig(t, &smtpServer{}, channel.EmailConfig{TLS: channel.TLSNone}, contacts{email: recipient})
	m := msg()
	m.Subject = "Hello\r\nBcc: evil@example.test"
	require.NoError(t, r.ch.Send(context.Background(), m))
	parsed, err := mail.ReadMessage(strings.NewReader(r.srv.messages()[0].data))
	require.NoError(t, err)
	assert.Empty(t, parsed.Header.Get("Bcc"))
}

func TestEmail_NoContactIsADefiniteRefusalThatLogsNothingPersonal(t *testing.T) {
	r := newRig(t, &smtpServer{}, channel.EmailConfig{TLS: channel.TLSNone}, contacts{err: domain.ErrNoContact})
	m := msg()
	err := r.ch.Send(context.Background(), m)
	assert.ErrorIs(t, err, domain.ErrNoContact)
	assert.Empty(t, r.srv.messages())
	assert.Contains(t, r.logs.String(), "notification not sent")
	noPersonalData(t, r.logs.String(), m)
}

func TestEmail_AFailedLookupIsRetryableAndItsCauseIsDropped(t *testing.T) {
	r := newRig(t, &smtpServer{}, channel.EmailConfig{TLS: channel.TLSNone},
		contacts{err: errors.New("rpc said " + recipient)})
	err := r.ch.Send(context.Background(), msg())
	require.ErrorIs(t, err, domain.ErrCustomerLookup)
	assert.NotContains(t, err.Error(), recipient)
	assert.NotContains(t, r.logs.String(), recipient)
}

func TestEmail_AnAddressWithADisplayNameOrJunkIsNoContact(t *testing.T) {
	for _, bad := range []string{"Alice <" + recipient + ">", "not-an-address", "a@b.test\r\nRCPT TO:<x@y.test>"} {
		r := newRig(t, &smtpServer{}, channel.EmailConfig{TLS: channel.TLSNone}, contacts{email: bad})
		assert.ErrorIs(t, r.ch.Send(context.Background(), msg()), domain.ErrNoContact, bad)
		assert.Empty(t, r.srv.messages())
	}
}

func TestEmail_ServerRefusalsNameTheStageAndCodeButNeverTheServersText(t *testing.T) {
	tests := []struct {
		name string
		srv  *smtpServer
		cfg  channel.EmailConfig
		want string
	}{
		{"greeting", &smtpServer{greeting: "554 no service for " + recipient}, channel.EmailConfig{TLS: channel.TLSNone}, "smtp greeting failed (reply 554)"},
		{"no starttls", &smtpServer{}, channel.EmailConfig{TLS: channel.TLSStartTLS}, "smtp starttls-unsupported failed"},
		{"starttls refused", &smtpServer{starttls: true, fail: map[string]string{"STARTTLS": "454 tls not available for " + recipient}}, channel.EmailConfig{TLS: channel.TLSStartTLS}, "smtp starttls failed (reply 454)"},
		{"auth", &smtpServer{starttls: true, fail: map[string]string{"AUTH": "535 bad credentials for " + recipient}}, channel.EmailConfig{TLS: channel.TLSStartTLS, Username: "u", Password: "s3cret"}, "smtp auth failed (reply 535)"},
		{"sender", &smtpServer{fail: map[string]string{"MAIL": "550 sender refused"}}, channel.EmailConfig{TLS: channel.TLSNone}, "smtp sender failed (reply 550)"},
		{"recipient", &smtpServer{fail: map[string]string{"RCPT": "550 5.1.1 <" + recipient + "> user unknown"}}, channel.EmailConfig{TLS: channel.TLSNone}, "smtp recipient failed (reply 550)"},
		{"data", &smtpServer{fail: map[string]string{"DATA": "451 try later"}}, channel.EmailConfig{TLS: channel.TLSNone}, "smtp data failed (reply 451)"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := newRig(t, tt.srv, tt.cfg, contacts{email: recipient})
			m := msg()
			err := r.ch.Send(context.Background(), m)
			require.Error(t, err)
			assert.Equal(t, tt.want, err.Error())
			assert.Empty(t, r.srv.messages())
			assert.Contains(t, r.logs.String(), "notification not sent")
			noPersonalData(t, r.logs.String(), m)
		})
	}
}

func TestEmail_AServerThatDoesNotAcceptTheBodyIsAFailedSend(t *testing.T) {
	r := newRig(t, &smtpServer{dropData: true}, channel.EmailConfig{TLS: channel.TLSNone},
		contacts{email: recipient})
	m := msg()
	err := r.ch.Send(context.Background(), m)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "smtp data failed")
	// A body larger than the writer's buffer fails at the write, not only at the end of DATA.
	m.Content = strings.Repeat("x", 200_000)
	err = r.ch.Send(context.Background(), m)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "smtp data failed")
	noPersonalData(t, r.logs.String(), m)
}

func TestEmail_StartTLSWithAnUntrustedCertificateIsRefused(t *testing.T) {
	s := &smtpServer{starttls: true}
	r := newRig(t, s, channel.EmailConfig{TLS: channel.TLSStartTLS}, contacts{email: recipient})
	// The default TLS settings do not trust the test CA.
	ch := channel.NewEmail(channel.EmailConfig{Addr: s.addr, From: "noreply@shop.example", TLS: channel.TLSStartTLS},
		contacts{email: recipient}, slog.New(slog.NewJSONHandler(io.Discard, nil)))
	err := ch.Send(context.Background(), msg())
	require.Error(t, err)
	assert.Equal(t, "smtp starttls failed", err.Error())
	assert.Empty(t, r.srv.messages())
}

// A server that advertises STARTTLS but fails the handshake must never see the credentials or the
// message: the upgrade is required, and a failed one ends the send before AUTH.
func TestEmail_ACredentialIsNeverSentAfterAFailedStartTLSUpgrade(t *testing.T) {
	s := &smtpServer{starttls: true, failHandshake: true}
	r := newRig(t, s, channel.EmailConfig{TLS: channel.TLSStartTLS, Username: "user", Password: "s3cret"},
		contacts{email: recipient})
	m := msg()

	err := r.ch.Send(context.Background(), m)

	require.Error(t, err)
	assert.Equal(t, "smtp starttls failed", err.Error())
	assert.Empty(t, s.messages())
	assert.Equal(t, 1, s.verbCount("STARTTLS"), "the upgrade was tried")
	for _, verb := range []string{"AUTH", "MAIL", "RCPT", "DATA"} {
		assert.Zero(t, s.verbCount(verb), verb+" is never sent over the failed upgrade")
	}
	noPersonalData(t, r.logs.String(), m)
}

func TestEmail_AnUnreachableServerIsAFailedSend(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	addr := ln.Addr().String()
	require.NoError(t, ln.Close())
	ch := channel.NewEmail(channel.EmailConfig{Addr: addr, From: "noreply@shop.example", TLS: channel.TLSNone},
		contacts{email: recipient}, slog.New(slog.NewJSONHandler(io.Discard, nil)))
	err = ch.Send(context.Background(), msg())
	require.Error(t, err)
	assert.Equal(t, "smtp connect failed", err.Error())
}

func TestEmail_AHungServerEndsAtTheDeadlineAndACancelEndsItAtOnce(t *testing.T) {
	r := newRig(t, &smtpServer{hang: true}, channel.EmailConfig{TLS: channel.TLSNone}, contacts{email: recipient})

	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	start := time.Now()
	require.Error(t, r.ch.Send(ctx, msg()))
	assert.Less(t, time.Since(start), 3*time.Second, "bounded by the deadline")

	ctx, cancel = context.WithCancel(context.Background())
	time.AfterFunc(100*time.Millisecond, cancel)
	start = time.Now()
	require.Error(t, r.ch.Send(ctx, msg()))
	assert.Less(t, time.Since(start), 3*time.Second, "a cancel ends the send promptly")
}

func TestEmailConfigFromEnv(t *testing.T) {
	env := func(kv map[string]string) func(string) string { return func(k string) string { return kv[k] } }
	ok := map[string]string{"SMTP_ADDR": "smtp.example:587", "SMTP_FROM": "noreply@shop.example"}
	c, err := channel.EmailConfigFromEnv(env(ok))
	require.NoError(t, err)
	assert.Equal(t, channel.TLSStartTLS, c.TLS, "starttls is the default")

	with := func(k, v string) map[string]string {
		m := map[string]string{}
		for a, b := range ok {
			m[a] = b
		}
		m[k] = v
		return m
	}
	for name, tc := range map[string]struct {
		env  map[string]string
		want string
	}{
		"no addr":        {with("SMTP_ADDR", ""), "SMTP_ADDR"},
		"addr no port":   {with("SMTP_ADDR", "smtp.example"), "SMTP_ADDR"},
		"no from":        {with("SMTP_FROM", ""), "SMTP_FROM"},
		"from with name": {with("SMTP_FROM", "Shop <noreply@shop.example>"), "SMTP_FROM"},
		"bad tls":        {with("SMTP_TLS", "ssl"), "SMTP_TLS"},
		"user only":      {with("SMTP_USERNAME", "u"), "together"},
		"password only":  {with("SMTP_PASSWORD", "p"), "together"},
		"none with auth": {map[string]string{"SMTP_ADDR": "h:25", "SMTP_FROM": "a@b.test", "SMTP_TLS": "none", "SMTP_USERNAME": "u", "SMTP_PASSWORD": "pw-value"}, "clear text"},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := channel.EmailConfigFromEnv(env(tc.env))
			require.Error(t, err)
			assert.Contains(t, err.Error(), tc.want)
			assert.NotContains(t, err.Error(), "pw-value", "an error never carries a value")
		})
	}
	c, err = channel.EmailConfigFromEnv(env(map[string]string{"SMTP_ADDR": "h:25", "SMTP_FROM": "a@b.test", "SMTP_TLS": "none"}))
	require.NoError(t, err)
	assert.Equal(t, channel.TLSNone, c.TLS)
}
