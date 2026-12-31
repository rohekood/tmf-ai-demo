package repository_test

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"

	"tmf/services/credit-check/internal/adapter/repository"
	"tmf/services/credit-check/internal/core/domain"
	"tmf/services/credit-check/internal/core/ports"
)

func grant(customer, currency string) domain.Exemption {
	return domain.Exemption{CustomerID: customer, Currency: currency, Reason: "VIP", GrantedBy: "op-1", ValidFrom: time.Now().Add(-time.Hour)}
}

func TestExemptions_CreateReturnsTheStoredRow(t *testing.T) {
	// Postgres keeps microseconds.
	db := migrated(t, "ex_create")
	store := repository.NewExemptionStore(db, testKeys)
	until := time.Now().Add(24 * time.Hour).UTC().Truncate(time.Microsecond)
	e := grant("c-1", "GBP")
	e.ValidFrom = e.ValidFrom.UTC().Truncate(time.Microsecond)
	e.ValidUntil = &until

	got, err := store.Create(context.Background(), "op-1", e)

	require.NoError(t, err)
	assert.Regexp(t, `^[0-9a-f-]{36}$`, got.ID)
	assert.Equal(t, "c-1", got.CustomerID)
	assert.Equal(t, "GBP", got.Currency)
	assert.Equal(t, "VIP", got.Reason)
	assert.Equal(t, "op-1", got.GrantedBy)
	assert.True(t, e.ValidFrom.Equal(got.ValidFrom))
	require.NotNil(t, got.ValidUntil)
	assert.True(t, until.Equal(*got.ValidUntil))
	assert.Nil(t, got.RevokedAt)
	assert.Empty(t, got.RevokedBy)
	assert.False(t, got.CreatedAt.IsZero())
}

// Writes are audited as the acting operator, never as the database login.
func TestExemptions_WritesAreAuditedAsTheOperator(t *testing.T) {
	db := migrated(t, "ex_audit")
	store := repository.NewExemptionStore(db, testKeys)
	got, err := store.Create(context.Background(), "op-7", grant("c-1", "ALL"))
	require.NoError(t, err)
	_, err = store.Revoke(context.Background(), "op-8", got.ID, time.Now())
	require.NoError(t, err)

	var users []string
	require.NoError(t, db.Raw(`SELECT user_name FROM audit.logged_actions WHERE table_name = 'credit_exemptions' ORDER BY action_tstamp_clk, action`).Scan(&users).Error)
	assert.Equal(t, []string{"op-7", "op-8"}, users)
	var action string
	require.NoError(t, db.Raw(`SELECT string_agg(action, '' ORDER BY action_tstamp_clk) FROM audit.logged_actions WHERE table_name = 'credit_exemptions'`).Scan(&action).Error)
	assert.Equal(t, "IU", action)
}

// A write whose audit user cannot be set does not happen.
func TestExemptions_NoWriteWithoutTheAuditUser(t *testing.T) {
	db := migrated(t, "ex_nouser")
	require.NoError(t, db.Callback().Raw().Before("gorm:raw").Register("fail_set_config", func(tx *gorm.DB) {
		if strings.Contains(tx.Statement.SQL.String(), "set_config") {
			_ = tx.AddError(errors.New("set_config refused"))
		}
	}))
	_, err := repository.NewExemptionStore(db, testKeys).Create(context.Background(), "op", grant("c-1", "ALL"))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "set_config refused")
	var n int64
	require.NoError(t, db.Raw(`SELECT count(*) FROM credit_exemptions`).Scan(&n).Error)
	assert.Zero(t, n)
}

func TestExemptions_AWriteNeedsAnActingUser(t *testing.T) {
	db := migrated(t, "ex_noactor")
	store := repository.NewExemptionStore(db, testKeys)
	_, err := store.Create(context.Background(), "", grant("c-1", "ALL"))
	require.Error(t, err)
	_, err = store.Revoke(context.Background(), "", "00000000-0000-0000-0000-000000000000", time.Now())
	require.Error(t, err)
	var n int64
	require.NoError(t, db.Raw(`SELECT count(*) FROM credit_exemptions`).Scan(&n).Error)
	assert.Zero(t, n)
}

