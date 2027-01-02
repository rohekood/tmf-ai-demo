package repository_test

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"strings"
	"sync"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"

	"tmf/services/customer-engagement/internal/adapter/channel"
	"tmf/services/customer-engagement/internal/adapter/repository"
	"tmf/services/customer-engagement/internal/core/domain"
	"tmf/services/customer-engagement/internal/core/ports"
	"tmf/services/customer-engagement/internal/usecase"
)

// The real channel, end to end over a real database and a real SMTP dialogue: the contact is
// resolved at send time and is never stored or logged, and a crash between the send and the mark
// never sends twice.

const secretAddress = "Erika.Mustermann.private@example.test"

// mailbox is a minimal SMTP server that keeps what it is sent; with refuse set it rejects every
// recipient and echoes the address in the reply, as real servers do.
type mailbox struct {
	addr   string
	mu     sync.Mutex
	mails  []string
	refuse bool
}

func startMailbox(t *testing.T) *mailbox {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = ln.Close() })
	mb := &mailbox{addr: ln.Addr().String()}
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go mb.serve(c)
		}
	}()
	return mb
}

func (mb *mailbox) serve(c net.Conn) {
	defer func() { _ = c.Close() }()
	r := bufio.NewReader(c)
	say := func(s string) { _, _ = io.WriteString(c, s+"\r\n") }
	say("220 mailbox ready")
	var rcpt string
	for {
		line, err := r.ReadString('\n')
		if err != nil {
			return
		}
		line = strings.TrimRight(line, "\r\n")
		switch verb := strings.ToUpper(strings.Fields(line + " x")[0]); verb {
		case "RCPT":
			rcpt = line
			if mb.refuse {
				say("550 5.1.1 " + rcpt + " user unknown")
				continue
			}
			say("250 ok")
		case "DATA":
			say("354 go")
			var b strings.Builder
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
			mb.mu.Lock()
			mb.mails = append(mb.mails, rcpt+"\n"+b.String())
			mb.mu.Unlock()
			say("250 queued")
		case "QUIT":
			say("221 bye")
			return
		case "EHLO":
			say("250 mailbox")
		default:
			say("250 ok")
		}
	}
}

func (mb *mailbox) count() int {
	mb.mu.Lock()
	defer mb.mu.Unlock()
	return len(mb.mails)
}

type addressBook struct{ asked int }

func (a *addressBook) Email(context.Context, string) (string, error) {
	a.asked++
	return secretAddress, nil
}

type rig struct {
	db   *gorm.DB
	mb   *mailbox
	book *addressBook
	logs *bytes.Buffer
}

func newRig(t *testing.T) rig {
	t.Helper()
	logs := &bytes.Buffer{}
	logger := slog.New(slog.NewJSONHandler(logs, nil))
	old := slog.Default()
	slog.SetDefault(logger)
	t.Cleanup(func() { slog.SetDefault(old) })
	return rig{db: newDB(t), mb: startMailbox(t), book: &addressBook{}, logs: logs}
}

// service builds the real service over the rig; tm wraps the real transaction manager.
func (r rig) service(t *testing.T, wrap func(ports.TransactionManager) ports.TransactionManager) *usecase.Service {
	t.Helper()
	cfg := channel.EmailConfig{Addr: r.mb.addr, From: "noreply@shop.example", TLS: channel.TLSNone}
	var tm ports.TransactionManager = repository.NewTransactionManager(r.db)
	if wrap != nil {
		tm = wrap(tm)
	}
	return usecase.New(repository.NewRepo(r.db), tm,
		channel.NewEmail(cfg, r.book, slog.New(slog.NewJSONHandler(r.logs, nil))),
		fakeType{}, usecase.WithChannelType(domain.ChannelEmail))
}

type fakeType struct{}

func (fakeType) PartyType(context.Context, string) (string, error) { return "Individual", nil }

// dump is every row of every table of the database (the audit schema included) as text.
func dump(t *testing.T, db *gorm.DB) string {
	t.Helper()
	var tables []struct{ Schema, Name string }
	require.NoError(t, db.Raw(`SELECT table_schema AS schema, table_name AS name FROM information_schema.tables
		WHERE table_type = 'BASE TABLE' AND table_schema IN ('public', 'audit')`).Scan(&tables).Error)
	require.NotEmpty(t, tables)
	var all strings.Builder
	for _, tb := range tables {
		var rows []string
		require.NoError(t, db.Raw(fmt.Sprintf(`SELECT row_to_json(t)::text FROM %s.%s t`, tb.Schema, tb.Name)).Scan(&rows).Error)
		all.WriteString(strings.Join(rows, "\n"))
	}
	return all.String()
}

func assertNoContact(t *testing.T, r rig) {
	t.Helper()
	for _, needle := range []string{secretAddress, "erika", "Erika"} {
		assert.NotContains(t, dump(t, r.db), needle, "the contact is not stored")
		assert.NotContains(t, r.logs.String(), needle, "the contact is not logged")
	}
}