func TestExemptions_ActiveForSkipsRevokedAndOtherCustomers(t *testing.T) {
	db := migrated(t, "ex_active")
	store := repository.NewExemptionStore(db, testKeys)
	ctx := context.Background()
	keep, err := store.Create(ctx, "op", grant("c-1", "EUR"))
	require.NoError(t, err)
	gone, err := store.Create(ctx, "op", grant("c-1", "GBP"))
	require.NoError(t, err)
	_, err = store.Create(ctx, "op", grant("c-2", "EUR"))
	require.NoError(t, err)
	_, err = store.Revoke(ctx, "op", gone.ID, time.Now())
	require.NoError(t, err)

	got, err := store.ActiveFor(ctx, "c-1")

	require.NoError(t, err)
	require.Len(t, got, 1)
	assert.Equal(t, keep.ID, got[0].ID)
	none, err := store.ActiveFor(ctx, "nobody")
	require.NoError(t, err)
	assert.Empty(t, none)
}

func TestExemptions_ListIsNewestFirstFilteredAndBounded(t *testing.T) {
	db := migrated(t, "ex_list")
	store := repository.NewExemptionStore(db, testKeys)
	ctx := context.Background()
	var ids []string
	for _, c := range []string{"c-1", "c-2", "c-1"} {
		e, err := store.Create(ctx, "op", grant(c, "ALL"))
		require.NoError(t, err)
		ids = append(ids, e.ID)
		time.Sleep(5 * time.Millisecond)
	}
	_, err := store.Revoke(ctx, "op", ids[0], time.Now())
	require.NoError(t, err)

	all, allTotal, err := store.List(ctx, ports.ExemptionQuery{Limit: 10})
	require.NoError(t, err)
	require.Len(t, all, 3)
	assert.Equal(t, []string{ids[2], ids[1], ids[0]}, []string{all[0].ID, all[1].ID, all[2].ID})
	assert.NotNil(t, all[2].RevokedAt, "a revoked exemption is listed")
	assert.Equal(t, "op", all[2].RevokedBy)

	one, oneTotal, err := store.List(ctx, ports.ExemptionQuery{CustomerID: "c-1", Limit: 10})
	require.NoError(t, err)
	assert.Len(t, one, 2)
	assert.Equal(t, 3, allTotal)
	assert.Equal(t, 2, oneTotal)
	bounded, boundedTotal, err := store.List(ctx, ports.ExemptionQuery{Limit: 1})
	require.NoError(t, err)
	assert.Len(t, bounded, 1)
	assert.Equal(t, 3, boundedTotal, "the total ignores the page size")
}

func TestExemptions_ListFiltersByStatusAndPages(t *testing.T) {
	db := migrated(t, "ex_list_status")
	store := repository.NewExemptionStore(db, testKeys)
	ctx := context.Background()
	now := time.Now()
	past, future := now.Add(-time.Hour), now.Add(time.Hour)
	mk := func(customer string, from time.Time, until *time.Time) domain.Exemption {
		e := grant(customer, "ALL")
		e.ValidFrom, e.ValidUntil = from, until
		got, err := store.Create(ctx, "op", e)
		require.NoError(t, err)
		time.Sleep(5 * time.Millisecond)
		return got
	}
	open := mk("c-1", past, nil)
	windowed := mk("c-1", past, &future)
	scheduled := mk("c-1", future, nil)
	expired := mk("c-2", past.Add(-time.Hour), &past)
	revoked := mk("c-2", past, nil)
	_, err := store.Revoke(ctx, "op", revoked.ID, now)
	require.NoError(t, err)

	var lastTotal int
	ids := func(q ports.ExemptionQuery) []string {
		q.Now = now
		if q.Limit == 0 {
			q.Limit = 10
		}
		got, total, err := store.List(ctx, q)
		require.NoError(t, err)
		lastTotal = total
		out := make([]string, 0, len(got))
		for _, e := range got {
			assert.True(t, q.Status == "" || e.StatusAt(now) == q.Status, "%s is %s", e.ID, e.StatusAt(now))
			out = append(out, e.ID)
		}
		return out
	}
	assert.Equal(t, []string{windowed.ID, open.ID}, ids(ports.ExemptionQuery{Status: domain.ExemptionActive, CustomerID: "c-1"}))
	assert.Equal(t, 2, lastTotal)
	assert.Equal(t, []string{scheduled.ID}, ids(ports.ExemptionQuery{Status: domain.ExemptionScheduled}))
	assert.Equal(t, 1, lastTotal)
	assert.Equal(t, []string{expired.ID}, ids(ports.ExemptionQuery{Status: domain.ExemptionExpired}))
	assert.Equal(t, 1, lastTotal)
	assert.Equal(t, []string{revoked.ID}, ids(ports.ExemptionQuery{Status: domain.ExemptionRevoked}))
	assert.Equal(t, 1, lastTotal)
	assert.Len(t, ids(ports.ExemptionQuery{}), 5)
	assert.Equal(t, 5, lastTotal)

	all := []string{revoked.ID, expired.ID, scheduled.ID, windowed.ID, open.ID}
	assert.Equal(t, all[:2], ids(ports.ExemptionQuery{Limit: 2}))
	assert.Equal(t, all[2:4], ids(ports.ExemptionQuery{Limit: 2, Offset: 2}))
	assert.Equal(t, all[4:], ids(ports.ExemptionQuery{Limit: 2, Offset: 4}))
	assert.Equal(t, 5, lastTotal, "the total is every match, not the page")
	assert.Empty(t, ids(ports.ExemptionQuery{Limit: 2, Offset: 5}))
	assert.Equal(t, 5, lastTotal, "an offset at the total leaves an empty page and the full count")
	assert.Empty(t, ids(ports.ExemptionQuery{Limit: 2, Offset: 500}))
	assert.Equal(t, 5, lastTotal, "an offset far beyond the total too")
}

func TestExemptions_RevokeKeepsTheFirstRevocation(t *testing.T) {
	db := migrated(t, "ex_revoke")
	store := repository.NewExemptionStore(db, testKeys)
	ctx := context.Background()
	e, err := store.Create(ctx, "op", grant("c-1", "ALL"))
	require.NoError(t, err)
	first := time.Now().UTC().Truncate(time.Microsecond)

	got, err := store.Revoke(ctx, "op-a", e.ID, first)
	require.NoError(t, err)
	require.NotNil(t, got.RevokedAt)
	assert.True(t, first.Equal(*got.RevokedAt))
	assert.Equal(t, "op-a", got.RevokedBy)

	again, err := store.Revoke(ctx, "op-b", e.ID, first.Add(time.Hour))
	require.NoError(t, err)
	assert.Equal(t, "op-a", again.RevokedBy, "a second revoke changes nothing")
	assert.True(t, first.Equal(*again.RevokedAt))
	var n int64
	require.NoError(t, db.Raw(`SELECT count(*) FROM audit.logged_actions WHERE table_name = 'credit_exemptions' AND action = 'U'`).Scan(&n).Error)
	assert.EqualValues(t, 1, n, "only the first revoke is audited")
}

func TestExemptions_RevokeOfAnUnknownOrMalformedIDIsNotFound(t *testing.T) {
	store := repository.NewExemptionStore(migrated(t, "ex_notfound"), testKeys)
	for _, id := range []string{"00000000-0000-0000-0000-000000000000", "not-a-uuid", "", "00000000-0000-0000-0000-00000000000g"} {
		_, err := store.Revoke(context.Background(), "op", id, time.Now())
		require.ErrorIs(t, err, domain.ErrExemptionNotFound, id)
	}
}

func TestExemptions_ReportDatabaseFailures(t *testing.T) {
	store := repository.NewExemptionStore(openGorm(t, strings.TrimSpace(dbURL)), testKeys) // no credit_exemptions table here
	ctx := context.Background()
	_, err := store.ActiveFor(ctx, "c-1")
	require.Error(t, err)
	_, _, err = store.List(ctx, ports.ExemptionQuery{Limit: 1})
	require.Error(t, err)
	_, err = store.Create(ctx, "op", grant("c-1", "ALL"))
	require.Error(t, err)
	_, err = store.Revoke(ctx, "op", "00000000-0000-0000-0000-000000000000", time.Now())
	require.Error(t, err)
}

// A failure to read the row after a no-op update is the lookup's error, not a not-found.
func TestExemptions_RevokeReportsAFailedLookup(t *testing.T) {
	db := migrated(t, "ex_revoke_lookup")
	store := repository.NewExemptionStore(db, testKeys)
	e, err := store.Create(context.Background(), "op", grant("c-1", "ALL"))
	require.NoError(t, err)
	_, err = store.Revoke(context.Background(), "op", e.ID, time.Now())
	require.NoError(t, err)
	// The update touches no row now (already revoked); the lookup that follows fails.
	require.NoError(t, db.Callback().Query().Before("gorm:query").Register("fail_lookup", func(tx *gorm.DB) {
		_ = tx.AddError(errors.New("lookup failed"))
	}))

	_, err = store.Revoke(context.Background(), "op", e.ID, time.Now())

	require.Error(t, err)
	assert.NotErrorIs(t, err, domain.ErrExemptionNotFound)
	assert.Contains(t, err.Error(), "lookup failed")
}