func billEvent() domain.BillEvent {
	return domain.BillEvent{BillID: uuid.NewString(), CustomerID: "c1", Period: "2026-12", Currency: "EUR",
		Gross: "12.00", AmountDue: "2.95", BillDate: "2026-12-25T10:00:00Z"}
}

func TestEmailChannel_ResolvesTheContactAtSendTimeAndKeepsNothing(t *testing.T) {
	r := newRig(t)
	uc := r.service(t, nil)
	ctx := context.Background()

	require.NoError(t, uc.OrderCreated(ctx, domain.OrderEvent{OrderID: uuid.NewString(), CustomerID: "c1"}))
	require.NoError(t, uc.BillIssued(ctx, billEvent()))

	assert.Equal(t, 2, r.mb.count(), "one e-mail per message")
	assert.Equal(t, 2, r.book.asked, "the address is asked for at each send")
	assert.Contains(t, r.mb.mails[0], secretAddress, "the mail did go to the resolved address")
	msgs, total, err := repository.NewRepo(r.db).ListMessages(ctx, "c1", 0, 10)
	require.NoError(t, err)
	assert.Equal(t, int64(2), total)
	for _, m := range msgs {
		assert.Equal(t, domain.StateCompleted, m.State)
		assert.Equal(t, domain.ChannelEmail, m.ChannelType)
		assert.Contains(t, dump(t, r.db), m.ID, "the dump does read the message rows (and their audit trail)")
		assert.Contains(t, r.logs.String(), m.ID)
	}
	assertNoContact(t, r)
}

func TestEmailChannel_AProviderRefusalThatEchoesTheAddressIsNeitherStoredNorLogged(t *testing.T) {
	r := newRig(t)
	r.mb.refuse = true
	uc := r.service(t, nil)
	e := domain.OrderEvent{OrderID: uuid.NewString(), CustomerID: "c1"}

	for i := 1; i < domain.MaxSendAttempts; i++ {
		assert.Error(t, uc.OrderCreated(context.Background(), e), "attempt %d is returned for redelivery", i)
	}
	require.NoError(t, uc.OrderCreated(context.Background(), e), "the last one leaves the message failed")

	msgs, _, err := repository.NewRepo(r.db).ListMessages(context.Background(), "c1", 0, 10)
	require.NoError(t, err)
	require.Len(t, msgs, 1)
	assert.Equal(t, domain.StateFailed, msgs[0].State)
	assert.Zero(t, r.mb.count())
	assert.Contains(t, r.logs.String(), "smtp recipient failed (reply 550)")
	assertNoContact(t, r)
}

// crashAfterSend is a transaction manager that lets the claim commit and then "crashes" the
// process before the settle transaction starts: what the send did is done, the mark never happens.
type crashAfterSend struct {
	inner ports.TransactionManager
	runs  int
}

var errCrash = errors.New("process killed")

func (c *crashAfterSend) Run(ctx context.Context, fn func(context.Context) error) error {
	c.runs++
	if c.runs >= 2 {
		return errCrash
	}
	return c.inner.Run(ctx, fn)
}

func TestEmailChannel_ACrashBetweenTheSendAndTheMarkNeverSendsTwice(t *testing.T) {
	r := newRig(t)
	ctx := context.Background()
	e := domain.OrderEvent{OrderID: uuid.NewString(), CustomerID: "c1"}

	crashing := r.service(t, func(tm ports.TransactionManager) ports.TransactionManager { return &crashAfterSend{inner: tm} })
	assert.ErrorIs(t, crashing.OrderCreated(ctx, e), errCrash)
	assert.Equal(t, 1, r.mb.count(), "the mail went out before the crash")
	m := onlyMessage(t, r.db)
	assert.Equal(t, domain.StateInProgress, m.State, "claimed and never marked")

	// The process restarts (a new service over the same database) and the broker redelivers.
	restarted := r.service(t, nil)
	for i := 0; i < 3; i++ {
		require.NoError(t, restarted.OrderCreated(ctx, e), "redelivery %d is acknowledged", i)
	}
	assert.Equal(t, 1, r.mb.count(), "the customer is not mailed a second time")
	assert.Equal(t, domain.StateInProgress, onlyMessage(t, r.db).State)

	// The operator's resend is refused while the claim is fresh, and takes it over once stale.
	_, err := restarted.Resend(ctx, m.ID)
	assert.ErrorIs(t, err, domain.ErrResendInProgress)
	assert.Equal(t, 1, r.mb.count())
	require.NoError(t, r.db.Exec("UPDATE communication_messages SET claimed_at = now() - interval '10 minutes' WHERE id = ?", m.ID).Error)
	got, err := restarted.Resend(ctx, m.ID)
	require.NoError(t, err)
	assert.Equal(t, domain.StateCompleted, got.State)
	assert.Equal(t, 2, r.mb.count(), "a deliberate resend by an operator")
	assertNoContact(t, r)
}

func onlyMessage(t *testing.T, db *gorm.DB) domain.Message {
	t.Helper()
	msgs, _, err := repository.NewRepo(db).ListMessages(context.Background(), "c1", 0, 10)
	require.NoError(t, err)
	require.Len(t, msgs, 1)
	return msgs[0]
}