func TestSchema_RejectsInvalidExemptions(t *testing.T) {
	db := migrated(t, "ex_schema")
	for name, stmt := range map[string]string{
		"blank customer":     `INSERT INTO credit_exemptions (customer_id, reason, granted_by) VALUES (' ', 'r', 'op')`,
		"bad currency":       `INSERT INTO credit_exemptions (customer_id, currency, reason, granted_by) VALUES ('c', 'eur', 'r', 'op')`,
		"blank reason":       `INSERT INTO credit_exemptions (customer_id, reason, granted_by) VALUES ('c', ' ', 'op')`,
		"no grantor":         `INSERT INTO credit_exemptions (customer_id, reason, granted_by) VALUES ('c', 'r', '')`,
		"window reversed":    `INSERT INTO credit_exemptions (customer_id, reason, granted_by, valid_from, valid_until) VALUES ('c', 'r', 'op', now(), now() - interval '1 day')`,
		"revoked without by": `INSERT INTO credit_exemptions (customer_id, reason, granted_by, revoked_at) VALUES ('c', 'r', 'op', now())`,
	} {
		assert.Error(t, db.Exec(stmt).Error, name)
	}
	require.NoError(t, db.Exec(`INSERT INTO credit_exemptions (customer_id, reason, granted_by) VALUES ('c', 'r', 'op')`).Error)
}

// TestExemptions_StatusFilterAgreesWithStatusAtAtTheBoundaries pins the SQL status predicates to
// domain.Exemption.StatusAt where the window edges meet now.
func TestExemptions_StatusFilterAgreesWithStatusAtAtTheBoundaries(t *testing.T) {
	db := migrated(t, "ex_boundaries")
	store := repository.NewExemptionStore(db, testKeys)
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Microsecond)
	us := time.Microsecond
	at := func(d time.Duration) *time.Time { v := now.Add(d); return &v }
	cases := []struct {
		name    string
		from    time.Time
		until   *time.Time
		revoked bool
	}{
		{"from is now, no end", now, nil, false},
		{"from is now, ends later", now, at(time.Hour), false},
		{"from just before now, no end", now.Add(-us), nil, false},
		{"from just after now", now.Add(us), nil, false},
		{"from in the future", now.Add(time.Hour), nil, false},
		{"until is now", now.Add(-time.Hour), at(0), false},
		{"until just before now", now.Add(-time.Hour), at(-us), false},
		{"until just after now", now.Add(-time.Hour), at(us), false},
		{"from is now, until a moment later", now, at(us), false},
		{"revoked with a future window", now.Add(-time.Hour), at(time.Hour), true},
		{"revoked with a past window", now.Add(-2 * time.Hour), at(-time.Hour), true},
		{"revoked, not yet started", now.Add(time.Hour), nil, true},
		{"revoked, no end", now.Add(-time.Hour), nil, true},
	}
	var stored []domain.Exemption
	for _, c := range cases {
		e := grant("c-1", "ALL")
		e.ValidFrom, e.ValidUntil = c.from, c.until
		got, err := store.Create(ctx, "op", e)
		require.NoError(t, err, c.name)
		if c.revoked {
			got, err = store.Revoke(ctx, "op", got.ID, now)
			require.NoError(t, err, c.name)
		}
		stored = append(stored, got)
	}

	for _, status := range []domain.ExemptionStatus{domain.ExemptionActive, domain.ExemptionScheduled, domain.ExemptionExpired, domain.ExemptionRevoked} {
		want := map[string]string{}
		for i, e := range stored {
			if e.StatusAt(now) == status {
				want[e.ID] = cases[i].name
			}
		}
		require.NotEmpty(t, want, "the cases cover %s", status)
		got, total, err := store.List(ctx, ports.ExemptionQuery{Status: status, Now: now, Limit: 100})
		require.NoError(t, err)
		assert.Equal(t, len(want), total, "the count of %s agrees with the page", status)
		_, offTotal, err := store.List(ctx, ports.ExemptionQuery{Status: status, Now: now, Limit: 1, Offset: 100})
		require.NoError(t, err)
		assert.Equal(t, len(want), offTotal, "the count of %s survives an offset beyond it", status)
		have := map[string]string{}
		for _, e := range got {
			have[e.ID] = e.ID
			assert.Equal(t, status, e.StatusAt(now), "%s listed as %s", e.ID, status)
		}
		for id, name := range want {
			assert.Contains(t, have, id, "%s must be listed as %s", name, status)
		}
		assert.Len(t, have, len(want), "only the %s cases are listed", status)
	}
}
